package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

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
	"github.com/tilebox/tilebox-go/workflows/v1/cluster"
	"github.com/tilebox/tilebox-go/workflows/v1/runner"
	"go.opentelemetry.io/otel/trace/noop"
)

type runnerEnvironmentAPI struct {
	workflowsv1connect.UnimplementedWorkflowsServiceHandler

	get func(*workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error)
}

func (s *runnerEnvironmentAPI) GetClusterRunnerEnvironment(_ context.Context, request *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	return s.get(request)
}

func TestClusterRunnerEnvironment(t *testing.T) {
	id, releaseID := uuid.New(), uuid.New()
	for _, slug := range []string{"", "workers"} {
		t.Run("cluster="+slug, func(t *testing.T) {
			service := &runnerEnvironmentAPI{get: func(request *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
				assert.Equal(t, slug, request.GetClusterSlug())
				return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{
					Cluster: workflowsv1.Cluster_builder{Slug: slug, DeployedReleases: []*workflowsv1.Workflow{
						workflowsv1.Workflow_builder{Releases: []*workflowsv1.WorkflowRelease{
							workflowsv1.WorkflowRelease_builder{Id: tileboxv1.NewUUID(releaseID)}.Build(),
						}}.Build(),
					}}.Build(),
					EnvironmentVariables: []*workflowsv1.RunnerEnvironmentVariable{
						workflowsv1.RunnerEnvironmentVariable_builder{Id: tileboxv1.NewUUID(id), Name: "TOKEN", Value: " literal\n$VALUE=a ", IsSecret: true}.Build(),
					},
				}.Build(), nil
			}}
			server := connect.NewServer()
			workflowsv1connect.RegisterWorkflowsServiceHandler(server, service)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, server)
			httpServer := httptest.NewServer(mux)
			t.Cleanup(httpServer.Close)
			client := NewClient(connect.NewClient(connecthttp.NewTransport(httpServer.Client(), httpServer.URL)), WithDisableTracing())
			result, err := client.Clusters.GetRunnerEnvironment(t.Context(), slug)
			require.NoError(t, err)
			assert.Equal(t, slug, result.Cluster.Slug)
			require.Len(t, result.Cluster.DeployedWorkflows, 1)
			require.Len(t, result.Cluster.DeployedWorkflows[0].Releases, 1)
			assert.Equal(t, releaseID, result.Cluster.DeployedWorkflows[0].Releases[0].ID)
			assert.Equal(t, []RunnerEnvironmentVariable{{ID: id, Name: "TOKEN", Value: " literal\n$VALUE=a ", IsSecret: true}}, result.EnvironmentVariables)

			service.get = func(*workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
				return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{Cluster: workflowsv1.Cluster_builder{Slug: slug}.Build()}.Build(), nil
			}
			result, err = client.Clusters.GetRunnerEnvironment(t.Context(), slug)
			require.NoError(t, err)
			assert.Empty(t, result.EnvironmentVariables)
			for _, code := range []connect.Code{connect.CodeUnimplemented, connect.CodePermissionDenied} {
				service.get = func(*workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
					return nil, connect.NewError(code, "unavailable")
				}
				_, err = client.Clusters.GetRunnerEnvironment(t.Context(), slug)
				assert.Equal(t, code, connect.CodeOf(err))
			}
		})
	}
}

func Test_clusterClient_Get(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "cluster")

	cluster, err := client.Clusters.Get(ctx, "dev-cluster-ESugE7S4cwADVK")
	require.NoError(t, err)

	assert.Equal(t, "dev-cluster", cluster.Name)
	assert.Equal(t, "dev-cluster-ESugE7S4cwADVK", cluster.Slug)
}

func Test_clusterClient_Create_WithOptions(t *testing.T) {
	ctx := context.Background()
	service := &fakeWorkflowService{
		cluster: workflowsv1.Cluster_builder{
			Slug:        "dev",
			DisplayName: "Dev",
			Description: "Development cluster",
		}.Build(),
	}
	client := clusterClient{service: service}

	cluster, err := client.Create(ctx, "Dev", cluster.WithDescription("Development cluster"), cluster.WithSlug("dev"))
	require.NoError(t, err)

	assert.Equal(t, "Dev", service.createClusterName)
	assert.Equal(t, "Development cluster", service.createClusterDescription)
	assert.Equal(t, "dev", service.createClusterSlug)
	assert.Equal(t, "dev", cluster.Slug)
	assert.Equal(t, "Development cluster", cluster.Description)
}

