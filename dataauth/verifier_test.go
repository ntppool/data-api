package dataauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/time/rate"

	"go.ntppool.org/data-api/dataauth/dataauthtest"
)

var testNow = time.Date(2026, 11, 26, 8, 30, 0, 0, time.UTC)

func newTestVerifier(t *testing.T, issuer string, jwks *dataauthtest.JWKS) *Verifier {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	v, err := NewVerifier(ctx, Config{
		Issuer:     issuer,
		JWKSURL:    jwks.URL(),
		HTTPClient: jwks.Client(),
		Now:        func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewVerifier: %s", err)
	}
	return v
}

// waitFetched waits until the background fetch has run at least n times
// and, if loaded, until a key set has loaded.
func waitFetched(t *testing.T, v *Verifier, jwks *dataauthtest.JWKS, n int64, loaded bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if jwks.Fetches() >= n && (!loaded || v.keys.loaded.Load()) {
			// The fetch counter moves before the set is stored; take the
			// fetch lock so a fetch in progress has finished.
			v.keys.fetchMu.Lock()
			v.keys.fetchMu.Unlock() //nolint:staticcheck // waiting for the fetch to end
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("JWKS not fetched (%d fetches, loaded %t)", jwks.Fetches(), v.keys.loaded.Load())
}

func TestVerifierConfig(t *testing.T) {
	for _, cfg := range []Config{
		{},
		{Issuer: dataauthtest.ProductionIssuer},
		{JWKSURL: "https://api.ntppool.dev/.well-known/jwks.json"},
		{Issuer: "http://api.ntppool.dev", JWKSURL: "https://api.ntppool.dev/.well-known/jwks.json"},
		{Issuer: dataauthtest.ProductionIssuer, JWKSURL: "http://api.ntppool.dev/.well-known/jwks.json"},
		{Issuer: dataauthtest.ProductionIssuer, JWKSURL: "https:///jwks.json"},
		{Issuer: dataauthtest.ProductionIssuer, JWKSURL: "https://api.ntppool.dev/jwks.json?x=1"},
		{Issuer: dataauthtest.ProductionIssuer, JWKSURL: "api.ntppool.dev/jwks.json"},
	} {
		if _, err := NewVerifier(t.Context(), cfg); err == nil {
			t.Errorf("NewVerifier(%+v) succeeded, want an error", cfg)
		}
	}
}

func TestVerifierClaims(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	rs := dataauthtest.NewRS256(t, "rs")
	stranger := dataauthtest.NewES384(t, "es") // same kid, key not in the set
	unknown := dataauthtest.NewES384(t, "unknown")
	jwks := dataauthtest.NewJWKS(t, es, rs)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)

	since := testNow.Add(-30 * 24 * time.Hour)
	base := func() jwt.MapClaims {
		return dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, nil, []map[string]any{
			dataauthtest.VendorZoneGrant("alpha.pool.ntp.org", since),
		})
	}
	with := func(name string, value any) jwt.MapClaims {
		c := base()
		if value == nil {
			delete(c, name)
		} else {
			c[name] = value
		}
		return c
	}
	grant := func(g map[string]any) string {
		return es.Mint(t, nil, with("grants", []map[string]any{g}))
	}

	valid := []struct {
		name  string
		token string
	}{
		{"ES384", es.Mint(t, nil, base())},
		{"RS256", rs.Mint(t, nil, base())},
		{"typ application/at+jwt", es.Mint(t, map[string]any{"typ": "application/at+jwt"}, base())},
		{"iat 15s ahead", es.Mint(t, nil, with("iat", testNow.Add(15*time.Second).Unix()))},
		{"exp 1s ahead", es.Mint(t, nil, with("exp", testNow.Add(time.Second).Unix()))},
		{"several scopes", es.Mint(t, nil, with("scope", "user:read data:read"))},
		{"other environment", es.Mint(t, nil, with("environment", "beta"))},
		{"aud string", es.Mint(t, nil, with("aud", "data-api"))},
	}
	for _, tc := range valid {
		p, err := v.Verify(t.Context(), tc.token)
		if err != nil {
			t.Errorf("%s: %s", tc.name, err)
			continue
		}
		if s, ok := p.VendorZoneAccess("alpha.pool.ntp.org"); !ok || !s.Equal(time.Unix(since.Unix(), 0)) {
			t.Errorf("%s: alpha access = %s, %t", tc.name, s, ok)
		}
	}

	invalid := []struct {
		name  string
		token string
	}{
		{"no iss", es.Mint(t, nil, with("iss", nil))},
		{"beta iss", es.Mint(t, nil, with("iss", dataauthtest.BetaIssuer))},
		{"iss with trailing slash", es.Mint(t, nil, with("iss", dataauthtest.ProductionIssuer+"/"))},
		{"no aud", es.Mint(t, nil, with("aud", nil))},
		{"other aud", es.Mint(t, nil, with("aud", []string{"ntppool-api"}))},
		{"no iat", es.Mint(t, nil, with("iat", nil))},
		{"no exp", es.Mint(t, nil, with("exp", nil))},
		{"no sub", es.Mint(t, nil, with("sub", nil))},
		{"no client_id", es.Mint(t, nil, with("client_id", nil))},
		{"no jti", es.Mint(t, nil, with("jti", nil))},
		{"no typ", es.Mint(t, map[string]any{"typ": nil}, base())},
		{"typ JWT", es.Mint(t, map[string]any{"typ": "JWT"}, base())},
		{"no kid", es.Mint(t, map[string]any{"kid": nil}, base())},
		{"no scope", es.Mint(t, nil, with("scope", nil))},
		{"other scope", es.Mint(t, nil, with("scope", "user:read"))},
		{"scope prefix", es.Mint(t, nil, with("scope", "data:readwrite"))},
		{"bad signature", stranger.Mint(t, nil, base())},
		{"unknown kid", unknown.Mint(t, nil, base())},
		{"malformed", "not.a.token"},
		{"empty", ""},
		{"exp == now", es.Mint(t, nil, with("exp", testNow.Unix()))},
		{"expired", es.Mint(t, nil, with("exp", testNow.Add(-time.Second).Unix()))},
		{"iat 16s ahead", es.Mint(t, nil, with("iat", testNow.Add(16*time.Second).Unix()))},
		{"exp == iat", es.Mint(t, nil, func() jwt.MapClaims {
			c := base()
			c["iat"] = testNow.Add(10 * time.Second).Unix()
			c["exp"] = testNow.Add(10 * time.Second).Unix()
			return c
		}())},
		{"grant without name", grant(map[string]any{"type": "vendor_zone", "since": since.Unix()})},
		{"grant with upper case", grant(dataauthtest.VendorZoneGrant("Alpha.pool.ntp.org", since))},
		{"grant with trailing dot", grant(dataauthtest.VendorZoneGrant("alpha.pool.ntp.org.", since))},
		{"grant with bare label", grant(dataauthtest.VendorZoneGrant("alpha", since))},
		{"grant without since", grant(map[string]any{"type": "vendor_zone", "name": "alpha.pool.ntp.org"})},
		{"grant with since 0", grant(map[string]any{"type": "vendor_zone", "name": "alpha.pool.ntp.org", "since": 0})},
		{"grant with negative since", grant(map[string]any{"type": "vendor_zone", "name": "alpha.pool.ntp.org", "since": -1})},
		{"grant with numeric name", grant(map[string]any{"type": "vendor_zone", "name": 7, "since": since.Unix()})},
		{"grant with string since", grant(map[string]any{"type": "vendor_zone", "name": "alpha.pool.ntp.org", "since": "1700000000"})},
		{"grant that isn't an object", es.Mint(t, nil, with("grants", []any{"alpha.pool.ntp.org"}))},
	}
	for _, tc := range invalid {
		_, err := v.Verify(t.Context(), tc.token)
		if !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", tc.name, err)
		}
	}

	// HS256 with the public key as the secret, the classic confusion.
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, base())
	hs.Header["kid"] = "es"
	hs.Header["typ"] = "at+jwt"
	raw, err := hs.SignedString([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(t.Context(), raw); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("HS256: err = %v, want ErrInvalidToken", err)
	}
}

