package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/query"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type mockJobService struct {
	JobService

	reqs          []*workflowsv1.SubmitJobRequest
	queryPages    []*workflowsv1.QueryJobsResponse
	queryFilters  []*workflowsv1.QueryFilters
	queryPageReqs []*tileboxv1.Pagination
	querySortReqs []tileboxv1.SortDirection
	taskPages     []*workflowsv1.ListJobTasksResponse
	taskJobIDs    []uuid.UUID
	taskParents   []*tileboxv1.ID
	taskPageReqs  []*tileboxv1.Pagination
	taskPrefetch  []*workflowsv1.JobTaskChildrenPrefetch
}

type mockTelemetryService struct {
	TelemetryService

	logPages       []*workflowsv1.PaginatedLogsData
	spanPages      []*workflowsv1.PaginatedSpansData
	logPageReqs    []*tileboxv1.Pagination
	spanPageReqs   []*tileboxv1.Pagination
	logSortReqs    []*tileboxv1.SortDirection
	logFilterReqs  []*workflowsv1.LogQueryFilters
	spanSortReqs   []*tileboxv1.SortDirection
	logTaskIDReqs  []*tileboxv1.ID
	spanTaskIDReqs []*tileboxv1.ID
	queryLogJobID  uuid.UUID
	querySpanJobID uuid.UUID
}

func (m *mockJobService) SubmitJob(_ context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
	m.reqs = append(m.reqs, req)

	return workflowsv1.Job_builder{
		Name: req.GetJobName(),
	}.Build(), nil
}

func (m *mockJobService) QueryJobs(_ context.Context, filters *workflowsv1.QueryFilters, page *tileboxv1.Pagination, sortDirection tileboxv1.SortDirection) (*workflowsv1.QueryJobsResponse, error) {
	m.queryFilters = append(m.queryFilters, filters)
	m.queryPageReqs = append(m.queryPageReqs, page)
	m.querySortReqs = append(m.querySortReqs, sortDirection)

	pageIndex := len(m.queryPageReqs) - 1
	if pageIndex >= len(m.queryPages) {
		return workflowsv1.QueryJobsResponse_builder{}.Build(), nil
	}
	return m.queryPages[pageIndex], nil
}

func (m *mockJobService) ListJobTasks(_ context.Context, jobID uuid.UUID, parentTaskID *tileboxv1.ID, page *tileboxv1.Pagination, prefetchChildren *workflowsv1.JobTaskChildrenPrefetch) (*workflowsv1.ListJobTasksResponse, error) {
	m.taskJobIDs = append(m.taskJobIDs, jobID)
	m.taskParents = append(m.taskParents, parentTaskID)
	m.taskPageReqs = append(m.taskPageReqs, page)
	m.taskPrefetch = append(m.taskPrefetch, prefetchChildren)

	pageIndex := len(m.taskPageReqs) - 1
	return m.taskPages[pageIndex], nil
}

func (m *mockTelemetryService) QueryJobLogs(_ context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection, filters *workflowsv1.LogQueryFilters) (*workflowsv1.PaginatedLogsData, error) {
	m.queryLogJobID = jobID
	m.logTaskIDReqs = append(m.logTaskIDReqs, taskID)
	m.logPageReqs = append(m.logPageReqs, page)
	m.logSortReqs = append(m.logSortReqs, sortDirection)
	m.logFilterReqs = append(m.logFilterReqs, filters)

	pageIndex := len(m.logPageReqs) - 1
	return m.logPages[pageIndex], nil
}

func (m *mockTelemetryService) QueryJobSpans(_ context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection) (*workflowsv1.PaginatedSpansData, error) {
	m.querySpanJobID = jobID
	m.spanTaskIDReqs = append(m.spanTaskIDReqs, taskID)
	m.spanPageReqs = append(m.spanPageReqs, page)
	m.spanSortReqs = append(m.spanSortReqs, sortDirection)

	pageIndex := len(m.spanPageReqs) - 1
	return m.spanPages[pageIndex], nil
}

func TestTaskStateString(t *testing.T) {
	tests := []struct {
		name  string
		state TaskState
		want  string
	}{
		{name: "queued", state: TaskQueued, want: "queued"},
		{name: "running", state: TaskRunning, want: "running"},
		{name: "computed", state: TaskComputed, want: "computed"},
		{name: "failed", state: TaskFailed, want: "failed"},
		{name: "skipped", state: TaskSkipped, want: "skipped"},
		{name: "failed optional", state: TaskFailedOptional, want: "failed_optional"},
		{name: "unspecified", state: 0, want: "unspecified"},
		{name: "unknown", state: 99, want: "unspecified"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, test.state.String())

			data, err := json.Marshal(test.state)
			require.NoError(t, err)
			assert.JSONEq(t, `"`+test.want+`"`, string(data))
		})
	}
}

