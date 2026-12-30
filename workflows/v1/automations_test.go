package workflows

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	examplesv1 "github.com/tilebox/tilebox-go/protogen/examples/v1"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestAutomationStorageLocationReference(t *testing.T) {
	const slug = "imagery"
	automation := protoToAutomation(workflowsv1.AutomationPrototype_builder{
		StorageEventTriggers: []*workflowsv1.StorageEventTrigger{
			workflowsv1.StorageEventTrigger_builder{
				GlobPattern: "data/*.tif",
				StorageLocation: workflowsv1.StorageLocation_builder{
					Slug: slug, Name: "Imagery",
					Reference: workflowsv1.StorageLocationReference_builder{
						Type:      workflowsv1.StorageType_STORAGE_TYPE_GCS,
						GcsBucket: workflowsv1.GCSBucketReference_builder{Bucket: "bucket", ProjectId: "project", Location: "EU"}.Build(),
					}.Build(),
				}.Build(),
			}.Build(),
		},
	}.Build())
	require.Len(t, automation.StorageEventTriggers, 1)
	assert.Equal(t, "data/*.tif", automation.StorageEventTriggers[0].GlobPattern)
	location := automation.StorageEventTriggers[0].StorageLocation
	assert.Equal(t, slug, location.Slug)
	assert.Equal(t, "Imagery", location.Name)
	assert.Equal(t, &storage.GCSBucketReference{Bucket: "bucket", ProjectID: "project", Location: "EU"}, location.Reference)
}

func TestAutomationClientWrites(t *testing.T) {
	automationID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1546")
	triggerID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1547")
	const locationSlug, secondLocationSlug = "imagery", "metadata"
	for _, method := range []string{"CreateAutomation", "UpdateAutomation"} {
		for _, kind := range []string{"cron", "storage"} {
			t.Run(method+"/"+kind, func(t *testing.T) {
				id, retainedTriggerID := uuid.Nil, uuid.Nil
				if method == "UpdateAutomation" {
					id, retainedTriggerID = automationID, triggerID
				}
				input := &Automation{
					ID: id, Name: "Process arrivals", Disabled: method == "CreateAutomation",
					Prototype: &AutomationTaskPrototype{
						ClusterSlug: "processing", Identifier: NewTaskIdentifier("Process", "v2.3"), Display: "Process scene",
						MaxRetries: 4, Input: []byte{0x0a, 0x03, 'a', 'b', 'c'},
					},
					CronTriggers: []*CronTrigger{}, StorageEventTriggers: []*StorageEventTrigger{},
				}
				request := workflowsv1.AutomationPrototype_builder{
					Id: tileboxv1.NewUUID(id), Name: "Process arrivals", Disabled: method == "CreateAutomation",
					Prototype: workflowsv1.SingleTaskSubmission_builder{
						ClusterSlug: "processing", Identifier: workflowsv1.TaskIdentifier_builder{Name: "Process", Version: "v2.3"}.Build(),
						Display: "Process scene", MaxRetries: 4, Input: []byte{0x0a, 0x03, 'a', 'b', 'c'},
					}.Build(),
				}.Build()
				if kind == "cron" {
					workflowID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1550")
					input.Prototype.WorkflowID = &workflowID
					request.GetPrototype().GetIdentifier().SetWorkflowId(tileboxv1.NewUUID(workflowID))
				}
				if kind == "cron" {
					input.CronTriggers = []*CronTrigger{
						{ID: retainedTriggerID, Schedule: "0 6 * * 1-5"}, {Schedule: "CRON_TZ=Europe/Vienna 30 9 * * 6"},
					}
					request.SetCronTriggers([]*workflowsv1.CronTrigger{
						workflowsv1.CronTrigger_builder{Id: tileboxv1.NewUUID(retainedTriggerID), Schedule: "0 6 * * 1-5"}.Build(),
						workflowsv1.CronTrigger_builder{Id: tileboxv1.NewUUID(uuid.Nil), Schedule: "CRON_TZ=Europe/Vienna 30 9 * * 6"}.Build(),
					})
				} else {
					input.StorageEventTriggers = []*StorageEventTrigger{
						{ID: retainedTriggerID, StorageLocation: &storage.Location{Slug: locationSlug, Name: "Read-only location name"}, GlobPattern: "scenes/**/*.tif"},
						{StorageLocation: &storage.Location{Slug: secondLocationSlug}, GlobPattern: "metadata/*.json"},
					}
					request.SetStorageEventTriggers([]*workflowsv1.StorageEventTrigger{
						workflowsv1.StorageEventTrigger_builder{
							Id: tileboxv1.NewUUID(retainedTriggerID), StorageLocation: workflowsv1.StorageLocation_builder{Slug: locationSlug}.Build(), GlobPattern: "scenes/**/*.tif",
						}.Build(),
						workflowsv1.StorageEventTrigger_builder{
							Id: tileboxv1.NewUUID(uuid.Nil), StorageLocation: workflowsv1.StorageLocation_builder{Slug: secondLocationSlug}.Build(), GlobPattern: "metadata/*.json",
						}.Build(),
					})
				}
				response := proto.CloneOf(request)
				response.SetId(tileboxv1.NewUUID(automationID))
				response.SetName("Server response")
				var fail atomic.Bool
				c := newAutomationTestClient(t, method, automationRPCService{write: func(_ context.Context, got *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
					assert.True(t, proto.Equal(request, got), "request: %v", got)
					if fail.Load() {
						return nil, connect.NewError(connect.CodeInvalidArgument, "invalid automation")
					}
					return response, nil
				}})
				write := c.Create
				if method == "UpdateAutomation" {
					write = c.Update
				}
				result, err := write(t.Context(), input)
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, automationID, result.ID)
				assert.Equal(t, "Server response", result.Name)
				assert.Equal(t, input.Disabled, result.Disabled)
				assert.Equal(t, input.Prototype, result.Prototype)
				assert.Equal(t, input.CronTriggers, result.CronTriggers)
				if kind == "storage" {
					require.Len(t, result.StorageEventTriggers, 2)
					assert.Equal(t, retainedTriggerID, result.StorageEventTriggers[0].ID)
					assert.Equal(t, &storage.Location{Slug: locationSlug}, result.StorageEventTriggers[0].StorageLocation)
					assert.Equal(t, "scenes/**/*.tif", result.StorageEventTriggers[0].GlobPattern)
					assert.Equal(t, &storage.Location{Slug: secondLocationSlug}, result.StorageEventTriggers[1].StorageLocation)
					assert.Equal(t, "metadata/*.json", result.StorageEventTriggers[1].GlobPattern)
				} else {
					assert.Empty(t, result.StorageEventTriggers)
				}
				assert.Equal(t, id, input.ID)
				assert.Equal(t, "Process arrivals", input.Name)
				fail.Store(true)
				result, err = write(t.Context(), input)
				require.Error(t, err)
				assert.Nil(t, result)
				assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			})
		}
	}
}