func TestVerifierPrincipal(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	jwks := dataauthtest.NewJWKS(t, es)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)

	since := testNow.Add(-24 * time.Hour)
	c := dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"monitor_admin"}, []map[string]any{
		dataauthtest.VendorZoneGrant("alpha.pool.ntp.org", since),
		{"type": "monitor", "name": "Anything Goes", "since": 0},
		{"type": "monitor", "name": 123, "since": "2026-01-01", "extra": []int{1}},
	})
	p, err := v.Verify(t.Context(), es.Mint(t, nil, c))
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user:u-test" || p.ClientID != "ntppool-web" || p.TokenID != "jti-test" || p.Environment != "prod" {
		t.Errorf("principal = %+v", p)
	}
	if len(p.Grants) != 1 {
		t.Errorf("grants = %+v, want the vendor_zone grant only", p.Grants)
	}
	if _, ok := p.VendorZoneAccess("bravo.pool.ntp.org"); ok {
		t.Error("access to bravo without a grant")
	}
	if _, ok := p.VendorZoneAccess("alpha.vendors.example.net"); ok {
		t.Error("access to alpha in another root")
	}

	staff := dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil)
	p, err = v.Verify(t.Context(), es.Mint(t, nil, staff))
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := p.VendorZoneAccess("zulu.pool.ntp.org"); !ok || !s.IsZero() {
		t.Errorf("staff access = %s, %t; want unlimited", s, ok)
	}
}

