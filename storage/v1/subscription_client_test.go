package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/query"
	"github.com/tilebox/tilebox-go/storage/v1/subscription"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStorageSubscriptionClientRPCs(t *testing.T) {
	const slug = "input-data"
	subscriptionID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1547")
	cursorID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1548")
	wireSubscription := workflowsv1.StorageSubscription_builder{
		Id: tileboxv1.NewUUID(subscriptionID), StorageLocationSlug: slug,
		Type: workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AWS_SNS, Endpoint: "https://example.com/notify",
		AwsSns: workflowsv1.AWSSNSStorageSubscription_builder{TopicArn: "arn:aws:sns:eu-central-1:123456789012:objects", MessageFormat: "earthsearch_stac"}.Build(),
	}.Build()
	saved := &StorageSubscription{
		ID: subscriptionID, StorageLocationSlug: slug, Type: StorageSubscriptionTypeAWSSNS, Endpoint: "https://example.com/notify",
		AWSSNS: &AWSSNSStorageSubscription{TopicARN: "arn:aws:sns:eu-central-1:123456789012:objects", MessageFormat: "earthsearch_stac"},
	}
	tests := []struct {
		method   string
		request  proto.Message
		response proto.Message
		call     func(SubscriptionClient) (any, error)
		want     any
	}{
		{
			method: "CreateStorageSubscription",
			request: workflowsv1.CreateStorageSubscriptionRequest_builder{
				StorageLocationSlug: slug, Type: workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AWS_SNS,
				AwsSns: workflowsv1.AWSSNSStorageSubscription_builder{TopicArn: "arn:aws:sns:eu-central-1:123456789012:objects", MessageFormat: "earthsearch_stac"}.Build(),
			}.Build(), response: wireSubscription,
			call: func(c SubscriptionClient) (any, error) {
				return c.Create(t.Context(), slug, saved.AWSSNS)
			}, want: saved,
		},
		{
			method: "GetStorageSubscription", request: tileboxv1.NewUUID(subscriptionID), response: wireSubscription,
			call: func(c SubscriptionClient) (any, error) { return c.Get(t.Context(), subscriptionID) }, want: saved,
		},
		{
			method:   "ListStorageSubscriptions",
			request:  workflowsv1.ListStorageSubscriptionsRequest_builder{StorageLocationSlug: slug}.Build(),
			response: workflowsv1.StorageSubscriptions_builder{Subscriptions: []*workflowsv1.StorageSubscription{wireSubscription}}.Build(),
			call:     func(c SubscriptionClient) (any, error) { return c.List(t.Context(), slug) }, want: []*StorageSubscription{saved},
		},
		{
			method: "DeleteStorageSubscription", request: tileboxv1.NewUUID(subscriptionID), response: &emptypb.Empty{},
			call: func(c SubscriptionClient) (any, error) {
				return nil, c.Delete(t.Context(), subscriptionID)
			},
		},
		{
			method: "NotifyObjectCreated",
			request: workflowsv1.NotifyObjectCreatedRequest_builder{
				StorageSubscriptionId: tileboxv1.NewUUID(subscriptionID), ObjectPath: "incoming/\u96ea %20.tif",
			}.Build(), response: &emptypb.Empty{},
			call: func(c SubscriptionClient) (any, error) {
				return nil, c.NotifyObjectCreated(t.Context(), subscriptionID, "incoming/\u96ea %20.tif", time.Time{})
			},
		},
		{
			method: "NotifyObjectCreated",
			request: workflowsv1.NotifyObjectCreatedRequest_builder{
				StorageSubscriptionId: tileboxv1.NewUUID(subscriptionID), ObjectPath: "with-time.tif",
				EventTime: &timestamppb.Timestamp{Seconds: 1_700_000_123, Nanos: 456789123},
			}.Build(), response: &emptypb.Empty{},
			call: func(c SubscriptionClient) (any, error) {
				return nil, c.NotifyObjectCreated(t.Context(), subscriptionID, "with-time.tif", time.Unix(1_700_000_123, 456789123))
			},
		},
		{
			method: "ListStorageSubscriptionEvents",
			request: workflowsv1.ListStorageSubscriptionEventsRequest_builder{
				StorageLocationSlug: slug, Page: tileboxv1.Pagination_builder{Limit: proto.Int64(7), StartingAfter: tileboxv1.NewUUID(cursorID)}.Build(),
			}.Build(),
			response: workflowsv1.StorageSubscriptionEvents_builder{
				Events: []*workflowsv1.StorageSubscriptionEvent{workflowsv1.StorageSubscriptionEvent_builder{
					Id: tileboxv1.NewUUID(cursorID), StorageSubscriptionId: tileboxv1.NewUUID(subscriptionID), ObjectKey: "a/b.tif", Type: workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED,
				}.Build()},
				NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(subscriptionID)}.Build(),
			}.Build(),
			call: func(c SubscriptionClient) (any, error) {
				return c.ListEventsPage(t.Context(), slug, subscription.WithLimit(7), subscription.WithCursor(query.NewCursor(cursorID)))
			},
			want: &StorageSubscriptionEventPage{
				Events:     []*StorageSubscriptionEvent{{ID: cursorID, StorageSubscriptionID: subscriptionID, ObjectKey: "a/b.tif", Type: StorageEventTypeCreated, TriggeredJobs: []*TriggeredJob{}}},
				NextCursor: query.NewCursor(subscriptionID),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			var fail atomic.Bool
			service := storageLocationRPCService{call: func(ctx context.Context, request proto.Message) (proto.Message, error) {
				info, ok := connect.CallInfoForServerContext(ctx)
				require.True(t, ok)
				assert.Equal(t, "Bearer test-key", info.RequestHeader().Get("Authorization"))
				assert.NotEmpty(t, info.RequestHeader().Get("Tilebox-Client"))
				assert.True(t, proto.Equal(tt.request, request), "request: %v", request)
				if fail.Load() {
					return nil, connect.NewError(connect.CodeNotFound, "missing")
				}
				return tt.response, nil
			}}
			rpcServer := connect.NewServer()
			workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, service)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpcServer)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/workflows.v1.StorageLocationService/"+tt.method, r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				mux.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			c := NewClient(client.New(client.WithURL(server.URL), client.WithHTTPClient(server.Client()), client.WithAPIKey("test-key"),
				client.WithClientMetadata(client.Metadata{Name: "test", Version: "1"})), WithDisableTracing())
			result, err := tt.call(c.Subscriptions)
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
			fail.Store(true)
			_, err = tt.call(c.Subscriptions)
			require.Error(t, err)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
			assert.Contains(t, err.Error(), "failed to ")
		})
	}
}

