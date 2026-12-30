// Package cache provides job-scoped key-value caching and raw object storage access for Tilebox Workflows tasks.
package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

type contextKeyCacheType string

const contextKeyCache contextKeyCacheType = "x-tilebox-task-cache-context"

var (
	// ErrNotFound is returned when a requested cache key does not exist.
	ErrNotFound = errors.New("cache entry not found")
	// ErrNoCache is returned when a task accesses a cache that is not configured on the runner.
	ErrNoCache = errors.New("no cache configured")

	errInvalidStore = errors.New("cache store is nil or uninitialized")
)

type taskCacheContext struct {
	jobID    uuid.UUID
	registry *Registry
}

// Store is the key-value cache interface implemented by *Cache and *Group
// so generic helpers such as Get and Typed accept either a root cache or a subgroup.
type Store interface {
	// Set encodes value with the cache's codec and stores it at key, overwriting any existing entry.
	Set(ctx context.Context, key string, value any) error
	// GetInto reads key and decodes it into dst, which must be a non-nil pointer.
	// Returns an error wrapping ErrNotFound if key does not exist.
	GetInto(ctx context.Context, key string, dst any) error
	// Exists reports whether an entry exists at key.
	Exists(ctx context.Context, key string) (bool, error)
	// Delete removes the entry at key. Deleting a missing key is idempotent and returns nil.
	Delete(ctx context.Context, key string) error
	// Group returns a lazy view over a nested subgroup without making a network request.
	Group(name string) *Group
	// Keys lazily yields immediate entry keys directly under this group without downloading values.
	Keys(ctx context.Context) iter.Seq2[string, error]
	// Groups lazily yields immediate subgroup names directly under this group.
	Groups(ctx context.Context) iter.Seq2[string, error]
}

// Entry pairs a cache key with its decoded value when iterating over a TypedGroup.
type Entry[T any] struct {
	// Key is the entry key relative to the iterated group.
	Key string
	// Value is the decoded entry value.
	Value T
}

// Group is a key-value view over a job cache or nested subgroup.
// Obtain instances from Default, Named, or Group.Group.
type Group struct {
	registry      *Registry
	entry         *registeredCache
	jobID         uuid.UUID
	entriesPrefix string
	err           error
}

var _ Store = (*Group)(nil)

// Cache is a root job-scoped cache view exposing both key-value entries and a raw object namespace.
// Obtain instances inside ExecutableTask.Execute via Default(ctx) or Named(ctx, name).
type Cache struct {
	root      *Group
	rawPrefix string
}

var _ Store = (*Cache)(nil)

// TypedGroup is a compile-time type-safe view over a cache or subgroup whose entries share type T.
// Construct one with Typed[T](group).
type TypedGroup[T any] struct {
	store Store
}

// WithRegistry attaches a job-scoped cache registry to ctx.
// TaskRunner calls this automatically before executing a task; tests may call it directly
// to execute tasks with an in-memory or local cache without a running server.
//
// Parameters:
//   - jobID: Non-nil UUID of the job used to isolate cache entries and raw objects.
//   - registry: Runner-scoped Registry holding configured cache targets.
func WithRegistry(ctx context.Context, jobID uuid.UUID, registry *Registry) context.Context {
	return context.WithValue(ctx, contextKeyCache, &taskCacheContext{
		jobID:    jobID,
		registry: registry,
	})
}

// Default returns the default job-scoped cache ("default") from a task execution context.
//
// Returns: The default *Cache view for the current job, or an error wrapping ErrNoCache if
// the default cache was disabled via runner.WithDisableCache or only named caches without
// "default" are configured.
func Default(ctx context.Context) (*Cache, error) {
	return Named(ctx, DefaultName)
}

// Named returns a named job-scoped cache from a task execution context.
//
// Parameters:
//   - name: Configured cache name registered on the runner.
//
// Returns: The named *Cache view for the current job, or an error wrapping ErrNoCache if
// no cache with that name is configured.
func Named(ctx context.Context, name string) (*Cache, error) {
	cacheCtx := getTaskCacheContext(ctx)
	if cacheCtx == nil {
		return nil, errors.New("cannot access cache without task execution context")
	}
	return cacheCtx.registry.ForJob(cacheCtx.jobID, name)
}