// A token from another environment's issuer is refused even when its key
// is in the set; a verifier for that issuer accepts it.
func TestVerifierIssuer(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	jwks := dataauthtest.NewJWKS(t, es)
	beta := es.Mint(t, nil, dataauthtest.Claims(dataauthtest.BetaIssuer, testNow, nil, []map[string]any{
		dataauthtest.VendorZoneGrant("alpha.pool.ntp.org", testNow.Add(-time.Hour)),
	}))

	prod := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, prod, jwks, 1, true)
	if _, err := prod.Verify(t.Context(), beta); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("production verifier: err = %v, want ErrInvalidToken", err)
	}

	betaV := newTestVerifier(t, dataauthtest.BetaIssuer, jwks)
	waitFetched(t, betaV, jwks, 2, true)
	if _, err := betaV.Verify(t.Context(), beta); err != nil {
		t.Errorf("beta verifier: %s", err)
	}
}

func TestVerifierKeysUnavailable(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	jwks := dataauthtest.NewJWKS(t, es)
	jwks.SetFailing(true)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, false)

	token := es.Mint(t, nil, dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil))
	if _, err := v.Verify(t.Context(), token); !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("err = %v, want ErrKeysUnavailable", err)
	}
	// A bad typ is a bad token whether or not keys have loaded.
	if _, err := v.Verify(t.Context(), es.Mint(t, map[string]any{"typ": "JWT"}, dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, nil, nil))); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("typ JWT: err = %v, want ErrInvalidToken", err)
	}

	// Once the set loads, the token verifies.
	jwks.SetFailing(false)
	if err := v.keys.fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(t.Context(), token); err != nil {
		t.Errorf("after load: %s", err)
	}
}

func TestVerifierJWKSRotation(t *testing.T) {
	a := dataauthtest.NewES384(t, "a")
	b := dataauthtest.NewRS256(t, "b")
	jwks := dataauthtest.NewJWKS(t, a)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)

	claims := dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil)
	tokA, tokB := a.Mint(t, nil, claims), b.Mint(t, nil, claims)

	if _, err := v.Verify(t.Context(), tokA); err != nil {
		t.Fatalf("A: %s", err)
	}
	if got := jwks.Fetches(); got != 1 {
		t.Fatalf("fetches after A = %d, want 1", got)
	}

	// B is published; a token signed by it triggers one refresh.
	jwks.SetKeys(t, a, b)
	if _, err := v.Verify(t.Context(), tokB); err != nil {
		t.Fatalf("B: %s", err)
	}
	if got := jwks.Fetches(); got != 2 {
		t.Fatalf("fetches after B = %d, want 2", got)
	}
	for name, tok := range map[string]string{"A": tokA, "B": tokB} {
		if _, err := v.Verify(t.Context(), tok); err != nil {
			t.Errorf("%s after refresh: %s", name, err)
		}
	}

	// Unknown kids don't each cause a fetch.
	for range 5 {
		c := dataauthtest.NewES384(t, "c")
		if _, err := v.Verify(t.Context(), c.Mint(t, nil, claims)); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("unknown kid: err = %v, want ErrInvalidToken", err)
		}
	}
	if got := jwks.Fetches(); got > 2 {
		t.Errorf("fetches after unknown kids = %d, want 2", got)
	}

	// During an outage the cached keys keep working, also after a failed
	// refresh.
	jwks.SetFailing(true)
	if err := v.keys.fetch(t.Context()); err == nil {
		t.Fatal("fetch during the outage succeeded")
	}
	for name, tok := range map[string]string{"A": tokA, "B": tokB} {
		if _, err := v.Verify(t.Context(), tok); err != nil {
			t.Errorf("%s during the outage: %s", name, err)
		}
	}
}

// The default client doesn't follow redirects, so the set comes only from
// the configured URL.
func TestVerifierNoRedirects(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	jwks := dataauthtest.NewJWKS(t, es)
	redirect := httptest.NewTLSServer(http.RedirectHandler(jwks.URL(), http.StatusFound))
	t.Cleanup(redirect.Close)

	client := defaultHTTPClient()
	client.Transport = redirect.Client().Transport // trust the test certificate
	keys, err := newKeySource(redirect.URL+"/.well-known/jwks.json", client)
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.fetch(t.Context()); err == nil {
		t.Fatal("fetch followed the redirect")
	}
	if jwks.Fetches() != 0 {
		t.Errorf("the redirect target was fetched %d times", jwks.Fetches())
	}
}

