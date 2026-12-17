// Package bucket opens Tilebox storage locations as native Go Cloud buckets.
package bucket

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
)

// Client issues access sessions for storage locations.
type Client interface {
	CreateAccessSession(context.Context, string, storage.AccessPermission) (*storage.AccessSession, error)
	CreateAccessSessionByID(context.Context, uuid.UUID, storage.AccessPermission) (*storage.AccessSession, error)
}

// Option configures access to a bucket.
type Option func(*storage.AccessPermission)

// WithReadAccess requests a read-only delegated session, even if the location allows writes.
func WithReadAccess() Option {
	return func(p *storage.AccessPermission) { *p = storage.AccessRead }
}

// WithWriteAccess requests a read-write delegated session and fails if the location disallows writes.
func WithWriteAccess() Option {
	return func(p *storage.AccessPermission) { *p = storage.AccessReadWrite }
}

// OpenBucket opens a cloud location by slug. The caller must close the bucket.
// Temporary credentials are refreshed automatically before expiry.
// By default, delegated sessions use the location's configured permissions.
// Azure sessions pin their SAS scope across renewals, so changing AllowWrite
// on a location opened with default permissions requires reopening on Azure.
// For local directories, use os.OpenRoot with the location's path.
func OpenBucket(ctx context.Context, client Client, slug string, options ...Option) (*blob.Bucket, error) {
	return openBucket(ctx, client, slug, nil, options)
}

// OpenBucketByID opens a cloud location by UUID, with the same permission, renewal, and closing behavior as OpenBucket.
// Credential refreshes use the same ID.
func OpenBucketByID(ctx context.Context, client Client, id uuid.UUID, options ...Option) (*blob.Bucket, error) {
	return openBucket(ctx, client, "", &id, options)
}

func openBucket(ctx context.Context, client Client, slug string, id *uuid.UUID, options []Option) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	permission := storage.AccessUnspecified
	for _, option := range options {
		option(&permission)
	}
	var seed *storage.AccessSession
	var err error
	if id != nil {
		seed, err = client.CreateAccessSessionByID(ctx, *id, permission)
	} else {
		seed, err = client.CreateAccessSession(ctx, slug, permission)
	}
	if err != nil {
		return nil, err
	}
	if seed == nil || seed.StorageLocationID == uuid.Nil || (id != nil && *id != seed.StorageLocationID) {
		return nil, errors.New("missing or mismatched storage location ID")
	}
	locationID := seed.StorageLocationID
	cache, err := newSessionCache(seed, func(ctx context.Context) (*storage.AccessSession, error) {
		return client.CreateAccessSessionByID(ctx, locationID, permission)
	})
	if err != nil {
		return nil, err
	}
	switch {
	case seed.S3 != nil:
		return openS3(ctx, *seed.S3, cache.get)
	case seed.GCS != nil:
		return openGCSWithTransport(ctx, *seed.GCS, cache.get, http.DefaultTransport)
	default:
		return openAzure(ctx, *seed.Azure, cache.get)
	}
}
