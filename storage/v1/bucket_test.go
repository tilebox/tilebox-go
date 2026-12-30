package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
	"gocloud.dev/blob"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var bucketTestLocationID = uuid.MustParse("54719a35-c5fc-4860-9434-1962f098d387")

type locationClient struct {
	issue func(context.Context, any, AccessPermission) (*AccessSession, error)
}

func (c *locationClient) CreateAccessSession(ctx context.Context, slug string, p AccessPermission) (*AccessSession, error) {
	return c.issue(ctx, slug, p)
}

func (c *locationClient) CreateAccessSessionByID(ctx context.Context, id uuid.UUID, p AccessPermission) (*AccessSession, error) {
	return c.issue(ctx, id, p)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestLocalBucketDeclined(t *testing.T) {
	c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) {
		return &AccessSession{StorageLocationID: bucketTestLocationID, Local: &StorageLocalConnection{Path: "/example"}}, nil
	}}
	b, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "directory"}, []BucketOption{WithWriteAccess()})
	var localErr *LocalLocationError
	require.ErrorAs(t, err, &localErr)
	assert.Equal(t, "/example", localErr.Path)
	require.Nil(t, b)
	b, err = openBucket(t.Context(), c, nil, sessionSelector{id: bucketTestLocationID, byID: true}, nil)
	require.ErrorContains(t, err, "os.OpenRoot")
	require.Nil(t, b)
}

func TestUnregisteredDriversReturnActionableError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		session    *AccessSession
		wantImport string
	}{
		{
			name: "gcs without blank import",
			session: &AccessSession{
				StorageLocationID: bucketTestLocationID,
				GCS:               &StorageGCSConnection{CredentialMode: CredentialAnonymous, Bucket: "images"},
			},
			wantImport: `github.com/tilebox/tilebox-go/storage/v1/gcs`,
		},
		{
			name: "azure without blank import",
			session: &AccessSession{
				StorageLocationID: bucketTestLocationID,
				Azure:             &StorageAzureConnection{CredentialMode: CredentialAnonymous, AccountName: "account", Container: "images", Endpoint: "https://account.blob.core.windows.net"},
			},
			wantImport: `github.com/tilebox/tilebox-go/storage/v1/azure`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) {
				return tc.session, nil
			}}
			b, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "loc"}, nil)
			require.ErrorIs(t, err, ErrDriverNotRegistered)
			require.ErrorContains(t, err, tc.wantImport)
			assert.Nil(t, b)
		})
	}
}

func s3Grant(endpoint, key string, lifetime time.Duration) *AccessSession {
	return &AccessSession{
		StorageLocationID: bucketTestLocationID,
		ExpiresAt:         new(time.Now().Add(lifetime)),
		S3: &StorageS3Connection{
			CredentialMode:  CredentialTileboxManaged,
			Endpoint:        endpoint,
			Bucket:          "images",
			Region:          "auto",
			ForcePathStyle:  true,
			AccessKeyID:     key,
			SecretAccessKey: "secret",
			SessionToken:    "token",
		},
	}
}

