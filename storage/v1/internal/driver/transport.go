package driver

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// StorageHTTPClient returns an HTTP client using transport with redirects disabled
// so storage credentials are never forwarded across redirect targets.
func StorageHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// OriginTransport verifies request origin before applying credentials and
// optionally strips SAS signatures from error responses.
// Check the destination before obtaining credentials, including on requests to
// server-supplied resumable upload URLs. Never mutate the SDK's retry template.
type OriginTransport struct {
	Origin    *url.URL
	Base      http.RoundTripper
	Authorize func(*http.Request) error
	HideSAS   bool
}

func (t OriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	unsigned := req
	err := req.Context().Err()
	if err == nil && (req.URL.Scheme != t.Origin.Scheme || req.URL.Host != t.Origin.Host || req.URL.User != nil || (req.Host != "" && req.Host != t.Origin.Host)) {
		err = errors.New("unexpected storage request origin")
	}
	if err == nil && t.Authorize != nil {
		req = req.Clone(req.Context())
		err = t.Authorize(req)
	}
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.Base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Request = unsigned
	if t.HideSAS && resp.StatusCode >= http.StatusMultipleChoices {
		// Azure's ResponseError prints the entire error body. Proxies can
		// echo the signed request URL there, or in Location on redirects.
		_ = resp.Body.Close()
		resp.Body, resp.ContentLength = http.NoBody, 0
		resp.Status = http.StatusText(resp.StatusCode)
		resp.Header.Del("Location")
		sig := req.URL.Query().Get("sig")
		if sig != "" {
			escapedLower := strings.ToLower(url.QueryEscape(sig))
			for key, values := range resp.Header {
				for _, value := range values {
					if strings.Contains(value, sig) || strings.Contains(strings.ToLower(value), escapedLower) {
						delete(resp.Header, key)
						break
					}
				}
			}
		}
	}
	return resp, nil
}
