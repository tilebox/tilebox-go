package workflowtest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	"github.com/tilebox/tilebox-go/internal/workflowbridge"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	workflows "github.com/tilebox/tilebox-go/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const defaultMaxTasks = 1000

// Option configures a TestRunner created with NewTestRunner.
type Option func(*runnerConfig)

type namedCacheSpec struct {
	name   string
	target cache.Target
}

type runnerConfig struct {
	tasks        []workflows.ExecutableTask
	tasksSet     bool
	caches       []namedCacheSpec
	disableCache bool

	storage       *Storage
	storageClient *storage.Client

	datasets       *Datasets
	datasetsClient *datasets.Client

	jobs       *Jobs
	jobsClient workflows.JobClient

	cluster string
	tracer  trace.Tracer
}

// WithTasks restricts TestRunner to the given ExecutableTask prototypes, matching TaskRunner.RegisterTasks.
// Running or submitting an unregistered task fails the test immediately.
// When omitted, any valid ExecutableTask is accepted.
func WithTasks(tasks ...workflows.ExecutableTask) Option {
	return func(cfg *runnerConfig) {
		cfg.tasksSet = true
		cfg.tasks = append(cfg.tasks, tasks...)
	}
}

// WithCache configures the default ("default") job-scoped cache target on TestRunner.
// When omitted, TestRunner defaults to cache.Memory().
// Cannot be combined with WithDisableCache.
func WithCache(target cache.Target) Option {
	return WithNamedCache(cache.DefaultName, target)
}

// WithNamedCache registers a named job-scoped cache target on TestRunner.
// Cannot be combined with WithDisableCache.
func WithNamedCache(name string, target cache.Target) Option {
	return func(cfg *runnerConfig) {
		cfg.caches = append(cfg.caches, namedCacheSpec{name: name, target: target})
	}
}

// WithDisableCache disables the default job-scoped cache on TestRunner so tasks calling
// cache.Default(ctx) receive cache.ErrNoCache. Cannot be combined with WithCache or WithNamedCache.
func WithDisableCache() Option {
	return func(cfg *runnerConfig) {
		cfg.disableCache = true
	}
}

// WithStorage configures the in-memory Storage fake backing workflows.Storage(ctx).
// Cannot be combined with WithStorageClient.
func WithStorage(s *Storage) Option {
	return func(cfg *runnerConfig) {
		cfg.storage = s
	}
}

// WithStorageClient overrides workflows.Storage(ctx) with a custom *storage.Client.
// Cannot be combined with WithStorage. When set, TestRunner.Storage() returns nil.
func WithStorageClient(c *storage.Client) Option {
	return func(cfg *runnerConfig) {
		cfg.storageClient = c
	}
}

// WithDatasets configures the in-memory Datasets fake backing workflows.Datasets(ctx).
// Cannot be combined with WithDatasetsClient.
func WithDatasets(d *Datasets) Option {
	return func(cfg *runnerConfig) {
		cfg.datasets = d
	}
}

// WithDatasetsClient overrides workflows.Datasets(ctx) with a custom *datasets.Client.
// Cannot be combined with WithDatasets. When set, TestRunner.Datasets() returns nil.
func WithDatasetsClient(c *datasets.Client) Option {
	return func(cfg *runnerConfig) {
		cfg.datasetsClient = c
	}
}

// WithJobs configures the in-memory Jobs fake backing workflows.Jobs(ctx).
// Cannot be combined with WithJobsClient.
func WithJobs(j *Jobs) Option {
	return func(cfg *runnerConfig) {
		cfg.jobs = j
	}
}

// WithJobsClient overrides workflows.Jobs(ctx) with a custom workflows.JobClient
// (for example, a mock implementation). Cannot be combined with WithJobs.
// When set, TestRunner.Jobs() returns nil.
func WithJobsClient(c workflows.JobClient) Option {
	return func(cfg *runnerConfig) {
		cfg.jobsClient = c
	}
}

// WithCluster sets the cluster slug exposed via workflows.GetCurrentCluster(ctx) and
// workflows.GetTaskInfo(ctx).Cluster. Defaults to "default".
func WithCluster(slug string) Option {
	return func(cfg *runnerConfig) {
		cfg.cluster = slug
	}
}

// WithTracer sets the OpenTelemetry tracer backing workflows.Tracer(ctx) and workflows.WithSpan.
// Defaults to a no-op tracer.
func WithTracer(tracer trace.Tracer) Option {
	return func(cfg *runnerConfig) {
		cfg.tracer = tracer
	}
}

