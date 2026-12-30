package storage

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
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

type inflightCall[T any] struct {
	done           chan struct{}
	val            T
	err            error
	callerCanceled bool
}

func (c *inflightCall[T]) wait(ctx context.Context) (T, bool, error) {
	var zero T
	select {
	case <-ctx.Done():
		return zero, false, ctx.Err()
	case <-c.done:
		if err := ctx.Err(); err != nil {
			return zero, false, err
		}
		if c.callerCanceled {
			return zero, true, nil
		}
		return c.val, false, c.err
	}
}

type sessionCache struct {
	target    sessionTarget
	renew     func(context.Context) (*AccessSession, error)
	mu        sync.Mutex
	current   *driver.Session
	refreshAt time.Time
	pending   *inflightCall[*driver.Session]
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
			s, retry, err := p.wait(ctx)
			if retry {
				continue // Elect a caller whose context is still live.
			}
			return s, err
		}
		p := &inflightCall[*driver.Session]{done: make(chan struct{})}
		c.pending = p
		c.mu.Unlock()
		return c.refresh(ctx, p)
	}
}

var errSessionTargetChanged = errors.New("renewed session changed storage target or credential type")

func (c *sessionCache) refresh(ctx context.Context, p *inflightCall[*driver.Session]) (*driver.Session, error) {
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
			p.val = ds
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
				err = errSessionTargetChanged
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

// staticSessionCacheTTL bounds how long non-expiring sessions (static S3 keys, client-managed,
// or anonymous) stay cached before re-validating with the server, limiting staleness after
// out-of-band key rotation, permission changes, or deletion.
const staticSessionCacheTTL = 5 * time.Minute

type (
	sessionKey struct {
		id   uuid.UUID
		perm AccessPermission
	}
	sessionSelector struct {
		id   uuid.UUID
		slug string
		perm AccessPermission
		byID bool
	}
	cachedSession struct {
		cache       *sessionCache
		cachedUntil time.Time // zero for temporary sessions, which renew via sessionCache.refreshAt
	}
	clientSessionStore struct {
		mu       sync.Mutex
		sessions map[sessionKey]cachedSession
		slugToID map[string]uuid.UUID
		inflight map[sessionSelector]*inflightCall[*sessionCache]
	}
)

func newClientSessionStore() *clientSessionStore {
	return &clientSessionStore{
		sessions: make(map[sessionKey]cachedSession),
		slugToID: make(map[string]uuid.UUID),
		inflight: make(map[sessionSelector]*inflightCall[*sessionCache]),
	}
}

func (s *clientSessionStore) recordLocation(loc *Location) {
	if s == nil || loc == nil || loc.ID == uuid.Nil || loc.Slug == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setAliasLocked(loc.Slug, loc.ID)
}

func (s *clientSessionStore) setAliasLocked(slug string, id uuid.UUID) {
	if slug == "" || id == uuid.Nil || s.slugToID[slug] == id {
		return
	}
	changed := false
	if prevID, ok := s.slugToID[slug]; ok {
		s.evictIDLocked(prevID)
		changed = true
	}
	for existingSlug, existingID := range s.slugToID {
		if existingID == id {
			delete(s.slugToID, existingSlug)
			changed = true
		}
	}
	if changed {
		clear(s.inflight)
	}
	s.slugToID[slug] = id
}

func (s *clientSessionStore) evictIDLocked(id uuid.UUID) {
	for k := range s.sessions {
		if k.id == id {
			delete(s.sessions, k)
		}
	}
	for sl, mappedID := range s.slugToID {
		if mappedID == id {
			delete(s.slugToID, sl)
		}
	}
}

func (s *clientSessionStore) evict(slug string, id uuid.UUID) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked(slug, id)
}