func TestAWSRequesterPays(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "client")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-only")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, tc := range []struct {
		name      string
		enabled   bool
		mode      CredentialMode
		temporary bool
	}{
		{"default", false, CredentialClientManaged, false},
		{"client", true, CredentialClientManaged, false},
		{"static", true, CredentialTileboxManaged, false},
		{"role", true, CredentialTileboxManaged, true},
		{"anonymous", false, CredentialAnonymous, false},
		{"anonymous requester pays", true, CredentialAnonymous, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &locationClient{}
			calls := 0
			c.issue = func(context.Context, any, AccessPermission) (*AccessSession, error) {
				calls++
				s := &AccessSession{
					StorageLocationID: bucketTestLocationID,
					S3:                &StorageS3Connection{CredentialMode: tc.mode, Bucket: "images", Region: "eusc-de-east-1", Endpoint: "https://session.example.test", RequesterPays: tc.enabled},
				}
				if tc.mode == CredentialTileboxManaged {
					s.S3.AccessKeyID, s.S3.SecretAccessKey = "static", "fixture"
				}
				if tc.temporary {
					s.ExpiresAt = new(time.Now().Add(time.Hour))
					s.S3.SessionToken = "role-token"
					s.S3.AccessKeyID = "renewed"
					if calls == 1 {
						s.ExpiresAt = new(time.Now().Add(-time.Minute))
						s.S3.AccessKeyID = "expired"
					}
				}
				return s, nil
			}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			requests := 0
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				assert.Equal(t, "images.session.example.test", req.URL.Host)
				auth := req.Header.Get("Authorization")
				if tc.enabled {
					assert.Equal(t, "requester", req.Header.Get("X-Amz-Request-Payer"))
					assert.Contains(t, auth, "x-amz-request-payer")
				} else {
					assert.Empty(t, req.Header.Values("X-Amz-Request-Payer"))
					assert.NotContains(t, auth, "x-amz-request-payer")
				}
				switch {
				case tc.temporary:
					assert.Contains(t, auth, "Credential=renewed/")
				case tc.mode == CredentialAnonymous:
					assert.Empty(t, auth)
				case tc.mode == CredentialClientManaged:
					assert.Contains(t, auth, "Credential=client/")
				default:
					assert.Contains(t, auth, "Credential=static/")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
			})
			b, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "images"}, nil)
			if tc.mode == CredentialAnonymous && tc.enabled {
				require.ErrorContains(t, err, "authenticated access")
				require.Equal(t, 1, calls)
				require.Zero(t, requests)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, b.Close()) })
			_, err = b.Attributes(t.Context(), "object")
			require.NoError(t, err)
			require.Equal(t, 1, requests)
			if tc.temporary {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestAWSRejectsInvalidSession(t *testing.T) {
	for name, change := range map[string]func(*AccessSession){
		"missing endpoint":           func(s *AccessSession) { s.S3.Endpoint = "" },
		"userinfo":                   func(s *AccessSession) { s.S3.Endpoint = "https://name@session.example.test" },
		"path":                       func(s *AccessSession) { s.S3.Endpoint += "/path" },
		"query":                      func(s *AccessSession) { s.S3.Endpoint += "?query" },
		"bucket":                     func(s *AccessSession) { s.S3.Bucket = "../other" },
		"region":                     func(s *AccessSession) { s.S3.Region = "" },
		"anonymous with credentials": func(s *AccessSession) { s.S3.CredentialMode = CredentialAnonymous },
		"anonymous with expiry": func(s *AccessSession) {
			s.S3.CredentialMode = CredentialAnonymous
			s.S3.AccessKeyID, s.S3.SecretAccessKey = "", ""
			s.ExpiresAt = new(time.Now().Add(time.Hour))
		},
		"ambient with one key": func(s *AccessSession) {
			s.S3.CredentialMode = CredentialClientManaged
			s.S3.AccessKeyID = ""
		},
		"ambient with expiry": func(s *AccessSession) {
			s.S3.CredentialMode = CredentialClientManaged
			s.S3.AccessKeyID, s.S3.SecretAccessKey = "", ""
			s.ExpiresAt = new(time.Now().Add(time.Hour))
		},
		"managed without secret": func(s *AccessSession) { s.S3.SecretAccessKey = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) {
				s := &AccessSession{
					StorageLocationID: bucketTestLocationID,
					S3:                &StorageS3Connection{CredentialMode: CredentialTileboxManaged, Bucket: "images", Region: "auto", Endpoint: "https://session.example.test", AccessKeyID: "key", SecretAccessKey: "fixture"},
				}
				change(s)
				return s, nil
			}}
			_, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "images"}, nil)
			require.Error(t, err)
		})
	}
}

func TestHostedBucketTokenlessExpiringS3Session(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/hosted-bucket/scene.tif", r.URL.Path)
		assert.Contains(t, r.Header.Get("Authorization"), "Credential=renewed-key/")
		assert.Empty(t, r.Header.Get("X-Amz-Security-Token"))
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	var calls atomic.Int32
	c := &locationClient{issue: func(_ context.Context, _ any, _ AccessPermission) (*AccessSession, error) {
		n := calls.Add(1)
		key, expires := "stale-key", time.Now().Add(-time.Minute)
		if n > 1 {
			key, expires = "renewed-key", time.Now().Add(time.Hour)
		}
		return &AccessSession{
			StorageLocationID: bucketTestLocationID,
			ExpiresAt:         &expires,
			S3: &StorageS3Connection{
				CredentialMode:  CredentialTileboxManaged,
				Endpoint:        server.URL,
				Bucket:          "hosted-bucket",
				Region:          "eu-central",
				ForcePathStyle:  true,
				AccessKeyID:     key,
				SecretAccessKey: "secret",
			},
		}, nil
	}}

	b, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "default"}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })

	exists, err := b.Exists(t.Context(), "scene.tif")
	require.NoError(t, err)
	assert.False(t, exists)
	assert.EqualValues(t, 2, calls.Load())
}

func TestManagedBucketRefresh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		byID       bool
		options    []BucketOption
		permission AccessPermission
	}{
		{"configured by slug", false, nil, AccessUnspecified},
		{"read by slug", false, []BucketOption{WithReadAccess()}, AccessRead},
		{"write by id", true, []BucketOption{WithWriteAccess()}, AccessReadWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/tenant:imagery/key", r.URL.Path)
				assert.Contains(t, r.Header.Get("Authorization"), "Credential=fresh/")
				assert.Contains(t, r.Header.Get("Authorization"), "/dc_1/s3/")
				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(server.Close)
			var selector any = "original"
			if tc.byID {
				selector = bucketTestLocationID
			}
			var requests atomic.Int32
			c := &locationClient{issue: func(ctx context.Context, got any, p AccessPermission) (*AccessSession, error) {
				assert.Equal(t, tc.permission, p)
				grant := s3Grant(server.URL, "fresh", time.Hour)
				grant.S3.Bucket, grant.S3.Region = "tenant:imagery", "dc_1"
				if requests.Add(1) == 1 {
					assert.Equal(t, selector, got)
					grant.S3.AccessKeyID, grant.ExpiresAt = "stale", new(time.Now().Add(-time.Minute))
					return grant, nil
				}
				assert.Equal(t, bucketTestLocationID, got)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return grant, nil
			}}
			openCtx, cancel := context.WithCancel(t.Context())
			var b *blob.Bucket
			var err error
			if tc.byID {
				b, err = openBucket(openCtx, c, nil, sessionSelector{id: bucketTestLocationID, byID: true}, tc.options)
			} else {
				b, err = openBucket(openCtx, c, nil, sessionSelector{slug: "original"}, tc.options)
			}
			cancel()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, b.Close()) })
			assert.EqualValues(t, 1, requests.Load())
			for range 2 {
				exists, err := b.Exists(t.Context(), "key")
				require.NoError(t, err)
				assert.False(t, exists)
			}
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}

