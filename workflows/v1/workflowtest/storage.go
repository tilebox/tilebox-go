// Package workflowtest runs Tilebox workflow tasks and job graphs in-process for Go tests,
// with in-memory fakes for storage, datasets, jobs, caches, and slog log capture.
package workflowtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/internal/storagebridge"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/memblob"
)

const (
	localStorageDirMode = 0o700
	defaultListPageSize = 1000
	maxDeleteBatchSize  = 10000
)

var testLocationNamespace = uuid.MustParse("6f3e3b4a-9f1c-4d2e-8b5a-1c2d3e4f5a6b")

func syntheticLocationID(slug string) uuid.UUID {
	return uuid.NewSHA1(testLocationNamespace, []byte(slug))
}

// StorageOpen records a bucket-open call made through a Storage fake's client.
type StorageOpen struct {
	// Location is the canonical location slug (or UUID string if opened by an unmapped ID).
	Location string
	// Permission is the requested access permission passed to OpenBucket, OpenBucketByID, or OpenURI.
	Permission storage.AccessPermission
}

type storageConfig struct {
	rootDir  string
	dirs     map[string]string
	buckets  map[string]*blob.Bucket
	hasError error
}

// StorageOption configures a Storage fake created by NewStorage.
type StorageOption func(*storageConfig)

// WithRootDir backs unmapped storage locations with local directories under dir/<slug>
// instead of in-memory buckets.
func WithRootDir(dir string) StorageOption {
	return func(cfg *storageConfig) {
		if cfg.hasError != nil {
			return
		}
		if err := validateStorageDirPath(dir, "storage root directory"); err != nil {
			cfg.hasError = err
			return
		}
		cfg.rootDir = dir
	}
}

// WithLocationDir backs the storage location named by slug with the local directory at dir.
func WithLocationDir(slug, dir string) StorageOption {
	return func(cfg *storageConfig) {
		if cfg.hasError != nil {
			return
		}
		if !storage.ValidLocationSlug(slug) {
			cfg.hasError = fmt.Errorf("invalid storage location slug %q", slug)
			return
		}
		if err := validateStorageDirPath(dir, fmt.Sprintf("storage location %q directory", slug)); err != nil {
			cfg.hasError = err
			return
		}
		if cfg.dirs == nil {
			cfg.dirs = make(map[string]string)
		}
		delete(cfg.buckets, slug)
		cfg.dirs[slug] = dir
	}
}

// WithLocationBucket backs the storage location named by slug with a caller-owned *blob.Bucket.
// Storage.Close does not close caller-supplied buckets.
func WithLocationBucket(slug string, bucket *blob.Bucket) StorageOption {
	return func(cfg *storageConfig) {
		if cfg.hasError != nil {
			return
		}
		if !storage.ValidLocationSlug(slug) {
			cfg.hasError = fmt.Errorf("invalid storage location slug %q", slug)
			return
		}
		if bucket == nil {
			cfg.hasError = fmt.Errorf("storage location %q bucket must not be nil", slug)
			return
		}
		if cfg.buckets == nil {
			cfg.buckets = make(map[string]*blob.Bucket)
		}
		delete(cfg.dirs, slug)
		cfg.buckets[slug] = bucket
	}
}

type managedBucket struct {
	bucket *blob.Bucket
	owned  bool
	rawID  uuid.UUID
}

// Storage is an in-memory or local-directory fake backing a real *storage.Client for tests.
// Safe for concurrent use across goroutines and parallel tasks.
type Storage struct {
	mu      sync.Mutex
	rootDir string
	closed  bool
	buckets map[string]*managedBucket
	idToKey map[uuid.UUID]string
	opened  []StorageOpen

	client *storage.Client
}

// NewStorage creates a Storage fake backed by in-memory buckets or local directories.
// Call Close when done to release owned buckets.
//
// Options:
//   - WithRootDir: backs unmapped locations with local subdirectories under dir.
//   - WithLocationDir: maps one slug to a local directory.
//   - WithLocationBucket: maps one slug to a caller-owned *blob.Bucket.
//
// Returns: A *Storage fake, or an error if an option or directory is invalid.
func NewStorage(options ...StorageOption) (*Storage, error) {
	var cfg storageConfig
	for _, opt := range options {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.hasError != nil {
		return nil, cfg.hasError
	}

	rootDir := cfg.rootDir
	if rootDir != "" {
		absRoot, err := filepath.Abs(rootDir)
		if err != nil {
			return nil, fmt.Errorf("resolve storage root directory: %w", err)
		}
		rootDir = absRoot
	}

	s := &Storage{
		rootDir: rootDir,
		buckets: make(map[string]*managedBucket),
		idToKey: make(map[uuid.UUID]string),
	}

	for slug, dir := range cfg.dirs {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("resolve storage location %q directory: %w", slug, err)
		}
		b, err := openLocalTestBucket(absDir)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("open storage location %q directory: %w", slug, err)
		}
		s.buckets[slug] = &managedBucket{bucket: b, owned: true}
		s.idToKey[syntheticLocationID(slug)] = slug
	}
	for slug, b := range cfg.buckets {
		s.buckets[slug] = &managedBucket{bucket: b, owned: false}
		s.idToKey[syntheticLocationID(slug)] = slug
	}

	rpcServer := connect.NewServer()
	workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, &storageServiceHandler{store: s})
	rpcClient := connect.NewClient(connectinprocess.New(rpcServer))
	s.client = storagebridge.NewClient(rpcClient, s.openForClient).(*storage.Client)
	return s, nil
}

