package workflows

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"github.com/tilebox/tilebox-go/workflows/v1/runner"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

var (
	initialDefaultSlogLogger     = slog.Default()
	initialDefaultTracerProvider = otel.GetTracerProvider()
)

func TestConfigureTileboxTelemetrySkipsMissingCredentialsOrNonHTTPURL(t *testing.T) {
	for _, test := range []struct {
		name    string
		envURL  string
		envKey  string
		options []TelemetryOption
	}{
		{
			name:   "missing env key",
			envURL: "https://api.tilebox.com",
			envKey: "",
		},
		{
			name:    "explicit empty key overrides env",
			envURL:  "https://api.tilebox.com",
			envKey:  "env-key",
			options: []TelemetryOption{WithTelemetryAPIKey("")},
		},
		{
			name:    "non HTTP URL option",
			envKey:  "test-key",
			options: []TelemetryOption{WithTelemetryURL("unix:///tmp/tilebox")},
		},
		{
			name:   "non HTTP URL env",
			envURL: "unix:///tmp/tilebox",
			envKey: "test-key",
		},
		{
			name:    "HTTP URL with empty hostname",
			envKey:  "test-key",
			options: []TelemetryOption{WithTelemetryURL("https://:443")},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetTelemetryConfigurationForTest(t)
			t.Setenv("TILEBOX_API_URL", test.envURL)
			t.Setenv("TILEBOX_API_KEY", test.envKey)

			provider := otel.GetTracerProvider()
			defaultLogger := slog.Default()
			shutdown := ConfigureTileboxTelemetry(t.Context(), test.options...)
			require.NotNil(t, shutdown)
			shutdown(t.Context())
			assert.Same(t, provider, otel.GetTracerProvider())
			assert.Same(t, defaultLogger, slog.Default())
		})
	}
}

func TestConfigureTileboxTelemetryEnvDefaultsAndOptions(t *testing.T) {
	collector := newOTLPCollectorServer(t)
	resetTelemetryConfigurationForTest(t)

	t.Setenv("TILEBOX_API_URL", collector.server.URL)
	t.Setenv("TILEBOX_API_KEY", "  env-secret-key\n")

	shutdown := ConfigureTileboxTelemetry(t.Context(), WithTelemetryLogLevel(slog.LevelDebug))
	t.Cleanup(func() { shutdown(context.Background()) })

	slog.DebugContext(t.Context(), "debug log exported")
	_, span := otel.Tracer("test").Start(t.Context(), "env-default-span")
	span.End()

	shutdown(t.Context())

	require.Contains(t, collector.logAuthHeaders(), "Bearer env-secret-key")
	require.Contains(t, collector.traceAuthHeaders(), "Bearer env-secret-key")
	assert.Contains(t, collector.logBodies(), "debug log exported")
	assert.Contains(t, collector.spanNames(), "env-default-span")
}

func TestConfigureTileboxTelemetryShutdownAndReenable(t *testing.T) {
	for _, withExistingProvider := range []bool{false, true} {
		name := "default tracer provider"
		if withExistingProvider {
			name = "existing SDK tracer provider"
		}
		t.Run(name, func(t *testing.T) {
			collector := newOTLPCollectorServer(t)
			resetTelemetryConfigurationForTest(t)

			if withExistingProvider {
				existingProvider := sdktrace.NewTracerProvider()
				otel.SetTracerProvider(existingProvider)
				defer func() { _ = existingProvider.Shutdown(context.Background()) }()
			}

			shutdown := ConfigureTileboxTelemetry(
				t.Context(),
				WithTelemetryURL(collector.server.URL),
				WithTelemetryAPIKey("test-key"),
			)
			// A second call should be a no-op whose shutdown does not close the exporters created by the first call.
			secondShutdown := ConfigureTileboxTelemetry(
				t.Context(),
				WithTelemetryURL(collector.server.URL),
				WithTelemetryAPIKey("test-key"),
			)
			secondShutdown(t.Context())

			slog.DebugContext(t.Context(), "filtered debug log")
			slog.InfoContext(t.Context(), "buffered log before shutdown")
			_, span := otel.Tracer("test").Start(t.Context(), "buffered-span")
			span.End()

			shutdown(t.Context())
			shutdown(t.Context()) // idempotent

			assert.Contains(t, collector.logBodies(), "buffered log before shutdown")
			assert.NotContains(t, collector.logBodies(), "filtered debug log")
			assert.Contains(t, collector.spanNames(), "buffered-span")

			// Re-enabling after shutdown must cleanly reactivate both traces and logs.
			reShutdown := ConfigureTileboxTelemetry(
				t.Context(),
				WithTelemetryURL(collector.server.URL),
				WithTelemetryAPIKey("test-key-2"),
			)
			slog.InfoContext(t.Context(), "log after reenable")
			_, reSpan := otel.Tracer("test").Start(t.Context(), "span-after-reenable")
			reSpan.End()
			reShutdown(t.Context())

			assert.Contains(t, collector.logBodies(), "log after reenable")
			assert.Contains(t, collector.spanNames(), "span-after-reenable")
			assert.Contains(t, collector.traceAuthHeaders(), "Bearer test-key-2")
			assert.Contains(t, collector.logAuthHeaders(), "Bearer test-key-2")
		})
	}
}