func TestOpenRequiresLocationID(t *testing.T) {
	s := s3Grant("https://storage.example", "seed", time.Hour)
	c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) { return s, nil }}
	otherID := uuid.New()
	_, err := openBucket(t.Context(), c, nil, sessionSelector{id: otherID, byID: true}, nil)
	require.Error(t, err)
	s.StorageLocationID = uuid.Nil
	_, err = openBucket(t.Context(), c, nil, sessionSelector{slug: "images"}, nil)
	require.Error(t, err)
}

func TestTokenModes(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		mode                 CredentialMode
		token, expiry, valid bool
	}{
		{"anonymous", CredentialAnonymous, false, false, true},
		{"client", CredentialClientManaged, false, false, true},
		{"managed", CredentialTileboxManaged, true, true, true},
		{"unspecified", CredentialUnspecified, false, false, false},
		{"unknown", 99, false, false, false},
		{"anonymous with token", CredentialAnonymous, true, true, false},
		{"client with expiry", CredentialClientManaged, false, true, false},
		{"client with token", CredentialClientManaged, true, false, false},
		{"managed without token", CredentialTileboxManaged, false, true, false},
		{"managed without expiry", CredentialTileboxManaged, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gcs := &StorageGCSConnection{Bucket: "images", CredentialMode: tc.mode}
			azure := &StorageAzureConnection{AccountName: "account", Container: "images", Endpoint: "https://custom.example", CredentialMode: tc.mode}
			if tc.token {
				gcs.AccessToken = "bearer"
				azure.SASToken = "sig=test"
			}
			for _, s := range []*AccessSession{{GCS: gcs}, {Azure: azure}} {
				s.StorageLocationID = bucketTestLocationID
				if tc.expiry {
					s.ExpiresAt = new(time.Now().Add(time.Hour))
				}
				_, err := targetOf(s)
				if tc.valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
		})
	}
}

func TestRefreshConcurrencyAndCancellation(t *testing.T) {
	const endpoint = "https://storage.example"
	seed := s3Grant(endpoint, "old", -time.Minute)
	fresh := s3Grant(endpoint, "new", time.Hour)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c, err := newSessionCache(seed, func(ctx context.Context) (*AccessSession, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return fresh, nil
		}
	})
	require.NoError(t, err)
	results := make(chan error, 16)
	for range cap(results) {
		go func() {
			s, err := c.get(t.Context())
			if err == nil && (s == nil || s.S3 == nil || s.S3.AccessKeyID != fresh.S3.AccessKeyID) {
				err = errors.New("wrong session")
			}
			results <- err
		}()
	}
	<-started
	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	s, err := c.get(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, s)
	close(release)
	for range cap(results) {
		require.NoError(t, <-results)
	}
	assert.EqualValues(t, 1, calls.Load())
}

func TestRefreshLeaderCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const endpoint = "https://storage.example"
		fresh := s3Grant(endpoint, "fresh", time.Hour)
		calls := 0
		cache, err := newSessionCache(s3Grant(endpoint, "expired", -time.Minute), func(ctx context.Context) (*AccessSession, error) {
			calls++
			if calls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return fresh, nil
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		leader := make(chan error, 1)
		go func() { _, err := cache.get(ctx); leader <- err }()
		synctest.Wait()
		waiters := make(chan *driver.Session, 2)
		for range cap(waiters) {
			go func() { s, err := cache.get(t.Context()); assert.NoError(t, err); waiters <- s }()
		}
		synctest.Wait() // Both waiters have joined the first renewal.
		cancel()
		require.ErrorIs(t, <-leader, context.Canceled)
		for range cap(waiters) {
			got := <-waiters
			require.Same(t, cache.seed(), got)
			require.Equal(t, fresh.S3.AccessKeyID, got.S3.AccessKeyID)
		}
		require.Equal(t, 2, calls)
	})
}

func TestRejectedRefreshAndRetry(t *testing.T) {
	const endpoint = "https://storage.example"
	for name, mutate := range map[string]func(*AccessSession){
		"id":         func(s *AccessSession) { s.StorageLocationID = uuid.New() },
		"missing id": func(s *AccessSession) { s.StorageLocationID = uuid.Nil },
		"mode": func(s *AccessSession) {
			s.S3.CredentialMode = CredentialClientManaged
			s.S3.AccessKeyID, s.S3.SecretAccessKey, s.S3.SessionToken = "", "", ""
			s.ExpiresAt = nil
		},
		"endpoint":       func(s *AccessSession) { s.S3.Endpoint = "https://other.example" },
		"bucket":         func(s *AccessSession) { s.S3.Bucket = "other" },
		"region":         func(s *AccessSession) { s.S3.Region = "other" },
		"path style":     func(s *AccessSession) { s.S3.ForcePathStyle = false },
		"requester pays": func(s *AccessSession) { s.S3.RequesterPays = true },
		"provider": func(s *AccessSession) {
			s.S3 = nil
			s.GCS = &StorageGCSConnection{CredentialMode: CredentialTileboxManaged, AccessToken: "token", Bucket: "images"}
		},
		"ambiguous":   func(s *AccessSession) { s.Local = &StorageLocalConnection{Path: "/"} },
		"credentials": func(s *AccessSession) { s.S3.SecretAccessKey = "" },
		"static":      func(s *AccessSession) { s.S3.SessionToken = ""; s.ExpiresAt = nil },
		"expired":     func(s *AccessSession) { s.ExpiresAt = new(time.Now().Add(-time.Hour)) },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := s3Grant(endpoint, "bad", time.Hour)
			mutate(invalid)
			valid := s3Grant(endpoint, "new", time.Hour)
			next := invalid
			c, err := newSessionCache(s3Grant(endpoint, "old", -time.Hour), func(context.Context) (*AccessSession, error) { return next, nil })
			require.NoError(t, err)
			s, err := c.get(t.Context())
			require.Error(t, err)
			require.Nil(t, s)
			next = valid
			s, err = c.get(t.Context())
			require.NoError(t, err)
			require.Same(t, c.seed(), s)
			require.Equal(t, valid.S3.AccessKeyID, s.S3.AccessKeyID)
		})
	}
}

