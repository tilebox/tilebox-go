package workflows

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestPollingTaskRunnerPreservesWorkflowScopes(t *testing.T) {
	workflowA, workflowB, taskID := uuid.New(), uuid.New(), uuid.New()
	identifiers := []*workflowsv1.TaskIdentifier{
		workflowsv1.TaskIdentifier_builder{Name: "Process", Version: "v1.3", WorkflowId: tileboxv1.NewUUID(workflowA)}.Build(),
		workflowsv1.TaskIdentifier_builder{Name: "Process", Version: "v1.3", WorkflowId: tileboxv1.NewUUID(workflowB)}.Build(),
		workflowsv1.TaskIdentifier_builder{Name: "Process", Version: "v1.3"}.Build(),
	}
	task := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID), Identifier: identifiers[0],
		State: workflowsv1.TaskState_TASK_STATE_RUNNING,
		Lease: workflowsv1.TaskLease_builder{
			Lease: durationpb.New(5 * time.Minute), RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	computed := workflowsv1.ComputedTask_builder{
		Id: tileboxv1.NewUUID(taskID),
		SubTasks: workflowsv1.TaskSubmissions_builder{
			IdentifierLookup: identifiers, ClusterSlugLookup: []string{"default"}, DisplayLookup: []string{"Process"},
			TaskGroups: []*workflowsv1.TaskSubmissionGroup{workflowsv1.TaskSubmissionGroup_builder{
				Inputs:             [][]byte{[]byte("a"), []byte("b"), []byte("unscoped")},
				IdentifierPointers: []uint64{0, 1, 2}, ClusterSlugPointers: []uint64{0, 0, 0}, DisplayPointers: []uint64{0, 0, 0},
				MaxRetriesValues: []int64{0, 0, 0}, OptionalValues: []bool{false, false, false},
			}.Build()},
		}.Build(),
	}.Build()
	wantTask, wantComputed := proto.CloneOf(task), proto.CloneOf(computed)
	service := &requestErrorTaskService{nextTask: task}
	executor := &failedResponseExecutor{
		identifiers: identifiers,
		response:    workflowsv1.ExecuteTaskResponse_builder{ComputedTask: computed}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.New(slog.DiscardHandler))
	require.NoError(t, runner.RunAll(t.Context()))
	require.NotEmpty(t, service.nextTaskRequests)
	advertised := service.nextTaskRequests[0].GetIdentifiers()
	require.Len(t, advertised, 3)
	for i, identifier := range wantComputed.GetSubTasks().GetIdentifierLookup() {
		assert.True(t, proto.Equal(identifier, advertised[i]))
	}
	assert.True(t, proto.Equal(wantTask, executor.executedTask))
	require.Len(t, service.computedTasks, 1)
	assert.True(t, proto.Equal(wantComputed, service.computedTasks[0]), "polling must not resolve or drop child scopes")
}

