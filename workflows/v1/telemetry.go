package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"reflect"
	"strings"
	"sync"

	"github.com/tilebox/tilebox-go/observability"
	"github.com/tilebox/tilebox-go/observability/logger"
	obstracer "github.com/tilebox/tilebox-go/observability/tracer"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	otlpLogsPath   = "/v1/logs"
	otlpTracesPath = "/v1/traces"
)

var (
	tileboxTelemetryService = &observability.Service{Name: "tilebox-go"}
	tileboxLogHandlerOnce   sync.Once
	consoleLogHandlerOnce   sync.Once
	tileboxTraceProviders   sync.Map
	slogHandlersMu          sync.Mutex
	slogHandlers            []slog.Handler
)

// ConfigureConsoleLogging configures the default slog logger to write colored text logs to stdout at level and above.
// Only the first call takes effect. Calling both ConfigureConsoleLogging and ConfigureTileboxTelemetry in either order sends logs to both stdout and Tilebox.
func ConfigureConsoleLogging(level slog.Level) {
	consoleLogHandlerOnce.Do(func() {
		configureSlogHandler(logger.NewConsoleHandler(logger.WithLevel(level)))
	})
}

// WithSpanResult wraps f with a tracing span using the current task runner's tracer.
// If ctx is not a task execution context or the task runner has no tracer, f is called without creating a span.
func WithSpanResult[Result any](ctx context.Context, name string, f func(ctx context.Context) (Result, error)) (Result, error) {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil || executionContext.runner.tracer == nil {
		return f(ctx)
	}

	return observability.WithSpanResult(ctx, executionContext.runner.tracer, name, f)
}

// WithSpan wraps f with a tracing span using the current task runner's tracer.
// If ctx is not a task execution context or the task runner has no tracer, f is called without creating a span.
func WithSpan(ctx context.Context, name string, f func(ctx context.Context) error) error {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil || executionContext.runner.tracer == nil {
		return f(ctx)
	}

	return observability.WithSpan(ctx, executionContext.runner.tracer, name, f)
}

func noShutdown(context.Context) {}

// ConfigureTileboxTelemetry configures the global OpenTelemetry tracer provider and default slog logger to export traces and logs to Tilebox.
// Call it before constructing clients. Existing SDK tracer providers and custom slog handlers are preserved and composed with the Tilebox exporters; non-SDK tracer providers are left unchanged.
// Exporter initialization errors are reported to otel.Handle. Logging is configured once, and tracing once per SDK tracer provider.
//
// Parameters:
//   - apiURL: HTTP(S) base URL of the Tilebox API; non-HTTP(S) URLs skip setup.
//   - apiKey: Tilebox API key; an empty key skips setup.
//
// Returns: A shutdown function that flushes and closes any exporters created by this call (no-op when setup is skipped).
func ConfigureTileboxTelemetry(ctx context.Context, apiURL, apiKey string) func(context.Context) {
	if apiKey == "" || !isHTTPURL(apiURL) {
		return noShutdown
	}

	shutdownTracing := configureTileboxTracing(ctx, apiURL, apiKey)
	shutdownLogging := configureTileboxLogging(ctx, apiURL, apiKey)

	var once sync.Once
	return func(shutdownCtx context.Context) {
		once.Do(func() {
			shutdownLogging(shutdownCtx)
			shutdownTracing(shutdownCtx)
		})
	}
}

