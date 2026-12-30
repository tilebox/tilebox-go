package runner

import (
	"log/slog"

	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// NamedCache binds a cache name to a cache Target on a TaskRunner.
type NamedCache struct {
	// Name is the cache name passed to cache.Named (or cache.DefaultName for the default cache).
	Name string
	// Target specifies the backing storage target and codec for this cache.
	Target cache.Target
}

// Options contains the configuration for Tilebox Workflows Task Runner.
type Options struct {
	ClusterSlug               string
	Logger                    *slog.Logger
	MeterProvider             metric.MeterProvider
	DisableTelemetry          bool
	DisableClusterEnvironment bool
	DisableCache              bool

	NamedCaches []NamedCache
}

type Option func(*Options)

// WithClusterSlug selects the cluster slug to poll for tasks. Defaults to the default cluster.
func WithClusterSlug(clusterSlug string) Option {
	return func(cfg *Options) {
		cfg.ClusterSlug = clusterSlug
	}
}

// WithRunnerLogger sets the logger for runner lifecycle and task execution logs. Defaults to slog.Default().
func WithRunnerLogger(logger *slog.Logger) Option {
	return func(cfg *Options) {
		cfg.Logger = logger
	}
}

// WithDisableMetrics disables OpenTelemetry metrics for the task runner.
func WithDisableMetrics() Option {
	return func(cfg *Options) {
		cfg.MeterProvider = noop.NewMeterProvider()
	}
}

// WithDisableTelemetry disables automatic Tilebox OTLP trace and log export when creating a TaskRunner.
func WithDisableTelemetry() Option {
	return func(cfg *Options) {
		cfg.DisableTelemetry = true
	}
}

// WithDisableClusterEnvironment skips loading and applying cluster environment variables and secrets during RunForever and RunAll.
func WithDisableClusterEnvironment() Option {
	return func(cfg *Options) {
		cfg.DisableClusterEnvironment = true
	}
}

// WithDisableCache disables the default job-scoped cache on a TaskRunner.
// Tasks calling cache.Default(ctx) or cache.Named(ctx, ...) receive an error wrapping cache.ErrNoCache,
// and cache.Names(ctx) returns an empty slice.
// Cannot be combined with WithCache, WithNamedCache, WithCustomCache, or WithNamedCustomCache.
func WithDisableCache() Option {
	return func(cfg *Options) {
		cfg.DisableCache = true
	}
}

// WithCache configures the default ("default") job-scoped cache from a Tilebox Storage URI
// ("tbx://<slug>" or "tbx://<slug>/<prefix>").
// When no cache option is passed, TaskRunner lazily defaults to "tbx://default/cache".
//
// Parameters:
//   - uri: Tilebox Storage URI naming a saved location and optional path prefix.
//
// Options:
//   - cache.WithCodec: sets a custom entry serializer; defaults to cache.DefaultCodec().
func WithCache(uri string, options ...cache.Option) Option {
	return WithCustomCache(cache.URI(uri, options...))
}

// WithNamedCache registers a named job-scoped cache from a Tilebox Storage URI
// ("tbx://<slug>" or "tbx://<slug>/<prefix>"), accessed via cache.Named(ctx, name).
// May be passed multiple times for distinct cache names. If only named caches without "default"
// are configured, cache.Default(ctx) returns cache.ErrNoCache.
//
// Parameters:
//   - name: Unique cache name accessed via cache.Named(ctx, name).
//   - uri: Tilebox Storage URI naming a saved location and optional path prefix.
//
// Options:
//   - cache.WithCodec: sets a custom entry serializer; defaults to cache.DefaultCodec().
func WithNamedCache(name, uri string, options ...cache.Option) Option {
	return WithNamedCustomCache(name, cache.URI(uri, options...))
}

// WithCustomCache configures the default ("default") job-scoped cache using a cache.Target
// such as cache.LocalDir, cache.Memory, cache.LocationID, or cache.Bucket.
//
// Parameters:
//   - target: Backing cache target constructed with cache.URI, cache.LocationID, cache.LocalDir, cache.Memory, or cache.Bucket.
func WithCustomCache(target cache.Target) Option {
	return func(cfg *Options) {
		cfg.NamedCaches = append(cfg.NamedCaches, NamedCache{Name: cache.DefaultName, Target: target})
	}
}

// WithNamedCustomCache registers a named job-scoped cache using a cache.Target
// such as cache.LocalDir, cache.Memory, cache.LocationID, or cache.Bucket.
// May be passed multiple times for distinct cache names.
//
// Parameters:
//   - name: Unique cache name accessed via cache.Named(ctx, name).
//   - target: Backing cache target constructed with cache.URI, cache.LocationID, cache.LocalDir, cache.Memory, or cache.Bucket.
func WithNamedCustomCache(name string, target cache.Target) Option {
	return func(cfg *Options) {
		cfg.NamedCaches = append(cfg.NamedCaches, NamedCache{Name: name, Target: target})
	}
}
