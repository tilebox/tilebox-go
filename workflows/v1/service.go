package workflows

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/span"
	"github.com/tilebox/tilebox-go/observability"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

type _automationService interface {
	CreateAutomation(ctx context.Context, automation *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error)
	GetAutomation(ctx context.Context, automationID uuid.UUID) (*workflowsv1.AutomationPrototype, error)
	UpdateAutomation(ctx context.Context, automation *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error)
	DeleteAutomation(ctx context.Context, automationID uuid.UUID, cancelJobs bool) error
	ListAutomations(ctx context.Context) (*workflowsv1.Automations, error)
}

var _ _automationService = &automationService{}

type automationService struct {
	automationClient workflowsv1connect.AutomationServiceClient
	tracer           trace.Tracer
}

func (s *automationService) CreateAutomation(ctx context.Context, automation *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/automations/create", func(ctx context.Context) (*workflowsv1.AutomationPrototype, error) {
		res, err := s.automationClient.CreateAutomation(ctx, automation)
		if err != nil {
			return nil, fmt.Errorf("failed to create automation: %w", err)
		}

		return res, nil
	})
}

func (s *automationService) GetAutomation(ctx context.Context, automationID uuid.UUID) (*workflowsv1.AutomationPrototype, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/automations/get", func(ctx context.Context) (*workflowsv1.AutomationPrototype, error) {
		res, err := s.automationClient.GetAutomation(ctx, tileboxv1.NewUUID(automationID))
		if err != nil {
			return nil, fmt.Errorf("failed to get automation: %w", err)
		}

		return res, nil
	})
}

func (s *automationService) UpdateAutomation(ctx context.Context, automation *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/automations/update", func(ctx context.Context) (*workflowsv1.AutomationPrototype, error) {
		res, err := s.automationClient.UpdateAutomation(ctx, automation)
		if err != nil {
			return nil, fmt.Errorf("failed to update automation: %w", err)
		}

		return res, nil
	})
}

func (s *automationService) DeleteAutomation(ctx context.Context, automationID uuid.UUID, cancelJobs bool) error {
	return observability.WithSpan(ctx, s.tracer, "workflows/automations/delete", func(ctx context.Context) error {
		_, err := s.automationClient.DeleteAutomation(ctx, workflowsv1.DeleteAutomationRequest_builder{
			AutomationId: tileboxv1.NewUUID(automationID),
			CancelJobs:   cancelJobs,
		}.Build())
		if err != nil {
			return fmt.Errorf("failed to delete automation: %w", err)
		}

		return nil
	})
}

func (s *automationService) ListAutomations(ctx context.Context) (*workflowsv1.Automations, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/automations/list", func(ctx context.Context) (*workflowsv1.Automations, error) {
		res, err := s.automationClient.ListAutomations(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, fmt.Errorf("failed to list automations: %w", err)
		}

		return res, nil
	})
}

type JobService interface {
	SubmitJob(ctx context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error)
	GetJob(ctx context.Context, jobID uuid.UUID) (*workflowsv1.Job, error)
	ListJobTasks(ctx context.Context, jobID uuid.UUID, parentTaskID *tileboxv1.ID, page *tileboxv1.Pagination, prefetchChildren *workflowsv1.JobTaskChildrenPrefetch) (*workflowsv1.ListJobTasksResponse, error)
	QueryJobTasks(ctx context.Context, jobID uuid.UUID, filters *workflowsv1.JobTaskQueryFilters, page *tileboxv1.Pagination) (*workflowsv1.QueryJobTasksResponse, error)
	RetryJob(ctx context.Context, jobID uuid.UUID) (*workflowsv1.RetryJobResponse, error)
	CancelJob(ctx context.Context, jobID uuid.UUID) error
	QueryJobs(ctx context.Context, filters *workflowsv1.QueryFilters, page *tileboxv1.Pagination, sortDirection tileboxv1.SortDirection) (*workflowsv1.QueryJobsResponse, error)
}