func Test_clusterClient_Update(t *testing.T) {
	ctx := context.Background()
	service := &fakeWorkflowService{
		cluster: workflowsv1.Cluster_builder{
			Slug:        "dev",
			DisplayName: "Dev",
			Description: "Development cluster",
		}.Build(),
	}
	client := clusterClient{service: service}

	cluster, err := client.Update(ctx, "dev", cluster.WithName("Dev"), cluster.WithDescription("Development cluster"))
	require.NoError(t, err)

	assert.Equal(t, "dev", service.updateClusterSlug)
	require.NotNil(t, service.updateClusterName)
	require.NotNil(t, service.updateClusterDescription)
	assert.Equal(t, "Dev", *service.updateClusterName)
	assert.Equal(t, "Development cluster", *service.updateClusterDescription)
	assert.Equal(t, "Dev", cluster.Name)
	assert.Equal(t, "Development cluster", cluster.Description)
}

func Test_workflowService_CreateCluster_SendsDescriptionAndSlug(t *testing.T) {
	ctx := context.Background()
	connectClient := &fakeWorkflowsConnectClient{}
	service := newWorkflowService(connectClient, noop.NewTracerProvider().Tracer("test"))

	_, err := service.CreateCluster(ctx, "Dev", "Development cluster", "dev")
	require.NoError(t, err)

	require.NotNil(t, connectClient.createClusterRequest)
	assert.Equal(t, "Dev", connectClient.createClusterRequest.GetName())
	assert.Equal(t, "Development cluster", connectClient.createClusterRequest.GetDescription())
	assert.Equal(t, "dev", connectClient.createClusterRequest.GetSlug())
}

func Test_workflowService_UpdateCluster_PreservesOptionalPresence(t *testing.T) {
	ctx := context.Background()
	connectClient := &fakeWorkflowsConnectClient{}
	service := newWorkflowService(connectClient, noop.NewTracerProvider().Tracer("test"))

	_, err := service.UpdateCluster(ctx, "dev", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, connectClient.updateClusterRequest)
	assert.Equal(t, "dev", connectClient.updateClusterRequest.GetClusterSlug())
	assert.False(t, connectClient.updateClusterRequest.HasName())
	assert.False(t, connectClient.updateClusterRequest.HasDescription())

	connectClient.updateClusterRequest = nil
	emptyDescription := ""
	_, err = service.UpdateCluster(ctx, "dev", nil, &emptyDescription)
	require.NoError(t, err)
	require.NotNil(t, connectClient.updateClusterRequest)
	assert.False(t, connectClient.updateClusterRequest.HasName())
	assert.True(t, connectClient.updateClusterRequest.HasDescription())
	assert.Empty(t, connectClient.updateClusterRequest.GetDescription())
}

func Test_clusterClient_List(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "clusters")

	clusters, err := client.Clusters.List(ctx)
	require.NoError(t, err)

	require.Len(t, clusters, 2)
	cluster := clusters[1]
	assert.Equal(t, "dev-cluster", cluster.Name)
	assert.Equal(t, "dev-cluster-ESugE7S4cwADVK", cluster.Slug)
}

type fakeWorkflowsConnectClient struct {
	createClusterRequest           *workflowsv1.CreateClusterRequest
	updateClusterRequest           *workflowsv1.UpdateClusterRequest
	updateWorkflowRequest          *workflowsv1.UpdateWorkflowRequest
	listWorkflowsRequest           *workflowsv1.ListWorkflowsRequest
	listPublicWorkflowsRequest     *workflowsv1.ListPublicWorkflowsRequest
	undeployWorkflowReleaseRequest *workflowsv1.UndeployWorkflowReleaseRequest
}

func (c *fakeWorkflowsConnectClient) CreateCluster(_ context.Context, req *workflowsv1.CreateClusterRequest) (*workflowsv1.Cluster, error) {
	c.createClusterRequest = req
	return workflowsv1.Cluster_builder{Slug: "dev"}.Build(), nil
}

func (c *fakeWorkflowsConnectClient) UpdateCluster(_ context.Context, req *workflowsv1.UpdateClusterRequest) (*workflowsv1.Cluster, error) {
	c.updateClusterRequest = req
	return workflowsv1.Cluster_builder{Slug: "dev"}.Build(), nil
}

