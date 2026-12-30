package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/signal"
	"reflect"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/clientconfig"
	"github.com/tilebox/tilebox-go/internal/span"
	obslogger "github.com/tilebox/tilebox-go/observability/logger"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"github.com/tilebox/tilebox-go/workflows/v1/runner"
	"github.com/tilebox/tilebox-go/workflows/v1/subtask"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

type contextKeyTaskExecutionType string

const contextKeyTaskExecution contextKeyTaskExecutionType = "x-tilebox-task-execution-object"

const (
	// A maximum idling duration, as a safeguard to avoid way too long sleep times in case the suggested idling duration is
	// ever too long. 5 minutes should be plenty of time to wait.
	maxIdlingDuration = 5 * time.Minute
	// A minimum idling duration, as a safeguard to avoid too short sleep times in case the suggested idling duration is ever too short.
	minIdlingDuration = 1 * time.Millisecond

	// Fallback polling interval and jitter in case the workflows API fails to respond with a suggested idling duration
	fallbackPollingInterval = 10 * time.Second
	fallbackJitterInterval  = 5 * time.Second
)

const (
	UnitSeconds       = "s"
	UnitDimensionless = "1"
	UnitBytes         = "By"
)

type taskRunnerMetrics struct {
	tasksExecutedMetric metric.Int64Counter
	tasksComputedMetric metric.Int64Counter
	tasksFailedMetric   metric.Int64Counter

	taskInputSizeMetric         metric.Int64Histogram
	taskExecutionDurationMetric metric.Float64Histogram
}

func newTaskRunnerMetrics(meter metric.Meter) (*taskRunnerMetrics, error) {
	tasksExecutedMetric, err := meter.Int64Counter(
		"task.executed.count",
		metric.WithDescription("Number of tasks executed"),
		metric.WithUnit(UnitDimensionless),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create task count metric: %w", err)
	}

	tasksComputedMetric, err := meter.Int64Counter(
		"task.computed.count",
		metric.WithDescription("Number of tasks computed"),
		metric.WithUnit(UnitDimensionless),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create task computed metric: %w", err)
	}

	tasksFailedMetric, err := meter.Int64Counter(
		"task.failed.count",
		metric.WithDescription("Number of tasks failed"),
		metric.WithUnit(UnitDimensionless),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create task failed metric: %w", err)
	}

	taskArgsSizeMetric, err := meter.Int64Histogram(
		"task.input.size",
		metric.WithDescription("Task arguments size"),
		metric.WithUnit(UnitBytes),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create task input size metric: %w", err)
	}

	taskExecutionDurationMetric, err := meter.Float64Histogram(
		"task.execution.duration",
		metric.WithDescription("Task execution duration"),
		metric.WithUnit(UnitSeconds),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create task duration metric: %w", err)
	}

	return &taskRunnerMetrics{
		tasksExecutedMetric:         tasksExecutedMetric,
		tasksComputedMetric:         tasksComputedMetric,
		tasksFailedMetric:           tasksFailedMetric,
		taskInputSizeMetric:         taskArgsSizeMetric,
		taskExecutionDurationMetric: taskExecutionDurationMetric,
	}, nil
}

type registeredTask struct {
	prototype ExecutableTask
	embed     automationEmbed
}

// TaskRunner executes tasks.
//
// Documentation: https://docs.tilebox.com/workflows/concepts/task-runners
type TaskRunner struct {
	pollingRunner   *PollingTaskRunner
	service         TaskService
	taskDefinitions map[taskIdentifier]registeredTask
	caches          *cache.Registry
	clients         taskClients
	clusterEnv      *ClusterRunnerEnvironment
	closeTelemetry  func(context.Context)

	cluster string
	tracer  trace.Tracer
	logger  *slog.Logger
	metrics *taskRunnerMetrics
}

type taskRunnerConfig struct {
	service           TaskService
	clusterClient     ClusterClient
	clients           taskClients
	tracer            trace.Tracer
	telemetryEndpoint clientconfig.TelemetryEndpoint
	disableTracing    bool
}

func newTaskRunner(ctx context.Context, service TaskService, clusterClient ClusterClient, tracer trace.Tracer, options ...runner.Option) (*TaskRunner, error) {
	return newTaskRunnerWithConfig(ctx, taskRunnerConfig{
		service:       service,
		clusterClient: clusterClient,
		tracer:        tracer,
	}, options...)
}