// RunOption configures a RunTask, RunJob, or RunJobWithRoots call.
type RunOption func(*runConfig)

type runConfig struct {
	jobID    uuid.UUID
	maxTasks int
}

// WithJobID sets an explicit job UUID for RunTask, RunJob, or RunJobWithRoots.
// RunTask defaults to TestRunner.JobID(); RunJob and RunJobWithRoots generate a fresh UUIDv7 per call.
func WithJobID(id uuid.UUID) RunOption {
	return func(cfg *runConfig) {
		cfg.jobID = id
	}
}

// WithMaxTasks sets the maximum number of task attempts allowed in RunJob or RunJobWithRoots
// before aborting the test to guard against unbounded recursion or excessive retries. Defaults to 1000.
func WithMaxTasks(n int) RunOption {
	return func(cfg *runConfig) {
		cfg.maxTasks = n
	}
}

// ContextOption configures a helper context created by TestRunner.Context.
type ContextOption func(*contextConfig)

type contextConfig struct {
	display  string
	taskInfo *workflows.TaskInfo
}

// WithDisplay sets the initial workflows.TaskDisplay(ctx) label on a context created by TestRunner.Context.
func WithDisplay(display string) ContextOption {
	return func(cfg *contextConfig) {
		cfg.display = display
	}
}

// WithTaskInfo sets explicit task metadata on a context created by TestRunner.Context.
// Zero fields (JobID, TaskID, Cluster) fall back to the runner's defaults.
func WithTaskInfo(info workflows.TaskInfo) ContextOption {
	return func(cfg *contextConfig) {
		cp := info
		cfg.taskInfo = &cp
	}
}

// SubmittedTask describes a subtask queued via workflows.SubmitSubtask or workflows.SubmitSubtasks.
type SubmittedTask struct {
	// Task is the round-tripped subtask value.
	Task workflows.Task
	// Dependencies holds zero-based indices into the parent TaskResult.Subtasks slice.
	Dependencies []int
	// Cluster is the target cluster slug for this subtask.
	Cluster string
	// MaxRetries is the configured retry limit for this subtask.
	MaxRetries int64
	// Optional reports whether failure in this subtask is allowed without failing the job.
	Optional bool

	rawInput      []byte
	name          string
	version       string
	display       string
	workflow      uuid.UUID
	submittedType reflect.Type
}

// TaskResult captures the outcome of running or skipping a task in TestRunner.
type TaskResult struct {
	// Task is the round-tripped task executed (or skipped).
	Task workflows.ExecutableTask
	// State is the final TaskState (TaskComputed, TaskFailed, TaskFailedOptional, or TaskSkipped).
	State workflows.TaskState
	// Subtasks lists subtasks submitted by this task in order (empty on failure or skip).
	Subtasks []SubmittedTask
	// Progress holds per-task progress indicators sorted by label.
	Progress []*workflows.ProgressIndicator
	// Display is the task's final display label.
	Display string
	// Logs holds structured slog records captured via slog.*Context(ctx, ...) across all attempts.
	Logs []LogEntry
	// Attempts is the number of execution attempts performed (0 when skipped).
	Attempts int
	// Err is the error or recovered panic from the final failed attempt, or nil on success or skip.
	Err error
}

// TaskResultOf is the typed view of TaskResult returned by TasksOf.
type TaskResultOf[T workflows.ExecutableTask] struct {
	// Task is the round-tripped task executed (or skipped) with concrete type T.
	Task T
	// State is the final TaskState (TaskComputed, TaskFailed, TaskFailedOptional, or TaskSkipped).
	State workflows.TaskState
	// Subtasks lists subtasks submitted by this task in order (empty on failure or skip).
	Subtasks []SubmittedTask
	// Progress holds per-task progress indicators sorted by label.
	Progress []*workflows.ProgressIndicator
	// Display is the task's final display label.
	Display string
	// Logs holds structured slog records captured via slog.*Context(ctx, ...) across all attempts.
	Logs []LogEntry
	// Attempts is the number of execution attempts performed (0 when skipped).
	Attempts int
	// Err is the error or recovered panic from the final failed attempt, or nil on success or skip.
	Err error
}