func (s *clientSessionStore) evictLocked(slug string, id uuid.UUID) {
	clear(s.inflight)

	mappedID := s.slugToID[slug]
	if mappedID != uuid.Nil {
		s.evictIDLocked(mappedID)
	}
	if id != uuid.Nil && id != mappedID {
		s.evictIDLocked(id)
	}
	if mappedID == uuid.Nil && id == uuid.Nil && slug != "" {
		// Delete(slug) on a location opened only by ID has no slugToID entry;
		// clear cached sessions so the deleted location cannot stay cached by ID.
		clear(s.sessions)
	}
}

func (s *clientSessionStore) evictIfCurrent(target *sessionCache, slug string, perm AccessPermission) {
	if s == nil || target == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.sessions[sessionKey{id: target.target.id, perm: perm}]; ok && cur.cache == target {
		s.evictLocked(slug, target.target.id)
	}
}

func (s *clientSessionStore) lookupOrStart(sel sessionSelector) (*sessionCache, *inflightCall[*sessionCache], bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	locID := sel.id
	if !sel.byID {
		locID = s.slugToID[sel.slug]
	}
	if locID != uuid.Nil {
		sk := sessionKey{id: locID, perm: sel.perm}
		if entry, ok := s.sessions[sk]; ok {
			if entry.cachedUntil.IsZero() || time.Now().Before(entry.cachedUntil) {
				return entry.cache, nil, false
			}
			delete(s.sessions, sk)
		}
	}
	if call, ok := s.inflight[sel]; ok {
		return nil, call, false
	}
	call := &inflightCall[*sessionCache]{done: make(chan struct{})}
	s.inflight[sel] = call
	return nil, call, true
}

func (s *clientSessionStore) open(ctx context.Context, client sessionClient, sel sessionSelector) (*sessionCache, *driver.Session, error) {
	if s == nil {
		cache, err := createSessionCache(ctx, client, sel)
		if err != nil {
			return nil, nil, err
		}
		return cache, cache.seed(), nil
	}

	retried := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		cached, call, leader := s.lookupOrStart(sel)
		switch {
		case cached != nil:
			seed, err := cached.get(ctx)
			if err == nil {
				return cached, seed, nil
			}
			recoverable := errors.Is(err, errSessionTargetChanged) || (!sel.byID && connect.CodeOf(err) == connect.CodeNotFound)
			if recoverable && !retried {
				retried = true
				s.evictIfCurrent(cached, sel.slug, sel.perm)
				continue
			}
			return nil, nil, err
		case leader:
			if err := s.createAndStore(ctx, client, sel, call); err != nil {
				return nil, nil, err
			}
			return call.val, call.val.seed(), nil
		default:
			cache, retry, err := call.wait(ctx)
			if retry {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			return cache, cache.seed(), nil
		}
	}
}

func (s *clientSessionStore) createAndStore(
	ctx context.Context,
	client sessionClient,
	sel sessionSelector,
	call *inflightCall[*sessionCache],
) error {
	var cache *sessionCache
	var err error
	completed := false
	defer func() {
		s.mu.Lock()
		stillCurrent := s.inflight[sel] == call
		if stillCurrent {
			delete(s.inflight, sel)
		}
		switch {
		case !completed:
			call.err = errors.New("storage session creation panicked")
		case err != nil:
			call.err = err
		default:
			if stillCurrent {
				locID := cache.target.id
				if !sel.byID {
					s.setAliasLocked(sel.slug, locID)
				}
				entry := cachedSession{cache: cache}
				if !cache.target.temporary {
					entry.cachedUntil = time.Now().Add(staticSessionCacheTTL)
				}
				s.sessions[sessionKey{id: locID, perm: sel.perm}] = entry
			}
			call.val = cache
		}
		close(call.done)
		s.mu.Unlock()
	}()

	cache, err = createSessionCache(ctx, client, sel)
	if ctxErr := ctx.Err(); ctxErr != nil {
		call.callerCanceled = true
		err = ctxErr
	}
	completed = true
	return err
}
