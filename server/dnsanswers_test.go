package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.ntppool.org/common/metricsserver"
)

// The redirects to the canonical URL return before any database access, so
// they can run against a Server with no connections.
func TestDNSAnswersCanonicalURL(t *testing.T) {
	srv := &Server{metrics: metricsserver.New()}
	ek, err := srv.newEkko()
	if err != nil {
		t.Fatalf("newEkko: %s", err)
	}
	e, err := ek.SetupEcho()
	if err != nil {
		t.Fatalf("SetupEcho: %s", err)
	}

	const base = "https://www.ntppool.org/api/data/server/dns/answers/"

	for _, tc := range []struct {
		path     string
		code     int
		location string
	}{
		{"/api/server/dns/answers/2001:DB8::1", http.StatusPermanentRedirect, base + "2001:db8::1"},
		{"/api/server/dns/answers/192.0.2.1?x=1", http.StatusPermanentRedirect, base + "192.0.2.1"},
		{"/api/server/dns/answers/zone/2001:DB8::1", http.StatusPermanentRedirect, base + "zone/2001:db8::1"},
		{"/api/server/dns/answers/zone/192.0.2.1?x=1", http.StatusPermanentRedirect, base + "zone/192.0.2.1"},
		{"/api/server/dns/answers/zone/example", http.StatusBadRequest, ""},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		if rec.Code != tc.code {
			t.Errorf("%s: status = %d, want %d", tc.path, rec.Code, tc.code)
			continue
		}
		if got := rec.Header().Get("Location"); got != tc.location {
			t.Errorf("%s: Location = %q, want %q", tc.path, got, tc.location)
		}
	}
}