func TestPollingTaskRunnerReportsExecutorReturnedFailedTaskAsIs(t *testing.T) {
	taskID := uuid.New()
	taskDisplay := "Python task"
	mockNextTask := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State:   workflowsv1.TaskState_TASK_STATE_RUNNING,
		Display: &taskDisplay,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	progressUpdates := []*workflowsv1.Progress{
		workflowsv1.Progress_builder{Label: "work", Total: 10, Done: 4}.Build(),
	}
	service := &mockMinimalTaskService{nextTask: mockNextTask}
	executor := &failedResponseExecutor{
		response: workflowsv1.ExecuteTaskResponse_builder{
			FailedTask: workflowsv1.TaskFailedRequest_builder{
				TaskId:           tileboxv1.NewUUID(taskID),
				Display:          "Python classified failure",
				WasWorkflowError: true,
				ProgressUpdates:  progressUpdates,
			}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())

	require.NoError(t, runner.RunAll(context.Background()))

	require.True(t, service.failed)
	require.Equal(t, "Python classified failure", service.failedDisplay)
	require.True(t, service.failedWasWorkflowError)
	require.Equal(t, progressUpdates, service.failedProgressUpdates)
}

func TestPollingTaskRunnerReportsComputedTaskRequestErrorAsWorkflowFailure(t *testing.T) {
	taskID := uuid.New()
	taskDisplay := "Python task"
	mockNextTask := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State:   workflowsv1.TaskState_TASK_STATE_RUNNING,
		Display: &taskDisplay,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	service := &requestErrorTaskService{
		nextTask:                mockNextTask,
		nextTaskComputedTaskErr: connect.NewError(connect.CodeInvalidArgument, "invalid computed task"),
	}
	executor := &failedResponseExecutor{
		response: workflowsv1.ExecuteTaskResponse_builder{
			ComputedTask: workflowsv1.ComputedTask_builder{
				Id:      tileboxv1.NewUUID(taskID),
				Display: taskDisplay,
			}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())

	require.NoError(t, runner.RunAll(context.Background()))

	require.Len(t, service.taskFailedRequests, 1)
	failedTask := service.taskFailedRequests[0]
	assert.Equal(t, taskID, failedTask.GetTaskId().AsUUID())
	assert.True(t, failedTask.GetWasWorkflowError())
	assert.Contains(t, failedTask.GetDisplay(), taskDisplay)
	assert.Contains(t, failedTask.GetDisplay(), "invalid computed task")
	assert.Empty(t, failedTask.GetProgressUpdates())
}

func TestPollingTaskRunnerDoesNotFailComputedTaskWhenCombinedNextTaskRequestIsInvalid(t *testing.T) {
	taskID := uuid.New()
	taskDisplay := "Python task"
	mockNextTask := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State:   workflowsv1.TaskState_TASK_STATE_RUNNING,
		Display: &taskDisplay,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	service := &requestErrorTaskService{
		nextTask:                      mockNextTask,
		nextTaskComputedAndRequestErr: connect.NewError(connect.CodeInvalidArgument, "invalid work request"),
	}
	executor := &failedResponseExecutor{
		response: workflowsv1.ExecuteTaskResponse_builder{
			ComputedTask: workflowsv1.ComputedTask_builder{
				Id:      tileboxv1.NewUUID(taskID),
				Display: taskDisplay,
			}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())

	require.NoError(t, runner.RunAll(context.Background()))

	assert.Empty(t, service.taskFailedRequests)
	require.Len(t, service.computedTasks, 1)
	assert.Equal(t, taskID, service.computedTasks[0].GetId().AsUUID())
}

func TestPollingTaskRunnerStopsAfterReportingPendingComputedTask(t *testing.T) {
	taskID := uuid.New()
	taskDisplay := "Python task"
	task := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State:   workflowsv1.TaskState_TASK_STATE_RUNNING,
		Display: &taskDisplay,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	service := &requestErrorTaskService{nextTask: task}
	executionStarted := make(chan struct{})
	finishExecution := make(chan struct{})
	executor := &blockingComputedResponseExecutor{
		executionStarted: executionStarted,
		finishExecution:  finishExecution,
		response: workflowsv1.ExecuteTaskResponse_builder{
			ComputedTask: workflowsv1.ComputedTask_builder{Id: tileboxv1.NewUUID(taskID), Display: taskDisplay}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runner.RunForever(ctx)
	}()

	<-executionStarted
	runner.StopRequestingNewTasks()
	close(finishExecution)

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		cancel()
		require.Fail(t, "runner did not stop after reporting its pending result")
	}
	require.Len(t, service.computedTasks, 1)
	assert.Equal(t, taskID, service.computedTasks[0].GetId().AsUUID())
	require.Len(t, service.nextTaskRequests, 2)
	assert.NotNil(t, service.nextTaskRequests[0])
	assert.Nil(t, service.nextTaskRequests[1])
}

func TestPollingTaskRunnerRetriesTaskFailedRequestErrorOnceAsWorkflowFailure(t *testing.T) {
	taskID := uuid.New()
	taskDisplay := "Python task"
	mockNextTask := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State:   workflowsv1.TaskState_TASK_STATE_RUNNING,
		Display: &taskDisplay,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	service := &requestErrorTaskService{
		nextTask: mockNextTask,
		taskFailedErrors: []error{
			connect.NewError(connect.CodeInvalidArgument, "invalid failed task request"),
		},
	}
	progressUpdates := []*workflowsv1.Progress{
		workflowsv1.Progress_builder{Label: "work", Total: 10, Done: 4}.Build(),
	}
	executor := &failedResponseExecutor{
		response: workflowsv1.ExecuteTaskResponse_builder{
			FailedTask: workflowsv1.TaskFailedRequest_builder{
				TaskId:           tileboxv1.NewUUID(taskID),
				Display:          "user defined display",
				WasWorkflowError: false,
				ProgressUpdates:  progressUpdates,
			}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())

	require.NoError(t, runner.RunAll(context.Background()))

	require.Len(t, service.taskFailedRequests, 2)
	assert.Equal(t, "user defined display", service.taskFailedRequests[0].GetDisplay())
	assert.True(t, service.taskFailedRequests[0].GetWasWorkflowError())
	assert.Equal(t, progressUpdates, service.taskFailedRequests[0].GetProgressUpdates())
	assert.NotContains(t, service.taskFailedRequests[1].GetDisplay(), "user defined display")
	assert.Contains(t, service.taskFailedRequests[1].GetDisplay(), "invalid failed task request")
	assert.True(t, service.taskFailedRequests[1].GetWasWorkflowError())
	assert.Empty(t, service.taskFailedRequests[1].GetProgressUpdates())
}

func TestPollingTaskRunnerStopsRetryingTaskFailedAfterSecondRequestError(t *testing.T) {
	taskID := uuid.New()
	mockNextTask := workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "python.Task",
			Version: "v1.0",
		}.Build(),
		State: workflowsv1.TaskState_TASK_STATE_RUNNING,
		Lease: workflowsv1.TaskLease_builder{
			Lease:                             durationpb.New(5 * time.Minute),
			RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
		}.Build(),
	}.Build()
	service := &requestErrorTaskService{
		nextTask: mockNextTask,
		taskFailedErrors: []error{
			connect.NewError(connect.CodeInvalidArgument, "invalid failed task request"),
			connect.NewError(connect.CodeInvalidArgument, "still invalid"),
		},
	}
	executor := &failedResponseExecutor{
		response: workflowsv1.ExecuteTaskResponse_builder{
			FailedTask: workflowsv1.TaskFailedRequest_builder{
				TaskId:  tileboxv1.NewUUID(taskID),
				Display: "user defined display",
			}.Build(),
		}.Build(),
	}
	runner := NewPollingTaskRunner(service, "default", executor, slog.Default())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	require.NoError(t, runner.RunAll(ctx))

	require.Len(t, service.taskFailedRequests, 2)
	assert.Equal(t, "user defined display", service.taskFailedRequests[0].GetDisplay())
	assert.NotContains(t, service.taskFailedRequests[1].GetDisplay(), "user defined display")
}

func TestPollingTaskRunnerResetsTaskFailedAfterMaxRetryableErrors(t *testing.T) {
	taskID := uuid.New()
	var logs bytes.Buffer
	service := &requestErrorTaskService{
		taskFailedErrors: []error{
			connect.NewError(connect.CodeUnavailable, "unavailable 1"),
			connect.NewError(connect.CodeUnavailable, "unavailable 2"),
			connect.NewError(connect.CodeUnavailable, "unavailable 3"),
		},
	}
	runner := NewPollingTaskRunner(service, "default", &failedResponseExecutor{}, slog.New(slog.NewTextHandler(&logs, nil)))
	pending := pendingReport{
		result: workflowsv1.ExecuteTaskResponse_builder{
			FailedTask: workflowsv1.TaskFailedRequest_builder{
				TaskId:  tileboxv1.NewUUID(taskID),
				Display: "task failed",
			}.Build(),
		}.Build(),
	}

	var outcome reportOutcome
	pending, outcome = runner.reportPendingFailure(context.Background(), context.Background(), pending)
	assert.Equal(t, reportRetryLater, outcome)
	pending, outcome = runner.reportPendingFailure(context.Background(), context.Background(), pending)
	assert.Equal(t, reportRetryLater, outcome)
	_, outcome = runner.reportPendingFailure(context.Background(), context.Background(), pending)
	assert.Equal(t, reportResetRunner, outcome)
	require.Len(t, service.taskFailedRequests, maxTaskFailedRetries)
	assert.Equal(t, 2, strings.Count(logs.String(), "level=WARN"))
	assert.Equal(t, 1, strings.Count(logs.String(), "level=ERROR"))
}

func TestPollingTaskRunnerReportsExecutorErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		counts bool
	}{
		{io.ErrUnexpectedEOF, true},
		{context.Canceled, true}, // A canceled worker RPC need not mean the runner stopped.
		{fmt.Errorf("shutdown: %w", ErrTaskInterrupted), false},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			task := workflowsv1.Task_builder{Id: tileboxv1.NewUUID(uuid.New()), Lease: workflowsv1.TaskLease_builder{
				Lease: durationpb.New(time.Minute), RecommendedWaitUntilNextExtension: durationpb.New(time.Minute),
			}.Build()}.Build()
			service := &requestErrorTaskService{nextTask: task, taskFailedErrors: []error{connect.NewError(connect.CodeInvalidArgument, "invalid display")}}
			runner := NewPollingTaskRunner(service, "default", &failedResponseExecutor{err: tc.err}, slog.Default())
			require.NoError(t, runner.RunAll(t.Context()))
			require.Len(t, service.taskFailedRequests, 2)
			for _, report := range service.taskFailedRequests {
				assert.Equal(t, tc.counts, report.GetWasWorkflowError())
			}
		})
	}
}

