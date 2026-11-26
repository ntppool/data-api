package dataauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MicahParks/jwkset"
	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/time/rate"

	"go.ntppool.org/common/logger"
)

var (
	// ErrInvalidToken is returned for a token that is missing, malformed,
	// expired, unverifiable, or not a data token for this issuer.
	ErrInvalidToken = errors.New("invalid token")
	// ErrKeysUnavailable is returned while no JWKS key set has loaded.
	ErrKeysUnavailable = errors.New("token signing keys not loaded")
)

const (
	jwksTimeout         = 2 * time.Second
	jwksMaxBytes        = 1 << 20
	jwksRefreshInterval = 5 * time.Minute
	// An unknown kid refreshes the key set at most this often, and a
	// request waits at most unknownKIDWaitMax for its turn.
	unknownKIDInterval = 10 * time.Second
	unknownKIDWaitMax  = 100 * time.Millisecond
	// maxIssuedAtSkew is how far in the future iat may be.
	maxIssuedAtSkew = 15 * time.Second
)

// validMethods are the signing algorithms ntp/api uses.
var validMethods = []string{"ES384", "RS256"}

// Config configures a Verifier.
type Config struct {
	// Issuer is the exact iss value tokens must carry, ntp/api's APIHost.
	Issuer string
	// JWKSURL is the HTTPS URL of ntp/api's public JWK Set.
	JWKSURL string
	// HTTPClient fetches the JWK Set. nil means a client with a 2 second
	// timeout that doesn't follow redirects.
	HTTPClient *http.Client
	// Now is the clock for token times. nil means time.Now.
	Now func() time.Time
}

func (c Config) validate() error {
	for _, s := range []struct{ name, value string }{
		{"issuer", c.Issuer},
		{"JWKS URL", c.JWKSURL},
	} {
		u, err := url.Parse(s.value)
		if err != nil {
			return fmt.Errorf("data token %s: %w", s.name, err)
		}
		if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("data token %s %q: want an https URL with a host and no user, query or fragment", s.name, s.value)
		}
	}
	return nil
}

// Verifier checks data tokens against the issuer's JWK Set.
type Verifier struct {
	issuer string
	now    func() time.Time
	parser *jwt.Parser
	keys   *keySource
}

// NewVerifier validates the config and starts fetching the JWK Set in the
// background; it doesn't fail or block on the first fetch. The key set is
// refetched every five minutes and when a token names an unknown kid, until
// ctx is done.
func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient()
	}

	keys, err := newKeySource(cfg.JWKSURL, client)
	if err != nil {
		return nil, err
	}

	v := &Verifier{
		issuer: cfg.Issuer,
		now:    now,
		keys:   keys,
		// No leeway: iat is checked in Verify with its own limit.
		parser: jwt.NewParser(
			jwt.WithValidMethods(validMethods),
			jwt.WithIssuer(cfg.Issuer),
			jwt.WithAudience(Audience),
			jwt.WithExpirationRequired(),
			jwt.WithTimeFunc(now),
		),
	}

	go keys.run(ctx)

	return v, nil
}

// defaultHTTPClient has a 2 second timeout and doesn't follow redirects: a
// redirect response fails the fetch.
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: jwksTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Verify checks the raw token and returns its principal. Errors wrap
// ErrInvalidToken, or are ErrKeysUnavailable while no key set has loaded.
func (v *Verifier) Verify(ctx context.Context, raw string) (Principal, error) {
	if raw == "" {
		return Principal{}, fmt.Errorf("%w: empty token", ErrInvalidToken)
	}

	var c claims
	_, err := v.parser.ParseWithClaims(raw, &c, v.keyfunc(ctx))
	if err != nil {
		if errors.Is(err, ErrKeysUnavailable) {
			return Principal{}, ErrKeysUnavailable
		}
		return Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}

	if err := v.checkClaims(&c); err != nil {
		return Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}

	p := Principal{
		Subject:     c.Subject,
		ClientID:    c.ClientID,
		TokenID:     c.ID,
		Environment: c.Environment,
		Roles:       c.Roles,
	}
	for _, raw := range c.Grants {
		// Read the type first: a grant of another type may have another
		// shape, and is ignored whatever it holds.
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return Principal{}, fmt.Errorf("%w: grant: %w", ErrInvalidToken, err)
		}
		switch head.Type {
		case GrantVendorZone:
			var g Grant
			if err := json.Unmarshal(raw, &g); err != nil {
				return Principal{}, fmt.Errorf("%w: vendor_zone grant: %w", ErrInvalidToken, err)
			}
			if !isCanonicalName(g.Name) {
				return Principal{}, fmt.Errorf("%w: vendor_zone grant name %q is not canonical", ErrInvalidToken, g.Name)
			}
			if g.Since <= 0 {
				return Principal{}, fmt.Errorf("%w: vendor_zone grant %q has no since", ErrInvalidToken, g.Name)
			}
			p.Grants = append(p.Grants, g)
		default:
			// Grants of types this server doesn't know are ignored.
		}
	}
	return p, nil
}

