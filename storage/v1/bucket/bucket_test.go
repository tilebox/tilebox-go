package bucket

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
)

var locationID = uuid.MustParse("54719a35-c5fc-4860-9434-1962f098d387")

type locationClient struct {
	issue func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error)
}

func (c *locationClient) CreateAccessSession(ctx context.Context, slug string, p storage.AccessPermission) (*storage.AccessSession, error) {
	return c.issue(ctx, slug, p)
}

func (c *locationClient) CreateAccessSessionByID(ctx context.Context, id uuid.UUID, p storage.AccessPermission) (*storage.AccessSession, error) {
	return c.issue(ctx, id, p)
}

func TestLocalBucketDeclined(t *testing.T) {
	c := &locationClient{issue: func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error) {
		return &storage.AccessSession{StorageLocationID: locationID, Local: &storage.StorageLocalConnection{Path: "/example"}}, nil
	}}
	b, err := OpenBucket(t.Context(), c, "directory", WithWriteAccess())
	require.ErrorContains(t, err, "os.OpenRoot")
	require.Nil(t, b)
	b, err = OpenBucketByID(t.Context(), c, locationID)
	require.ErrorContains(t, err, "os.OpenRoot")
	require.Nil(t, b)
}

func s3Grant(endpoint, key string, lifetime time.Duration) *storage.AccessSession {
	return &storage.AccessSession{StorageLocationID: locationID, ExpiresAt: new(time.Now().Add(lifetime)), S3: &storage.StorageS3Connection{CredentialMode: storage.CredentialTileboxManaged, Endpoint: endpoint, Bucket: "images", Region: "auto", ForcePathStyle: true, AccessKeyID: key, SecretAccessKey: "secret", SessionToken: "token"}}
}

func TestAWSRequesterPays(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "client")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-only")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, tc := range []struct {
		name      string
		enabled   bool
		mode      storage.CredentialMode
		temporary bool
	}{
		{"default", false, storage.CredentialClientManaged, false},
		{"client", true, storage.CredentialClientManaged, false},
		{"static", true, storage.CredentialTileboxManaged, false},
		{"role", true, storage.CredentialTileboxManaged, true},
		{"anonymous", false, storage.CredentialAnonymous, false},
		{"anonymous requester pays", true, storage.CredentialAnonymous, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &locationClient{}
			calls := 0
			c.issue = func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error) {
				calls++
				s := &storage.AccessSession{StorageLocationID: locationID, S3: &storage.StorageS3Connection{CredentialMode: tc.mode, Bucket: "images", Region: "eusc-de-east-1", Endpoint: "https://session.example.test", RequesterPays: tc.enabled}}
				if tc.mode == storage.CredentialTileboxManaged {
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
				case tc.mode == storage.CredentialAnonymous:
					assert.Empty(t, auth)
				case tc.mode == storage.CredentialClientManaged:
					assert.Contains(t, auth, "Credential=client/")
				default:
					assert.Contains(t, auth, "Credential=static/")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
			})
			b, err := OpenBucket(t.Context(), c, "images")
			if tc.mode == storage.CredentialAnonymous && tc.enabled {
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
	for name, change := range map[string]func(*storage.StorageS3Connection){
		"missing endpoint":           func(s *storage.StorageS3Connection) { s.Endpoint = "" },
		"userinfo":                   func(s *storage.StorageS3Connection) { s.Endpoint = "https://name@session.example.test" },
		"path":                       func(s *storage.StorageS3Connection) { s.Endpoint += "/path" },
		"query":                      func(s *storage.StorageS3Connection) { s.Endpoint += "?query" },
		"bucket":                     func(s *storage.StorageS3Connection) { s.Bucket = "../other" },
		"region":                     func(s *storage.StorageS3Connection) { s.Region = "" },
		"anonymous with credentials": func(s *storage.StorageS3Connection) { s.CredentialMode = storage.CredentialAnonymous },
		"ambient with one key": func(s *storage.StorageS3Connection) {
			s.CredentialMode = storage.CredentialClientManaged
			s.AccessKeyID = ""
		},
		"managed without secret":   func(s *storage.StorageS3Connection) { s.SecretAccessKey = "" },
		"temporary without expiry": func(s *storage.StorageS3Connection) { s.SessionToken = "token" },
	} {
		t.Run(name, func(t *testing.T) {
			c := &locationClient{issue: func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error) {
				conn := &storage.StorageS3Connection{CredentialMode: storage.CredentialTileboxManaged, Bucket: "images", Region: "auto", Endpoint: "https://session.example.test", AccessKeyID: "key", SecretAccessKey: "fixture"}
				change(conn)
				return &storage.AccessSession{StorageLocationID: locationID, S3: conn}, nil
			}}
			_, err := OpenBucket(t.Context(), c, "images")
			require.Error(t, err)
		})
	}
}