// Names returns the sorted names of all caches configured on the current runner.
func Names(ctx context.Context) ([]string, error) {
	cacheCtx := getTaskCacheContext(ctx)
	if cacheCtx == nil {
		return nil, errors.New("cannot list caches without task execution context")
	}
	return cacheCtx.registry.Names(), nil
}

// Get reads and decodes key from s as a value of type T.
//
// Parameters:
//   - s: Root *Cache or nested *Group to read from.
//   - key: Clean relative POSIX key path within s.
//
// Returns: The decoded value, or an error wrapping ErrNotFound if key does not exist.
func Get[T any](ctx context.Context, s Store, key string) (T, error) {
	var zero T
	if s == nil {
		return zero, errInvalidStore
	}
	var value T
	if err := s.GetInto(ctx, key, &value); err != nil {
		return zero, err
	}
	return value, nil
}

// Typed returns a compile-time typed view over s for entries of type T.
func Typed[T any](s Store) *TypedGroup[T] {
	return &TypedGroup[T]{store: s}
}

// Set encodes value with the cache's codec and stores it at key, overwriting any existing entry.
func (g *Group) Set(ctx context.Context, key string, value any) error {
	path, b, err := g.prepareKey(ctx, key)
	if err != nil {
		return err
	}
	encoded, err := g.entry.codec.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode cache entry %q: %w", key, err)
	}
	if err := b.WriteAll(ctx, path, encoded, nil); err != nil {
		return fmt.Errorf("write cache entry %q: %w", key, err)
	}
	return nil
}

// GetInto reads key and decodes it into dst using the cache's codec.
// dst must be a non-nil pointer. Returns an error wrapping ErrNotFound if key does not exist.
func (g *Group) GetInto(ctx context.Context, key string, dst any) error {
	path, b, err := g.prepareKey(ctx, key)
	if err != nil {
		return err
	}
	data, err := b.ReadAll(ctx, path)
	if err != nil {
		if isMissingBlobError(err) {
			return fmt.Errorf("cache key %q: %w", key, ErrNotFound)
		}
		return fmt.Errorf("read cache entry %q: %w", key, err)
	}
	if err := g.entry.codec.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode cache entry %q: %w", key, err)
	}
	return nil
}

// Exists reports whether an entry exists at key.
func (g *Group) Exists(ctx context.Context, key string) (bool, error) {
	path, b, err := g.prepareKey(ctx, key)
	if err != nil {
		return false, err
	}
	exists, err := b.Exists(ctx, path)
	if err != nil {
		if isMissingBlobError(err) {
			return false, nil
		}
		return false, fmt.Errorf("check cache entry %q: %w", key, err)
	}
	return exists, nil
}

// Delete removes the entry at key. Deleting a missing key is idempotent and returns nil.
func (g *Group) Delete(ctx context.Context, key string) error {
	path, b, err := g.prepareKey(ctx, key)
	if err != nil {
		return err
	}
	// On local fileblob buckets, avoid calling os.Remove on a subgroup directory (which
	// would return ENOTEMPTY when non-empty or rmdir an empty subgroup mid-write).
	if g.entry.isLocal.Load() {
		exists, err := b.Exists(ctx, path)
		if err != nil {
			if isMissingBlobError(err) {
				return nil
			}
			return fmt.Errorf("check cache entry %q before delete: %w", key, err)
		}
		if !exists {
			return nil
		}
	}
	if err := b.Delete(ctx, path); err != nil {
		if isMissingBlobError(err) || isDirectoryDeleteError(err) {
			return nil
		}
		return fmt.Errorf("delete cache entry %q: %w", key, err)
	}
	return nil
}

