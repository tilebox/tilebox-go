package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"go.opentelemetry.io/otel/trace/noop"
)

type taskInfoHookKey struct{}

type taskInfoHook func(ctx context.Context) error

func withTaskInfoHook(ctx context.Context, hook taskInfoHook) context.Context {
	return context.WithValue(ctx, taskInfoHookKey{}, hook)
}

type taskInfoTestTask struct {
	Label string `json:"label"`
}

func (t *taskInfoTestTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(taskInfoHookKey{}).(taskInfoHook); ok && hook != nil {
		return hook(ctx)
	}
	if t.Label != "" {
		SetTaskDisplay(ctx, t.Label)
	}
	return nil
}

func makeDetailedWorkflowTask(t *testing.T, taskID, jobID, workflowID uuid.UUID, display *string, retryCount int64, task Task) *workflowsv1.Task {
	t.Helper()
	input, err := json.Marshal(task)
	require.NoError(t, err)
	id := identifierFromTask(task)
	identBuilder := workflowsv1.TaskIdentifier_builder{
		Name:    id.Name(),
		Version: id.Version(),
	}
	if workflowID != uuid.Nil {
		identBuilder.WorkflowId = tileboxv1.NewUUID(workflowID)
	}
	return workflowsv1.Task_builder{
		Id:         tileboxv1.NewUUID(taskID),
		Display:    display,
		Identifier: identBuilder.Build(),
		Input:      input,
		Job: workflowsv1.Job_builder{
			Id: tileboxv1.NewUUID(jobID),
		}.Build(),
		RetryCount: retryCount,
	}.Build()
}

func TestTaskRunner_GetTaskInfoAndDisplayEndToEnd(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("")
	runner, err := newTaskRunner(t.Context(), mockTaskService{}, &clusterClient{service: &mockClusterService{}}, tracer)
	require.NoError(t, err)
	defer func() { require.NoError(t, runner.Close()) }()

	require.NoError(t, runner.RegisterTasks(&taskInfoTestTask{}))

	t.Run("scoped task reads full TaskInfo and updates display without mutating input task", func(t *testing.T) {
		taskID := uuid.New()
		jobID := uuid.Must(uuid.NewV7())
		workflowID := uuid.New()
		initialDisplay := "initial-label"

		var gotInfo TaskInfo
		var displayBefore, displayAfter string

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			gotInfo = GetTaskInfo(ctx)
			displayBefore = TaskDisplay(ctx)
			SetTaskDisplay(ctx, displayBefore+" -> validated")
			displayAfter = TaskDisplay(ctx)
			return nil
		})

		rawTask := makeDetailedWorkflowTask(t, taskID, jobID, workflowID, &initialDisplay, 2, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())

		assert.Equal(t, TaskInfo{
			JobID:      jobID,
			TaskID:     taskID,
			WorkflowID: workflowID,
			Cluster:    "default-5GGzdzBZEA3oeD",
			RetryCount: 2,
		}, gotInfo)
		assert.Equal(t, "initial-label", displayBefore)
		assert.Equal(t, "initial-label -> validated", displayAfter)
		assert.Equal(t, "initial-label -> validated", resp.GetComputedTask().GetDisplay())
		assert.Equal(t, "initial-label", rawTask.GetDisplay(), "ExecuteTask must not mutate input task protobuf")
	})

	t.Run("unscoped task has nil WorkflowID and clearing display to empty string sticks", func(t *testing.T) {
		taskID := uuid.New()
		jobID := uuid.Must(uuid.NewV7())
		initialDisplay := "non-empty"

		var gotInfo TaskInfo
		var displayAfterClear string

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			gotInfo = GetTaskInfo(ctx)
			SetTaskDisplay(ctx, "")
			displayAfterClear = TaskDisplay(ctx)
			return nil
		})

		rawTask := makeDetailedWorkflowTask(t, taskID, jobID, uuid.Nil, &initialDisplay, 0, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())

		assert.Equal(t, uuid.Nil, gotInfo.WorkflowID)
		assert.Empty(t, displayAfterClear)
		assert.Empty(t, resp.GetComputedTask().GetDisplay())
	})

	t.Run("failed task preserves updated display label", func(t *testing.T) {
		taskID := uuid.New()
		jobID := uuid.Must(uuid.NewV7())
		initialDisplay := "taskInfoTestTask"

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			SetTaskDisplay(ctx, "Validate S2A_123")
			return errors.New("boom")
		})

		rawTask := makeDetailedWorkflowTask(t, taskID, jobID, uuid.Nil, &initialDisplay, 1, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetFailedTask())
		assert.Contains(t, resp.GetFailedTask().GetDisplay(), "Validate S2A_123")
		assert.Equal(t, "taskInfoTestTask", rawTask.GetDisplay())
	})

	t.Run("panicking task preserves updated display label", func(t *testing.T) {
		taskID := uuid.New()
		jobID := uuid.Must(uuid.NewV7())
		initialDisplay := "taskInfoTestTask"

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			SetTaskDisplay(ctx, "Before panic")
			panic("unexpected crash")
		})

		rawTask := makeDetailedWorkflowTask(t, taskID, jobID, uuid.Nil, &initialDisplay, 0, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetFailedTask())
		assert.Contains(t, resp.GetFailedTask().GetDisplay(), "Before panic")
		assert.Contains(t, resp.GetFailedTask().GetDisplay(), "unexpected crash")
		assert.Equal(t, "taskInfoTestTask", rawTask.GetDisplay())
	})

	t.Run("interrupted task carries updated display label on TaskExecutionError", func(t *testing.T) {
		taskID := uuid.New()
		jobID := uuid.Must(uuid.NewV7())
		initialDisplay := "taskInfoTestTask"

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			SetTaskDisplay(ctx, "Interrupted scene")
			return ErrTaskInterrupted
		})

		rawTask := makeDetailedWorkflowTask(t, taskID, jobID, uuid.Nil, &initialDisplay, 0, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.ErrorIs(t, execErr, ErrTaskInterrupted)
		assert.Nil(t, resp)

		failedReq := failedTaskFromError(rawTask, execErr)
		assert.Contains(t, failedReq.GetDisplay(), "Interrupted scene")
		assert.False(t, failedReq.GetWasWorkflowError())
		assert.Equal(t, "taskInfoTestTask", rawTask.GetDisplay())
	})

	t.Run("unchanged display preserves unset protobuf presence", func(t *testing.T) {
		rawTask := makeDetailedWorkflowTask(t, uuid.New(), uuid.New(), uuid.Nil, nil, 0, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(t.Context(), rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())
		assert.False(t, rawTask.HasDisplay())
		assert.Empty(t, resp.GetComputedTask().GetDisplay())
	})
}