func TestManagedBucketRefresh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		byID       bool
		options    []Option
		permission storage.AccessPermission
	}{
		{"configured by slug", false, nil, storage.AccessUnspecified},
		{"read by slug", false, []Option{WithReadAccess()}, storage.AccessRead},
		{"write by id", true, []Option{WithWriteAccess()}, storage.AccessReadWrite},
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
				selector = locationID
			}
			var requests atomic.Int32
			c := &locationClient{issue: func(ctx context.Context, got any, p storage.AccessPermission) (*storage.AccessSession, error) {
				assert.Equal(t, tc.permission, p)
				grant := s3Grant(server.URL, "fresh", time.Hour)
				grant.S3.Bucket, grant.S3.Region = "tenant:imagery", "dc_1"
				if requests.Add(1) == 1 {
					assert.Equal(t, selector, got)
					grant.S3.AccessKeyID, grant.ExpiresAt = "stale", new(time.Now().Add(-time.Minute))
					return grant, nil
				}
				assert.Equal(t, locationID, got)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return grant, nil
			}}
			openCtx, cancel := context.WithCancel(t.Context())
			var b *blob.Bucket
			var err error
			if tc.byID {
				b, err = OpenBucketByID(openCtx, c, locationID, tc.options...)
			} else {
				b, err = OpenBucket(openCtx, c, "original", tc.options...)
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
	c := &locationClient{issue: func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error) { return s, nil }}
	_, err := OpenBucketByID(t.Context(), c, uuid.New())
	require.Error(t, err)
	s.StorageLocationID = uuid.Nil
	_, err = OpenBucket(t.Context(), c, "images")
	require.Error(t, err)
}