func TestJobService_Submit(t *testing.T) {
	type args struct {
		jobName string
		tasks   []Task
	}
	tests := []struct {
		name    string
		args    args
		want    *Job
		wantReq *workflowsv1.SubmitJobRequest
		wantErr bool
	}{
		{
			name: "Submit Job",
			args: args{
				jobName: "test-job",
				tasks:   []Task{&testTask1{}},
			},
			want: &Job{
				Name: "test-job",
			},
			wantReq: workflowsv1.SubmitJobRequest_builder{
				Tasks: workflowsv1.TaskSubmissions_builder{
					TaskGroups: []*workflowsv1.TaskSubmissionGroup{
						workflowsv1.TaskSubmissionGroup_builder{
							Inputs:              [][]byte{[]byte("{\"ExecutableTask\":null}")},
							IdentifierPointers:  []uint64{0},
							ClusterSlugPointers: []uint64{0},
							DisplayPointers:     []uint64{0},
							MaxRetriesValues:    []int64{0},
							OptionalValues:      []bool{false},
						}.Build(),
					},
					ClusterSlugLookup: []string{""},
					IdentifierLookup: []*workflowsv1.TaskIdentifier{
						workflowsv1.TaskIdentifier_builder{
							Name:    "testTask1",
							Version: "v0.0",
						}.Build(),
					},
					DisplayLookup: []string{"testTask1"},
				}.Build(),
				JobName: "test-job",
			}.Build(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &mockJobService{}
			js := jobClient{service: service}
			got, err := js.Submit(context.Background(), tt.args.jobName, tt.args.tasks)
			if (err != nil) != tt.wantErr {
				t.Errorf("Submit() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			assert.Equal(t, tt.want.Name, got.Name)

			// verify the request was sent
			assert.Len(t, service.reqs, 1)

			assert.Equal(t, tt.wantReq.GetJobName(), service.reqs[0].GetJobName())
			// we don't compare traceparent because it's generated randomly

			taskSubmissions := service.reqs[0].GetTasks()
			assert.Equal(t, tt.wantReq.GetTasks().GetTaskGroups(), taskSubmissions.GetTaskGroups())
			assert.Equal(t, tt.wantReq.GetTasks().GetClusterSlugLookup(), taskSubmissions.GetClusterSlugLookup())
			assert.Equal(t, tt.wantReq.GetTasks().GetIdentifierLookup(), taskSubmissions.GetIdentifierLookup())
			assert.Equal(t, tt.wantReq.GetTasks().GetDisplayLookup(), taskSubmissions.GetDisplayLookup())
		})
	}
}

func TestJobClient_SubmitWorkflowScope(t *testing.T) {
	workflowA, workflowB := uuid.New(), uuid.New()
	// Reuse the same task objects across scopes to catch scope leaking into local definitions.
	tasks := []Task{&identifiableTask{}, &testTask1{}, &identifiableTask{}}
	service := &mockJobService{}
	client := jobClient{service: service}
	for _, workflowID := range []*uuid.UUID{&workflowA, &workflowB, nil} {
		options := []job.SubmitOption{job.WithClusterSlug("gpu"), job.WithMaxRetries(3)}
		if workflowID != nil {
			options = append(options, job.WithWorkflowID(*workflowID))
		}
		_, err := client.Submit(t.Context(), "scoped roots", tasks, options...)
		require.NoError(t, err)
		submitted := service.reqs[len(service.reqs)-1].GetTasks()
		var names []string
		for _, group := range submitted.GetTaskGroups() {
			for i, pointer := range group.GetIdentifierPointers() {
				identifier := submitted.GetIdentifierLookup()[pointer]
				names = append(names, identifier.GetName())
				assert.Equal(t, workflowID != nil, identifier.HasWorkflowId())
				if workflowID != nil {
					assert.Equal(t, *workflowID, identifier.GetWorkflowId().AsUUID())
				}
				assert.Equal(t, "gpu", submitted.GetClusterSlugLookup()[group.GetClusterSlugPointers()[i]])
				assert.Equal(t, int64(3), group.GetMaxRetriesValues()[i])
			}
		}
		assert.Equal(t, []string{"myName", "testTask1", "myName"}, names)
	}
	_, err := client.Submit(t.Context(), "invalid scope", tasks, job.WithWorkflowID(uuid.Nil))
	require.EqualError(t, err, "workflow ID must be nonzero")
	assert.Len(t, service.reqs, 3, "an explicit zero must not submit unscoped work")
}

func TestJobClient_SubmitWithWorkflowReference(t *testing.T) {
	workflowID := uuid.New()
	tasks := []Task{&identifiableTask{}, &testTask1{}}

	t.Run("resolves reference and scopes root tasks", func(t *testing.T) {
		jobSvc := &mockJobService{}
		wfSvc := &fakeWorkflowService{
			workflow: workflowsv1.Workflow_builder{
				Id:        tileboxv1.NewUUID(workflowID),
				Reference: "tilebox:scene-qa",
			}.Build(),
		}
		client := jobClient{service: jobSvc, workflowService: wfSvc}

		_, err := client.Submit(t.Context(), "by-ref", tasks, job.WithWorkflow("tilebox:scene-qa"), job.WithClusterSlug("gpu"))
		require.NoError(t, err)
		assert.Equal(t, "tilebox:scene-qa", wfSvc.getSlug)
		require.Len(t, jobSvc.reqs, 1)
		lookup := jobSvc.reqs[0].GetTasks().GetIdentifierLookup()
		require.Len(t, lookup, 2)
		for _, identifier := range lookup {
			assert.True(t, identifier.HasWorkflowId())
			assert.Equal(t, workflowID, identifier.GetWorkflowId().AsUUID())
		}
	})

	t.Run("fails when resolution fails without submitting", func(t *testing.T) {
		jobSvc := &mockJobService{}
		resolveErr := errors.New("workflow not found")
		wfSvc := &fakeWorkflowService{err: resolveErr}
		client := jobClient{service: jobSvc, workflowService: wfSvc}

		_, err := client.Submit(t.Context(), "missing-wf", tasks, job.WithWorkflow("does-not-exist"))
		require.ErrorIs(t, err, resolveErr)
		assert.Equal(t, "does-not-exist", wfSvc.getSlug)
		assert.Empty(t, jobSvc.reqs)
	})

	t.Run("fails when resolved workflow has zero ID", func(t *testing.T) {
		jobSvc := &mockJobService{}
		wfSvc := &fakeWorkflowService{
			workflow: workflowsv1.Workflow_builder{Reference: "broken"}.Build(),
		}
		client := jobClient{service: jobSvc, workflowService: wfSvc}

		_, err := client.Submit(t.Context(), "zero-id", tasks, job.WithWorkflow("broken"))
		require.ErrorContains(t, err, "has no valid ID")
		assert.Empty(t, jobSvc.reqs)
	})

	t.Run("rejects empty or whitespace reference before RPC", func(t *testing.T) {
		for _, ref := range []string{"", "   "} {
			jobSvc := &mockJobService{}
			wfSvc := &fakeWorkflowService{err: errors.New("unexpected RPC")}
			client := jobClient{service: jobSvc, workflowService: wfSvc}

			_, err := client.Submit(t.Context(), "empty-ref", tasks, job.WithWorkflow(ref))
			require.EqualError(t, err, "workflow reference is required")
			assert.Empty(t, wfSvc.getSlug)
			assert.Empty(t, jobSvc.reqs)
		}
	})

	t.Run("rejects combining WithWorkflow and WithWorkflowID", func(t *testing.T) {
		for _, opts := range [][]job.SubmitOption{
			{job.WithWorkflow("scene-qa"), job.WithWorkflowID(workflowID)},
			{job.WithWorkflowID(workflowID), job.WithWorkflow("scene-qa")},
		} {
			jobSvc := &mockJobService{}
			wfSvc := &fakeWorkflowService{err: errors.New("unexpected RPC")}
			client := jobClient{service: jobSvc, workflowService: wfSvc}

			_, err := client.Submit(t.Context(), "both", tasks, opts...)
			require.EqualError(t, err, "cannot specify both workflow ID and workflow reference")
			assert.Empty(t, wfSvc.getSlug)
			assert.Empty(t, jobSvc.reqs)
		}
	})

	t.Run("validates tasks before resolving workflow", func(t *testing.T) {
		jobSvc := &mockJobService{}
		wfSvc := &fakeWorkflowService{err: errors.New("unexpected RPC")}
		client := jobClient{service: jobSvc, workflowService: wfSvc}

		_, err := client.Submit(t.Context(), "no-tasks", nil, job.WithWorkflow("scene-qa"))
		require.EqualError(t, err, "no tasks to submit")
		assert.Empty(t, wfSvc.getSlug)
		assert.Empty(t, jobSvc.reqs)
	})

	t.Run("fails cleanly when workflowService is nil", func(t *testing.T) {
		jobSvc := &mockJobService{}
		client := jobClient{service: jobSvc}

		_, err := client.Submit(t.Context(), "no-wf-svc", tasks, job.WithWorkflow("scene-qa"))
		require.EqualError(t, err, "workflow service is required to resolve workflow reference")
		assert.Empty(t, jobSvc.reqs)
	})

	t.Run("NewClient resolves workflow reference over Connect RPC", func(t *testing.T) {
		var gotRef string
		var gotSubmit *workflowsv1.SubmitJobRequest
		jobID := uuid.New()

		server := connect.NewServer()
		workflowsv1connect.RegisterWorkflowsServiceHandler(server, &submitWorkflowTestHandler{
			getWorkflow: func(_ context.Context, req *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
				gotRef = req.GetWorkflowReference()
				return workflowsv1.Workflow_builder{
					Id:        tileboxv1.NewUUID(workflowID),
					Reference: gotRef,
				}.Build(), nil
			},
		})
		workflowsv1connect.RegisterJobServiceHandler(server, &submitWorkflowTestHandler{
			submitJob: func(_ context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
				gotSubmit = req
				return workflowsv1.Job_builder{
					Id:   tileboxv1.NewUUID(jobID),
					Name: req.GetJobName(),
				}.Build(), nil
			},
		})

		wfClient := NewClient(client.New(client.WithTransport(connectinprocess.New(server))), WithDisableTracing())
		submitted, err := wfClient.Jobs.Submit(t.Context(), "rpc-by-ref", tasks, job.WithWorkflow("my-workflow"))
		require.NoError(t, err)
		assert.Equal(t, jobID, submitted.ID)
		assert.Equal(t, "my-workflow", gotRef)
		require.NotNil(t, gotSubmit)
		for _, identifier := range gotSubmit.GetTasks().GetIdentifierLookup() {
			assert.True(t, identifier.HasWorkflowId())
			assert.Equal(t, workflowID, identifier.GetWorkflowId().AsUUID())
		}
	})
}

type submitWorkflowTestHandler struct {
	workflowsv1connect.UnimplementedWorkflowsServiceHandler
	workflowsv1connect.UnimplementedJobServiceHandler

	getWorkflow func(context.Context, *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error)
	submitJob   func(context.Context, *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error)
}

func (h *submitWorkflowTestHandler) GetWorkflow(ctx context.Context, req *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
	return h.getWorkflow(ctx, req)
}

func (h *submitWorkflowTestHandler) SubmitJob(ctx context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
	return h.submitJob(ctx, req)
}

func Test_jobClient_Get(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "Job")

	foundJob, err := client.Jobs.Get(ctx, uuid.MustParse("0199614b-6102-1498-815b-3cb23f72b489"))
	require.NoError(t, err)

	assert.Equal(t, "progress-example", foundJob.Name)
	assert.Equal(t, "0199614b-6102-1498-815b-3cb23f72b489", foundJob.ID.String())
	assert.Equal(t, job.Completed, foundJob.State)
	require.Len(t, foundJob.Progress, 1)
	assert.Empty(t, foundJob.Progress[0].Label)
	assert.Equal(t, uint64(5), foundJob.Progress[0].Total)
	assert.Equal(t, uint64(5), foundJob.Progress[0].Done)
}

func Test_jobClient_ListTasks(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	parentTaskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163c")
	firstTaskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163d")
	secondTaskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163e")
	nextCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b")
	submittedAt := time.Date(2025, time.September, 16, 12, 0, 0, 0, time.UTC)
	service := &mockJobService{
		taskPages: []*workflowsv1.ListJobTasksResponse{
			workflowsv1.ListJobTasksResponse_builder{
				Page: workflowsv1.JobTaskPage_builder{
					ParentTaskId: tileboxv1.NewUUID(parentTaskID),
					Tasks: []*workflowsv1.TaskSummary{
						workflowsv1.TaskSummary_builder{
							Id:                tileboxv1.NewUUID(firstTaskID),
							ParentId:          tileboxv1.NewUUID(parentTaskID),
							Display:           "first task",
							State:             workflowsv1.TaskState_TASK_STATE_RUNNING,
							SubmittedAt:       timestamppb.New(submittedAt),
							Input:             []byte("input"),
							RetryCount:        1,
							MaxRetries:        3,
							HasChildren:       true,
							ClusterSlug:       "default",
							WorkflowReference: new("tilebox:processing"),
							Optional:          true,
						}.Build(),
					},
					NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(nextCursorID)}.Build(),
				}.Build(),
			}.Build(),
			workflowsv1.ListJobTasksResponse_builder{
				Page: workflowsv1.JobTaskPage_builder{
					ParentTaskId: tileboxv1.NewUUID(parentTaskID),
					Tasks: []*workflowsv1.TaskSummary{
						workflowsv1.TaskSummary_builder{Id: tileboxv1.NewUUID(secondTaskID)}.Build(),
					},
				}.Build(),
			}.Build(),
		},
	}
	client := jobClient{service: service}

	tasks, err := Collect(client.ListTasks(context.Background(), jobID, job.WithParentTaskID(parentTaskID), job.WithLimit(2)))
	require.NoError(t, err)
	require.Len(t, tasks, 2)

	assert.Equal(t, firstTaskID, tasks[0].ID)
	require.NotNil(t, tasks[0].ParentID)
	assert.Equal(t, parentTaskID, *tasks[0].ParentID)
	assert.Equal(t, "first task", tasks[0].Display)
	assert.Equal(t, TaskRunning, tasks[0].State)
	assert.Equal(t, submittedAt, tasks[0].SubmittedAt)
	assert.True(t, tasks[0].StartedAt.IsZero())
	assert.True(t, tasks[0].StoppedAt.IsZero())
	assert.Equal(t, []byte("input"), tasks[0].Input)
	assert.Equal(t, int64(1), tasks[0].RetryCount)
	assert.Equal(t, int64(3), tasks[0].MaxRetries)
	assert.True(t, tasks[0].HasChildren)
	assert.Equal(t, "default", tasks[0].ClusterSlug)
	assert.Equal(t, new("tilebox:processing"), tasks[0].WorkflowReference)
	assert.True(t, tasks[0].Optional)
	assert.Equal(t, secondTaskID, tasks[1].ID)
	assert.Nil(t, tasks[1].WorkflowReference)
	require.Len(t, service.taskPageReqs, 2)
	assert.Equal(t, int64(2), service.taskPageReqs[0].GetLimit())
	assert.Equal(t, int64(1), service.taskPageReqs[1].GetLimit())
	assert.Equal(t, nextCursorID, service.taskPageReqs[1].GetStartingAfter().AsUUID())
	assert.Equal(t, []uuid.UUID{jobID, jobID}, service.taskJobIDs)
	assert.Equal(t, parentTaskID, service.taskParents[0].AsUUID())
	assert.Equal(t, parentTaskID, service.taskParents[1].AsUUID())
	assert.Equal(t, []*workflowsv1.JobTaskChildrenPrefetch{nil, nil}, service.taskPrefetch)
}

