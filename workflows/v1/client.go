package workflows

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"connectrpc.com/connect/v2"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	"github.com/tilebox/tilebox-go/internal/clientconfig"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/runner"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	otelTracerName = "tilebox.com/observability"
	otelMeterName  = otelTracerName
)

// Client is a Tilebox Workflows client.
type Client struct {
	Jobs                 JobClient
	Clusters             ClusterClient
	Workflows            WorkflowClient
	Automations          AutomationClient
	EnvironmentVariables EnvironmentVariableClient

	// Used by NewTaskRunner
	taskService       TaskService
	datasetsClient    *datasets.Client
	storageClient     *storage.Client
	telemetryEndpoint clientconfig.TelemetryEndpoint
	disableTracing    bool
}

// NewClient builds Workflows services over a shared Connect client.
// Use client.New for Tilebox defaults or supply your own native Connect client.
// Tracing uses the global tracer provider unless disabled. TaskRunner automatically
// enables Tilebox OTLP trace and log export using client.New's resolved HTTP(S) URL
// and API key unless runner.WithDisableTelemetry is passed. Call
// ConfigureTileboxTelemetry explicitly to export telemetry outside a TaskRunner or
// customize the exported log level.
func NewClient(rpcClient *connect.Client, options ...ClientOption) *Client {
	cfg := newClientConfig(options)
	jobConnectClient := workflowsv1connect.NewJobServiceClient(rpcClient)
	telemetryConnectClient := workflowsv1connect.NewTelemetryQueryServiceClient(rpcClient)
	taskConnectClient := workflowsv1connect.NewTaskServiceClient(rpcClient)
	workflowConnectClient := workflowsv1connect.NewWorkflowsServiceClient(rpcClient)
	automationConnectClient := workflowsv1connect.NewAutomationServiceClient(rpcClient)

	var datasetsOptions []datasets.ClientOption
	var storageOptions []storage.ClientOption
	if cfg.disableTracing {
		datasetsOptions = append(datasetsOptions, datasets.WithDisableTracing())
		storageOptions = append(storageOptions, storage.WithDisableTracing())
	}

	tracer := cfg.tracerProvider.Tracer(otelTracerName)
	workflowService := newWorkflowService(workflowConnectClient, tracer)
	automationService := &automationService{automationClient: automationConnectClient, tracer: tracer}
	telemetryEndpoint, _ := clientconfig.Lookup(rpcClient)
	datasetsClient := datasets.NewClient(rpcClient, datasetsOptions...)
	storageClient := storage.NewClient(rpcClient, storageOptions...)

	return &Client{
		Jobs: &jobClient{
			service:          newJobService(jobConnectClient, tracer),
			telemetryService: newTelemetryService(telemetryConnectClient, tracer),
			workflowService:  workflowService,
			storageClient:    storageClient,
		},
		Clusters:             &clusterClient{service: workflowService},
		Workflows:            &workflowClient{service: workflowService},
		Automations:          &automationClient{service: automationService, workflowService: workflowService},
		EnvironmentVariables: &environmentVariableClient{service: workflowsv1connect.NewResourceServiceClient(rpcClient), tracer: tracer},

		taskService:       newTaskService(taskConnectClient, tracer),
		datasetsClient:    datasetsClient,
		storageClient:     storageClient,
		telemetryEndpoint: telemetryEndpoint,
		disableTracing:    cfg.disableTracing,
	}
}

// NewTaskRunner creates a TaskRunner bound to a cluster, verifying the cluster exists on the server.
// By default, NewTaskRunner loads the cluster's environment variables and secrets via
// Clusters.GetRunnerEnvironment and applies them during RunForever and RunAll, restoring the
// host environment on return. Pass runner.WithDisableClusterEnvironment to opt out.
// When constructed from a client.New HTTP(S) client with an API key, NewTaskRunner automatically
// enables Tilebox OTLP trace and log export (respecting WithDisableTracing on the client) unless
// runner.WithDisableTelemetry is passed. Existing SDK tracer providers and custom slog handlers
// are preserved and composed with the Tilebox exporters.
// Metrics use the global OpenTelemetry meter provider unless disabled.
// Tasks executed by this runner can access shared authenticated clients via Datasets(ctx), Storage(ctx), and Jobs(ctx).
// By default, tasks get a lazy job-scoped cache backed by "tbx://default/cache"; call Close() when
// shutting down to flush pending telemetry and release any runner-opened cache buckets.
//
// Options:
//   - runner.WithClusterSlug: selects the cluster to poll; defaults to the default cluster.
//   - runner.WithRunnerLogger: sets the logger used by the runner; defaults to slog.Default().
//   - runner.WithDisableMetrics: disables OpenTelemetry metrics for the runner.
//   - runner.WithDisableTelemetry: disables automatic Tilebox OTLP trace and log export.
//   - runner.WithDisableClusterEnvironment: disables automatic cluster environment variable loading.
//   - runner.WithDisableCache: disables the default job-scoped cache; cannot be combined with cache options.
//   - runner.WithCache: configures the default job-scoped cache from a Tilebox Storage URI.
//   - runner.WithNamedCache: registers a named job-scoped cache from a Tilebox Storage URI.
//   - runner.WithCustomCache: configures the default job-scoped cache from a cache.Target.
//   - runner.WithNamedCustomCache: registers a named job-scoped cache from a cache.Target.
func (c *Client) NewTaskRunner(ctx context.Context, options ...runner.Option) (*TaskRunner, error) {
	var taskTracer trace.Tracer
	if c.disableTracing {
		taskTracer = noop.NewTracerProvider().Tracer(otelTracerName)
	}
	return newTaskRunnerWithConfig(ctx, taskRunnerConfig{
		service:       c.taskService,
		clusterClient: c.Clusters,
		clients: taskClients{
			datasets: c.datasetsClient,
			storage:  c.storageClient,
			jobs:     c.Jobs,
		},
		tracer:            taskTracer,
		telemetryEndpoint: c.telemetryEndpoint,
		disableTracing:    c.disableTracing,
	}, options...)
}

// NewPollingTaskRunner creates a PollingTaskRunner for a resolved cluster and custom TaskExecutor.
//
// Parameters:
//   - cluster: Resolved cluster with a non-empty Slug.
//   - executor: TaskExecutor responsible for reporting task capabilities and running claimed tasks.
//   - logger: Logger for runner events; nil defaults to slog.Default().
func (c *Client) NewPollingTaskRunner(cluster *Cluster, executor TaskExecutor, logger *slog.Logger) (*PollingTaskRunner, error) {
	if cluster == nil {
		return nil, errors.New("cluster is required")
	}
	if strings.TrimSpace(cluster.Slug) == "" {
		return nil, errors.New("cluster slug is required")
	}
	return NewPollingTaskRunner(c.taskService, cluster.Slug, executor, logger), nil
}

// clientConfig contains the configuration for Tilebox Workflows client.
type clientConfig struct {
	tracerProvider trace.TracerProvider
	disableTracing bool
}

// ClientOption configures a client.
type ClientOption func(*clientConfig)

// WithDisableTracing disables OpenTelemetry tracing for the client.
func WithDisableTracing() ClientOption {
	return func(cfg *clientConfig) {
		cfg.tracerProvider = noop.NewTracerProvider()
		cfg.disableTracing = true
	}
}

func newClientConfig(options []ClientOption) *clientConfig {
	cfg := &clientConfig{
		tracerProvider: otel.GetTracerProvider(), // use the global tracer provider by default
	}
	for _, option := range options {
		option(cfg)
	}

	return cfg
}