// Client returns the *storage.Client backed by this Storage fake.
func (s *Storage) Client() *storage.Client {
	return s.client
}

// Close releases all buckets created by this Storage fake.
// Caller-supplied buckets passed via WithLocationBucket are not closed.
func (s *Storage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	for slug, entry := range s.buckets {
		if entry.owned && entry.bucket != nil {
			if err := entry.bucket.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close storage location %q: %w", slug, err))
			}
		}
	}
	clear(s.buckets)
	return errors.Join(errs...)
}

// Bucket returns a borrowed Go Cloud *blob.Bucket for slug without recording an Open call.
// Closing the returned handle does not close the underlying test store.
func (s *Storage) Bucket(slug string) (*blob.Bucket, error) {
	if !storage.ValidLocationSlug(slug) {
		return nil, fmt.Errorf("invalid storage location slug %q", slug)
	}
	b, err := s.getOrCreateBucket(slug)
	if err != nil {
		return nil, err
	}
	return newBorrowedBucket(b, false), nil
}

// WriteBytes writes data to a "tbx://<slug>/<path>" URI without recording an Open call.
func (s *Storage) WriteBytes(ctx context.Context, uri string, data []byte) error {
	slug, key, err := storage.ParseTBXURI(uri)
	if err != nil {
		return err
	}
	b, err := s.getOrCreateBucket(slug)
	if err != nil {
		return err
	}
	return b.WriteAll(ctx, key, data, nil)
}

// ReadBytes reads all bytes from a "tbx://<slug>/<path>" URI without recording an Open call.
func (s *Storage) ReadBytes(ctx context.Context, uri string) ([]byte, error) {
	slug, key, err := storage.ParseTBXURI(uri)
	if err != nil {
		return nil, err
	}
	b, found, err := s.peekBucket(slug)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("storage object %q not found: %w", uri, os.ErrNotExist)
	}
	defer b.close()
	return b.bucket.ReadAll(ctx, key)
}

// Exists reports whether an object exists at a "tbx://<slug>/<path>" URI without creating
// an unmapped location store or recording an Open call.
func (s *Storage) Exists(ctx context.Context, uri string) (bool, error) {
	slug, key, err := storage.ParseTBXURI(uri)
	if err != nil {
		return false, err
	}
	b, found, err := s.peekBucket(slug)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	defer b.close()
	return b.bucket.Exists(ctx, key)
}

// ListKeys lists object keys stored under a "tbx://<slug>" or "tbx://<slug>/<prefix>" URI
// without creating an unmapped location store or recording an Open call.
func (s *Storage) ListKeys(ctx context.Context, uri string) ([]string, error) {
	slug, prefix, err := storage.ParseTBXLocationURI(uri)
	if err != nil {
		return nil, err
	}
	b, found, err := s.peekBucket(slug)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	defer b.close()

	var keys []string
	iter := b.bucket.List(&blob.ListOptions{Prefix: prefix})
	for {
		obj, err := iter.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !obj.IsDir {
			keys = append(keys, obj.Key)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// Opened returns a copy of all bucket-open calls recorded through Client().
func (s *Storage) Opened() []StorageOpen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.opened)
}

func (s *Storage) registerSlug(slug string) uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.buckets[slug]; ok && entry.rawID != uuid.Nil {
		s.idToKey[entry.rawID] = slug
		return entry.rawID
	}
	id := syntheticLocationID(slug)
	s.idToKey[id] = slug
	return id
}