func TestRefreshRPCFailure(t *testing.T) {
	failure := errors.New("session RPC failed")
	c, err := newSessionCache(s3Grant("https://storage.example", "seed", -time.Hour), func(context.Context) (*AccessSession, error) { return nil, failure })
	require.NoError(t, err)
	s, err := c.get(t.Context())
	require.ErrorIs(t, err, failure)
	assert.Nil(t, s)
}

func TestStaticGCSSession(t *testing.T) {
	grant := &AccessSession{
		StorageLocationID: bucketTestLocationID,
		S3: &StorageS3Connection{
			CredentialMode: CredentialTileboxManaged,
			Bucket:         "images", Endpoint: "https://storage.googleapis.com", Region: "auto", ForcePathStyle: true,
			AccessKeyID: "hmac", SecretAccessKey: "secret",
		},
	}
	var calls atomic.Int32
	c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) {
		calls.Add(1)
		return grant, nil
	}}
	b, err := openBucket(t.Context(), c, nil, sessionSelector{slug: "images"}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b.Close()) })
	for range 2 {
		signed, err := b.SignedURL(t.Context(), "tile", nil)
		require.NoError(t, err)
		assert.Contains(t, signed, "https://storage.googleapis.com/images/tile?")
		assert.Contains(t, signed, "Credential=hmac%2F")
	}
	assert.EqualValues(t, 1, calls.Load())
}

func TestAzureSessionRenewal(t *testing.T) {
	grant := func(token string, lifetime time.Duration) *AccessSession {
		return &AccessSession{
			StorageLocationID: bucketTestLocationID,
			Azure:             &StorageAzureConnection{CredentialMode: CredentialTileboxManaged, AccountName: "account", Container: "images", Endpoint: "https://account.blob.core.windows.net", SASToken: token},
			ExpiresAt:         new(time.Now().Add(lifetime)),
		}
	}
	// Leading '?' is rejected because the driver appends the token directly to query parameters.
	_, err := newSessionCache(grant("?sig=seed", time.Hour), nil)
	require.Error(t, err)

	// Renewed SAS tokens with different query parameters are accepted as long as the target coordinates match.
	c, err := newSessionCache(grant("sig=seed&sp=r", -time.Hour), func(context.Context) (*AccessSession, error) {
		return grant("sig=rotated&sp=rw", time.Hour), nil
	})
	require.NoError(t, err)
	got, err := c.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "sig=rotated&sp=rw", got.Azure.SASToken)
}

func TestSessionCacheRefreshPanicUnblocksWaiters(t *testing.T) {
	seed := &AccessSession{
		StorageLocationID: bucketTestLocationID,
		ExpiresAt:         new(time.Now().Add(-time.Hour)),
		GCS:               &StorageGCSConnection{CredentialMode: CredentialTileboxManaged, Bucket: "images", AccessToken: "old"},
	}
	renewed := &AccessSession{
		StorageLocationID: bucketTestLocationID,
		ExpiresAt:         new(time.Now().Add(time.Hour)),
		GCS:               &StorageGCSConnection{CredentialMode: CredentialTileboxManaged, Bucket: "images", AccessToken: "fresh"},
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c, err := newSessionCache(seed, func(context.Context) (*AccessSession, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			panic("boom")
		}
		return renewed, nil
	})
	require.NoError(t, err)

	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = c.get(t.Context())
	}()
	<-entered

	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.get(t.Context())
		waiterErr <- err
	}()
	// Let waiter observe c.pending before releasing the panicking leader.
	time.Sleep(10 * time.Millisecond)
	close(release)

	assert.Equal(t, "boom", <-panicked)
	require.ErrorContains(t, <-waiterErr, "panicked")

	got, err := c.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "fresh", got.GCS.AccessToken)
}