type TelemetryService interface {
	QueryJobLogs(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection, filters *workflowsv1.LogQueryFilters) (*workflowsv1.PaginatedLogsData, error)
	GetJobLogMessageCounts(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID) (*workflowsv1.GetLogMessageCountsResponse, error)
	QueryJobSpans(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection) (*workflowsv1.PaginatedSpansData, error)
}

var _ JobService = &jobService{}

type jobService struct {
	jobClient workflowsv1connect.JobServiceClient
	tracer    trace.Tracer
}

func newJobService(jobClient workflowsv1connect.JobServiceClient, tracer trace.Tracer) JobService {
	return &jobService{
		jobClient: jobClient,
		tracer:    tracer,
	}
}

func (s *jobService) SubmitJob(ctx context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/submit", func(ctx context.Context) (*workflowsv1.Job, error) {
		traceParent := span.GetTraceParentOfCurrentSpan(ctx)
		req.SetTraceParent(traceParent)

		res, err := s.jobClient.SubmitJob(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("failed to submit job: %w", err)
		}

		return res, nil
	})
}

func (s *jobService) GetJob(ctx context.Context, jobID uuid.UUID) (*workflowsv1.Job, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/get", func(ctx context.Context) (*workflowsv1.Job, error) {
		res, err := s.jobClient.GetJob(ctx, workflowsv1.GetJobRequest_builder{
			JobId: tileboxv1.NewUUID(jobID),
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to get job: %w", err)
		}

		return res, nil
	})
}

func (s *jobService) ListJobTasks(ctx context.Context, jobID uuid.UUID, parentTaskID *tileboxv1.ID, page *tileboxv1.Pagination, prefetchChildren *workflowsv1.JobTaskChildrenPrefetch) (*workflowsv1.ListJobTasksResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/list_tasks", func(ctx context.Context) (*workflowsv1.ListJobTasksResponse, error) {
		res, err := s.jobClient.ListJobTasks(ctx, workflowsv1.ListJobTasksRequest_builder{
			JobId:            tileboxv1.NewUUID(jobID),
			ParentTaskId:     parentTaskID,
			Page:             page,
			PrefetchChildren: prefetchChildren,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to list job tasks: %w", err)
		}

		return res, nil
	})
}

func (s *jobService) QueryJobTasks(ctx context.Context, jobID uuid.UUID, filters *workflowsv1.JobTaskQueryFilters, page *tileboxv1.Pagination) (*workflowsv1.QueryJobTasksResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/query_tasks", func(ctx context.Context) (*workflowsv1.QueryJobTasksResponse, error) {
		res, err := s.jobClient.QueryJobTasks(ctx, workflowsv1.QueryJobTasksRequest_builder{
			JobId: tileboxv1.NewUUID(jobID), Filters: filters, Page: page,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to query job tasks: %w", err)
		}
		return res, nil
	})
}

func (s *jobService) RetryJob(ctx context.Context, jobID uuid.UUID) (*workflowsv1.RetryJobResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/retry", func(ctx context.Context) (*workflowsv1.RetryJobResponse, error) {
		res, err := s.jobClient.RetryJob(ctx, workflowsv1.RetryJobRequest_builder{
			JobId: tileboxv1.NewUUID(jobID),
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to retry job: %w", err)
		}

		return res, nil
	})
}

func (s *jobService) CancelJob(ctx context.Context, jobID uuid.UUID) error {
	return observability.WithSpan(ctx, s.tracer, "workflows/jobs/cancel", func(ctx context.Context) error {
		_, err := s.jobClient.CancelJob(ctx, workflowsv1.CancelJobRequest_builder{
			JobId: tileboxv1.NewUUID(jobID),
		}.Build())
		if err != nil {
			return fmt.Errorf("failed to cancel job: %w", err)
		}

		return nil
	})
}