func (c *fakeWorkflowsConnectClient) GetCluster(context.Context, *workflowsv1.GetClusterRequest) (*workflowsv1.Cluster, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) GetClusterRunnerEnvironment(context.Context, *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) DeleteCluster(context.Context, *workflowsv1.DeleteClusterRequest) (*workflowsv1.DeleteClusterResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) ListClusters(context.Context, *workflowsv1.ListClustersRequest) (*workflowsv1.ListClustersResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) CreateWorkflow(context.Context, *workflowsv1.CreateWorkflowRequest) (*workflowsv1.Workflow, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) ListWorkflows(_ context.Context, req *workflowsv1.ListWorkflowsRequest) (*workflowsv1.ListWorkflowsResponse, error) {
	c.listWorkflowsRequest = req
	return &workflowsv1.ListWorkflowsResponse{}, nil
}

func (c *fakeWorkflowsConnectClient) ListPublicWorkflows(_ context.Context, req *workflowsv1.ListPublicWorkflowsRequest) (*workflowsv1.ListPublicWorkflowsResponse, error) {
	c.listPublicWorkflowsRequest = req
	return &workflowsv1.ListPublicWorkflowsResponse{}, nil
}

func (c *fakeWorkflowsConnectClient) GetWorkflow(context.Context, *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) UpdateWorkflow(_ context.Context, req *workflowsv1.UpdateWorkflowRequest) (*workflowsv1.Workflow, error) {
	c.updateWorkflowRequest = req
	return workflowsv1.Workflow_builder{Reference: "agentic-workflow"}.Build(), nil
}

func (c *fakeWorkflowsConnectClient) DeleteWorkflow(context.Context, *workflowsv1.DeleteWorkflowRequest) (*workflowsv1.DeleteWorkflowResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) PublishWorkflowRelease(context.Context, *workflowsv1.PublishWorkflowReleaseRequest) (*workflowsv1.WorkflowRelease, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) UnpublishWorkflowRelease(context.Context, *workflowsv1.UnpublishWorkflowReleaseRequest) (*workflowsv1.UnpublishWorkflowReleaseResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) DeployWorkflowRelease(context.Context, *workflowsv1.DeployWorkflowReleaseRequest) (*workflowsv1.DeployWorkflowReleaseResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *fakeWorkflowsConnectClient) UndeployWorkflowRelease(_ context.Context, req *workflowsv1.UndeployWorkflowReleaseRequest) (*workflowsv1.UndeployWorkflowReleaseResponse, error) {
	c.undeployWorkflowReleaseRequest = req
	return &workflowsv1.UndeployWorkflowReleaseResponse{}, nil
}

