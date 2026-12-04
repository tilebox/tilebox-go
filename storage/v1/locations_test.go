package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestStorageLocationReferences(t *testing.T) {
	tests := []struct {
		name      string
		reference LocationReference
		wire      *workflowsv1.StorageLocationReference
	}{
		{
			name:      "aws-s3",
			reference: &AWSS3BucketReference{Bucket: "imagery", Region: "eu-west-1"},
			wire: workflowsv1.StorageLocationReference_builder{
				Type:        workflowsv1.StorageType_STORAGE_TYPE_AWS_S3,
				AwsS3Bucket: workflowsv1.AWSS3BucketReference_builder{Bucket: "imagery", Region: "eu-west-1"}.Build(),
			}.Build(),
		},
		{
			name:      "gcs",
			reference: &GCSBucketReference{Bucket: "scenes", ProjectID: "my-project", Location: "EUR4"},
			wire: workflowsv1.StorageLocationReference_builder{
				Type:      workflowsv1.StorageType_STORAGE_TYPE_GCS,
				GcsBucket: workflowsv1.GCSBucketReference_builder{Bucket: "scenes", ProjectId: "my-project", Location: "EUR4"}.Build(),
			}.Build(),
		},
		{
			name: "azure-blob",
			reference: &AzureBlobReference{
				StorageAccountResourceID: "/subscriptions/sub/resourceGroups/group/providers/Microsoft.Storage/storageAccounts/account", Container: "tiles", Region: "westeurope",
			},
			wire: workflowsv1.StorageLocationReference_builder{
				Type: workflowsv1.StorageType_STORAGE_TYPE_AZURE_BLOB,
				AzureBlob: workflowsv1.AzureBlobReference_builder{
					StorageAccountResourceId: "/subscriptions/sub/resourceGroups/group/providers/Microsoft.Storage/storageAccounts/account", Container: "tiles", Region: "westeurope",
				}.Build(),
			}.Build(),
		},
		{
			name:      "local",
			reference: &LocalReference{Path: "/data/incoming"},
			wire: workflowsv1.StorageLocationReference_builder{
				Type:  workflowsv1.StorageType_STORAGE_TYPE_LOCAL,
				Local: workflowsv1.LocalReference_builder{Path: "/data/incoming"}.Build(),
			}.Build(),
		},
		{name: "nil"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, proto.Equal(tt.wire, referenceToProto(tt.reference)))
			assert.Equal(t, tt.reference, protoToStorageLocationReference(tt.wire))
		})
	}
	assert.Nil(t, protoToStorageLocationReference(workflowsv1.StorageLocationReference_builder{Type: workflowsv1.StorageType(99)}.Build()))
	assert.Nil(t, LocationFromProto(nil))
	assert.Nil(t, LocationFromProto(&workflowsv1.StorageLocation{}).Reference)
}