func TestConfigureTileboxTelemetryShutdownRestoresCustomSlogDefault(t *testing.T) {
	collector := newOTLPCollectorServer(t)
	resetTelemetryConfigurationForTest(t)

	var recordsA, recordsB []string
	customA := slog.New(&recordingSlogHandler{name: "customA", records: &recordsA})
	customB := slog.New(&recordingSlogHandler{name: "customB", records: &recordsB})

	slog.SetDefault(customA)
	shutdown := ConfigureTileboxTelemetry(
		t.Context(),
		WithTelemetryURL(collector.server.URL),
		WithTelemetryAPIKey("test-key"),
	)
	slog.InfoContext(t.Context(), "during-a")
	shutdown(t.Context())

	assert.Same(t, customA, slog.Default())
	assert.Equal(t, []string{"customA:during-a"}, recordsA)

	// Switching slog.Default after shutdown must be respected on the next telemetry setup.
	slog.SetDefault(customB)
	shutdownB := ConfigureTileboxTelemetry(
		t.Context(),
		WithTelemetryURL(collector.server.URL),
		WithTelemetryAPIKey("test-key"),
	)
	slog.InfoContext(t.Context(), "during-b")
	shutdownB(t.Context())

	assert.Same(t, customB, slog.Default())
	assert.Equal(t, []string{"customA:during-a"}, recordsA)
	assert.Equal(t, []string{"customB:during-b"}, recordsB)
}

type telemetryTestTask struct {
	SceneID string
}

func (t *telemetryTestTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("tilebox.com/test/TelemetryTask", "v1.0")
}

func (t *telemetryTestTask) Execute(ctx context.Context) error {
	slog.InfoContext(ctx, "root task log", slog.String("scene_id", t.SceneID))

	err := WithSpan(ctx, "with-span-step", func(ctx context.Context) error {
		slog.InfoContext(ctx, "inside with-span log")
		return nil
	}, oteltrace.WithAttributes(attribute.String("scene_id", t.SceneID)))
	if err != nil {
		return err
	}

	result, err := WithSpanResult(ctx, "with-span-result-step", func(ctx context.Context) (int, error) {
		return 42, nil
	}, oteltrace.WithAttributes(attribute.String("kind", "compute")))
	if err != nil {
		return err
	}

	spanCtx, directSpan := Tracer(ctx).Start(ctx, "direct-tracer-step", oteltrace.WithAttributes(attribute.Int("answer", result)))
	slog.InfoContext(spanCtx, "inside direct span log")
	directSpan.End()

	return nil
}

func newTelemetryProtoTask(taskID uuid.UUID, sceneID string) *workflowsv1.Task {
	return workflowsv1.Task_builder{
		Id: tileboxv1.NewUUID(taskID),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    "tilebox.com/test/TelemetryTask",
			Version: "v1.0",
		}.Build(),
		Input: []byte(`{"SceneID":"` + sceneID + `"}`),
		Job: workflowsv1.Job_builder{
			Id: tileboxv1.NewUUID(uuid.New()),
		}.Build(),
	}.Build()
}