func newTaskRunnerWithConfig(ctx context.Context, cfg taskRunnerConfig, options ...runner.Option) (*TaskRunner, error) {
	opts := &runner.Options{
		ClusterSlug:   "",
		MeterProvider: otel.GetMeterProvider(),
	}
	for _, option := range options {
		option(opts)
	}

	clients := cfg.clients.normalized()

	caches, err := resolveRunnerCaches(opts, clients.bucketClient())
	if err != nil {
		return nil, err
	}

	var cluster *Cluster
	var clusterEnv *ClusterRunnerEnvironment
	if opts.DisableClusterEnvironment {
		cluster, err = cfg.clusterClient.Get(ctx, opts.ClusterSlug)
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster: %w", err)
		}
		if cluster == nil {
			return nil, errors.New("cluster response missing cluster")
		}
	} else {
		clusterEnv, err = cfg.clusterClient.GetRunnerEnvironment(ctx, opts.ClusterSlug)
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster runner environment: %w", err)
		}
		if clusterEnv == nil || clusterEnv.Cluster == nil {
			return nil, errors.New("cluster runner environment response missing cluster")
		}
		cluster = clusterEnv.Cluster
	}

	metrics, err := newTaskRunnerMetrics(opts.MeterProvider.Meter(otelMeterName))
	if err != nil {
		return nil, fmt.Errorf("failed to create task runner metrics: %w", err)
	}

	var closeTelemetry func(context.Context)
	if !opts.DisableTelemetry {
		closeTelemetry = acquireRunnerTelemetry(ctx, cfg.telemetryEndpoint, !cfg.disableTracing)
	}

	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	tracer := cfg.tracer
	if tracer == nil {
		tracer = otel.GetTracerProvider().Tracer(otelTracerName)
	}

	taskRunner := &TaskRunner{
		service:         cfg.service,
		taskDefinitions: make(map[taskIdentifier]registeredTask),
		caches:          caches,
		clients:         clients,
		clusterEnv:      clusterEnv,
		closeTelemetry:  closeTelemetry,

		cluster: cluster.Slug,
		tracer:  tracer,
		logger:  opts.Logger,
		metrics: metrics,
	}
	taskRunner.pollingRunner = NewPollingTaskRunner(cfg.service, cluster.Slug, taskRunner, opts.Logger)
	return taskRunner, nil
}

func resolveRunnerCaches(opts *runner.Options, storageClient cache.BucketClient) (*cache.Registry, error) {
	if opts.DisableCache {
		if len(opts.NamedCaches) > 0 {
			return nil, errors.New("runner.WithDisableCache cannot be combined with cache options")
		}
		return cache.NewRegistry(nil, nil)
	}

	if len(opts.NamedCaches) == 0 {
		return cache.NewRegistry(map[string]cache.Target{
			cache.DefaultName: cache.URI(cache.DefaultURI),
		}, storageClient)
	}

	targets := make(map[string]cache.Target, len(opts.NamedCaches))
	for _, named := range opts.NamedCaches {
		if _, exists := targets[named.Name]; exists {
			return nil, fmt.Errorf("duplicate cache name %q", named.Name)
		}
		targets[named.Name] = named.Target
	}
	return cache.NewRegistry(targets, storageClient)
}

// Close releases any storage buckets lazily opened by this runner's caches and
// flushes any pending Tilebox telemetry.
// Close is idempotent and should be called after RunAll or RunForever returns.
// Caller-supplied cache.Bucket(...) handles are not closed.
func (t *TaskRunner) Close() error {
	if t == nil {
		return nil
	}
	t.clusterEnv = nil
	var cacheErr error
	if t.caches != nil {
		cacheErr = t.caches.Close()
	}
	if t.closeTelemetry != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), telemetryFlushTimeout)
		defer cancel()
		t.closeTelemetry(closeCtx)
	}
	return cacheErr
}

// GetRegisteredTask looks up the registered ExecutableTask matching identifier's name and version.
//
// Returns: The registered task and true if found, or nil and false otherwise.
func (t *TaskRunner) GetRegisteredTask(identifier TaskIdentifier) (ExecutableTask, bool) {
	registered, found := t.taskDefinitions[taskIdentifier{name: identifier.Name(), version: identifier.Version()}]
	return registered.prototype, found
}

