package bucket

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storage "github.com/tilebox/tilebox-go/storage/v1"
)

func TestS3SignsWithCurrentRoleSession(t *testing.T) {
	conn := storage.StorageS3Connection{CredentialMode: storage.CredentialTileboxManaged, Endpoint: "https://s3.example.test", Region: "us-west-2", Bucket: "images", ForcePathStyle: true}
	var current storage.AccessSession
	b, err := openS3(t.Context(), conn, func(context.Context) (*storage.AccessSession, error) { return &current, nil })
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	for _, id := range []string{"first", "renewed"} {
		expires := time.Now().Add(time.Hour)
		conn.AccessKeyID, conn.SecretAccessKey, conn.SessionToken = id, "local-test-secret", id+"-token"
		current = storage.AccessSession{S3: &conn, ExpiresAt: &expires}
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
	conn := storage.StorageGCSConnection{CredentialMode: storage.CredentialTileboxManaged, Bucket: "images"}
	b, err := openGCSWithTransport(t.Context(), conn, func(context.Context) (*storage.AccessSession, error) { return &storage.AccessSession{GCS: &conn}, nil }, base)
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
	b, err := openGCSWithTransport(t.Context(), storage.StorageGCSConnection{CredentialMode: storage.CredentialAnonymous, Bucket: "public"}, nil, base)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "image"))
}

func TestAzureAuthorizesRequestsWithCurrentSAS(t *testing.T) {
	requests := make(chan *http.Request, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req
		w.Header().Set("X-Ms-Copy-Status", "success")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	conn := storage.StorageAzureConnection{CredentialMode: storage.CredentialTileboxManaged, Endpoint: server.URL, AccountName: "account", Container: "tiles"}
	b, err := openAzure(t.Context(), conn, func(context.Context) (*storage.AccessSession, error) {
		return &storage.AccessSession{Azure: &conn}, nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	for _, sig := range []string{"first", "renewed"} {
		conn.SASToken = "sp=rwd&sig=" + sig
		require.NoError(t, b.Delete(t.Context(), "image"))
		req := <-requests
		assert.Equal(t, "/tiles/image", req.URL.Path)
		assert.Equal(t, sig, req.URL.Query().Get("sig"))
	}
	require.NoError(t, b.Copy(t.Context(), "image2", "image", nil))
	req := <-requests
	assert.Equal(t, "renewed", req.URL.Query().Get("sig"))
	source, err := url.Parse(req.Header.Get("X-Ms-Copy-Source"))
	require.NoError(t, err)
	assert.Equal(t, "/tiles/image", source.Path)
	assert.Equal(t, "renewed", source.Query().Get("sig"))
}

func TestAzureErrorDoesNotExposeSAS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Ms-Error-Code", "AuthenticationFailed")
		w.Header().Set("X-Debug-Url", req.RequestURI)
		w.Header().Set("X-Debug-Lower", strings.ToLower(req.RequestURI))
		http.Error(w, req.RequestURI, http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	conn := storage.StorageAzureConnection{CredentialMode: storage.CredentialTileboxManaged, Endpoint: server.URL, Container: "tiles", SASToken: "sp=d&sig=" + url.QueryEscape(t.Name()+"+signature")}
	b, err := openAzure(t.Context(), conn, func(context.Context) (*storage.AccessSession, error) {
		return &storage.AccessSession{Azure: &conn}, nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	err = b.Delete(t.Context(), "image")
	var responseError *azcore.ResponseError
	require.ErrorAs(t, err, &responseError)
	assert.Equal(t, "AuthenticationFailed", responseError.ErrorCode)
	assert.NotContains(t, err.Error(), "signature")
	assert.Empty(t, responseError.RawResponse.Request.URL.Query().Get("sig"))
	assert.Empty(t, responseError.RawResponse.Header.Get("X-Debug-Url"))
	assert.Empty(t, responseError.RawResponse.Header.Get("X-Debug-Lower"))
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
	b, err := openS3(t.Context(), storage.StorageS3Connection{
		CredentialMode: storage.CredentialClientManaged, Endpoint: server.URL, Region: "us-east-1", Bucket: "images", ForcePathStyle: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "tile.tif"))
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
	b, err := openGCSWithTransport(t.Context(), storage.StorageGCSConnection{CredentialMode: storage.CredentialClientManaged, Bucket: "images"}, nil, base)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	require.NoError(t, b.Delete(t.Context(), "image"))
	assert.Equal(t, "Bearer adc-token", seenAuth)
}

func TestAzureAnonymousAndClientManaged(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	anon, err := openAzure(t.Context(), storage.StorageAzureConnection{
		CredentialMode: storage.CredentialAnonymous, Endpoint: server.URL, AccountName: "account", Container: "tiles",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, anon.Close()) })
	require.NoError(t, anon.Delete(t.Context(), "image"))
	req := <-requests
	assert.Empty(t, req.URL.Query().Get("sig"))
	assert.Empty(t, req.Header.Get("Authorization"))

	managed, err := openAzure(t.Context(), storage.StorageAzureConnection{
		CredentialMode: storage.CredentialClientManaged, Endpoint: server.URL, AccountName: "account", Container: "tiles",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, managed.Close()) })
}

func TestAuthorizeAzureSASRejectsInvalidCopySourceAndEmptySigKeepsErrorCode(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "account.blob.core.windows.net"}
	for _, tc := range []struct {
		name    string
		values  []string
		wantErr string
	}{
		{"multi-value", []string{"https://account.blob.core.windows.net/c/a", "https://account.blob.core.windows.net/c/b"}, "invalid Azure copy source"},
		{"off-origin host", []string{"https://evil.example.test/c/a"}, "unexpected Azure copy source"},
		{"off-origin scheme", []string{"http://account.blob.core.windows.net/c/a"}, "unexpected Azure copy source"},
		{"userinfo", []string{"https://user@account.blob.core.windows.net/c/a"}, "unexpected Azure copy source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://account.blob.core.windows.net/c/dst", http.NoBody)
			require.NoError(t, err)
			req.Header["x-ms-copy-source"] = tc.values
			err = authorizeAzureSAS(req, origin, "sp=rw&sig=secret")
			require.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, req.URL.RawQuery)
		})
	}

	transport := originTransport{
		origin:  origin,
		hideSAS: true,
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			header := make(http.Header)
			header.Set("X-Ms-Error-Code", "BlobNotFound")
			return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: http.NoBody}, nil
		}),
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://account.blob.core.windows.net/c/missing", http.NoBody)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, resp.Body.Close()) })
	assert.Equal(t, "BlobNotFound", resp.Header.Get("X-Ms-Error-Code"))
}

func TestOriginTransportRejectsOffOriginBeforeSigning(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "storage.example.test"}
	transport := originTransport{origin: origin, authorize: func(*http.Request) error { t.Fatal("unexpected signing"); return nil }, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected dispatch")
		return nil, errors.New("unexpected dispatch")
	})}
	for _, dest := range []string{"http://storage.example.test", "https://other.example.test", "https://storage.example.test:444"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, dest, http.NoBody)
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		if resp != nil {
			require.NoError(t, resp.Body.Close())
		}
		require.ErrorContains(t, err, "origin")
	}
}
