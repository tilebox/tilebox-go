package workflows

import (
	"context"

	"github.com/google/uuid"
)

type taskInfoContextKey struct{}

// TaskInfo contains immutable metadata about the currently executing task.
type TaskInfo struct {
	// JobID is the UUID of the job that owns the currently executing task.
	JobID uuid.UUID
	// TaskID is the UUID of the currently executing task.
	TaskID uuid.UUID
	// WorkflowID is the UUID of the workflow scope for this task, or uuid.Nil for unscoped tasks.
	WorkflowID uuid.UUID
	// Cluster is the slug of the cluster running the current task.
	Cluster string
	// RetryCount is the number of prior failed attempts for this task (0 on the first attempt).
	RetryCount int64
}

// GetTaskInfo returns metadata about the currently executing task from ctx.
//
// If ctx was not created by a TaskRunner and no TaskInfo was injected via WithTaskInfo,
// GetTaskInfo returns a zero-value TaskInfo.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute, or a context populated via WithTaskInfo.
//
// Returns: A TaskInfo value describing the current task, or a zero-value TaskInfo outside a task context.
func GetTaskInfo(ctx context.Context) TaskInfo {
	if ctx == nil {
		return TaskInfo{}
	}
	if override, ok := ctx.Value(taskInfoContextKey{}).(TaskInfo); ok {
		return override
	}
	execCtx := getTaskExecutionContext(ctx)
	if execCtx == nil {
		return TaskInfo{}
	}
	var cluster string
	if execCtx.runner != nil {
		cluster = execCtx.runner.cluster
	}
	return TaskInfo{
		JobID:      execCtx.CurrentTask.GetJob().GetId().AsUUID(),
		TaskID:     execCtx.CurrentTask.GetId().AsUUID(),
		WorkflowID: execCtx.CurrentTask.GetIdentifier().GetWorkflowId().AsUUID(),
		Cluster:    cluster,
		RetryCount: execCtx.CurrentTask.GetRetryCount(),
	}
}

// WithTaskInfo returns a derived context carrying info so GetTaskInfo(ctx) resolves to it.
// Intended for unit tests and helpers that invoke task Execute methods outside a TaskRunner,
// or to override task metadata for a sub-operation. Passing a zero-value TaskInfo clears any runner metadata.
//
// Parameters:
//   - ctx: Parent context.
//   - info: Task metadata to attach.
//
// Returns: A derived context carrying info.
func WithTaskInfo(ctx context.Context, info TaskInfo) context.Context {
	return context.WithValue(ctx, taskInfoContextKey{}, info)
}

// TaskDisplay returns the current display label for the executing task, or an empty string
// if ctx is not a task execution context or no display label is set.
// Safe to call concurrently from goroutines within the same task execution.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute.
//
// Returns: The current task display label, or "" outside a task execution context.
func TaskDisplay(ctx context.Context) string {
	execCtx := getTaskExecutionContext(ctx)
	if execCtx == nil {
		return ""
	}
	return execCtx.getDisplay()
}

// SetTaskDisplay sets the display label shown for the current task in job views and task graphs.
// If ctx is not a task execution context, SetTaskDisplay is a no-op.
// Safe to call concurrently from goroutines within the same task execution.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute.
//   - display: New display label reported when the task finishes.
func SetTaskDisplay(ctx context.Context, display string) {
	execCtx := getTaskExecutionContext(ctx)
	if execCtx == nil {
		return
	}
	execCtx.setDisplay(display)
}