// RegisterTasks registers one or more ExecutableTask prototypes with the runner.
// Each task's identifier is validated; registering a duplicate name and version returns an error.
func (t *TaskRunner) RegisterTasks(tasks ...ExecutableTask) error {
	for _, task := range tasks {
		err := t.registerTask(task)
		if err != nil {
			return err
		}
	}
	return nil
}

func isEmpty(id *tileboxv1.ID) bool {
	return id.AsUUID() == uuid.Nil
}

// RunForever polls for and executes tasks until ctx is canceled or an OS shutdown signal (SIGINT or SIGTERM) is received.
// If a task is running during shutdown, its final result is reported before returning.
// Cluster environment variables loaded at runner creation apply for the duration of RunForever and restore on return.
// Values attached to ctx with context.WithValue are preserved and accessible inside ExecutableTask.Execute.
//
// Returns: Nil on context cancellation, deadline expiration, or shutdown signal.
func (t *TaskRunner) RunForever(ctx context.Context) error {
	return t.withClusterEnvironment(ctx, func() error {
		ctxSignal, stop := signal.NotifyContext(ctx, runnerShutdownSignals()...)
		defer stop()
		t.pollingRunner.service = t.service
		return t.pollingRunner.RunForever(ctxSignal)
	})
}

// RunAll executes available tasks until the cluster has no runnable work left or ctx is canceled.
// Cluster environment variables loaded at runner creation apply for the duration of RunAll and restore on return.
// Values attached to ctx with context.WithValue are preserved and accessible inside ExecutableTask.Execute.
//
// Returns: Nil once idle or canceled.
func (t *TaskRunner) RunAll(ctx context.Context) error {
	return t.withClusterEnvironment(ctx, func() error {
		t.pollingRunner.service = t.service
		return t.pollingRunner.RunAll(ctx)
	})
}

func (t *TaskRunner) TaskIdentifiers() []*workflowsv1.TaskIdentifier {
	identifiers := make([]*workflowsv1.TaskIdentifier, 0, len(t.taskDefinitions))
	for _, registered := range t.taskDefinitions {
		identifier := identifierFromTask(registered.prototype)
		identifiers = append(identifiers, workflowsv1.TaskIdentifier_builder{
			Name:    identifier.Name(),
			Version: identifier.Version(),
		}.Build())
	}
	return identifiers
}

func (t *TaskRunner) ExecuteTask(ctx context.Context, task *workflowsv1.Task) (*workflowsv1.ExecuteTaskResponse, error) {
	executionContext, err := t.executeTask(ctx, task)
	if err != nil {
		failure := newTaskExecutionError(executionContext, err)
		if errors.Is(err, ErrTaskInterrupted) {
			return nil, failure
		}
		return workflowsv1.ExecuteTaskResponse_builder{FailedTask: failedTaskFromError(task, failure)}.Build(), nil
	}

	computedTask := workflowsv1.ComputedTask_builder{
		Id:              task.GetId(),
		Display:         executionContext.getDisplay(),
		SubTasks:        executionContext.getSubTasks(),
		ProgressUpdates: executionContext.getProgressUpdates(),
	}.Build()
	return workflowsv1.ExecuteTaskResponse_builder{ComputedTask: computedTask}.Build(), nil
}

func newTaskExecutionError(executionContext *taskExecutionContext, err error) *TaskExecutionError {
	failure := &TaskExecutionError{Err: err}
	if executionContext != nil {
		failure.display = new(executionContext.getDisplay())
		failure.ProgressUpdates = executionContext.getProgressUpdates()
	}
	return failure
}

func (t *TaskRunner) withClusterEnvironment(ctx context.Context, run func() error) error {
	restore, appliedCount, skipped, err := t.clusterEnv.applyTracked()
	if err != nil {
		return fmt.Errorf("failed to apply cluster environment: %w", err)
	}
	defer func() {
		if restoreErr := restore(); restoreErr != nil && t.logger != nil {
			t.logger.WarnContext(ctx, "failed to restore cluster environment", slog.Any("error", restoreErr))
		}
	}()
	if t.logger != nil {
		if appliedCount > 0 {
			t.logger.DebugContext(ctx, "Loaded cluster environment variables", slog.String("cluster", t.cluster), slog.Int("count", appliedCount))
		}
		if len(skipped) > 0 {
			t.logger.WarnContext(ctx, "Skipped protected cluster environment variables", slog.String("cluster", t.cluster), slog.Any("variables", skipped))
		}
	}
	return run()
}