func Test_jobClient_ListTasksPage_WithPrefetch(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	rootTaskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163c")
	childTaskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163d")
	rootCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b")
	childCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75c")
	service := &mockJobService{
		taskPages: []*workflowsv1.ListJobTasksResponse{
			workflowsv1.ListJobTasksResponse_builder{
				Page: workflowsv1.JobTaskPage_builder{
					Tasks: []*workflowsv1.TaskSummary{
						workflowsv1.TaskSummary_builder{Id: tileboxv1.NewUUID(rootTaskID), HasChildren: true}.Build(),
					},
				}.Build(),
				PrefetchedChildPages: []*workflowsv1.JobTaskPage{
					workflowsv1.JobTaskPage_builder{
						ParentTaskId: tileboxv1.NewUUID(rootTaskID),
						Tasks: []*workflowsv1.TaskSummary{
							workflowsv1.TaskSummary_builder{Id: tileboxv1.NewUUID(childTaskID), ParentId: tileboxv1.NewUUID(rootTaskID), WorkflowReference: new("other:child")}.Build(),
						},
						NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(childCursorID)}.Build(),
					}.Build(),
				},
			}.Build(),
		},
	}
	client := jobClient{service: service}

	page, err := client.ListTasksPage(
		context.Background(),
		jobID,
		job.WithCursor(job.NewCursor(rootCursorID)),
		job.WithLimit(10),
		job.WithPrefetchChildren(5),
	)
	require.NoError(t, err)
	require.Len(t, page.Tasks, 1)
	assert.Nil(t, page.ParentTaskID)
	assert.Equal(t, rootTaskID, page.Tasks[0].ID)
	require.Len(t, page.PrefetchedChildPages, 1)
	childPage := page.PrefetchedChildPages[0]
	require.NotNil(t, childPage.ParentTaskID)
	assert.Equal(t, rootTaskID, *childPage.ParentTaskID)
	require.Len(t, childPage.Tasks, 1)
	assert.Equal(t, childTaskID, childPage.Tasks[0].ID)
	assert.Equal(t, new("other:child"), childPage.Tasks[0].WorkflowReference)
	assert.Nil(t, page.Tasks[0].WorkflowReference)
	require.NotNil(t, childPage.NextCursor)
	assert.Equal(t, childCursorID, childPage.NextCursor.StartingAfter())
	require.Len(t, service.taskPageReqs, 1)
	assert.Equal(t, int64(10), service.taskPageReqs[0].GetLimit())
	assert.Equal(t, rootCursorID, service.taskPageReqs[0].GetStartingAfter().AsUUID())
	assert.Equal(t, []uuid.UUID{jobID}, service.taskJobIDs)
	assert.Nil(t, service.taskParents[0])
	require.NotNil(t, service.taskPrefetch[0])
	assert.Equal(t, int64(5), service.taskPrefetch[0].GetLimit())
}

