package workflows

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"connectrpc.com/connect/v2"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
)

type (
	datasetsContextKey struct{}
	storageContextKey  struct{}
	jobsContextKey     struct{}

	datasetsOverride struct{ client *datasets.Client }
	storageOverride  struct{ client *storage.Client }
	jobsOverride     struct{ client JobClient }

	taskClients struct {
		datasets *datasets.Client
		storage  *storage.Client
		jobs     JobClient
	}

	errTransport struct {
		err error
	}
)

// ErrNotInTaskContext is returned by RPC calls on clients obtained from Datasets, Storage,
// or Jobs when ctx was not created by a TaskRunner and no client was injected via
// WithDatasets, WithStorage, or WithJobs.
var ErrNotInTaskContext = errors.New("client is not available outside a task execution context")

var (
	missingDatasetsClient = sync.OnceValue(func() *datasets.Client {
		return datasets.NewClient(
			connect.NewClient(errTransport{err: fmt.Errorf("workflows.Datasets: %w", ErrNotInTaskContext)}),
			datasets.WithDisableTracing(),
		)
	})
	missingStorageClient = sync.OnceValue(func() *storage.Client {
		return storage.NewClient(
			connect.NewClient(errTransport{err: fmt.Errorf("workflows.Storage: %w", ErrNotInTaskContext)}),
			storage.WithDisableTracing(),
		)
	})
	missingJobsClient = sync.OnceValue(func() JobClient {
		return NewClient(
			connect.NewClient(errTransport{err: fmt.Errorf("workflows.Jobs: %w", ErrNotInTaskContext)}),
			WithDisableTracing(),
		).Jobs
	})
)

// Datasets returns the runner's authenticated Tilebox Datasets client (*datasets.Client)
// bound to the current task execution context.
// All tasks executed by the same TaskRunner share the same client instance and underlying connection pool.
//
// If ctx was not created by a TaskRunner (and no client was injected via WithDatasets),
// Datasets returns a non-nil *datasets.Client whose RPC calls fail with an error wrapping ErrNotInTaskContext.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute, or a context populated via WithDatasets.
//
// Returns: A non-nil *datasets.Client for querying, ingesting, and managing Tilebox Datasets.
func Datasets(ctx context.Context) *datasets.Client {
	if ctx == nil {
		return missingDatasetsClient()
	}
	if override, ok := ctx.Value(datasetsContextKey{}).(datasetsOverride); ok {
		if override.client != nil {
			return override.client
		}
		return missingDatasetsClient()
	}
	if execCtx := getTaskExecutionContext(ctx); execCtx != nil && execCtx.runner != nil && execCtx.runner.clients.datasets != nil {
		return execCtx.runner.clients.datasets
	}
	return missingDatasetsClient()
}

// Storage returns the runner's authenticated Tilebox Storage client (*storage.Client)
// bound to the current task execution context.
// All tasks executed by the same TaskRunner share the same client instance and underlying connection pool;
// do not mutate exported fields (such as Subscriptions) on the returned client.
// S3-compatible locations (including Tilebox-hosted buckets) work out of the box; for Google Cloud Storage
// or Azure Blob Storage locations, register the driver with a blank import
// (_ "github.com/tilebox/tilebox-go/storage/v1/gcs" or _ "github.com/tilebox/tilebox-go/storage/v1/azure").
// Pass storage.WithReadAccess() when opening buckets only for reading.
//
// If ctx was not created by a TaskRunner (and no client was injected via WithStorage),
// Storage returns a non-nil *storage.Client whose RPC calls fail with an error wrapping ErrNotInTaskContext.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute, or a context populated via WithStorage.
//
// Returns: A non-nil *storage.Client for opening buckets, listing objects, and managing Tilebox Storage locations.
func Storage(ctx context.Context) *storage.Client {
	if ctx == nil {
		return missingStorageClient()
	}
	if override, ok := ctx.Value(storageContextKey{}).(storageOverride); ok {
		if override.client != nil {
			return override.client
		}
		return missingStorageClient()
	}
	if execCtx := getTaskExecutionContext(ctx); execCtx != nil && execCtx.runner != nil && execCtx.runner.clients.storage != nil {
		return execCtx.runner.clients.storage
	}
	return missingStorageClient()
}

