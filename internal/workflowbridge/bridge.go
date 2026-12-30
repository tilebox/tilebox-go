// Package workflowbridge exposes internal seams so workflows/v1/workflowtest can reuse
// workflows/v1's task registration, payload serialization, execution context, and slog
// fanout without duplicating logic or exporting plumbing on workflows/v1.
package workflowbridge

import (
	"context"
	"log/slog"
	"reflect"

	"github.com/google/uuid"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"go.opentelemetry.io/otel/trace"
)

// ProgressUpdate captures one progress indicator update recorded during a task execution.
type ProgressUpdate struct {
	Label string
	Total uint64
	Done  uint64
}

// SubmittedSubtask captures a single subtask queued by a task via SubmitSubtask/SubmitSubtasks.
type SubmittedSubtask struct {
	// SubmittedType is the concrete Go reflect.Type of the submitted task (unwrapped if TriggeredTask).
	SubmittedType reflect.Type
	ClusterSlug   string
	Name          string
	Version       string
	Display       string
	WorkflowID    uuid.UUID
	Input         []byte
	Dependencies  []uint32
	MaxRetries    int64
	Optional      bool
}

// ExecutionOutcome holds everything observed from one Execute call.
type ExecutionOutcome struct {
	Display  string
	Progress []ProgressUpdate
	Subtasks []SubmittedSubtask
	Err      error
}

// TaskRegistration validates and indexes registered ExecutableTask prototypes.
type TaskRegistration interface {
	Register(task any) error
	Lookup(name, version string) (any, bool)
}

// TaskMetadata identifies a prepared task payload.
type TaskMetadata struct {
	Name          string
	Version       string
	Display       string
	Input         []byte
	SubmittedType reflect.Type
}

// ContextConfig configures one in-process task execution context.
type ContextConfig struct {
	JobID      uuid.UUID
	TaskID     uuid.UUID
	WorkflowID uuid.UUID
	Cluster    string
	RetryCount int64
	Display    string
	Name       string
	Version    string
	Input      []byte
	Datasets   *datasets.Client
	Storage    *storage.Client
	Jobs       any // workflows.JobClient
	Caches     *cache.Registry
	Tracer     trace.Tracer
}

// Hooks populated by workflows/v1 init().
var (
	// NewRegistry creates a task prototype registry backed by TaskRunner's validation rules.
	NewRegistry func() TaskRegistration

	// PrepareTask validates and serializes a workflows.Task (resolving any StorageEventTask slug via resolveLocation).
	PrepareTask func(task any, resolveLocation func(slug string) (uuid.UUID, error)) (TaskMetadata, error)

	// UnmarshalTask deserializes input bytes into a fresh instance of prototype (or fallbackType if prototype is nil).
	// When wantExecutable is true, value types whose pointer implements ExecutableTask are returned as pointers.
	UnmarshalTask func(prototype any, fallbackType reflect.Type, input []byte, wantExecutable bool) (any, error)

	// Execute runs task inside a real taskExecutionContext with panic recovery matching TaskRunner.
	Execute func(ctx context.Context, cfg ContextConfig, task any) ExecutionOutcome

	// NewContext returns a task execution context wired to cfg's metadata, clients, caches, and tracer.
	NewContext func(ctx context.Context, cfg ContextConfig) context.Context

	// RegisterLogHandler installs handler on workflows/v1's default slog fanout and returns a cleanup func.
	RegisterLogHandler func(handler slog.Handler) func()
)