func (s storageLocationRPCService) CreateStorageSubscription(ctx context.Context, request *workflowsv1.CreateStorageSubscriptionRequest) (*workflowsv1.StorageSubscription, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageSubscription](s, ctx, request)
}

func (s storageLocationRPCService) GetStorageSubscription(ctx context.Context, request *tileboxv1.ID) (*workflowsv1.StorageSubscription, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageSubscription](s, ctx, request)
}

func (s storageLocationRPCService) ListStorageSubscriptions(ctx context.Context, request *workflowsv1.ListStorageSubscriptionsRequest) (*workflowsv1.StorageSubscriptions, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageSubscriptions](s, ctx, request)
}

func (s storageLocationRPCService) DeleteStorageSubscription(ctx context.Context, request *tileboxv1.ID) (*emptypb.Empty, error) {
	return storageLocationRPCResponse[*emptypb.Empty](s, ctx, request)
}

func (s storageLocationRPCService) ListStorageSubscriptionEvents(ctx context.Context, request *workflowsv1.ListStorageSubscriptionEventsRequest) (*workflowsv1.StorageSubscriptionEvents, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageSubscriptionEvents](s, ctx, request)
}

func (s storageLocationRPCService) NotifyObjectCreated(ctx context.Context, request *workflowsv1.NotifyObjectCreatedRequest) (*emptypb.Empty, error) {
	return storageLocationRPCResponse[*emptypb.Empty](s, ctx, request)
}

type storageEventsService struct {
	subscriptionService

	list func(context.Context, string, *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error)
}

func (s storageEventsService) ListStorageSubscriptionEvents(ctx context.Context, slug string, page *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error) {
	return s.list(ctx, slug, page)
}