func TestTaskRunnerAutoTelemetryExportsTaskSpansAndLogsEndToEnd(t *testing.T) {
	collector := newOTLPCollectorServer(t)
	resetTelemetryConfigurationForTest(t)

	rpcClient := client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-api-key"))
	wfClient := NewClient(rpcClient)

	taskRunner, err := wfClient.NewTaskRunner(t.Context())
	require.NoError(t, err)
	require.NoError(t, taskRunner.RegisterTasks(&telemetryTestTask{}))

	taskID := uuid.New()
	resp, err := taskRunner.ExecuteTask(t.Context(), newTelemetryProtoTask(taskID, "S2A_123"))
	require.NoError(t, err)
	require.NotNil(t, resp.GetComputedTask())

	// Close flushes and shuts down auto-configured exporters cleanly without breaking subsequent runners.
	require.NoError(t, taskRunner.Close())
	require.NoError(t, taskRunner.Close()) // idempotent

	require.Contains(t, collector.traceAuthHeaders(), "Bearer runner-api-key")
	require.Contains(t, collector.logAuthHeaders(), "Bearer runner-api-key")

	spansByName := collector.spansByName()
	for _, spanName := range []string{
		"task/tilebox.com/test/TelemetryTask",
		"with-span-step",
		"with-span-result-step",
		"direct-tracer-step",
	} {
		recordedSpan, found := spansByName[spanName]
		require.True(t, found, "expected exported span %q", spanName)
		assert.Equal(t, taskID.String(), otlpAttrsMap(recordedSpan.GetAttributes())["task_id"], "span %q missing task_id", spanName)
	}
	assert.Equal(t, "S2A_123", otlpAttrsMap(spansByName["with-span-step"].GetAttributes())["scene_id"])
	assert.Equal(t, "compute", otlpAttrsMap(spansByName["with-span-result-step"].GetAttributes())["kind"])
	assert.Equal(t, "42", otlpAttrsMap(spansByName["direct-tracer-step"].GetAttributes())["answer"])

	logsByBody := collector.logsByBody()
	rootLog, found := logsByBody["root task log"]
	require.True(t, found)
	assert.Equal(t, taskID.String(), otlpAttrsMap(rootLog.GetAttributes())["task_id"])
	assert.Equal(t, hex.EncodeToString(spansByName["task/tilebox.com/test/TelemetryTask"].GetSpanId()), hex.EncodeToString(rootLog.GetSpanId()))

	childLog, found := logsByBody["inside with-span log"]
	require.True(t, found)
	assert.Equal(t, taskID.String(), otlpAttrsMap(childLog.GetAttributes())["task_id"])
	assert.Equal(t, hex.EncodeToString(spansByName["with-span-step"].GetSpanId()), hex.EncodeToString(childLog.GetSpanId()))

	directLog, found := logsByBody["inside direct span log"]
	require.True(t, found)
	assert.Equal(t, taskID.String(), otlpAttrsMap(directLog.GetAttributes())["task_id"])
	assert.Equal(t, hex.EncodeToString(spansByName["direct-tracer-step"].GetSpanId()), hex.EncodeToString(directLog.GetSpanId()))

	// Sequential runner targeting a different endpoint/API key must export to the new endpoint, never the old one.
	secondCollector := newOTLPCollectorServer(t)
	secondClient := NewClient(client.New(client.WithURL(secondCollector.server.URL), client.WithAPIKey("second-runner-key")))
	secondRunner, err := secondClient.NewTaskRunner(t.Context())
	require.NoError(t, err)
	require.NoError(t, secondRunner.RegisterTasks(&telemetryTestTask{}))

	secondTaskID := uuid.New()
	secondResp, err := secondRunner.ExecuteTask(t.Context(), newTelemetryProtoTask(secondTaskID, "S2B_456"))
	require.NoError(t, err)
	require.NotNil(t, secondResp.GetComputedTask())
	require.NoError(t, secondRunner.Close())

	assert.Contains(t, secondCollector.traceAuthHeaders(), "Bearer second-runner-key")
	assert.Contains(t, secondCollector.logAuthHeaders(), "Bearer second-runner-key")
	assert.True(t, collectorHasTaskSpan(secondCollector, secondTaskID))
	assert.True(t, collectorHasTaskLog(secondCollector, secondTaskID))
	assert.False(t, collectorHasTaskSpan(collector, secondTaskID), "first collector must not receive second runner spans")
	assert.False(t, collectorHasTaskLog(collector, secondTaskID), "first collector must not receive second runner logs")
}