func (s *jobService) QueryJobs(ctx context.Context, filters *workflowsv1.QueryFilters, page *tileboxv1.Pagination, sortDirection tileboxv1.SortDirection) (*workflowsv1.QueryJobsResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/query", func(ctx context.Context) (*workflowsv1.QueryJobsResponse, error) {
		res, err := s.jobClient.QueryJobs(ctx, workflowsv1.QueryJobsRequest_builder{
			Filters:       filters,
			Page:          page,
			SortDirection: sortDirection,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to query jobs: %w", err)
		}

		return res, nil
	})
}

var _ TelemetryService = &telemetryService{}

type telemetryService struct {
	telemetryClient workflowsv1connect.TelemetryQueryServiceClient
	tracer          trace.Tracer
}

func newTelemetryService(telemetryClient workflowsv1connect.TelemetryQueryServiceClient, tracer trace.Tracer) TelemetryService {
	return &telemetryService{
		telemetryClient: telemetryClient,
		tracer:          tracer,
	}
}

func (s *telemetryService) QueryJobLogs(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection, filters *workflowsv1.LogQueryFilters) (*workflowsv1.PaginatedLogsData, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/query_logs", func(ctx context.Context) (*workflowsv1.PaginatedLogsData, error) {
		res, err := s.telemetryClient.QueryJobLogs(ctx, workflowsv1.QueryJobLogsRequest_builder{
			JobId:         tileboxv1.NewUUID(jobID),
			TaskId:        taskID,
			Page:          page,
			SortDirection: sortDirection,
			Filters:       filters,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to query job logs: %w", err)
		}

		return res, nil
	})
}

func (s *telemetryService) GetJobLogMessageCounts(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID) (*workflowsv1.GetLogMessageCountsResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/count_logs", func(ctx context.Context) (*workflowsv1.GetLogMessageCountsResponse, error) {
		res, err := s.telemetryClient.GetJobLogMessageCounts(ctx, workflowsv1.GetJobLogMessageCountsRequest_builder{
			JobId: tileboxv1.NewUUID(jobID), TaskId: taskID,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to count job logs: %w", err)
		}
		return res, nil
	})
}

func (s *telemetryService) QueryJobSpans(ctx context.Context, jobID uuid.UUID, taskID *tileboxv1.ID, page *tileboxv1.Pagination, sortDirection *tileboxv1.SortDirection) (*workflowsv1.PaginatedSpansData, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/jobs/query_spans", func(ctx context.Context) (*workflowsv1.PaginatedSpansData, error) {
		res, err := s.telemetryClient.QueryJobSpans(ctx, workflowsv1.QueryJobSpansRequest_builder{
			JobId:         tileboxv1.NewUUID(jobID),
			TaskId:        taskID,
			Page:          page,
			SortDirection: sortDirection,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to query job spans: %w", err)
		}

		return res, nil
	})
}

type TaskService interface {
	NextTask(ctx context.Context, computedTask *workflowsv1.ComputedTask, nextTaskToRun *workflowsv1.NextTaskToRun) (*workflowsv1.NextTaskResponse, error)
	TaskFailed(ctx context.Context, taskID uuid.UUID, display string, cancelJob bool, progressUpdates []*workflowsv1.Progress) (*workflowsv1.TaskStateResponse, error)
	ExtendTaskLease(ctx context.Context, taskID uuid.UUID, requestedLease time.Duration) (*workflowsv1.TaskLease, error)
}

var _ TaskService = &taskService{}

type taskService struct {
	taskClient workflowsv1connect.TaskServiceClient
	tracer     trace.Tracer
}

func newTaskService(taskClient workflowsv1connect.TaskServiceClient, tracer trace.Tracer) TaskService {
	return &taskService{
		taskClient: taskClient,
		tracer:     tracer,
	}
}

