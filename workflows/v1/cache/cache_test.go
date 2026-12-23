package cache

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"
)

type sceneStats struct {
	SceneID     string  `json:"scene_id"`
	ValidPixels int     `json:"valid_pixels"`
	CloudCover  float64 `json:"cloud_cover"`
}

type reversingCodec struct{}

func (reversingCodec) Marshal(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	slices.Reverse(raw)
	return raw, nil
}

func (reversingCodec) Unmarshal(data []byte, dst any) error {
	copied := bytes.Clone(data)
	slices.Reverse(copied)
	return json.Unmarshal(copied, dst)
}

type mockBucketClient struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	fn     func(ctx context.Context, slug string, id *uuid.UUID, permission storage.AccessPermission) (*storage.AccessSession, error)
	once   sync.Once
	client *storage.Client
}

func (m *mockBucketClient) CreateStorageAccessSession(ctx context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	var id *uuid.UUID
	if req.GetId() != nil {
		u := req.GetId().AsUUID()
		id = &u
	}
	s, err := m.fn(ctx, req.GetSlug(), id, storage.AccessPermission(req.GetAccess()))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return accessSessionToProto(s), nil
}

func (m *mockBucketClient) OpenBucket(ctx context.Context, slug string, options ...storage.BucketOption) (*blob.Bucket, error) {
	return m.storageClient().OpenBucket(ctx, slug, options...)
}

func (m *mockBucketClient) OpenBucketByID(ctx context.Context, id uuid.UUID, options ...storage.BucketOption) (*blob.Bucket, error) {
	return m.storageClient().OpenBucketByID(ctx, id, options...)
}

func (m *mockBucketClient) storageClient() *storage.Client {
	m.once.Do(func() {
		server := connect.NewServer()
		workflowsv1connect.RegisterStorageLocationServiceHandler(server, m)
		m.client = storage.NewClient(client.New(client.WithTransport(connectinprocess.New(server))), storage.WithDisableTracing())
	})
	return m.client
}

func accessSessionToProto(s *storage.AccessSession) *workflowsv1.StorageAccessSession {
	if s == nil {
		return nil
	}
	b := workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(s.StorageLocationID),
	}
	if s.ExpiresAt != nil {
		b.ExpiresAt = timestamppb.New(*s.ExpiresAt)
	}
	if s.S3 != nil {
		b.S3 = workflowsv1.StorageS3Connection_builder{
			CredentialMode:  workflowsv1.StorageCredentialMode(s.S3.CredentialMode),
			Endpoint:        s.S3.Endpoint,
			Bucket:          s.S3.Bucket,
			Region:          s.S3.Region,
			ForcePathStyle:  s.S3.ForcePathStyle,
			RequesterPays:   s.S3.RequesterPays,
			AccessKeyId:     s.S3.AccessKeyID,
			SecretAccessKey: s.S3.SecretAccessKey,
			SessionToken:    s.S3.SessionToken,
		}.Build()
	}
	if s.Local != nil {
		b.Local = workflowsv1.StorageLocalConnection_builder{Path: s.Local.Path}.Build()
	}
	return b.Build()
}

func ulidUUID(t time.Time, randTail uint64) uuid.UUID {
	var id uuid.UUID
	var msBuf [8]byte
	binary.BigEndian.PutUint64(msBuf[:], uint64(t.UTC().UnixMilli()))
	copy(id[:6], msBuf[2:8])
	binary.BigEndian.PutUint64(id[8:], randTail)
	return id
}

func collectSeq[T any](t *testing.T, seq func(func(T, error) bool)) []T {
	t.Helper()
	var out []T
	for v, err := range seq {
		require.NoError(t, err)
		out = append(out, v)
	}
	return out
}