func TestTaskRunnerConcurrentAutoTelemetryRefCount(t *testing.T) {
	collector := newOTLPCollectorServer(t)
	resetTelemetryConfigurationForTest(t)

	wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("shared-key")))
	runner1, err := wfClient.NewTaskRunner(t.Context())
	require.NoError(t, err)
	runner2, err := wfClient.NewTaskRunner(t.Context())
	require.NoError(t, err)
	require.NoError(t, runner1.RegisterTasks(&telemetryTestTask{}))
	require.NoError(t, runner2.RegisterTasks(&telemetryTestTask{}))

	task1ID := uuid.New()
	_, err = runner1.ExecuteTask(t.Context(), newTelemetryProtoTask(task1ID, "S1"))
	require.NoError(t, err)

	// Closing runner1 flushes task1 without shutting down exporters needed by runner2.
	require.NoError(t, runner1.Close())
	assert.True(t, collectorHasTaskSpan(collector, task1ID))
	assert.True(t, collectorHasTaskLog(collector, task1ID))

	task2ID := uuid.New()
	_, err = runner2.ExecuteTask(t.Context(), newTelemetryProtoTask(task2ID, "S2"))
	require.NoError(t, err)

	// Closing runner2 flushes task2 and shuts down auto-configured exporters.
	require.NoError(t, runner2.Close())
	assert.True(t, collectorHasTaskSpan(collector, task2ID))
	assert.True(t, collectorHasTaskLog(collector, task2ID))

	// A subsequent runner with WithDisableTelemetry must not export anything to Tilebox.
	disabledRunner, err := wfClient.NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
	require.NoError(t, err)
	require.NoError(t, disabledRunner.RegisterTasks(&telemetryTestTask{}))
	task3ID := uuid.New()
	_, err = disabledRunner.ExecuteTask(t.Context(), newTelemetryProtoTask(task3ID, "S3"))
	require.NoError(t, err)
	require.NoError(t, disabledRunner.Close())

	assert.False(t, collectorHasTaskSpan(collector, task3ID))
	assert.False(t, collectorHasTaskLog(collector, task3ID))
}

func TestTaskRunnerComposesWithExistingProvidersAndExplicitTelemetry(t *testing.T) {
	t.Run("composes with existing SDK tracer provider and preserves explicit debug log level", func(t *testing.T) {
		collector := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		customRecorder := tracetest.NewSpanRecorder()
		existingProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(customRecorder))
		otel.SetTracerProvider(existingProvider)
		defer func() { _ = existingProvider.Shutdown(context.Background()) }()

		shutdown := ConfigureTileboxTelemetry(
			t.Context(),
			WithTelemetryURL(collector.server.URL),
			WithTelemetryAPIKey("explicit-key"),
			WithTelemetryLogLevel(slog.LevelDebug),
		)
		defer shutdown(context.Background())

		wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("explicit-key")))
		taskRunner, err := wfClient.NewTaskRunner(t.Context())
		require.NoError(t, err)
		require.NoError(t, taskRunner.RegisterTasks(&telemetryTestTask{}))

		taskID := uuid.New()
		_, err = taskRunner.ExecuteTask(t.Context(), newTelemetryProtoTask(taskID, "S2A"))
		require.NoError(t, err)
		require.NoError(t, taskRunner.Close())

		// Both the custom recorder and Tilebox collector receive the task spans, and debug logs were exported.
		assert.NotEmpty(t, customRecorder.Ended())
		assert.True(t, collectorHasTaskSpan(collector, taskID))
		assert.Contains(t, collector.logBodies(), "executing task")
	})

	t.Run("ConfigureConsoleLogging composes before and after NewTaskRunner", func(t *testing.T) {
		for _, consoleFirst := range []bool{true, false} {
			name := "console after runner"
			if consoleFirst {
				name = "console before runner"
			}
			t.Run(name, func(t *testing.T) {
				collector := newOTLPCollectorServer(t)
				resetTelemetryConfigurationForTest(t)

				wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-key")))
				if consoleFirst {
					ConfigureConsoleLogging(slog.LevelInfo)
				}
				taskRunner, err := wfClient.NewTaskRunner(t.Context())
				require.NoError(t, err)
				if !consoleFirst {
					ConfigureConsoleLogging(slog.LevelInfo)
				}

				slog.InfoContext(t.Context(), "composed log "+name)
				require.NoError(t, taskRunner.Close())
				assert.Contains(t, collector.logBodies(), "composed log "+name)

				// Closing the runner detaches only the Tilebox log handler while keeping console logging installed.
				assert.NotSame(t, initialDefaultSlogLogger, slog.Default())
				slog.InfoContext(t.Context(), "after close "+name)
				assert.NotContains(t, collector.logBodies(), "after close "+name)
			})
		}
	})

	t.Run("concurrent runner on different endpoint does not overwrite or leak active autoTelemetry", func(t *testing.T) {
		collectorA := newOTLPCollectorServer(t)
		collectorB := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		clientA := NewClient(client.New(client.WithURL(collectorA.server.URL), client.WithAPIKey("key-a")), WithDisableTracing())
		runnerA, err := clientA.NewTaskRunner(t.Context())
		require.NoError(t, err)

		clientB := NewClient(client.New(client.WithURL(collectorB.server.URL), client.WithAPIKey("key-b")))
		runnerB, err := clientB.NewTaskRunner(t.Context())
		require.NoError(t, err)

		// Closing runnerA and runnerB must leave telemetry completely detached with nothing exported to collectorB.
		require.NoError(t, runnerA.Close())
		require.NoError(t, runnerB.Close())
		assert.Empty(t, collectorB.allSpans())
		assert.Empty(t, collectorB.allLogs())

		// Starting a fresh runner on collectorB afterward proves runnerA's exporters were cleanly detached and not leaked.
		freshB, err := clientB.NewTaskRunner(t.Context())
		require.NoError(t, err)
		require.NoError(t, freshB.RegisterTasks(&telemetryTestTask{}))
		taskID := uuid.New()
		_, err = freshB.ExecuteTask(t.Context(), newTelemetryProtoTask(taskID, "S2B"))
		require.NoError(t, err)
		require.NoError(t, freshB.Close())

		assert.True(t, collectorHasTaskSpan(collectorB, taskID))
		assert.True(t, collectorHasTaskLog(collectorB, taskID))
		assert.False(t, collectorHasTaskLog(collectorA, taskID))
	})
}

