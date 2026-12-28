package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/tilebox/tilebox-go/internal/clientconfig"
	"github.com/tilebox/tilebox-go/observability"
	"github.com/tilebox/tilebox-go/observability/logger"
	obstracer "github.com/tilebox/tilebox-go/observability/tracer"
	"go.opentelemetry.io/otel"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type (
	telemetryConfig struct {
		apiURL   string
		apiKey   string
		logLevel slog.Level
	}

	// TelemetryOption configures ConfigureTileboxTelemetry.
	TelemetryOption func(*telemetryConfig)

	traceHandle struct {
		provider  *sdktrace.TracerProvider
		processor sdktrace.SpanProcessor // nil when Tilebox created provider
	}

	telemetryHandle struct {
		traces      []traceHandle
		logProvider *sdklog.LoggerProvider
		logHandler  slog.Handler
	}

	telemetryManager struct {
		mu                   sync.Mutex
		activeEndpoint       clientconfig.TelemetryEndpoint
		traceEntries         map[*sdktrace.TracerProvider]func(context.Context)
		retiredTraceProvider *sdktrace.TracerProvider
		logProvider          *sdklog.LoggerProvider
		autoRefs             int
		autoHandle           telemetryHandle
	}
)

const (
	defaultTileboxAPIURL  = "https://api.tilebox.com"
	otlpLogsPath          = "/v1/logs"
	otlpTracesPath        = "/v1/traces"
	telemetryFlushTimeout = 5 * time.Second
)

var (
	tileboxTelemetryService = &observability.Service{Name: "tilebox-go"}
	tileboxTelemetry        = newTelemetryManager()
)

// WithTelemetryURL overrides the Tilebox API base URL used for OTLP trace and log export.
// Defaults to TILEBOX_API_URL, or https://api.tilebox.com when unset.
// Non-HTTP(S) URLs skip telemetry setup.
func WithTelemetryURL(apiURL string) TelemetryOption {
	return func(cfg *telemetryConfig) {
		cfg.apiURL = apiURL
	}
}

// WithTelemetryAPIKey overrides the API key used to authenticate OTLP trace and log exports.
// Defaults to TILEBOX_API_KEY. An empty key skips telemetry setup.
func WithTelemetryAPIKey(apiKey string) TelemetryOption {
	return func(cfg *telemetryConfig) {
		cfg.apiKey = apiKey
	}
}

// WithTelemetryLogLevel sets the minimum slog level exported to Tilebox.
// Defaults to slog.LevelInfo.
func WithTelemetryLogLevel(level slog.Level) TelemetryOption {
	return func(cfg *telemetryConfig) {
		cfg.logLevel = level
	}
}

// ConfigureTileboxTelemetry configures the global OpenTelemetry tracer provider and default slog logger to export traces and logs to Tilebox.
// By default it reads TILEBOX_API_URL (falling back to https://api.tilebox.com), reads TILEBOX_API_KEY, and exports logs at slog.LevelInfo and above.
// TaskRunner automatically enables Tilebox telemetry using its client's HTTP(S) URL and API key unless runner.WithDisableTelemetry is set;
// call ConfigureTileboxTelemetry explicitly before NewTaskRunner to customize the log level, or to export telemetry outside a TaskRunner (for example, when submitting jobs).
// Existing SDK tracer providers and custom slog handlers are preserved and composed with the Tilebox exporters; non-SDK tracer providers are left unchanged.
// Exporter initialization errors are reported to otel.Handle. Logging is configured once while active, and tracing once per SDK tracer provider.
//
// Options:
//   - WithTelemetryURL: overrides the Tilebox API base URL (defaults to TILEBOX_API_URL or https://api.tilebox.com).
//   - WithTelemetryAPIKey: overrides the Tilebox API key (defaults to TILEBOX_API_KEY).
//   - WithTelemetryLogLevel: sets the minimum log level exported to Tilebox (defaults to slog.LevelInfo).
//
// Returns: A shutdown function that flushes and closes any exporters created by this call (no-op when setup is skipped).
func ConfigureTileboxTelemetry(ctx context.Context, options ...TelemetryOption) func(context.Context) {
	apiURL := os.Getenv("TILEBOX_API_URL")
	if apiURL == "" {
		apiURL = defaultTileboxAPIURL
	}
	cfg := telemetryConfig{
		apiURL:   apiURL,
		apiKey:   os.Getenv("TILEBOX_API_KEY"),
		logLevel: slog.LevelInfo,
	}
	for _, option := range options {
		if option != nil {
			option(&cfg)
		}
	}

	endpoint, ok := normalizeTelemetryEndpoint(cfg.apiURL, cfg.apiKey)
	if !ok {
		return noShutdown
	}

	return tileboxTelemetry.configureExplicit(ctx, endpoint, cfg.logLevel)
}