func (s *Storage) resolveLocationKeyLocked(req storagebridge.BucketRequest) (string, uuid.UUID, error) {
	if !req.ByID {
		if !storage.ValidLocationSlug(req.Slug) {
			return "", uuid.Nil, fmt.Errorf("invalid storage location slug %q", req.Slug)
		}
		s.idToKey[syntheticLocationID(req.Slug)] = req.Slug
		return req.Slug, uuid.Nil, nil
	}
	if req.ID == uuid.Nil {
		return "", uuid.Nil, errors.New("storage location ID must not be Nil")
	}
	if known, ok := s.idToKey[req.ID]; ok {
		return known, uuid.Nil, nil
	}
	return req.ID.String(), req.ID, nil
}

func (s *Storage) openForClient(ctx context.Context, req storagebridge.BucketRequest) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("test storage is closed")
	}
	key, rawID, err := s.resolveLocationKeyLocked(req)
	if err != nil {
		return nil, err
	}
	b, err := s.getOrCreateBucketLocked(key, rawID)
	if err != nil {
		return nil, err
	}
	perm := storage.AccessPermission(req.Permission)
	s.opened = append(s.opened, StorageOpen{
		Location:   key,
		Permission: perm,
	})
	return newBorrowedBucket(b, perm == storage.AccessRead), nil
}

func (s *Storage) getOrCreateBucket(key string) (*blob.Bucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("test storage is closed")
	}
	if !storage.ValidLocationSlug(key) {
		return nil, fmt.Errorf("invalid storage location slug %q", key)
	}
	if entry, ok := s.buckets[key]; !ok || entry.rawID == uuid.Nil {
		s.idToKey[syntheticLocationID(key)] = key
	}
	return s.getOrCreateBucketLocked(key, uuid.Nil)
}

func (s *Storage) getOrCreateBucketLocked(key string, rawID uuid.UUID) (*blob.Bucket, error) {
	if !storage.ValidLocationSlug(key) {
		return nil, fmt.Errorf("invalid storage location key %q", key)
	}
	if entry, ok := s.buckets[key]; ok {
		if rawID != uuid.Nil {
			if entry.rawID == uuid.Nil {
				entry.rawID = rawID
			}
			s.idToKey[rawID] = key
		}
		return entry.bucket, nil
	}
	var (
		b   *blob.Bucket
		err error
	)
	if s.rootDir != "" {
		dir := filepath.Join(s.rootDir, key)
		if err := rejectSymlink(dir); err != nil {
			return nil, err
		}
		b, err = openLocalTestBucket(dir)
		if err != nil {
			return nil, err
		}
	} else {
		b = memblob.OpenBucket(nil)
	}
	s.buckets[key] = &managedBucket{bucket: b, owned: true, rawID: rawID}
	if rawID != uuid.Nil {
		s.idToKey[rawID] = key
	}
	return b, nil
}

type peekedBucket struct {
	bucket         *blob.Bucket
	closeAfterPeek bool
}

func (p peekedBucket) close() {
	if p.closeAfterPeek && p.bucket != nil {
		_ = p.bucket.Close()
	}
}

func (s *Storage) peekBucket(slug string) (peekedBucket, bool, error) {
	if !storage.ValidLocationSlug(slug) {
		return peekedBucket{}, false, fmt.Errorf("invalid storage location slug %q", slug)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return peekedBucket{}, false, errors.New("test storage is closed")
	}
	if entry, ok := s.buckets[slug]; ok {
		return peekedBucket{bucket: entry.bucket}, true, nil
	}
	if s.rootDir != "" {
		dir := filepath.Join(s.rootDir, slug)
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return peekedBucket{}, false, nil
			}
			return peekedBucket{}, false, fmt.Errorf("stat storage location %q directory: %w", slug, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return peekedBucket{}, false, fmt.Errorf("storage location %q directory must not be a symlink", slug)
		}
		if info.IsDir() {
			b, openErr := fileblob.OpenBucket(dir, &fileblob.Options{
				CreateDir: false,
				Metadata:  fileblob.MetadataDontWrite,
			})
			if openErr != nil {
				return peekedBucket{}, false, openErr
			}
			return peekedBucket{bucket: b, closeAfterPeek: true}, true, nil
		}
	}
	return peekedBucket{}, false, nil
}

func validateStorageDirPath(dir, label string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if !utf8.ValidString(dir) {
		return fmt.Errorf("%s must be valid UTF-8", label)
	}
	for i := range len(dir) {
		if dir[i] < 0x20 || dir[i] == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	return nil
}

func rejectSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("storage directory %q must not be a symlink", path)
	}
	return nil
}

func openLocalTestBucket(dir string) (*blob.Bucket, error) {
	return fileblob.OpenBucket(dir, &fileblob.Options{
		CreateDir:   true,
		DirFileMode: localStorageDirMode,
		Metadata:    fileblob.MetadataDontWrite,
	})
}