func configureTileboxTracing(ctx context.Context, apiURL, apiKey string) func(context.Context) {
	endpoint, ok := otlpEndpointURL(apiURL, otlpTracesPath)
	if !ok {
		return noShutdown
	}

	globalTracerProvider := otel.GetTracerProvider()
	if tracerProvider, ok := globalTracerProvider.(*sdktrace.TracerProvider); ok {
		if _, loaded := tileboxTraceProviders.Load(tracerProvider); loaded {
			return noShutdown
		}
	} else if !isDefaultTracerProvider(globalTracerProvider) {
		return noShutdown
	}

	spanProcessor, err := obstracer.NewOtelSpanProcessor(ctx,
		obstracer.WithEndpointURL(endpoint),
		obstracer.WithHeaders(tileboxTelemetryHeaders(apiKey)),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("failed to configure Tilebox trace exporter: %w", err))
		return noShutdown
	}

	if tracerProvider, ok := globalTracerProvider.(*sdktrace.TracerProvider); ok {
		tracerProvider.RegisterSpanProcessor(spanProcessor)
		tileboxTraceProviders.Store(tracerProvider, endpoint)
		return func(shutdownCtx context.Context) {
			_ = spanProcessor.Shutdown(shutdownCtx)
		}
	}

	tracerProvider := obstracer.NewOtelProviderWithProcessors(tileboxTelemetryService, spanProcessor)
	otel.SetTracerProvider(tracerProvider)
	tileboxTraceProviders.Store(tracerProvider, endpoint)
	return func(shutdownCtx context.Context) {
		_ = tracerProvider.Shutdown(shutdownCtx)
	}
}

func configureTileboxLogging(ctx context.Context, apiURL, apiKey string) func(context.Context) {
	cleanup := noShutdown
	tileboxLogHandlerOnce.Do(func() {
		otelHandler, logCleanup, err := NewTileboxLogHandler(ctx, apiURL, apiKey, slog.LevelInfo)
		if err != nil {
			otel.Handle(fmt.Errorf("failed to configure Tilebox log exporter: %w", err))
			return
		}

		configureSlogHandler(otelHandler)
		cleanup = logCleanup
	})
	return cleanup
}

// NewTileboxLogHandler creates a slog handler that exports log records to the Tilebox API.
func NewTileboxLogHandler(ctx context.Context, apiURL string, apiKey string, level slog.Level) (slog.Handler, func(context.Context), error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, noShutdown, errors.New("tilebox API key is required for log export")
	}
	if !isHTTPURL(apiURL) {
		return nil, noShutdown, fmt.Errorf("tilebox API URL must be an HTTP(S) URL for log export: %s", apiURL)
	}

	endpoint, ok := otlpEndpointURL(apiURL, otlpLogsPath)
	if !ok {
		return nil, noShutdown, fmt.Errorf("invalid Tilebox API URL for log export: %s", apiURL)
	}

	handler, cleanup, err := logger.NewOtelHandler(ctx, tileboxTelemetryService,
		logger.WithEndpointURL(endpoint),
		logger.WithHeaders(tileboxTelemetryHeaders(apiKey)),
		logger.WithLevel(level),
	)
	if cleanup == nil {
		cleanup = noShutdown
	}
	return handler, cleanup, err
}

func configureSlogHandler(handler slog.Handler) {
	slogHandlersMu.Lock()
	defer slogHandlersMu.Unlock()

	if len(slogHandlers) == 0 {
		existingHandler := slog.Default().Handler()
		if !isDefaultSlogHandler(existingHandler) {
			slogHandlers = append(slogHandlers, existingHandler)
		}
	}

	slogHandlers = append(slogHandlers, handler)
	slog.SetDefault(logger.New(slogHandlers...))
}

func isDefaultSlogHandler(handler slog.Handler) bool {
	handlerType := reflect.TypeOf(handler)
	if handlerType == nil || handlerType.Kind() != reflect.Pointer {
		return false
	}

	handlerType = handlerType.Elem()
	return handlerType.PkgPath() == "log/slog" && handlerType.Name() == "defaultHandler"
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
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", false
	}

	parsedURL.RawQuery = ""
	parsedURL.Fragment = ""
	parsedURL.Path = path.Join(parsedURL.Path, signalPath)
	if !strings.HasPrefix(parsedURL.Path, "/") {
		parsedURL.Path = "/" + parsedURL.Path
	}

	return parsedURL.String(), true
}