// Jobs returns the runner's authenticated Tilebox Workflows Jobs client (JobClient)
// bound to the current task execution context.
// All tasks executed by the same TaskRunner share the same client instance and underlying connection pool.
// Jobs submitted through this client remain unscoped unless job.WithWorkflow or job.WithWorkflowID is passed.
//
// If ctx was not created by a TaskRunner (and no client was injected via WithJobs),
// Jobs returns a non-nil JobClient whose RPC calls fail with an error wrapping ErrNotInTaskContext.
//
// Parameters:
//   - ctx: Task execution context passed to ExecutableTask.Execute, or a context populated via WithJobs.
//
// Returns: A non-nil JobClient for submitting, inspecting, querying, and canceling Tilebox Workflows jobs.
func Jobs(ctx context.Context) JobClient {
	if ctx == nil {
		return missingJobsClient()
	}
	if override, ok := ctx.Value(jobsContextKey{}).(jobsOverride); ok {
		if override.client != nil {
			return override.client
		}
		return missingJobsClient()
	}
	if execCtx := getTaskExecutionContext(ctx); execCtx != nil && execCtx.runner != nil && execCtx.runner.clients.jobs != nil {
		return execCtx.runner.clients.jobs
	}
	return missingJobsClient()
}

// WithDatasets returns a derived context carrying c so Datasets(ctx) resolves to it.
// Intended for unit tests and helpers that invoke task Execute methods outside a TaskRunner,
// or to override the runner's Datasets client for a sub-operation. Passing nil hides any runner client
// so Datasets(ctx) returns the non-nil ErrNotInTaskContext fallback client.
//
// Parameters:
//   - ctx: Parent context.
//   - c: Tilebox Datasets client to attach, or nil to clear.
//
// Returns: A derived context carrying c.
func WithDatasets(ctx context.Context, c *datasets.Client) context.Context {
	return context.WithValue(ctx, datasetsContextKey{}, datasetsOverride{client: c})
}

// WithStorage returns a derived context carrying c so Storage(ctx) resolves to it.
// Intended for unit tests and helpers that invoke task Execute methods outside a TaskRunner,
// or to override the runner's Storage client for a sub-operation. Passing nil hides any runner client
// so Storage(ctx) returns the non-nil ErrNotInTaskContext fallback client.
//
// Parameters:
//   - ctx: Parent context.
//   - c: Tilebox Storage client to attach, or nil to clear.
//
// Returns: A derived context carrying c.
func WithStorage(ctx context.Context, c *storage.Client) context.Context {
	return context.WithValue(ctx, storageContextKey{}, storageOverride{client: c})
}

// WithJobs returns a derived context carrying c so Jobs(ctx) resolves to it.
// Intended for unit tests and helpers that invoke task Execute methods outside a TaskRunner,
// or to override the runner's Jobs client for a sub-operation. Passing nil hides any runner client
// so Jobs(ctx) returns the non-nil ErrNotInTaskContext fallback client.
//
// Parameters:
//   - ctx: Parent context.
//   - c: Tilebox Workflows Jobs client to attach, or nil to clear.
//
// Returns: A derived context carrying c.
func WithJobs(ctx context.Context, c JobClient) context.Context {
	return context.WithValue(ctx, jobsContextKey{}, jobsOverride{client: normalizeJobClient(c)})
}

func normalizeJobClient(c JobClient) JobClient {
	if c == nil {
		return nil
	}
	v := reflect.ValueOf(c)
	switch v.Kind() { //nolint:exhaustive // Only nillable reflect kinds can hold a typed nil.
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if v.IsNil() {
			return nil
		}
	}
	return c
}

func (t errTransport) NewClientStream(_ context.Context, _ connect.Spec) (connect.ClientStream, error) {
	return nil, t.err
}