// Group returns a lazy view over a nested subgroup without making a network request.
// If name is not a valid relative POSIX path, the validation error is returned by subsequent
// operations on the returned group.
func (g *Group) Group(name string) *Group {
	if err := g.checkValid(); err != nil {
		return &Group{err: err}
	}
	if err := validateRelativePath(name, "group name"); err != nil {
		return &Group{err: err}
	}
	return &Group{
		registry:      g.registry,
		entry:         g.entry,
		jobID:         g.jobID,
		entriesPrefix: g.entriesPrefix + "/" + name,
	}
}

// Keys lazily yields immediate entry keys directly under this group without downloading their values.
// Yields nothing if the group prefix does not exist yet.
func (g *Group) Keys(ctx context.Context) iter.Seq2[string, error] {
	return g.listNames(ctx, false)
}

// Groups lazily yields immediate subgroup names directly under this group.
// Yields nothing if the group prefix does not exist yet.
func (g *Group) Groups(ctx context.Context) iter.Seq2[string, error] {
	return g.listNames(ctx, true)
}

func (g *Group) checkValid() error {
	if g == nil {
		return errInvalidStore
	}
	if g.err != nil {
		return g.err
	}
	if g.registry == nil || g.entry == nil {
		return errInvalidStore
	}
	return nil
}

func (g *Group) prepareKey(ctx context.Context, key string) (string, *blob.Bucket, error) {
	if err := g.checkValid(); err != nil {
		return "", nil, err
	}
	if err := validateRelativePath(key, "cache key"); err != nil {
		return "", nil, err
	}
	b, err := g.registry.bucketFor(ctx, g.entry, g.jobID)
	if err != nil {
		return "", nil, err
	}
	return g.entriesPrefix + "/" + key, b, nil
}

func (g *Group) listNames(ctx context.Context, wantDirs bool) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if err := g.checkValid(); err != nil {
			yield("", err)
			return
		}
		b, err := g.registry.bucketFor(ctx, g.entry, g.jobID)
		if err != nil {
			yield("", err)
			return
		}
		base := g.entriesPrefix + "/"
		listIter := b.List(&blob.ListOptions{
			Prefix:    base,
			Delimiter: "/",
		})
		for {
			obj, err := listIter.Next(ctx)
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.ENOTDIR) {
				return
			}
			if err != nil {
				yield("", fmt.Errorf("list cache prefix: %w", err))
				return
			}
			if obj.IsDir != wantDirs {
				continue
			}
			name, ok := strings.CutPrefix(obj.Key, base)
			if !ok {
				continue
			}
			if wantDirs {
				name = strings.TrimSuffix(name, "/")
			}
			if name == "" {
				continue
			}
			if !yield(name, nil) {
				return
			}
		}
	}
}

// Set encodes value with the cache's codec and stores it at key, overwriting any existing entry.
func (c *Cache) Set(ctx context.Context, key string, value any) error {
	return c.asGroup().Set(ctx, key, value)
}

// GetInto reads key and decodes it into dst using the cache's codec.
// dst must be a non-nil pointer. Returns an error wrapping ErrNotFound if key does not exist.
func (c *Cache) GetInto(ctx context.Context, key string, dst any) error {
	return c.asGroup().GetInto(ctx, key, dst)
}

// Exists reports whether an entry exists at key.
func (c *Cache) Exists(ctx context.Context, key string) (bool, error) {
	return c.asGroup().Exists(ctx, key)
}

// Delete removes the entry at key. Deleting a missing key is idempotent and returns nil.
func (c *Cache) Delete(ctx context.Context, key string) error {
	return c.asGroup().Delete(ctx, key)
}

// Group returns a lazy view over a nested subgroup without making a network request.
func (c *Cache) Group(name string) *Group {
	return c.asGroup().Group(name)
}

// Keys lazily yields immediate entry keys directly under the root cache without downloading their values.
func (c *Cache) Keys(ctx context.Context) iter.Seq2[string, error] {
	return c.asGroup().Keys(ctx)
}

// Groups lazily yields immediate subgroup names directly under the root cache.
func (c *Cache) Groups(ctx context.Context) iter.Seq2[string, error] {
	return c.asGroup().Groups(ctx)
}