func TestAutomationClientWorkflowScopeReadAndUpdate(t *testing.T) {
	workflowID := uuid.New()
	definition := workflowsv1.AutomationPrototype_builder{
		Id: tileboxv1.NewUUID(uuid.New()), Name: "Scoped automation",
		Prototype: workflowsv1.SingleTaskSubmission_builder{
			Identifier: workflowsv1.TaskIdentifier_builder{Name: "Process", Version: "v1.0", WorkflowId: tileboxv1.NewUUID(workflowID)}.Build(),
		}.Build(),
	}.Build()
	server := connect.NewServer()
	var writes []*workflowsv1.AutomationPrototype
	workflowsv1connect.RegisterAutomationServiceHandler(server, automationRPCService{
		get: func(context.Context, *tileboxv1.ID) (*workflowsv1.AutomationPrototype, error) {
			return definition, nil
		},
		list: func(context.Context, *emptypb.Empty) (*workflowsv1.Automations, error) {
			return workflowsv1.Automations_builder{Automations: []*workflowsv1.AutomationPrototype{definition}}.Build(), nil
		},
		write: func(_ context.Context, request *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
			writes = append(writes, proto.CloneOf(request))
			return request, nil
		},
	})
	c := NewClient(client.New(client.WithTransport(connectinprocess.New(server)))).Automations
	automation, err := c.Get(t.Context(), definition.GetId().AsUUID())
	require.NoError(t, err)
	assert.Equal(t, &workflowID, automation.Prototype.WorkflowID)
	listed, err := c.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, &workflowID, listed[0].Prototype.WorkflowID)

	automation.Name = "Renamed"
	automation.Prototype.Identifier = NewTaskIdentifier("OtherTask", "v2.3")
	_, err = c.Update(t.Context(), automation)
	require.NoError(t, err)
	assert.Equal(t, workflowID, writes[0].GetPrototype().GetIdentifier().GetWorkflowId().AsUUID())

	automation.Prototype.WorkflowID = nil
	cleared, err := c.Update(t.Context(), automation)
	require.NoError(t, err)
	assert.False(t, writes[1].GetPrototype().GetIdentifier().HasWorkflowId())
	assert.Nil(t, cleared.Prototype.WorkflowID)

	automation.Prototype.WorkflowID = new(uuid.Nil)
	_, err = c.Update(t.Context(), automation)
	require.NoError(t, err)
	identifier := writes[2].GetPrototype().GetIdentifier()
	assert.True(t, identifier.HasWorkflowId(), "leave explicit zero present for server validation")
	assert.Equal(t, uuid.Nil[:], identifier.GetWorkflowId().GetUuid())
}

func TestAutomationClientDelete(t *testing.T) {
	id := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1546")
	for _, cancelJobs := range []bool{false, true} {
		var fail atomic.Bool
		c := newAutomationTestClient(t, "DeleteAutomation", automationRPCService{deleteAutomation: func(_ context.Context, request *workflowsv1.DeleteAutomationRequest) (*emptypb.Empty, error) {
			assert.Equal(t, id, request.GetAutomationId().AsUUID())
			assert.Equal(t, cancelJobs, request.GetCancelJobs())
			if fail.Load() {
				return nil, connect.NewError(connect.CodeNotFound, "missing automation")
			}
			return &emptypb.Empty{}, nil
		}})
		require.NoError(t, c.Delete(t.Context(), id, cancelJobs))
		fail.Store(true)
		err := c.Delete(t.Context(), id, cancelJobs)
		require.Error(t, err)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
}

type automationRPCService struct {
	workflowsv1connect.UnimplementedAutomationServiceHandler

	write            func(context.Context, *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error)
	deleteAutomation func(context.Context, *workflowsv1.DeleteAutomationRequest) (*emptypb.Empty, error)
	get              func(context.Context, *tileboxv1.ID) (*workflowsv1.AutomationPrototype, error)
	list             func(context.Context, *emptypb.Empty) (*workflowsv1.Automations, error)
}

func (s automationRPCService) GetAutomation(ctx context.Context, request *tileboxv1.ID) (*workflowsv1.AutomationPrototype, error) {
	return s.get(ctx, request)
}

func (s automationRPCService) ListAutomations(ctx context.Context, request *emptypb.Empty) (*workflowsv1.Automations, error) {
	return s.list(ctx, request)
}

func (s automationRPCService) CreateAutomation(ctx context.Context, request *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
	return s.write(ctx, request)
}

func (s automationRPCService) UpdateAutomation(ctx context.Context, request *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
	return s.write(ctx, request)
}

func (s automationRPCService) DeleteAutomation(ctx context.Context, request *workflowsv1.DeleteAutomationRequest) (*emptypb.Empty, error) {
	return s.deleteAutomation(ctx, request)
}

func newAutomationTestClient(t *testing.T, method string, service automationRPCService) AutomationClient {
	t.Helper()
	rpcServer := connect.NewServer()
	workflowsv1connect.RegisterAutomationServiceHandler(rpcServer, service)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcServer)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/workflows.v1.AutomationService/"+method, r.URL.Path)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return NewClient(client.New(client.WithURL(server.URL), client.WithHTTPClient(server.Client()), client.WithAPIKey("test-key")), WithDisableTracing()).Automations
}