func requireSeqError[T any](t *testing.T, seq func(func(T, error) bool)) {
	t.Helper()
	var firstErr error
	var count int
	for _, err := range seq {
		count++
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	require.Positive(t, count, "expected iterator to yield an error, but it ended empty")
	require.Error(t, firstErr)
}

func TestDefaultCodec_RoundTripAndPythonWireParity(t *testing.T) {
	codec := DefaultCodec()

	t.Run("raw bytes use 0x01B prefix without JSON encoding", func(t *testing.T) {
		in := []byte{0x00, 0x01, 0xfe, 0xff, 'a', 'b'}
		wire, err := codec.Marshal(in)
		require.NoError(t, err)
		assert.Equal(t, append([]byte("\x01B"), in...), wire)

		var out []byte
		require.NoError(t, codec.Unmarshal(wire, &out))
		assert.Equal(t, in, out)

		// Mutating decoded bytes must not alias wire buffer.
		out[0] = 0x99
		assert.Equal(t, byte(0x00), wire[2])

		// Empty byte slice round-trips cleanly.
		emptyWire, err := codec.Marshal([]byte{})
		require.NoError(t, err)
		assert.Equal(t, []byte("\x01B"), emptyWire)
		var emptyOut []byte
		require.NoError(t, codec.Unmarshal(emptyWire, &emptyOut))
		assert.Empty(t, emptyOut)

		// Decoding into *any returns []byte copy.
		var anyOut any
		require.NoError(t, codec.Unmarshal(wire, &anyOut))
		assert.Equal(t, in, anyOut)
	})

	t.Run("struct uses 0x01J prefix matching Python msgspec JSON", func(t *testing.T) {
		in := sceneStats{SceneID: "S2A_123", ValidPixels: 128000, CloudCover: 0.125}
		wire, err := codec.Marshal(in)
		require.NoError(t, err)
		assert.True(t, bytes.HasPrefix(wire, []byte("\x01J")))

		// Decode a Python-written entry directly.
		pythonWire := []byte("\x01J{\"scene_id\":\"S2A_123\",\"valid_pixels\":128000,\"cloud_cover\":0.125}")
		var out sceneStats
		require.NoError(t, codec.Unmarshal(pythonWire, &out))
		assert.Equal(t, in, out)
	})

	t.Run("protobuf message matches Python base64-in-JSON format", func(t *testing.T) {
		in := workflowsv1.TaskIdentifier_builder{Name: "tile-42", Version: "v1.0"}.Build()
		wire, err := codec.Marshal(in)
		require.NoError(t, err)

		expectedProtoBytes, err := proto.Marshal(in)
		require.NoError(t, err)
		expectedWire := []byte("\x01J\"" + base64.StdEncoding.EncodeToString(expectedProtoBytes) + "\"")
		assert.Equal(t, expectedWire, wire)

		// Direct GetInto(&msg) destination.
		var direct workflowsv1.TaskIdentifier
		require.NoError(t, codec.Unmarshal(wire, &direct))
		assert.True(t, proto.Equal(in, &direct))

		// Pointer-to-pointer destination used by cache.Get[*workflowsv1.TaskIdentifier].
		var ptr *workflowsv1.TaskIdentifier
		require.NoError(t, codec.Unmarshal(wire, &ptr))
		assert.True(t, proto.Equal(in, ptr))

		// Typed-nil proto.Message round-trips as null into pointer destination.
		var nilProto *workflowsv1.TaskIdentifier
		nilWire, err := codec.Marshal(nilProto)
		require.NoError(t, err)
		assert.Equal(t, []byte("\x01Jnull"), nilWire)

		ptr = workflowsv1.TaskIdentifier_builder{Name: "non-empty", Version: "v1.0"}.Build()
		require.NoError(t, codec.Unmarshal(nilWire, &ptr))
		assert.Nil(t, ptr)
	})

	t.Run("codec mismatch and invalid destination errors", func(t *testing.T) {
		var dst sceneStats
		require.ErrorContains(t, codec.Unmarshal([]byte("\x01Ppickled"), &dst), "another codec")
		require.ErrorContains(t, codec.Unmarshal([]byte{0x01}, &dst), "truncated")
		require.ErrorContains(t, codec.Unmarshal([]byte("\x01Braw"), &dst), "cannot decode raw-bytes")
		require.ErrorContains(t, codec.Unmarshal([]byte("\x01J{}"), dst), "non-nil pointer")
		require.ErrorContains(t, codec.Unmarshal([]byte("\x01J{}"), nil), "non-nil pointer")

		// Reject JSON number arrays when decoding into proto.Message.
		var protoDst workflowsv1.TaskIdentifier
		require.ErrorContains(t, codec.Unmarshal([]byte("\x01J[8,1]"), &protoDst), "decode protobuf")

		// Reject protobuf values passed by value instead of pointer.
		_, err := codec.Marshal(workflowsv1.TaskIdentifier{})
		require.ErrorContains(t, err, "must be passed as a pointer")
	})
}

func TestTargetValidationAndRegistryCreation(t *testing.T) {
	locID := uuid.New()
	mem := memblob.OpenBucket(nil)
	defer func() { _ = mem.Close() }()

	// Lazy local dir must not be created at validation time.
	nonExistentDir := filepath.Join(t.TempDir(), "should-not-exist-yet")

	reg, err := NewRegistry(map[string]Target{
		DefaultName: URI("tbx://results/cache"),
		"root":      URI("tbx://results"),
		"by-id":     LocationID(locID),
		"local":     LocalDir(nonExistentDir),
		"mem":       Memory(WithCodec(reversingCodec{})),
		"borrowed":  Bucket(mem),
	}, nil)
	require.NoError(t, err)
	defer func() { _ = reg.Close() }()

	_, statErr := os.Stat(nonExistentDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	assert.Equal(t, []string{"borrowed", "by-id", DefaultName, "local", "mem", "root"}, reg.Names())

	invalidCases := []struct {
		name    string
		targets map[string]Target
		wantErr string
	}{
		{
			name:    "zero target",
			targets: map[string]Target{"default": {}},
			wantErr: "cache target is empty",
		},
		{
			name:    "invalid URI",
			targets: map[string]Target{"default": URI("s3://bucket/prefix")},
			wantErr: "invalid cache URI",
		},
		{
			name:    "invalid non-UTF-8 percent escape in URI prefix",
			targets: map[string]Target{"default": URI("tbx://default/%ff")},
			wantErr: "valid UTF-8",
		},
		{
			name:    "nil location UUID",
			targets: map[string]Target{"default": LocationID(uuid.Nil)},
			wantErr: "Nil",
		},
		{
			name:    "empty local dir",
			targets: map[string]Target{"default": LocalDir("   ")},
			wantErr: "local directory",
		},
		{
			name:    "nil bucket",
			targets: map[string]Target{"default": Bucket(nil)},
			wantErr: "bucket must not be nil",
		},
		{
			name:    "nil custom codec",
			targets: map[string]Target{"default": Memory(WithCodec(nil))},
			wantErr: "codec must not be nil",
		},
		{
			name:    "invalid cache name",
			targets: map[string]Target{"bad/name": Memory()},
			wantErr: "invalid cache name",
		},
		{
			name: "case-insensitive collision",
			targets: map[string]Target{
				"Scratch": Memory(),
				"scratch": Memory(),
			},
			wantErr: "differ only by case",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRegistry(tc.targets, nil)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCacheOperationsAcrossBackends(t *testing.T) {
	jobID := ulidUUID(time.Date(2026, 12, 22, 10, 30, 0, 0, time.UTC), 1)
	otherJobID := ulidUUID(time.Date(2026, 12, 22, 10, 30, 0, 0, time.UTC), 2)

	backends := []struct {
		name      string
		newTarget func(t *testing.T) (Target, *blob.Bucket)
	}{
		{
			name: "Memory",
			newTarget: func(t *testing.T) (Target, *blob.Bucket) {
				t.Helper()
				return Memory(), nil
			},
		},
		{
			name: "LocalDir",
			newTarget: func(t *testing.T) (Target, *blob.Bucket) {
				t.Helper()
				return LocalDir(filepath.Join(t.TempDir(), "cache")), nil
			},
		},
		{
			name: "BorrowedBucket",
			newTarget: func(t *testing.T) (Target, *blob.Bucket) {
				t.Helper()
				b := memblob.OpenBucket(nil)
				t.Cleanup(func() { _ = b.Close() })
				return Bucket(b), b
			},
		},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			ctx := t.Context()
			target, underlying := backend.newTarget(t)
			reg, err := NewRegistry(map[string]Target{DefaultName: target}, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, reg.Close()) }()

			c, err := reg.ForJob(jobID, DefaultName)
			require.NoError(t, err)
			other, err := reg.ForJob(otherJobID, DefaultName)
			require.NoError(t, err)

			// Missing key reads and empty group listings.
			_, err = Get[sceneStats](ctx, c, "missing")
			require.ErrorIs(t, err, ErrNotFound)
			exists, err := c.Exists(ctx, "missing")
			require.NoError(t, err)
			assert.False(t, exists)
			assert.Empty(t, collectSeq(t, c.Keys(ctx)))
			assert.Empty(t, collectSeq(t, c.Groups(ctx)))

			// Idempotent delete on missing key.
			require.NoError(t, c.Delete(ctx, "missing"))

			// Typed writes/reads on root and nested subgroups.
			require.NoError(t, c.Set(ctx, "mask", []byte{1, 2, 3}))
			mask, err := Get[[]byte](ctx, c, "mask")
			require.NoError(t, err)
			assert.Equal(t, []byte{1, 2, 3}, mask)

			protoIn := workflowsv1.TaskIdentifier_builder{Name: "scene-proto", Version: "v1.0"}.Build()
			require.NoError(t, c.Set(ctx, "proto", protoIn))
			protoOut, err := Get[*workflowsv1.TaskIdentifier](ctx, c, "proto")
			require.NoError(t, err)
			assert.True(t, proto.Equal(protoIn, protoOut))

			stats := Typed[sceneStats](c.Group("stats"))
			s1 := sceneStats{SceneID: "s1", ValidPixels: 100, CloudCover: 0.1}
			s2 := sceneStats{SceneID: "s2", ValidPixels: 250, CloudCover: 0.2}
			require.NoError(t, stats.Set(ctx, "s1", s1))
			require.NoError(t, stats.Set(ctx, "s2", s2))
			require.NoError(t, stats.Group("nested").Set(ctx, "s3", sceneStats{SceneID: "s3", ValidPixels: 50}))

			got1, err := stats.Get(ctx, "s1")
			require.NoError(t, err)
			assert.Equal(t, s1, got1)

			// Keys, Groups, and Items only list immediate entries / subgroups.
			assert.Equal(t, []string{"s1", "s2"}, collectSeq(t, stats.Keys(ctx)))
			assert.Equal(t, []string{"nested"}, collectSeq(t, stats.Groups(ctx)))
			items := collectSeq(t, stats.Items(ctx))
			assert.Equal(t, []Entry[sceneStats]{
				{Key: "s1", Value: s1},
				{Key: "s2", Value: s2},
			}, items)

			assert.Equal(t, []string{"mask", "proto"}, collectSeq(t, c.Keys(ctx)))
			assert.Equal(t, []string{"stats"}, collectSeq(t, c.Groups(ctx)))

			// Job isolation: other job sees none of jobID's keys.
			otherExists, err := other.Group("stats").Exists(ctx, "s1")
			require.NoError(t, err)
			assert.False(t, otherExists)

			// Raw bucket namespace stays isolated from entries and closing raw does not close shared bucket.
			raw, err := c.OpenBucket(ctx)
			require.NoError(t, err)
			require.NoError(t, raw.WriteAll(ctx, "tiles/z10.tif", []byte("TIFF"), nil))
			rawBytes, err := raw.ReadAll(ctx, "tiles/z10.tif")
			require.NoError(t, err)
			assert.Equal(t, []byte("TIFF"), rawBytes)
			require.NoError(t, raw.Close())

			// After closing raw, shared bucket must still work for entries and new raw handles.
			got2, err := stats.Get(ctx, "s2")
			require.NoError(t, err)
			assert.Equal(t, s2, got2)
			assert.Equal(t, []string{"mask", "proto"}, collectSeq(t, c.Keys(ctx)))
			assert.Equal(t, []string{"stats"}, collectSeq(t, c.Groups(ctx)))

			raw2, err := c.OpenBucket(ctx)
			require.NoError(t, err)
			defer func() { _ = raw2.Close() }()
			rawBytes2, err := raw2.ReadAll(ctx, "tiles/z10.tif")
			require.NoError(t, err)
			assert.Equal(t, []byte("TIFF"), rawBytes2)

			// Delete and repeat delete (idempotency).
			require.NoError(t, stats.Delete(ctx, "s1"))
			require.NoError(t, stats.Delete(ctx, "s1"))
			exists, err = stats.Exists(ctx, "s1")
			require.NoError(t, err)
			assert.False(t, exists)

			// Exact key layout verification against underlying bucket.
			if underlying != nil {
				expectedEntryKey := fmt.Sprintf("20261222/%s/default/entries/stats/s2", jobID)
				expectedRawKey := fmt.Sprintf("20261222/%s/default/raw/tiles/z10.tif", jobID)

				ok, err := underlying.Exists(ctx, expectedEntryKey)
				require.NoError(t, err)
				assert.True(t, ok, "expected entry at %s", expectedEntryKey)

				ok, err = underlying.Exists(ctx, expectedRawKey)
				require.NoError(t, err)
				assert.True(t, ok, "expected raw object at %s", expectedRawKey)
			}
		})
	}
}

func TestLocalDirNoSidecarFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local-cache")
	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 7)

	reg, err := NewRegistry(map[string]Target{DefaultName: LocalDir(dir)}, nil)
	require.NoError(t, err)
	defer func() { _ = reg.Close() }()

	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)
	require.NoError(t, c.Group("stats").Set(t.Context(), "s1", sceneStats{SceneID: "s1", ValidPixels: 42}))

	var files []string
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			rel, relErr := filepath.Rel(dir, path)
			require.NoError(t, relErr)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	require.NoError(t, err)

	expected := fmt.Sprintf("20261222/%s/default/entries/stats/s1", jobID)
	assert.Equal(t, []string{expected}, files, "local cache must not write .attrs sidecar files")
}

