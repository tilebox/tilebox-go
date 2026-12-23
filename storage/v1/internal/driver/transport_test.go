package driver

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOriginTransportRejectsOffOriginBeforeSigning(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "storage.example.test"}
	transport := OriginTransport{
		Origin:    origin,
		Authorize: func(*http.Request) error { t.Fatal("unexpected signing"); return nil },
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected dispatch")
			return nil, errors.New("unexpected dispatch")
		}),
	}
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