func TestTokenModes(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		mode                 storage.CredentialMode
		token, expiry, valid bool
	}{
		{"anonymous", storage.CredentialAnonymous, false, false, true},
		{"client", storage.CredentialClientManaged, false, false, true},
		{"managed", storage.CredentialTileboxManaged, true, true, true},
		{"unspecified", storage.CredentialUnspecified, false, false, false},
		{"unknown", 99, false, false, false},
		{"anonymous with token", storage.CredentialAnonymous, true, true, false},
		{"client with expiry", storage.CredentialClientManaged, false, true, false},
		{"client with token", storage.CredentialClientManaged, true, false, false},
		{"managed without token", storage.CredentialTileboxManaged, false, true, false},
		{"managed without expiry", storage.CredentialTileboxManaged, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gcs := &storage.StorageGCSConnection{Bucket: "images", CredentialMode: tc.mode}
			azure := &storage.StorageAzureConnection{AccountName: "account", Container: "images", Endpoint: "https://custom.example", CredentialMode: tc.mode}
			if tc.token {
				gcs.AccessToken = "bearer"
				azure.SASToken = "sig=test"
			}
			for _, s := range []*storage.AccessSession{{GCS: gcs}, {Azure: azure}} {
				s.StorageLocationID = locationID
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
	c, err := newSessionCache(seed, func(ctx context.Context) (*storage.AccessSession, error) {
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
			if err == nil && s != fresh {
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
		cache, err := newSessionCache(s3Grant(endpoint, "expired", -time.Minute), func(ctx context.Context) (*storage.AccessSession, error) {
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
		waiters := make(chan *storage.AccessSession, 2)
		for range cap(waiters) {
			go func() { s, err := cache.get(t.Context()); assert.NoError(t, err); waiters <- s }()
		}
		synctest.Wait() // Both waiters have joined the first renewal.
		cancel()
		require.ErrorIs(t, <-leader, context.Canceled)
		for range cap(waiters) {
			require.Same(t, fresh, <-waiters)
		}
		require.Equal(t, 2, calls)
	})
}

func TestRejectedRefreshAndRetry(t *testing.T) {
	const endpoint = "https://storage.example"
	for name, mutate := range map[string]func(*storage.AccessSession){
		"id":         func(s *storage.AccessSession) { s.StorageLocationID = uuid.New() },
		"missing id": func(s *storage.AccessSession) { s.StorageLocationID = uuid.Nil },
		"mode": func(s *storage.AccessSession) {
			s.S3.CredentialMode = storage.CredentialClientManaged
			s.S3.AccessKeyID, s.S3.SecretAccessKey, s.S3.SessionToken = "", "", ""
			s.ExpiresAt = nil
		},
		"endpoint":       func(s *storage.AccessSession) { s.S3.Endpoint = "https://other.example" },
		"bucket":         func(s *storage.AccessSession) { s.S3.Bucket = "other" },
		"region":         func(s *storage.AccessSession) { s.S3.Region = "other" },
		"path style":     func(s *storage.AccessSession) { s.S3.ForcePathStyle = false },
		"requester pays": func(s *storage.AccessSession) { s.S3.RequesterPays = true },
		"provider": func(s *storage.AccessSession) {
			s.S3 = nil
			s.GCS = &storage.StorageGCSConnection{CredentialMode: storage.CredentialTileboxManaged, AccessToken: "token", Bucket: "images"}
		},
		"ambiguous":   func(s *storage.AccessSession) { s.Local = &storage.StorageLocalConnection{Path: "/"} },
		"credentials": func(s *storage.AccessSession) { s.S3.SecretAccessKey = "" },
		"static":      func(s *storage.AccessSession) { s.S3.SessionToken = ""; s.ExpiresAt = nil },
		"expired":     func(s *storage.AccessSession) { s.ExpiresAt = new(time.Now().Add(-time.Hour)) },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := s3Grant(endpoint, "bad", time.Hour)
			mutate(invalid)
			valid := s3Grant(endpoint, "new", time.Hour)
			next := invalid
			c, err := newSessionCache(s3Grant(endpoint, "old", -time.Hour), func(context.Context) (*storage.AccessSession, error) { return next, nil })
			require.NoError(t, err)
			s, err := c.get(t.Context())
			require.Error(t, err)
			require.Nil(t, s)
			next = valid
			s, err = c.get(t.Context())
			require.NoError(t, err)
			require.Same(t, valid, s)
		})
	}
}

func TestRefreshRPCFailure(t *testing.T) {
	failure := errors.New("session RPC failed")
	c, err := newSessionCache(s3Grant("https://storage.example", "seed", -time.Hour), func(context.Context) (*storage.AccessSession, error) { return nil, failure })
	require.NoError(t, err)
	s, err := c.get(t.Context())
	require.ErrorIs(t, err, failure)
	assert.Nil(t, s)
}

func TestStaticGCSSession(t *testing.T) {
	grant := &storage.AccessSession{StorageLocationID: locationID, S3: &storage.StorageS3Connection{
		CredentialMode: storage.CredentialTileboxManaged,
		Bucket:         "images", Endpoint: "https://storage.googleapis.com", Region: "auto", ForcePathStyle: true,
		AccessKeyID: "hmac", SecretAccessKey: "secret",
	}}
	var calls atomic.Int32
	c := &locationClient{issue: func(context.Context, any, storage.AccessPermission) (*storage.AccessSession, error) {
		calls.Add(1)
		return grant, nil
	}}
	b, err := OpenBucket(t.Context(), c, "images")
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

func TestAzureSessionScope(t *testing.T) {
	grant := func(token string, lifetime time.Duration) *storage.AccessSession {
		return &storage.AccessSession{StorageLocationID: locationID, Azure: &storage.StorageAzureConnection{CredentialMode: storage.CredentialTileboxManaged, AccountName: "account", Container: "images", Endpoint: "https://account.blob.core.windows.net", SASToken: token}, ExpiresAt: new(time.Now().Add(lifetime))}
	}
	const scope = "&sp=r&sr=c&spr=https&sip=192.0.2.1"
	for _, token := range []string{"sig=new&sp=rw&sr=c&spr=https&sip=192.0.2.1", "sig=new", "sp=r", "sig=x&sig=y"} {
		c, err := newSessionCache(grant("sig=seed"+scope, -time.Hour), func(context.Context) (*storage.AccessSession, error) { return grant(token, time.Hour), nil })
		require.NoError(t, err)
		s, err := c.get(t.Context())
		require.Error(t, err)
		assert.Nil(t, s)
	}
	c, err := newSessionCache(grant("sig=seed"+scope, -time.Hour), func(context.Context) (*storage.AccessSession, error) {
		return grant("sig=rotated"+scope, time.Hour), nil
	})
	require.NoError(t, err)
	_, err = c.get(t.Context())
	require.NoError(t, err)
}

func TestSessionCacheRefreshPanicUnblocksWaiters(t *testing.T) {
	seed := &storage.AccessSession{
		StorageLocationID: locationID,
		ExpiresAt:         new(time.Now().Add(-time.Hour)),
		GCS:               &storage.StorageGCSConnection{CredentialMode: storage.CredentialTileboxManaged, Bucket: "images", AccessToken: "old"},
	}
	renewed := &storage.AccessSession{
		StorageLocationID: locationID,
		ExpiresAt:         new(time.Now().Add(time.Hour)),
		GCS:               &storage.StorageGCSConnection{CredentialMode: storage.CredentialTileboxManaged, Bucket: "images", AccessToken: "fresh"},
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c, err := newSessionCache(seed, func(context.Context) (*storage.AccessSession, error) {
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
