// Package gcs registers the Google Cloud Storage bucket driver for storage/v1.
//
// Import this package for its side effect when opening GCS storage locations via
// storage.Client.OpenBucket, OpenBucketByID, or OpenURI:
//
//	import _ "github.com/tilebox/tilebox-go/storage/v1/gcs"
package gcs

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/httptransport"
	gcs "cloud.google.com/go/storage"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
	"gocloud.dev/blob"
	"gocloud.dev/blob/gcsblob"
	"gocloud.dev/gcp"
	"google.golang.org/api/option"
)

func init() { //nolint:gochecknoinits // Blank-import driver registration follows database/sql.
	driver.Register(driver.ProviderGCS, func(ctx context.Context, seed *driver.Session, getSession driver.SessionGetter) (*blob.Bucket, error) {
		if seed == nil || seed.GCS == nil {
			return nil, errors.New("missing GCS session")
		}
		return openGCSWithTransport(ctx, *seed.GCS, getSession, http.DefaultTransport)
	})
}

func openGCSWithTransport(ctx context.Context, conn driver.GCSConnection, session driver.SessionGetter, base http.RoundTripper) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin := &url.URL{Scheme: "https", Host: "storage.googleapis.com"}
	transport := driver.OriginTransport{Origin: origin, Base: base}
	switch conn.CredentialMode {
	case driver.CredentialClientManaged:
		adc, err := httptransport.NewClient(&httptransport.Options{
			BaseRoundTripper: base,
			Endpoint:         origin.String(),
			DetectOpts:       &credentials.DetectOptions{Scopes: []string{gcs.ScopeReadWrite}, DisableAsyncRefresh: true},
		})
		if err != nil {
			return nil, err
		}
		transport.Base = adc.Transport
	case driver.CredentialAnonymous:
	case driver.CredentialTileboxManaged:
		if session == nil {
			return nil, errors.New("missing GCS session getter")
		}
		transport.Authorize = func(req *http.Request) error {
			s, err := session(req.Context())
			if err != nil {
				return err
			}
			if s == nil || s.GCS == nil {
				return errors.New("missing GCS session")
			}
			req.Header.Set("Authorization", "Bearer "+s.GCS.AccessToken)
			return nil
		}
	case driver.CredentialUnspecified:
		fallthrough
	default:
		return nil, errors.New("invalid GCS credential mode")
	}
	// Use the shared transport and disable background metric exporters: the
	// HTTP gcsblob driver doesn't close its underlying storage client.
	client := driver.StorageHTTPClient(transport)
	return gcsblob.OpenBucket(ctx, &gcp.HTTPClient{Client: *client}, conn.Bucket, &gcsblob.Options{ClientOptions: []option.ClientOption{
		option.WithoutAuthentication(),
		option.WithHTTPClient(client),
		option.WithEndpoint(origin.String() + "/storage/v1/"),
		gcs.WithJSONReads(),
		gcs.WithDisabledClientMetrics(),
	}})
}
