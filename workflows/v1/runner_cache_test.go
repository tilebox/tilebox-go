package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"github.com/tilebox/tilebox-go/workflows/v1/runner"
	"go.opentelemetry.io/otel/trace/noop"
)

type cacheSceneStats struct {
	SceneID     string `json:"scene_id"`
	ValidPixels int    `json:"valid_pixels"`
}

type prepareSceneTask struct {
	SceneID     string `json:"scene_id"`
	ValidPixels int    `json:"valid_pixels"`
}

func (t *prepareSceneTask) Execute(ctx context.Context) error {
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	if err := cache.Typed[cacheSceneStats](c.Group("stats")).Set(ctx, t.SceneID, cacheSceneStats{
		SceneID:     t.SceneID,
		ValidPixels: t.ValidPixels,
	}); err != nil {
		return err
	}
	raw, err := c.OpenBucket(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	return raw.WriteAll(ctx, "tiles/"+t.SceneID+".bin", []byte("tile-"+t.SceneID), nil)
}

type mergeScenesTask struct {
	ExpectedTotal int `json:"expected_total"`
}

func (t *mergeScenesTask) Execute(ctx context.Context) error {
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	total := 0
	raw, err := c.OpenBucket(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()

	for entry, err := range cache.Typed[cacheSceneStats](c.Group("stats")).Items(ctx) {
		if err != nil {
			return err
		}
		total += entry.Value.ValidPixels
		b, err := raw.ReadAll(ctx, "tiles/"+entry.Key+".bin")
		if err != nil {
			return err
		}
		if string(b) != "tile-"+entry.Key {
			return errors.New("unexpected raw tile payload")
		}
	}
	if total != t.ExpectedTotal {
		return errors.New("unexpected merged pixel total")
	}
	return c.Set(ctx, "merged_total", total)
}

type namedCacheTask struct{}

func (t *namedCacheTask) Execute(ctx context.Context) error {
	if _, err := cache.Default(ctx); !errors.Is(err, cache.ErrNoCache) {
		return errors.New("expected ErrNoCache for default cache")
	}
	scratch, err := cache.Named(ctx, "scratch")
	if err != nil {
		return err
	}
	return scratch.Set(ctx, "ready", true)
}

type stubStorageAccessClient struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	fn     func(ctx context.Context, slug string, permission storage.AccessPermission) (*storage.AccessSession, error)
	once   sync.Once
	client *storage.Client
}

func (s *stubStorageAccessClient) CreateStorageAccessSession(ctx context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	if req.GetId() != nil {
		return nil, errors.New("unexpected CreateAccessSessionByID")
	}
	sess, err := s.fn(ctx, req.GetSlug(), storage.AccessPermission(req.GetAccess()))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	b := workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(sess.StorageLocationID),
	}
	if sess.Local != nil {
		b.Local = workflowsv1.StorageLocalConnection_builder{Path: sess.Local.Path}.Build()
	}
	return b.Build(), nil
}

func (s *stubStorageAccessClient) storageClient() *storage.Client {
	s.once.Do(func() {
		server := connect.NewServer()
		workflowsv1connect.RegisterStorageLocationServiceHandler(server, s)
		s.client = storage.NewClient(client.New(client.WithTransport(connectinprocess.New(server))), storage.WithDisableTracing())
	})
	return s.client
}

func makeWorkflowTask(t *testing.T, jobID uuid.UUID, task Task) *workflowsv1.Task {
	t.Helper()
	input, err := json.Marshal(task)
	require.NoError(t, err)
	id := identifierFromTask(task)
	return workflowsv1.Task_builder{
		Id:      tileboxv1.NewUUID(uuid.New()),
		Display: new(id.Name()),
		Identifier: workflowsv1.TaskIdentifier_builder{
			Name:    id.Name(),
			Version: id.Version(),
		}.Build(),
		Input: input,
		Job: workflowsv1.Job_builder{
			Id: tileboxv1.NewUUID(jobID),
		}.Build(),
	}.Build()
}