func (t *TaskRunner) executeTask(ctx context.Context, task *workflowsv1.Task) (*taskExecutionContext, error) {
	// actually execute the task
	beforeTime := time.Now().UTC()

	if task.GetIdentifier() == nil {
		return nil, errors.New("task has no identifier")
	}
	if task.GetIdentifier().HasWorkflowId() && task.GetIdentifier().GetWorkflowId().AsUUID() == uuid.Nil {
		return nil, errors.New("task workflow ID must be nonzero")
	}
	identifier := NewTaskIdentifier(task.GetIdentifier().GetName(), task.GetIdentifier().GetVersion())
	registered, found := t.taskDefinitions[taskIdentifier{name: identifier.Name(), version: identifier.Version()}]
	if !found {
		return nil, fmt.Errorf("task %s is not registered on this runner", task.GetIdentifier().GetName())
	}

	taskID := task.GetId().AsUUID()
	taskIDString := taskID.String()
	rootTracer := t.tracer
	if rootTracer != nil {
		rootTracer = taskTracer{delegate: rootTracer, taskID: taskID}
	}

	return span.StartJobSpan(ctx, rootTracer, fmt.Sprintf("task/%s", identifier.Name()), task.GetJob(), func(ctx context.Context) (taskExecutionContext *taskExecutionContext, err error) { //nolint:nonamedreturns // needed to return a value in case of panic
		t.logger.DebugContext(ctx, "executing task",
			slog.String("task_id", taskIDString),
			slog.String("task", identifier.Name()),
			slog.String("version", identifier.Version()),
		)

		log := t.logger.With(
			slog.String("job_id", task.GetJob().GetId().AsUUID().String()),
			slog.String("task", identifier.Name()),
			slog.String("version", identifier.Version()),
			slog.Time("start_time", beforeTime),
		)

		taskMetricAttributes := metric.WithAttributes(attribute.String("task_identifier", identifier.Name()), attribute.String("task_version", identifier.Version()))

		defer func() {
			if r := recover(); r != nil {
				// recover from panics during task executions, so we can still report the error to the server and continue
				// with other tasks
				log.ErrorContext(ctx, "task execution failed", slog.String("error", "panic"), slog.Int64("retry_attempt", task.GetRetryCount()))
				err = fmt.Errorf("task panicked: %v", r)

				// also instrument the panic as a failed task execution
				t.metrics.tasksFailedMetric.Add(ctx, 1, taskMetricAttributes)
				t.metrics.taskExecutionDurationMetric.Record(ctx, time.Since(beforeTime).Seconds(), taskMetricAttributes, metric.WithAttributes(attribute.String("state", "failed")))
			}
		}()

		taskStruct := reflect.New(reflect.ValueOf(registered.prototype).Elem().Type()).Interface().(ExecutableTask)

		if err := unmarshalTaskInput(taskStruct, registered.embed, task.GetInput()); err != nil {
			return nil, err
		}

		t.metrics.taskInputSizeMetric.Record(ctx, int64(len(task.GetInput())), taskMetricAttributes)
		t.metrics.tasksExecutedMetric.Add(ctx, 1, taskMetricAttributes)

		executionContext := t.withTaskExecutionContext(ctx, task)
		taskExecutionContext = getTaskExecutionContext(executionContext)
		executionContext = obslogger.ContextWithSlogAttributes(executionContext, slog.String("task_id", taskIDString))
		err = taskStruct.Execute(executionContext)

		executionTime := time.Since(beforeTime)
		log = log.With(
			slog.Duration("execution_time", executionTime),
			slog.String("execution_time_human", roundDuration(executionTime, 2).String()),
		)

		if err != nil {
			t.metrics.tasksFailedMetric.Add(ctx, 1, taskMetricAttributes)
			t.metrics.taskExecutionDurationMetric.Record(ctx, executionTime.Seconds(), taskMetricAttributes, metric.WithAttributes(attribute.String("state", "failed")))

			log.ErrorContext(executionContext, "task execution failed", slog.Any("error", err), slog.Int64("retry_attempt", task.GetRetryCount()))
			return taskExecutionContext, fmt.Errorf("failed to execute task: %w", err)
		}

		t.metrics.tasksComputedMetric.Add(ctx, 1, taskMetricAttributes)
		t.metrics.taskExecutionDurationMetric.Record(ctx, executionTime.Seconds(), taskMetricAttributes, metric.WithAttributes(attribute.String("state", "computed")))

		return taskExecutionContext, nil
	})
}

