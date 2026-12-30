package workflows

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/span"
	"github.com/tilebox/tilebox-go/internal/workflowbridge"
	obslogger "github.com/tilebox/tilebox-go/observability/logger"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
	"go.opentelemetry.io/otel/trace/noop"
)

func init() { //nolint:gochecknoinits // Registers internal workflowtest execution bridge without exporting test plumbing.
	workflowbridge.NewRegistry = func() workflowbridge.TaskRegistration {
		return &bridgeRegistry{
			runner: &TaskRunner{
				taskDefinitions: make(map[taskIdentifier]registeredTask),
			},
		}
	}
	workflowbridge.PrepareTask = bridgePrepareTask
	workflowbridge.UnmarshalTask = bridgeUnmarshalTask
	workflowbridge.Execute = bridgeExecute
	workflowbridge.NewContext = bridgeNewContext
	workflowbridge.RegisterLogHandler = func(handler slog.Handler) func() {
		defaultSlogFanout.add(handler)
		return func() {
			defaultSlogFanout.remove(handler)
		}
	}
}

type bridgeRegistry struct {
	runner *TaskRunner
}

func (r *bridgeRegistry) Register(task any) error {
	execTask, ok := task.(ExecutableTask)
	if !ok {
		return fmt.Errorf("task %T does not implement workflows.ExecutableTask", task)
	}
	return r.runner.registerTask(execTask)
}

func (r *bridgeRegistry) Lookup(name, version string) (any, bool) {
	reg, ok := r.runner.taskDefinitions[taskIdentifier{name: name, version: version}]
	if !ok {
		return nil, false
	}
	return reg.prototype, true
}

func bridgePrepareTask(task any, resolveLocation func(slug string) (uuid.UUID, error)) (workflowbridge.TaskMetadata, error) {
	if isNilValue(task) {
		return workflowbridge.TaskMetadata{}, errors.New("task cannot be nil")
	}
	t, ok := task.(Task)
	if !ok {
		return workflowbridge.TaskMetadata{}, fmt.Errorf("task %T does not implement workflows.Task", task)
	}
	prepared, err := prepareSubmittedTask(t)
	if err != nil {
		return workflowbridge.TaskMetadata{}, err
	}
	input, err := prepared.finalize(resolveLocation)
	if err != nil {
		return workflowbridge.TaskMetadata{}, err
	}
	return workflowbridge.TaskMetadata{
		Name:          prepared.identifier.Name(),
		Version:       prepared.identifier.Version(),
		Display:       prepared.identifier.Display(),
		Input:         input,
		SubmittedType: reflect.TypeOf(unwrapTriggeredTask(task)),
	}, nil
}

func bridgeUnmarshalTask(prototype any, fallbackType reflect.Type, input []byte, wantExecutable bool) (any, error) {
	var rt reflect.Type
	if !isNilValue(prototype) {
		rt = reflect.TypeOf(prototype)
	} else {
		rt = fallbackType
	}
	if rt == nil {
		return nil, errors.New("cannot unmarshal task without a concrete prototype")
	}

	wasValue := false
	if rt.Kind() == reflect.Struct {
		wasValue = true
		rt = reflect.PointerTo(rt)
	}
	if rt.Kind() != reflect.Pointer || rt.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("task %s must be a struct or pointer to a struct", rt)
	}

	freshVal := reflect.New(rt.Elem())
	freshTask := freshVal.Interface()
	embed, err := findAutomationEmbed(freshTask)
	if err != nil {
		return nil, err
	}
	if err := unmarshalTaskInput(freshTask, embed, input); err != nil {
		return nil, err
	}
	if wasValue {
		val := freshVal.Elem().Interface()
		if wantExecutable {
			if _, ok := val.(ExecutableTask); !ok {
				if _, ptrOK := freshTask.(ExecutableTask); ptrOK {
					return freshTask, nil
				}
			}
		}
		return val, nil
	}
	return freshTask, nil
}

func unwrapTriggeredTask(task any) any {
	switch t := task.(type) {
	case automation.TriggeredTask:
		return t.Task
	case *automation.TriggeredTask:
		if t != nil {
			return t.Task
		}
	}
	return task
}

