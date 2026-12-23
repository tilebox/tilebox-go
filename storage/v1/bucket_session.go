package storage

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
)

var (
	bucketName  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*$`)
	accountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	s3Component = regexp.MustCompile(`^[^/\\[:cntrl:]]+$`)
)

func validOrigin(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		(u.EscapedPath() == "" || u.EscapedPath() == "/") && !strings.ContainsAny(endpoint, "?#")
}

// The first session fixes the destination and credential type for the lifetime
// of this bucket. Never include keys, bearer tokens or signatures in errors.
type sessionTarget struct {
	id                                          uuid.UUID
	mode                                        CredentialMode
	provider, endpoint, bucket, region, account string
	pathStyle, temporary, requesterPays         bool
}

// LocalLocationError is returned when opening a local directory storage location as a cloud bucket.
type LocalLocationError struct {
	// Path is the local directory path configured on the storage location.
	Path string
}

func (e *LocalLocationError) Error() string {
	return "local directory: use os.OpenRoot with the location's path"
}

func targetOf(s *AccessSession) (sessionTarget, error) {
	var target sessionTarget
	invalid := errors.New("invalid storage session credentials or coordinates")
	if s == nil || s.StorageLocationID == uuid.Nil {
		return target, invalid
	}
	providers := 0
	for _, present := range []bool{s.S3 != nil, s.GCS != nil, s.Azure != nil, s.Local != nil} {
		if present {
			providers++
		}
	}
	if providers != 1 {
		return target, invalid
	}
	target.id = s.StorageLocationID
	target.temporary = s.ExpiresAt != nil
	switch {
	case s.Local != nil:
		return target, &LocalLocationError{Path: s.Local.Path}
	case s.S3 != nil:
		c := s.S3
		target.mode = c.CredentialMode
		if !s3Component.MatchString(c.Bucket) || c.Bucket == "." || c.Bucket == ".." || strings.HasPrefix(c.Bucket, "arn:") ||
			!s3Component.MatchString(c.Region) || !validOrigin(c.Endpoint) {
			return target, invalid
		}
		if target.mode == CredentialTileboxManaged {
			if c.AccessKeyID == "" || c.SecretAccessKey == "" {
				return target, invalid
			}
		} else if c.AccessKeyID != "" || c.SecretAccessKey != "" || c.SessionToken != "" || target.temporary {
			return target, invalid
		}
		if c.RequesterPays && target.mode == CredentialAnonymous {
			return target, errors.New("AWS Requester Pays requires authenticated access")
		}
		target.provider, target.endpoint, target.bucket, target.region, target.pathStyle = driver.ProviderS3, c.Endpoint, c.Bucket, c.Region, c.ForcePathStyle
		target.requesterPays = c.RequesterPays
	case s.GCS != nil:
		target.mode = s.GCS.CredentialMode
		if !bucketName.MatchString(s.GCS.Bucket) || !target.validToken(s.GCS.AccessToken) {
			return target, invalid
		}
		target.provider, target.bucket = driver.ProviderGCS, s.GCS.Bucket
	case s.Azure != nil:
		c := s.Azure
		target.mode = c.CredentialMode
		if !validOrigin(c.Endpoint) || !accountName.MatchString(c.AccountName) || !bucketName.MatchString(c.Container) ||
			!target.validToken(c.SASToken) || strings.HasPrefix(c.SASToken, "?") {
			return target, invalid
		}
		target.provider, target.endpoint, target.bucket, target.account = driver.ProviderAzure, c.Endpoint, c.Container, c.AccountName
	}
	switch target.mode {
	case CredentialAnonymous, CredentialClientManaged, CredentialTileboxManaged:
		return target, nil
	case CredentialUnspecified:
		fallthrough
	default:
		return target, invalid
	}
}

func (t sessionTarget) validToken(token string) bool {
	if t.mode == CredentialTileboxManaged {
		return token != ""
	}
	return token == "" && !t.temporary
}

type sessionCache struct {
	target    sessionTarget
	renew     func(context.Context) (*AccessSession, error)
	mu        sync.Mutex
	current   *driver.Session
	refreshAt time.Time
	pending   *refresh
}

type refresh struct {
	done           chan struct{}
	session        *driver.Session
	err            error
	callerCanceled bool
}

func newSessionCache(seed *AccessSession, renew func(context.Context) (*AccessSession, error)) (*sessionCache, error) {
	target, err := targetOf(seed)
	if err != nil {
		return nil, err
	}
	c := &sessionCache{target: target, renew: renew}
	c.store(seed, toDriverSession(seed))
	return c, nil
}

func (c *sessionCache) seed() *driver.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *sessionCache) store(s *AccessSession, ds *driver.Session) {
	c.current = ds
	if s.ExpiresAt != nil {
		// Leave time to send the request, but don't continually refresh short grants.
		lead := min(time.Minute, max(0, time.Until(*s.ExpiresAt)/10))
		c.refreshAt = s.ExpiresAt.Add(-lead)
	}
}

func (c *sessionCache) get(ctx context.Context) (*driver.Session, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if !c.target.temporary || time.Now().Before(c.refreshAt) {
			s := c.current
			c.mu.Unlock()
			return s, nil
		}
		if p := c.pending; p != nil {
			c.mu.Unlock()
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
				return p.session, p.err
			}
		}
		p := &refresh{done: make(chan struct{})}
		c.pending = p
		c.mu.Unlock()
		return c.refresh(ctx, p)
	}
}

func (c *sessionCache) refresh(ctx context.Context, p *refresh) (*driver.Session, error) {
	var s *AccessSession
	var ds *driver.Session
	var err error
	completed := false
	defer func() {
		c.mu.Lock()
		switch {
		case !completed:
			p.err = errors.New("storage session renewal panicked")
		case err != nil:
			p.err = err
		default:
			c.store(s, ds)
			p.session = ds
		}
		c.pending = nil
		close(p.done)
		c.mu.Unlock()
	}()
	s, err = c.renew(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		p.callerCanceled = true
		err = ctxErr
	}
	if err == nil {
		var target sessionTarget
		target, err = targetOf(s)
		if err == nil {
			switch {
			case target != c.target:
				err = errors.New("renewed session changed storage target or credential type")
			case !time.Now().Before(*s.ExpiresAt):
				err = errors.New("renewed storage session has expired")
			default:
				ds = toDriverSession(s)
			}
		}
	}
	completed = true
	if err != nil {
		return nil, err
	}
	return ds, nil
}