func TestTaskRunnerTelemetryOptOutsAndCustomRunnerLogger(t *testing.T) {
	t.Run("runner.WithDisableTelemetry skips auto-telemetry", func(t *testing.T) {
		collector := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		providerBefore := otel.GetTracerProvider()
		loggerBefore := slog.Default()

		wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-key")))
		taskRunner, err := wfClient.NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
		require.NoError(t, err)
		require.NoError(t, taskRunner.Close())

		assert.Same(t, providerBefore, otel.GetTracerProvider())
		assert.Same(t, loggerBefore, slog.Default())
		assert.Empty(t, collector.allSpans())
		assert.Empty(t, collector.allLogs())
	})

	t.Run("workflows.WithDisableTracing skips trace export but keeps task logs", func(t *testing.T) {
		collector := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		providerBefore := otel.GetTracerProvider()

		wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-key")), WithDisableTracing())
		taskRunner, err := wfClient.NewTaskRunner(t.Context())
		require.NoError(t, err)
		require.NoError(t, taskRunner.RegisterTasks(&telemetryTestTask{}))

		assert.Same(t, providerBefore, otel.GetTracerProvider())

		_, err = taskRunner.ExecuteTask(t.Context(), newTelemetryProtoTask(uuid.New(), "S2A"))
		require.NoError(t, err)
		require.NoError(t, taskRunner.Close())

		assert.Empty(t, collector.allSpans())
		assert.Contains(t, collector.logBodies(), "root task log")
	})

	t.Run("runner.WithRunnerLogger stays per-runner without replacing slog.Default", func(t *testing.T) {
		collector := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		var runnerRecords []string
		customRunnerLogger := slog.New(&recordingSlogHandler{name: "custom-runner", records: &runnerRecords})

		wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-key")))
		taskRunner, err := wfClient.NewTaskRunner(t.Context(), runner.WithRunnerLogger(customRunnerLogger))
		require.NoError(t, err)
		require.NoError(t, taskRunner.RegisterTasks(&telemetryTestTask{}))

		assert.Same(t, customRunnerLogger, taskRunner.logger)
		assert.NotSame(t, customRunnerLogger, slog.Default())

		slog.InfoContext(t.Context(), "default logger message")
		require.NoError(t, taskRunner.Close())

		assert.Empty(t, runnerRecords)
		assert.Contains(t, collector.logBodies(), "default logger message")
	})

	t.Run("in-process transport skips auto-telemetry", func(t *testing.T) {
		resetTelemetryConfigurationForTest(t)

		rpcServer := connect.NewServer()
		workflowsv1connect.RegisterWorkflowsServiceHandler(rpcServer, &telemetryStubWorkflowsService{})

		providerBefore := otel.GetTracerProvider()
		loggerBefore := slog.Default()

		wfClient := NewClient(client.New(client.WithTransport(connectinprocess.New(rpcServer)), client.WithAPIKey("key")))
		taskRunner, err := wfClient.NewTaskRunner(t.Context())
		require.NoError(t, err)
		require.NoError(t, taskRunner.Close())

		assert.Same(t, providerBefore, otel.GetTracerProvider())
		assert.Same(t, loggerBefore, slog.Default())
	})

	t.Run("failed NewTaskRunner does not mutate global telemetry", func(t *testing.T) {
		collector := newOTLPCollectorServer(t)
		resetTelemetryConfigurationForTest(t)

		providerBefore := otel.GetTracerProvider()
		loggerBefore := slog.Default()

		wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("runner-key")))
		_, err := wfClient.NewTaskRunner(t.Context(),
			runner.WithNamedCustomCache("dup", cache.Memory()),
			runner.WithNamedCustomCache("dup", cache.Memory()),
		)
		require.Error(t, err)

		assert.Same(t, providerBefore, otel.GetTracerProvider())
		assert.Same(t, loggerBefore, slog.Default())
	})
}