// A key the verifier can't use is skipped; the rest of the set loads. A
// set with no usable key fails the fetch and keeps the last good set.
func TestVerifierUnusableKeys(t *testing.T) {
	es := dataauthtest.NewES384(t, "es")
	sym := json.RawMessage(`{"kty":"oct","kid":"sym","k":"c2VjcmV0LXNlY3JldC1zZWNyZXQ"}`)
	jwks := dataauthtest.NewJWKS(t)
	jwks.SetKeysWithRaw(t, []json.RawMessage{sym}, es)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)

	token := es.Mint(t, nil, dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil))
	if _, err := v.Verify(t.Context(), token); err != nil {
		t.Fatalf("with a symmetric key in the set: %s", err)
	}

	jwks.SetKeysWithRaw(t, []json.RawMessage{sym})
	if err := v.keys.fetch(t.Context()); err == nil {
		t.Fatal("fetch of a set without usable keys succeeded")
	}
	if _, err := v.Verify(t.Context(), token); err != nil {
		t.Errorf("after a failed fetch: %s", err)
	}
}

// The refetch for an unknown kid finishes even when the request that
// triggered it goes away.
func TestVerifierUnknownKIDRefetchOutlivesRequest(t *testing.T) {
	a := dataauthtest.NewES384(t, "a")
	b := dataauthtest.NewES384(t, "b")
	jwks := dataauthtest.NewJWKS(t, a)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)

	claims := dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil)
	tokB := b.Mint(t, nil, claims)
	jwks.SetKeys(t, a, b)
	jwks.SetDelay(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, _ = v.Verify(ctx, tokB)
	jwks.SetDelay(0)

	// B loaded without another fetch, although the limiter allows none.
	if _, err := v.Verify(t.Context(), tokB); err != nil {
		t.Errorf("B after the cancelled request: %s", err)
	}
	if got := jwks.Fetches(); got != 2 {
		t.Errorf("fetches = %d, want 2", got)
	}
}

// The limiter allows another unknown-kid refetch after its interval, and a
// request waits at most unknownKIDWaitMax for it.
func TestVerifierUnknownKIDLimiter(t *testing.T) {
	a := dataauthtest.NewES384(t, "a")
	jwks := dataauthtest.NewJWKS(t, a)
	v := newTestVerifier(t, dataauthtest.ProductionIssuer, jwks)
	waitFetched(t, v, jwks, 1, true)
	claims := dataauthtest.Claims(dataauthtest.ProductionIssuer, testNow, []string{"vendor_admin"}, nil)
	unknown := dataauthtest.NewES384(t, "unknown").Mint(t, nil, claims)

	_, _ = v.Verify(t.Context(), unknown) // uses the limiter's token
	if got := jwks.Fetches(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
	start := time.Now()
	_, _ = v.Verify(t.Context(), unknown)
	if d := time.Since(start); d > unknownKIDWaitMax+time.Second {
		t.Errorf("a request waited %s for the limiter", d)
	}
	if got := jwks.Fetches(); got != 2 {
		t.Errorf("fetches = %d after a limited request, want 2", got)
	}

	// With a short interval, a later unknown kid refetches again.
	v.keys.unknown = rate.NewLimiter(rate.Every(50*time.Millisecond), 1)
	_, _ = v.Verify(t.Context(), unknown)
	time.Sleep(60 * time.Millisecond)
	_, _ = v.Verify(t.Context(), unknown)
	if got := jwks.Fetches(); got != 4 {
		t.Errorf("fetches = %d, want 4", got)
	}
}

// run refetches the set on its interval.
func TestKeySourceRefresh(t *testing.T) {
	a := dataauthtest.NewES384(t, "a")
	jwks := dataauthtest.NewJWKS(t, a)
	keys, err := newKeySource(jwks.URL(), jwks.Client())
	if err != nil {
		t.Fatal(err)
	}
	keys.refreshEvery = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go keys.run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for jwks.Fetches() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := jwks.Fetches(); got < 3 {
		t.Errorf("fetches = %d, want at least 3", got)
	}
}

// run makes no request once its context is done; the server tests rely on
// this to start a verifier without network access.
func TestKeySourceRunCancelled(t *testing.T) {
	jwks := dataauthtest.NewJWKS(t, dataauthtest.NewES384(t, "a"))
	keys, err := newKeySource(jwks.URL(), jwks.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	keys.run(ctx)
	if got := jwks.Fetches(); got != 0 {
		t.Errorf("fetches = %d, want 0", got)
	}
}
