package bucket

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	storage "github.com/tilebox/tilebox-go/storage/v1"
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
	mode                                        storage.CredentialMode
	provider, endpoint, bucket, region, account string
	pathStyle, temporary, requesterPays         bool
	sasScope                                    string
}

func targetOf(s *storage.AccessSession) (sessionTarget, error) {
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
		return target, errors.New("local directory: use os.OpenRoot with the location's path")
	case s.S3 != nil:
		c := s.S3
		target.mode = c.CredentialMode
		if !s3Component.MatchString(c.Bucket) || c.Bucket == "." || c.Bucket == ".." || strings.HasPrefix(c.Bucket, "arn:") ||
			!s3Component.MatchString(c.Region) || !validOrigin(c.Endpoint) || (c.SessionToken != "") != target.temporary {
			return target, invalid
		}
		if target.mode == storage.CredentialTileboxManaged {
			if c.AccessKeyID == "" || c.SecretAccessKey == "" {
				return target, invalid
			}
		} else if c.AccessKeyID != "" || c.SecretAccessKey != "" || c.SessionToken != "" {
			return target, invalid
		}
		if c.RequesterPays && target.mode == storage.CredentialAnonymous {
			return target, errors.New("AWS Requester Pays requires authenticated access")
		}
		target.provider, target.endpoint, target.bucket, target.region, target.pathStyle = "s3", c.Endpoint, c.Bucket, c.Region, c.ForcePathStyle
		target.requesterPays = c.RequesterPays
	case s.GCS != nil:
		target.mode = s.GCS.CredentialMode
		if !bucketName.MatchString(s.GCS.Bucket) || !target.validToken(s.GCS.AccessToken) {
			return target, invalid
		}
		target.provider, target.bucket = "gcs", s.GCS.Bucket
	case s.Azure != nil:
		c := s.Azure
		target.mode = c.CredentialMode
		if !validOrigin(c.Endpoint) || !accountName.MatchString(c.AccountName) || !bucketName.MatchString(c.Container) || !target.validToken(c.SASToken) {
			return target, invalid
		}
		target.provider, target.endpoint, target.bucket, target.account = "azure", c.Endpoint, c.Container, c.AccountName
		if !target.temporary {
			break
		}
		values, err := url.ParseQuery(c.SASToken)
		if err != nil || strings.HasPrefix(c.SASToken, "?") || len(values["sig"]) != 1 || values.Get("sig") == "" {
			return target, invalid
		}
		scope := url.Values{}
		for _, key := range []string{"sp", "sr", "spr", "sip"} {
			if len(values[key]) > 1 {
				return target, invalid
			}
			if values.Has(key) {
				scope.Set(key, values.Get(key))
			}
		}
		target.sasScope = scope.Encode()
	}
	switch target.mode {
	case storage.CredentialAnonymous, storage.CredentialClientManaged, storage.CredentialTileboxManaged:
		return target, nil
	case storage.CredentialUnspecified:
		fallthrough
	default:
		return target, invalid
	}
}

func (t sessionTarget) validToken(token string) bool {
	if t.mode == storage.CredentialTileboxManaged {
		return token != "" && t.temporary
	}
	return token == "" && !t.temporary
}

type sessionCache struct {
	target    sessionTarget
	renew     func(context.Context) (*storage.AccessSession, error)
	mu        sync.Mutex
	current   *storage.AccessSession
	refreshAt time.Time
	pending   *refresh
}

type refresh struct {
	done           chan struct{}
	session        *storage.AccessSession
	err            error
	callerCanceled bool
}

func newSessionCache(seed *storage.AccessSession, renew func(context.Context) (*storage.AccessSession, error)) (*sessionCache, error) {
	target, err := targetOf(seed)
	if err != nil {
		return nil, err
	}
	c := &sessionCache{target: target, renew: renew}
	c.store(seed)
	return c, nil
}

func (c *sessionCache) store(s *storage.AccessSession) {
	c.current = s
	if s.ExpiresAt != nil {
		// Leave time to send the request, but don't continually refresh short grants.
		lead := min(time.Minute, max(0, time.Until(*s.ExpiresAt)/10))
		c.refreshAt = s.ExpiresAt.Add(-lead)
	}
}

func (c *sessionCache) get(ctx context.Context) (*storage.AccessSession, error) {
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

func (c *sessionCache) refresh(ctx context.Context, p *refresh) (*storage.AccessSession, error) {
	var s *storage.AccessSession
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
			c.store(s)
			p.session = s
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
			}
		}
	}
	completed = true
	if err != nil {
		return nil, err
	}
	return s, nil
}