// extendTaskLease is a function designed to be run as a goroutine, extending the lease of a task continuously until the
// context is cancelled, which indicates that the execution of the task is finished.
// registerTask makes the task runner aware of a task.
func (t *TaskRunner) registerTask(task ExecutableTask) error {
	if isNilValue(task) {
		return errors.New("cannot register nil task")
	}
	rt := reflect.TypeOf(task)
	if rt.Kind() != reflect.Pointer || rt.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("task %T must be a pointer to a struct", task)
	}
	embed, err := findAutomationEmbed(task)
	if err != nil {
		return err
	}
	fresh := reflect.New(rt.Elem()).Interface()
	if protoMsg, isProtobuf := fresh.(proto.Message); isProtobuf && !protoMsg.ProtoReflect().IsValid() {
		return fmt.Errorf("protobuf task %T must embed its proto.Message by value, not pointer", task)
	}
	identifier := identifierFromTask(task)
	err = ValidateIdentifier(identifier)
	if err != nil {
		return err
	}
	key := taskIdentifier{name: identifier.Name(), version: identifier.Version()}
	_, found := t.taskDefinitions[key]
	if found {
		return fmt.Errorf(
			"duplicate task identifier: a task '%s' with version '%s' is already registered",
			identifier.Name(),
			identifier.Version(),
		)
	}
	t.taskDefinitions[key] = registeredTask{prototype: task, embed: embed}
	return nil
}

type taskExecutionContext struct {
	CurrentTask *workflowsv1.Task
	runner      *TaskRunner

	displayMutex sync.Mutex
	display      string

	subtasksMutex sync.Mutex
	subtasks      []*futureTask

	progressMutex      sync.Mutex
	progressIndicators map[string]*taskProgressIndicator
}

func (e *taskExecutionContext) taskInfo() TaskInfo {
	var cluster string
	if e.runner != nil {
		cluster = e.runner.cluster
	}
	return TaskInfo{
		JobID:      e.CurrentTask.GetJob().GetId().AsUUID(),
		TaskID:     e.CurrentTask.GetId().AsUUID(),
		WorkflowID: e.CurrentTask.GetIdentifier().GetWorkflowId().AsUUID(),
		Cluster:    cluster,
		RetryCount: e.CurrentTask.GetRetryCount(),
	}
}

func (e *taskExecutionContext) getDisplay() string {
	e.displayMutex.Lock()
	defer e.displayMutex.Unlock()
	return e.display
}

func (e *taskExecutionContext) setDisplay(display string) {
	e.displayMutex.Lock()
	defer e.displayMutex.Unlock()
	e.display = display
}

// getProgressUpdates converts the internal progress indicators into the protobuf representation we need for
// reporting progress to the workflows API
func (e *taskExecutionContext) getProgressUpdates() []*workflowsv1.Progress {
	e.progressMutex.Lock()
	defer e.progressMutex.Unlock()
	progressUpdates := make([]*workflowsv1.Progress, 0, len(e.progressIndicators))
	for _, progress := range e.progressIndicators {
		progressUpdates = append(progressUpdates, workflowsv1.Progress_builder{
			Label: progress.label,
			Total: progress.total,
			Done:  progress.done,
		}.Build())
	}
	return progressUpdates
}

// getSubTasks converts the internal subtask submissions into the protobuf TaskSubmissions format.
func (e *taskExecutionContext) getSubTasks() *workflowsv1.TaskSubmissions {
	e.subtasksMutex.Lock()
	defer e.subtasksMutex.Unlock()
	return mergeFutureTasksToSubmissions(e.subtasks)
}

func (t *TaskRunner) withTaskExecutionContext(ctx context.Context, task *workflowsv1.Task) context.Context {
	execCtx := context.WithValue(ctx, contextKeyTaskExecution, &taskExecutionContext{
		CurrentTask:        task,
		runner:             t,
		display:            task.GetDisplay(),
		subtasksMutex:      sync.Mutex{},
		subtasks:           make([]*futureTask, 0),
		progressIndicators: make(map[string]*taskProgressIndicator),
		progressMutex:      sync.Mutex{},
	})
	if t.caches != nil {
		execCtx = cache.WithRegistry(execCtx, task.GetJob().GetId().AsUUID(), t.caches)
	}
	return execCtx
}