func (s *taskService) NextTask(ctx context.Context, computedTask *workflowsv1.ComputedTask, nextTaskToRun *workflowsv1.NextTaskToRun) (*workflowsv1.NextTaskResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/tasks/next", func(ctx context.Context) (*workflowsv1.NextTaskResponse, error) {
		res, err := s.taskClient.NextTask(ctx, workflowsv1.NextTaskRequest_builder{
			ComputedTask:  computedTask,
			NextTaskToRun: nextTaskToRun,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to get next task: %w", err)
		}

		return res, nil
	})
}

func (s *taskService) TaskFailed(ctx context.Context, taskID uuid.UUID, display string, wasWorkflowError bool, progressUpdates []*workflowsv1.Progress) (*workflowsv1.TaskStateResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/tasks/failed", func(ctx context.Context) (*workflowsv1.TaskStateResponse, error) {
		res, err := s.taskClient.TaskFailed(ctx, workflowsv1.TaskFailedRequest_builder{
			TaskId:           tileboxv1.NewUUID(taskID),
			Display:          display,
			WasWorkflowError: wasWorkflowError,
			ProgressUpdates:  progressUpdates,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to mark task as failed: %w", err)
		}

		return res, nil
	})
}

func (s *taskService) ExtendTaskLease(ctx context.Context, taskID uuid.UUID, requestedLease time.Duration) (*workflowsv1.TaskLease, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/tasks/lease", func(ctx context.Context) (*workflowsv1.TaskLease, error) {
		res, err := s.taskClient.ExtendTaskLease(ctx, workflowsv1.TaskLeaseRequest_builder{
			TaskId:         tileboxv1.NewUUID(taskID),
			RequestedLease: durationpb.New(requestedLease),
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to extend task lease: %w", err)
		}

		return res, nil
	})
}

type WorkflowService interface {
	CreateCluster(ctx context.Context, name, description, slug string) (*workflowsv1.Cluster, error)
	UpdateCluster(ctx context.Context, slug string, name, description *string) (*workflowsv1.Cluster, error)
	GetCluster(ctx context.Context, slug string) (*workflowsv1.Cluster, error)
	GetClusterRunnerEnvironment(ctx context.Context, slug string) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error)
	DeleteCluster(ctx context.Context, slug string) error
	ListClusters(ctx context.Context) (*workflowsv1.ListClustersResponse, error)

	CreateWorkflow(ctx context.Context, name, projectSlug, summary string, description *string, legacyTaskAliases *bool) (*workflowsv1.Workflow, error)
	ListWorkflows(ctx context.Context, page *tileboxv1.Pagination) (*workflowsv1.ListWorkflowsResponse, error)
	ListPublicWorkflows(ctx context.Context, page *tileboxv1.Pagination) (*workflowsv1.ListPublicWorkflowsResponse, error)
	GetWorkflow(ctx context.Context, reference string) (*workflowsv1.Workflow, error)
	UpdateWorkflow(ctx context.Context, reference string, name, summary, description *string) (*workflowsv1.Workflow, error)
	DeleteWorkflow(ctx context.Context, reference string) error
	PublishWorkflowRelease(ctx context.Context, workflowReference string, artifactID uuid.UUID, content *ReleaseContent) (*workflowsv1.WorkflowRelease, error)
	UnpublishWorkflowRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID) error
	DeployWorkflowRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID, clusterSlugs []string) (*workflowsv1.DeployWorkflowReleaseResponse, error)
	UndeployWorkflowRelease(ctx context.Context, workflowReference string, releaseID *uuid.UUID, clusterSlugs []string) (*workflowsv1.UndeployWorkflowReleaseResponse, error)
}

var _ WorkflowService = &workflowService{}

type workflowService struct {
	workflowClient workflowsv1connect.WorkflowsServiceClient
	tracer         trace.Tracer
}

func newWorkflowService(workflowClient workflowsv1connect.WorkflowsServiceClient, tracer trace.Tracer) WorkflowService {
	return &workflowService{
		workflowClient: workflowClient,
		tracer:         tracer,
	}
}