func TestClusterRunnerEnvironmentApply(t *testing.T) {
	t.Run("sets overrides restores prior state and skips protected vars", func(t *testing.T) {
		const (
			existingKey = "TILEBOX_TEST_EXISTING_VAR"
			emptyKey    = "TILEBOX_TEST_EMPTY_VAR"
			newKey      = "TILEBOX_TEST_NEW_VAR"
			dupKey      = "TILEBOX_TEST_DUP_VAR"
		)
		t.Setenv(existingKey, "original")
		t.Setenv(emptyKey, "")
		t.Setenv("TILEBOX_API_KEY", "bootstrap-secret")
		t.Setenv(newKey, "cleanup-guard")
		require.NoError(t, os.Unsetenv(newKey))
		t.Setenv(dupKey, "before-dup")

		env := &ClusterRunnerEnvironment{
			Cluster: &Cluster{Slug: "prod"},
			EnvironmentVariables: []RunnerEnvironmentVariable{
				{Name: existingKey, Value: "override"},
				{Name: emptyKey, Value: "non-empty"},
				{Name: newKey, Value: "created", IsSecret: true},
				{Name: dupKey, Value: "first"},
				{Name: dupKey, Value: "second"},
				{Name: "TILEBOX_API_KEY", Value: "injected-secret", IsSecret: true},
				{Name: "tilebox_api_url", Value: "https://evil.example"},
			},
		}

		restore, err := env.Apply()
		require.NoError(t, err)

		assert.Equal(t, "override", os.Getenv(existingKey))
		assert.Equal(t, "non-empty", os.Getenv(emptyKey))
		assert.Equal(t, "created", os.Getenv(newKey))
		assert.Equal(t, "second", os.Getenv(dupKey))
		assert.Equal(t, "bootstrap-secret", os.Getenv("TILEBOX_API_KEY"))
		assert.Empty(t, os.Getenv("tilebox_api_url"))

		require.NoError(t, restore())

		assert.Equal(t, "original", os.Getenv(existingKey))
		v, ok := os.LookupEnv(emptyKey)
		assert.True(t, ok, "previously set empty env var must remain set")
		assert.Empty(t, v)
		_, ok = os.LookupEnv(newKey)
		assert.False(t, ok, "previously unset env var must be unset")
		assert.Equal(t, "before-dup", os.Getenv(dupKey))

		// Calling restore a second time must be a no-op and not overwrite later mutations.
		t.Setenv(existingKey, "after-restore")
		require.NoError(t, restore())
		assert.Equal(t, "after-restore", os.Getenv(existingKey))
	})

	t.Run("reference-counts identical overlapping Apply calls and rejects conflicts", func(t *testing.T) {
		const overlapVar = "TILEBOX_TEST_OVERLAP_VAR"
		t.Setenv(overlapVar, "cleanup-guard")
		require.NoError(t, os.Unsetenv(overlapVar))

		envA := &ClusterRunnerEnvironment{
			EnvironmentVariables: []RunnerEnvironmentVariable{
				{Name: overlapVar, Value: "shared-val", IsSecret: true},
			},
		}
		envConflict := &ClusterRunnerEnvironment{
			EnvironmentVariables: []RunnerEnvironmentVariable{
				{Name: overlapVar, Value: "other-val", IsSecret: true},
			},
		}

		restore1, err := envA.Apply()
		require.NoError(t, err)
		restore2, err := envA.Apply()
		require.NoError(t, err)

		// Conflicting Apply fails without mutating os.Environ or leaking secret values.
		_, err = envConflict.Apply()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "shared-val")
		assert.NotContains(t, err.Error(), "other-val")
		assert.Equal(t, "shared-val", os.Getenv(overlapVar))

		// First restore keeps the var active while the second caller is still running.
		require.NoError(t, restore1())
		assert.Equal(t, "shared-val", os.Getenv(overlapVar))

		// Second restore unsets the var completely (no permanent secret leak).
		require.NoError(t, restore2())
		_, exists := os.LookupEnv(overlapVar)
		assert.False(t, exists)
	})

	t.Run("rolls back both modified and newly created vars on error without leaking secrets", func(t *testing.T) {
		const (
			existingKey = "TILEBOX_TEST_ROLLBACK_EXISTING"
			createdKey  = "TILEBOX_TEST_ROLLBACK_CREATED"
			secret      = "super-secret-value-123"
		)
		t.Setenv(existingKey, "before")
		t.Setenv(createdKey, "cleanup-guard")
		require.NoError(t, os.Unsetenv(createdKey))

		env := &ClusterRunnerEnvironment{
			EnvironmentVariables: []RunnerEnvironmentVariable{
				{Name: existingKey, Value: "during"},
				{Name: createdKey, Value: "created-during"},
				{Name: "BAD=NAME", Value: secret, IsSecret: true},
			},
		}

		restore, err := env.Apply()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
		assert.Equal(t, "before", os.Getenv(existingKey))
		_, exists := os.LookupEnv(createdKey)
		assert.False(t, exists)
		require.NoError(t, restore())
	})

	t.Run("redacts variable values in String GoString and slog JSON output", func(t *testing.T) {
		const secret = "top-secret-token-xyz"
		v := RunnerEnvironmentVariable{ID: uuid.New(), Name: "API_TOKEN", Value: secret, IsSecret: true}
		env := &ClusterRunnerEnvironment{
			Cluster:              &Cluster{Slug: "prod"},
			EnvironmentVariables: []RunnerEnvironmentVariable{v},
		}

		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		logger.Info("env", slog.Any("env", env), slog.Any("var", v))

		for _, formatted := range []string{
			fmt.Sprintf("%v", env),
			fmt.Sprintf("%#v", env),
			fmt.Sprintf("%v", v),
			fmt.Sprintf("%#v", v),
			buf.String(),
		} {
			assert.NotContains(t, formatted, secret)
		}
	})

	t.Run("nil and empty environments return no-op restore", func(t *testing.T) {
		var nilEnv *ClusterRunnerEnvironment
		restore, err := nilEnv.Apply()
		require.NoError(t, err)
		require.NoError(t, restore())

		restore, err = (&ClusterRunnerEnvironment{}).Apply()
		require.NoError(t, err)
		require.NoError(t, restore())
	})
}

