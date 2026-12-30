package workflowtest

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/workflowbridge"
	workflows "github.com/tilebox/tilebox-go/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
)

// SubmittedJob records a job submitted through Jobs.Submit.
type SubmittedJob struct {
	// Job is a snapshot of the submitted job metadata.
	Job *workflows.Job
	// Tasks holds the round-tripped root tasks submitted with the job.
	Tasks []workflows.Task
	// ClusterSlug is the cluster slug passed via job.WithClusterSlug, or empty if defaulted.
	ClusterSlug string
	// MaxRetries is the retry limit passed via job.WithMaxRetries.
	MaxRetries int64
	// WorkflowID is the workflow UUID passed via job.WithWorkflowID, or uuid.Nil if unset.
	WorkflowID uuid.UUID
	// WorkflowReference is the workflow reference passed via job.WithWorkflow, or empty if unset.
	WorkflowReference string
}

// Jobs is an in-memory recording stand-in for workflows.JobClient used in tests.
// Submit validates options, round-trips every task through Tilebox serialization, and
// records the submission in Submitted. Safe for concurrent use.
type Jobs struct {
	mu        sync.Mutex
	submitted []SubmittedJob
	jobsByID  map[uuid.UUID]*workflows.Job
}

var _ workflows.JobClient = (*Jobs)(nil)

// NewJobs creates an empty in-memory Jobs fake implementing workflows.JobClient.
func NewJobs() *Jobs {
	return &Jobs{
		jobsByID: make(map[uuid.UUID]*workflows.Job),
	}
}

// Submitted returns a snapshot of all jobs submitted via Submit, in submission order.
func (j *Jobs) Submitted() []SubmittedJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]SubmittedJob, len(j.submitted))
	for i, s := range j.submitted {
		out[i] = SubmittedJob{
			Job:               cloneJob(s.Job),
			Tasks:             slices.Clone(s.Tasks),
			ClusterSlug:       s.ClusterSlug,
			MaxRetries:        s.MaxRetries,
			WorkflowID:        s.WorkflowID,
			WorkflowReference: s.WorkflowReference,
		}
	}
	return out
}

// Submit validates and records a new job in memory, round-tripping every task through serialization.
func (j *Jobs) Submit(ctx context.Context, jobName string, tasks []workflows.Task, options ...job.SubmitOption) (*workflows.Job, error) {
	return j.submitWithResolver(ctx, jobName, tasks, nil, options...)
}

// Get returns a previously submitted job by ID, or a Connect NotFound error if unknown.
func (j *Jobs) Get(ctx context.Context, jobID uuid.UUID) (*workflows.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	found, ok := j.jobsByID[jobID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("job %s not found", jobID))
	}
	return cloneJob(found), nil
}

// Cancel marks a submitted job as canceled, or returns a Connect NotFound error if unknown.
func (j *Jobs) Cancel(ctx context.Context, jobID uuid.UUID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	found, ok := j.jobsByID[jobID]
	if !ok {
		return connect.NewError(connect.CodeNotFound, fmt.Sprintf("job %s not found", jobID))
	}
	found.State = job.Canceled
	return nil
}

// Retry verifies that the job exists and returns 0 retried tasks.
func (j *Jobs) Retry(ctx context.Context, jobID uuid.UUID) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.jobsByID[jobID]; !ok {
		return 0, connect.NewError(connect.CodeNotFound, fmt.Sprintf("job %s not found", jobID))
	}
	return 0, nil
}