// NewTileboxLogHandler creates a slog handler that exports log records to the Tilebox API.
func NewTileboxLogHandler(ctx context.Context, apiURL string, apiKey string, level slog.Level) (slog.Handler, func(context.Context), error) {
	handler, loggerProvider, err := newTileboxLogProvider(ctx, apiURL, apiKey, level)
	if err != nil {
		return nil, noShutdown, err
	}

	return handler, func(shutdownCtx context.Context) {
		_ = loggerProvider.Shutdown(shutdownCtx)
	}, nil
}

func newTelemetryManager() *telemetryManager {
	return &telemetryManager{
		traceEntries: make(map[*sdktrace.TracerProvider]func(context.Context)),
	}
}

func acquireRunnerTelemetry(ctx context.Context, endpoint clientconfig.TelemetryEndpoint, enableTracing bool) func(context.Context) {
	normalized, ok := normalizeTelemetryEndpoint(endpoint.URL, endpoint.APIKey)
	if !ok {
		return nil
	}
	return tileboxTelemetry.acquireRunner(ctx, normalized, enableTracing)
}

func (h *telemetryHandle) empty() bool {
	return len(h.traces) == 0 && h.logProvider == nil
}

func (h *telemetryHandle) merge(other telemetryHandle) {
	h.traces = append(h.traces, other.traces...)
	if other.logProvider != nil {
		h.logProvider = other.logProvider
		h.logHandler = other.logHandler
	}
}

func (h *telemetryHandle) shutdown(ctx context.Context) {
	if h.logProvider != nil {
		_ = h.logProvider.Shutdown(ctx)
	}
	for _, th := range h.traces {
		if th.processor != nil {
			_ = th.processor.Shutdown(ctx)
			th.provider.UnregisterSpanProcessor(th.processor)
			continue
		}
		_ = th.provider.Shutdown(ctx)
	}
}

func (m *telemetryManager) isActiveLocked() bool {
	return m.logProvider != nil || len(m.traceEntries) > 0
}

func (m *telemetryManager) conflictsLocked(endpoint clientconfig.TelemetryEndpoint) bool {
	return m.isActiveLocked() && m.activeEndpoint != endpoint
}

func (m *telemetryManager) configureExplicit(ctx context.Context, endpoint clientconfig.TelemetryEndpoint, logLevel slog.Level) func(context.Context) {
	m.mu.Lock()
	if m.conflictsLocked(endpoint) {
		m.mu.Unlock()
		otel.Handle(errors.New("tilebox telemetry is already active for a different endpoint; skipping duplicate setup"))
		return noShutdown
	}
	handle := m.installLocked(ctx, endpoint, logLevel, true)
	m.mu.Unlock()

	if handle.empty() {
		return noShutdown
	}

	var once sync.Once
	return func(shutdownCtx context.Context) {
		once.Do(func() {
			m.mu.Lock()
			m.detachLocked(handle)
			m.mu.Unlock()
			handle.shutdown(shutdownCtx)
		})
	}
}