// OpenBucket opens a Go Cloud *blob.Bucket scoped to this job's raw binary file namespace (<job_root>/raw/).
// Objects written to this bucket stay separate from key-value cache entries.
// The caller should close the returned bucket when done; closing it does not close the runner's shared bucket.
//
// Returns: A prefixed, job-confined *blob.Bucket handle scoped to this job's raw object namespace.
func (c *Cache) OpenBucket(ctx context.Context) (*blob.Bucket, error) {
	g := c.asGroup()
	if err := g.checkValid(); err != nil {
		return nil, err
	}
	b, err := g.registry.bucketFor(ctx, g.entry, g.jobID)
	if err != nil {
		return nil, err
	}
	return openPrefixedRawBucket(b, c.rawPrefix+"/"), nil
}

func (c *Cache) asGroup() *Group {
	if c == nil {
		return nil
	}
	return c.root
}

// Set encodes value and stores it at key.
func (t *TypedGroup[T]) Set(ctx context.Context, key string, value T) error {
	s, err := t.target()
	if err != nil {
		return err
	}
	return s.Set(ctx, key, value)
}

// Get reads and decodes key as a value of type T.
// Returns an error wrapping ErrNotFound if key does not exist.
func (t *TypedGroup[T]) Get(ctx context.Context, key string) (T, error) {
	var zero T
	s, err := t.target()
	if err != nil {
		return zero, err
	}
	return Get[T](ctx, s, key)
}

// Exists reports whether an entry exists at key.
func (t *TypedGroup[T]) Exists(ctx context.Context, key string) (bool, error) {
	s, err := t.target()
	if err != nil {
		return false, err
	}
	return s.Exists(ctx, key)
}

// Delete removes the entry at key. Deleting a missing key is idempotent and returns nil.
func (t *TypedGroup[T]) Delete(ctx context.Context, key string) error {
	s, err := t.target()
	if err != nil {
		return err
	}
	return s.Delete(ctx, key)
}

// Group returns a lazy typed view over a nested subgroup.
func (t *TypedGroup[T]) Group(name string) *TypedGroup[T] {
	s, err := t.target()
	if err != nil {
		return &TypedGroup[T]{}
	}
	return &TypedGroup[T]{store: s.Group(name)}
}

// Keys lazily yields immediate entry keys directly under this group without downloading their values.
func (t *TypedGroup[T]) Keys(ctx context.Context) iter.Seq2[string, error] {
	s, err := t.target()
	if err != nil {
		return func(yield func(string, error) bool) {
			yield("", err)
		}
	}
	return s.Keys(ctx)
}

// Groups lazily yields immediate subgroup names directly under this group.
func (t *TypedGroup[T]) Groups(ctx context.Context) iter.Seq2[string, error] {
	s, err := t.target()
	if err != nil {
		return func(yield func(string, error) bool) {
			yield("", err)
		}
	}
	return s.Groups(ctx)
}

// Items lazily yields immediate (Key, Value) entries in this group, decoding each entry on demand.
func (t *TypedGroup[T]) Items(ctx context.Context) iter.Seq2[Entry[T], error] {
	return func(yield func(Entry[T], error) bool) {
		s, err := t.target()
		if err != nil {
			yield(Entry[T]{}, err)
			return
		}
		for key, err := range s.Keys(ctx) {
			if err != nil {
				yield(Entry[T]{}, err)
				return
			}
			value, err := Get[T](ctx, s, key)
			if err != nil {
				yield(Entry[T]{}, err)
				return
			}
			if !yield(Entry[T]{Key: key, Value: value}, nil) {
				return
			}
		}
	}
}

func (t *TypedGroup[T]) target() (Store, error) {
	if t == nil || t.store == nil {
		return nil, errInvalidStore
	}
	return t.store, nil
}

func isMissingBlobError(err error) bool {
	return gcerrors.Code(err) == gcerrors.NotFound || errors.Is(err, syscall.ENOTDIR)
}

func isDirectoryDeleteError(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.EEXIST)
}

func getTaskCacheContext(ctx context.Context) *taskCacheContext {
	val := ctx.Value(contextKeyCache)
	if val == nil {
		return nil
	}
	return val.(*taskCacheContext)
}
