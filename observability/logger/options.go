package logger

import (
	"log/slog"
	"time"
)

// Options contain the configuration for logging.
type Options struct {
	Level          slog.Level
	Endpoint       string
	Headers        map[string]string
	ExportInterval time.Duration
}

type Option func(*Options)

// WithLevel sets the minimum log level handled by the logger. Defaults to slog.LevelInfo.
func WithLevel(level slog.Level) Option {
	return func(cfg *Options) {
		cfg.Level = level
	}
}

// WithEndpointURL sets the full OTLP/HTTP endpoint URL (scheme, host, port, and path) for log export.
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

// WithExportInterval sets the maximum delay between batched log exports.
// Defaults to 1s; zero or negative disables batching and exports synchronously.
func WithExportInterval(exportInterval time.Duration) Option {
	return func(cfg *Options) {
		cfg.ExportInterval = exportInterval
	}
}