// JobResult captures the aggregated outcome of RunJob or RunJobWithRoots.
type JobResult struct {
	// JobID is the UUID of the executed job.
	JobID uuid.UUID
	// State is job.Completed if all mandatory tasks succeeded, otherwise job.Failed.
	State job.State
	// Tasks contains TaskResult records for every executed and skipped task in execution order.
	Tasks []*TaskResult
	// Progress aggregates progress indicators across all tasks in the job, sorted by label.
	Progress []*workflows.ProgressIndicator
	// Err holds the first mandatory task error when State is job.Failed, or nil when State is job.Completed.
	Err error

	caches *cache.Registry
}

// Cache returns the default job-scoped cache view for this job run.
func (r *JobResult) Cache() (*cache.Cache, error) {
	return r.NamedCache(cache.DefaultName)
}

// NamedCache returns the named job-scoped cache view for this job run.
func (r *JobResult) NamedCache(name string) (*cache.Cache, error) {
	if r.caches == nil {
		return nil, cache.ErrNoCache
	}
	return r.caches.ForJob(r.JobID, name)
}

// TaskFilter filters TaskResult entries in TasksOf.
type TaskFilter func(*TaskResult) bool

// WithState matches tasks whose final State equals any of the provided states.
func WithState(states ...workflows.TaskState) TaskFilter {
	return func(res *TaskResult) bool {
		return slices.Contains(states, res.State)
	}
}

