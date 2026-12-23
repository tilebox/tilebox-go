package cache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/memblob"
)

const (
	maxMemoryJobs = 32
	localDirMode  = 0o700
)

// BucketClient opens saved Tilebox Storage locations as Go Cloud buckets.
// *storage.Client implements this interface.
type BucketClient interface {
	// OpenBucket opens a cloud storage location by slug.
	OpenBucket(ctx context.Context, slug string, options ...storage.BucketOption) (*blob.Bucket, error)
	// OpenBucketByID opens a cloud storage location by UUID.
	OpenBucketByID(ctx context.Context, id uuid.UUID, options ...storage.BucketOption) (*blob.Bucket, error)
}

// Registry manages runner-scoped cache targets and lazily opened storage buckets.
// Safe for concurrent use across goroutines and jobs.
type Registry struct {
	storage BucketClient
	entries map[string]*registeredCache
	names   []string
	closed  atomic.Bool
}

type registeredCache struct {
	name    string
	target  Target
	codec   Codec
	prefix  string
	isLocal atomic.Bool

	mu      sync.Mutex
	bucket  *blob.Bucket
	owned   bool
	pending *pendingOpen
	memory  *memoryBucketPool
}

type pendingOpen struct {
	done           chan struct{}
	bucket         *blob.Bucket
	err            error
	callerCanceled bool
}

// NewRegistry validates named cache targets without performing network or filesystem I/O.
//
// Parameters:
//   - targets: Mapping of cache names to cache Target values.
//   - storageClient: Storage access client used lazily when opening URI or LocationID caches;
//     may be nil when only local, memory, or pre-opened Bucket caches are configured.
//
// Returns: A concurrency-safe Registry whose Close method releases runner-opened buckets.
func NewRegistry(targets map[string]Target, storageClient BucketClient) (*Registry, error) {
	entries := make(map[string]*registeredCache, len(targets))
	names := make([]string, 0, len(targets))
	namesByLower := make(map[string]string, len(targets))

	for name, target := range targets {
		if err := validateName(name); err != nil {
			return nil, err
		}
		lower := strings.ToLower(name)
		if prev, exists := namesByLower[lower]; exists && prev != name {
			return nil, fmt.Errorf("cache names %q and %q differ only by case", prev, name)
		}
		namesByLower[lower] = name

		if err := target.validate(); err != nil {
			return nil, fmt.Errorf("invalid cache %q: %w", name, err)
		}

		entry := &registeredCache{
			name:   name,
			target: target,
			codec:  target.resolvedCodec(),
			prefix: target.resolvedPrefix(),
		}
		if target.kind == targetLocalDir {
			entry.isLocal.Store(true)
		}
		entries[name] = entry
		names = append(names, name)
	}
	slices.Sort(names)

	return &Registry{
		storage: storageClient,
		entries: entries,
		names:   names,
	}, nil
}

// Names returns the sorted names of all caches configured in this registry.
func (r *Registry) Names() []string {
	if r == nil {
		return nil
	}
	return slices.Clone(r.names)
}

// ForJob returns a job-scoped view for the named cache without performing any network I/O.
//
// Parameters:
//   - jobID: Non-nil UUID of the job used to isolate cache keys and raw objects.
//   - name: Configured cache name in this registry.
//
// Returns: The job-scoped *Cache view, or an error wrapping ErrNoCache if name is not configured.
func (r *Registry) ForJob(jobID uuid.UUID, name string) (*Cache, error) {
	if jobID == uuid.Nil {
		return nil, errors.New("cannot scope cache to Nil job ID")
	}
	if r == nil || len(r.entries) == 0 {
		return nil, fmt.Errorf("%w: configure a cache with runner.WithCache or runner.WithNamedCache", ErrNoCache)
	}
	entry, ok := r.entries[name]
	if !ok {
		if name == DefaultName {
			return nil, fmt.Errorf("%w: no %q cache configured (available caches: %s); access a named cache via cache.Named", ErrNoCache, DefaultName, strings.Join(r.names, ", "))
		}
		return nil, fmt.Errorf("%w: cache %q is not configured (available caches: %s)", ErrNoCache, name, strings.Join(r.names, ", "))
	}

	jobRoot := jobRootPrefix(entry.prefix, jobID, entry.name)
	return &Cache{
		root: &Group{
			registry:      r,
			entry:         entry,
			jobID:         jobID,
			entriesPrefix: jobRoot + "/entries",
		},
		rawPrefix: jobRoot + "/raw",
	}, nil
}

