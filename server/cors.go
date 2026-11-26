package server

import (
	"strings"

	"github.com/labstack/echo/v5"
)

// corsOrigins are the origins allowed to make CORS requests. A host
// starting with "*." matches any subdomain of the rest of the host
// (Echo v4 supported this in AllowOrigins; v5 only matches exactly).
var corsOrigins = []string{
	"http://localhost", "http://localhost:5173", "http://localhost:5174", "http://localhost:8080",
	"https://www.ntppool.org", "https://*.ntppool.org",
	"https://web.beta.grundclock.com", "https://manage.beta.grundclock.com",
	"https://*.askdev.grundclock.com",
}

// corsMaxAge is how long, in seconds, browsers may cache a preflight
// response.
const corsMaxAge = 7200

// corsAllowOrigin returns an UnsafeAllowOriginFunc for the CORS
// middleware that allows the given origins (see corsOrigins).
func corsAllowOrigin(allowed []string) func(c *echo.Context, origin string) (string, bool, error) {
	return func(_ *echo.Context, origin string) (string, bool, error) {
		for _, pattern := range allowed {
			if corsOriginMatch(pattern, origin) {
				return origin, true, nil
			}
		}
		return "", false, nil
	}
}

func corsOriginMatch(pattern, origin string) bool {
	pScheme, pHost, ok := strings.Cut(pattern, "://")
	if !ok {
		return false
	}
	oScheme, oHost, ok := strings.Cut(origin, "://")
	if !ok || !strings.EqualFold(pScheme, oScheme) {
		return false
	}
	if suffix, ok := strings.CutPrefix(pHost, "*"); ok {
		if strings.ContainsAny(oHost, "/@") {
			return false
		}
		return len(oHost) > len(suffix) && strings.HasSuffix(strings.ToLower(oHost), strings.ToLower(suffix))
	}
	return strings.EqualFold(pHost, oHost)
}