// Query yields matching jobs submitted to this fake.
func (j *Jobs) Query(ctx context.Context, options ...job.QueryOption) iter.Seq2[*workflows.Job, error] {
	return func(yield func(*workflows.Job, error) bool) {
		page, err := j.QueryPage(ctx, options...)
		if err != nil {
			yield(nil, err)
			return
		}
		for _, item := range page.Jobs {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// QueryPage returns matching jobs submitted to this fake as a single page.
func (j *Jobs) QueryPage(ctx context.Context, options ...job.QueryOption) (*workflows.JobPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var opts job.QueryOptions
	for _, opt := range options {
		if opt != nil {
			opt.ApplyQueryOption(&opts)
		}
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	matched := make([]*workflows.Job, 0, len(j.submitted))
	for _, sub := range j.submitted {
		cur := j.jobsByID[sub.Job.ID]
		if opts.Name != "" && cur.Name != opts.Name {
			continue
		}
		if len(opts.States) > 0 && !slices.Contains(opts.States, cur.State) {
			continue
		}
		if len(opts.ClusterSlugs) > 0 && !slices.Contains(opts.ClusterSlugs, sub.ClusterSlug) {
			continue
		}
		if len(opts.WorkflowReferences) > 0 && (sub.WorkflowReference == "" || !slices.Contains(opts.WorkflowReferences, sub.WorkflowReference)) {
			continue
		}
		matched = append(matched, cloneJob(cur))
	}
	if opts.SortDirection == job.Descending {
		slices.Reverse(matched)
	}
	if opts.Limit > 0 && int64(len(matched)) > opts.Limit {
		matched = matched[:opts.Limit]
	}
	return &workflows.JobPage{Jobs: matched}, nil
}

// ListTasks returns an empty task iterator for an existing job, or NotFound for an unknown job.
func (j *Jobs) ListTasks(ctx context.Context, jobID uuid.UUID, _ ...job.TaskListOption) iter.Seq2[*workflows.JobTask, error] {
	return emptyJobIter[*workflows.JobTask](ctx, j, jobID)
}

// ListTasksPage returns an empty task page for an existing job, or NotFound for an unknown job.
func (j *Jobs) ListTasksPage(ctx context.Context, jobID uuid.UUID, _ ...job.TaskPageOption) (*workflows.JobTaskPage, error) {
	if _, err := j.Get(ctx, jobID); err != nil {
		return nil, err
	}
	return &workflows.JobTaskPage{}, nil
}

// QueryTasks returns an empty task iterator for an existing job, or NotFound for an unknown job.
func (j *Jobs) QueryTasks(ctx context.Context, jobID uuid.UUID, _ ...job.TaskQueryOption) iter.Seq2[*workflows.JobTask, error] {
	return emptyJobIter[*workflows.JobTask](ctx, j, jobID)
}

// QueryTasksPage returns an empty task query page for an existing job, or NotFound for an unknown job.
func (j *Jobs) QueryTasksPage(ctx context.Context, jobID uuid.UUID, _ ...job.TaskQueryOption) (*workflows.JobTaskQueryPage, error) {
	if _, err := j.Get(ctx, jobID); err != nil {
		return nil, err
	}
	return &workflows.JobTaskQueryPage{}, nil
}

// CountLogs returns zero log counts for an existing job, or NotFound for an unknown job.
func (j *Jobs) CountLogs(ctx context.Context, jobID uuid.UUID, _ ...job.LogCountOption) (*workflows.LogMessageCounts, error) {
	if _, err := j.Get(ctx, jobID); err != nil {
		return nil, err
	}
	return &workflows.LogMessageCounts{}, nil
}

// QueryLogs returns an empty log iterator for an existing job, or NotFound for an unknown job.
func (j *Jobs) QueryLogs(ctx context.Context, jobID uuid.UUID, _ ...job.LogQueryOption) iter.Seq2[*workflows.LogRecord, error] {
	return emptyJobIter[*workflows.LogRecord](ctx, j, jobID)
}

// QueryLogsPage returns an empty log page for an existing job, or NotFound for an unknown job.
func (j *Jobs) QueryLogsPage(ctx context.Context, jobID uuid.UUID, _ ...job.LogQueryOption) (*workflows.LogPage, error) {
	if _, err := j.Get(ctx, jobID); err != nil {
		return nil, err
	}
	return &workflows.LogPage{}, nil
}

// QuerySpans returns an empty span iterator for an existing job, or NotFound for an unknown job.
func (j *Jobs) QuerySpans(ctx context.Context, jobID uuid.UUID, _ ...job.TelemetryQueryOption) iter.Seq2[*workflows.Span, error] {
	return emptyJobIter[*workflows.Span](ctx, j, jobID)
}

// QuerySpansPage returns an empty span page for an existing job, or NotFound for an unknown job.
func (j *Jobs) QuerySpansPage(ctx context.Context, jobID uuid.UUID, _ ...job.TelemetryQueryOption) (*workflows.SpanPage, error) {
	if _, err := j.Get(ctx, jobID); err != nil {
		return nil, err
	}
	return &workflows.SpanPage{}, nil
}

func (j *Jobs) submitWithResolver(
	ctx context.Context,
	jobName string,
	tasks []workflows.Task,
	resolve func(context.Context, string) (uuid.UUID, error),
	options ...job.SubmitOption,
) (*workflows.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, errors.New("at least one task must be submitted")
	}

	var opts job.SubmitOptions
	for _, opt := range options {
		if opt != nil {
			opt(&opts)
		}
	}
	if opts.WorkflowID != nil && opts.WorkflowReference != nil {
		return nil, errors.New("job.WithWorkflow and job.WithWorkflowID cannot be combined")
	}
	var workflowID uuid.UUID
	var workflowRef string
	if opts.WorkflowID != nil {
		if *opts.WorkflowID == uuid.Nil {
			return nil, errors.New("workflow ID must be nonzero")
		}
		workflowID = *opts.WorkflowID
	}
	if opts.WorkflowReference != nil {
		if strings.TrimSpace(*opts.WorkflowReference) == "" {
			return nil, errors.New("workflow reference must not be empty")
		}
		workflowRef = *opts.WorkflowReference
	}

	slugResolver := func(slug string) (uuid.UUID, error) {
		if resolve != nil {
			return resolve(ctx, slug)
		}
		return syntheticLocationID(slug), nil
	}

	roundTripped := make([]workflows.Task, len(tasks))
	for i, task := range tasks {
		meta, err := workflowbridge.PrepareTask(task, slugResolver)
		if err != nil {
			return nil, fmt.Errorf("prepare task %d: %w", i, err)
		}
		decoded, err := workflowbridge.UnmarshalTask(nil, meta.SubmittedType, meta.Input, false)
		if err != nil {
			return nil, fmt.Errorf("round-trip task %d: %w", i, err)
		}
		roundTripped[i] = decoded.(workflows.Task)
	}

	jobID := uuid.Must(uuid.NewV7())
	created := &workflows.Job{
		ID:          jobID,
		Name:        jobName,
		State:       job.Submitted,
		SubmittedAt: time.Now().UTC(),
		ExecutionStats: &workflows.ExecutionStats{
			TotalTasks: uint64(len(roundTripped)),
			TasksByState: []*workflows.TaskStateCount{
				{State: workflows.TaskQueued, Count: uint64(len(roundTripped))},
			},
		},
	}

	j.mu.Lock()
	j.jobsByID[jobID] = created
	j.submitted = append(j.submitted, SubmittedJob{
		Job:               created,
		Tasks:             roundTripped,
		ClusterSlug:       opts.ClusterSlug,
		MaxRetries:        opts.MaxRetries,
		WorkflowID:        workflowID,
		WorkflowReference: workflowRef,
	})
	j.mu.Unlock()

	return cloneJob(created), nil
}

// runnerJobsClient binds a runner's storage slug resolver to a *Jobs fake without mutating *Jobs.
type runnerJobsClient struct {
	*Jobs

	resolve func(context.Context, string) (uuid.UUID, error)
}

func (c runnerJobsClient) Submit(ctx context.Context, jobName string, tasks []workflows.Task, options ...job.SubmitOption) (*workflows.Job, error) {
	return c.submitWithResolver(ctx, jobName, tasks, c.resolve, options...)
}

func emptyJobIter[T any](ctx context.Context, j *Jobs, jobID uuid.UUID) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		if _, err := j.Get(ctx, jobID); err != nil {
			yield(zero, err)
		}
	}
}

func cloneJob(src *workflows.Job) *workflows.Job {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.Progress) > 0 {
		cp.Progress = make([]*workflows.ProgressIndicator, len(src.Progress))
		for i, p := range src.Progress {
			if p != nil {
				pCopy := *p
				cp.Progress[i] = &pCopy
			}
		}
	}
	if src.ExecutionStats != nil {
		stats := *src.ExecutionStats
		if len(src.ExecutionStats.TasksByState) > 0 {
			stats.TasksByState = make([]*workflows.TaskStateCount, len(src.ExecutionStats.TasksByState))
			for i, sc := range src.ExecutionStats.TasksByState {
				if sc != nil {
					scCopy := *sc
					stats.TasksByState[i] = &scCopy
				}
			}
		}
		cp.ExecutionStats = &stats
	}
	return &cp
}