func TestTelemetryLifecycleConcurrentRaceSafety(t *testing.T) {
	collector := newOTLPCollectorServer(t)
	resetTelemetryConfigurationForTest(t)

	wfClient := NewClient(client.New(client.WithURL(collector.server.URL), client.WithAPIKey("race-key")))

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			taskRunner, err := wfClient.NewTaskRunner(t.Context())
			if err != nil {
				return
			}
			slog.InfoContext(t.Context(), "concurrent log")
			_, span := otel.Tracer("race").Start(t.Context(), "concurrent-span")
			span.End()
			_ = taskRunner.Close()
		})
	}
	wg.Wait()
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
	defaultSlogFanout.add(&recordingSlogHandler{name: "first", records: &records})
	slog.Info("one")

	defaultSlogFanout.add(&recordingSlogHandler{name: "second", records: &records})
	slog.Info("two")

	assert.Equal(t, []string{"first:one", "first:two", "second:two"}, records)
}

func TestConfigureSlogHandlerPreservesExistingCustomHandler(t *testing.T) {
	resetSlogConfigurationForTest(t)

	records := make([]string, 0)
	slog.SetDefault(slog.New(&recordingSlogHandler{name: "existing", records: &records}))

	defaultSlogFanout.add(&recordingSlogHandler{name: "configured", records: &records})
	slog.Info("hello")

	assert.Equal(t, []string{"existing:hello", "configured:hello"}, records)
}

func TestConfigureConsoleLoggingIsIdempotent(t *testing.T) {
	resetSlogConfigurationForTest(t)

	ConfigureConsoleLogging(slog.LevelInfo)
	firstLogger := slog.Default()
	ConfigureConsoleLogging(slog.LevelDebug)

	assert.Same(t, firstLogger, slog.Default())
	assert.False(t, slog.Default().Enabled(t.Context(), slog.LevelDebug))
}

func TestWithSpanAndTracerAttachTaskIDAndOptions(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	taskID := uuid.New()
	ctx := context.WithValue(t.Context(), contextKeyTaskExecution, &taskExecutionContext{
		CurrentTask: workflowsv1.Task_builder{Id: tileboxv1.NewUUID(taskID)}.Build(),
		runner:      &TaskRunner{tracer: tracerProvider.Tracer("test")},
	})

	callerOpts := make([]oteltrace.SpanStartOption, 1, 4)
	callerOpts[0] = oteltrace.WithAttributes(attribute.String("stage", "download"))

	result, err := WithSpanResult(ctx, "expensive-compute", func(ctx context.Context) (string, error) {
		assert.True(t, oteltrace.SpanContextFromContext(ctx).IsValid())
		return "ok", nil
	}, callerOpts...)
	require.NoError(t, err)
	assert.Equal(t, "ok", result)
	assert.Len(t, callerOpts, 1) // caller slice was not mutated

	err = WithSpan(ctx, "nested-step", func(ctx context.Context) error {
		_, directSpan := Tracer(ctx).Start(ctx, "manual-child", oteltrace.WithAttributes(attribute.String("op", "manual")))
		directSpan.End()
		return nil
	}, oteltrace.WithAttributes(attribute.String("step", "outer")))
	require.NoError(t, err)

	endedSpans := spanRecorder.Ended()
	require.Len(t, endedSpans, 3)

	attrsByName := make(map[string]map[string]string, len(endedSpans))
	for _, s := range endedSpans {
		attrs := make(map[string]string, len(s.Attributes()))
		for _, kv := range s.Attributes() {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		attrsByName[s.Name()] = attrs
	}

	assert.Equal(t, taskID.String(), attrsByName["expensive-compute"]["task_id"])
	assert.Equal(t, "download", attrsByName["expensive-compute"]["stage"])
	assert.Equal(t, taskID.String(), attrsByName["nested-step"]["task_id"])
	assert.Equal(t, "outer", attrsByName["nested-step"]["step"])
	assert.Equal(t, taskID.String(), attrsByName["manual-child"]["task_id"])
	assert.Equal(t, "manual", attrsByName["manual-child"]["op"])
}

func TestWithSpanAndTracerEdgeCases(t *testing.T) {
	t.Run("outside task context and nil context", func(t *testing.T) {
		called := false
		err := WithSpan(t.Context(), "without-task-context", func(ctx context.Context) error {
			called = true
			assert.False(t, oteltrace.SpanContextFromContext(ctx).IsValid())
			return nil
		})
		require.NoError(t, err)
		assert.True(t, called)

		tracer := Tracer(t.Context())
		require.NotNil(t, tracer)
		spanCtx, span := tracer.Start(t.Context(), "noop-span")
		assert.False(t, oteltrace.SpanContextFromContext(spanCtx).IsValid())
		span.End()

		nilTracer := Tracer(nil) //nolint:staticcheck // deliberately verifying nil-context safety
		require.NotNil(t, nilTracer)
		_, nilSpan := nilTracer.Start(t.Context(), "noop-nil-ctx")
		nilSpan.End()
	})

	t.Run("zero task ID omits task_id attribute", func(t *testing.T) {
		spanRecorder := tracetest.NewSpanRecorder()
		tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
		ctx := context.WithValue(t.Context(), contextKeyTaskExecution, &taskExecutionContext{
			runner: &TaskRunner{tracer: tracerProvider.Tracer("test")},
		})

		err := WithSpan(ctx, "zero-id-span", func(context.Context) error { return nil })
		require.NoError(t, err)

		ended := spanRecorder.Ended()
		require.Len(t, ended, 1)
		for _, kv := range ended[0].Attributes() {
			assert.NotEqual(t, attribute.Key("task_id"), kv.Key)
		}
	})

	t.Run("nil runner tracer runs f without span", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), contextKeyTaskExecution, &taskExecutionContext{
			runner: &TaskRunner{},
		})

		val, err := WithSpanResult(ctx, "nil-tracer", func(ctx context.Context) (int, error) {
			assert.False(t, oteltrace.SpanContextFromContext(ctx).IsValid())
			return 7, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 7, val)

		spanCtx, span := Tracer(ctx).Start(ctx, "nil-tracer-direct")
		assert.False(t, oteltrace.SpanContextFromContext(spanCtx).IsValid())
		span.End()
	})
}