func TestStorageSubscriptionEventsPagination(t *testing.T) {
	const slug = "input-data"
	startID := uuid.New()
	secondID := uuid.New()
	thirdID := uuid.New()
	for _, limit := range []int64{0, -1, 1, 3, 100, 101} {
		t.Run(strconv.FormatInt(limit, 10), func(t *testing.T) {
			calls := 0
			c := subscriptionClient{service: storageEventsService{list: func(_ context.Context, locationSlug string, page *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error) {
				assert.Equal(t, slug, locationSlug)
				calls++
				if calls == 1 {
					assert.Equal(t, startID, page.GetStartingAfter().AsUUID())
					assert.Equal(t, limit > 0, page.HasLimit())
					if limit > 0 {
						assert.Equal(t, min(limit, 100), page.GetLimit())
					}
					return workflowsv1.StorageSubscriptionEvents_builder{
						Events: []*workflowsv1.StorageSubscriptionEvent{
							workflowsv1.StorageSubscriptionEvent_builder{ObjectKey: "first"}.Build(),
							workflowsv1.StorageSubscriptionEvent_builder{ObjectKey: "second"}.Build(),
						},
						NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(secondID)}.Build(),
					}.Build(), nil
				}
				if calls == 2 {
					assert.Equal(t, secondID, page.GetStartingAfter().AsUUID())
					if limit > 0 {
						assert.Equal(t, limit-2, page.GetLimit())
					}
					// An empty page with a continuation must not terminate iteration.
					return workflowsv1.StorageSubscriptionEvents_builder{NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(thirdID)}.Build()}.Build(), nil
				}
				require.Equal(t, 3, calls)
				assert.Equal(t, thirdID, page.GetStartingAfter().AsUUID())
				return workflowsv1.StorageSubscriptionEvents_builder{Events: []*workflowsv1.StorageSubscriptionEvent{
					workflowsv1.StorageSubscriptionEvent_builder{ObjectKey: "third"}.Build(),
					workflowsv1.StorageSubscriptionEvent_builder{ObjectKey: "fourth"}.Build(),
				}}.Build(), nil
			}}}
			iterator := c.ListEvents(t.Context(), slug, subscription.WithCursor(query.NewCursor(startID)), subscription.WithLimit(limit))
			assert.Zero(t, calls, "iterator must be lazy")
			for range 2 {
				calls = 0
				var keys []string
				for event, err := range iterator {
					require.NoError(t, err)
					keys = append(keys, event.ObjectKey)
				}
				want := []string{"first", "second", "third", "fourth"}
				if limit > 0 && limit < 4 {
					want = want[:limit]
				}
				assert.Equal(t, want, keys)
				if limit == 1 {
					assert.Equal(t, 1, calls)
				} else {
					assert.Equal(t, 3, calls)
				}
			}
		})
	}
}

func TestStorageSubscriptionEventsStopAndError(t *testing.T) {
	calls := 0
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	c := subscriptionClient{service: storageEventsService{list: func(ctx context.Context, _ string, _ *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error) {
		calls++
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return workflowsv1.StorageSubscriptionEvents_builder{
			Events:   []*workflowsv1.StorageSubscriptionEvent{workflowsv1.StorageSubscriptionEvent_builder{ObjectKey: "first"}.Build()},
			NextPage: tileboxv1.Pagination_builder{StartingAfter: tileboxv1.NewUUID(uuid.New())}.Build(),
		}.Build(), nil
	}}}
	for event, err := range c.ListEvents(ctx, "input-data") {
		require.NoError(t, err)
		assert.Equal(t, "first", event.ObjectKey)
		break
	}
	assert.Equal(t, 1, calls)
	calls = 0
	yields := 0
	for event, err := range c.ListEvents(ctx, "input-data") {
		yields++
		if yields == 1 {
			require.NoError(t, err)
			cancel()
		} else {
			require.ErrorIs(t, err, context.Canceled)
			assert.Nil(t, event)
		}
	}
	assert.Equal(t, 2, yields)
	assert.Equal(t, 2, calls)
}

func TestStorageSubscriptionCreateRejectsNilConfig(t *testing.T) {
	c := subscriptionClient{}
	for _, cfg := range []StorageSubscriptionConfig{nil, (*TileboxCLISubscriptionConfig)(nil), (*AWSSNSStorageSubscription)(nil)} {
		_, err := c.Create(t.Context(), "input-data", cfg)
		require.ErrorContains(t, err, "missing storage subscription provider")
	}
}
