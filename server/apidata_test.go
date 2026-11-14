package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.ntppool.org/common/metricsserver"
)

// The DNS answers handlers reject an unparsable server parameter with a 400
// before any database access, so a 400 shows the request reached the route
// and a 404 shows the path matched no route.
func TestAPIDataPrefix(t *testing.T) {
	srv := &Server{metrics: metricsserver.New()}
	ek, err := srv.newEkko()
	if err != nil {
		t.Fatalf("newEkko: %s", err)
	}
	e, err := ek.SetupEcho()
	if err != nil {
		t.Fatalf("SetupEcho: %s", err)
	}

	for _, tc := range []struct {
		path     string
		code     int
		location string
	}{
		// A "." segment (the "." zone) is kept as the parameter value.
		{"/api/data/server/dns/answers/.", http.StatusBadRequest, ""},
		{"/api/server/dns/answers/.", http.StatusBadRequest, ""},
		// An escaped slash sets URL.RawPath, which the router matches.
		{"/api/data/server/dns/answers/zone%2Fexample", http.StatusBadRequest, ""},
		// The query string is kept.
		{
			"/api/data/server/dns/answers/192.0.2.1?x=1",
			http.StatusPermanentRedirect,
			"https://www.ntppool.org/api/data/server/dns/answers/192.0.2.1",
		},
		// Only a leading /api/data/ is removed.
		{"/x/api/data/server/dns/answers/192.0.2.1", http.StatusNotFound, ""},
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