func TestTaskRunner_CacheMapReduceEndToEnd(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("")
	clusterClient := &clusterClient{service: &mockClusterService{}}

	taskRunner, err := newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
		runner.WithCustomCache(cache.Memory()),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, taskRunner.Close()) }()

	require.NoError(t, taskRunner.RegisterTasks(&prepareSceneTask{}, &mergeScenesTask{}))

	jobID := uuid.Must(uuid.NewV7())
	for _, scene := range []prepareSceneTask{
		{SceneID: "scene-a", ValidPixels: 100},
		{SceneID: "scene-b", ValidPixels: 250},
	} {
		resp, execErr := taskRunner.ExecuteTask(t.Context(), makeWorkflowTask(t, jobID, &scene))
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())
	}

	resp, err := taskRunner.ExecuteTask(t.Context(), makeWorkflowTask(t, jobID, &mergeScenesTask{ExpectedTotal: 350}))
	require.NoError(t, err)
	require.NotNil(t, resp.GetComputedTask())

	jobCache, err := taskRunner.caches.ForJob(jobID, cache.DefaultName)
	require.NoError(t, err)
	mergedTotal, err := cache.Get[int](t.Context(), jobCache, "merged_total")
	require.NoError(t, err)
	assert.Equal(t, 350, mergedTotal)
}

