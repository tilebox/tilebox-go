// Package storagebridge exposes an internal constructor seam so workflows/v1/workflowtest
// can build a real *storage.Client backed by in-memory or local buckets without exporting
// test plumbing on storage/v1.
package storagebridge

import (
	"context"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"gocloud.dev/blob"
)

// BucketRequest describes a bucket open call forwarded from storage.Client to a test fake.
type BucketRequest struct {
	Slug       string
	ID         uuid.UUID
	ByID       bool
	Permission int32
}

// BucketOpener opens a test-backed *blob.Bucket for a storage location request.
type BucketOpener func(ctx context.Context, req BucketRequest) (*blob.Bucket, error)

// NewClient is populated by storage/v1 init() to construct a *storage.Client
// backed by an in-process Connect client and custom bucket opener.
var NewClient func(rpcClient *connect.Client, opener BucketOpener) any