func getTaskExecutionContext(ctx context.Context) *taskExecutionContext {
	if ctx == nil {
		return nil
	}
	executionContext := ctx.Value(contextKeyTaskExecution)
	if executionContext == nil {
		return nil
	}
	return executionContext.(*taskExecutionContext)
}

// GetCurrentCluster returns the slug of the cluster running the current task.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute.
//
// Returns: The cluster slug, or an error if ctx is not a task execution context.
func GetCurrentCluster(ctx context.Context) (string, error) {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil {
		return "", errors.New("cannot get current cluster without task execution context")
	}
	return executionContext.runner.cluster, nil
}

// SubmitSubtask queues a child task to be submitted when the current task completes.
// Subtasks inherit the executing parent task's workflow scope, including unscoped execution.
// Tasks implementing proto.Message are protobuf-marshaled; all other tasks are JSON-marshaled.
// Safe to call concurrently from goroutines within the same task execution.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute.
//   - task: Non-nil task value to enqueue.
//
// Options:
//   - subtask.WithDependencies: runs this subtask only after the given FutureTask handles complete.
//   - subtask.WithClusterSlug: selects the target cluster; defaults to the current runner's cluster.
//   - subtask.WithMaxRetries: sets the automatic retry limit; defaults to 0.
//   - subtask.WithOptional: allows this subtask to fail without failing the job.
//
// Returns: A FutureTask handle usable in subtask.WithDependencies for later subtasks in the same execution, or an error if ctx is not a task execution context, task is nil or invalid, or a dependency is invalid.
func SubmitSubtask(ctx context.Context, task Task, options ...subtask.SubmitOption) (subtask.FutureTask, error) {
	return submitSubtask(ctx, task, subtaskStorageLocationResolver(ctx), options...)
}

func subtaskStorageLocationResolver(ctx context.Context) func(slug string) (uuid.UUID, error) {
	storageClient := resolveTaskClient(ctx,
		func(c *taskClients) *storage.Client { return c.storage },
		func() *storage.Client { return nil },
	)
	if storageClient == nil {
		return nil
	}
	return storageLocationResolver(ctx, storageClient)
}

func submitSubtask(ctx context.Context, task Task, resolveLocation func(slug string) (uuid.UUID, error), options ...subtask.SubmitOption) (subtask.FutureTask, error) {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil {
		return 0, errors.New("cannot submit subtask without task execution context")
	}

	opts := &subtask.SubmitOptions{
		Dependencies: nil,
		ClusterSlug:  executionContext.runner.cluster,
		MaxRetries:   0,
		Optional:     false,
	}
	for _, option := range options {
		option(opts)
	}

	prepared, err := prepareSubmittedTask(task)
	if err != nil {
		return 0, err
	}

	var workflowID uuid.UUID
	if parentIdentifier := executionContext.CurrentTask.GetIdentifier(); parentIdentifier.HasWorkflowId() {
		workflowID = parentIdentifier.GetWorkflowId().AsUUID()
		if workflowID == uuid.Nil {
			return 0, errors.New("task workflow ID must be nonzero")
		}
	}

	// Validate dependencies before performing any network lookups.
	executionContext.subtasksMutex.Lock()
	if len(executionContext.subtasks) >= math.MaxUint32 {
		executionContext.subtasksMutex.Unlock()
		return 0, errors.New("too many subtasks")
	}
	currentLen := uint32(len(executionContext.subtasks)) //nolint:gosec // checked above
	var dependencies []uint32
	if len(opts.Dependencies) >= 1 {
		dependencies = make([]uint32, 0, len(opts.Dependencies))
		for _, futureTask := range opts.Dependencies {
			if uint32(futureTask) >= currentLen {
				executionContext.subtasksMutex.Unlock()
				return 0, fmt.Errorf("invalid dependency: future task %d doesn't exist", futureTask)
			}
			dependencies = append(dependencies, uint32(futureTask))
		}
	}
	executionContext.subtasksMutex.Unlock()

	subtaskInput, err := prepared.finalize(resolveLocation)
	if err != nil {
		return 0, err
	}

	executionContext.subtasksMutex.Lock()
	defer executionContext.subtasksMutex.Unlock()
	if len(executionContext.subtasks) >= math.MaxUint32 {
		return 0, errors.New("too many subtasks")
	}
	newTaskIndex := uint32(len(executionContext.subtasks)) //nolint:gosec // we checked that we don't overflow

	sub := &futureTask{
		submittedType: reflect.TypeOf(unwrapTriggeredTask(task)),
		clusterSlug:   opts.ClusterSlug,
		identifier:    prepared.identifier,
		workflowID:    workflowID,
		input:         subtaskInput,
		dependencies:  dependencies,
		maxRetries:    opts.MaxRetries,
		optional:      opts.Optional,
	}

	executionContext.subtasks = append(executionContext.subtasks, sub)
	return subtask.FutureTask(newTaskIndex), nil
}