type envInspectHookKey struct{}

type envInspectTask struct{}

func (t *envInspectTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("tilebox.com/test/EnvInspectTask", "v1.0")
}

func (t *envInspectTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(envInspectHookKey{}).(func()); ok && hook != nil {
		hook()
	}
	return nil
}

type clusterEnvRunnerStub struct {
	workflowsv1connect.UnimplementedWorkflowsServiceHandler
	workflowsv1connect.UnimplementedTaskServiceHandler

	getCalls       int
	envCalls       int
	nextTaskCalls  int
	servedTask     bool
	missingCluster bool
	envErr         error
	envVars        []*workflowsv1.RunnerEnvironmentVariable
}

func (s *clusterEnvRunnerStub) GetCluster(_ context.Context, req *workflowsv1.GetClusterRequest) (*workflowsv1.Cluster, error) {
	s.getCalls++
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(), nil
}

func (s *clusterEnvRunnerStub) GetClusterRunnerEnvironment(_ context.Context, req *workflowsv1.GetClusterRunnerEnvironmentRequest) (*workflowsv1.GetClusterRunnerEnvironmentResponse, error) {
	s.envCalls++
	if s.envErr != nil {
		return nil, s.envErr
	}
	if s.missingCluster {
		return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{
			EnvironmentVariables: s.envVars,
		}.Build(), nil
	}
	slug := req.GetClusterSlug()
	if slug == "" {
		slug = "default-cluster"
	}
	return workflowsv1.GetClusterRunnerEnvironmentResponse_builder{
		Cluster:              workflowsv1.Cluster_builder{Slug: slug, DisplayName: "Default"}.Build(),
		EnvironmentVariables: s.envVars,
	}.Build(), nil
}

func (s *clusterEnvRunnerStub) NextTask(_ context.Context, _ *workflowsv1.NextTaskRequest) (*workflowsv1.NextTaskResponse, error) {
	s.nextTaskCalls++
	if s.servedTask {
		return workflowsv1.NextTaskResponse_builder{}.Build(), nil
	}
	s.servedTask = true
	input, err := json.Marshal(&envInspectTask{})
	if err != nil {
		return nil, err
	}
	return workflowsv1.NextTaskResponse_builder{
		NextTask: workflowsv1.Task_builder{
			Id: tileboxv1.NewUUID(uuid.New()),
			Identifier: workflowsv1.TaskIdentifier_builder{
				Name:    "tilebox.com/test/EnvInspectTask",
				Version: "v1.0",
			}.Build(),
			Input: input,
		}.Build(),
	}.Build(), nil
}

func (s *clusterEnvRunnerStub) TaskComputed(_ context.Context, _ *workflowsv1.ComputedTask) (*workflowsv1.TaskStateResponse, error) {
	return workflowsv1.TaskStateResponse_builder{}.Build(), nil
}