func Test_jobClient_Query(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "Jobs")

	startDate := time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC)
	endDate := time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC)
	timeInterval := query.NewTimeInterval(startDate, endDate)
	jobs, err := Collect(client.Jobs.Query(ctx, job.WithTemporalExtent(timeInterval)))
	require.NoError(t, err)

	firstJob := jobs[0]
	assert.Equal(t, "my-windows-job", firstJob.Name)
	assert.Equal(t, "0194ad17-bdaf-ff8e-983b-d1299fd2d235", firstJob.ID.String())
	assert.Equal(t, job.Completed, firstJob.State)
}

func Test_jobClient_Query_WithSortDirection(t *testing.T) {
	service := &mockJobService{}
	client := jobClient{service: service}
	timeInterval := query.NewTimeInterval(
		time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC),
	)

	jobs, err := Collect(client.Query(context.Background(), job.WithTemporalExtent(timeInterval), job.WithSortDirection(job.Ascending)))
	require.NoError(t, err)
	assert.Empty(t, jobs)

	require.Len(t, service.querySortReqs, 1)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_ASCENDING, service.querySortReqs[0])
}

func Test_jobClient_Query_WithoutTemporalExtent(t *testing.T) {
	service := &mockJobService{}
	client := jobClient{service: service}

	jobs, err := Collect(client.Query(context.Background()))
	require.NoError(t, err)
	assert.Empty(t, jobs)

	require.Len(t, service.queryFilters, 1)
	assert.Nil(t, service.queryFilters[0].GetTimeInterval())
	assert.Nil(t, service.queryFilters[0].GetIdInterval())
}

