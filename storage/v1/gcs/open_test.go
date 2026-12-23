package gcs_test

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	_ "github.com/tilebox/tilebox-go/storage/v1/gcs"
)

type gcsSessionHandler struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler
}

func (*gcsSessionHandler) CreateStorageAccessSession(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	return workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(uuid.MustParse("019c0000-0000-7000-8000-000000000001")),
		Gcs: workflowsv1.StorageGCSConnection_builder{
			CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_ANONYMOUS,
			Bucket:         "public-tiles",
		}.Build(),
	}.Build(), nil
}

func TestOpenBucketWithBlankImport(t *testing.T) {
	server := connect.NewServer()
	workflowsv1connect.RegisterStorageLocationServiceHandler(server, &gcsSessionHandler{})
	c := storage.NewClient(client.New(client.WithTransport(connectinprocess.New(server))), storage.WithDisableTracing())

	b, err := c.OpenBucket(t.Context(), "public-gcs")
	require.NoError(t, err)
	require.NoError(t, b.Close())
}