func TestTaskRunnerClusterEnvironment(t *testing.T) {
	const varName = "TILEBOX_TEST_CLUSTER_VAR"

	newTestClient := func(stub *clusterEnvRunnerStub) *Client {
		rpcServer := connect.NewServer()
		workflowsv1connect.RegisterWorkflowsServiceHandler(rpcServer, stub)
		workflowsv1connect.RegisterTaskServiceHandler(rpcServer, stub)
		return NewClient(client.New(client.WithTransport(connectinprocess.New(rpcServer))), WithDisableTracing())
	}

	t.Run("loads and applies cluster env automatically during RunAll and restores on exit", func(t *testing.T) {
		t.Setenv("TILEBOX_API_KEY", "host-key")
		t.Setenv(varName, "host-value")

		stub := &clusterEnvRunnerStub{
			envVars: []*workflowsv1.RunnerEnvironmentVariable{
				workflowsv1.RunnerEnvironmentVariable_builder{Name: varName, Value: "cluster-value", IsSecret: true}.Build(),
				workflowsv1.RunnerEnvironmentVariable_builder{Name: "TILEBOX_API_KEY", Value: "blocked-key", IsSecret: true}.Build(),
			},
		}
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		taskRunner, err := newTestClient(stub).NewTaskRunner(t.Context(),
			runner.WithDisableTelemetry(),
			runner.WithRunnerLogger(logger),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, taskRunner.Close()) })
		require.NoError(t, taskRunner.RegisterTasks(&envInspectTask{}))

		assert.Equal(t, 1, stub.envCalls)
		assert.Equal(t, 0, stub.getCalls)
		assert.Equal(t, "host-value", os.Getenv(varName))

		var gotClusterVar, gotAPIKey string
		ctx := context.WithValue(t.Context(), envInspectHookKey{}, func() {
			gotClusterVar = os.Getenv(varName)
			gotAPIKey = os.Getenv("TILEBOX_API_KEY")
		})
		require.NoError(t, taskRunner.RunAll(ctx))
		assert.Equal(t, "cluster-value", gotClusterVar)
		assert.Equal(t, "host-key", gotAPIKey)
		assert.Equal(t, "host-value", os.Getenv(varName))

		assert.Contains(t, logBuf.String(), "TILEBOX_API_KEY")
		assert.NotContains(t, logBuf.String(), "cluster-value")
		assert.NotContains(t, logBuf.String(), "blocked-key")
	})

	t.Run("applies cluster env during RunForever and restores on cancel", func(t *testing.T) {
		t.Setenv(varName, "host-value")

		stub := &clusterEnvRunnerStub{
			envVars: []*workflowsv1.RunnerEnvironmentVariable{
				workflowsv1.RunnerEnvironmentVariable_builder{Name: varName, Value: "forever-value"}.Build(),
			},
		}
		taskRunner, err := newTestClient(stub).NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, taskRunner.Close()) })
		require.NoError(t, taskRunner.RegisterTasks(&envInspectTask{}))

		runCtx, cancel := context.WithCancel(t.Context())
		var gotVar string
		ctx := context.WithValue(runCtx, envInspectHookKey{}, func() {
			gotVar = os.Getenv(varName)
			cancel()
		})
		require.NoError(t, taskRunner.RunForever(ctx))
		assert.Equal(t, "forever-value", gotVar)
		assert.Equal(t, "host-value", os.Getenv(varName))
	})

	t.Run("WithDisableClusterEnvironment skips GetRunnerEnvironment and env mutation", func(t *testing.T) {
		t.Setenv(varName, "host-value")

		stub := &clusterEnvRunnerStub{
			envVars: []*workflowsv1.RunnerEnvironmentVariable{
				workflowsv1.RunnerEnvironmentVariable_builder{Name: varName, Value: "cluster-value"}.Build(),
			},
		}
		taskRunner, err := newTestClient(stub).NewTaskRunner(t.Context(),
			runner.WithDisableTelemetry(),
			runner.WithDisableClusterEnvironment(),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, taskRunner.Close()) })
		require.NoError(t, taskRunner.RegisterTasks(&envInspectTask{}))

		assert.Equal(t, 0, stub.envCalls)
		assert.Equal(t, 1, stub.getCalls)

		var gotVar string
		ctx := context.WithValue(t.Context(), envInspectHookKey{}, func() {
			gotVar = os.Getenv(varName)
		})
		require.NoError(t, taskRunner.RunAll(ctx))
		assert.Equal(t, "host-value", gotVar)
	})

	t.Run("fails cleanly on missing cluster RPC error or invalid env var", func(t *testing.T) {
		_, err := newTestClient(&clusterEnvRunnerStub{missingCluster: true}).NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
		require.ErrorContains(t, err, "missing cluster")

		_, err = newTestClient(&clusterEnvRunnerStub{envErr: connect.NewError(connect.CodeUnavailable, "unavailable")}).NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
		require.Error(t, err)

		badStub := &clusterEnvRunnerStub{
			envVars: []*workflowsv1.RunnerEnvironmentVariable{
				workflowsv1.RunnerEnvironmentVariable_builder{Name: "BAD=NAME", Value: "secret-val", IsSecret: true}.Build(),
			},
		}
		taskRunner, err := newTestClient(badStub).NewTaskRunner(t.Context(), runner.WithDisableTelemetry())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, taskRunner.Close()) })

		err = taskRunner.RunAll(t.Context())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret-val")
		assert.Zero(t, badStub.nextTaskCalls, "must not poll for tasks when cluster environment fails to apply")
	})
}