func Test_jobClient_Query_WithTaskStates(t *testing.T) {
	service := &mockJobService{}
	client := jobClient{service: service}
	timeInterval := query.NewTimeInterval(
		time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC),
	)

	jobs, err := Collect(client.Query(context.Background(), job.WithTemporalExtent(timeInterval), job.WithTaskStates(job.TaskRunning, job.TaskFailed)))
	require.NoError(t, err)
	assert.Empty(t, jobs)

	require.Len(t, service.queryFilters, 1)
	assert.Equal(t, []workflowsv1.TaskState{workflowsv1.TaskState_TASK_STATE_RUNNING, workflowsv1.TaskState_TASK_STATE_FAILED}, service.queryFilters[0].GetTaskStates())
}

func Test_jobClient_Query_WithClusterSlugs(t *testing.T) {
	service := &mockJobService{}
	client := jobClient{service: service}

	jobs, err := Collect(client.Query(context.Background(), job.WithClusterSlugs("default", "gpu")))
	require.NoError(t, err)
	assert.Empty(t, jobs)

	require.Len(t, service.queryFilters, 1)
	assert.Equal(t, []string{"default", "gpu"}, service.queryFilters[0].GetClusterSlugs())
}

func Test_jobClient_Query_WithLimit(t *testing.T) {
	nextPage := tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b"))}.Build()
	service := &mockJobService{
		queryPages: []*workflowsv1.QueryJobsResponse{
			workflowsv1.QueryJobsResponse_builder{
				Jobs: []*workflowsv1.Job{
					workflowsv1.Job_builder{Name: "first", Id: tileboxv1.NewUUID(uuid.New())}.Build(),
				},
				NextPage: nextPage,
			}.Build(),
			workflowsv1.QueryJobsResponse_builder{
				Jobs: []*workflowsv1.Job{
					workflowsv1.Job_builder{Name: "second", Id: tileboxv1.NewUUID(uuid.New())}.Build(),
					workflowsv1.Job_builder{Name: "third", Id: tileboxv1.NewUUID(uuid.New())}.Build(),
				},
			}.Build(),
		},
	}
	client := jobClient{service: service}
	timeInterval := query.NewTimeInterval(
		time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC),
	)

	jobs, err := Collect(client.Query(context.Background(), job.WithTemporalExtent(timeInterval), job.WithLimit(2)))
	require.NoError(t, err)
	require.Len(t, jobs, 2)

	require.Len(t, service.queryPageReqs, 2)
	assert.Equal(t, int64(2), service.queryPageReqs[0].GetLimit())
	assert.Nil(t, service.queryPageReqs[0].GetStartingAfter())
	assert.Equal(t, int64(1), service.queryPageReqs[1].GetLimit())
	assert.Equal(t, nextPage.GetStartingAfter(), service.queryPageReqs[1].GetStartingAfter())
	assert.Equal(t, "first", jobs[0].Name)
	assert.Equal(t, "second", jobs[1].Name)
}

func Test_jobClient_QueryPage(t *testing.T) {
	cursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b")
	nextCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75c")
	service := &mockJobService{
		queryPages: []*workflowsv1.QueryJobsResponse{
			workflowsv1.QueryJobsResponse_builder{
				Jobs: []*workflowsv1.Job{
					workflowsv1.Job_builder{Name: "first", Id: tileboxv1.NewUUID(uuid.New())}.Build(),
				},
				NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(nextCursorID)}.Build(),
			}.Build(),
		},
	}
	client := jobClient{service: service}
	timeInterval := query.NewTimeInterval(
		time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC),
	)

	page, err := client.QueryPage(context.Background(), job.WithTemporalExtent(timeInterval), job.WithCursor(job.NewCursor(cursorID)), job.WithLimit(10), job.WithSortDirection(job.Descending))
	require.NoError(t, err)
	require.Len(t, page.Jobs, 1)
	require.NotNil(t, page.NextCursor)

	assert.Equal(t, "first", page.Jobs[0].Name)
	assert.Equal(t, nextCursorID, page.NextCursor.StartingAfter())
	require.Len(t, service.queryPageReqs, 1)
	assert.Equal(t, int64(10), service.queryPageReqs[0].GetLimit())
	assert.Equal(t, cursorID, service.queryPageReqs[0].GetStartingAfter().AsUUID())
	require.Len(t, service.querySortReqs, 1)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_DESCENDING, service.querySortReqs[0])
}