// SubmitSubtasks queues every task in tasks as a child of the current task using the same options.
// Subtasks inherit the executing parent task's workflow scope, including unscoped execution.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute.
//   - tasks: Tasks to enqueue in order.
//
// Returns: Handles for all queued subtasks. On error, returns the handles queued before the failure alongside the error.
func SubmitSubtasks(ctx context.Context, tasks []Task, options ...subtask.SubmitOption) ([]subtask.FutureTask, error) {
	resolveLocation := subtaskStorageLocationResolver(ctx)
	futureTasks := make([]subtask.FutureTask, 0, len(tasks))
	for _, task := range tasks {
		futureTask, err := submitSubtask(ctx, task, resolveLocation, options...)
		if err != nil {
			return futureTasks, err
		}
		futureTasks = append(futureTasks, futureTask)
	}
	return futureTasks, nil
}

// taskProgressIndicator is the internal struct that keeps track of the progress of a single progress indicator within
// a task.
type taskProgressIndicator struct {
	label string
	total uint64
	done  uint64
	mutex sync.Mutex
}

// ProgressTracker is an interface for updating the total work and completed work units for a named progress
// indicator for a job.
type ProgressTracker interface {
	// Add increments this indicator's total work count by n.
	// Safe for concurrent use inside a task; does nothing outside a task context.
	Add(context.Context, uint64)

	// Done increments this indicator's completed work count by n.
	// Safe for concurrent use inside a task; does nothing outside a task context.
	Done(context.Context, uint64)
}

type progressTracker struct {
	label string
}

func (p *progressTracker) Add(ctx context.Context, n uint64) {
	progress := p.getProgressUpdate(ctx)
	if progress == nil {
		return
	}
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.total += n
}

func (p *progressTracker) Done(ctx context.Context, n uint64) {
	progress := p.getProgressUpdate(ctx)
	if progress == nil {
		return
	}
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.done += n
}

func (p *progressTracker) getProgressUpdate(ctx context.Context) *taskProgressIndicator {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil {
		return nil
	}

	// avoid concurrent access to the progress indicators in case multiple goroutines are used within a task
	executionContext.progressMutex.Lock()
	defer executionContext.progressMutex.Unlock()
	progress, found := executionContext.progressIndicators[p.label]
	if !found {
		progress = &taskProgressIndicator{label: p.label}
		executionContext.progressIndicators[p.label] = progress
	}
	return progress
}

// DefaultProgress returns the unnamed ProgressTracker for overall job progress.
// Add and Done record updates inside a task context and do nothing outside one.
func DefaultProgress() ProgressTracker {
	return &progressTracker{}
}

// Progress returns a ProgressTracker identified by label for a named job progress indicator.
// Add and Done record updates inside a task context and do nothing outside one.
func Progress(label string) ProgressTracker {
	return &progressTracker{label: label}
}

var divs = []time.Duration{
	time.Duration(1), time.Duration(10), time.Duration(100), time.Duration(1000),
}

// human-readable, rounded duration, taken from
// https://stackoverflow.com/questions/58414820/limiting-significant-digits-in-formatted-durations
func roundDuration(d time.Duration, digits int) time.Duration {
	switch {
	case d > time.Second:
		d = d.Round(time.Second / divs[digits])
	case d > time.Millisecond:
		d = d.Round(time.Millisecond / divs[digits])
	case d > time.Microsecond:
		d = d.Round(time.Microsecond / divs[digits])
	}
	return d
}
