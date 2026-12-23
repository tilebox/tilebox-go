package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	b, err := openBucket(t.Context(), c, "directory", nil, []BucketOption{WithWriteAccess()})
	var localErr *LocalLocationError
	require.ErrorAs(t, err, &localErr)
	assert.Equal(t, "/example", localErr.Path)
	require.Nil(t, b)
	b, err = openBucket(t.Context(), c, "", &bucketTestLocationID, nil)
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
			b, err := openBucket(t.Context(), c, "loc", nil, nil)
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
			b, err := openBucket(t.Context(), c, "images", nil, nil)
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
			_, err := openBucket(t.Context(), c, "images", nil, nil)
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

	b, err := openBucket(t.Context(), c, "default", nil, nil)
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
				b, err = openBucket(openCtx, c, "", &bucketTestLocationID, tc.options)
			} else {
				b, err = openBucket(openCtx, c, "original", nil, tc.options)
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
	_, err := openBucket(t.Context(), c, "", &otherID, nil)
	require.Error(t, err)
	s.StorageLocationID = uuid.Nil
	_, err = openBucket(t.Context(), c, "images", nil, nil)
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
	b, err := openBucket(t.Context(), c, "images", nil, nil)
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
			b, err := openURI(t.Context(), c, bad, nil)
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

			b, err := openURI(t.Context(), c, tc.uri, []BucketOption{WithReadAccess()})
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
}

func (h *bucketTestHandler) CreateStorageAccessSession(_ context.Context, req *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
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
	workflowsv1connect.RegisterStorageLocationServiceHandler(rpcServer, &bucketTestHandler{endpoint: s3Server.URL})
	c := NewClient(client.New(client.WithTransport(connectinprocess.New(rpcServer))), WithDisableTracing())

	b1, err := c.OpenBucket(t.Context(), "results", nil, WithReadAccess())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, b1.Close()) })
	_, err = b1.ReadAll(t.Context(), "a.tif")
	require.NoError(t, err)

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

	assert.Equal(t, []string{"/images/a.tif", "/images/b.tif", "/images/runs/2026/c.tif"}, paths)
}