func TestJobClient_QueryWorkflowReferences(t *testing.T) {
	for _, paginated := range []bool{false, true} {
		service := &mockJobService{}
		client := jobClient{service: service}
		options := []job.QueryOption{
			job.WithWorkflowReferences("processing"),
			job.WithWorkflowReferences("other:processing"),
		}
		if paginated {
			_, err := client.QueryPage(t.Context(), options...)
			require.NoError(t, err)
		} else {
			_, err := Collect(client.Query(t.Context(), options...))
			require.NoError(t, err)
		}
		require.Len(t, service.queryFilters, 1)
		assert.Equal(t, []string{"processing", "other:processing"}, service.queryFilters[0].GetWorkflowReferences())
		_, err := client.QueryPage(t.Context(), job.WithWorkflowReferences())
		require.NoError(t, err)
		assert.Empty(t, service.queryFilters[1].GetWorkflowReferences())
	}
}

func TestJobClient_QueryTasks(t *testing.T) {
	jobID, first, second := uuid.New(), uuid.New(), uuid.New()
	server := connect.NewServer()
	var requests []*workflowsv1.QueryJobTasksRequest
	server.Register(connect.Method{
		Spec: connect.Spec{Procedure: workflowsv1connect.JobServiceQueryJobTasksProcedure, StreamType: connect.StreamTypeUnary},
		Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
			var req workflowsv1.QueryJobTasksRequest
			if err := stream.Receive(&req); err != nil {
				return err
			}
			requests = append(requests, &req)
			if req.GetJobId().AsUUID() != jobID {
				return connect.NewError(connect.CodeNotFound, "job not found")
			}
			if req.GetPage().GetStartingAfter().AsUUID() == first {
				return stream.Send(workflowsv1.QueryJobTasksResponse_builder{
					Tasks: []*workflowsv1.TaskSummary{workflowsv1.TaskSummary_builder{Id: tileboxv1.NewUUID(second), ParentId: tileboxv1.NewUUID(first)}.Build()},
				}.Build())
			}
			return stream.Send(workflowsv1.QueryJobTasksResponse_builder{
				Tasks:    []*workflowsv1.TaskSummary{workflowsv1.TaskSummary_builder{Id: tileboxv1.NewUUID(first)}.Build()},
				NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(first)}.Build(),
			}.Build())
		},
	})
	jobs := NewClient(client.New(client.WithTransport(connectinprocess.New(server)))).Jobs
	page, err := jobs.QueryTasksPage(t.Context(), jobID)
	require.NoError(t, err)
	require.Len(t, requests, 1)
	assert.False(t, requests[0].HasPage())
	assert.False(t, requests[0].HasFilters())
	require.NotNil(t, page.NextCursor)
	assert.Equal(t, first, page.NextCursor.StartingAfter())
	page, err = jobs.QueryTasksPage(t.Context(), jobID, job.WithCursor(page.NextCursor))
	require.NoError(t, err)
	assert.Nil(t, page.NextCursor)
	require.Len(t, page.Tasks, 1)
	assert.Equal(t, &first, page.Tasks[0].ParentID)

	requests = nil
	seq := jobs.QueryTasks(t.Context(), jobID, job.WithLimit(2), job.WithTaskStates(job.TaskFailed), job.WithTaskStates(job.TaskFailedOptional), job.WithTaskDisplay("worker"))
	assert.Empty(t, requests)
	tasks, err := Collect(seq)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	assert.Equal(t, first, tasks[0].ID)
	assert.Equal(t, second, tasks[1].ID)
	require.Len(t, requests, 2)
	for i, request := range requests {
		assert.Equal(t, int64(2-i), request.GetPage().GetLimit())
		assert.Equal(t, "worker", request.GetFilters().GetDisplay())
		assert.Equal(t, []workflowsv1.TaskState{workflowsv1.TaskState_TASK_STATE_FAILED, workflowsv1.TaskState_TASK_STATE_FAILED_OPTIONAL}, request.GetFilters().GetStates())
	}
	requests = nil
	tasks, err = Collect(jobs.QueryTasks(t.Context(), jobID, job.WithLimit(1)))
	require.NoError(t, err)
	assert.Len(t, tasks, 1)
	assert.Len(t, requests, 1)
	_, err = Collect(jobs.QueryTasks(t.Context(), uuid.New()))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestJobClient_CountLogs(t *testing.T) {
	jobID, taskID := uuid.New(), uuid.New()
	for _, test := range []struct {
		name    string
		options []job.LogCountOption
		taskID  *uuid.UUID
		code    connect.Code
	}{
		{name: "whole job"},
		{name: "one task", options: []job.LogCountOption{job.WithTaskID(taskID)}, taskID: &taskID},
		{name: "missing job", code: connect.CodeNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := connect.NewServer()
			var request workflowsv1.GetJobLogMessageCountsRequest
			server.Register(connect.Method{
				Spec: connect.Spec{Procedure: workflowsv1connect.TelemetryQueryServiceGetJobLogMessageCountsProcedure, StreamType: connect.StreamTypeUnary},
				Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
					if err := stream.Receive(&request); err != nil {
						return err
					}
					if test.code != 0 {
						return connect.NewError(test.code, "job not found")
					}
					return stream.Send(workflowsv1.GetLogMessageCountsResponse_builder{
						TotalMessages: new(int64(17)),
						Counts: []*workflowsv1.LogSeverityCount{
							workflowsv1.LogSeverityCount_builder{Severity: workflowsv1.LogSeverityGroup_LOG_SEVERITY_GROUP_INFO.Enum(), Count: new(int64(11))}.Build(),
							workflowsv1.LogSeverityCount_builder{Severity: workflowsv1.LogSeverityGroup_LOG_SEVERITY_GROUP_ERROR.Enum(), Count: new(int64(4))}.Build(),
							workflowsv1.LogSeverityCount_builder{Severity: workflowsv1.LogSeverityGroup_LOG_SEVERITY_GROUP_UNSPECIFIED.Enum(), Count: new(int64(2))}.Build(),
						},
					}.Build())
				},
			})
			client := NewClient(client.New(client.WithTransport(connectinprocess.New(server))))
			counts, err := client.Jobs.CountLogs(t.Context(), jobID, test.options...)
			if test.code != 0 {
				require.Error(t, err)
				assert.Equal(t, test.code, connect.CodeOf(err))
				assert.Nil(t, counts)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, jobID, request.GetJobId().AsUUID())
			assert.Equal(t, test.taskID != nil, request.HasTaskId())
			if test.taskID != nil {
				assert.Equal(t, *test.taskID, request.GetTaskId().AsUUID())
			}
			assert.Equal(t, &LogMessageCounts{TotalMessages: 17, Counts: []LogSeverityCount{
				{Severity: job.LogSeverityInfo, Count: 11},
				{Severity: job.LogSeverityError, Count: 4},
				{Severity: 0, Count: 2},
			}}, counts)
		})
	}
}

