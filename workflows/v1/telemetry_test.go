package workflows

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

var (
	initialDefaultSlogLogger     = slog.Default()
	initialDefaultTracerProvider = otel.GetTracerProvider()
)

func TestConfigureTileboxTelemetrySkipsMissingCredentialsOrNonHTTPURL(t *testing.T) {
	for _, test := range []struct {
		name   string
		apiURL string
		apiKey string
	}{
		{name: "missing key", apiURL: "https://api.tilebox.com"},
		{name: "non HTTP URL", apiURL: "unix:///tmp/tilebox", apiKey: "test-key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := otel.GetTracerProvider()
			defaultLogger := slog.Default()
			shutdown := ConfigureTileboxTelemetry(t.Context(), test.apiURL, test.apiKey)
			require.NotNil(t, shutdown)
			shutdown(t.Context())
			assert.Same(t, provider, otel.GetTracerProvider())
			assert.Same(t, defaultLogger, slog.Default())
		})
	}
}

func TestConfigureTileboxTelemetryShutdownFlushesLogsAndTraces(t *testing.T) {
	for _, withExistingProvider := range []bool{false, true} {
		name := "default tracer provider"
		if withExistingProvider {
			name = "existing SDK tracer provider"
		}
		t.Run(name, func(t *testing.T) {
			resetTelemetryConfigurationForTest(t)

			var logRequests, traceRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case otlpLogsPath:
					logRequests.Add(1)
				case otlpTracesPath:
					traceRequests.Add(1)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			if withExistingProvider {
				existingProvider := sdktrace.NewTracerProvider()
				otel.SetTracerProvider(existingProvider)
				defer func() { _ = existingProvider.Shutdown(context.Background()) }()
			}

			shutdown := ConfigureTileboxTelemetry(t.Context(), server.URL, "test-key")
			// A second call should be a no-op whose shutdown does not close the exporters created by the first call.
			secondShutdown := ConfigureTileboxTelemetry(t.Context(), server.URL, "test-key")
			secondShutdown(t.Context())

			slog.InfoContext(t.Context(), "buffered log before shutdown")
			_, span := otel.Tracer("test").Start(t.Context(), "buffered-span")
			span.End()

			shutdown(t.Context())
			shutdown(t.Context()) // idempotent

			assert.GreaterOrEqual(t, logRequests.Load(), int32(1))
			assert.GreaterOrEqual(t, traceRequests.Load(), int32(1))
		})
	}
}

type recordingSlogHandler struct {
	name    string
	records *[]string
}

func (h *recordingSlogHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *recordingSlogHandler) Handle(_ context.Context, record slog.Record) error {
	*h.records = append(*h.records, h.name+":"+record.Message)
	return nil
}

func (h *recordingSlogHandler) WithAttrs([]slog.Attr) slog.Handler {
	return h
}

func (h *recordingSlogHandler) WithGroup(string) slog.Handler {
	return h
}

func TestConfigureSlogHandlerFansOutToConfiguredHandlers(t *testing.T) {
	resetSlogConfigurationForTest(t)

	records := make([]string, 0)
	configureSlogHandler(&recordingSlogHandler{name: "first", records: &records})
	slog.Info("one")

	configureSlogHandler(&recordingSlogHandler{name: "second", records: &records})
	slog.Info("two")

	assert.Equal(t, []string{"first:one", "first:two", "second:two"}, records)
}

func TestConfigureSlogHandlerPreservesExistingCustomHandler(t *testing.T) {
	resetSlogConfigurationForTest(t)

	records := make([]string, 0)
	slog.SetDefault(slog.New(&recordingSlogHandler{name: "existing", records: &records}))

	configureSlogHandler(&recordingSlogHandler{name: "configured", records: &records})
	slog.Info("hello")

	assert.Equal(t, []string{"existing:hello", "configured:hello"}, records)
}

func TestConfigureConsoleLoggingIsIdempotent(t *testing.T) {
	resetSlogConfigurationForTest(t)

	ConfigureConsoleLogging(slog.LevelInfo)
	ConfigureConsoleLogging(slog.LevelDebug)

	slogHandlersMu.Lock()
	defer slogHandlersMu.Unlock()
	assert.Len(t, slogHandlers, 1)
}

func TestWithSpanResultUsesTaskRunnerTracer(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	ctx := context.WithValue(context.Background(), contextKeyTaskExecution, &taskExecutionContext{
		runner: &TaskRunner{tracer: tracerProvider.Tracer("test")},
	})

	result, err := WithSpanResult(ctx, "expensive-compute", func(ctx context.Context) (string, error) {
		assert.True(t, oteltrace.SpanContextFromContext(ctx).IsValid())
		return "ok", nil
	})

	require.NoError(t, err)
	assert.Equal(t, "ok", result)
	endedSpans := spanRecorder.Ended()
	require.Len(t, endedSpans, 1)
	assert.Equal(t, "expensive-compute", endedSpans[0].Name())
}

func TestWithSpanRunsWithoutTracerOutsideTaskContext(t *testing.T) {
	called := false
	err := WithSpan(context.Background(), "without-task-context", func(ctx context.Context) error {
		called = true
		assert.False(t, oteltrace.SpanContextFromContext(ctx).IsValid())
		return nil
	})

	require.NoError(t, err)
	assert.True(t, called)
}

func resetSlogConfigurationForTest(t *testing.T) {
	t.Helper()

	defaultLogger := slog.Default()
	slog.SetDefault(initialDefaultSlogLogger)
	slogHandlersMu.Lock()
	previousHandlers := slogHandlers
	slogHandlers = nil
	consoleLogHandlerOnce = sync.Once{}
	tileboxLogHandlerOnce = sync.Once{}
	slogHandlersMu.Unlock()

	t.Cleanup(func() {
		slog.SetDefault(defaultLogger)

		slogHandlersMu.Lock()
		defer slogHandlersMu.Unlock()
		slogHandlers = previousHandlers
		consoleLogHandlerOnce = sync.Once{}
		tileboxLogHandlerOnce = sync.Once{}
	})
}

func resetTelemetryConfigurationForTest(t *testing.T) {
	t.Helper()

	resetSlogConfigurationForTest(t)
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(initialDefaultTracerProvider)

	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		tileboxTraceProviders.Range(func(key, _ any) bool {
			tileboxTraceProviders.Delete(key)
			return true
		})
	})
}
