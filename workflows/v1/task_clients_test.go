package workflows

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"github.com/tilebox/tilebox-go/protogen/datasets/v1/datasetsv1connect"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/query"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type taskClientHookKey struct{}

type taskClientHook func(ctx context.Context) error

func withTaskClientHook(ctx context.Context, hook taskClientHook) context.Context {
	return context.WithValue(ctx, taskClientHookKey{}, hook)
}

func newFakeS3Server(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	objects := make(map[string][]byte)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			objects[r.URL.Path] = body
			mu.Unlock()
			w.Header().Set("ETag", `"etag-ok"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			data, ok := objects[r.URL.Path]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("ETag", `"etag-ok"`)
			_, _ = w.Write(data)
		default:
			http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

type taskClientStubServer struct {
	datasetsv1connect.UnimplementedDatasetServiceHandler
	workflowsv1connect.UnimplementedStorageLocationServiceHandler
	workflowsv1connect.UnimplementedJobServiceHandler
	workflowsv1connect.UnimplementedWorkflowsServiceHandler

	datasetID         uuid.UUID
	storageLocationID uuid.UUID
	s3Endpoint        string
	submittedJobID    uuid.UUID

	mu               sync.Mutex
	datasetAuths     []string
	storageAuths     []string
	jobAuths         []string
	submittedReq     *workflowsv1.SubmitJobRequest
	requestedDataset string
}

func newTaskClientTestServer(t *testing.T, apiKey string) (*taskClientStubServer, *connect.Client) {
	t.Helper()
	stub := &taskClientStubServer{
		datasetID:         uuid.New(),
		storageLocationID: uuid.New(),
		s3Endpoint:        newFakeS3Server(t),
		submittedJobID:    uuid.New(),
	}
	rpcServer := connect.NewServer()
	datasetsv1connect.RegisterDatasetServiceHandler(rpcServer, stub)
	workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, stub)
	workflowsv1connect.RegisterJobServiceHandler(rpcServer, stub)
	workflowsv1connect.RegisterWorkflowsServiceHandler(rpcServer, stub)

	rpcClient := client.New(
		client.WithAPIKey(apiKey),
		client.WithTransport(connectinprocess.New(rpcServer)),
	)
	return stub, rpcClient
}

func newTaskClientTestRunner(t *testing.T, wfClient *Client) *TaskRunner {
	t.Helper()
	taskRunner, err := wfClient.NewTaskRunner(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, taskRunner.Close()) })
	require.NoError(t, taskRunner.RegisterTasks(&clientAccessTask{}))
	return taskRunner
}

func (s *taskClientStubServer) GetCluster(_ context.Context, req *workflowsv1.GetClusterRequest) (*workflowsv1.Cluster, error) {
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(), nil
}

func (s *taskClientStubServer) GetClusterRunnerEnvironment(_ context.Context, req *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{
		Cluster: workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(),
	}.Build(), nil
}

func (s *taskClientStubServer) GetDataset(ctx context.Context, req *datasetsv1.GetDatasetRequest) (*datasetsv1.Dataset, error) {
	if err := s.recordAuth(ctx, &s.datasetAuths, func() { s.requestedDataset = req.GetSlug() }); err != nil {
		return nil, err
	}
	return datasetsv1.Dataset_builder{
		Id:   tileboxv1.NewUUID(s.datasetID),
		Slug: req.GetSlug(),
		Name: "Sentinel-2 L2A",
	}.Build(), nil
}

func (s *taskClientStubServer) CreateStorageAccessSession(ctx context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	if err := s.recordAuth(ctx, &s.storageAuths, nil); err != nil {
		return nil, err
	}
	if req.GetSlug() != "results" {
		return nil, connect.NewError(connect.CodeNotFound, "unknown storage location")
	}
	return workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(s.storageLocationID),
		ExpiresAt:         timestamppb.New(time.Now().Add(time.Hour)),
		S3: workflowsv1.StorageS3Connection_builder{
			CredentialMode:  workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_TILEBOX_MANAGED,
			Endpoint:        s.s3Endpoint,
			Bucket:          "results-bucket",
			Region:          "auto",
			ForcePathStyle:  true,
			AccessKeyId:     "access-key",
			SecretAccessKey: "secret-key",
			SessionToken:    "session-token",
		}.Build(),
	}.Build(), nil
}

func (s *taskClientStubServer) SubmitJob(ctx context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
	if err := s.recordAuth(ctx, &s.jobAuths, func() { s.submittedReq = req }); err != nil {
		return nil, err
	}
	return workflowsv1.Job_builder{
		Id:   tileboxv1.NewUUID(s.submittedJobID),
		Name: req.GetJobName(),
	}.Build(), nil
}

func (s *taskClientStubServer) recordAuth(ctx context.Context, dst *[]string, extra func()) error {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "missing call info")
	}
	s.mu.Lock()
	*dst = append(*dst, info.RequestHeader().Get("Authorization"))
	if extra != nil {
		extra()
	}
	s.mu.Unlock()
	return nil
}

type followUpTask struct {
	Name string `json:"name"`
}

type clientAccessTask struct {
	DatasetSlug string `json:"dataset_slug"`
	ObjectKey   string `json:"object_key"`
	Payload     string `json:"payload"`
	ChildJob    string `json:"child_job"`
}

func (t *clientAccessTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(taskClientHookKey{}).(taskClientHook); ok && hook != nil {
		return hook(ctx)
	}
	return exerciseTaskClients(ctx, t.DatasetSlug, t.ObjectKey, t.Payload, t.ChildJob)
}

func exerciseTaskClients(ctx context.Context, datasetSlug, objectKey, payload, childJob string) error {
	dataset, err := Datasets(ctx).Get(ctx, datasetSlug)
	if err != nil {
		return err
	}
	if dataset.Slug != datasetSlug {
		return fmt.Errorf("unexpected dataset slug %q", dataset.Slug)
	}

	b, err := Storage(ctx).OpenURI(ctx, "tbx://results/scenes", storage.WithWriteAccess())
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()

	if err := b.WriteAll(ctx, objectKey, []byte(payload), nil); err != nil {
		return err
	}
	got, err := b.ReadAll(ctx, objectKey)
	if err != nil {
		return err
	}
	if string(got) != payload {
		return fmt.Errorf("unexpected object payload %q", string(got))
	}

	if childJob != "" {
		if _, err := Jobs(ctx).Submit(ctx, childJob, []Task{&followUpTask{Name: "follow-up"}}); err != nil {
			return err
		}
	}
	return nil
}

func TestTaskRunner_TaskClientsEndToEnd(t *testing.T) {
	stub, rpcClient := newTaskClientTestServer(t, "task-runner-key")
	wfClient := NewClient(rpcClient, WithDisableTracing())
	taskRunner := newTaskClientTestRunner(t, wfClient)

	var seenDatasets []*datasets.Client
	var seenStorage []*storage.Client
	var seenJobs []JobClient

	execCtx := withTaskClientHook(t.Context(), func(ctx context.Context) error {
		seenDatasets = append(seenDatasets, Datasets(ctx))
		seenStorage = append(seenStorage, Storage(ctx))
		seenJobs = append(seenJobs, Jobs(ctx))
		return exerciseTaskClients(ctx, "open_data.copernicus.sentinel2_msi", "tile.txt", "ok", "child-job")
	})

	jobID := uuid.Must(uuid.NewV7())
	for range 2 {
		resp, execErr := taskRunner.ExecuteTask(execCtx, makeWorkflowTask(t, jobID, &clientAccessTask{}))
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask(), "failed task: %v", resp.GetFailedTask())
	}

	require.Len(t, seenDatasets, 2)
	assert.Same(t, wfClient.datasetsClient, seenDatasets[0])
	assert.Same(t, seenDatasets[0], seenDatasets[1], "all tasks on a runner must share the same datasets client")

	require.Len(t, seenStorage, 2)
	assert.Same(t, wfClient.storageClient, seenStorage[0])
	assert.Same(t, seenStorage[0], seenStorage[1], "all tasks on a runner must share the same storage client")

	require.Len(t, seenJobs, 2)
	assert.Same(t, wfClient.Jobs, seenJobs[0])
	assert.Same(t, seenJobs[0], seenJobs[1], "all tasks on a runner must share the same jobs client")

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, []string{"Bearer task-runner-key", "Bearer task-runner-key"}, stub.datasetAuths)
	assert.Equal(t, []string{"Bearer task-runner-key"}, stub.storageAuths, "second task must reuse the cached storage access session")
	assert.Equal(t, []string{"Bearer task-runner-key", "Bearer task-runner-key"}, stub.jobAuths)
	assert.Equal(t, "open_data.copernicus.sentinel2_msi", stub.requestedDataset)
	require.NotNil(t, stub.submittedReq)
	assert.Equal(t, "child-job", stub.submittedReq.GetJobName())
	// Jobs submitted via workflows.Jobs(ctx) remain unscoped unless job.WithWorkflow / job.WithWorkflowID is passed.
	for _, id := range stub.submittedReq.GetTasks().GetIdentifierLookup() {
		assert.Nil(t, id.GetWorkflowId())
	}
}

func TestTaskClients_FallbackOutsideTaskContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "background context", ctx: context.Background()},
		{name: "nil context", ctx: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := Datasets(tc.ctx)
			st := Storage(tc.ctx)
			jb := Jobs(tc.ctx)

			require.NotNil(t, ds)
			require.NotNil(t, st)
			require.NotNil(t, jb)

			// Memoized singletons: repeated calls return identical fallback pointers.
			assert.Same(t, ds, Datasets(tc.ctx))
			assert.Same(t, st, Storage(tc.ctx))
			assert.Same(t, jb, Jobs(tc.ctx))

			callCtx := t.Context()
			now := time.Now().UTC()
			interval := query.NewTimeInterval(now.Add(-time.Hour), now)

			// Datasets unary and paginated iterator RPCs
			_, err := ds.Get(callCtx, "open_data.copernicus.sentinel2_msi")
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = ds.List(callCtx)
			require.ErrorIs(t, err, ErrNotInTaskContext)
			var queryErr error
			for _, err := range ds.Query(callCtx, uuid.New(), datasets.WithTemporalExtent(interval)) {
				queryErr = err
				break
			}
			require.ErrorIs(t, queryErr, ErrNotInTaskContext)

			// Storage unary, bucket opener, and subscription RPCs
			_, err = st.Get(callCtx, "results")
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = st.List(callCtx)
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = st.OpenBucket(callCtx, "results")
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = st.OpenBucketByID(callCtx, uuid.New())
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = st.OpenURI(callCtx, "tbx://results/scenes", storage.WithWriteAccess())
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = st.Subscriptions.List(callCtx, "results")
			require.ErrorIs(t, err, ErrNotInTaskContext)

			// Jobs RPCs (including workflow lookup via job.WithWorkflow)
			_, err = jb.Submit(callCtx, "test-job", []Task{&followUpTask{Name: "x"}})
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = jb.Submit(callCtx, "wf-job", []Task{&followUpTask{Name: "x"}}, job.WithWorkflow("my-wf"))
			require.ErrorIs(t, err, ErrNotInTaskContext)
			_, err = jb.Get(callCtx, uuid.New())
			require.ErrorIs(t, err, ErrNotInTaskContext)
			var jobsQueryErr error
			for _, err := range jb.Query(callCtx, job.WithTemporalExtent(interval)) {
				jobsQueryErr = err
				break
			}
			require.ErrorIs(t, jobsQueryErr, ErrNotInTaskContext)
		})
	}
}

func TestTaskClients_ZeroValueClientFallsBackSafely(t *testing.T) {
	var typedNilJobs *jobClient
	wfClient := &Client{
		Jobs:           typedNilJobs,
		taskService:    mockTaskService{},
		Clusters:       &clusterClient{service: &mockClusterService{}},
		disableTracing: true,
	}
	taskRunner := newTaskClientTestRunner(t, wfClient)

	var dsErr, stErr, jbErr error
	execCtx := withTaskClientHook(t.Context(), func(ctx context.Context) error {
		_, dsErr = Datasets(ctx).List(ctx)
		_, stErr = Storage(ctx).List(ctx)
		_, jbErr = Jobs(ctx).Get(ctx, uuid.New())
		return nil
	})

	resp, err := taskRunner.ExecuteTask(execCtx, makeWorkflowTask(t, uuid.New(), &clientAccessTask{}))
	require.NoError(t, err)
	require.NotNil(t, resp.GetComputedTask())

	require.ErrorIs(t, dsErr, ErrNotInTaskContext)
	require.ErrorIs(t, stErr, ErrNotInTaskContext)
	require.ErrorIs(t, jbErr, ErrNotInTaskContext)
}

func TestTaskClients_WithInjectorsAndOverrides(t *testing.T) {
	_, rpcClient := newTaskClientTestServer(t, "override-key")
	overrideDatasets := datasets.NewClient(rpcClient, datasets.WithDisableTracing())
	overrideStorage := storage.NewClient(rpcClient, storage.WithDisableTracing())
	overrideWorkflows := NewClient(rpcClient, WithDisableTracing())

	t.Run("standalone unit test without TaskRunner", func(t *testing.T) {
		ctx := WithDatasets(t.Context(), overrideDatasets)
		ctx = WithStorage(ctx, overrideStorage)
		ctx = WithJobs(ctx, overrideWorkflows.Jobs)

		assert.Same(t, overrideDatasets, Datasets(ctx))
		assert.Same(t, overrideStorage, Storage(ctx))
		assert.Same(t, overrideWorkflows.Jobs, Jobs(ctx))

		task := &clientAccessTask{
			DatasetSlug: "open_data.copernicus.sentinel2_msi",
			ObjectKey:   "unit.txt",
			Payload:     "unit-test-data",
			ChildJob:    "unit-child",
		}
		require.NoError(t, task.Execute(ctx))
	})

	t.Run("override inside active TaskRunner takes precedence and nil clears runner client", func(t *testing.T) {
		runnerClient := NewClient(rpcClient, WithDisableTracing())
		taskRunner := newTaskClientTestRunner(t, runnerClient)

		execCtx := withTaskClientHook(t.Context(), func(ctx context.Context) error {
			assert.Same(t, runnerClient.datasetsClient, Datasets(ctx))
			assert.Same(t, runnerClient.storageClient, Storage(ctx))
			assert.Same(t, runnerClient.Jobs, Jobs(ctx))

			// Partial override replaces only datasets, keeping runner storage and jobs
			dsOverridden := WithDatasets(ctx, overrideDatasets)
			assert.Same(t, overrideDatasets, Datasets(dsOverridden))
			assert.Same(t, runnerClient.storageClient, Storage(dsOverridden))
			assert.Same(t, runnerClient.Jobs, Jobs(dsOverridden))

			// Explicit nil and typed-nil overrides hide runner clients instead of leaking or panicking
			var typedNilJobs *jobClient
			for _, cleared := range []context.Context{
				WithJobs(WithStorage(WithDatasets(ctx, nil), nil), nil),
				WithJobs(WithStorage(WithDatasets(ctx, nil), nil), typedNilJobs),
			} {
				require.NotNil(t, Datasets(cleared))
				require.NotNil(t, Storage(cleared))
				require.NotNil(t, Jobs(cleared))

				_, err := Datasets(cleared).List(cleared)
				require.ErrorIs(t, err, ErrNotInTaskContext)
				_, err = Storage(cleared).List(cleared)
				require.ErrorIs(t, err, ErrNotInTaskContext)
				_, err = Jobs(cleared).Get(cleared, uuid.New())
				require.ErrorIs(t, err, ErrNotInTaskContext)
			}

			// Original parent context remains untouched
			assert.Same(t, runnerClient.datasetsClient, Datasets(ctx))
			assert.Same(t, runnerClient.storageClient, Storage(ctx))
			assert.Same(t, runnerClient.Jobs, Jobs(ctx))
			return nil
		})

		resp, err := taskRunner.ExecuteTask(execCtx, makeWorkflowTask(t, uuid.New(), &clientAccessTask{}))
		require.NoError(t, err)
		require.NotNil(t, resp.GetComputedTask(), "failed task: %v", resp.GetFailedTask())
	})
}

func TestTaskClients_ConcurrentAccess(t *testing.T) {
	_, rpcClient := newTaskClientTestServer(t, "concurrent-key")
	wfClient := NewClient(rpcClient, WithDisableTracing())
	taskRunner := newTaskClientTestRunner(t, wfClient)

	var calls atomic.Int32
	execCtx := withTaskClientHook(t.Context(), func(ctx context.Context) error {
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := range 8 {
			wg.Go(func() {
				assert.Same(t, wfClient.datasetsClient, Datasets(ctx))
				assert.Same(t, wfClient.storageClient, Storage(ctx))
				assert.Same(t, wfClient.Jobs, Jobs(ctx))

				if err := exerciseTaskClients(ctx, "open_data.copernicus.sentinel2_msi", fmt.Sprintf("item-%d.txt", i), "concurrent", "concurrent-job"); err != nil {
					errCh <- err
					return
				}
				if _, err := Datasets(context.Background()).List(ctx); !errors.Is(err, ErrNotInTaskContext) {
					errCh <- fmt.Errorf("expected ErrNotInTaskContext, got %w", err)
					return
				}
				calls.Add(1)
			})
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			return err
		}
		return nil
	})

	type taskResult struct {
		resp *workflowsv1.ExecuteTaskResponse
		err  error
	}
	results := make([]taskResult, 4)

	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			resp, execErr := taskRunner.ExecuteTask(execCtx, makeWorkflowTask(t, uuid.New(), &clientAccessTask{}))
			results[i] = taskResult{resp: resp, err: execErr}
		})
	}
	wg.Wait()

	for _, res := range results {
		require.NoError(t, res.err)
		require.NotNil(t, res.resp.GetComputedTask(), "failed task: %v", res.resp.GetFailedTask())
	}
	assert.Equal(t, int32(32), calls.Load())
}