func TestLocationLocalFallbackAndCloudLazyOpen(t *testing.T) {
	t.Run("tbx URI pointing to local storage location opens fileblob in one RPC", func(t *testing.T) {
		localDir := filepath.Join(t.TempDir(), "loc-root")
		locID := uuid.New()
		var calls atomic.Int32

		client := &mockBucketClient{
			fn: func(_ context.Context, slug string, _ *uuid.UUID, permission storage.AccessPermission) (*storage.AccessSession, error) {
				calls.Add(1)
				assert.Equal(t, "local-cache", slug)
				assert.Equal(t, storage.AccessReadWrite, permission)
				return &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: localDir},
				}, nil
			},
		}

		reg, err := NewRegistry(map[string]Target{DefaultName: URI("tbx://local-cache/sub")}, client)
		require.NoError(t, err)
		defer func() { require.NoError(t, reg.Close()) }()

		// No RPC before first cache I/O.
		assert.Zero(t, calls.Load())

		jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 9)
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(t, err)
		assert.Zero(t, calls.Load())

		require.NoError(t, c.Set(t.Context(), "k", "hello"))
		assert.Equal(t, int32(1), calls.Load())

		got, err := Get[string](t.Context(), c, "k")
		require.NoError(t, err)
		assert.Equal(t, "hello", got)
		assert.Equal(t, int32(1), calls.Load())

		// Verify file landed under sub/<YYYYMMDD>/<job_id>/default/entries/k.
		diskPath := filepath.Join(localDir, "sub", "20261222", jobID.String(), "default", "entries", "k")
		raw, err := os.ReadFile(diskPath)
		require.NoError(t, err)
		assert.Equal(t, []byte("\x01J\"hello\""), raw)
	})

	t.Run("transient open failure retries cleanly on next call", func(t *testing.T) {
		localDir := filepath.Join(t.TempDir(), "retry-root")
		locID := uuid.New()
		var calls atomic.Int32

		client := &mockBucketClient{
			fn: func(_ context.Context, _ string, _ *uuid.UUID, _ storage.AccessPermission) (*storage.AccessSession, error) {
				if calls.Add(1) == 1 {
					return nil, errors.New("transient backend error")
				}
				return &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: localDir},
				}, nil
			},
		}

		reg, err := NewRegistry(map[string]Target{DefaultName: LocationID(locID)}, client)
		require.NoError(t, err)
		defer func() { require.NoError(t, reg.Close()) }()

		jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 10)
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(t, err)

		require.ErrorContains(t, c.Set(t.Context(), "k", "v"), "transient backend error")
		require.NoError(t, c.Set(t.Context(), "k", "v"))
		assert.Equal(t, int32(2), calls.Load())
	})

	t.Run("tbx URI cloud S3 location requests AccessReadWrite and puts under expected key", func(t *testing.T) {
		var gotPath string
		var gotBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				gotPath = r.URL.Path
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		locID := uuid.New()
		client := &mockBucketClient{
			fn: func(_ context.Context, slug string, _ *uuid.UUID, permission storage.AccessPermission) (*storage.AccessSession, error) {
				assert.Equal(t, "default", slug)
				assert.Equal(t, storage.AccessReadWrite, permission)
				return &storage.AccessSession{
					StorageLocationID: locID,
					ExpiresAt:         new(time.Now().Add(time.Hour)),
					S3: &storage.StorageS3Connection{
						CredentialMode:  storage.CredentialTileboxManaged,
						Endpoint:        server.URL,
						Bucket:          "hosted-bucket",
						Region:          "auto",
						ForcePathStyle:  true,
						AccessKeyID:     "test-ak",
						SecretAccessKey: "test-sk",
					},
				}, nil
			},
		}

		reg, err := NewRegistry(map[string]Target{DefaultName: URI(DefaultURI)}, client)
		require.NoError(t, err)
		defer func() { require.NoError(t, reg.Close()) }()

		jobID := ulidUUID(time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC), 11)
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(t, err)

		require.NoError(t, c.Group("stats").Set(t.Context(), "tile-1", sceneStats{SceneID: "tile-1", ValidPixels: 7}))
		expectedPath := fmt.Sprintf("/hosted-bucket/cache/20261222/%s/default/entries/stats/tile-1", jobID)
		assert.Equal(t, expectedPath, gotPath)
		assert.True(t, bytes.HasPrefix(gotBody, []byte("\x01J")))
	})
}