type (
	automationTestHookKey struct{}

	testStorageSceneTask struct {
		automation.StorageEventTask

		DatasetSlug string `json:"dataset_slug"`
		HeadBytes   int    `json:"head_bytes"`
	}

	testCronCatalogTask struct {
		automation.CronTask

		DatasetSlug string `json:"dataset_slug"`
	}

	testProtoStorageTask struct {
		automation.StorageEventTask
		examplesv1.SpawnWorkflowTreeTask
	}

	testLegacyAutomationTask struct {
		workflowsv1.Automation
	}

	testDoubleEmbedTask struct {
		automation.StorageEventTask
		automation.CronTask
	}

	testPointerEmbedStorageTask struct {
		*automation.StorageEventTask
	}

	testIndirectPointerStorageTask struct {
		*testStorageSceneTask
	}

	testCyclicBase struct {
		*testCyclicBase
	}

	testCyclicStorageTask struct {
		*testCyclicBase
		automation.StorageEventTask
	}

	testPointerProtoTask struct {
		automation.StorageEventTask
		*examplesv1.SpawnWorkflowTreeTask
	}

	testInvalidIDStorageTask struct {
		automation.StorageEventTask
	}

	unexportedStorageAlias = automation.StorageEventTask

	testUnexportedAliasStorageTask struct {
		unexportedStorageAlias

		Tag string `json:"tag"`
	}

	testShadowedStorageTask struct {
		testStorageSceneTask
		automation.StorageEventTask
	}

	testCronBaseA struct {
		automation.CronTask
	}

	testCronBaseB struct {
		automation.CronTask
	}

	testAmbiguousCronTask struct {
		testCronBaseA
		testCronBaseB
	}

	testInterfaceEmbedStorageTask struct {
		automation.StorageEvent
	}

	testInterfaceEmbedCronTask struct {
		automation.Cron
	}

	automationWorkflowRPCService struct {
		workflowsv1connect.UnimplementedWorkflowsServiceHandler

		getWorkflow func(context.Context, *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error)
	}

	automationStorageRPCService struct {
		workflowsv1connect.UnimplementedStorageLocationServiceHandler

		getStorageLocation func(context.Context, *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error)
	}

	automationJobRPCService struct {
		workflowsv1connect.UnimplementedJobServiceHandler

		submitJob func(context.Context, *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error)
	}
)

func (t *testStorageSceneTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("scene-qa/IngestNewScene", "v1.0")
}

func (t *testStorageSceneTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(automationTestHookKey{}).(func(any) error); ok {
		return hook(t)
	}
	return nil
}

func (t *testCronCatalogTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("scene-qa/DailyCatalogCheck", "v1.0")
}

func (t *testCronCatalogTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(automationTestHookKey{}).(func(any) error); ok {
		return hook(t)
	}
	return nil
}

func (t *testProtoStorageTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("scene-qa/ProtoStorageTask", "v1.0")
}

func (t *testProtoStorageTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(automationTestHookKey{}).(func(any) error); ok {
		return hook(t)
	}
	return nil
}

func (t *testLegacyAutomationTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("scene-qa/LegacyAutomation", "v1.0")
}

func (t *testLegacyAutomationTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(automationTestHookKey{}).(func(any) error); ok {
		return hook(t)
	}
	return nil
}

func (t *testDoubleEmbedTask) Execute(context.Context) error { return nil }

func (t *testPointerEmbedStorageTask) Execute(context.Context) error { return nil }

func (t *testIndirectPointerStorageTask) Execute(context.Context) error { return nil }

func (t *testCyclicStorageTask) Execute(context.Context) error { return nil }

func (t *testPointerProtoTask) Execute(context.Context) error { return nil }

func (t *testInvalidIDStorageTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("bad-version", "not-semver")
}

func (t *testInvalidIDStorageTask) Execute(context.Context) error { return nil }

func (t *testUnexportedAliasStorageTask) Identifier() TaskIdentifier {
	return NewTaskIdentifier("scene-qa/UnexportedAliasStorage", "v1.0")
}

func (t *testUnexportedAliasStorageTask) Execute(ctx context.Context) error {
	if hook, ok := ctx.Value(automationTestHookKey{}).(func(any) error); ok {
		return hook(t)
	}
	return nil
}

func (t *testShadowedStorageTask) Execute(context.Context) error { return nil }

func (t *testAmbiguousCronTask) Execute(context.Context) error { return nil }

func (t *testInterfaceEmbedStorageTask) Execute(context.Context) error { return nil }

func (t *testInterfaceEmbedCronTask) Execute(context.Context) error { return nil }

func (s automationWorkflowRPCService) GetWorkflow(ctx context.Context, req *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
	return s.getWorkflow(ctx, req)
}

func (s automationStorageRPCService) GetStorageLocation(ctx context.Context, req *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return s.getStorageLocation(ctx, req)
}

func (s automationJobRPCService) SubmitJob(ctx context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
	return s.submitJob(ctx, req)
}