// TasksOf returns typed TaskResultOf[T] entries from jobRes whose Task has concrete type T
// and satisfies every filter.
func TasksOf[T workflows.ExecutableTask](jobRes *JobResult, filters ...TaskFilter) []TaskResultOf[T] {
	if jobRes == nil {
		return nil
	}
	var out []TaskResultOf[T]
	for _, res := range jobRes.Tasks {
		typed, ok := res.Task.(T)
		if !ok {
			continue
		}
		matched := true
		for _, f := range filters {
			if f != nil && !f(res) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		out = append(out, TaskResultOf[T]{
			Task:     typed,
			State:    res.State,
			Subtasks: res.Subtasks,
			Progress: res.Progress,
			Display:  res.Display,
			Logs:     res.Logs,
			Attempts: res.Attempts,
			Err:      res.Err,
		})
	}
	return out
}

// SubtasksOf returns the round-tripped subtasks from taskRes whose Task has concrete type T.
func SubtasksOf[T workflows.Task](taskRes *TaskResult) []T {
	if taskRes == nil {
		return nil
	}
	var out []T
	for _, sub := range taskRes.Subtasks {
		if typed, ok := sub.Task.(T); ok {
			out = append(out, typed)
		}
	}
	return out
}

// TestRunner executes workflow tasks and subtask DAGs in-process for Go tests.
// It checks task registration, round-trips inputs through real Tilebox serialization,
// captures structured logs and progress, and provides in-memory defaults for caches,
// storage, datasets, and jobs.
type TestRunner struct {
	t testing.TB

	registry       workflowbridge.TaskRegistration
	storage        *Storage
	ownsStorage    bool
	storageClient  *storage.Client
	datasets       *Datasets
	datasetsClient *datasets.Client
	jobs           *Jobs
	jobsClient     workflows.JobClient
	caches         *cache.Registry
	cluster        string
	tracer         trace.Tracer
	defaultJobID   uuid.UUID

	closeOnce   sync.Once
	releaseLogs func()
}

// NewTestRunner creates an in-process TestRunner bound to t.
// Invalid options fail t immediately, and t.Cleanup releases owned caches,
// storage buckets, and log capture handlers when the test ends.
//
// Parameters:
//   - t: Active test or benchmark handle used for cleanup registration and fatal setup checks.
//
// Options:
//   - WithTasks: restricts execution and subtask submission to registered ExecutableTask prototypes.
//   - WithCache / WithNamedCache / WithDisableCache: configures job-scoped caches (defaults to cache.Memory()).
//   - WithStorage / WithStorageClient: configures workflows.Storage(ctx) (defaults to NewStorage()).
//   - WithDatasets / WithDatasetsClient: configures workflows.Datasets(ctx) (defaults to NewDatasets()).
//   - WithJobs / WithJobsClient: configures workflows.Jobs(ctx) (defaults to NewJobs()).
//   - WithCluster: sets the cluster slug returned by GetCurrentCluster and GetTaskInfo (defaults to "default").
//   - WithTracer: sets the OpenTelemetry tracer backing workflows.Tracer and workflows.WithSpan.
//
// Returns: A configured *TestRunner ready for RunTask, RunJob, RunJobWithRoots, or Context.
func NewTestRunner(t testing.TB, options ...Option) *TestRunner {
	t.Helper()

	cfg := runnerConfig{
		cluster: "default",
		tracer:  noop.NewTracerProvider().Tracer("tilebox.com/workflowtest"),
	}
	for _, opt := range options {
		if opt != nil {
			opt(&cfg)
		}
	}
	validateRunnerConfig(t, &cfg)

	tr := &TestRunner{
		t:            t,
		cluster:      cfg.cluster,
		tracer:       cfg.tracer,
		defaultJobID: uuid.Must(uuid.NewV7()),
	}
	t.Cleanup(func() {
		_ = tr.Close()
	})

	if cfg.tasksSet {
		reg := workflowbridge.NewRegistry()
		for _, task := range cfg.tasks {
			if err := reg.Register(task); err != nil {
				t.Fatalf("workflowtest.NewTestRunner: invalid task registration: %v", err)
			}
		}
		tr.registry = reg
	}

	tr.initClients(t, &cfg)
	tr.initCaches(t, &cfg)
	tr.releaseLogs = acquireLogCapture()
	return tr
}

// Close releases runner-owned caches, default storage buckets, and log capture handlers.
// Safe to call multiple times; NewTestRunner registers Close with t.Cleanup automatically.
func (tr *TestRunner) Close() error {
	var err error
	tr.closeOnce.Do(func() {
		if tr.releaseLogs != nil {
			tr.releaseLogs()
		}
		var errs []error
		if tr.caches != nil {
			if closeErr := tr.caches.Close(); closeErr != nil {
				errs = append(errs, closeErr)
			}
		}
		if tr.ownsStorage && tr.storage != nil {
			if closeErr := tr.storage.Close(); closeErr != nil {
				errs = append(errs, closeErr)
			}
		}
		err = errors.Join(errs...)
	})
	return err
}

// JobID returns the default job UUID shared by RunTask, Context, and Cache.
func (tr *TestRunner) JobID() uuid.UUID {
	return tr.defaultJobID
}

// Cache returns the default job-scoped cache view for TestRunner.JobID().
func (tr *TestRunner) Cache() (*cache.Cache, error) {
	return tr.NamedCache(cache.DefaultName)
}

// NamedCache returns the named job-scoped cache view for TestRunner.JobID().
func (tr *TestRunner) NamedCache(name string) (*cache.Cache, error) {
	if tr.caches == nil {
		return nil, cache.ErrNoCache
	}
	return tr.caches.ForJob(tr.defaultJobID, name)
}

// Storage returns the Storage fake backing workflows.Storage(ctx), or nil when overridden via WithStorageClient.
func (tr *TestRunner) Storage() *Storage {
	return tr.storage
}

// Datasets returns the Datasets fake backing workflows.Datasets(ctx), or nil when overridden via WithDatasetsClient.
func (tr *TestRunner) Datasets() *Datasets {
	return tr.datasets
}

// Jobs returns the Jobs fake backing workflows.Jobs(ctx), or nil when overridden via WithJobsClient.
func (tr *TestRunner) Jobs() *Jobs {
	return tr.jobs
}

// Context builds a task execution context wired to this runner's clients, caches, cluster,
// and tracer for unit-testing standalone helper functions outside Execute.
//
// Parameters:
//   - ctx: Parent context whose values and cancellation are preserved (nil defaults to context.Background()).
//
// Options:
//   - WithDisplay: sets the initial workflows.TaskDisplay(ctx) label (defaults to "test-task").
//   - WithTaskInfo: overrides workflows.GetTaskInfo(ctx) fields.
//
// Returns: A derived context usable with workflows.Datasets, workflows.Storage, workflows.Jobs, cache.Default, and Progress.
func (tr *TestRunner) Context(ctx context.Context, options ...ContextOption) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := contextConfig{
		display: "test-task",
	}
	for _, opt := range options {
		if opt != nil {
			opt(&cfg)
		}
	}

	jobID := tr.defaultJobID
	taskID := uuid.Must(uuid.NewV7())
	cluster := tr.cluster
	var workflowID uuid.UUID
	var retryCount int64
	if cfg.taskInfo != nil {
		if cfg.taskInfo.JobID != uuid.Nil {
			jobID = cfg.taskInfo.JobID
		}
		if cfg.taskInfo.TaskID != uuid.Nil {
			taskID = cfg.taskInfo.TaskID
		}
		if cfg.taskInfo.Cluster != "" {
			cluster = cfg.taskInfo.Cluster
		}
		workflowID = cfg.taskInfo.WorkflowID
		retryCount = cfg.taskInfo.RetryCount
	}

	return workflowbridge.NewContext(ctx, workflowbridge.ContextConfig{
		JobID:      jobID,
		TaskID:     taskID,
		WorkflowID: workflowID,
		Cluster:    cluster,
		RetryCount: retryCount,
		Display:    cfg.display,
		Name:       cfg.display,
		Version:    "v0.0",
		Datasets:   tr.datasetsClient,
		Storage:    tr.storageClient,
		Jobs:       tr.jobsClient,
		Caches:     tr.caches,
		Tracer:     tr.tracer,
	})
}