func (s *workflowService) CreateCluster(ctx context.Context, name, description, slug string) (*workflowsv1.Cluster, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/clusters/create", func(ctx context.Context) (*workflowsv1.Cluster, error) {
		res, err := s.workflowClient.CreateCluster(ctx, workflowsv1.CreateClusterRequest_builder{
			Name:        name,
			Description: description,
			Slug:        slug,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to create cluster: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) UpdateCluster(ctx context.Context, slug string, name, description *string) (*workflowsv1.Cluster, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/clusters/update", func(ctx context.Context) (*workflowsv1.Cluster, error) {
		res, err := s.workflowClient.UpdateCluster(ctx, workflowsv1.UpdateClusterRequest_builder{
			ClusterSlug: slug,
			Name:        name,
			Description: description,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to update cluster: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) GetCluster(ctx context.Context, slug string) (*workflowsv1.Cluster, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/clusters/get", func(ctx context.Context) (*workflowsv1.Cluster, error) {
		res, err := s.workflowClient.GetCluster(ctx, workflowsv1.GetClusterRequest_builder{
			ClusterSlug: slug,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) GetClusterRunnerEnvironment(ctx context.Context, slug string) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/clusters/get_runner_environment", func(ctx context.Context) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
		res, err := s.workflowClient.GetClusterRunnerEnvironment(ctx, workflowsv1.GetClusterRunnerEnvironmentRequest_builder{
			ClusterSlug: slug,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster runner environment: %w", err)
		}
		return res, nil
	})
}

func (s *workflowService) DeleteCluster(ctx context.Context, slug string) error {
	return observability.WithSpan(ctx, s.tracer, "workflows/clusters/delete", func(ctx context.Context) error {
		_, err := s.workflowClient.DeleteCluster(ctx, workflowsv1.DeleteClusterRequest_builder{
			ClusterSlug: slug,
		}.Build())
		if err != nil {
			return fmt.Errorf("failed to delete cluster: %w", err)
		}

		return nil
	})
}

func (s *workflowService) ListClusters(ctx context.Context) (*workflowsv1.ListClustersResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/clusters/list", func(ctx context.Context) (*workflowsv1.ListClustersResponse, error) {
		res, err := s.workflowClient.ListClusters(ctx, &workflowsv1.ListClustersRequest{})
		if err != nil {
			return nil, fmt.Errorf("failed to list clusters: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) CreateWorkflow(ctx context.Context, name, projectSlug, summary string, description *string, legacyTaskAliases *bool) (*workflowsv1.Workflow, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/create", func(ctx context.Context) (*workflowsv1.Workflow, error) {
		res, err := s.workflowClient.CreateWorkflow(ctx, workflowsv1.CreateWorkflowRequest_builder{
			Name:              name,
			ProjectSlug:       projectSlug,
			Summary:           summary,
			Description:       description,
			LegacyTaskAliases: legacyTaskAliases,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to create workflow: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) ListWorkflows(ctx context.Context, page *tileboxv1.Pagination) (*workflowsv1.ListWorkflowsResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/list", func(ctx context.Context) (*workflowsv1.ListWorkflowsResponse, error) {
		res, err := s.workflowClient.ListWorkflows(ctx, workflowsv1.ListWorkflowsRequest_builder{Page: page}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to list workflows: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) ListPublicWorkflows(ctx context.Context, page *tileboxv1.Pagination) (*workflowsv1.ListPublicWorkflowsResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/list_public", func(ctx context.Context) (*workflowsv1.ListPublicWorkflowsResponse, error) {
		res, err := s.workflowClient.ListPublicWorkflows(ctx, workflowsv1.ListPublicWorkflowsRequest_builder{Page: page}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to list public workflows: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) GetWorkflow(ctx context.Context, reference string) (*workflowsv1.Workflow, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/get", func(ctx context.Context) (*workflowsv1.Workflow, error) {
		res, err := s.workflowClient.GetWorkflow(ctx, workflowsv1.GetWorkflowRequest_builder{
			WorkflowReference: reference,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to get workflow: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) UpdateWorkflow(ctx context.Context, reference string, name, summary, description *string) (*workflowsv1.Workflow, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/update", func(ctx context.Context) (*workflowsv1.Workflow, error) {
		res, err := s.workflowClient.UpdateWorkflow(ctx, workflowsv1.UpdateWorkflowRequest_builder{
			WorkflowReference: reference,
			Name:              name,
			Summary:           summary,
			Description:       description,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to update workflow: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) DeleteWorkflow(ctx context.Context, reference string) error {
	return observability.WithSpan(ctx, s.tracer, "workflows/workflows/delete", func(ctx context.Context) error {
		_, err := s.workflowClient.DeleteWorkflow(ctx, workflowsv1.DeleteWorkflowRequest_builder{
			WorkflowReference: reference,
		}.Build())
		if err != nil {
			return fmt.Errorf("failed to delete workflow: %w", err)
		}

		return nil
	})
}

func (s *workflowService) PublishWorkflowRelease(ctx context.Context, workflowReference string, artifactID uuid.UUID, content *ReleaseContent) (*workflowsv1.WorkflowRelease, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/publish_release", func(ctx context.Context) (*workflowsv1.WorkflowRelease, error) {
		protoContent, err := releaseContentToProto(content)
		if err != nil {
			return nil, err
		}

		res, err := s.workflowClient.PublishWorkflowRelease(ctx, workflowsv1.PublishWorkflowReleaseRequest_builder{
			WorkflowReference: workflowReference,
			ArtifactId:        tileboxv1.NewUUID(artifactID),
			Content:           protoContent,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to publish workflow release: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) UnpublishWorkflowRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID) error {
	return observability.WithSpan(ctx, s.tracer, "workflows/workflows/unpublish_release", func(ctx context.Context) error {
		_, err := s.workflowClient.UnpublishWorkflowRelease(ctx, workflowsv1.UnpublishWorkflowReleaseRequest_builder{
			WorkflowReference: workflowReference,
			ReleaseId:         tileboxv1.NewUUID(releaseID),
		}.Build())
		if err != nil {
			return fmt.Errorf("failed to unpublish workflow release: %w", err)
		}

		return nil
	})
}

func (s *workflowService) DeployWorkflowRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID, clusterSlugs []string) (*workflowsv1.DeployWorkflowReleaseResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/deploy_release", func(ctx context.Context) (*workflowsv1.DeployWorkflowReleaseResponse, error) {
		res, err := s.workflowClient.DeployWorkflowRelease(ctx, workflowsv1.DeployWorkflowReleaseRequest_builder{
			WorkflowReference: workflowReference,
			ReleaseId:         tileboxv1.NewUUID(releaseID),
			ClusterSlugs:      clusterSlugs,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to deploy workflow release: %w", err)
		}

		return res, nil
	})
}

func (s *workflowService) UndeployWorkflowRelease(ctx context.Context, workflowReference string, releaseID *uuid.UUID, clusterSlugs []string) (*workflowsv1.UndeployWorkflowReleaseResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "workflows/workflows/undeploy_release", func(ctx context.Context) (*workflowsv1.UndeployWorkflowReleaseResponse, error) {
		var releaseIDProto *tileboxv1.ID
		if releaseID != nil {
			// NewUUID treats uuid.Nil as absent, which would unintentionally remove all releases.
			releaseIDProto = tileboxv1.ID_builder{Uuid: releaseID[:]}.Build()
		}
		res, err := s.workflowClient.UndeployWorkflowRelease(ctx, workflowsv1.UndeployWorkflowReleaseRequest_builder{
			WorkflowReference: workflowReference,
			ReleaseId:         releaseIDProto,
			ClusterSlugs:      clusterSlugs,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to undeploy workflow release: %w", err)
		}

		return res, nil
	})
}
