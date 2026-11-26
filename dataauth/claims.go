// Package dataauth verifies the data tokens ntp/api signs for data-api
// (RFC 9068 JWT access tokens with audience "data-api") and answers what
// the caller may read.
package dataauth

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// Audience is the aud value a data token must contain.
	Audience = "data-api"
	// Scope is the scope value a data token must contain.
	Scope = "data:read"

	// RoleVendorAdmin lets the caller read every vendor zone.
	RoleVendorAdmin = "vendor_admin"
	// GrantVendorZone names one vendor zone by its lowercase FQDN.
	GrantVendorZone = "vendor_zone"
)

// Grant is one resource the token's subject may read.
type Grant struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Since int64  `json:"since"`
}

// claims are the data token's claims. The registered claims are checked by
// the jwt parser; the rest in Verify.
type claims struct {
	jwt.RegisteredClaims
	ClientID    string            `json:"client_id"`
	Scope       string            `json:"scope"`
	Environment string            `json:"environment"`
	Roles       []string          `json:"roles"`
	Grants      []json.RawMessage `json:"grants"` // decoded by type in Verify
}

// Principal is the verified caller.
type Principal struct {
	Subject     string
	ClientID    string
	TokenID     string // jti
	Environment string
	Roles       []string
	// Grants holds the grants of known types; others are dropped.
	Grants []Grant
}

// VendorZoneAccess reports whether the principal may read the vendor zone
// with the canonical key (lowercase FQDN) and from when. ok is false
// without vendor_admin or a grant for key. since is zero for vendor_admin,
// whose reads are not limited.
func (p Principal) VendorZoneAccess(key string) (since time.Time, ok bool) {
	if slices.Contains(p.Roles, RoleVendorAdmin) {
		return time.Time{}, true
	}
	for _, g := range p.Grants {
		if g.Type == GrantVendorZone && g.Name == key {
			return time.Unix(g.Since, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

type principalKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFromContext returns the principal WithPrincipal stored in ctx.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// isCanonicalName reports whether name is a lowercase hostname with at
// least two labels and no trailing dot, the form grant names take.
func isCanonicalName(name string) bool {
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}
