package storage

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/storagebridge"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
	_ "github.com/tilebox/tilebox-go/storage/v1/internal/s3" // Register the built-in S3 driver (serves Tilebox-hosted, AWS S3, R2, Tigris, and S3-compatible locations).
	"gocloud.dev/blob"
)

// ErrDriverNotRegistered is returned when opening a GCS or Azure storage location whose driver package has not been imported.
// Add a blank import for github.com/tilebox/tilebox-go/storage/v1/gcs or github.com/tilebox/tilebox-go/storage/v1/azure.
var ErrDriverNotRegistered = driver.ErrNotRegistered

// BucketOption configures access when opening a Go Cloud bucket from a storage location.
type BucketOption func(*AccessPermission)

// WithReadAccess requests a read-only delegated session, even if the location allows writes.
func WithReadAccess() BucketOption {
	return func(p *AccessPermission) { *p = AccessRead }
}

// WithWriteAccess requests a read-write delegated session and fails if the location disallows writes.
func WithWriteAccess() BucketOption {
	return func(p *AccessPermission) { *p = AccessReadWrite }
}

// OpenBucket opens a cloud storage location by slug as a Go Cloud *blob.Bucket.
// The caller must close the returned bucket. Expiring credentials refresh automatically before expiry,
// and Client reuses cached sessions per location and permission across calls.
// S3-compatible locations (including Tilebox-hosted buckets, AWS S3, Cloudflare R2, and Tigris) work out of the box.
// For Google Cloud Storage or Azure Blob Storage locations, blank-import the corresponding driver package
// (github.com/tilebox/tilebox-go/storage/v1/gcs or github.com/tilebox/tilebox-go/storage/v1/azure);
// otherwise OpenBucket returns an error wrapping ErrDriverNotRegistered.
// For local directory locations, OpenBucket returns *LocalLocationError containing the directory path
// (use os.OpenRoot with that path).
//
// Parameters:
//   - slug: Storage location slug (such as "default" or "results").
//
// Options:
//   - WithReadAccess: requests a read-only delegated session.
//   - WithWriteAccess: requests a read-write delegated session and fails if the location disallows writes.
//
// Returns: An open *blob.Bucket, or an error wrapping ErrDriverNotRegistered or *LocalLocationError.
func (c *Client) OpenBucket(ctx context.Context, slug string, options ...BucketOption) (*blob.Bucket, error) {
	return openBucket(ctx, c, c.sessions, sessionSelector{slug: slug}, options)
}

// OpenBucketByID opens a cloud storage location by UUID as a Go Cloud *blob.Bucket, with the same driver,
// permission, session caching, credential renewal, *LocalLocationError, and closing behavior as OpenBucket.
//
// Parameters:
//   - id: Storage location UUID (for example, from a storage event automation payload).
//
// Options:
//   - WithReadAccess: requests a read-only delegated session.
//   - WithWriteAccess: requests a read-write delegated session and fails if the location disallows writes.
//
// Returns: An open *blob.Bucket, or an error wrapping ErrDriverNotRegistered or *LocalLocationError.
func (c *Client) OpenBucketByID(ctx context.Context, id uuid.UUID, options ...BucketOption) (*blob.Bucket, error) {
	return openBucket(ctx, c, c.sessions, sessionSelector{id: id, byID: true}, options)
}

// OpenURI opens a cloud storage location addressed by a "tbx://<slug>", "tbx://<slug>/",
// or "tbx://<slug>/<prefix>" URI as a Go Cloud *blob.Bucket.
// When the URI includes a prefix, the returned bucket is scoped to "<prefix>/" via blob.PrefixedBucket
// so keys are relative to that prefix. Closing the returned bucket closes the underlying bucket.
// Has the same driver, permission, session caching, credential renewal, and *LocalLocationError behavior as OpenBucket.
//
// Parameters:
//   - uri: Tilebox Storage URI naming a saved location and optional path prefix.
//
// Options:
//   - WithReadAccess: requests a read-only delegated session.
//   - WithWriteAccess: requests a read-write delegated session and fails if the location disallows writes.
//
// Returns: An open *blob.Bucket, or an error wrapping ErrDriverNotRegistered or *LocalLocationError.
func (c *Client) OpenURI(ctx context.Context, uri string, options ...BucketOption) (*blob.Bucket, error) {
	return openURI(ctx, c, c.sessions, uri, options)
}