// RunTask serializes, deserializes, and executes a single task in isolation without running its subtasks.
// Registration or serialization errors fail t immediately; errors returned by Execute appear in TaskResult.Err.
//
// Parameters:
//   - ctx: Parent context passed into Execute (nil defaults to context.Background()).
//   - task: Task value (or automation.OnceCron / automation.OnceStorageEvent trigger) to execute.
//
// Options:
//   - WithJobID: overrides the job UUID scoping caches and TaskInfo.JobID (defaults to TestRunner.JobID()).
//
// Returns: A *TaskResult with final state, submitted subtasks, progress, display label, logs, and any error.
func (tr *TestRunner) RunTask(ctx context.Context, task workflows.Task, options ...RunOption) *TaskResult {
	tr.t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := runConfig{jobID: tr.defaultJobID}
	for _, opt := range options {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.jobID == uuid.Nil {
		cfg.jobID = tr.defaultJobID
	}

	meta := tr.prepareTaskOrFatal(ctx, task)
	return tr.runTaskAttempts(ctx, preparedRun{
		meta:    meta,
		jobID:   cfg.jobID,
		cluster: tr.cluster,
	}, nil, 0)
}

// RunJob executes root and its entire subtask DAG sequentially in-process.
// Each call gets a fresh UUIDv7 JobID unless WithJobID is passed.
//
// Parameters:
//   - ctx: Parent context passed into every task's Execute call.
//   - root: Root task (or automation trigger) starting the job.
//
// Options:
//   - WithJobID: sets an explicit job UUID instead of generating a new UUIDv7.
//   - WithMaxTasks: limits total task execution attempts before aborting the test (defaults to 1000).
//
// Returns: A *JobResult summarizing final job state, all task results, aggregated progress, and job caches.
func (tr *TestRunner) RunJob(ctx context.Context, root workflows.Task, options ...RunOption) *JobResult {
	tr.t.Helper()
	return tr.RunJobWithRoots(ctx, []workflows.Task{root}, options...)
}

// RunJobWithRoots executes one or more root tasks and their subtask DAGs sequentially in-process.
// Honors subtask dependencies, max_retries, optional branches, and the WithMaxTasks attempt guard.
//
// Parameters:
//   - ctx: Parent context passed into every task's Execute call.
//   - roots: Non-empty slice of root tasks to run in order.
//
// Options:
//   - WithJobID: sets an explicit job UUID instead of generating a new UUIDv7.
//   - WithMaxTasks: limits total task execution attempts before aborting the test (defaults to 1000).
//
// Returns: A *JobResult summarizing final job state, all task results, aggregated progress, and job caches.
func (tr *TestRunner) RunJobWithRoots(ctx context.Context, roots []workflows.Task, options ...RunOption) *JobResult {
	tr.t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	if len(roots) == 0 {
		tr.t.Fatalf("workflowtest.TestRunner.RunJobWithRoots: at least one root task must be provided")
	}

	cfg := runConfig{maxTasks: defaultMaxTasks}
	for _, opt := range options {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.maxTasks < 1 {
		tr.t.Fatalf("workflowtest.TestRunner.RunJobWithRoots: max tasks must be at least 1, got %d", cfg.maxTasks)
	}
	jobID := cfg.jobID
	if jobID == uuid.Nil {
		jobID = uuid.Must(uuid.NewV7())
	}

	preparedRoots := make([]preparedRun, len(roots))
	for i, root := range roots {
		meta := tr.prepareTaskOrFatal(ctx, root)
		preparedRoots[i] = preparedRun{
			meta:    meta,
			jobID:   jobID,
			cluster: tr.cluster,
		}
	}

	var results []*TaskResult
	executed := 0
	jobOK := true
	var firstErr error

	for _, root := range preparedRoots {
		if !jobOK {
			results = append(results, tr.skippedResult(root))
			continue
		}
		if err := ctx.Err(); err != nil {
			jobOK = false
			if firstErr == nil {
				firstErr = err
			}
			results = append(results, tr.skippedResult(root))
			continue
		}
		ok, err := tr.runJobSubtree(ctx, root, cfg.maxTasks, &results, &executed)
		if !ok {
			jobOK = false
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	state := job.Completed
	if !jobOK {
		state = job.Failed
	}
	return &JobResult{
		JobID:    jobID,
		State:    state,
		Tasks:    results,
		Progress: aggregateProgress(results),
		Err:      firstErr,
		caches:   tr.caches,
	}
}

type preparedRun struct {
	meta       workflowbridge.TaskMetadata
	jobID      uuid.UUID
	workflowID uuid.UUID
	cluster    string
	maxRetries int64
	optional   bool
}

func validateRunnerConfig(t testing.TB, cfg *runnerConfig) {
	t.Helper()
	if cfg.disableCache && len(cfg.caches) > 0 {
		t.Fatalf("workflowtest.NewTestRunner: WithDisableCache cannot be combined with WithCache or WithNamedCache")
	}
	if cfg.storage != nil && cfg.storageClient != nil {
		t.Fatalf("workflowtest.NewTestRunner: WithStorage and WithStorageClient cannot be combined")
	}
	if cfg.datasets != nil && cfg.datasetsClient != nil {
		t.Fatalf("workflowtest.NewTestRunner: WithDatasets and WithDatasetsClient cannot be combined")
	}
	if cfg.jobs != nil && cfg.jobsClient != nil {
		t.Fatalf("workflowtest.NewTestRunner: WithJobs and WithJobsClient cannot be combined")
	}
}

func (tr *TestRunner) initClients(t testing.TB, cfg *runnerConfig) {
	t.Helper()

	switch {
	case cfg.storage != nil:
		tr.storage = cfg.storage
		tr.storageClient = cfg.storage.Client()
	case cfg.storageClient != nil:
		tr.storageClient = cfg.storageClient
	default:
		s, err := NewStorage()
		if err != nil {
			t.Fatalf("workflowtest.NewTestRunner: create default storage: %v", err)
		}
		tr.storage = s
		tr.ownsStorage = true
		tr.storageClient = s.Client()
	}

	switch {
	case cfg.datasets != nil:
		tr.datasets = cfg.datasets
		tr.datasetsClient = cfg.datasets.Client()
	case cfg.datasetsClient != nil:
		tr.datasetsClient = cfg.datasetsClient
	default:
		tr.datasets = NewDatasets()
		tr.datasetsClient = tr.datasets.Client()
	}

	switch {
	case cfg.jobs != nil:
		tr.jobs = cfg.jobs
		tr.jobsClient = runnerJobsClient{Jobs: cfg.jobs, resolve: tr.resolveStorageLocation}
	case cfg.jobsClient != nil:
		tr.jobsClient = cfg.jobsClient
	default:
		tr.jobs = NewJobs()
		tr.jobsClient = runnerJobsClient{Jobs: tr.jobs, resolve: tr.resolveStorageLocation}
	}
}

func (tr *TestRunner) initCaches(t testing.TB, cfg *runnerConfig) {
	t.Helper()
	if cfg.disableCache {
		return
	}
	targets := make(map[string]cache.Target)
	if len(cfg.caches) == 0 {
		targets[cache.DefaultName] = cache.Memory()
	} else {
		for _, spec := range cfg.caches {
			if _, dup := targets[spec.name]; dup {
				t.Fatalf("workflowtest.NewTestRunner: duplicate cache name %q", spec.name)
			}
			targets[spec.name] = spec.target
		}
	}
	cacheReg, err := cache.NewRegistry(targets, tr.storageClient)
	if err != nil {
		t.Fatalf("workflowtest.NewTestRunner: invalid cache configuration: %v", err)
	}
	tr.caches = cacheReg
}

func (tr *TestRunner) resolveStorageLocation(ctx context.Context, slug string) (uuid.UUID, error) {
	if tr.storage != nil {
		if !storage.ValidLocationSlug(slug) {
			return uuid.Nil, fmt.Errorf("invalid storage location slug %q", slug)
		}
		return tr.storage.registerSlug(slug), nil
	}
	if tr.storageClient != nil {
		loc, err := tr.storageClient.Get(ctx, slug)
		if err != nil {
			return uuid.Nil, err
		}
		return loc.ID, nil
	}
	return syntheticLocationID(slug), nil
}

func (tr *TestRunner) prepareTaskOrFatal(ctx context.Context, task workflows.Task) workflowbridge.TaskMetadata {
	tr.t.Helper()
	meta, err := workflowbridge.PrepareTask(task, func(slug string) (uuid.UUID, error) {
		return tr.resolveStorageLocation(ctx, slug)
	})
	if err != nil {
		tr.t.Fatalf("workflowtest: invalid or non-serializable task %T: %v", task, err)
	}
	tr.checkRegisteredOrFatal(meta.Name, meta.Version)
	return meta
}

func (tr *TestRunner) checkRegisteredOrFatal(name, version string) any {
	tr.t.Helper()
	if tr.registry == nil {
		return nil
	}
	protoTask, ok := tr.registry.Lookup(name, version)
	if !ok {
		tr.t.Fatalf("workflowtest: task %q (%s) is not registered on this TestRunner", name, version)
	}
	return protoTask
}

func (tr *TestRunner) decodeExecutableOrFatal(run preparedRun) workflows.ExecutableTask {
	tr.t.Helper()
	protoTask := tr.checkRegisteredOrFatal(run.meta.Name, run.meta.Version)
	decoded, err := workflowbridge.UnmarshalTask(protoTask, run.meta.SubmittedType, run.meta.Input, true)
	if err != nil {
		tr.t.Fatalf("workflowtest: failed to deserialize task %q (%s): %v", run.meta.Name, run.meta.Version, err)
	}
	execTask, ok := decoded.(workflows.ExecutableTask)
	if !ok {
		tr.t.Fatalf("workflowtest: task %q (%s) of type %T does not implement workflows.ExecutableTask", run.meta.Name, run.meta.Version, decoded)
	}
	return execTask
}

func (tr *TestRunner) runTaskAttempts(ctx context.Context, run preparedRun, executed *int, maxTasks int) *TaskResult {
	tr.t.Helper()

	maxRetries := max(run.maxRetries, 0)
	sink := &logSink{}
	captureCtx := withLogSink(ctx, sink)
	taskID := uuid.Must(uuid.NewV7())
	cluster := run.cluster
	if cluster == "" {
		cluster = tr.cluster
	}

	var (
		lastTask    workflows.ExecutableTask
		lastOutcome workflowbridge.ExecutionOutcome
		attempts    int
	)

	for retry := int64(0); ; retry++ {
		if executed != nil {
			if *executed >= maxTasks {
				tr.t.Fatalf("workflowtest: exceeded max tasks limit (%d) while executing job %s; check for unbounded recursive subtask submission or raise WithMaxTasks", maxTasks, run.jobID)
			}
			*executed++
		}
		attempts++
		execTask := tr.decodeExecutableOrFatal(run)
		lastTask = execTask
		lastOutcome = workflowbridge.Execute(captureCtx, workflowbridge.ContextConfig{
			JobID:      run.jobID,
			TaskID:     taskID,
			WorkflowID: run.workflowID,
			Cluster:    cluster,
			RetryCount: retry,
			Display:    run.meta.Display,
			Name:       run.meta.Name,
			Version:    run.meta.Version,
			Input:      run.meta.Input,
			Datasets:   tr.datasetsClient,
			Storage:    tr.storageClient,
			Jobs:       tr.jobsClient,
			Caches:     tr.caches,
			Tracer:     tr.tracer,
		}, execTask)
		if lastOutcome.Err == nil || retry >= maxRetries || ctx.Err() != nil {
			break
		}
	}

	state := workflows.TaskComputed
	if lastOutcome.Err != nil {
		if run.optional {
			state = workflows.TaskFailedOptional
		} else {
			state = workflows.TaskFailed
		}
	}

	var subtasks []SubmittedTask
	if lastOutcome.Err == nil && len(lastOutcome.Subtasks) > 0 {
		subtasks = tr.decodeSubtasks(lastOutcome.Subtasks)
	}

	return &TaskResult{
		Task:     lastTask,
		State:    state,
		Subtasks: subtasks,
		Progress: progressFromBridge(lastOutcome.Progress),
		Display:  lastOutcome.Display,
		Logs:     sink.snapshot(),
		Attempts: attempts,
		Err:      lastOutcome.Err,
	}
}

func (tr *TestRunner) decodeSubtasks(raw []workflowbridge.SubmittedSubtask) []SubmittedTask {
	tr.t.Helper()
	subtasks := make([]SubmittedTask, len(raw))
	for i, sub := range raw {
		protoTask := tr.checkRegisteredOrFatal(sub.Name, sub.Version)
		decoded, err := workflowbridge.UnmarshalTask(protoTask, sub.SubmittedType, sub.Input, false)
		if err != nil {
			tr.t.Fatalf("workflowtest: failed to round-trip subtask %d (%s %s): %v", i, sub.Name, sub.Version, err)
		}
		deps := make([]int, len(sub.Dependencies))
		for j, dep := range sub.Dependencies {
			deps[j] = int(dep)
		}
		subtasks[i] = SubmittedTask{
			Task:          decoded.(workflows.Task),
			Dependencies:  deps,
			Cluster:       sub.ClusterSlug,
			MaxRetries:    sub.MaxRetries,
			Optional:      sub.Optional,
			rawInput:      sub.Input,
			name:          sub.Name,
			version:       sub.Version,
			display:       sub.Display,
			workflow:      sub.WorkflowID,
			submittedType: sub.SubmittedType,
		}
	}
	return subtasks
}

func (tr *TestRunner) skippedResult(run preparedRun) *TaskResult {
	tr.t.Helper()
	execTask := tr.decodeExecutableOrFatal(run)
	return &TaskResult{
		Task:     execTask,
		State:    workflows.TaskSkipped,
		Display:  run.meta.Display,
		Attempts: 0,
	}
}

func (tr *TestRunner) runJobSubtree(
	ctx context.Context,
	run preparedRun,
	maxTasks int,
	results *[]*TaskResult,
	executed *int,
) (bool, error) {
	tr.t.Helper()

	res := tr.runTaskAttempts(ctx, run, executed, maxTasks)
	*results = append(*results, res)

	if res.State != workflows.TaskComputed {
		return false, res.Err
	}

	subtreeFailed := false
	var firstErr error

	for _, sub := range res.Subtasks {
		childRun := preparedRun{
			meta: workflowbridge.TaskMetadata{
				Name:          sub.name,
				Version:       sub.version,
				Display:       sub.display,
				Input:         sub.rawInput,
				SubmittedType: sub.submittedType,
			},
			jobID:      run.jobID,
			workflowID: sub.workflow,
			cluster:    sub.Cluster,
			maxRetries: sub.MaxRetries,
			optional:   run.optional || sub.Optional,
		}

		if subtreeFailed || ctx.Err() != nil {
			if !subtreeFailed && firstErr == nil {
				firstErr = ctx.Err()
				subtreeFailed = true
			}
			*results = append(*results, tr.skippedResult(childRun))
			continue
		}

		childOK, childErr := tr.runJobSubtree(ctx, childRun, maxTasks, results, executed)
		if !childOK && (!sub.Optional || ctx.Err() != nil) {
			subtreeFailed = true
			if firstErr == nil {
				firstErr = childErr
			}
		}
	}

	return !subtreeFailed, firstErr
}

func progressFromBridge(updates []workflowbridge.ProgressUpdate) []*workflows.ProgressIndicator {
	if len(updates) == 0 {
		return nil
	}
	out := make([]*workflows.ProgressIndicator, len(updates))
	for i, u := range updates {
		out[i] = &workflows.ProgressIndicator{
			Label: u.Label,
			Total: u.Total,
			Done:  u.Done,
		}
	}
	return out
}

func aggregateProgress(results []*TaskResult) []*workflows.ProgressIndicator {
	totals := make(map[string]*workflows.ProgressIndicator)
	for _, res := range results {
		for _, p := range res.Progress {
			acc, ok := totals[p.Label]
			if !ok {
				totals[p.Label] = &workflows.ProgressIndicator{
					Label: p.Label,
					Total: p.Total,
					Done:  p.Done,
				}
				continue
			}
			acc.Total += p.Total
			acc.Done += p.Done
		}
	}
	if len(totals) == 0 {
		return nil
	}
	out := make([]*workflows.ProgressIndicator, 0, len(totals))
	for _, p := range totals {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *workflows.ProgressIndicator) int {
		return cmp.Compare(a.Label, b.Label)
	})
	return out
}