func TestCustomCodecAndCloseOwnership(t *testing.T) {
	borrowed := memblob.OpenBucket(nil)
	defer func() { _ = borrowed.Close() }()

	reg, err := NewRegistry(map[string]Target{
		DefaultName: Bucket(borrowed, WithCodec(reversingCodec{})),
	}, nil)
	require.NoError(t, err)

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 12)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)

	require.NoError(t, c.Set(t.Context(), "k", map[string]int{"a": 1}))
	got, err := Get[map[string]int](t.Context(), c, "k")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"a": 1}, got)

	// Closing registry is idempotent, rejects subsequent cache ops, and does NOT close borrowed bucket.
	require.NoError(t, reg.Close())
	require.NoError(t, reg.Close())

	require.ErrorContains(t, c.Set(t.Context(), "k2", 1), "closed")
	require.NoError(t, borrowed.WriteAll(t.Context(), "still-open", []byte("ok"), nil))
}

func TestInvalidPathsAndStickyGroupErrors(t *testing.T) {
	reg, err := NewRegistry(map[string]Target{DefaultName: Memory()}, nil)
	require.NoError(t, err)
	defer func() { _ = reg.Close() }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 13)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)

	badPaths := []string{
		"",
		"/leading",
		"trailing/",
		"a//b",
		".",
		"..",
		"a/../b",
		"a/./b",
		"back\\slash",
		"ctrl\x00char",
		"ctrl\nchar",
	}

	for _, bad := range badPaths {
		require.Error(t, c.Set(t.Context(), bad, "v"), "expected error for key %q", bad)
		_, err := Get[string](t.Context(), c, bad)
		require.Error(t, err, "expected error for key %q", bad)

		badGroup := c.Group(bad)
		require.Error(t, badGroup.Set(t.Context(), "valid", "v"), "expected sticky error for group %q", bad)
		require.Error(t, badGroup.Group("child").Set(t.Context(), "valid", "v"), "expected propagated error for group %q", bad)
		requireSeqError(t, badGroup.Keys(t.Context()))
		requireSeqError(t, badGroup.Groups(t.Context()))
	}
}