type sessionClient interface {
	CreateAccessSession(context.Context, string, AccessPermission) (*AccessSession, error)
	CreateAccessSessionByID(context.Context, uuid.UUID, AccessPermission) (*AccessSession, error)
}

func openURI(ctx context.Context, client sessionClient, store *clientSessionStore, uri string, options []BucketOption) (*blob.Bucket, error) {
	slug, prefix, err := ParseTBXLocationURI(uri)
	if err != nil {
		return nil, err
	}
	b, err := openBucket(ctx, client, store, sessionSelector{slug: slug}, options)
	if err != nil {
		return nil, err
	}
	if prefix == "" {
		return b, nil
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return blob.PrefixedBucket(b, prefix), nil
}

func openBucket(ctx context.Context, client sessionClient, store *clientSessionStore, sel sessionSelector, options []BucketOption) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, option := range options {
		if option != nil {
			option(&sel.perm)
		}
	}
	if sc, ok := client.(*Client); ok && sc.bucketOpener != nil {
		return sc.bucketOpener(ctx, storagebridge.BucketRequest{
			Slug:       sel.slug,
			ID:         sel.id,
			ByID:       sel.byID,
			Permission: int32(sel.perm),
		})
	}
	cache, seed, err := store.open(ctx, client, sel)
	if err != nil {
		return nil, err
	}
	return driver.Open(ctx, cache.target.provider, seed, cache.get)
}

func createSessionCache(ctx context.Context, client sessionClient, sel sessionSelector) (*sessionCache, error) {
	var seed *AccessSession
	var err error
	if sel.byID {
		seed, err = client.CreateAccessSessionByID(ctx, sel.id, sel.perm)
	} else {
		seed, err = client.CreateAccessSession(ctx, sel.slug, sel.perm)
	}
	if err != nil {
		return nil, err
	}
	if seed == nil || seed.StorageLocationID == uuid.Nil || (sel.byID && sel.id != seed.StorageLocationID) {
		return nil, errors.New("missing or mismatched storage location ID")
	}
	locationID := seed.StorageLocationID
	return newSessionCache(seed, func(ctx context.Context) (*AccessSession, error) {
		return client.CreateAccessSessionByID(ctx, locationID, sel.perm)
	})
}

func toDriverCredentialMode(mode CredentialMode) driver.CredentialMode {
	switch mode {
	case CredentialAnonymous:
		return driver.CredentialAnonymous
	case CredentialClientManaged:
		return driver.CredentialClientManaged
	case CredentialTileboxManaged:
		return driver.CredentialTileboxManaged
	case CredentialUnspecified:
		return driver.CredentialUnspecified
	default:
		return driver.CredentialUnspecified
	}
}

func toDriverSession(s *AccessSession) *driver.Session {
	if s == nil {
		return nil
	}
	out := &driver.Session{ExpiresAt: s.ExpiresAt}
	if s.S3 != nil {
		out.S3 = &driver.S3Connection{
			CredentialMode:  toDriverCredentialMode(s.S3.CredentialMode),
			Endpoint:        s.S3.Endpoint,
			Bucket:          s.S3.Bucket,
			Region:          s.S3.Region,
			ForcePathStyle:  s.S3.ForcePathStyle,
			AccessKeyID:     s.S3.AccessKeyID,
			SecretAccessKey: s.S3.SecretAccessKey,
			SessionToken:    s.S3.SessionToken,
			RequesterPays:   s.S3.RequesterPays,
		}
	}
	if s.GCS != nil {
		out.GCS = &driver.GCSConnection{
			CredentialMode: toDriverCredentialMode(s.GCS.CredentialMode),
			Bucket:         s.GCS.Bucket,
			AccessToken:    s.GCS.AccessToken,
		}
	}
	if s.Azure != nil {
		out.Azure = &driver.AzureConnection{
			CredentialMode: toDriverCredentialMode(s.Azure.CredentialMode),
			Endpoint:       s.Azure.Endpoint,
			AccountName:    s.Azure.AccountName,
			Container:      s.Azure.Container,
			SASToken:       s.Azure.SASToken,
		}
	}
	return out
}