func Test_jobClient_QueryLogs(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	nextPage := tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b"))}.Build()
	service := &mockTelemetryService{
		logPages: []*workflowsv1.PaginatedLogsData{
			workflowsv1.PaginatedLogsData_builder{
				ResourceLogs: []*logsv1.ResourceLogs{testResourceLogs("first log", 10)},
				NextPage:     nextPage,
			}.Build(),
			workflowsv1.PaginatedLogsData_builder{
				ResourceLogs: []*logsv1.ResourceLogs{testResourceLogs("second log", 20)},
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	logs, err := Collect(client.QueryLogs(context.Background(), jobID))
	require.NoError(t, err)
	require.Len(t, logs, 2)

	assert.Equal(t, jobID, service.queryLogJobID)
	require.Len(t, service.logPageReqs, 2)
	assert.Nil(t, service.logPageReqs[0])
	assert.Equal(t, nextPage, service.logPageReqs[1])
	assert.Equal(t, []*tileboxv1.SortDirection{nil, nil}, service.logSortReqs)
	assert.Equal(t, "first log", logs[0].Body)
	assert.Equal(t, 10, logs[0].SeverityNumber)
	assert.Equal(t, "INFO", logs[0].SeverityText)
	assert.Equal(t, "010203", logs[0].TraceID)
	assert.Equal(t, map[string]any{"attempt": int64(3)}, logs[0].Attributes)
	assert.Equal(t, map[string]any{"runner": "test-runner"}, logs[0].RunnerAttributes)
}

func Test_jobClient_QueryLogs_WithOptions(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	taskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163c")
	nextPage := tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b"))}.Build()
	service := &mockTelemetryService{
		logPages: []*workflowsv1.PaginatedLogsData{
			workflowsv1.PaginatedLogsData_builder{
				ResourceLogs: []*logsv1.ResourceLogs{testResourceLogs("first log", 10)},
				NextPage:     nextPage,
			}.Build(),
			workflowsv1.PaginatedLogsData_builder{
				ResourceLogs: []*logsv1.ResourceLogs{testResourceLogs("second log", 20), testResourceLogs("third log", 30)},
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	logs, err := Collect(client.QueryLogs(context.Background(), jobID, job.WithTaskID(taskID), job.WithLimit(2), job.WithSortDirection(job.Descending), job.WithLogSeverityGroups(job.LogSeverityWarning, job.LogSeverityError)))
	require.NoError(t, err)
	require.Len(t, logs, 2)

	require.Len(t, service.logPageReqs, 2)
	assert.Equal(t, int64(2), service.logPageReqs[0].GetLimit())
	assert.Nil(t, service.logPageReqs[0].GetStartingAfter())
	assert.Equal(t, int64(1), service.logPageReqs[1].GetLimit())
	assert.Equal(t, nextPage.GetStartingAfter(), service.logPageReqs[1].GetStartingAfter())
	require.Len(t, service.logSortReqs, 2)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_DESCENDING, *service.logSortReqs[0])
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_DESCENDING, *service.logSortReqs[1])
	require.Len(t, service.logFilterReqs, 2)
	assert.Equal(t, []workflowsv1.LogSeverityGroup{
		workflowsv1.LogSeverityGroup_LOG_SEVERITY_GROUP_WARNING,
		workflowsv1.LogSeverityGroup_LOG_SEVERITY_GROUP_ERROR,
	}, service.logFilterReqs[0].GetSeverityLevels())
	assert.Equal(t, service.logFilterReqs[0], service.logFilterReqs[1])
	require.Len(t, service.logTaskIDReqs, 2)
	assert.Equal(t, taskID, service.logTaskIDReqs[0].AsUUID())
	assert.Equal(t, service.logTaskIDReqs[0], service.logTaskIDReqs[1])
	assert.Equal(t, "first log", logs[0].Body)
	assert.Equal(t, "second log", logs[1].Body)
}

func Test_jobClient_QueryLogsPage(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	cursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b")
	nextCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75c")
	service := &mockTelemetryService{
		logPages: []*workflowsv1.PaginatedLogsData{
			workflowsv1.PaginatedLogsData_builder{
				ResourceLogs: []*logsv1.ResourceLogs{testResourceLogs("first log", 10)},
				NextPage:     tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(nextCursorID)}.Build(),
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	page, err := client.QueryLogsPage(context.Background(), jobID, job.WithCursor(job.NewCursor(cursorID)), job.WithLimit(10), job.WithSortDirection(job.Descending))
	require.NoError(t, err)
	require.Len(t, page.Logs, 1)
	require.NotNil(t, page.NextCursor)

	assert.Equal(t, "first log", page.Logs[0].Body)
	assert.Equal(t, nextCursorID, page.NextCursor.StartingAfter())
	require.Len(t, service.logPageReqs, 1)
	assert.Equal(t, int64(10), service.logPageReqs[0].GetLimit())
	assert.Equal(t, cursorID, service.logPageReqs[0].GetStartingAfter().AsUUID())
	require.Len(t, service.logSortReqs, 1)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_DESCENDING, *service.logSortReqs[0])
}

func Test_jobClient_QuerySpans(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	service := &mockTelemetryService{
		spanPages: []*workflowsv1.PaginatedSpansData{
			workflowsv1.PaginatedSpansData_builder{
				ResourceSpans: []*tracev1.ResourceSpans{testResourceSpans()},
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	spans, err := Collect(client.QuerySpans(context.Background(), jobID))
	require.NoError(t, err)
	require.Len(t, spans, 1)

	assert.Equal(t, jobID, service.querySpanJobID)
	require.Len(t, service.spanPageReqs, 1)
	assert.Nil(t, service.spanPageReqs[0])
	assert.Equal(t, []*tileboxv1.SortDirection{nil}, service.spanSortReqs)
	assert.Equal(t, "task/run", spans[0].Name)
	assert.Equal(t, "010203", spans[0].TraceID)
	assert.Equal(t, "040506", spans[0].SpanID)
	assert.Equal(t, "070809", spans[0].ParentSpanID)
	assert.Equal(t, "STATUS_CODE_ERROR", spans[0].StatusCode)
	assert.Equal(t, "failed", spans[0].StatusMessage)
	assert.Equal(t, 10*time.Millisecond, spans[0].Duration())
	assert.Equal(t, map[string]any{"task": "example"}, spans[0].Attributes)
	assert.Equal(t, map[string]any{"runner": "test-runner"}, spans[0].RunnerAttributes)
	require.Len(t, spans[0].Events, 1)
	assert.Equal(t, "retry", spans[0].Events[0].Name)
	assert.Equal(t, map[string]any{"count": int64(1)}, spans[0].Events[0].Attributes)
}

func Test_jobClient_QuerySpans_WithOptions(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	taskID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163c")
	service := &mockTelemetryService{
		spanPages: []*workflowsv1.PaginatedSpansData{
			workflowsv1.PaginatedSpansData_builder{
				ResourceSpans: []*tracev1.ResourceSpans{testResourceSpans(), testResourceSpans()},
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	spans, err := Collect(client.QuerySpans(context.Background(), jobID, job.WithTaskID(taskID), job.WithLimit(1), job.WithSortDirection(job.Ascending)))
	require.NoError(t, err)
	require.Len(t, spans, 1)

	require.Len(t, service.spanPageReqs, 1)
	assert.Equal(t, int64(1), service.spanPageReqs[0].GetLimit())
	require.Len(t, service.spanSortReqs, 1)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_ASCENDING, *service.spanSortReqs[0])
	require.Len(t, service.spanTaskIDReqs, 1)
	assert.Equal(t, taskID, service.spanTaskIDReqs[0].AsUUID())
}

func Test_jobClient_QuerySpansPage(t *testing.T) {
	jobID := uuid.MustParse("01994da3-779b-7d01-a570-2a04d0ac163b")
	cursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75b")
	nextCursorID := uuid.MustParse("01994da4-255e-740d-9df7-b8c1aa41c75c")
	service := &mockTelemetryService{
		spanPages: []*workflowsv1.PaginatedSpansData{
			workflowsv1.PaginatedSpansData_builder{
				ResourceSpans: []*tracev1.ResourceSpans{testResourceSpans()},
				NextPage:      tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(nextCursorID)}.Build(),
			}.Build(),
		},
	}
	client := jobClient{telemetryService: service}

	page, err := client.QuerySpansPage(context.Background(), jobID, job.WithCursor(job.NewCursor(cursorID)), job.WithLimit(10), job.WithSortDirection(job.Ascending))
	require.NoError(t, err)
	require.Len(t, page.Spans, 1)
	require.NotNil(t, page.NextCursor)

	assert.Equal(t, "task/run", page.Spans[0].Name)
	assert.Equal(t, nextCursorID, page.NextCursor.StartingAfter())
	require.Len(t, service.spanPageReqs, 1)
	assert.Equal(t, int64(10), service.spanPageReqs[0].GetLimit())
	assert.Equal(t, cursorID, service.spanPageReqs[0].GetStartingAfter().AsUUID())
	require.Len(t, service.spanSortReqs, 1)
	assert.Equal(t, tileboxv1.SortDirection_SORT_DIRECTION_ASCENDING, *service.spanSortReqs[0])
}

func testResourceLogs(body string, severity logsv1.SeverityNumber) *logsv1.ResourceLogs {
	return &logsv1.ResourceLogs{
		Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{stringKeyValue("runner", "test-runner")}},
		ScopeLogs: []*logsv1.ScopeLogs{
			{
				LogRecords: []*logsv1.LogRecord{
					{
						TimeUnixNano:   uint64(time.Unix(1, 2).UnixNano()),
						SeverityNumber: severity,
						SeverityText:   "INFO",
						Body:           stringValue(body),
						TraceId:        []byte{1, 2, 3},
						SpanId:         []byte{4, 5, 6},
						Attributes:     []*commonv1.KeyValue{intKeyValue("attempt", 3)},
					},
				},
			},
		},
	}
}

func testResourceSpans() *tracev1.ResourceSpans {
	return &tracev1.ResourceSpans{
		Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{stringKeyValue("runner", "test-runner")}},
		ScopeSpans: []*tracev1.ScopeSpans{
			{
				Spans: []*tracev1.Span{
					{
						TraceId:           []byte{1, 2, 3},
						SpanId:            []byte{4, 5, 6},
						ParentSpanId:      []byte{7, 8, 9},
						Name:              "task/run",
						StartTimeUnixNano: uint64(time.Unix(1, 0).UnixNano()),
						EndTimeUnixNano:   uint64(time.Unix(1, int64(10*time.Millisecond)).UnixNano()),
						Attributes:        []*commonv1.KeyValue{stringKeyValue("task", "example")},
						Status:            &tracev1.Status{Code: tracev1.Status_STATUS_CODE_ERROR, Message: "failed"},
						Events: []*tracev1.Span_Event{
							{
								TimeUnixNano: uint64(time.Unix(1, int64(5*time.Millisecond)).UnixNano()),
								Name:         "retry",
								Attributes:   []*commonv1.KeyValue{intKeyValue("count", 1)},
							},
						},
					},
				},
			},
		},
	}
}

func stringKeyValue(key string, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: stringValue(value)}
}

func intKeyValue(key string, value int64) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: value}}}
}

func stringValue(value string) *commonv1.AnyValue {
	return &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}}
}
