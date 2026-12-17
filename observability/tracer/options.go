package tracer

import (
	"time"
)

// Options contain the configuration for tracing.
type Options struct {
	Endpoint       string
	Headers        map[string]string
	ExportInterval time.Duration
}

type Option func(*Options)

// WithEndpointURL sets the full OTLP/HTTP endpoint URL (scheme, host, port, and path) for trace export.
func WithEndpointURL(endpoint string) Option {
	return func(cfg *Options) {
		cfg.Endpoint = endpoint
	}
}

// WithHeaders sets HTTP headers sent with each OTLP export request, replacing any earlier headers.
func WithHeaders(headers map[string]string) Option {
	return func(cfg *Options) {
		cfg.Headers = headers
	}
}

// WithExportInterval sets the maximum delay between batched span exports.
// Defaults to 5s; zero or negative disables batching and exports synchronously.
func WithExportInterval(exportInterval time.Duration) Option {
	return func(cfg *Options) {
		cfg.ExportInterval = exportInterval
	}
}
