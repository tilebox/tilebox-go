// Package tilebox is the Go client for Tilebox.
//
// Usage:
//
//	import "github.com/tilebox/tilebox-go/client" // Shared RPC client configuration
//	import "github.com/tilebox/tilebox-go/datasets/v1" // When using Datasets
//	import "github.com/tilebox/tilebox-go/storage/v1" // When managing storage locations or listing objects
//	import "github.com/tilebox/tilebox-go/storage/v1/bucket" // When opening a Go Cloud bucket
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
// options. Domain constructors do not configure telemetry exporters. Call
// workflows.ConfigureTileboxTelemetry(ctx, apiURL, apiKey) before constructing
// domain clients to export traces and logs to Tilebox.
//
// List all datasets:
//
//	allDatasets, err := datasetsClient.Datasets.List(ctx)
//
// For examples on how to use the library, see the [examples] directory.
//
// [examples]: https://github.com/tilebox/tilebox-go/tree/main/examples
package tilebox
