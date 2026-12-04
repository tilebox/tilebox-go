package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s storageLocationRPCService) TestStorageAccess(ctx context.Context, request *workflowsv1.TestStorageAccessRequest) (*workflowsv1.TestStorageAccessResponse, error) {
	return storageLocationRPCResponse[*workflowsv1.TestStorageAccessResponse](s, ctx, request)
}

func (s storageLocationRPCService) ListStorageObjects(ctx context.Context, request *workflowsv1.ListStorageObjectsRequest) (*workflowsv1.ListStorageObjectsResponse, error) {
	return storageLocationRPCResponse[*workflowsv1.ListStorageObjectsResponse](s, ctx, request)
}

func (s storageLocationRPCService) CreateStorageAccessSession(ctx context.Context, request *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	return storageLocationRPCResponse[*workflowsv1.StorageAccessSession](s, ctx, request)
}

func TestStorageAccessRPCs(t *testing.T) {
	ctx := t.Context()
	id := uuid.New()
	stamp := time.Unix(1710000000, 123).UTC()
	draft := LocationSpec{Name: "Draft", Slug: new("draft"), Reference: &AWSS3BucketReference{Bucket: "bucket", Region: "region"}}
	sessionRequest := workflowsv1.CreateStorageAccessSessionRequest_builder{Slug: new("saved"), Access: workflowsv1.StorageAccessPermission_STORAGE_ACCESS_PERMISSION_READ}.Build()
	bySlug := func(c *Client) (any, error) {
		return c.CreateAccessSession(ctx, "saved", AccessRead)
	}
	cases := []struct {
		name              string
		request, response proto.Message
		call              func(*Client) (any, error)
		want              any
	}{
		{
			"saved", workflowsv1.TestStorageAccessRequest_builder{Slug: new("saved"), ObjectKey: new("key"), VerifyWrite: true}.Build(),
			workflowsv1.TestStorageAccessResponse_builder{Read: new(true), Write: new(true), Delete: new(false)}.Build(),
			func(c *Client) (any, error) {
				return c.TestAccess(ctx, "saved", AccessTestOptions{ObjectKey: new("key"), VerifyWrite: true})
			},
			&AccessTestResult{Read: new(true), Write: new(true), Delete: new(false)},
		},
		{
			"draft", workflowsv1.TestStorageAccessRequest_builder{CreateRequest: workflowsv1.CreateStorageLocationRequest_builder{Name: "Draft", Slug: new("draft"), Reference: referenceToProto(draft.Reference)}.Build()}.Build(),
			workflowsv1.TestStorageAccessResponse_builder{List: new(false)}.Build(),
			func(c *Client) (any, error) {
				return c.TestAccessDraft(ctx, draft, AccessTestOptions{})
			}, &AccessTestResult{List: new(false)},
		},
		{
			"list", workflowsv1.ListStorageObjectsRequest_builder{Slug: "saved", Prefix: "a/", Delimiter: "/", PageSize: 9, PageToken: "token"}.Build(),
			workflowsv1.ListStorageObjectsResponse_builder{CommonPrefixes: []string{"a/b/"}, NextPageToken: "next", Objects: []*workflowsv1.StorageObject{
				workflowsv1.StorageObject_builder{Key: "a/c", Size: 42, LastModified: timestamppb.New(stamp)}.Build(), workflowsv1.StorageObject_builder{Key: "a/d"}.Build(),
			}}.Build(),
			func(c *Client) (any, error) {
				return c.ListObjects(ctx, "saved", ListObjectsOptions{Prefix: "a/", Delimiter: "/", PageSize: 9, PageToken: "token"})
			},
			&ObjectPage{Objects: []Object{{Key: "a/c", Size: 42, LastModified: &stamp}, {Key: "a/d"}}, CommonPrefixes: []string{"a/b/"}, NextPageToken: "next"},
		},
		{
			"s3", sessionRequest, workflowsv1.StorageAccessSession_builder{StorageLocationId: tileboxv1.NewUUID(id), ExpiresAt: timestamppb.New(stamp), S3: workflowsv1.StorageS3Connection_builder{CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_TILEBOX_MANAGED, Endpoint: "endpoint", Bucket: "bucket", Region: "region", ForcePathStyle: true, RequesterPays: true, AccessKeyId: "id", SecretAccessKey: "secret", SessionToken: "token"}.Build()}.Build(), bySlug,
			&AccessSession{StorageLocationID: id, ExpiresAt: &stamp, S3: &StorageS3Connection{CredentialMode: CredentialTileboxManaged, Endpoint: "endpoint", Bucket: "bucket", Region: "region", ForcePathStyle: true, RequesterPays: true, AccessKeyID: "id", SecretAccessKey: "secret", SessionToken: "token"}},
		},
		{"gcs", sessionRequest, workflowsv1.StorageAccessSession_builder{StorageLocationId: tileboxv1.NewUUID(id), Gcs: workflowsv1.StorageGCSConnection_builder{Bucket: "bucket", CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_ANONYMOUS}.Build()}.Build(), bySlug, &AccessSession{StorageLocationID: id, GCS: &StorageGCSConnection{Bucket: "bucket", CredentialMode: CredentialAnonymous}}},
		{"azure", sessionRequest, workflowsv1.StorageAccessSession_builder{StorageLocationId: tileboxv1.NewUUID(id), Azure: workflowsv1.StorageAzureConnection_builder{Endpoint: "endpoint", AccountName: "account", Container: "container", CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_CLIENT_MANAGED}.Build()}.Build(), bySlug, &AccessSession{StorageLocationID: id, Azure: &StorageAzureConnection{Endpoint: "endpoint", AccountName: "account", Container: "container", CredentialMode: CredentialClientManaged}}},
		{
			"local by id", workflowsv1.CreateStorageAccessSessionRequest_builder{Id: tileboxv1.NewUUID(id), Access: workflowsv1.StorageAccessPermission_STORAGE_ACCESS_PERMISSION_READ_WRITE}.Build(), workflowsv1.StorageAccessSession_builder{Local: workflowsv1.StorageLocalConnection_builder{Path: "/local"}.Build()}.Build(),
			func(c *Client) (any, error) {
				return c.CreateAccessSessionByID(ctx, id, AccessReadWrite)
			}, &AccessSession{Local: &StorageLocalConnection{Path: "/local"}},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var fail atomic.Bool
			rpcServer := connect.NewServer()
			workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, storageLocationRPCService{call: func(_ context.Context, request proto.Message) (proto.Message, error) {
				assert.True(t, proto.Equal(tt.request, request), "request mismatch")
				if fail.Load() {
					return nil, connect.NewError(connect.CodeFailedPrecondition, "unavailable")
				}
				return tt.response, nil
			}})
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpcServer)
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			locations := NewClient(client.New(client.WithURL(server.URL), client.WithHTTPClient(server.Client()), client.WithAPIKey("test-key")), WithDisableTracing())
			result, err := tt.call(locations)
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
			fail.Store(true)
			_, err = tt.call(locations)
			require.ErrorContains(t, err, "failed to ")
			assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		})
	}
}