func (m *telemetryManager) acquireRunner(ctx context.Context, endpoint clientconfig.TelemetryEndpoint, enableTracing bool) func(context.Context) {
	m.mu.Lock()
	if m.conflictsLocked(endpoint) {
		m.mu.Unlock()
		otel.Handle(errors.New("tilebox telemetry is already active for a different endpoint; skipping duplicate setup"))
		return nil
	}

	handle := m.installLocked(ctx, endpoint, slog.LevelInfo, enableTracing)
	if m.autoRefs > 0 || !handle.empty() {
		m.autoHandle.merge(handle)
		m.autoRefs++
		m.mu.Unlock()
		return m.newRunnerCloser()
	}

	active := m.isActiveLocked()
	m.mu.Unlock()

	if active {
		return m.flush
	}
	return nil
}

func (m *telemetryManager) newRunnerCloser() func(context.Context) {
	var once sync.Once
	return func(closeCtx context.Context) {
		once.Do(func() {
			m.mu.Lock()
			var toShutdown telemetryHandle
			if m.autoRefs > 0 {
				m.autoRefs--
				if m.autoRefs == 0 {
					toShutdown = m.autoHandle
					m.autoHandle = telemetryHandle{}
					m.detachLocked(toShutdown)
				}
			}
			m.mu.Unlock()

			if !toShutdown.empty() {
				toShutdown.shutdown(closeCtx)
				return
			}
			m.flush(closeCtx)
		})
	}
}

func (m *telemetryManager) installLocked(ctx context.Context, endpoint clientconfig.TelemetryEndpoint, logLevel slog.Level, enableTracing bool) telemetryHandle {
	var handle telemetryHandle
	if enableTracing {
		if th, ok := m.installTracingLocked(ctx, endpoint); ok {
			handle.traces = append(handle.traces, th)
		}
	}
	if m.logProvider == nil {
		otelHandler, loggerProvider, err := newTileboxLogProvider(ctx, endpoint.URL, endpoint.APIKey, logLevel)
		if err != nil {
			otel.Handle(fmt.Errorf("failed to configure Tilebox log exporter: %w", err))
		} else {
			m.logProvider = loggerProvider
			defaultSlogFanout.add(otelHandler)
			handle.logProvider = loggerProvider
			handle.logHandler = otelHandler
		}
	}
	if !handle.empty() {
		m.activeEndpoint = endpoint
	}
	return handle
}

func (m *telemetryManager) installTracingLocked(ctx context.Context, endpoint clientconfig.TelemetryEndpoint) (traceHandle, bool) {
	endpointURL, ok := otlpEndpointURL(endpoint.URL, otlpTracesPath)
	if !ok {
		return traceHandle{}, false
	}

	globalTracerProvider := otel.GetTracerProvider()
	existingProvider, isSDKProvider := globalTracerProvider.(*sdktrace.TracerProvider)
	useExisting := isSDKProvider && existingProvider != m.retiredTraceProvider

	if useExisting {
		if _, loaded := m.traceEntries[existingProvider]; loaded {
			return traceHandle{}, false
		}
	} else if !isDefaultTracerProvider(globalTracerProvider) && existingProvider != m.retiredTraceProvider {
		return traceHandle{}, false
	}

	spanProcessor, err := obstracer.NewOtelSpanProcessor(ctx,
		obstracer.WithEndpointURL(endpointURL),
		obstracer.WithHeaders(tileboxTelemetryHeaders(endpoint.APIKey)),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("failed to configure Tilebox trace exporter: %w", err))
		return traceHandle{}, false
	}

	if useExisting {
		existingProvider.RegisterSpanProcessor(spanProcessor)
		m.traceEntries[existingProvider] = func(flushCtx context.Context) { _ = spanProcessor.ForceFlush(flushCtx) }
		return traceHandle{provider: existingProvider, processor: spanProcessor}, true
	}

	tracerProvider := obstracer.NewOtelProviderWithProcessors(tileboxTelemetryService, spanProcessor)
	otel.SetTracerProvider(tracerProvider)
	m.retiredTraceProvider = nil
	m.traceEntries[tracerProvider] = func(flushCtx context.Context) { _ = tracerProvider.ForceFlush(flushCtx) }
	return traceHandle{provider: tracerProvider}, true
}

