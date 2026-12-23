// Package driver provides the internal registry for storage/v1 cloud bucket drivers.
package driver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"gocloud.dev/blob"
)

// Provider names used to register and look up bucket drivers.
const (
	ProviderS3    = "s3"
	ProviderGCS   = "gcs"
	ProviderAzure = "azure"
)

// ErrNotRegistered is returned when opening a cloud storage location whose driver package has not been imported.
var ErrNotRegistered = errors.New("storage driver not registered")

// CredentialMode controls how a bucket driver authenticates requests.
type CredentialMode int32

const (
	CredentialUnspecified CredentialMode = iota
	CredentialAnonymous
	CredentialClientManaged
	CredentialTileboxManaged
)

// S3Connection contains S3-compatible connection coordinates and credentials.
type S3Connection struct {
	CredentialMode  CredentialMode
	Endpoint        string
	Bucket          string
	Region          string
	ForcePathStyle  bool
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	RequesterPays   bool
}

// GCSConnection contains Google Cloud Storage connection coordinates and credentials.
type GCSConnection struct {
	CredentialMode CredentialMode
	Bucket         string
	AccessToken    string
}

// AzureConnection contains Azure Blob Storage connection coordinates and credentials.
type AzureConnection struct {
	CredentialMode CredentialMode
	Endpoint       string
	AccountName    string
	Container      string
	SASToken       string
}

// Session holds the active provider credentials returned by a session cache.
type Session struct {
	ExpiresAt *time.Time
	S3        *S3Connection
	GCS       *GCSConnection
	Azure     *AzureConnection
}

// SessionGetter returns a fresh, non-expired session for the active storage location.
type SessionGetter func(context.Context) (*Session, error)

// Opener opens a Go Cloud bucket for a validated seed session and renewal getter.
type Opener func(ctx context.Context, seed *Session, getSession SessionGetter) (*blob.Bucket, error)

var (
	driversMu sync.RWMutex
	drivers   = make(map[string]Opener)
)

// Register registers a bucket driver for provider.
// It is intended to be called from driver package init functions.
func Register(provider string, opener Opener) {
	if provider == "" {
		panic("storage driver: provider name must not be empty")
	}
	if opener == nil {
		panic("storage driver: opener must not be nil")
	}
	driversMu.Lock()
	defer driversMu.Unlock()
	if _, dup := drivers[provider]; dup {
		panic("storage driver: Register called twice for provider " + provider)
	}
	drivers[provider] = opener
}

// Open opens a bucket using the driver registered for provider.
func Open(ctx context.Context, provider string, seed *Session, getSession SessionGetter) (*blob.Bucket, error) {
	driversMu.RLock()
	opener, ok := drivers[provider]
	driversMu.RUnlock()
	if !ok {
		if importPath := importPathFor(provider); importPath != "" {
			return nil, fmt.Errorf("%w: %s (add blank import _ %q)", ErrNotRegistered, provider, importPath)
		}
		return nil, fmt.Errorf("%w: %s", ErrNotRegistered, provider)
	}
	return opener(ctx, seed, getSession)
}

func importPathFor(provider string) string {
	switch provider {
	case ProviderGCS:
		return "github.com/tilebox/tilebox-go/storage/v1/gcs"
	case ProviderAzure:
		return "github.com/tilebox/tilebox-go/storage/v1/azure"
	default:
		return ""
	}
}
