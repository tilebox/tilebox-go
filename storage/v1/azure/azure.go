// Package azure registers the Azure Blob Storage bucket driver for storage/v1.
//
// Import this package for its side effect when opening Azure storage locations via
// storage.Client.OpenBucket, OpenBucketByID, or OpenURI:
//
//	import _ "github.com/tilebox/tilebox-go/storage/v1/azure"
package azure

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
)

func init() { //nolint:gochecknoinits // Blank-import driver registration follows database/sql.
	driver.Register(driver.ProviderAzure, func(ctx context.Context, seed *driver.Session, getSession driver.SessionGetter) (*blob.Bucket, error) {
		if seed == nil || seed.Azure == nil {
			return nil, errors.New("missing Azure session")
		}
		return openAzure(ctx, *seed.Azure, getSession)
	})
}

func openAzure(ctx context.Context, conn driver.AzureConnection, session driver.SessionGetter) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin, err := url.Parse(conn.Endpoint)
	if err != nil {
		return nil, errors.New("invalid Azure endpoint")
	}
	containerURL := origin.JoinPath(url.PathEscape(conn.Container)).String()
	transport := driver.OriginTransport{Origin: origin, Base: http.DefaultTransport}
	var opts container.ClientOptions
	var client *container.Client
	switch conn.CredentialMode {
	case driver.CredentialClientManaged:
		cred, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return nil, err
		}
		opts.Transport = driver.StorageHTTPClient(transport)
		client, err = container.NewClient(containerURL, cred, &opts)
		if err != nil {
			return nil, err
		}
	case driver.CredentialAnonymous, driver.CredentialTileboxManaged:
		if conn.CredentialMode == driver.CredentialTileboxManaged {
			if session == nil {
				return nil, errors.New("missing Azure session getter")
			}
			transport.HideSAS = true
			transport.Authorize = func(req *http.Request) error {
				s, err := session(req.Context())
				if err != nil {
					return err
				}
				if s == nil || s.Azure == nil {
					return errors.New("missing Azure session")
				}
				return authorizeAzureSAS(req, origin, s.Azure.SASToken)
			}
		}
		opts.Transport = driver.StorageHTTPClient(transport)
		client, err = container.NewClientWithNoCredential(containerURL, &opts)
		if err != nil {
			return nil, err
		}
	case driver.CredentialUnspecified:
		fallthrough
	default:
		return nil, errors.New("invalid Azure credential mode")
	}
	return azureblob.OpenBucket(ctx, client, nil)
}

func authorizeAzureSAS(req *http.Request, origin *url.URL, sasToken string) error {
	// The Azure SDK writes lowercase header map keys directly, so
	// Header.Get can miss the same-container copy source.
	for key, values := range req.Header {
		if !strings.EqualFold(key, "X-Ms-Copy-Source") {
			continue
		}
		if len(values) != 1 {
			return errors.New("invalid Azure copy source")
		}
		u, err := url.Parse(values[0])
		if err != nil || u.Scheme != origin.Scheme || u.Host != origin.Host || u.User != nil {
			return errors.New("unexpected Azure copy source")
		}
		appendSAS(u, sasToken)
		values[0] = u.String()
	}
	appendSAS(req.URL, sasToken)
	return nil
}

func appendSAS(u *url.URL, token string) {
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += token
}
