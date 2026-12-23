package gcs

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGCSUsesCurrentBearerOnRequests(t *testing.T) {
	// A process-level emulator override must not divert the session's token.
	t.Setenv("STORAGE_EMULATOR_HOST", "http://other.example.test")
	var headers []string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, "storage.googleapis.com", req.URL.Host)
		assert.Equal(t, "/storage/v1/b/images/o/tile", req.URL.Path)
		headers = append(headers, req.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
	})
	conn := driver.GCSConnection{CredentialMode: driver.CredentialTileboxManaged, Bucket: "images"}
	b, err := openGCSWithTransport(t.Context(), conn, func(context.Context) (*driver.Session, error) { return &driver.Session{GCS: &conn}, nil }, base)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	for _, token := range []string{"first", "renewed"} {
		conn.AccessToken = token
		require.NoError(t, b.Delete(t.Context(), "tile"))
	}
	assert.Equal(t, []string{"Bearer first", "Bearer renewed"}, headers)
}

func TestGCSAnonymousDoesNotUseADC(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "missing-credentials.json")
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Empty(t, req.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
	})
	b, err := openGCSWithTransport(t.Context(), driver.GCSConnection{CredentialMode: driver.CredentialAnonymous, Bucket: "public"}, nil, base)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "image"))
}

func TestGCSClientManagedUsesADC(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"adc-token","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokenServer.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	credsJSON, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "test@example.iam.gserviceaccount.com",
		"private_key":  string(keyPEM),
		"token_uri":    tokenServer.URL,
	})
	require.NoError(t, err)
	credsPath := filepath.Join(t.TempDir(), "adc.json")
	require.NoError(t, os.WriteFile(credsPath, credsJSON, 0o600))
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credsPath)

	var seenAuth string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenAuth = req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
	})
	b, err := openGCSWithTransport(t.Context(), driver.GCSConnection{CredentialMode: driver.CredentialClientManaged, Bucket: "images"}, nil, base)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "image"))
	assert.Equal(t, "Bearer adc-token", seenAuth)
}

func TestGCSDriverRegistered(t *testing.T) {
	conn := &driver.GCSConnection{CredentialMode: driver.CredentialAnonymous, Bucket: "public"}
	b, err := driver.Open(t.Context(), driver.ProviderGCS, &driver.Session{GCS: conn}, nil)
	require.NoError(t, err)
	require.NoError(t, b.Close())
}