func TestConcurrencyAndMemoryLRU(t *testing.T) {
	localDir := filepath.Join(t.TempDir(), "concurrent")
	reg, err := NewRegistry(map[string]Target{
		DefaultName: LocalDir(localDir),
		"mem":       Memory(),
	}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reg.Close()) }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 14)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)

	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("item-%02d", idx)
			stats := Typed[sceneStats](c.Group("stats"))
			if err := stats.Set(t.Context(), key, sceneStats{SceneID: key, ValidPixels: idx}); err != nil {
				errs <- err
				return
			}
			got, err := stats.Get(t.Context(), key)
			if err != nil {
				errs <- err
				return
			}
			if got.ValidPixels != idx {
				errs <- fmt.Errorf("unexpected ValidPixels: got %d, want %d", got.ValidPixels, idx)
				return
			}

			raw, err := c.OpenBucket(t.Context())
			if err != nil {
				errs <- err
				return
			}
			if err := raw.WriteAll(t.Context(), key+".bin", []byte(key), nil); err != nil {
				_ = raw.Close()
				errs <- err
				return
			}
			if err := raw.Close(); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Len(t, collectSeq(t, c.Group("stats").Keys(t.Context())), workers)

	// Memory pool evicts oldest job beyond maxMemoryJobs.
	firstJob := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 100)
	firstView, err := reg.ForJob(firstJob, "mem")
	require.NoError(t, err)
	require.NoError(t, firstView.Set(t.Context(), "k", "first"))

	for i := range maxMemoryJobs {
		nextJob := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), uint64(200+i))
		nextView, err := reg.ForJob(nextJob, "mem")
		require.NoError(t, err)
		require.NoError(t, nextView.Set(t.Context(), "k", i))
	}

	exists, err := firstView.Exists(t.Context(), "k")
	require.NoError(t, err)
	assert.False(t, exists, "oldest memory job should be evicted after exceeding maxMemoryJobs")
}

func TestContextHelpers(t *testing.T) {
	_, err := Default(t.Context())
	require.ErrorContains(t, err, "without task execution context")

	_, err = Names(t.Context())
	require.ErrorContains(t, err, "without task execution context")

	reg, err := NewRegistry(map[string]Target{"scratch": Memory()}, nil)
	require.NoError(t, err)
	defer func() { _ = reg.Close() }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 15)
	ctx := WithRegistry(t.Context(), jobID, reg)

	_, err = Default(ctx)
	require.ErrorIs(t, err, ErrNoCache)

	_, err = Named(ctx, "missing")
	require.ErrorIs(t, err, ErrNoCache)

	scratch, err := Named(ctx, "scratch")
	require.NoError(t, err)
	require.NoError(t, scratch.Set(ctx, "a", 123))

	names, err := Names(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"scratch"}, names)
}

