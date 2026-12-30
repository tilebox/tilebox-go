// Package storage manages Tilebox storage locations, object access, and notification subscriptions.
package storage

import (
	"connectrpc.com/connect/v2"
	"github.com/tilebox/tilebox-go/internal/storagebridge"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func init() { //nolint:gochecknoinits // Registers internal workflowtest client bridge without exporting test plumbing.
	storagebridge.NewClient = func(rpcClient *connect.Client, opener storagebridge.BucketOpener) any {
		c := NewClient(rpcClient, WithDisableTracing())
		c.bucketOpener = opener
		return c
	}
}

// Client manages registered storage locations, their access settings, and subscriptions.
// OpenBucket, OpenBucketByID, and OpenURI reuse cached access sessions per location and
// permission for this client. Update and Delete evict cached sessions.
type Client struct {
	Subscriptions SubscriptionClient
	service       *storageLocationService
	sessions      *clientSessionStore
	bucketOpener  storagebridge.BucketOpener
}

type clientConfig struct {
	tracerProvider trace.TracerProvider
}

// ClientOption configures a storage client.
type ClientOption func(*clientConfig)

// WithDisableTracing disables OpenTelemetry tracing for this client.
func WithDisableTracing() ClientOption {
	return func(cfg *clientConfig) { cfg.tracerProvider = noop.NewTracerProvider() }
}

// NewClient builds a storage client over a shared Connect client.
// Tracing uses the global tracer provider unless disabled.
func NewClient(rpcClient *connect.Client, options ...ClientOption) *Client {
	cfg := clientConfig{tracerProvider: otel.GetTracerProvider()}
	for _, option := range options {
		option(&cfg)
	}
	service := &storageLocationService{
		client: workflowsv1connect.NewStorageLocationServiceClient(rpcClient),
		tracer: cfg.tracerProvider.Tracer("tilebox.com/observability"),
	}
	return &Client{
		service:       service,
		Subscriptions: &subscriptionClient{service: service},
		sessions:      newClientSessionStore(),
	}
}