func TestOTLPEndpointURLValidation(t *testing.T) {
	urlWithPrefix, ok := otlpEndpointURL("https://user:secret@api.tilebox.com/prefix?token=1#frag", otlpTracesPath)
	require.True(t, ok)
	assert.Equal(t, "https://api.tilebox.com/prefix/v1/traces", urlWithPrefix)

	_, ok = otlpEndpointURL("https://:443", otlpTracesPath)
	assert.False(t, ok)

	_, ok = otlpEndpointURL("unix:///tmp/socket", otlpLogsPath)
	assert.False(t, ok)
}

type telemetryStubWorkflowsService struct {
	workflowsv1connect.UnimplementedWorkflowsServiceHandler
}

func (s *telemetryStubWorkflowsService) GetCluster(_ context.Context, req *workflowsv1.GetClusterRequest) (*workflowsv1.Cluster, error) {
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(), nil
}

func (s *telemetryStubWorkflowsService) GetClusterRunnerEnvironment(_ context.Context, req *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{
		Cluster: workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(),
	}.Build(), nil
}

type otlpCollectorServer struct {
	server *httptest.Server

	mu            sync.Mutex
	traceAuth     []string
	logAuth       []string
	exportedSpans []*tracepb.Span
	exportedLogs  []*logspb.LogRecord
}

func newOTLPCollectorServer(t *testing.T) *otlpCollectorServer {
	t.Helper()

	collector := &otlpCollectorServer{}

	rpcServer := connect.NewServer()
	workflowsv1connect.RegisterWorkflowsServiceHandler(rpcServer, &telemetryStubWorkflowsService{})

	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcServer)
	mux.HandleFunc(otlpTracesPath, func(w http.ResponseWriter, r *http.Request) {
		body, err := readMaybeGzipBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		collector.mu.Lock()
		collector.traceAuth = append(collector.traceAuth, r.Header.Get("Authorization"))
		for _, rs := range req.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				collector.exportedSpans = append(collector.exportedSpans, ss.GetSpans()...)
			}
		}
		collector.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc(otlpLogsPath, func(w http.ResponseWriter, r *http.Request) {
		body, err := readMaybeGzipBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req collogpb.ExportLogsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		collector.mu.Lock()
		collector.logAuth = append(collector.logAuth, r.Header.Get("Authorization"))
		for _, rl := range req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				collector.exportedLogs = append(collector.exportedLogs, sl.GetLogRecords()...)
			}
		}
		collector.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	collector.server = httptest.NewServer(mux)
	t.Cleanup(collector.server.Close)
	return collector
}

func (c *otlpCollectorServer) traceAuthHeaders() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.traceAuth...)
}