type failedResponseExecutor struct {
	err          error
	response     *workflowsv1.ExecuteTaskResponse
	identifiers  []*workflowsv1.TaskIdentifier
	executedTask *workflowsv1.Task
}

func (e *failedResponseExecutor) TaskIdentifiers() []*workflowsv1.TaskIdentifier {
	if e.identifiers != nil {
		return e.identifiers
	}
	return []*workflowsv1.TaskIdentifier{
		workflowsv1.TaskIdentifier_builder{Name: "python.Task", Version: "v1.0"}.Build(),
	}
}

func (e *failedResponseExecutor) ExecuteTask(_ context.Context, task *workflowsv1.Task) (*workflowsv1.ExecuteTaskResponse, error) {
	e.executedTask = proto.CloneOf(task)
	return e.response, e.err
}

func TestPollingTaskRunnerReportsCancellationOnce(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_interrupt=%t", interrupt), func(t *testing.T) {
			taskID := uuid.New()
			service := &requestErrorTaskService{nextTask: workflowsv1.Task_builder{
				Id: tileboxv1.NewUUID(taskID), Lease: workflowsv1.TaskLease_builder{
					Lease: durationpb.New(time.Minute), RecommendedWaitUntilNextExtension: durationpb.New(time.Minute),
				}.Build(),
			}.Build()}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			runner := NewPollingTaskRunner(service, "default", &blockingComputedResponseExecutor{executionStarted: started, finishExecution: ctx.Done()}, nil)
			done := make(chan error, 1)
			go func() { done <- runner.RunAll(ctx) }()
			<-started
			if interrupt {
				require.NoError(t, runner.InterruptActiveTask(t.Context()))
			}
			cancel()
			require.NoError(t, <-done)
			require.Len(t, service.taskFailedRequests, 1)
			assert.Equal(t, taskID, service.taskFailedRequests[0].GetTaskId().AsUUID())
			assert.False(t, service.taskFailedRequests[0].GetWasWorkflowError())
		})
	}
}