func (m *telemetryManager) detachLocked(handle telemetryHandle) {
	if handle.logProvider != nil {
		if m.logProvider == handle.logProvider {
			m.logProvider = nil
		}
		defaultSlogFanout.remove(handle.logHandler)
	}
	for _, th := range handle.traces {
		if _, exists := m.traceEntries[th.provider]; exists {
			delete(m.traceEntries, th.provider)
			if th.processor == nil {
				m.retiredTraceProvider = th.provider
			}
		}
	}
	if !m.isActiveLocked() {
		m.activeEndpoint = clientconfig.TelemetryEndpoint{}
	}
}

func (m *telemetryManager) flush(ctx context.Context) {
	m.mu.Lock()
	logProvider := m.logProvider
	traceFlushers := make([]func(context.Context), 0, len(m.traceEntries))
	for _, flush := range m.traceEntries {
		traceFlushers = append(traceFlushers, flush)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	if logProvider != nil {
		wg.Go(func() {
			_ = logProvider.ForceFlush(ctx)
		})
	}
	for _, flush := range traceFlushers {
		wg.Go(func() {
			flush(ctx)
		})
	}
	wg.Wait()
}

func noShutdown(context.Context) {}

func normalizeTelemetryEndpoint(apiURL, apiKey string) (clientconfig.TelemetryEndpoint, bool) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || !isHTTPURL(apiURL) {
		return clientconfig.TelemetryEndpoint{}, false
	}
	return clientconfig.TelemetryEndpoint{URL: apiURL, APIKey: apiKey}, true
}

func newTileboxLogProvider(ctx context.Context, apiURL string, apiKey string, level slog.Level) (slog.Handler, *sdklog.LoggerProvider, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, nil, errors.New("tilebox API key is required for log export")
	}
	if !isHTTPURL(apiURL) {
		return nil, nil, errors.New("tilebox API URL must be an HTTP(S) URL for log export")
	}

	endpoint, ok := otlpEndpointURL(apiURL, otlpLogsPath)
	if !ok {
		return nil, nil, errors.New("invalid Tilebox API URL for log export")
	}

	processor, err := logger.NewOtelLogProcessor(ctx,
		logger.WithEndpointURL(endpoint),
		logger.WithHeaders(tileboxTelemetryHeaders(apiKey)),
	)
	if err != nil {
		return nil, nil, err
	}

	loggerProvider := logger.NewLoggingProviderWithProcessors(tileboxTelemetryService, processor)
	handler := logger.NewOtelHandlerWithProvider(loggerProvider, logger.WithLevel(level))
	return handler, loggerProvider, nil
}

func isDefaultTracerProvider(tracerProvider trace.TracerProvider) bool {
	tracerProviderType := reflect.TypeOf(tracerProvider)
	if tracerProviderType == nil || tracerProviderType.Kind() != reflect.Pointer {
		return false
	}

	tracerProviderType = tracerProviderType.Elem()
	return tracerProviderType.PkgPath() == "go.opentelemetry.io/otel/internal/global" && tracerProviderType.Name() == "tracerProvider"
}

func tileboxTelemetryHeaders(apiKey string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + apiKey}
}

func isHTTPURL(rawURL string) bool {
	return strings.HasPrefix(rawURL, "https://") || strings.HasPrefix(rawURL, "http://")
}

func otlpEndpointURL(baseURL, signalPath string) (string, bool) {
	parsedURL, err := url.Parse(baseURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Hostname() == "" {
		return "", false
	}

	parsedURL.User = nil
	parsedURL.RawQuery = ""
	parsedURL.Fragment = ""
	parsedURL.Path = path.Join(parsedURL.Path, signalPath)
	if !strings.HasPrefix(parsedURL.Path, "/") {
		parsedURL.Path = "/" + parsedURL.Path
	}

	return parsedURL.String(), true
}