func TestOpenURI(t *testing.T) {
	t.Run("rejects invalid uri without requesting session", func(t *testing.T) {
		called := false
		c := &locationClient{issue: func(context.Context, any, AccessPermission) (*AccessSession, error) {
			called = true
			return nil, errors.New("should not be called")
		}}
		for _, bad := range []string{"results", "tbx://bad_slug", "tbx://results/a?b=1", "tbx://results/../escape"} {
			b, err := openURI(t.Context(), c, nil, bad, nil)
			require.Error(t, err, "expected error for %q", bad)
			assert.Nil(t, b)
		}
		assert.False(t, called)
	})

	for _, tc := range []struct {
		name     string
		uri      string
		readKey  string
		wantPath string
	}{
		{name: "root without slash", uri: "tbx://results", readKey: "a.tif", wantPath: "/images/a.tif"},
		{name: "root with slash", uri: "tbx://results/", readKey: "a.tif", wantPath: "/images/a.tif"},
		{name: "prefix without trailing slash", uri: "tbx://results/runs/2026", readKey: "a.tif", wantPath: "/images/runs/2026/a.tif"},
		{name: "prefix with trailing slash", uri: "tbx://results/runs/2026/", readKey: "a.tif", wantPath: "/images/runs/2026/a.tif"},
		{name: "percent-encoded prefix", uri: "TBX://results/my%20runs/2026", readKey: "a.tif", wantPath: "/images/my runs/2026/a.tif"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("ok"))
			}))
			t.Cleanup(s3Server.Close)

			c := &locationClient{issue: func(_ context.Context, target any, perm AccessPermission) (*AccessSession, error) {
				assert.Equal(t, "results", target)
				assert.Equal(t, AccessRead, perm)
				return s3Grant(s3Server.URL, "AKIA", time.Hour), nil
			}}

			b, err := openURI(t.Context(), c, nil, tc.uri, []BucketOption{WithReadAccess()})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, b.Close()) })

			data, err := b.ReadAll(t.Context(), tc.readKey)
			require.NoError(t, err)
			assert.Equal(t, []byte("ok"), data)
			assert.Equal(t, tc.wantPath, gotPath)
		})
	}
}

type bucketTestHandler struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	endpoint string
	calls    atomic.Int32
}

func (h *bucketTestHandler) CreateStorageAccessSession(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	h.calls.Add(1)
	return workflowsv1.StorageAccessSession_builder{
		StorageLocationId: tileboxv1.NewUUID(bucketTestLocationID),
		S3: workflowsv1.StorageS3Connection_builder{
			CredentialMode: workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_ANONYMOUS,
			Endpoint:       h.endpoint,
			Bucket:         "images",
			Region:         "us-east-1",
			ForcePathStyle: true,
		}.Build(),
	}.Build(), nil
}

func TestClientOpenBucketMethods(t *testing.T) {
	var paths []string
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(s3Server.Close)

	rpcServer := connect.NewServer()
	handler := &bucketTestHandler{endpoint: s3Server.URL}
	workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, handler)
	c := NewClient(client.New(client.WithTransport(connectinprocess.New(rpcServer))), WithDisableTracing())

	b1, err := c.OpenBucket(t.Context(), "results", nil, WithReadAccess())
	require.NoError(t, err)
	_, err = b1.ReadAll(t.Context(), "a.tif")
	require.NoError(t, err)
	require.NoError(t, b1.Close(), "closing one bucket must not break cached session reuse")

	b2, err := c.OpenBucketByID(t.Context(), bucketTestLocationID, WithReadAccess())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b2.Close()) })
	_, err = b2.ReadAll(t.Context(), "b.tif")
	require.NoError(t, err)

	b3, err := c.OpenURI(t.Context(), "tbx://results/runs/2026", WithReadAccess())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b3.Close()) })
	_, err = b3.ReadAll(t.Context(), "c.tif")
	require.NoError(t, err)

	assert.Equal(t, int32(1), handler.calls.Load(), "slug, ID, and URI opens with same permission must reuse one session")
	assert.Equal(t, []string{"/images/a.tif", "/images/b.tif", "/images/runs/2026/c.tif"}, paths)
}

type cachingTestHandler struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	createSession func(context.Context, *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error)
	getLocation   func(context.Context, *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error)
	updateLoc     func(context.Context, *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error)
	deleteLoc     func(context.Context, *workflowsv1.DeleteStorageLocationRequest) (*emptypb.Empty, error)
}

func (h *cachingTestHandler) CreateStorageAccessSession(ctx context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	return h.createSession(ctx, req)
}

func (h *cachingTestHandler) GetStorageLocation(ctx context.Context, req *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return h.getLocation(ctx, req)
}

func (h *cachingTestHandler) UpdateStorageLocation(ctx context.Context, req *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return h.updateLoc(ctx, req)
}

func (h *cachingTestHandler) DeleteStorageLocation(ctx context.Context, req *workflowsv1.DeleteStorageLocationRequest) (*emptypb.Empty, error) {
	return h.deleteLoc(ctx, req)
}