func TestTaskInfoAndDisplay_OutsideTaskContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "background context", ctx: context.Background()},
		{name: "nil context", ctx: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, TaskInfo{}, GetTaskInfo(tc.ctx))
			assert.Empty(t, TaskDisplay(tc.ctx))
			assert.NotPanics(t, func() {
				SetTaskDisplay(tc.ctx, "ignored")
			})
			assert.Empty(t, TaskDisplay(tc.ctx))
		})
	}
}

func TestWithTaskInfo_InjectAndOverride(t *testing.T) {
	injected := TaskInfo{
		JobID:      uuid.New(),
		TaskID:     uuid.New(),
		WorkflowID: uuid.New(),
		Cluster:    "gpu-eu",
		RetryCount: 3,
	}

	t.Run("standalone unit test without TaskRunner", func(t *testing.T) {
		ctx := WithTaskInfo(t.Context(), injected)
		assert.Equal(t, injected, GetTaskInfo(ctx))

		// SetTaskDisplay remains a safe no-op outside a runner context.
		task := &taskInfoTestTask{Label: "unit-label"}
		require.NoError(t, task.Execute(ctx))
	})

	t.Run("overrides active TaskRunner metadata and zero value clears it", func(t *testing.T) {
		tracer := noop.NewTracerProvider().Tracer("")
		runner, err := newTaskRunner(t.Context(), mockTaskService{}, &clusterClient{service: &mockClusterService{}}, tracer)
		require.NoError(t, err)
		defer func() { require.NoError(t, runner.Close()) }()
		require.NoError(t, runner.RegisterTasks(&taskInfoTestTask{}))

		runnerJobID := uuid.New()
		runnerTaskID := uuid.New()

		execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
			base := GetTaskInfo(ctx)
			assert.Equal(t, runnerJobID, base.JobID)
			assert.Equal(t, runnerTaskID, base.TaskID)

			overridden := WithTaskInfo(ctx, injected)
			assert.Equal(t, injected, GetTaskInfo(overridden))

			cleared := WithTaskInfo(ctx, TaskInfo{})
			assert.Equal(t, TaskInfo{}, GetTaskInfo(cleared))

			// Parent context remains untouched.
			assert.Equal(t, base, GetTaskInfo(ctx))

			// Spoofing TaskInfo must not affect SubmitSubtask workflow scope or default cluster.
			_, subErr := SubmitSubtask(overridden, &taskInfoTestTask{Label: "child"})
			return subErr
		})

		realWorkflowID := uuid.New()
		rawTask := makeDetailedWorkflowTask(t, runnerTaskID, runnerJobID, realWorkflowID, nil, 0, &taskInfoTestTask{})
		resp, execErr := runner.ExecuteTask(execCtx, rawTask)
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())

		subtasks := resp.GetComputedTask().GetSubTasks()
		require.NotNil(t, subtasks)
		require.Len(t, subtasks.GetIdentifierLookup(), 1)
		assert.Equal(t, realWorkflowID, subtasks.GetIdentifierLookup()[0].GetWorkflowId().AsUUID())
		assert.Equal(t, []string{"default-5GGzdzBZEA3oeD"}, subtasks.GetClusterSlugLookup())
	})
}

