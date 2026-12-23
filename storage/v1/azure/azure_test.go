package azure

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAzureAuthorizesRequestsWithCurrentSAS(t *testing.T) {
	requests := make(chan *http.Request, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req
		w.Header().Set("X-Ms-Copy-Status", "success")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	conn := driver.AzureConnection{CredentialMode: driver.CredentialTileboxManaged, Endpoint: server.URL, AccountName: "account", Container: "tiles"}
	b, err := openAzure(t.Context(), conn, func(context.Context) (*driver.Session, error) {
		return &driver.Session{Azure: &conn}, nil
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
	conn := driver.AzureConnection{CredentialMode: driver.CredentialTileboxManaged, Endpoint: server.URL, Container: "tiles", SASToken: "sp=d&sig=" + url.QueryEscape(t.Name()+"+signature")}
	b, err := openAzure(t.Context(), conn, func(context.Context) (*driver.Session, error) {
		return &driver.Session{Azure: &conn}, nil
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

func TestAzureAnonymousAndClientManaged(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	anon, err := openAzure(t.Context(), driver.AzureConnection{
		CredentialMode: driver.CredentialAnonymous, Endpoint: server.URL, AccountName: "account", Container: "tiles",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, anon.Close()) })
	require.NoError(t, anon.Delete(t.Context(), "image"))
	req := <-requests
	assert.Empty(t, req.URL.Query().Get("sig"))
	assert.Empty(t, req.Header.Get("Authorization"))

	managed, err := openAzure(t.Context(), driver.AzureConnection{
		CredentialMode: driver.CredentialClientManaged, Endpoint: server.URL, AccountName: "account", Container: "tiles",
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

	transport := driver.OriginTransport{
		Origin:  origin,
		HideSAS: true,
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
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

func TestAzureDriverRegistered(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	conn := &driver.AzureConnection{
		CredentialMode: driver.CredentialAnonymous, Endpoint: server.URL, AccountName: "account", Container: "tiles",
	}
	b, err := driver.Open(t.Context(), driver.ProviderAzure, &driver.Session{Azure: conn}, nil)
	require.NoError(t, err)
	require.NoError(t, b.Close())
}
