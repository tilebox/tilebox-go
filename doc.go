// Package tilebox is the Go client for Tilebox.
//
// Usage:
//
//	import "github.com/tilebox/tilebox-go/client" // Shared RPC client configuration
//	import "github.com/tilebox/tilebox-go/datasets/v1" // When using Datasets
//	import "github.com/tilebox/tilebox-go/storage/v1" // When managing storage locations, listing objects, or opening S3-compatible buckets
//	import _ "github.com/tilebox/tilebox-go/storage/v1/gcs" // Optional driver for opening GCS buckets
//	import _ "github.com/tilebox/tilebox-go/storage/v1/azure" // Optional driver for opening Azure Blob buckets
//	import "github.com/tilebox/tilebox-go/workflows/v1" // When using Workflows
//	import "github.com/tilebox/tilebox-go/observability" // When using observability helpers
//	import "github.com/tilebox/tilebox-go/observability/logger" // When using logging helpers
//	import "github.com/tilebox/tilebox-go/observability/tracer" // When using tracing helpers
//	import "github.com/tilebox/tilebox-go/query" // When using query helpers
//
// To construct a client:
//
//	rpcClient := client.New()
//	datasetsClient := datasets.NewClient(rpcClient)
//	storageClient := storage.NewClient(rpcClient)
//	workflowsClient := workflows.NewClient(rpcClient)
//
// Configure URL, authentication, metadata, transport, and retries through client.New
// options. TaskRunner automatically enables Tilebox OTLP trace and log export using
// client.New's HTTP(S) URL and API key unless runner.WithDisableTelemetry is set.
// Call workflows.ConfigureTileboxTelemetry(ctx) explicitly to export telemetry outside
// a TaskRunner or customize the exported log level.
//
// List all datasets:
//
//	allDatasets, err := datasetsClient.List(ctx)
//
// For examples on how to use the library, see the [examples] directory.
//
// [examples]: https://github.com/tilebox/tilebox-go/tree/main/examples
package tilebox
