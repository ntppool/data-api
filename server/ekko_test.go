package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.ntppool.org/common/metricsserver"
)

func TestEkkoSetup(t *testing.T) {
	srv := &Server{metrics: metricsserver.New()}

	ek, err := srv.newEkko()
	if err != nil {
		t.Fatalf("newEkko: %s", err)
	}
	e, err := ek.SetupEcho()
	if err != nil {
		t.Fatalf("SetupEcho: %s", err)
	}

	const origin = "https://www.ntppool.org"
	req := httptest.NewRequest(http.MethodGet, "/hello", nil)
	req.Header.Set("Origin", origin)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Server"); !strings.HasPrefix(got, "dataapi/") {
		t.Errorf("Server header = %q, want dataapi/ prefix", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, origin)
	}

	families, err := srv.metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %s", err)
	}
	found := false
	for _, mf := range families {
		if mf.GetName() == "dataapi_requests_total" {
			found = true
		}
	}
	if !found {
		t.Error("dataapi_requests_total not registered in the metrics server registry")
	}
}
