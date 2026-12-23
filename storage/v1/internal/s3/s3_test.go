package s3

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
)

func TestS3SignsWithCurrentRoleSession(t *testing.T) {
	conn := driver.S3Connection{CredentialMode: driver.CredentialTileboxManaged, Endpoint: "https://s3.example.test", Region: "us-west-2", Bucket: "images", ForcePathStyle: true}
	var current driver.Session
	b, err := openS3(t.Context(), conn, func(context.Context) (*driver.Session, error) { return &current, nil })
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	for _, id := range []string{"first", "renewed"} {
		expires := time.Now().Add(time.Hour)
		conn.AccessKeyID, conn.SecretAccessKey, conn.SessionToken = id, "local-test-secret", id+"-token"
		current = driver.Session{S3: &conn, ExpiresAt: &expires}
		signed, err := b.SignedURL(t.Context(), "tile.tif", nil)
		require.NoError(t, err)
		u, err := url.Parse(signed)
		require.NoError(t, err)
		assert.Equal(t, "s3.example.test", u.Host)
		assert.Equal(t, "/images/tile.tif", u.Path)
		assert.Contains(t, u.Query().Get("X-Amz-Credential"), id+"/")
		assert.Contains(t, u.Query().Get("X-Amz-Credential"), "/us-west-2/s3/aws4_request")
		assert.Equal(t, id+"-token", u.Query().Get("X-Amz-Security-Token"))
		assert.NotEmpty(t, u.Query().Get("X-Amz-Signature"))
	}
}

func TestS3ClientManagedPreservesAWSCABundle(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Contains(t, req.Header.Get("Authorization"), "Credential=env-key/")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	t.Setenv("AWS_CA_BUNDLE", caPath)
	t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	b, err := openS3(t.Context(), driver.S3Connection{
		CredentialMode: driver.CredentialClientManaged, Endpoint: server.URL, Region: "us-east-1", Bucket: "images", ForcePathStyle: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "tile.tif"))
}