func TestTaskInfoAndDisplay_ConcurrentAccess(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("")
	runner, err := newTaskRunner(t.Context(), mockTaskService{}, &clusterClient{service: &mockClusterService{}}, tracer)
	require.NoError(t, err)
	defer func() { require.NoError(t, runner.Close()) }()
	require.NoError(t, runner.RegisterTasks(&taskInfoTestTask{}))

	jobID := uuid.New()
	taskID := uuid.New()
	initial := "start"

	execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				for j := range 20 {
					info := GetTaskInfo(ctx)
					assert.Equal(t, jobID, info.JobID)
					assert.Equal(t, taskID, info.TaskID)
					SetTaskDisplay(ctx, fmt.Sprintf("worker-%d-%d", i, j))
					_ = TaskDisplay(ctx)
				}
			})
		}
		wg.Wait()
		SetTaskDisplay(ctx, "final-label")
		return nil
	})

	rawTask := makeDetailedWorkflowTask(t, taskID, jobID, uuid.Nil, &initial, 0, &taskInfoTestTask{})
	resp, execErr := runner.ExecuteTask(execCtx, rawTask)
	require.NoError(t, execErr)
	require.NotNil(t, resp.GetComputedTask())
	assert.Equal(t, "final-label", resp.GetComputedTask().GetDisplay())
}

func TestSetTaskDisplay_ConcurrentWithInterruptActiveTask(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("")
	runner, err := newTaskRunner(t.Context(), &requestErrorTaskService{}, &clusterClient{service: &mockClusterService{}}, tracer)
	require.NoError(t, err)
	defer func() { require.NoError(t, runner.Close()) }()
	require.NoError(t, runner.RegisterTasks(&taskInfoTestTask{}))

	started := make(chan struct{})
	release := make(chan struct{})
	initial := "initial"
	rawTask := makeDetailedWorkflowTask(t, uuid.New(), uuid.New(), uuid.Nil, &initial, 0, &taskInfoTestTask{})

	execCtx := withTaskInfoHook(t.Context(), func(ctx context.Context) error {
		close(started)
		SetTaskDisplay(ctx, "updated-during-interrupt")
		<-release
		return nil
	})

	var wg sync.WaitGroup
	var execResp *workflowsv1.ExecuteTaskResponse
	var execErr error
	wg.Go(func() {
		execResp, execErr = runner.pollingRunner.executeTask(execCtx, rawTask)
	})

	<-started
	// Concurrently interrupt while ExecuteTask is finishing; rawTask must never be mutated.
	close(release)
	require.NoError(t, runner.pollingRunner.InterruptActiveTask(t.Context()))
	wg.Wait()

	require.NoError(t, execErr)
	require.NotNil(t, execResp.GetComputedTask())
	assert.Equal(t, "updated-during-interrupt", execResp.GetComputedTask().GetDisplay())
	assert.Equal(t, "initial", rawTask.GetDisplay())
}