func TestStorageLocationClientRPCs(t *testing.T) {
	const slug = "input-data"
	locationID := uuid.MustParse("019e4f3c-4646-7312-b8fe-2e7fa83c1546")
	reference := workflowsv1.StorageLocationReference_builder{
		Type:        workflowsv1.StorageType_STORAGE_TYPE_AWS_S3,
		AwsS3Bucket: workflowsv1.AWSS3BucketReference_builder{Bucket: "input", Region: "eu-central-1"}.Build(),
	}.Build()
	returnedReference := proto.CloneOf(reference)
	returnedReference.SetDefaultPrefix("imagery/tiles/")
	clearedReference := proto.CloneOf(reference)
	clearedReference.SetDefaultPrefix("")
	wireLocation := workflowsv1.StorageLocation_builder{Id: tileboxv1.NewUUID(locationID), Slug: slug, Name: "Input", Reference: returnedReference}.Build()
	location := &Location{ID: locationID, Slug: slug, Name: "Input", DefaultPrefix: "imagery/tiles/", Reference: &AWSS3BucketReference{Bucket: "input", Region: "eu-central-1"}}
	tests := []struct {
		method   string
		request  proto.Message
		response proto.Message
		call     func(*Client) (any, error)
		want     any
	}{
		{
			method:  "CreateStorageLocation",
			request: workflowsv1.CreateStorageLocationRequest_builder{Name: "Input", Reference: reference}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Create(t.Context(), LocationSpec{Name: "Input", Reference: location.Reference})
			}, want: location,
		},
		{
			method: "CreateStorageLocation", request: workflowsv1.CreateStorageLocationRequest_builder{Name: "Input", Slug: proto.String(slug), Reference: returnedReference}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Create(t.Context(), LocationSpec{Name: "Input", Reference: location.Reference, Slug: new(slug), DefaultPrefix: "imagery/tiles/"})
			}, want: location,
		},
		{
			method: "GetStorageLocation", request: workflowsv1.GetStorageLocationRequest_builder{Id: tileboxv1.NewUUID(locationID)}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) { return c.GetByID(t.Context(), locationID) }, want: location,
		},
		{
			method: "GetStorageLocation", request: workflowsv1.GetStorageLocationRequest_builder{Slug: proto.String(slug)}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) { return c.Get(t.Context(), slug) }, want: location,
		},
		{
			method: "ListStorageLocations", request: &emptypb.Empty{},
			response: workflowsv1.StorageLocations_builder{Locations: []*workflowsv1.StorageLocation{wireLocation}}.Build(),
			call:     func(c *Client) (any, error) { return c.List(t.Context()) }, want: []*Location{location},
		},
		{
			method:  "UpdateStorageLocation",
			request: workflowsv1.UpdateStorageLocationRequest_builder{Slug: slug, Name: new("Input")}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Update(t.Context(), slug, UpdateLocationParams{Name: new("Input")})
			}, want: location,
		},
		{
			method: "UpdateStorageLocation", request: workflowsv1.UpdateStorageLocationRequest_builder{Slug: slug, Reference: reference}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Update(t.Context(), slug, UpdateLocationParams{Reference: location.Reference})
			}, want: location,
		},
		{
			method: "UpdateStorageLocation", request: workflowsv1.UpdateStorageLocationRequest_builder{Slug: slug, Reference: returnedReference}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Update(t.Context(), slug, UpdateLocationParams{Reference: location.Reference, DefaultPrefix: new("imagery/tiles/")})
			}, want: location,
		},
		{
			method: "UpdateStorageLocation", request: workflowsv1.UpdateStorageLocationRequest_builder{Slug: slug, Reference: clearedReference}.Build(), response: wireLocation,
			call: func(c *Client) (any, error) {
				return c.Update(t.Context(), slug, UpdateLocationParams{Reference: location.Reference, DefaultPrefix: new("")})
			}, want: location,
		},
		{
			method: "DeleteStorageLocation", request: workflowsv1.DeleteStorageLocationRequest_builder{Slug: slug}.Build(), response: &emptypb.Empty{},
			call: func(c *Client) (any, error) { return nil, c.Delete(t.Context(), slug) },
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
			result, err := tt.call(c)
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
			fail.Store(true)
			_, err = tt.call(c)
			require.Error(t, err)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
			assert.Contains(t, err.Error(), "failed to ")
		})
	}
}

func TestUpdateDefaultPrefixRequiresReference(t *testing.T) {
	c := &Client{}
	for _, ref := range []LocationReference{nil, (*AWSS3BucketReference)(nil)} {
		_, err := c.Update(t.Context(), "imagery", UpdateLocationParams{DefaultPrefix: new("sub/"), Reference: ref})
		require.ErrorContains(t, err, "updating DefaultPrefix requires a complete Reference")
	}
}

type storageLocationRPCService struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	call func(context.Context, proto.Message) (proto.Message, error)
}

func storageLocationRPCResponse[T proto.Message](s storageLocationRPCService, ctx context.Context, request proto.Message) (T, error) {
	response, err := s.call(ctx, request)
	if err != nil {
		var zero T
		return zero, err
	}
	return response.(T), nil
}

func (s storageLocationRPCService) CreateStorageLocation(ctx context.Context, request *workflowsv1.CreateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageLocation](s, ctx, request)
}

func (s storageLocationRPCService) GetStorageLocation(ctx context.Context, request *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageLocation](s, ctx, request)
}

func (s storageLocationRPCService) ListStorageLocations(ctx context.Context, request *emptypb.Empty) (*workflowsv1.StorageLocations, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageLocations](s, ctx, request)
}

func (s storageLocationRPCService) UpdateStorageLocation(ctx context.Context, request *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageLocation](s, ctx, request)
}

func (s storageLocationRPCService) DeleteStorageLocation(ctx context.Context, request *workflowsv1.DeleteStorageLocationRequest) (*emptypb.Empty, error) {
	return storageLocationRPCResponse[*emptypb.Empty](s, ctx, request)
}
