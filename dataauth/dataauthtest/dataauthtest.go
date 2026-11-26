// Package dataauthtest has test helpers for data tokens: signing keys, a
// TLS JWK Set server and token minting.
package dataauthtest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MicahParks/jwkset"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// ProductionIssuer is the production ntp/api issuer.
	ProductionIssuer = "https://api.ntppool.dev"
	// BetaIssuer is the beta ntp/api issuer.
	BetaIssuer = "https://beta-api.ntppool.dev"
)

// Key is a signing key with its kid.
type Key struct {
	KID     string
	Private crypto.Signer
	Method  jwt.SigningMethod
}

// NewES384 returns a new P-384 key signing ES384.
func NewES384(t testing.TB, kid string) *Key {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Key{KID: kid, Private: k, Method: jwt.SigningMethodES384}
}

// NewRS256 returns a new 2048-bit RSA key signing RS256.
func NewRS256(t testing.TB, kid string) *Key {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &Key{KID: kid, Private: k, Method: jwt.SigningMethodRS256}
}

// Mint signs claims with the key. The header gets the key's kid and typ
// "at+jwt"; entries in header replace them, and a nil value removes one.
func (k *Key) Mint(t testing.TB, header map[string]any, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(k.Method, claims)
	tok.Header["kid"] = k.KID
	tok.Header["typ"] = "at+jwt"
	for name, v := range header {
		if v == nil {
			delete(tok.Header, name)
			continue
		}
		tok.Header[name] = v
	}
	s, err := tok.SignedString(k.Private)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Claims returns valid data token claims issued by issuer at now, with
// the given roles and grants (each {"type", "name", "since"}).
func Claims(issuer string, now time.Time, roles []string, grants []map[string]any) jwt.MapClaims {
	if roles == nil {
		roles = []string{}
	}
	if grants == nil {
		grants = []map[string]any{}
	}
	return jwt.MapClaims{
		"iss":         issuer,
		"aud":         []string{"data-api"},
		"sub":         "user:u-test",
		"client_id":   "ntppool-web",
		"jti":         "jti-test",
		"iat":         now.Add(-time.Minute).Unix(),
		"exp":         now.Add(9 * time.Minute).Unix(),
		"environment": "prod",
		"scope":       "data:read",
		"roles":       roles,
		"grants":      grants,
	}
}

// VendorZoneGrant returns a vendor_zone grant claim.
func VendorZoneGrant(name string, since time.Time) map[string]any {
	return map[string]any{"type": "vendor_zone", "name": name, "since": since.Unix()}
}

// JWKS serves a JWK Set over TLS and counts the fetches.
type JWKS struct {
	Server *httptest.Server

	mu      sync.Mutex
	body    []byte
	failing bool
	delay   time.Duration
	fetches atomic.Int64
}

// NewJWKS starts a JWK Set server with the public halves of keys. It is
// closed when the test ends.
func NewJWKS(t testing.TB, keys ...*Key) *JWKS {
	t.Helper()
	j := &JWKS{}
	j.SetKeys(t, keys...)
	j.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		j.fetches.Add(1)
		j.mu.Lock()
		failing, body, delay := j.failing, j.body, j.delay
		j.mu.Unlock()
		time.Sleep(delay)
		if failing {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(j.Server.Close)
	return j
}

// URL is the JWK Set URL.
func (j *JWKS) URL() string { return j.Server.URL + "/.well-known/jwks.json" }

// Client trusts the server's certificate.
func (j *JWKS) Client() *http.Client { return j.Server.Client() }

// Fetches is how many requests the server has had.
func (j *JWKS) Fetches() int64 { return j.fetches.Load() }

// SetFailing makes the server answer 503 while failing is true.
func (j *JWKS) SetFailing(failing bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failing = failing
}

// SetDelay makes the server wait d before each answer.
func (j *JWKS) SetDelay(d time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.delay = d
}

// SetKeys replaces the served set with the public halves of keys.
func (j *JWKS) SetKeys(t testing.TB, keys ...*Key) {
	t.Helper()
	j.SetKeysWithRaw(t, nil, keys...)
}

// SetKeysWithRaw serves the public halves of keys followed by the raw JWKs
// in raw, for keys a JWK Set may hold but a verifier can't use.
func (j *JWKS) SetKeysWithRaw(t testing.TB, raw []json.RawMessage, keys ...*Key) {
	t.Helper()
	ctx := context.Background()
	store := jwkset.NewMemoryStorage()
	for _, k := range keys {
		jwk, err := jwkset.NewJWKFromKey(k.Private.Public(), jwkset.JWKOptions{
			Metadata: jwkset.JWKMetadataOptions{
				ALG: jwkset.ALG(k.Method.Alg()),
				KID: k.KID,
				USE: jwkset.UseSig,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.KeyWrite(ctx, jwk); err != nil {
			t.Fatal(err)
		}
	}
	body, err := store.JSONPublic(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 0 {
		var set struct {
			Keys []json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal(body, &set); err != nil {
			t.Fatal(err)
		}
		set.Keys = append(set.Keys, raw...)
		if body, err = json.Marshal(set); err != nil {
			t.Fatal(err)
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.body = body
}