func TestAutomationClientCreateCronAndStorageEvent(t *testing.T) {
	workflowID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1550")
	createdID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1551")

	var gotWorkflowRef string
	var gotRequests []*workflowsv1.AutomationPrototype
	server := connect.NewServer()
	workflowsv1connect.RegisterWorkflowsServiceHandler(server, automationWorkflowRPCService{
		getWorkflow: func(_ context.Context, req *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
			gotWorkflowRef = req.GetWorkflowReference()
			return workflowsv1.Workflow_builder{
				Id:        tileboxv1.NewUUID(workflowID),
				Reference: req.GetWorkflowReference(),
			}.Build(), nil
		},
	})
	workflowsv1connect.RegisterAutomationServiceHandler(server, automationRPCService{
		write: func(_ context.Context, req *workflowsv1.AutomationPrototype) (*workflowsv1.AutomationPrototype, error) {
			gotRequests = append(gotRequests, proto.CloneOf(req))
			resp := proto.CloneOf(req)
			resp.SetId(tileboxv1.NewUUID(createdID))
			return resp, nil
		},
	})
	wfClient := NewClient(client.New(client.WithTransport(connectinprocess.New(server))), WithDisableTracing())

	t.Run("CreateCron serializes JSON task and resolves workflow reference", func(t *testing.T) {
		cronAuto, err := wfClient.Automations.CreateCron(t.Context(),
			"daily-catalog-check",
			&testCronCatalogTask{DatasetSlug: "acme.sentinel2"},
			[]string{"0 2 * * *", "CRON_TZ=Europe/Vienna 0 9 * * 1-5"},
			automation.WithClusterSlug("prod-cluster"),
			automation.WithWorkflow("scene-qa"),
			automation.WithMaxRetries(3),
			automation.WithDisplay("Daily catalog check"),
			automation.WithDisabled(),
		)
		require.NoError(t, err)
		assert.Equal(t, createdID, cronAuto.ID)
		assert.Equal(t, "scene-qa", gotWorkflowRef)
		require.Len(t, gotRequests, 1)

		req := gotRequests[0]
		assert.Equal(t, "daily-catalog-check", req.GetName())
		assert.True(t, req.GetDisabled())
		assert.Equal(t, "prod-cluster", req.GetPrototype().GetClusterSlug())
		assert.Equal(t, "scene-qa/DailyCatalogCheck", req.GetPrototype().GetIdentifier().GetName())
		assert.Equal(t, "v1.0", req.GetPrototype().GetIdentifier().GetVersion())
		assert.Equal(t, workflowID, req.GetPrototype().GetIdentifier().GetWorkflowId().AsUUID())
		assert.Equal(t, "Daily catalog check", req.GetPrototype().GetDisplay())
		assert.Equal(t, int64(3), req.GetPrototype().GetMaxRetries())
		assert.JSONEq(t, `{"dataset_slug":"acme.sentinel2"}`, string(req.GetPrototype().GetInput()))
		require.Len(t, req.GetCronTriggers(), 2)
		assert.Equal(t, "0 2 * * *", req.GetCronTriggers()[0].GetSchedule())
		assert.Equal(t, "CRON_TZ=Europe/Vienna 0 9 * * 1-5", req.GetCronTriggers()[1].GetSchedule())
		assert.Empty(t, req.GetStorageEventTriggers())
	})

	t.Run("CreateStorageEvent serializes protobuf task with default display", func(t *testing.T) {
		protoTask := &testProtoStorageTask{
			SpawnWorkflowTreeTask: *examplesv1.SpawnWorkflowTreeTask_builder{
				CurrentLevel: new(int64(1)),
				Depth:        new(int64(4)),
				BranchFactor: new(int64(2)),
			}.Build(),
		}
		storageAuto, err := wfClient.Automations.CreateStorageEvent(t.Context(),
			"ingest-incoming-geotiffs",
			protoTask,
			[]automation.StorageTrigger{
				{LocationSlug: "incoming-imagery", GlobPattern: "**.{tif,tiff}"},
				{LocationSlug: "archive-imagery", GlobPattern: "2026/**/*.tif"},
			},
			automation.WithWorkflowID(workflowID),
		)
		require.NoError(t, err)
		assert.Equal(t, createdID, storageAuto.ID)
		require.Len(t, gotRequests, 2)

		req := gotRequests[1]
		assert.Equal(t, "scene-qa/ProtoStorageTask", req.GetPrototype().GetDisplay())
		assert.Equal(t, workflowID, req.GetPrototype().GetIdentifier().GetWorkflowId().AsUUID())
		var decodedArgs examplesv1.SpawnWorkflowTreeTask
		require.NoError(t, proto.Unmarshal(req.GetPrototype().GetInput(), &decodedArgs))
		assert.Equal(t, int64(1), decodedArgs.GetCurrentLevel())
		assert.Equal(t, int64(4), decodedArgs.GetDepth())
		assert.Equal(t, int64(2), decodedArgs.GetBranchFactor())
		require.Len(t, req.GetStorageEventTriggers(), 2)
		assert.Equal(t, "incoming-imagery", req.GetStorageEventTriggers()[0].GetStorageLocation().GetSlug())
		assert.Equal(t, "**.{tif,tiff}", req.GetStorageEventTriggers()[0].GetGlobPattern())
		assert.Equal(t, "archive-imagery", req.GetStorageEventTriggers()[1].GetStorageLocation().GetSlug())
		assert.Equal(t, "2026/**/*.tif", req.GetStorageEventTriggers()[1].GetGlobPattern())
	})

	t.Run("validation errors fail before RPC", func(t *testing.T) {
		var nilCron *testCronCatalogTask
		tests := []struct {
			name    string
			call    func() error
			wantErr string
		}{
			{"empty cron schedules", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, nil)
				return err
			}, "at least one cron schedule"},
			{"blank cron schedule", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, []string{"  "})
				return err
			}, "cron schedule must not be empty"},
			{"blank name", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "  ", &testCronCatalogTask{}, []string{"@daily"})
				return err
			}, "automation name is required"},
			{"typed nil task", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", nilCron, []string{"@daily"})
				return err
			}, "automation task is required"},
			{"double embed", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testDoubleEmbedTask{}, []string{"@daily"})
				return err
			}, "both"},
			{"duplicate storage embed", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testShadowedStorageTask{}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: "**"}})
				return err
			}, "more than once"},
			{"interface embed cron", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testInterfaceEmbedCronTask{}, []string{"@daily"})
				return err
			}, "by value, not interface"},
			{"interface embed storage", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testInterfaceEmbedStorageTask{}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: "**"}})
				return err
			}, "by value, not interface"},
			{"bare CronTask struct", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &automation.CronTask{}, []string{"@daily"})
				return err
			}, "requires a task embedding automation.CronTask"},
			{"bare StorageEventTask struct", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &automation.StorageEventTask{}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: "**"}})
				return err
			}, "requires a task embedding automation.StorageEventTask"},
			{"negative retries", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, []string{"@daily"}, automation.WithMaxRetries(-1))
				return err
			}, "non-negative"},
			{"conflicting workflow options", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, []string{"@daily"}, automation.WithWorkflow("a"), automation.WithWorkflowID(workflowID))
				return err
			}, "cannot specify both"},
			{"zero workflow ID", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, []string{"@daily"}, automation.WithWorkflowID(uuid.Nil))
				return err
			}, "nonzero"},
			{"blank workflow ref", func() error {
				_, err := wfClient.Automations.CreateCron(t.Context(), "x", &testCronCatalogTask{}, []string{"@daily"}, automation.WithWorkflow("  "))
				return err
			}, "workflow reference is required"},
			{"empty storage triggers", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testStorageSceneTask{}, nil)
				return err
			}, "at least one storage event trigger"},
			{"empty location slug", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testStorageSceneTask{}, []automation.StorageTrigger{{LocationSlug: "", GlobPattern: "**"}})
				return err
			}, "location slug is required"},
			{"invalid location slug", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testStorageSceneTask{}, []automation.StorageTrigger{{LocationSlug: "bad_slug/..", GlobPattern: "**"}})
				return err
			}, "invalid storage trigger location slug"},
			{"blank glob pattern", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testStorageSceneTask{}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: " "}})
				return err
			}, "glob pattern is required"},
			{"pointer embedded storage task", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testPointerEmbedStorageTask{StorageEventTask: &automation.StorageEventTask{}}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: "**"}})
				return err
			}, "by value, not pointer"},
			{"indirect pointer embedded storage task", func() error {
				_, err := wfClient.Automations.CreateStorageEvent(t.Context(), "x", &testIndirectPointerStorageTask{testStorageSceneTask: &testStorageSceneTask{}}, []automation.StorageTrigger{{LocationSlug: "bucket", GlobPattern: "**"}})
				return err
			}, "by value, not pointer"},
		}

		beforeCalls := len(gotRequests)
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.ErrorContains(t, tt.call(), tt.wantErr)
			})
		}
		assert.Len(t, gotRequests, beforeCalls, "validation errors must not send RPCs")
	})
}

