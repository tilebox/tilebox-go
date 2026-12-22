package cache

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
)

const (
	// DefaultName is the name of the default job cache accessed via Default(ctx).
	DefaultName = "default"
	// DefaultURI is the default Tilebox Hosted Storage URI configured lazily on TaskRunner.
	DefaultURI = "tbx://default/cache"

	maxRelativePathBytes = 4096
)

var cacheNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type targetKind int

const (
	targetInvalid targetKind = iota
	targetURI
	targetLocationID
	targetLocalDir
	targetMemory
	targetBucket
)

// Option configures a cache Target.
type Option func(*Target)

// WithCodec sets a custom entry serializer for the cache. Defaults to DefaultCodec().
func WithCodec(codec Codec) Option {
	return func(t *Target) {
		t.codec = codec
		t.codecSet = true
	}
}

// Target describes a single job-scoped cache backend and codec.
// Construct a Target with URI, LocationID, LocalDir, Memory, or Bucket.
// Construction performs no network or filesystem I/O.
type Target struct {
	kind       targetKind
	uri        string
	locationID uuid.UUID
	localDir   string
	bucket     *blob.Bucket
	codec      Codec
	codecSet   bool
}

// URI configures a cache backed by a saved Tilebox Storage location URI
// ("tbx://<slug>" or "tbx://<slug>/<prefix>").
//
// Parameters:
//   - uri: Tilebox Storage URI naming a saved location and optional path prefix.
//
// Options:
//   - WithCodec: sets a custom entry serializer; defaults to DefaultCodec().
func URI(uri string, options ...Option) Target {
	return newTarget(Target{kind: targetURI, uri: uri}, options)
}

// LocationID configures a cache backed by a saved Tilebox Storage location UUID.
//
// Parameters:
//   - id: Non-nil UUID of a saved Tilebox Storage location.
//
// Options:
//   - WithCodec: sets a custom entry serializer; defaults to DefaultCodec().
func LocationID(id uuid.UUID, options ...Option) Target {
	return newTarget(Target{kind: targetLocationID, locationID: id}, options)
}

// LocalDir configures a cache backed by a local filesystem directory, created lazily on first access.
//
// Parameters:
//   - dir: Local filesystem directory path where job caches are stored.
//
// Options:
//   - WithCodec: sets a custom entry serializer; defaults to DefaultCodec().
func LocalDir(dir string, options ...Option) Target {
	return newTarget(Target{kind: targetLocalDir, localDir: dir}, options)
}

// Memory configures an in-memory cache isolated per job, useful for local development and tests.
//
// Options:
//   - WithCodec: sets a custom entry serializer; defaults to DefaultCodec().
func Memory(options ...Option) Target {
	return newTarget(Target{kind: targetMemory}, options)
}

// Bucket configures a cache backed by a caller-supplied Go Cloud *blob.Bucket.
// The runner borrows b without closing it when the runner shuts down.
//
// Parameters:
//   - b: Open Go Cloud bucket handle owned by the caller.
//
// Options:
//   - WithCodec: sets a custom entry serializer; defaults to DefaultCodec().
func Bucket(b *blob.Bucket, options ...Option) Target {
	return newTarget(Target{kind: targetBucket, bucket: b}, options)
}

func newTarget(t Target, options []Option) Target {
	for _, option := range options {
		if option != nil {
			option(&t)
		}
	}
	return t
}

func (t Target) validate() error {
	switch t.kind {
	case targetURI:
		_, prefix, err := storage.ParseTBXLocationURI(t.uri)
		if err != nil {
			return fmt.Errorf("invalid cache URI: %w", err)
		}
		if !utf8.ValidString(prefix) {
			return fmt.Errorf("invalid cache URI %q: decoded prefix must be valid UTF-8", t.uri)
		}
	case targetLocationID:
		if t.locationID == uuid.Nil {
			return errors.New("cache storage location UUID must not be Nil")
		}
	case targetLocalDir:
		if err := validateLocalDirPath(t.localDir, false); err != nil {
			return err
		}
	case targetMemory:
	case targetBucket:
		if t.bucket == nil {
			return errors.New("cache bucket must not be nil")
		}
	case targetInvalid:
		fallthrough
	default:
		return errors.New("cache target is empty; construct it with URI, LocationID, LocalDir, Memory, or Bucket")
	}

	if t.codecSet && t.codec == nil {
		return errors.New("cache codec must not be nil")
	}
	return nil
}

func (t Target) resolvedCodec() Codec {
	if t.codec != nil {
		return t.codec
	}
	return DefaultCodec()
}

func (t Target) resolvedPrefix() string {
	if t.kind != targetURI {
		return ""
	}
	_, uriPrefix, err := storage.ParseTBXLocationURI(t.uri)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(uriPrefix, "/")
}

func validateName(name string) error {
	if !cacheNamePattern.MatchString(name) {
		return fmt.Errorf("invalid cache name %q: expected 1-64 ASCII letters, digits, dots, underscores, or hyphens starting with a letter or digit", name)
	}
	return nil
}

func validateLocalDirPath(dir string, requireAbs bool) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("cache local directory must not be empty")
	}
	if !utf8.ValidString(dir) {
		return errors.New("cache local directory must be valid UTF-8")
	}
	for i := range len(dir) {
		if dir[i] < 0x20 || dir[i] == 0x7f {
			return errors.New("cache local directory must not contain control characters")
		}
	}
	if requireAbs && !filepath.IsAbs(dir) {
		return fmt.Errorf("storage location local path %q must be an absolute path", dir)
	}
	return nil
}

func validateRelativePath(path, label string) error {
	if path == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if len(path) > maxRelativePathBytes {
		return fmt.Errorf("invalid %s %q: exceeds %d bytes", label, path, maxRelativePathBytes)
	}
	if !utf8.ValidString(path) {
		return fmt.Errorf("invalid %s %q: must be valid UTF-8", label, path)
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") || strings.ContainsRune(path, '\\') {
		return fmt.Errorf("invalid %s %q: must be a clean relative POSIX path without leading or trailing '/'", label, path)
	}
	for i := range len(path) {
		if path[i] < 0x20 || path[i] == 0x7f {
			return fmt.Errorf("invalid %s %q: must not contain control characters", label, path)
		}
	}
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid %s %q: must not contain empty, '.', or '..' path segments", label, path)
		}
	}
	return nil
}

func validateListPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if trimmed == "" {
		return fmt.Errorf("invalid list prefix %q: must not start with '/'", prefix)
	}
	return validateRelativePath(trimmed, "list prefix")
}