func TestClientSessionCaching(t *testing.T) {
	newClient := func(handler workflowsv1connect.StorageLocationServiceHandler) *Client {
		rpcServer := connect.NewServer()
		workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, handler)
		return NewClient(client.New(client.WithTransport(connectinprocess.New(rpcServer))), WithDisableTracing())
	}
	newS3Spy := func(t *testing.T) (string, func() []string) {
		t.Helper()
		var seen []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Header.Get("Authorization")+":"+r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)
		return srv.URL, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), seen...)
		}
	}
	makeLocation := func(id uuid.UUID, slug, name string) *workflowsv1.StorageLocation {
		return workflowsv1.StorageLocation_builder{
			Id:   tileboxv1.NewUUID(id),
			Slug: slug,
			Name: name,
		}.Build()
	}
	makeS3Session := func(id uuid.UUID, endpoint, bucket, accessKey string, expiresAt *time.Time) *workflowsv1.StorageAccessSession {
		builder := workflowsv1.StorageAccessSession_builder{
			StorageLocationId: tileboxv1.NewUUID(id),
			S3: workflowsv1.StorageS3Connection_builder{
				CredentialMode:  workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_TILEBOX_MANAGED,
				Endpoint:        endpoint,
				Bucket:          bucket,
				Region:          "us-east-1",
				ForcePathStyle:  true,
				AccessKeyId:     accessKey,
				SecretAccessKey: "secret-" + accessKey,
				SessionToken:    "token-" + accessKey,
			}.Build(),
		}
		if expiresAt != nil {
			builder.ExpiresAt = timestamppb.New(*expiresAt)
		}
		return builder.Build()
	}
	openClose := func(t *testing.T, open func() (*blob.Bucket, error)) {
		t.Helper()
		b, err := open()
		require.NoError(t, err)
		require.NoError(t, b.Close())
	}
	openReadClose := func(t *testing.T, open func() (*blob.Bucket, error), key string) {
		t.Helper()
		b, err := open()
		require.NoError(t, err)
		_, err = b.ReadAll(t.Context(), key)
		require.NoError(t, err)
		require.NoError(t, b.Close())
	}

	t.Run("isolates permissions and aliases ID to slug after Get", func(t *testing.T) {
		endpoint, getSeen := newS3Spy(t)
		var calls atomic.Int32
		c := newClient(&cachingTestHandler{
			createSession: func(_ context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
				n := calls.Add(1)
				exp := time.Now().Add(time.Hour)
				return makeS3Session(bucketTestLocationID, endpoint, "images", req.GetAccess().String()+"-"+string('0'+n), &exp), nil
			},
			getLocation: func(_ context.Context, _ *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
				return makeLocation(bucketTestLocationID, "results", "Results"), nil
			},
		})

		// Open by ID with read access, learn slug via Get, then open by slug with read access -> 1 RPC.
		openReadClose(t, func() (*blob.Bucket, error) {
			return c.OpenBucketByID(t.Context(), bucketTestLocationID, WithReadAccess())
		}, "read-id.tif")
		_, err := c.Get(t.Context(), "results")
		require.NoError(t, err)
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) }, "read-slug.tif")
		assert.Equal(t, int32(1), calls.Load())

		// Write access and default permission must each mint their own session.
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) }, "write.tif")
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results") }, "default.tif")
		assert.Equal(t, int32(3), calls.Load())

		// Repeat calls for all three permissions hit cache with zero RPCs.
		for _, opt := range [][]BucketOption{{WithReadAccess()}, {WithWriteAccess()}, nil} {
			openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", opt...) })
		}
		assert.Equal(t, int32(3), calls.Load())

		seen := getSeen()
		require.Len(t, seen, 4)
		assert.Contains(t, seen[0], "Credential=STORAGE_ACCESS_PERMISSION_READ-1/")
		assert.Contains(t, seen[1], "Credential=STORAGE_ACCESS_PERMISSION_READ-1/")
		assert.Contains(t, seen[2], "Credential=STORAGE_ACCESS_PERMISSION_READ_WRITE-2/")
		assert.Contains(t, seen[3], "Credential=STORAGE_ACCESS_PERMISSION_UNSPECIFIED-3/")
	})

	t.Run("auto-renews expired cached session and recovers from target change", func(t *testing.T) {
		endpoint, getSeen := newS3Spy(t)
		var calls atomic.Int32
		c := newClient(&cachingTestHandler{
			createSession: func(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
				expired := time.Now().Add(-time.Minute)
				fresh := time.Now().Add(time.Hour)
				switch calls.Add(1) {
				case 1:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v1", "key1", &expired), nil
				case 2:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v1", "key2", &expired), nil
				case 3:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v1", "key3", &fresh), nil
				case 4:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v1", "key4", &expired), nil
				case 5:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v2", "key5", &fresh), nil
				default:
					return makeS3Session(bucketTestLocationID, endpoint, "images-v2", "key6", &fresh), nil
				}
			},
		})

		// Call 1 seeds expired session; call 2 returns expired renewal (fails closed without evicting).
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
		_, err := c.OpenBucket(t.Context(), "results", WithReadAccess())
		require.ErrorContains(t, err, "expired")
		assert.Equal(t, int32(2), calls.Load())

		// Call 3 succeeds with same target -> refreshes cached session in place; subsequent open reuses it.
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) }, "scene-v1.tif")
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
		assert.Equal(t, int32(3), calls.Load())

		// Call 4 (write): expired seed -> call 5 target change -> evicts and retries (call 6) with images-v2.
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) })
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) }, "scene-v2.tif")
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) })
		assert.Equal(t, int32(6), calls.Load())

		seen := getSeen()
		require.Len(t, seen, 2)
		assert.Contains(t, seen[0], "Credential=key3/")
		assert.True(t, strings.HasSuffix(seen[0], ":/images-v1/scene-v1.tif"), "got %q", seen[0])
		assert.Contains(t, seen[1], "Credential=key6/")
		assert.True(t, strings.HasSuffix(seen[1], ":/images-v2/scene-v2.tif"), "got %q", seen[1])
	})

	t.Run("recovers from slug reassignment to new location ID", func(t *testing.T) {
		endpoint, getSeen := newS3Spy(t)
		id1 := uuid.MustParse("11111111-1111-1111-1111-111111111111")
		id2 := uuid.MustParse("22222222-2222-2222-2222-222222222222")
		id3 := uuid.MustParse("33333333-3333-3333-3333-333333333333")
		activeID, activeBucket := id1, "bucket-1"
		expiredOnFirst := false
		var calls atomic.Int32
		c := newClient(&cachingTestHandler{
			createSession: func(_ context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
				calls.Add(1)
				if reqID := req.GetId().AsUUID(); reqID != uuid.Nil && reqID != activeID {
					return nil, connect.NewError(connect.CodeNotFound, "location deleted")
				}
				exp := time.Now().Add(time.Hour)
				if expiredOnFirst {
					expiredOnFirst = false
					exp = time.Now().Add(-time.Minute)
				}
				return makeS3Session(activeID, endpoint, activeBucket, "k-"+activeBucket, &exp), nil
			},
			getLocation: func(_ context.Context, _ *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
				return makeLocation(activeID, "results", "Results"), nil
			},
		})

		// Open "results" -> caches id1; Get after out-of-band reassignment learns id2 and evicts id1.
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
		activeID, activeBucket = id2, "bucket-2"
		_, err := c.Get(t.Context(), "results")
		require.NoError(t, err)
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) }, "a.tif")
		assert.Equal(t, int32(2), calls.Load())

		// Seed an expired write session for id2, then reassign "results" to id3 out-of-band without Get:
		// expired renewal receives CodeNotFound on id2, evicts id2, and retries by slug to resolve id3.
		expiredOnFirst = true
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) })
		activeID, activeBucket = id3, "bucket-3"
		openReadClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithWriteAccess()) }, "b.tif")
		assert.Equal(t, int32(5), calls.Load())

		seen := getSeen()
		require.Len(t, seen, 2)
		assert.True(t, strings.HasSuffix(seen[0], ":/bucket-2/a.tif"), "got %q", seen[0])
		assert.True(t, strings.HasSuffix(seen[1], ":/bucket-3/b.tif"), "got %q", seen[1])
	})

	t.Run("coalesces concurrent cold opens and hands off on leader cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const endpoint = "https://storage.example"
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			handler := &cachingTestHandler{
				createSession: func(ctx context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
					if calls.Add(1) == 1 {
						close(started)
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					exp := time.Now().Add(time.Hour)
					return makeS3Session(bucketTestLocationID, endpoint, "images", "shared", &exp), nil
				},
			}
			c := newClient(handler)

			const workers = 6
			errs := make([]error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					b, err := c.OpenBucket(t.Context(), "results", WithReadAccess())
					if err != nil {
						errs[i] = err
						return
					}
					errs[i] = b.Close()
				})
			}
			<-started
			synctest.Wait()
			close(release)
			wg.Wait()
			for i := range workers {
				require.NoError(t, errs[i])
			}
			assert.Equal(t, int32(1), calls.Load(), "concurrent cold opens must coalesce to one RPC")

			// Verify canceled leader hands off cleanly to a waiting caller on a separate key.
			leaderStarted := make(chan struct{})
			var secondCalls atomic.Int32
			handler.createSession = func(ctx context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
				if secondCalls.Add(1) == 1 {
					close(leaderStarted)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				exp := time.Now().Add(time.Hour)
				return makeS3Session(bucketTestLocationID, endpoint, "images", "recovered", &exp), nil
			}
			leaderCtx, cancelLeader := context.WithCancel(t.Context())
			leaderDone := make(chan error, 1)
			go func() {
				_, err := c.OpenBucket(leaderCtx, "other", WithReadAccess())
				leaderDone <- err
			}()
			<-leaderStarted
			waiterDone := make(chan error, 1)
			go func() {
				b, err := c.OpenBucket(t.Context(), "other", WithReadAccess())
				if err == nil {
					err = b.Close()
				}
				waiterDone <- err
			}()
			synctest.Wait()
			cancelLeader()
			require.ErrorIs(t, <-leaderDone, context.Canceled)
			require.NoError(t, <-waiterDone)
			assert.Equal(t, int32(2), secondCalls.Load())
		})
	})

	t.Run("eviction during in-flight open does not repopulate or coalesce stale session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const endpoint = "https://storage.example"
			var calls atomic.Int32
			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			c := newClient(&cachingTestHandler{
				createSession: func(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
					exp := time.Now().Add(time.Hour)
					if calls.Add(1) == 1 {
						close(firstStarted)
						<-releaseFirst
						return makeS3Session(bucketTestLocationID, endpoint, "stale-bucket", "stale", &exp), nil
					}
					return makeS3Session(bucketTestLocationID, endpoint, "fresh-bucket", "fresh", &exp), nil
				},
				updateLoc: func(_ context.Context, _ *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
					return makeLocation(bucketTestLocationID, "results", "Updated"), nil
				},
			})

			firstDone := make(chan error, 1)
			go func() {
				b, err := c.OpenBucket(t.Context(), "results", WithReadAccess())
				if err == nil {
					err = b.Close()
				}
				firstDone <- err
			}()
			<-firstStarted
			synctest.Wait()

			// Update while call 1 is in flight clears inflight so call 2 starts immediately and caches fresh-bucket.
			_, err := c.Update(t.Context(), "results", UpdateLocationParams{Name: new("Updated")})
			require.NoError(t, err)
			openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
			assert.Equal(t, int32(2), calls.Load())

			// Letting call 1 finish must NOT overwrite the fresh cached session.
			close(releaseFirst)
			require.NoError(t, <-firstDone)

			c.sessions.mu.Lock()
			entry, ok := c.sessions.sessions[sessionKey{id: bucketTestLocationID, perm: AccessRead}]
			c.sessions.mu.Unlock()
			require.True(t, ok)
			assert.Equal(t, "fresh-bucket", entry.cache.target.bucket)
		})
	})

	t.Run("does not coalesce concurrent slug and ID opens across slug reassignment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const endpoint = "https://storage.example"
			id1 := uuid.MustParse("11111111-1111-1111-1111-111111111111")
			id2 := uuid.MustParse("22222222-2222-2222-2222-222222222222")
			slugStarted := make(chan struct{})
			releaseSlug := make(chan struct{})
			c := newClient(&cachingTestHandler{
				getLocation: func(_ context.Context, _ *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
					return makeLocation(id1, "results", "Results"), nil
				},
				createSession: func(_ context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
					if req.GetId().AsUUID() == id1 {
						return nil, connect.NewError(connect.CodeNotFound, "id1 deleted")
					}
					close(slugStarted)
					<-releaseSlug
					exp := time.Now().Add(time.Hour)
					return makeS3Session(id2, endpoint, "bucket-2", "k2", &exp), nil
				},
			})

			_, err := c.Get(t.Context(), "results")
			require.NoError(t, err)

			slugDone := make(chan error, 1)
			go func() {
				b, err := c.OpenBucket(t.Context(), "results", WithWriteAccess())
				if err == nil {
					err = b.Close()
				}
				slugDone <- err
			}()
			<-slugStarted
			synctest.Wait()

			_, err = c.OpenBucketByID(t.Context(), id1, WithWriteAccess())
			require.Error(t, err)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

			close(releaseSlug)
			require.NoError(t, <-slugDone)
		})
	})

	t.Run("expires non-temporary sessions after staticSessionCacheTTL", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const endpoint = "https://storage.example"
			var calls atomic.Int32
			c := newClient(&cachingTestHandler{
				createSession: func(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
					calls.Add(1)
					return makeS3Session(bucketTestLocationID, endpoint, "images", "static-key", nil), nil
				},
			})

			openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
			time.Sleep(staticSessionCacheTTL - time.Second)
			openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
			assert.Equal(t, int32(1), calls.Load())

			time.Sleep(2 * time.Second)
			openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
			assert.Equal(t, int32(2), calls.Load())
		})
	})

	t.Run("evicts on Update and Delete and never caches errors or local locations", func(t *testing.T) {
		const endpoint = "https://storage.example"
		var calls atomic.Int32
		returnLocal := true
		c := newClient(&cachingTestHandler{
			createSession: func(_ context.Context, _ *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
				calls.Add(1)
				if returnLocal {
					return workflowsv1.StorageAccessSession_builder{
						StorageLocationId: tileboxv1.NewUUID(bucketTestLocationID),
						Local:             workflowsv1.StorageLocalConnection_builder{Path: "/tmp/local"}.Build(),
					}.Build(), nil
				}
				exp := time.Now().Add(time.Hour)
				return makeS3Session(bucketTestLocationID, endpoint, "images", "live", &exp), nil
			},
			updateLoc: func(_ context.Context, _ *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
				return makeLocation(bucketTestLocationID, "results", "Updated"), nil
			},
			deleteLoc: func(_ context.Context, _ *workflowsv1.DeleteStorageLocationRequest) (*emptypb.Empty, error) {
				return &emptypb.Empty{}, nil
			},
		})

		// Local location error is not cached.
		var localErr *LocalLocationError
		_, err := c.OpenBucket(t.Context(), "results", WithReadAccess())
		require.ErrorAs(t, err, &localErr)
		returnLocal = false

		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
		assert.Equal(t, int32(2), calls.Load())

		// Update evicts cached sessions for both slug and ID.
		_, err = c.Update(t.Context(), "results", UpdateLocationParams{Name: new("Updated")})
		require.NoError(t, err)
		openClose(t, func() (*blob.Bucket, error) {
			return c.OpenBucketByID(t.Context(), bucketTestLocationID, WithReadAccess())
		})
		assert.Equal(t, int32(3), calls.Load())

		// Delete evicts cached sessions for both slug and ID.
		require.NoError(t, c.Delete(t.Context(), "results"))
		openClose(t, func() (*blob.Bucket, error) { return c.OpenBucket(t.Context(), "results", WithReadAccess()) })
		assert.Equal(t, int32(4), calls.Load())

		// Delete(slug) for an unknown slug still clears ID-only cached sessions.
		require.NoError(t, c.Delete(t.Context(), "results"))
		openClose(t, func() (*blob.Bucket, error) {
			return c.OpenBucketByID(t.Context(), bucketTestLocationID, WithReadAccess())
		})
		require.NoError(t, c.Delete(t.Context(), "unknown-slug"))
		openClose(t, func() (*blob.Bucket, error) {
			return c.OpenBucketByID(t.Context(), bucketTestLocationID, WithReadAccess())
		})
		assert.Equal(t, int32(6), calls.Load())
	})
}