func buildBridgeRunner(cfg workflowbridge.ContextConfig) (*TaskRunner, *workflowsv1.Task) {
	var jobsClient JobClient
	if cfg.Jobs != nil {
		jobsClient, _ = cfg.Jobs.(JobClient)
	}
	tracer := cfg.Tracer
	if tracer == nil {
		tracer = noop.NewTracerProvider().Tracer(otelTracerName)
	}
	runner := &TaskRunner{
		cluster: cfg.Cluster,
		tracer:  tracer,
		caches:  cfg.Caches,
		clients: taskClients{
			datasets: cfg.Datasets,
			storage:  cfg.Storage,
			jobs:     jobsClient,
		}.normalized(),
	}

	ident := workflowsv1.TaskIdentifier_builder{
		Name:    cfg.Name,
		Version: cfg.Version,
	}.Build()
	if cfg.WorkflowID != uuid.Nil {
		ident.SetWorkflowId(tileboxv1.NewUUID(cfg.WorkflowID))
	}
	display := cfg.Display
	protoTask := workflowsv1.Task_builder{
		Id:         tileboxv1.NewUUID(cfg.TaskID),
		Identifier: ident,
		Input:      cfg.Input,
		Display:    &display,
		Job: workflowsv1.Job_builder{
			Id: tileboxv1.NewUUID(cfg.JobID),
		}.Build(),
		RetryCount: cfg.RetryCount,
	}.Build()
	return runner, protoTask
}

func attachTaskExecutionContext(ctx context.Context, runner *TaskRunner, protoTask *workflowsv1.Task, taskID uuid.UUID) (context.Context, *taskExecutionContext) {
	execCtx := runner.withTaskExecutionContext(ctx, protoTask)
	taskExec := getTaskExecutionContext(execCtx)
	if taskID != uuid.Nil {
		execCtx = obslogger.ContextWithSlogAttributes(execCtx, slog.String("task_id", taskID.String()))
	}
	return execCtx, taskExec
}

func bridgeNewContext(ctx context.Context, cfg workflowbridge.ContextConfig) context.Context {
	runner, protoTask := buildBridgeRunner(cfg)
	execCtx, _ := attachTaskExecutionContext(ctx, runner, protoTask, cfg.TaskID)
	return execCtx
}

func bridgeExecute(ctx context.Context, cfg workflowbridge.ContextConfig, task any) workflowbridge.ExecutionOutcome {
	execTask, ok := task.(ExecutableTask)
	if !ok {
		return workflowbridge.ExecutionOutcome{
			Display: cfg.Display,
			Err:     fmt.Errorf("task %T does not implement workflows.ExecutableTask", task),
		}
	}

	runner, protoTask := buildBridgeRunner(cfg)
	rootTracer := taskTracer{delegate: runner.tracer, taskID: cfg.TaskID}

	var outcome workflowbridge.ExecutionOutcome
	_, _ = span.StartJobSpan(ctx, rootTracer, fmt.Sprintf("task/%s", cfg.Name), protoTask.GetJob(), func(spanCtx context.Context) (*taskExecutionContext, error) {
		execCtx, taskExec := attachTaskExecutionContext(spanCtx, runner, protoTask, cfg.TaskID)

		var execErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					execErr = fmt.Errorf("task panicked: %v", r)
				}
			}()
			execErr = execTask.Execute(execCtx)
		}()

		outcome.Display = taskExec.getDisplay()
		outcome.Progress = collectBridgeProgress(taskExec)
		outcome.Err = execErr
		if execErr == nil {
			outcome.Subtasks = collectBridgeSubtasks(taskExec)
		}
		return taskExec, execErr
	})
	return outcome
}

func collectBridgeProgress(taskExec *taskExecutionContext) []workflowbridge.ProgressUpdate {
	raw := taskExec.getProgressUpdates()
	if len(raw) == 0 {
		return nil
	}
	updates := make([]workflowbridge.ProgressUpdate, len(raw))
	for i, p := range raw {
		updates[i] = workflowbridge.ProgressUpdate{
			Label: p.GetLabel(),
			Total: p.GetTotal(),
			Done:  p.GetDone(),
		}
	}
	slices.SortFunc(updates, func(a, b workflowbridge.ProgressUpdate) int {
		return cmp.Compare(a.Label, b.Label)
	})
	return updates
}

func collectBridgeSubtasks(taskExec *taskExecutionContext) []workflowbridge.SubmittedSubtask {
	taskExec.subtasksMutex.Lock()
	defer taskExec.subtasksMutex.Unlock()
	if len(taskExec.subtasks) == 0 {
		return nil
	}
	out := make([]workflowbridge.SubmittedSubtask, len(taskExec.subtasks))
	for i, sub := range taskExec.subtasks {
		out[i] = workflowbridge.SubmittedSubtask{
			SubmittedType: sub.submittedType,
			ClusterSlug:   sub.clusterSlug,
			Name:          sub.identifier.Name(),
			Version:       sub.identifier.Version(),
			Display:       sub.identifier.Display(),
			WorkflowID:    sub.workflowID,
			Input:         slices.Clone(sub.input),
			Dependencies:  slices.Clone(sub.dependencies),
			MaxRetries:    sub.maxRetries,
			Optional:      sub.optional,
		}
	}
	return out
}