func TestProperties_StatefulModelAndCodecRoundTrip(t *testing.T) {
	segGen := rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9._-]{0,12}`)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := t.Context()
		reg, err := NewRegistry(map[string]Target{DefaultName: Memory()}, nil)
		require.NoError(rt, err)
		defer func() { _ = reg.Close() }()

		jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), rapid.Uint64().Draw(rt, "tail"))
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(rt, err)
		typed := Typed[sceneStats](c.Group("model"))

		model := make(map[string]sceneStats)
		steps := rapid.IntRange(1, 30).Draw(rt, "steps")
		for range steps {
			op := rapid.IntRange(0, 4).Draw(rt, "op")
			key := segGen.Draw(rt, "key")
			switch op {
			case 0: // Set
				val := sceneStats{
					SceneID:     rapid.String().Draw(rt, "scene_id"),
					ValidPixels: rapid.Int().Draw(rt, "pixels"),
					CloudCover:  rapid.Float64Range(0, 1).Draw(rt, "cloud"),
				}
				require.NoError(rt, typed.Set(ctx, key, val))
				model[key] = val
			case 1: // Get
				got, err := typed.Get(ctx, key)
				want, exists := model[key]
				if exists {
					require.NoError(rt, err)
					assert.Equal(rt, want, got)
				} else {
					require.ErrorIs(rt, err, ErrNotFound)
				}
			case 2: // Exists
				got, err := typed.Exists(ctx, key)
				require.NoError(rt, err)
				_, exists := model[key]
				assert.Equal(rt, exists, got)
			case 3: // Delete (idempotent)
				require.NoError(rt, typed.Delete(ctx, key))
				delete(model, key)
			case 4: // Keys parity with model
				gotKeys := make([]string, 0, len(model))
				for k, err := range typed.Keys(ctx) {
					require.NoError(rt, err)
					gotKeys = append(gotKeys, k)
				}
				wantKeys := make([]string, 0, len(model))
				for k := range model {
					wantKeys = append(wantKeys, k)
				}
				slices.Sort(wantKeys)
				slices.Sort(gotKeys)
				assert.Equal(rt, wantKeys, gotKeys)
			}
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOf(rapid.Byte()).Draw(rt, "bytes")
		wire, err := DefaultCodec().Marshal(raw)
		require.NoError(rt, err)
		var out []byte
		require.NoError(rt, DefaultCodec().Unmarshal(wire, &out))
		if len(raw) == 0 {
			assert.Empty(rt, out)
		} else {
			assert.Equal(rt, raw, out)
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		s := rapid.String().Draw(rt, "arbitrary_path")
		err := validateRelativePath(s, "key")
		hasForbidden := s == "" ||
			len(s) > maxRelativePathBytes ||
			!utf8.ValidString(s) ||
			strings.HasPrefix(s, "/") ||
			strings.HasSuffix(s, "/") ||
			strings.ContainsRune(s, '\\') ||
			strings.Contains(s, "//")
		if !hasForbidden {
			for i := range len(s) {
				if s[i] < 0x20 || s[i] == 0x7f {
					hasForbidden = true
					break
				}
			}
		}
		if !hasForbidden {
			for seg := range strings.SplitSeq(s, "/") {
				if seg == "." || seg == ".." {
					hasForbidden = true
					break
				}
			}
		}
		if hasForbidden {
			assert.Error(rt, err)
		} else {
			assert.NoError(rt, err)
		}
	})
}

func TestOpenBucketConfinementAndEscapeBlocking(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "scoped")
	reg, err := NewRegistry(map[string]Target{DefaultName: LocalDir(dir)}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reg.Close()) }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 50)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)

	require.NoError(t, c.Set(ctx, "secret-entry", "val"))
	raw, err := c.OpenBucket(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, raw.Close()) }()

	require.NoError(t, raw.WriteAll(ctx, "ok/file.bin", []byte("ok"), nil))

	// Escape via As must fail.
	var anyPtr any
	assert.False(t, raw.As(&anyPtr))

	// Key traversal / empty / absolute keys must be rejected.
	for _, badKey := range []string{"", ".", "..", "../entries/secret-entry", "/abs", "a//b", "a\\b"} {
		require.Error(t, raw.WriteAll(ctx, badKey, []byte("x"), nil), "WriteAll should reject %q", badKey)
		_, readErr := raw.ReadAll(ctx, badKey)
		require.Error(t, readErr, "ReadAll should reject %q", badKey)
		require.Error(t, raw.Delete(ctx, badKey), "Delete should reject %q", badKey)
		require.Error(t, raw.Copy(ctx, badKey, "ok/file.bin", nil), "Copy dst should reject %q", badKey)
		require.Error(t, raw.Copy(ctx, "ok/dst.bin", badKey, nil), "Copy src should reject %q", badKey)
	}

	// List prefix escape must be rejected.
	iter := raw.List(&blob.ListOptions{Prefix: "../../"})
	_, listErr := iter.Next(ctx)
	require.Error(t, listErr)

	// Valid List with prefix and trailing slash works and strips job raw prefix.
	iter = raw.List(&blob.ListOptions{Prefix: "ok/"})
	obj, err := iter.Next(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ok/file.bin", obj.Key)

	// Before* callbacks must be rejected.
	noopHook := func(func(any) bool) error { return nil }
	w, err := raw.NewWriter(ctx, "ok/w.bin", &blob.WriterOptions{BeforeWrite: noopHook})
	if err == nil {
		err = w.Close()
	}
	require.ErrorContains(t, err, "BeforeWrite")
	_, err = raw.NewReader(ctx, "ok/file.bin", &blob.ReaderOptions{BeforeRead: noopHook})
	require.ErrorContains(t, err, "BeforeRead")
	require.ErrorContains(t, raw.Copy(ctx, "ok/c.bin", "ok/file.bin", &blob.CopyOptions{BeforeCopy: noopHook}), "BeforeCopy")
	require.ErrorContains(t, raw.DeleteWithOptions(ctx, "ok/file.bin", &blob.DeleteOptions{BeforeDelete: noopHook}), "BeforeDelete")
	iter = raw.List(&blob.ListOptions{BeforeList: noopHook})
	_, err = iter.Next(ctx)
	require.ErrorContains(t, err, "BeforeList")

	// LocalDir ENOTDIR parity: querying child under an existing file entry treats it as missing.
	require.NoError(t, c.Set(ctx, "leaf", 1))
	exists, err := c.Exists(ctx, "leaf/child")
	require.NoError(t, err)
	assert.False(t, exists)
	_, err = Get[int](ctx, c, "leaf/child")
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, c.Delete(ctx, "leaf/child"))
}

func TestNilAndZeroReceiversDoNotPanic(t *testing.T) {
	ctx := t.Context()

	var nilCache *Cache
	var nilGroup *Group
	var nilTyped *TypedGroup[string]
	zeroCache := &Cache{}
	zeroGroup := &Group{}

	for _, s := range []Store{nil, nilCache, nilGroup, zeroCache, zeroGroup} {
		_, err := Get[string](ctx, s, "k")
		require.Error(t, err)
		tg := Typed[string](s)
		require.Error(t, tg.Set(ctx, "k", "v"))
		_, err = tg.Get(ctx, "k")
		require.Error(t, err)
		_, err = tg.Exists(ctx, "k")
		require.Error(t, err)
		require.Error(t, tg.Delete(ctx, "k"))
		requireSeqError(t, tg.Keys(ctx))
		requireSeqError(t, tg.Groups(ctx))
		requireSeqError(t, tg.Items(ctx))
	}

	_, err := nilCache.OpenBucket(ctx)
	require.Error(t, err)
	_, err = zeroCache.OpenBucket(ctx)
	require.Error(t, err)

	require.Error(t, nilTyped.Set(ctx, "k", "v"))
	_, err = nilTyped.Get(ctx, "k")
	require.Error(t, err)
	require.Error(t, nilTyped.Group("sub").Set(ctx, "k", "v"))
}

func TestLocationSessionValidationAndSingleflightClose(t *testing.T) {
	locID := uuid.New()
	otherID := uuid.New()

	t.Run("malformed local sessions are rejected instead of falling back to fileblob", func(t *testing.T) {
		validDir := filepath.Join(t.TempDir(), "should-not-open")
		cases := []struct {
			name    string
			target  Target
			session *storage.AccessSession
		}{
			{
				name:   "nil location ID",
				target: URI("tbx://loc"),
				session: &storage.AccessSession{
					StorageLocationID: uuid.Nil,
					Local:             &storage.StorageLocalConnection{Path: validDir},
				},
			},
			{
				name:   "mismatched location ID",
				target: LocationID(locID),
				session: &storage.AccessSession{
					StorageLocationID: otherID,
					Local:             &storage.StorageLocalConnection{Path: validDir},
				},
			},
			{
				name:   "ambiguous S3 and Local session",
				target: URI("tbx://loc"),
				session: &storage.AccessSession{
					StorageLocationID: locID,
					S3:                &storage.StorageS3Connection{CredentialMode: storage.CredentialAnonymous, Endpoint: "https://example.com", Bucket: "b", Region: "us-east-1"},
					Local:             &storage.StorageLocalConnection{Path: validDir},
				},
			},
			{
				name:   "relative local path",
				target: URI("tbx://loc"),
				session: &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: "relative/path"},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &mockBucketClient{
					fn: func(_ context.Context, _ string, _ *uuid.UUID, _ storage.AccessPermission) (*storage.AccessSession, error) {
						return tc.session, nil
					},
				}
				reg, err := NewRegistry(map[string]Target{DefaultName: tc.target}, client)
				require.NoError(t, err)
				defer func() { _ = reg.Close() }()

				jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 60)
				c, err := reg.ForJob(jobID, DefaultName)
				require.NoError(t, err)
				require.Error(t, c.Set(t.Context(), "k", "v"))
				_, statErr := os.Stat(validDir)
				require.ErrorIs(t, statErr, os.ErrNotExist)
			})
		}
	})

	t.Run("Close does not block on in-flight open and rejects late opened bucket", func(t *testing.T) {
		openStarted := make(chan struct{})
		releaseOpen := make(chan struct{})
		dir := filepath.Join(t.TempDir(), "slow-open")

		client := &mockBucketClient{
			fn: func(_ context.Context, _ string, _ *uuid.UUID, _ storage.AccessPermission) (*storage.AccessSession, error) {
				close(openStarted)
				<-releaseOpen
				return &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: dir},
				}, nil
			},
		}

		reg, err := NewRegistry(map[string]Target{DefaultName: URI("tbx://slow")}, client)
		require.NoError(t, err)

		jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 61)
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(t, err)

		setErrCh := make(chan error, 1)
		go func() {
			setErrCh <- c.Set(t.Context(), "k", "v")
		}()

		<-openStarted
		// Close must return immediately while openBackend is blocked.
		require.NoError(t, reg.Close())
		close(releaseOpen)

		require.ErrorContains(t, <-setErrCh, "closed")
	})

	t.Run("canceled singleflight leader hands off to live waiting follower", func(t *testing.T) {
		firstStarted := make(chan struct{})
		dir := filepath.Join(t.TempDir(), "handover")
		var calls atomic.Int32

		client := &mockBucketClient{
			fn: func(ctx context.Context, _ string, _ *uuid.UUID, _ storage.AccessPermission) (*storage.AccessSession, error) {
				if calls.Add(1) == 1 {
					close(firstStarted)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &storage.AccessSession{
					StorageLocationID: locID,
					Local:             &storage.StorageLocalConnection{Path: dir},
				}, nil
			},
		}

		reg, err := NewRegistry(map[string]Target{DefaultName: URI("tbx://handover")}, client)
		require.NoError(t, err)
		defer func() { require.NoError(t, reg.Close()) }()

		jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 62)
		c, err := reg.ForJob(jobID, DefaultName)
		require.NoError(t, err)

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		leaderErrCh := make(chan error, 1)
		go func() {
			leaderErrCh <- c.Set(leaderCtx, "leader-key", "v1")
		}()

		<-firstStarted
		followerErrCh := make(chan error, 1)
		go func() {
			followerErrCh <- c.Set(t.Context(), "follower-key", "v2")
		}()

		// Give the follower a moment to attach to the in-flight pendingOpen, then cancel the leader.
		time.Sleep(20 * time.Millisecond)
		cancelLeader()

		require.ErrorIs(t, <-leaderErrCh, context.Canceled)
		require.NoError(t, <-followerErrCh)
		assert.Equal(t, int32(2), calls.Load())

		got, err := Get[string](t.Context(), c, "follower-key")
		require.NoError(t, err)
		assert.Equal(t, "v2", got)
	})
}

func TestListPropagatesNotFoundAndAccessDenied(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		errorCode  string
	}{
		{name: "404 NoSuchBucket", statusCode: http.StatusNotFound, errorCode: "NoSuchBucket"},
		{name: "403 AccessDenied", statusCode: http.StatusForbidden, errorCode: "AccessDenied"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.statusCode)
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, tc.errorCode, tc.errorCode)
			}))
			defer server.Close()

			locID := uuid.New()
			client := &mockBucketClient{
				fn: func(_ context.Context, _ string, _ *uuid.UUID, _ storage.AccessPermission) (*storage.AccessSession, error) {
					return &storage.AccessSession{
						StorageLocationID: locID,
						ExpiresAt:         new(time.Now().Add(time.Hour)),
						S3: &storage.StorageS3Connection{
							CredentialMode:  storage.CredentialTileboxManaged,
							Endpoint:        server.URL,
							Bucket:          "missing-bucket",
							Region:          "us-east-1",
							ForcePathStyle:  true,
							AccessKeyID:     "test-ak",
							SecretAccessKey: "test-sk",
						},
					}, nil
				},
			}

			reg, err := NewRegistry(map[string]Target{DefaultName: URI("tbx://missing/cache")}, client)
			require.NoError(t, err)
			defer func() { require.NoError(t, reg.Close()) }()

			jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 70)
			c, err := reg.ForJob(jobID, DefaultName)
			require.NoError(t, err)

			requireSeqError(t, c.Keys(t.Context()))
			requireSeqError(t, c.Groups(t.Context()))
		})
	}
}

func TestLocalDirDeleteSubgroupNameIsNoOp(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "local-delete-dir")
	reg, err := NewRegistry(map[string]Target{DefaultName: LocalDir(dir)}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reg.Close()) }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 71)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)

	// Non-empty subgroup: deleting its name at parent level must be a no-op and keep entries intact.
	require.NoError(t, c.Group("stats").Set(ctx, "s1", sceneStats{SceneID: "s1", ValidPixels: 10}))
	require.NoError(t, c.Delete(ctx, "stats"))

	got, err := Get[sceneStats](ctx, c.Group("stats"), "s1")
	require.NoError(t, err)
	assert.Equal(t, 10, got.ValidPixels)

	// Empty subgroup directory on disk: deleting its name must be a no-op and must not rmdir it.
	emptyGroupDir := filepath.Join(dir, "20261222", jobID.String(), DefaultName, "entries", "empty-sub")
	require.NoError(t, os.MkdirAll(emptyGroupDir, 0o700))
	require.NoError(t, c.Delete(ctx, "empty-sub"))
	info, statErr := os.Stat(emptyGroupDir)
	require.NoError(t, statErr)
	assert.True(t, info.IsDir())

	// Caller-supplied fileblob bucket via cache.Bucket(...) must also preserve empty subgroup directories.
	borrowedDir := filepath.Join(t.TempDir(), "borrowed-fileblob")
	borrowedBucket, err := openLocalCacheBucket(borrowedDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, borrowedBucket.Close()) }()

	borrowedReg, err := NewRegistry(map[string]Target{DefaultName: Bucket(borrowedBucket)}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, borrowedReg.Close()) }()

	bc, err := borrowedReg.ForJob(jobID, DefaultName)
	require.NoError(t, err)
	borrowedEmptyDir := filepath.Join(borrowedDir, "20261222", jobID.String(), DefaultName, "entries", "empty-sub")
	require.NoError(t, os.MkdirAll(borrowedEmptyDir, 0o700))
	require.NoError(t, bc.Delete(ctx, "empty-sub"))
	info, statErr = os.Stat(borrowedEmptyDir)
	require.NoError(t, statErr)
	assert.True(t, info.IsDir())
}

func TestLocalDirConcurrentSetAndKeysNoTempPollution(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "local-concurrent-keys")
	reg, err := NewRegistry(map[string]Target{DefaultName: LocalDir(dir)}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reg.Close()) }()

	jobID := ulidUUID(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), 72)
	c, err := reg.ForJob(jobID, DefaultName)
	require.NoError(t, err)
	group := c.Group("stats")

	const writers = 6
	const writesPerWriter = 15
	stopReaders := make(chan struct{})
	errCh := make(chan error, writers+4)

	var readerWG sync.WaitGroup
	for range 3 {
		readerWG.Go(func() {
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				for key, iterErr := range group.Keys(ctx) {
					if iterErr != nil {
						errCh <- iterErr
						return
					}
					if strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".tmp") {
						errCh <- fmt.Errorf("unexpected temp file leaked into Keys: %q", key)
						return
					}
				}
			}
		})
	}

	var writerWG sync.WaitGroup
	for w := range writers {
		writerWG.Go(func() {
			for i := range writesPerWriter {
				key := fmt.Sprintf("w%d-k%02d", w, i)
				if setErr := group.Set(ctx, key, sceneStats{SceneID: key, ValidPixels: i}); setErr != nil {
					errCh <- setErr
					return
				}
			}
		})
	}

	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Len(t, collectSeq(t, group.Keys(ctx)), writers*writesPerWriter)
}

func TestJobDateSegmentEdgeCases(t *testing.T) {
	assert.Equal(t, "19700101", jobDateSegment(uuid.Nil))
	assert.Equal(t, "20261222", jobDateSegment(ulidUUID(time.Date(2026, 12, 22, 23, 59, 59, 0, time.UTC), 1)))
	assert.Equal(t, "99991231", jobDateSegment(ulidUUID(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), 2)))

	// Boundary right above year 9999 and max 48-bit timestamp both fall back to "00000000".
	year10000 := ulidUUID(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), 3)
	assert.Equal(t, "00000000", jobDateSegment(year10000))

	maxTS := uuid.UUID{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	assert.Equal(t, "00000000", jobDateSegment(maxTS))
}