func TestAutomationTasksEndToEnd(t *testing.T) {
	locID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1560")
	workflowID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1561")
	var storageLookups atomic.Int32
	var submittedReqs []*workflowsv1.SubmitJobRequest

	server := connect.NewServer()
	workflowsv1connect.RegisterStorageLocationServiceHandler(server, automationStorageRPCService{
		getStorageLocation: func(_ context.Context, req *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
			storageLookups.Add(1)
			assert.Equal(t, "incoming-imagery", req.GetSlug())
			return workflowsv1.StorageLocation_builder{
				Id:   tileboxv1.NewUUID(locID),
				Slug: req.GetSlug(),
			}.Build(), nil
		},
	})
	workflowsv1connect.RegisterWorkflowsServiceHandler(server, automationWorkflowRPCService{
		getWorkflow: func(_ context.Context, req *workflowsv1.GetWorkflowRequest) (*workflowsv1.Workflow, error) {
			return workflowsv1.Workflow_builder{
				Id:        tileboxv1.NewUUID(workflowID),
				Reference: req.GetWorkflowReference(),
			}.Build(), nil
		},
	})
	workflowsv1connect.RegisterJobServiceHandler(server, automationJobRPCService{
		submitJob: func(_ context.Context, req *workflowsv1.SubmitJobRequest) (*workflowsv1.Job, error) {
			submittedReqs = append(submittedReqs, proto.CloneOf(req))
			return workflowsv1.Job_builder{
				Id:   tileboxv1.NewUUID(uuid.New()),
				Name: req.GetJobName(),
			}.Build(), nil
		},
	})
	wfClient := NewClient(client.New(client.WithTransport(connectinprocess.New(server))), WithDisableTracing())

	tracer := noop.NewTracerProvider().Tracer("test")
	taskRunner, err := newTaskRunner(t.Context(), mockTaskService{}, &clusterClient{service: &mockClusterService{}}, tracer)
	require.NoError(t, err)
	defer func() { require.NoError(t, taskRunner.Close()) }()
	require.NoError(t, taskRunner.RegisterTasks(
		&testStorageSceneTask{},
		&testProtoStorageTask{},
		&testCronCatalogTask{},
		&testLegacyAutomationTask{},
		&testUnexportedAliasStorageTask{},
	))

	triggerTime := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)
	nonUTCTime := time.Date(2026, 9, 1, 11, 0, 0, 0, time.FixedZone("CEST", 2*3600))
	sceneTask := &testStorageSceneTask{DatasetSlug: "s2", HeadBytes: 64}
	aliasTask := &testUnexportedAliasStorageTask{Tag: "alias-ok"}
	protoStorageTask := &testProtoStorageTask{
		SpawnWorkflowTreeTask: *examplesv1.SpawnWorkflowTreeTask_builder{
			CurrentLevel: new(int64(2)),
			Depth:        new(int64(5)),
			BranchFactor: new(int64(3)),
		}.Build(),
	}
	cronTask := &testCronCatalogTask{DatasetSlug: "landsat"}

	t.Run("register guards", func(t *testing.T) {
		require.ErrorContains(t, taskRunner.RegisterTasks(&testDoubleEmbedTask{}), "both")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testShadowedStorageTask{}), "more than once")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testAmbiguousCronTask{}), "more than once")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testPointerEmbedStorageTask{}), "by value, not pointer")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testIndirectPointerStorageTask{}), "by value, not pointer")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testInterfaceEmbedStorageTask{}), "by value, not interface")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testInterfaceEmbedCronTask{}), "by value, not interface")
		require.ErrorContains(t, taskRunner.RegisterTasks(&testPointerProtoTask{}), "by value, not pointer")
		require.ErrorContains(t, taskRunner.RegisterTasks(nil), "nil task")

		// Self-referential non-automation embedded pointer does not recurse infinitely.
		base := &testCyclicBase{}
		base.testCyclicBase = base
		cyclic := &testCyclicStorageTask{testCyclicBase: base}
		assert.Same(t, base, cyclic.testCyclicBase.testCyclicBase)
		require.NoError(t, taskRunner.RegisterTasks(cyclic))
	})

	t.Run("batch Once submit and ExecuteTask round-trip for JSON and protobuf tasks", func(t *testing.T) {
		beforeLookups := storageLookups.Load()
		beforeNow := time.Now().UTC().Add(-time.Second)

		ptrCron := automation.OnceCron(cronTask, nonUTCTime)
		_, submitErr := wfClient.Jobs.Submit(t.Context(), "manual-automation-batch", []Task{
			automation.OnceStorageEvent(sceneTask, "tbx://incoming-imagery/incoming/scene-01.tif"),
			automation.OnceStorageEvent(sceneTask, "tbx://incoming-imagery/incoming/scene%2002.tif"),
			automation.OnceStorageEvent(protoStorageTask, "tbx://incoming-imagery/proto/tile.bin"),
			automation.OnceStorageEvent(aliasTask, "tbx://incoming-imagery/alias/scene.tif"),
			&ptrCron,
			automation.OnceCron(cronTask, time.Time{}), // zero time defaults to UTC now
		}, job.WithWorkflow("scene-qa"))
		require.NoError(t, submitErr)
		afterNow := time.Now().UTC().Add(time.Second)
		assert.Equal(t, beforeLookups+1, storageLookups.Load(), "unique slug must be resolved once per batch")
		require.Len(t, submittedReqs, 1)

		submissions := submittedReqs[0].GetTasks()
		var observed []any
		execCtx := context.WithValue(t.Context(), automationTestHookKey{}, func(task any) error {
			observed = append(observed, task)
			return nil
		})
		for _, group := range submissions.GetTaskGroups() {
			for i, rawInput := range group.GetInputs() {
				idProto := submissions.GetIdentifierLookup()[group.GetIdentifierPointers()[i]]
				assert.Equal(t, workflowID, idProto.GetWorkflowId().AsUUID())
				resp, execErr := taskRunner.ExecuteTask(execCtx, workflowsv1.Task_builder{
					Id:         tileboxv1.NewUUID(uuid.New()),
					Identifier: idProto,
					Input:      rawInput,
					Job:        workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
				}.Build())
				require.NoError(t, execErr)
				require.NotNil(t, resp.GetComputedTask(), "failed task: %v", resp.GetFailedTask())
			}
		}
		require.Len(t, observed, 6)

		s0 := observed[0].(*testStorageSceneTask)
		assert.Equal(t, "s2", s0.DatasetSlug)
		assert.Equal(t, 64, s0.HeadBytes)
		assert.Equal(t, automation.TriggeredStorageEvent{
			StorageLocationID: locID,
			Type:              automation.StorageEventCreated,
			ObjectKey:         "incoming/scene-01.tif",
		}, s0.Trigger)

		assert.Equal(t, "incoming/scene 02.tif", observed[1].(*testStorageSceneTask).Trigger.ObjectKey)

		p2 := observed[2].(*testProtoStorageTask)
		assert.Equal(t, int64(2), p2.GetCurrentLevel())
		assert.Equal(t, int64(5), p2.GetDepth())
		assert.Equal(t, int64(3), p2.GetBranchFactor())
		assert.Equal(t, "proto/tile.bin", p2.Trigger.ObjectKey)
		assert.Equal(t, locID, p2.Trigger.StorageLocationID)

		a3 := observed[3].(*testUnexportedAliasStorageTask)
		assert.Equal(t, "alias-ok", a3.Tag)
		assert.Equal(t, "alias/scene.tif", a3.Trigger.ObjectKey)
		assert.Equal(t, locID, a3.Trigger.StorageLocationID)

		c4 := observed[4].(*testCronCatalogTask)
		assert.Equal(t, "landsat", c4.DatasetSlug)
		assert.Equal(t, triggerTime, c4.Trigger.Time)
		assert.Equal(t, time.UTC, c4.Trigger.Time.Location())

		c5 := observed[5].(*testCronCatalogTask)
		assert.True(t, !c5.Trigger.Time.Before(beforeNow) && !c5.Trigger.Time.After(afterNow))
	})

	t.Run("empty args, cloud keys, missing cron timestamp, and legacy Automation tasks", func(t *testing.T) {
		marshalStorageEnv := func(id uuid.UUID, key string) []byte {
			ev, mErr := proto.Marshal(workflowsv1.TriggeredStorageEvent_builder{
				StorageLocationId: tileboxv1.NewUUID(id),
				Type:              workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED,
				ObjectKey:         key,
			}.Build())
			require.NoError(t, mErr)
			env, mErr := proto.Marshal(workflowsv1.Automation_builder{TriggerEvent: ev}.Build())
			require.NoError(t, mErr)
			return env
		}

		for _, key := range []string{"empty-args.tif", "incoming/scene +%20é.tif", "folder/"} {
			var got *testStorageSceneTask
			ctx := context.WithValue(t.Context(), automationTestHookKey{}, func(task any) error {
				got = task.(*testStorageSceneTask)
				return nil
			})
			resp, execErr := taskRunner.ExecuteTask(ctx, workflowsv1.Task_builder{
				Id:         tileboxv1.NewUUID(uuid.New()),
				Identifier: workflowsv1.TaskIdentifier_builder{Name: "scene-qa/IngestNewScene", Version: "v1.0"}.Build(),
				Input:      marshalStorageEnv(locID, key),
				Job:        workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
			}.Build())
			require.NoError(t, execErr)
			require.NotNil(t, resp.GetComputedTask())
			assert.Equal(t, key, got.Trigger.ObjectKey)
		}

		// Missing cron TriggerTime decodes to zero time, not Unix epoch.
		emptyCronEnv, mErr := proto.Marshal(workflowsv1.Automation_builder{}.Build())
		require.NoError(t, mErr)
		var gotCron *testCronCatalogTask
		ctx := context.WithValue(t.Context(), automationTestHookKey{}, func(task any) error {
			gotCron = task.(*testCronCatalogTask)
			return nil
		})
		resp, execErr := taskRunner.ExecuteTask(ctx, workflowsv1.Task_builder{
			Id:         tileboxv1.NewUUID(uuid.New()),
			Identifier: workflowsv1.TaskIdentifier_builder{Name: "scene-qa/DailyCatalogCheck", Version: "v1.0"}.Build(),
			Input:      emptyCronEnv,
			Job:        workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
		}.Build())
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())
		assert.True(t, gotCron.Trigger.Time.IsZero())

		// Legacy tasks embedding workflowsv1.Automation continue working unchanged.
		var gotLegacy *testLegacyAutomationTask
		legacyCtx := context.WithValue(t.Context(), automationTestHookKey{}, func(task any) error {
			gotLegacy = task.(*testLegacyAutomationTask)
			return nil
		})
		resp, execErr = taskRunner.ExecuteTask(legacyCtx, workflowsv1.Task_builder{
			Id:         tileboxv1.NewUUID(uuid.New()),
			Identifier: workflowsv1.TaskIdentifier_builder{Name: "scene-qa/LegacyAutomation", Version: "v1.0"}.Build(),
			Input:      marshalStorageEnv(locID, "legacy.tif"),
			Job:        workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
		}.Build())
		require.NoError(t, execErr)
		require.NotNil(t, resp.GetComputedTask())
		assert.NotEmpty(t, gotLegacy.GetTriggerEvent())
	})

	t.Run("submission guards reject invalid or unwrapped tasks before RPCs", func(t *testing.T) {
		lookupsBefore := storageLookups.Load()
		var nilTriggered *automation.TriggeredTask
		var nilCron *testCronCatalogTask
		var nilStorage *testStorageSceneTask
		validURI := "tbx://incoming-imagery/incoming/scene-01.tif"
		tests := []struct {
			name    string
			tasks   []Task
			wantErr string
		}{
			{"unwrapped storage pointer", []Task{&testStorageSceneTask{DatasetSlug: "s2"}}, "automation.OnceStorageEvent"},
			{"unwrapped cron pointer", []Task{&testCronCatalogTask{DatasetSlug: "landsat"}}, "automation.OnceCron"},
			{"unwrapped cron value", []Task{testCronCatalogTask{DatasetSlug: "landsat"}}, "automation.OnceCron"},
			{"empty TriggeredTask", []Task{automation.TriggeredTask{}}, "triggered task is empty"},
			{"typed-nil TriggeredTask pointer", []Task{nilTriggered}, "cannot submit nil task"},
			{"typed-nil cron task in OnceCron", []Task{automation.OnceCron(nilCron, triggerTime)}, "triggered task is empty"},
			{"typed-nil storage task in OnceStorageEvent", []Task{automation.OnceStorageEvent(nilStorage, validURI)}, "triggered task is empty"},
			{"empty storage URI", []Task{automation.OnceStorageEvent(sceneTask, "")}, "invalid storage event trigger URI"},
			{"both cron time and storage URI", []Task{automation.TriggeredTask{Task: sceneTask, CronTime: &triggerTime, StorageURI: &validURI}}, "cannot specify both"},
			{"mismatched cron trigger on storage task", []Task{automation.TriggeredTask{Task: sceneTask, CronTime: &triggerTime}}, "requires a task embedding automation.CronTask"},
			{"mismatched storage trigger on cron task", []Task{automation.TriggeredTask{Task: cronTask, StorageURI: &validURI}}, "requires a task embedding automation.StorageEventTask"},
			{"non-automation task in TriggeredTask", []Task{automation.TriggeredTask{Task: &struct{ X int }{X: 1}, CronTime: &triggerTime}}, "requires a task embedding automation.CronTask"},
			{"invalid URI", []Task{automation.OnceStorageEvent(sceneTask, "not-a-uri")}, "invalid storage event trigger URI"},
			{"invalid UTF-8 percent encoding", []Task{automation.OnceStorageEvent(sceneTask, "tbx://incoming-imagery/%ff%fe.tif")}, "valid UTF-8"},
			{"mixed valid Once and invalid task", []Task{
				automation.OnceStorageEvent(sceneTask, validURI),
				&testCronCatalogTask{DatasetSlug: "unwrapped"},
			}, "automation.OnceCron"},
			{"invalid inner task identifier", []Task{
				automation.OnceStorageEvent(&testInvalidIDStorageTask{}, validURI),
			}, "invalid task identifier"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, submitErr := wfClient.Jobs.Submit(t.Context(), tt.name, tt.tasks)
				require.ErrorContains(t, submitErr, tt.wantErr)
			})
		}
		assert.Equal(t, lookupsBefore, storageLookups.Load(), "local validation failures must not issue storage RPCs")

		prepared, prepErr := prepareSubmittedTask(automation.OnceStorageEvent(sceneTask, validURI))
		require.NoError(t, prepErr)
		_, finErr := prepared.finalize(nil)
		require.ErrorContains(t, finErr, "storage client is required")
		_, finErr = prepared.finalize(func(string) (uuid.UUID, error) { return uuid.Nil, assert.AnError })
		require.ErrorIs(t, finErr, assert.AnError)
		_, finErr = prepared.finalize(func(string) (uuid.UUID, error) { return uuid.Nil, nil })
		require.ErrorContains(t, finErr, "empty ID")
	})

	t.Run("SubmitSubtasks honors WithStorage and caches slug lookups", func(t *testing.T) {
		lookupsBefore := storageLookups.Load()
		subtaskCtx := taskRunner.withTaskExecutionContext(t.Context(), workflowsv1.Task_builder{
			Id:  tileboxv1.NewUUID(uuid.New()),
			Job: workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
		}.Build())
		_, subErr := SubmitSubtask(subtaskCtx, &testStorageSceneTask{DatasetSlug: "s2"})
		require.ErrorContains(t, subErr, "automation.OnceStorageEvent")
		_, subErr = SubmitSubtask(subtaskCtx, &testCronCatalogTask{DatasetSlug: "landsat"})
		require.ErrorContains(t, subErr, "automation.OnceCron")

		storageOverride := storage.NewClient(client.New(client.WithTransport(connectinprocess.New(server))), storage.WithDisableTracing())
		handles, subErr := SubmitSubtasks(WithStorage(subtaskCtx, storageOverride), []Task{
			automation.OnceStorageEvent(sceneTask, "tbx://incoming-imagery/sub/a.tif"),
			automation.OnceStorageEvent(sceneTask, "tbx://incoming-imagery/sub/b.tif"),
			automation.OnceCron(cronTask, triggerTime),
		})
		require.NoError(t, subErr)
		require.Len(t, handles, 3)
		assert.Equal(t, lookupsBefore+1, storageLookups.Load())
	})

	t.Run("malformed envelopes and hostile inbound storage triggers fail cleanly", func(t *testing.T) {
		marshalBadStorageEnv := func(id *tileboxv1.ID, key string) []byte {
			ev, mErr := proto.Marshal(workflowsv1.TriggeredStorageEvent_builder{
				StorageLocationId: id,
				Type:              workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED,
				ObjectKey:         key,
			}.Build())
			require.NoError(t, mErr)
			env, mErr := proto.Marshal(workflowsv1.Automation_builder{TriggerEvent: ev}.Build())
			require.NoError(t, mErr)
			return env
		}
		badJSONArgs, mErr := proto.Marshal(workflowsv1.Automation_builder{Args: []byte("not-json")}.Build())
		require.NoError(t, mErr)
		badTriggerBytes, mErr := proto.Marshal(workflowsv1.Automation_builder{TriggerEvent: []byte{0xff, 0xff, 0xff}}.Build())
		require.NoError(t, mErr)

		badInputs := []struct {
			name     string
			taskName string
			input    []byte
		}{
			{"corrupt envelope", "scene-qa/IngestNewScene", []byte{0xff, 0xff, 0xff}},
			{"corrupt storage trigger bytes", "scene-qa/IngestNewScene", badTriggerBytes},
			{"corrupt cron trigger bytes", "scene-qa/DailyCatalogCheck", badTriggerBytes},
			{"corrupt JSON args", "scene-qa/IngestNewScene", badJSONArgs},
			{"missing location ID", "scene-qa/IngestNewScene", marshalBadStorageEnv(nil, "scene.tif")},
			{"empty object key", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "")},
			{"leading slash", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "/leading.tif")},
			{"parent traversal", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "a/../b.tif")},
			{"dot segment", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "./a.tif")},
			{"backslash", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), `a\b.tif`)},
			{"newline control char", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "a\nb.tif")},
			{"nul control char", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), "a\x00b.tif")},
			{"oversized key", "scene-qa/IngestNewScene", marshalBadStorageEnv(tileboxv1.NewUUID(locID), strings.Repeat("a", maxInboundObjectKeyBytes+1))},
		}
		for _, tt := range badInputs {
			t.Run(tt.name, func(t *testing.T) {
				failResp, failErr := taskRunner.ExecuteTask(t.Context(), workflowsv1.Task_builder{
					Id:         tileboxv1.NewUUID(uuid.New()),
					Identifier: workflowsv1.TaskIdentifier_builder{Name: tt.taskName, Version: "v1.0"}.Build(),
					Input:      tt.input,
					Job:        workflowsv1.Job_builder{Id: tileboxv1.NewUUID(uuid.New())}.Build(),
				}.Build())
				require.NoError(t, failErr)
				require.NotNil(t, failResp.GetFailedTask())
			})
		}
	})
}