// checkClaims checks the claims the parser doesn't: the required RFC 9068
// claims, iat, and the scope.
func (v *Verifier) checkClaims(c *claims) error {
	switch {
	case c.Subject == "":
		return errors.New("no sub")
	case c.ClientID == "":
		return errors.New("no client_id")
	case c.ID == "":
		return errors.New("no jti")
	case c.IssuedAt == nil:
		return errors.New("no iat")
	}
	iat := c.IssuedAt.Time
	if iat.After(v.now().Add(maxIssuedAtSkew)) {
		return errors.New("iat is in the future")
	}
	// The parser has required exp.
	if !c.ExpiresAt.After(iat) {
		return errors.New("exp is not after iat")
	}
	if !hasScope(c.Scope, Scope) {
		return fmt.Errorf("scope %q lacks %s", c.Scope, Scope)
	}
	return nil
}

func hasScope(scopes, want string) bool {
	for s := range strings.FieldsSeq(scopes) {
		if s == want {
			return true
		}
	}
	return false
}

// keyfunc checks the header and returns the token's verification key.
func (v *Verifier) keyfunc(ctx context.Context) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		typ, _ := t.Header["typ"].(string)
		if !strings.EqualFold(typ, "at+jwt") && !strings.EqualFold(typ, "application/at+jwt") {
			return nil, fmt.Errorf("typ %q is not at+jwt", typ)
		}
		if kid, _ := t.Header["kid"].(string); kid == "" {
			return nil, errors.New("no kid")
		}
		return v.keys.key(ctx, t)
	}
}

// keySource holds the JWK Set from one URL. It replaces the whole set on
// each successful fetch and keeps the last good set when a fetch fails.
type keySource struct {
	url     string
	client  *http.Client
	store   jwkset.Storage
	kf      keyfunc.Keyfunc
	loaded  atomic.Bool
	fetchMu sync.Mutex
	// unknown limits the refetches for unknown kids; refreshEvery is the
	// interval of run's refetches.
	unknown      *rate.Limiter
	refreshEvery time.Duration
}

func newKeySource(u string, client *http.Client) (*keySource, error) {
	store := jwkset.NewMemoryStorage()
	kf, err := keyfunc.New(keyfunc.Options{Storage: store})
	if err != nil {
		return nil, err
	}
	return &keySource{
		url:          u,
		client:       client,
		store:        store,
		kf:           kf,
		unknown:      rate.NewLimiter(rate.Every(unknownKIDInterval), 1),
		refreshEvery: jwksRefreshInterval,
	}, nil
}

func (s *keySource) run(ctx context.Context) {
	log := logger.FromContext(ctx)
	refresh := func() {
		if err := s.fetch(ctx); err != nil && ctx.Err() == nil {
			log.ErrorContext(ctx, "data token JWKS fetch failed", "url", s.url, "err", err)
		}
	}
	refresh()
	t := time.NewTicker(s.refreshEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			refresh()
		}
	}
}

// key returns the token's key. On an unknown kid it refetches the set,
// at most once per unknownKIDInterval, and tries again.
func (s *keySource) key(ctx context.Context, t *jwt.Token) (any, error) {
	k, err := s.kf.KeyfuncCtx(ctx)(t)
	if err == nil || !errors.Is(err, jwkset.ErrKeyNotFound) {
		return k, err
	}

	wctx, cancel := context.WithTimeout(ctx, unknownKIDWaitMax)
	werr := s.unknown.Wait(wctx)
	cancel()
	if werr == nil {
		// Not cancelled with the request: a client that goes away must
		// not use up the refetch the limiter just allowed. fetch has its
		// own timeout.
		if ferr := s.fetch(context.WithoutCancel(ctx)); ferr != nil {
			logger.FromContext(ctx).WarnContext(ctx, "data token JWKS fetch for unknown kid failed", "url", s.url, "err", ferr)
		}
		k, err = s.kf.KeyfuncCtx(ctx)(t)
	}
	if err != nil && !s.loaded.Load() {
		return nil, ErrKeysUnavailable
	}
	return k, err
}

func (s *keySource) fetch(ctx context.Context) error {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, jwksTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	var set jwkset.JWKSMarshal
	if err := json.NewDecoder(io.LimitReader(resp.Body, jwksMaxBytes)).Decode(&set); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	// A key this verifier can't use (a symmetric key, an unknown "use"
	// value) is logged and skipped, so one odd key doesn't stop the set
	// from refreshing.
	keys := make([]jwkset.JWK, 0, len(set.Keys))
	var skipped []error
	for _, m := range set.Keys {
		jwk, err := jwkset.NewJWKFromMarshal(m, jwkset.JWKMarshalOptions{}, jwkset.JWKValidateOptions{})
		if err != nil {
			skipped = append(skipped, fmt.Errorf("key %q: %w", m.KID, err))
			continue
		}
		keys = append(keys, jwk)
	}
	if len(keys) == 0 {
		return fmt.Errorf("no usable keys: %w", errors.Join(skipped...))
	}
	if len(skipped) > 0 {
		logger.FromContext(ctx).WarnContext(ctx, "data token JWKS keys skipped", "url", s.url, "err", errors.Join(skipped...))
	}
	if err := s.store.KeyReplaceAll(ctx, keys); err != nil {
		return err
	}
	s.loaded.Store(true)
	return nil
}