// Close closes all storage buckets owned by this registry.
// Caller-supplied Bucket(...) handles are not closed.
func (r *Registry) Close() error {
	if r == nil || r.closed.Swap(true) {
		return nil
	}

	var errs []error
	for _, name := range r.names {
		entry := r.entries[name]
		entry.mu.Lock()
		if entry.bucket != nil {
			if entry.owned {
				if err := entry.bucket.Close(); err != nil {
					errs = append(errs, fmt.Errorf("close cache %q: %w", entry.name, err))
				}
			}
			entry.bucket = nil
			entry.owned = false
		}
		if entry.memory != nil {
			if err := entry.memory.close(); err != nil {
				errs = append(errs, fmt.Errorf("close memory cache %q: %w", entry.name, err))
			}
			entry.memory = nil
		}
		entry.mu.Unlock()
	}
	return errors.Join(errs...)
}

func (r *Registry) bucketFor(ctx context.Context, entry *registeredCache, jobID uuid.UUID) (*blob.Bucket, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.closed.Load() {
			return nil, errors.New("cache registry is closed")
		}

		entry.mu.Lock()
		if r.closed.Load() {
			entry.mu.Unlock()
			return nil, errors.New("cache registry is closed")
		}

		if entry.target.kind == targetMemory {
			if entry.memory == nil {
				entry.memory = newMemoryBucketPool(maxMemoryJobs)
			}
			b := entry.memory.get(jobID)
			entry.mu.Unlock()
			return b, nil
		}

		if entry.bucket != nil {
			b := entry.bucket
			entry.mu.Unlock()
			return b, nil
		}

		if p := entry.pending; p != nil {
			entry.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-p.done:
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if p.callerCanceled {
					continue // Elect a caller whose context is still live.
				}
				if r.closed.Load() {
					return nil, errors.New("cache registry is closed")
				}
				return p.bucket, p.err
			}
		}

		p := &pendingOpen{done: make(chan struct{})}
		entry.pending = p
		entry.mu.Unlock()

		return r.finishOpen(ctx, entry, p)
	}
}

func (r *Registry) finishOpen(ctx context.Context, entry *registeredCache, p *pendingOpen) (*blob.Bucket, error) {
	completed := false
	defer func() {
		if !completed {
			entry.mu.Lock()
			p.err = fmt.Errorf("open cache %q panicked", entry.name)
			entry.pending = nil
			close(p.done)
			entry.mu.Unlock()
		}
	}()

	b, owned, isLocal, err := r.openBackend(ctx, entry.target)

	entry.mu.Lock()
	switch {
	case r.closed.Load():
		if owned && b != nil {
			_ = b.Close()
		}
		p.err = errors.New("cache registry is closed")
	case err != nil:
		p.callerCanceled = ctx.Err() != nil
		p.err = fmt.Errorf("open cache %q: %w", entry.name, err)
	default:
		if isLocal {
			entry.isLocal.Store(true)
		}
		entry.bucket = b
		entry.owned = owned
		p.bucket = b
	}
	entry.pending = nil
	completed = true
	close(p.done)
	entry.mu.Unlock()

	return p.bucket, p.err
}

func (r *Registry) openBackend(ctx context.Context, target Target) (*blob.Bucket, bool, bool, error) {
	switch target.kind {
	case targetBucket:
		var fi os.FileInfo
		return target.bucket, false, target.bucket.As(&fi), nil

	case targetLocalDir:
		b, err := openLocalCacheBucket(target.localDir)
		if err != nil {
			return nil, false, false, err
		}
		return b, true, true, nil

	case targetURI:
		if r.storage == nil {
			return nil, false, false, errors.New("cannot open storage location cache without a storage client")
		}
		slug, _, err := storage.ParseTBXLocationURI(target.uri)
		if err != nil {
			return nil, false, false, err
		}
		b, isLocal, err := openLocationBucket(ctx, r.storage, slug, nil)
		if err != nil {
			return nil, false, false, err
		}
		return b, true, isLocal, nil

	case targetLocationID:
		if r.storage == nil {
			return nil, false, false, errors.New("cannot open storage location cache without a storage client")
		}
		id := target.locationID
		b, isLocal, err := openLocationBucket(ctx, r.storage, "", &id)
		if err != nil {
			return nil, false, false, err
		}
		return b, true, isLocal, nil

	case targetMemory, targetInvalid:
		fallthrough
	default:
		return nil, false, false, errors.New("unsupported cache target")
	}
}

