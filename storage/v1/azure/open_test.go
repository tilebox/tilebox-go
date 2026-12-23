package azure_test

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	_ "github.com/tilebox/tilebox-go/storage/v1/azure"
)

type azureSessionHandler struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	endpoint string
}

func (h *azureSessionHandler) CreateStorageAccessSession(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	return workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(uuid.MustParse("019c0000-0000-7000-8000-000000000002")),
		Azure: workflowsv1.StorageAzureConnection_builder{
			CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_ANONYMOUS,
			AccountName:    "account",
			Container:      "tiles",
			Endpoint:       h.endpoint,
		}.Build(),
	}.Build(), nil
}

func TestOpenBucketWithBlankImport(t *testing.T) {
	var seenPath string
	blobServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(blobServer.Close)

	server := connect.NewServer()
	workflowsv1connect.RegisterStorageLocationServiceHandler(server, &azureSessionHandler{endpoint: blobServer.URL})
	c := storage.NewClient(client.New(client.WithTransport(connectinprocess.New(server))), storage.WithDisableTracing())

	b, err := c.OpenBucket(t.Context(), "public-azure")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })

	require.NoError(t, b.Delete(t.Context(), "scene"))
	assert.Equal(t, "/tiles/scene", seenPath)
}