func (c *otlpCollectorServer) logAuthHeaders() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.logAuth...)
}

func (c *otlpCollectorServer) allSpans() []*tracepb.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*tracepb.Span(nil), c.exportedSpans...)
}

func (c *otlpCollectorServer) allLogs() []*logspb.LogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*logspb.LogRecord(nil), c.exportedLogs...)
}

func (c *otlpCollectorServer) spanNames() []string {
	spans := c.allSpans()
	names := make([]string, 0, len(spans))
	for _, s := range spans {
		names = append(names, s.GetName())
	}
	return names
}

func (c *otlpCollectorServer) spansByName() map[string]*tracepb.Span {
	spans := c.allSpans()
	byName := make(map[string]*tracepb.Span, len(spans))
	for _, s := range spans {
		byName[s.GetName()] = s
	}
	return byName
}

func (c *otlpCollectorServer) logBodies() []string {
	logs := c.allLogs()
	bodies := make([]string, 0, len(logs))
	for _, l := range logs {
		bodies = append(bodies, l.GetBody().GetStringValue())
	}
	return bodies
}

func (c *otlpCollectorServer) logsByBody() map[string]*logspb.LogRecord {
	logs := c.allLogs()
	byBody := make(map[string]*logspb.LogRecord, len(logs))
	for _, l := range logs {
		byBody[l.GetBody().GetStringValue()] = l
	}
	return byBody
}

func collectorHasTaskSpan(collector *otlpCollectorServer, taskID uuid.UUID) bool {
	for _, s := range collector.allSpans() {
		if otlpAttrsMap(s.GetAttributes())["task_id"] == taskID.String() {
			return true
		}
	}
	return false
}

func collectorHasTaskLog(collector *otlpCollectorServer, taskID uuid.UUID) bool {
	for _, l := range collector.allLogs() {
		if otlpAttrsMap(l.GetAttributes())["task_id"] == taskID.String() {
			return true
		}
	}
	return false
}

func readMaybeGzipBody(r *http.Request) ([]byte, error) {
	reader := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		gzReader, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gzReader.Close() }()
		reader = gzReader
	}
	return io.ReadAll(reader)
}

func otlpAttrsMap(kvs []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		switch v := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_StringValue:
			out[kv.GetKey()] = v.StringValue
		case *commonpb.AnyValue_IntValue:
			out[kv.GetKey()] = attribute.Int64Value(v.IntValue).String()
		case *commonpb.AnyValue_BoolValue:
			out[kv.GetKey()] = attribute.BoolValue(v.BoolValue).String()
		case *commonpb.AnyValue_DoubleValue:
			out[kv.GetKey()] = attribute.Float64Value(v.DoubleValue).String()
		}
	}
	return out
}

func resetSlogConfigurationForTest(t *testing.T) {
	t.Helper()

	previousDefault := slog.Default()
	slog.SetDefault(initialDefaultSlogLogger)

	defaultSlogFanout.mu.Lock()
	previousExternal := defaultSlogFanout.external
	previousManaged := defaultSlogFanout.managed
	previousOriginal := defaultSlogFanout.original
	defaultSlogFanout.external = nil
	defaultSlogFanout.managed = nil
	defaultSlogFanout.original = nil
	defaultSlogFanout.consoleOnce = sync.Once{}
	defaultSlogFanout.mu.Unlock()

	t.Cleanup(func() {
		slog.SetDefault(previousDefault)

		defaultSlogFanout.mu.Lock()
		defer defaultSlogFanout.mu.Unlock()
		defaultSlogFanout.external = previousExternal
		defaultSlogFanout.managed = previousManaged
		defaultSlogFanout.original = previousOriginal
		defaultSlogFanout.consoleOnce = sync.Once{}
	})
}

func resetTelemetryConfigurationForTest(t *testing.T) {
	t.Helper()

	resetSlogConfigurationForTest(t)
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(initialDefaultTracerProvider)

	previousManager := tileboxTelemetry
	currentManager := newTelemetryManager()
	tileboxTelemetry = currentManager

	t.Cleanup(func() {
		tileboxTelemetry = previousManager

		currentManager.mu.Lock()
		activeLog := currentManager.logProvider
		activeTraces := currentManager.traceEntries
		currentManager.mu.Unlock()

		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if activeLog != nil {
			_ = activeLog.Shutdown(cleanupCtx)
		}
		for tp := range activeTraces {
			if tp != previousProvider {
				_ = tp.Shutdown(cleanupCtx)
			}
		}
		otel.SetTracerProvider(previousProvider)
	})
}