type blockingComputedResponseExecutor struct {
	executionStarted chan<- struct{}
	finishExecution  <-chan struct{}
	response         *workflowsv1.ExecuteTaskResponse
}

func (e *blockingComputedResponseExecutor) TaskIdentifiers() []*workflowsv1.TaskIdentifier {
	return []*workflowsv1.TaskIdentifier{
		workflowsv1.TaskIdentifier_builder{Name: "python.Task", Version: "v1.0"}.Build(),
	}
}

func (e *blockingComputedResponseExecutor) ExecuteTask(ctx context.Context, _ *workflowsv1.Task) (*workflowsv1.ExecuteTaskResponse, error) {
	close(e.executionStarted)
	<-e.finishExecution
	return e.response, ctx.Err()
}

type requestErrorTaskService struct {
	computedTasks                 []*workflowsv1.ComputedTask
	nextTaskRequests              []*workflowsv1.NextTaskToRun
	nextTask                      *workflowsv1.Task
	nextTaskComputedAndRequestErr error
	nextTaskComputedTaskErr       error
	taskFailedErrors              []error
	taskFailedRequests            []*workflowsv1.TaskFailedRequest
}

var _ TaskService = &requestErrorTaskService{}

func (s *requestErrorTaskService) NextTask(_ context.Context, computedTask *workflowsv1.ComputedTask, nextTaskToRun *workflowsv1.NextTaskToRun) (*workflowsv1.NextTaskResponse, error) {
	s.nextTaskRequests = append(s.nextTaskRequests, nextTaskToRun)
	if computedTask != nil && nextTaskToRun != nil && s.nextTaskComputedAndRequestErr != nil {
		return nil, s.nextTaskComputedAndRequestErr
	}
	if computedTask != nil && s.nextTaskComputedTaskErr != nil {
		return nil, s.nextTaskComputedTaskErr
	}
	if computedTask != nil {
		s.computedTasks = append(s.computedTasks, computedTask)
	}
	if s.nextTask != nil {
		response := workflowsv1.NextTaskResponse_builder{NextTask: proto.CloneOf(s.nextTask)}.Build()
		s.nextTask = nil
		return response, nil
	}
	return workflowsv1.NextTaskResponse_builder{}.Build(), nil
}

func (s *requestErrorTaskService) TaskFailed(ctx context.Context, taskID uuid.UUID, display string, wasWorkflowError bool, progressUpdates []*workflowsv1.Progress) (*workflowsv1.TaskStateResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.taskFailedRequests = append(s.taskFailedRequests, workflowsv1.TaskFailedRequest_builder{
		TaskId:           tileboxv1.NewUUID(taskID),
		Display:          display,
		WasWorkflowError: wasWorkflowError,
		ProgressUpdates:  progressUpdates,
	}.Build())
	if len(s.taskFailedErrors) > 0 {
		err := s.taskFailedErrors[0]
		s.taskFailedErrors = s.taskFailedErrors[1:]
		return nil, err
	}
	return workflowsv1.TaskStateResponse_builder{State: workflowsv1.TaskState_TASK_STATE_FAILED}.Build(), nil
}

func (s *requestErrorTaskService) ExtendTaskLease(context.Context, uuid.UUID, time.Duration) (*workflowsv1.TaskLease, error) {
	return workflowsv1.TaskLease_builder{
		Lease:                             durationpb.New(5 * time.Minute),
		RecommendedWaitUntilNextExtension: durationpb.New(5 * time.Minute),
	}.Build(), nil
}