func openLocalCacheBucket(dir string) (*blob.Bucket, error) {
	return fileblob.OpenBucket(dir, &fileblob.Options{
		CreateDir:   true,
		DirFileMode: localDirMode,
		Metadata:    fileblob.MetadataDontWrite,
	})
}

// openLocationBucket opens a saved Tilebox Storage location with write access in one session RPC.
// Cloud locations use storage/v1 with automatic session renewal; validated local directory
// locations fall back to fileblob with MetadataDontWrite so they match tilebox-python's LocalStore.
func openLocationBucket(ctx context.Context, client BucketClient, slug string, id *uuid.UUID) (*blob.Bucket, bool, error) {
	var (
		b   *blob.Bucket
		err error
	)
	if id != nil {
		b, err = client.OpenBucketByID(ctx, *id, storage.WithWriteAccess())
	} else {
		b, err = client.OpenBucket(ctx, slug, storage.WithWriteAccess())
	}
	if err == nil {
		return b, false, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, false, ctxErr
	}
	if localErr, ok := errors.AsType[*storage.LocalLocationError](err); ok {
		if pathErr := validateLocalDirPath(localErr.Path, true); pathErr != nil {
			return nil, false, pathErr
		}
		localBucket, localOpenErr := openLocalCacheBucket(localErr.Path)
		if localOpenErr != nil {
			return nil, false, localOpenErr
		}
		return localBucket, true, nil
	}
	return nil, false, err
}

type memoryBucketEntry struct {
	jobID  uuid.UUID
	bucket *blob.Bucket
}

type memoryBucketPool struct {
	maxJobs int
	order   *list.List
	byJob   map[uuid.UUID]*list.Element
}

func newMemoryBucketPool(maxJobs int) *memoryBucketPool {
	return &memoryBucketPool{
		maxJobs: maxJobs,
		order:   list.New(),
		byJob:   make(map[uuid.UUID]*list.Element, maxJobs),
	}
}

func (p *memoryBucketPool) get(jobID uuid.UUID) *blob.Bucket {
	if elem, ok := p.byJob[jobID]; ok {
		p.order.MoveToBack(elem)
		return elem.Value.(*memoryBucketEntry).bucket
	}
	if p.order.Len() >= p.maxJobs {
		if oldest := p.order.Front(); oldest != nil {
			evicted := p.order.Remove(oldest).(*memoryBucketEntry)
			delete(p.byJob, evicted.jobID)
			// Do not close evicted.bucket: memblob Close() is a no-op except marking closed,
			// which would break in-flight operations if more than maxJobs overlap concurrently.
		}
	}
	b := memblob.OpenBucket(nil)
	elem := p.order.PushBack(&memoryBucketEntry{jobID: jobID, bucket: b})
	p.byJob[jobID] = elem
	return b
}

func (p *memoryBucketPool) close() error {
	var errs []error
	for elem := p.order.Front(); elem != nil; elem = elem.Next() {
		entry := elem.Value.(*memoryBucketEntry)
		if err := entry.bucket.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	p.order.Init()
	clear(p.byJob)
	return errors.Join(errs...)
}

// jobDateSegment extracts UTC YYYYMMDD from a ULID / UUIDv7 job ID's top 48-bit millisecond timestamp.
func jobDateSegment(jobID uuid.UUID) string {
	ms := uint64(jobID[0])<<40 | uint64(jobID[1])<<32 | uint64(jobID[2])<<24 |
		uint64(jobID[3])<<16 | uint64(jobID[4])<<8 | uint64(jobID[5])
	sec := int64(ms / 1000) //nolint:gosec // Top 48 bits divided by 1000 is at most ~2.8e11, well within int64.
	dt := time.Unix(sec, 0).UTC()
	if dt.Year() < 0 || dt.Year() > 9999 {
		return "00000000"
	}
	return fmt.Sprintf("%04d%02d%02d", dt.Year(), dt.Month(), dt.Day())
}

func jobRootPrefix(prefix string, jobID uuid.UUID, cacheName string) string {
	date := jobDateSegment(jobID)
	if prefix == "" {
		return date + "/" + jobID.String() + "/" + cacheName
	}
	return prefix + "/" + date + "/" + jobID.String() + "/" + cacheName
}