func TestTaskRunner_DefaultLazyHostedCacheAndOptions(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("")
	clusterClient := &clusterClient{service: &mockClusterService{}}

	t.Run("defaults lazily to tbx://default/cache without startup RPC", func(t *testing.T) {
		localDir := filepath.Join(t.TempDir(), "hosted-sim")
		locID := uuid.New()
		var sessionCalls atomic.Int32
		storageClient := &stubStorageAccessClient{
			fn: func(_ context.Context, slug string, permission storage.AccessPermission) (*storage.AccessSession, error) {
				sessionCalls.Add(1)
				assert.Equal(t, "default", slug)
				assert.Equal(t, storage.AccessReadWrite, permission)
				return &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: localDir},
				}, nil
			},
		}

		taskRunner, err := newTaskRunnerWithConfig(t.Context(), taskRunnerConfig{
			service:       mockTaskService{},
			clusterClient: clusterClient,
			clients:       taskClients{storage: storageClient.storageClient()},
			tracer:        tracer,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, taskRunner.Close()) }()

		assert.Zero(t, sessionCalls.Load(), "constructing TaskRunner must not make storage RPCs")

		require.NoError(t, taskRunner.RegisterTasks(&prepareSceneTask{}))
		jobID := uuid.Must(uuid.NewV7())
		resp, err := taskRunner.ExecuteTask(t.Context(), makeWorkflowTask(t, jobID, &prepareSceneTask{
			SceneID:     "s1",
			ValidPixels: 42,
		}))
		require.NoError(t, err)
		require.NotNil(t, resp.GetComputedTask())
		assert.Equal(t, int32(1), sessionCalls.Load())
	})

	t.Run("named-only caches omit default cache", func(t *testing.T) {
		taskRunner, err := newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithNamedCustomCache("scratch", cache.Memory()),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, taskRunner.Close()) }()

		require.NoError(t, taskRunner.RegisterTasks(&namedCacheTask{}))
		jobID := uuid.Must(uuid.NewV7())
		resp, err := taskRunner.ExecuteTask(t.Context(), makeWorkflowTask(t, jobID, &namedCacheTask{}))
		require.NoError(t, err)
		require.NotNil(t, resp.GetComputedTask())

		scratch, err := taskRunner.caches.ForJob(jobID, "scratch")
		require.NoError(t, err)
		ready, err := cache.Get[bool](t.Context(), scratch, "ready")
		require.NoError(t, err)
		assert.True(t, ready)
	})

	t.Run("default plus named URI caches work together", func(t *testing.T) {
		taskRunner, err := newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithCache("tbx://workflow-cache/cache", cache.WithCodec(cache.DefaultCodec())),
			runner.WithNamedCache("scratch", "tbx://fast-scratch/tmp"),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, taskRunner.Close()) }()

		assert.Equal(t, []string{cache.DefaultName, "scratch"}, taskRunner.caches.Names())
	})

	t.Run("duplicate and conflicting cache options fail at runner construction", func(t *testing.T) {
		_, err := newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithCache("tbx://workflow-cache"),
			runner.WithCache("tbx://other-cache"),
		)
		require.ErrorContains(t, err, "duplicate cache name")

		_, err = newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithCache("tbx://workflow-cache"),
			runner.WithCustomCache(cache.Memory()),
		)
		require.ErrorContains(t, err, "duplicate cache name")

		_, err = newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithCustomCache(cache.Memory()),
			runner.WithNamedCustomCache(cache.DefaultName, cache.Memory()),
		)
		require.ErrorContains(t, err, "duplicate cache name")

		_, err = newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
			runner.WithNamedCache("Scratch", "tbx://a"),
			runner.WithNamedCache("scratch", "tbx://b"),
		)
		require.ErrorContains(t, err, "differ only by case")
	})

	t.Run("Client.NewTaskRunner with nil storageClient returns error instead of panicking on tbx cache", func(t *testing.T) {
		wfClient := &Client{
			taskService:    mockTaskService{},
			Clusters:       clusterClient,
			disableTracing: true,
		}
		taskRunner, err := wfClient.NewTaskRunner(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, taskRunner.Close()) }()

		c, err := taskRunner.caches.ForJob(uuid.New(), cache.DefaultName)
		require.NoError(t, err)
		err = c.Set(t.Context(), "k", "v")
		require.ErrorContains(t, err, "without a storage client")
	})

	t.Run("runner.WithDisableCache disables default cache without storage RPCs and rejects conflicting cache options", func(t *testing.T) {
		var sessionCalls atomic.Int32
		storageClient := &stubStorageAccessClient{
			fn: func(_ context.Context, _ string, _ storage.AccessPermission) (*storage.AccessSession, error) {
				sessionCalls.Add(1)
				return nil, errors.New("storage RPC must not be called when cache is disabled")
			},
		}

		taskRunner, err := newTaskRunnerWithConfig(t.Context(), taskRunnerConfig{
			service:       mockTaskService{},
			clusterClient: clusterClient,
			clients:       taskClients{storage: storageClient.storageClient()},
			tracer:        tracer,
		},
			runner.WithDisableCache(),
			runner.WithDisableCache(), // idempotent
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, taskRunner.Close()) }()
		require.NoError(t, taskRunner.RegisterTasks(&disabledCacheCheckTask{}))

		resp, err := taskRunner.ExecuteTask(t.Context(), workflowsv1.Task_builder{
			Id: tileboxv1.NewUUID(uuid.New()),
			Identifier: workflowsv1.TaskIdentifier_builder{
				Name:    "disabledCacheCheckTask",
				Version: "v0.0",
			}.Build(),
			Input: []byte("{}"),
			Job:   workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
		}.Build())
		require.NoError(t, err)
		require.NotNil(t, resp.GetComputedTask(), "failed task: %v", resp.GetFailedTask())
		assert.Zero(t, sessionCalls.Load())

		for _, conflicting := range []runner.Option{
			runner.WithCache("tbx://workflow-cache"),
			runner.WithNamedCache("scratch", "tbx://scratch"),
			runner.WithCustomCache(cache.Memory()),
			runner.WithNamedCustomCache("scratch", cache.Memory()),
		} {
			_, err := newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
				runner.WithDisableCache(),
				conflicting,
			)
			require.ErrorContains(t, err, "WithDisableCache")

			_, err = newTaskRunner(t.Context(), mockTaskService{}, clusterClient, tracer,
				conflicting,
				runner.WithDisableCache(),
			)
			require.ErrorContains(t, err, "WithDisableCache")
		}
	})
}

type disabledCacheCheckTask struct{}

func (t *disabledCacheCheckTask) Execute(ctx context.Context) error {
	names, err := cache.Names(ctx)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return errors.New("expected empty cache names")
	}
	if _, err := cache.Default(ctx); !errors.Is(err, cache.ErrNoCache) {
		return errors.New("expected cache.ErrNoCache from cache.Default")
	}
	if _, err := cache.Named(ctx, "scratch"); !errors.Is(err, cache.ErrNoCache) {
		return errors.New("expected cache.ErrNoCache from cache.Named")
	}
	return nil
}
