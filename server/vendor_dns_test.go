package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"go.ntppool.org/common/metricsserver"

	chdb "go.ntppool.org/data-api/chdb"
	"go.ntppool.org/data-api/dataauth"
	"go.ntppool.org/data-api/dataauth/dataauthtest"
)

var (
	vendorTestNow = time.Date(2026, 11, 26, 8, 37, 12, 0, time.UTC)
	// vendorTestSinceHour is the default vendorTest since,
	// 2026-11-16T08:54:12Z, rounded up to the hour.
	vendorTestSinceHour = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
)

type vendorDNSCall struct {
	method   string
	key      string
	step     time.Duration
	from, to time.Time
	periods  []chdb.SummaryPeriod
}

// fakeVendorDNS records the calls and returns points, periods or err.
type fakeVendorDNS struct {
	mu      sync.Mutex
	calls   []vendorDNSCall
	points  []chdb.VendorDNSPoint
	queries uint64 // per summary period
	noPeak  bool   // summary periods without a peak
	// firstQuery is the summary's first hour with queries.
	firstQuery *time.Time
	err        error
}

func (f *fakeVendorDNS) VendorDNS(_ context.Context, key string, step time.Duration, from, to time.Time) ([]chdb.VendorDNSPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, vendorDNSCall{method: "queries", key: key, step: step, from: from, to: to})
	return f.points, f.err
}

func (f *fakeVendorDNS) VendorDNSSummary(_ context.Context, key string, periods []chdb.SummaryPeriod, to time.Time) (*chdb.VendorDNSSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, vendorDNSCall{method: "summary", key: key, to: to, periods: periods})
	if f.err != nil {
		return nil, f.err
	}
	rv := make([]chdb.VendorDNSPeriod, len(periods))
	for i, p := range periods {
		rv[i] = chdb.VendorDNSPeriod{Name: p.Name, From: p.From, Queries: f.queries}
		if !f.noPeak {
			peak, p95 := uint64(10+i), uint64(5+i)
			at := p.From
			rv[i].PeakQPS, rv[i].PeakAt, rv[i].MaxP95QPS = &peak, &at, &p95
		}
	}
	return &chdb.VendorDNSSummary{FirstQuery: f.firstQuery, Periods: rv}, nil
}

func (f *fakeVendorDNS) takeCalls() []vendorDNSCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

type vendorTest struct {
	t      *testing.T
	e      *echo.Echo
	reader *fakeVendorDNS
	key    *dataauthtest.Key
	jwks   *dataauthtest.JWKS
	since  time.Time
}

func newVendorTest(t *testing.T) *vendorTest {
	t.Helper()
	key := dataauthtest.NewES384(t, "k1")
	jwks := dataauthtest.NewJWKS(t, key)
	v, err := dataauth.NewVerifier(t.Context(), dataauth.Config{
		Issuer:     dataauthtest.ProductionIssuer,
		JWKSURL:    jwks.URL(),
		HTTPClient: jwks.Client(),
		Now:        func() time.Time { return vendorTestNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := &fakeVendorDNS{}
	srv := &Server{
		metrics:         metricsserver.New(),
		dataAuth:        v,
		vendorDNSReader: reader,
		nowFunc:         func() time.Time { return vendorTestNow },
	}
	ek, err := srv.newEkko()
	if err != nil {
		t.Fatal(err)
	}
	e, err := ek.SetupEcho()
	if err != nil {
		t.Fatal(err)
	}
	return &vendorTest{
		t: t, e: e, reader: reader, key: key, jwks: jwks,
		since: vendorTestNow.Add(-10*24*time.Hour + 17*time.Minute),
	}
}

func (vt *vendorTest) token(roles []string, grants ...map[string]any) string {
	return vt.key.Mint(vt.t, nil, dataauthtest.Claims(dataauthtest.ProductionIssuer, vendorTestNow, roles, grants))
}

// staff, member and other tokens: member owns alpha.pool.ntp.org and
// echo.vendors.example.net, other has an unrelated role and bravo.
func (vt *vendorTest) staff() string { return vt.token([]string{"vendor_admin"}) }

func (vt *vendorTest) member() string {
	return vt.token(nil,
		dataauthtest.VendorZoneGrant("alpha.pool.ntp.org", vt.since),
		dataauthtest.VendorZoneGrant("echo.vendors.example.net", vt.since),
	)
}

func (vt *vendorTest) other() string {
	return vt.token([]string{"monitor_admin"}, dataauthtest.VendorZoneGrant("bravo.pool.ntp.org", vt.since))
}

func (vt *vendorTest) do(path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	vt.e.ServeHTTP(rec, req)
	return rec
}

func (vt *vendorTest) expect(path, token string, code int) *httptest.ResponseRecorder {
	vt.t.Helper()
	rec := vt.do(path, token)
	if rec.Code != code {
		vt.t.Errorf("%s: status = %d, want %d (body %s)", path, rec.Code, code, strings.TrimSpace(rec.Body.String()))
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
		vt.t.Errorf("%s: Cache-Control = %q, want private, no-store", path, got)
	}
	return rec
}

var vendorRoutes = []string{"/api/vendor/dns/queries/", "/api/vendor/dns/summary/"}

func TestVendorDNSAccess(t *testing.T) {
	vt := newVendorTest(t)
	staff, member, other := vt.staff(), vt.member(), vt.other()

	for _, route := range vendorRoutes {
		allowed := []struct {
			who, token, zone, key string
		}{
			{"staff", staff, "zulu", "zulu.pool.ntp.org"},
			{"staff", staff, "bravo.pool.ntp.org", "bravo.pool.ntp.org"},
			{"staff", staff, "DELTA", "delta.pool.ntp.org"},
			{"staff", staff, "Delta.Pool.NTP.org.", "delta.pool.ntp.org"},
			{"member", member, "alpha", "alpha.pool.ntp.org"},
			{"member", member, "ALPHA", "alpha.pool.ntp.org"},
			{"member", member, "alpha.pool.ntp.org.", "alpha.pool.ntp.org"},
		}
		for _, tc := range allowed {
			vt.expect(route+tc.zone, tc.token, http.StatusOK)
			calls := vt.reader.takeCalls()
			if len(calls) != 1 || calls[0].key != tc.key {
				t.Errorf("%s%s as %s: reader calls %+v, want one with %s", route, tc.zone, tc.who, calls, tc.key)
			}
		}

		rejected := []struct {
			who, token, zone string
			code             int
		}{
			{"member", member, "bravo", http.StatusForbidden},
			{"member", member, "echo", http.StatusForbidden},
			{"member", member, "echo.pool.ntp.org", http.StatusForbidden},
			{"member", member, "echo.vendors.example.net", http.StatusNotFound},
			{"staff", staff, "echo.vendors.example.net", http.StatusNotFound},
			{"other", other, "alpha", http.StatusForbidden},
			// The grant check comes before the root check: no 404 that
			// would tell which roots have data.
			{"other", other, "alpha.vendors.example.net", http.StatusForbidden},
			{"member", member, "_country", http.StatusBadRequest},
			{"member", member, "2.alpha.pool.ntp.org", http.StatusBadRequest},
			{"staff", staff, strings.Repeat("a", 64), http.StatusBadRequest},
			{"staff", staff, "ab", http.StatusBadRequest},
			{"staff", staff, "alpha..pool.ntp.org", http.StatusBadRequest},
			{"none", "", "alpha", http.StatusUnauthorized},
			{"garbage", "abc", "alpha", http.StatusUnauthorized},
		}
		for _, tc := range rejected {
			rec := vt.expect(route+tc.zone, tc.token, tc.code)
			if n := len(vt.reader.takeCalls()); n != 0 {
				t.Errorf("%s%s as %s: %d reader calls, want 0", route, tc.zone, tc.who, n)
			}
			auth := rec.Header().Get("WWW-Authenticate")
			switch tc.code {
			case http.StatusForbidden:
				if auth != `Bearer error="insufficient_scope"` {
					t.Errorf("%s%s: WWW-Authenticate = %q", route, tc.zone, auth)
				}
			case http.StatusUnauthorized:
				if auth != `Bearer error="invalid_token"` {
					t.Errorf("%s%s: WWW-Authenticate = %q", route, tc.zone, auth)
				}
			}
		}
	}

	// Not a bearer token.
	req := httptest.NewRequest(http.MethodGet, "/api/vendor/dns/summary/alpha", nil)
	req.Header.Set("Authorization", "Basic "+member)
	rec := httptest.NewRecorder()
	vt.e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Basic: status = %d, want 401", rec.Code)
	}

	// A beta token with the same grant, signed by a key in the set.
	beta := vt.key.Mint(t, nil, dataauthtest.Claims(dataauthtest.BetaIssuer, vendorTestNow, nil, []map[string]any{
		dataauthtest.VendorZoneGrant("alpha.pool.ntp.org", vt.since),
	}))
	for _, route := range vendorRoutes {
		vt.expect(route+"alpha", beta, http.StatusUnauthorized)
	}
	if n := len(vt.reader.takeCalls()); n != 0 {
		t.Errorf("beta token: %d reader calls, want 0", n)
	}
}

func TestVendorDNSSeriesParameters(t *testing.T) {
	vt := newVendorTest(t)
	staff, member := vt.staff(), vt.member()
	now := vendorTestNow

	for _, tc := range []struct {
		query    string
		step     time.Duration
		from, to time.Time
		stepName string
		token    string
	}{
		// Defaults: the last 24 hours in 5 minute windows.
		{"", 5 * time.Minute, now.Add(-24 * time.Hour).Truncate(5 * time.Minute), now.Truncate(5 * time.Minute).Add(5 * time.Minute), "5m", staff},
		{"?from=-48h", 5 * time.Minute, now.Add(-48 * time.Hour).Truncate(5 * time.Minute), now.Truncate(5 * time.Minute).Add(5 * time.Minute), "5m", staff},
		{"?from=-49h", time.Hour, now.Add(-49 * time.Hour).Truncate(time.Hour), now.Truncate(time.Hour).Add(time.Hour), "1h", staff},
		{"?from=-7d&step=5m", 5 * time.Minute, now.Add(-7 * 24 * time.Hour).Truncate(5 * time.Minute), now.Truncate(5 * time.Minute).Add(5 * time.Minute), "5m", staff},
		{"?from=-366d&step=1h", time.Hour, now.Add(-366 * 24 * time.Hour).Truncate(time.Hour), now.Truncate(time.Hour).Add(time.Hour), "1h", staff},
		// Unix seconds, and a future to clamped to now.
		{"?from=1763856000&to=1763942400", 5 * time.Minute, time.Unix(1763856000, 0).UTC(), time.Unix(1763942400, 0).UTC(), "5m", staff},
		{"?from=-1h&to=1h", 5 * time.Minute, now.Add(-time.Hour).Truncate(5 * time.Minute), now.Truncate(5 * time.Minute).Add(5 * time.Minute), "5m", staff},
		// A grant read starts at since, rounded up to the step.
		{"?from=-30d&step=1h", time.Hour, vendorTestSinceHour, now.Truncate(time.Hour).Add(time.Hour), "1h", member},
		{"?from=-30d&step=1h", time.Hour, now.Add(-30 * 24 * time.Hour).Truncate(time.Hour), now.Truncate(time.Hour).Add(time.Hour), "1h", staff},
		{"?from=-2d", 5 * time.Minute, now.Add(-2 * 24 * time.Hour).Truncate(5 * time.Minute), now.Truncate(5 * time.Minute).Add(5 * time.Minute), "5m", member},
	} {
		zone := "alpha"
		rec := vt.expect("/api/vendor/dns/queries/"+zone+tc.query, tc.token, http.StatusOK)
		calls := vt.reader.takeCalls()
		if len(calls) != 1 {
			t.Errorf("%q: %d reader calls, want 1", tc.query, len(calls))
			continue
		}
		c := calls[0]
		if c.step != tc.step || !c.from.Equal(tc.from) || !c.to.Equal(tc.to) {
			t.Errorf("%q: reader got step %s [%s, %s), want %s [%s, %s)", tc.query, c.step, c.from, c.to, tc.step, tc.from, tc.to)
		}
		var resp struct {
			Zone, Step string
			From, To   time.Time
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Zone != "alpha.pool.ntp.org" || resp.Step != tc.stepName || !resp.From.Equal(tc.from) || !resp.To.Equal(tc.to) {
			t.Errorf("%q: response %+v", tc.query, resp)
		}
	}

	for _, q := range []string{
		"?from=-1h&to=-2h",
		"?from=1h&to=2h",
		"?from=0s",
		"?from=-1000&to=-500",
		"?from=946684799&to=946688400",
		"?from=9223372036854775806&to=9223372036854775807",
		"?from=-1h&to=-1h",
		"?from=-8d&step=5m",
		"?from=-367d&step=1h",
		"?step=1m",
		"?from=yesterday",
		"?to=x",
	} {
		vt.expect("/api/vendor/dns/queries/alpha"+q, staff, http.StatusBadRequest)
		if n := len(vt.reader.takeCalls()); n != 0 {
			t.Errorf("%q: %d reader calls, want 0", q, n)
		}
	}

	// A range that ends before since is empty, for the member only.
	rec := vt.expect("/api/vendor/dns/queries/alpha?from=-20d&to=-15d&step=1h", member, http.StatusOK)
	if calls := vt.reader.takeCalls(); len(calls) != 1 || calls[0].from.Before(calls[0].to) {
		t.Errorf("range before since: reader calls %+v, want an empty range", calls)
	}
	if !strings.Contains(rec.Body.String(), `"points":[]`) {
		t.Errorf("range before since: body %s, want points []", rec.Body.String())
	}
}

func TestVendorDNSSeriesResponse(t *testing.T) {
	vt := newVendorTest(t)
	peak, p95 := uint64(980), uint64(702)
	w1 := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	vt.reader.points = []chdb.VendorDNSPoint{
		{Window: w1, Queries: 123456, PeakQPS: &peak, P95QPS: &p95},
		{Window: w1.Add(5 * time.Minute), Queries: 40211},
	}
	rec := vt.expect("/api/vendor/dns/queries/alpha", vt.staff(), http.StatusOK)
	want := `{"zone":"alpha.pool.ntp.org","step":"5m","from":"2026-11-25T08:35:00Z","to":"2026-11-26T08:40:00Z","points":[` +
		`{"ts":"2026-11-26T00:00:00Z","queries":123456,"peak_qps":980,"p95_qps":702},` +
		`{"ts":"2026-11-26T00:05:00Z","queries":40211,"peak_qps":null,"p95_qps":null}]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}

	vt.reader.points = nil
	rec = vt.expect("/api/vendor/dns/queries/zulu", vt.staff(), http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"points":[]`) {
		t.Errorf("empty series body %s, want points []", rec.Body.String())
	}
}

func TestVendorDNSSummaryPeriods(t *testing.T) {
	vt := newVendorTest(t)
	to := vendorTestNow.Truncate(time.Hour)
	day := 24 * time.Hour
	vt.reader.queries = 604800

	type period struct {
		Period    string
		From      time.Time
		Queries   uint64
		AvgQPS    *float64 `json:"avg_qps"`
		PeakQPS   *uint64  `json:"peak_qps"`
		PeakAt    *time.Time
		MaxP95QPS *uint64 `json:"max_p95_qps"`
	}
	read := func(token string) (time.Time, []period, []chdb.SummaryPeriod) {
		t.Helper()
		rec := vt.expect("/api/vendor/dns/summary/alpha", token, http.StatusOK)
		var resp struct {
			Zone    string
			To      time.Time
			Periods []period
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		calls := vt.reader.takeCalls()
		if len(calls) != 1 || !calls[0].to.Equal(to) || calls[0].key != "alpha.pool.ntp.org" {
			t.Fatalf("reader calls %+v", calls)
		}
		if resp.Zone != "alpha.pool.ntp.org" {
			t.Errorf("zone %q", resp.Zone)
		}
		return resp.To, resp.Periods, calls[0].periods
	}

	// Staff: full periods.
	gotTo, periods, asked := read(vt.staff())
	if !gotTo.Equal(to) {
		t.Errorf("to = %s, want %s", gotTo, to)
	}
	names := []string{"7d", "30d", "365d", "1095d"}
	lengths := []time.Duration{7 * day, 30 * day, 365 * day, 1095 * day}
	for i, p := range periods {
		if p.Period != names[i] || !p.From.Equal(to.Add(-lengths[i])) || !asked[i].From.Equal(p.From) {
			t.Errorf("staff period %d = %+v (asked %+v)", i, p, asked[i])
		}
		wantAvg := 604800 / lengths[i].Seconds()
		if p.Queries != 604800 || p.AvgQPS == nil || *p.AvgQPS != wantAvg || p.PeakQPS == nil {
			t.Errorf("staff period %s: queries %d avg %v peak %v", p.Period, p.Queries, p.AvgQPS, p.PeakQPS)
		}
	}
	if len(periods) != 4 {
		t.Fatalf("%d periods, want 4", len(periods))
	}

	// Member: periods start at since rounded up to the hour; 7d is after it.
	_, periods, _ = read(vt.member())
	sinceHour := vendorTestSinceHour
	for i, p := range periods {
		want := to.Add(-lengths[i])
		if want.Before(sinceHour) {
			want = sinceHour
		}
		if !p.From.Equal(want) {
			t.Errorf("member period %s from %s, want %s", p.Period, p.From, want)
		}
	}

	// since in the previous hour rounds up to to: every period starts at
	// to and is empty.
	vt.since = to.Add(-30 * time.Minute)
	_, periods, _ = read(vt.member())
	for _, p := range periods {
		if !p.From.Equal(to) || p.Queries != 0 || p.AvgQPS != nil || p.PeakQPS != nil {
			t.Errorf("period %s from since at to: from %s queries %d avg %v peak %v", p.Period, p.From, p.Queries, p.AvgQPS, p.PeakQPS)
		}
	}

	// A zone approved in the current hour: every period is empty.
	vt.since = vendorTestNow.Add(-10 * time.Minute)
	_, periods, _ = read(vt.member())
	for _, p := range periods {
		if p.Queries != 0 || p.AvgQPS != nil || p.PeakQPS != nil {
			t.Errorf("period %s before since: queries %d avg %v peak %v", p.Period, p.Queries, p.AvgQPS, p.PeakQPS)
		}
	}
	rec := vt.expect("/api/vendor/dns/summary/alpha", vt.member(), http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"avg_qps":null`) {
		t.Errorf("body %s, want avg_qps null", rec.Body.String())
	}
	vt.reader.takeCalls()
}

func TestVendorDNSStatusPaths(t *testing.T) {
	vt := newVendorTest(t)
	staff, other := vt.staff(), vt.other()

	for _, prefix := range []string{"/api/", "/api/data/"} {
		for _, route := range []string{"vendor/dns/queries/", "vendor/dns/summary/"} {
			base := prefix + route
			vt.expect(base+"alpha", staff, http.StatusOK)
			vt.expect(base+"alpha", "", http.StatusUnauthorized)
			vt.expect(base+"alpha", other, http.StatusForbidden)
			vt.expect(base+"alpha.vendors.example.net", staff, http.StatusNotFound)
			vt.expect(base+"_country", staff, http.StatusBadRequest)

			vt.reader.err = errors.New("clickhouse: connection refused")
			rec := vt.expect(base+"alpha", staff, http.StatusInternalServerError)
			if strings.Contains(rec.Body.String(), "connection refused") {
				t.Errorf("%s: 500 body has the error: %s", base, rec.Body.String())
			}
			vt.reader.err = nil
		}
	}
	vt.reader.takeCalls()

	// The same URL as staff, then without a token, then as another
	// caller.
	for _, step := range []struct {
		token string
		code  int
	}{{staff, 200}, {"", 401}, {other, 403}} {
		vt.expect("/api/data/vendor/dns/summary/alpha", step.token, step.code)
	}
	vt.reader.takeCalls()
}

func TestVendorDNSKeysUnavailable(t *testing.T) {
	vt := newVendorTest(t)
	token := vt.staff()

	key := dataauthtest.NewES384(t, "k1")
	jwks := dataauthtest.NewJWKS(t, key)
	jwks.SetFailing(true)
	v, err := dataauth.NewVerifier(t.Context(), dataauth.Config{
		Issuer:     dataauthtest.ProductionIssuer,
		JWKSURL:    jwks.URL(),
		HTTPClient: jwks.Client(),
		Now:        func() time.Time { return vendorTestNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := &fakeVendorDNS{}
	srv := &Server{metrics: metricsserver.New(), dataAuth: v, vendorDNSReader: reader, nowFunc: func() time.Time { return vendorTestNow }}
	ek, err := srv.newEkko()
	if err != nil {
		t.Fatal(err)
	}
	vt.e, err = ek.SetupEcho()
	if err != nil {
		t.Fatal(err)
	}

	for _, prefix := range []string{"/api/", "/api/data/"} {
		for _, route := range []string{"vendor/dns/queries/", "vendor/dns/summary/"} {
			vt.expect(prefix+route+"alpha", token, http.StatusServiceUnavailable)
			// No token is still a 401.
			vt.expect(prefix+route+"alpha", "", http.StatusUnauthorized)
		}
	}
	if n := len(reader.takeCalls()); n != 0 {
		t.Errorf("%d reader calls, want 0", n)
	}
}

func TestVendorDNSRoutesOff(t *testing.T) {
	srv := &Server{metrics: metricsserver.New()}
	ek, err := srv.newEkko()
	if err != nil {
		t.Fatal(err)
	}
	e, err := ek.SetupEcho()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/vendor/dns/queries/alpha", "/api/data/vendor/dns/summary/alpha"} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}

func TestDataTokenVerifierSettings(t *testing.T) {
	for _, tc := range []struct {
		issuer, jwks string
		on, fail     bool
	}{
		{"", "", false, false},
		{"https://api.example.org", "", false, true},
		{"", "https://api.example.org/.well-known/jwks.json", false, true},
		{"https://api.example.org", "http://api.example.org/.well-known/jwks.json", false, true},
		{"https://api.example.org", "https://api.example.org/.well-known/jwks.json", true, false},
	} {
		t.Setenv(envDataTokenIssuer, tc.issuer)
		t.Setenv(envDataTokenJWKSURL, tc.jwks)
		// Cancelled first, so the verifier fetches nothing.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		v, err := newDataTokenVerifier(ctx)
		if (err != nil) != tc.fail || (v != nil) != tc.on {
			t.Errorf("%q, %q: verifier %v, err %v", tc.issuer, tc.jwks, v != nil, err)
		}
	}
}

func TestVendorDNSCORS(t *testing.T) {
	vt := newVendorTest(t)

	req := httptest.NewRequest(http.MethodOptions, "/api/data/vendor/dns/summary/alpha", nil)
	req.Header.Set("Origin", "https://manage.ntppool.org")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	rec := httptest.NewRecorder()
	vt.e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "https://manage.ntppool.org" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
	if got := h.Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(got), "authorization") {
		t.Errorf("Access-Control-Allow-Headers = %q, want Authorization", got)
	}
	if got := h.Get("Access-Control-Max-Age"); got != "7200" {
		t.Errorf("Access-Control-Max-Age = %q, want 7200", got)
	}
	if n := len(vt.reader.takeCalls()); n != 0 {
		t.Errorf("%d reader calls for a preflight", n)
	}

	// Public routes keep their headers: /hello sets no Cache-Control, the
	// DNS answers redirect its own.
	for _, tc := range []struct {
		path, cache string
		code        int
	}{
		{"/hello", "", http.StatusOK},
		{"/api/server/dns/answers/192.0.2.1?x=1", "public,max-age=10400", http.StatusPermanentRedirect},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Origin", "https://www.ntppool.org")
		rec := httptest.NewRecorder()
		vt.e.ServeHTTP(rec, req)
		if rec.Code != tc.code || rec.Header().Get("Cache-Control") != tc.cache {
			t.Errorf("%s: status %d, Cache-Control %q; want %d, %q", tc.path, rec.Code, rec.Header().Get("Cache-Control"), tc.code, tc.cache)
		}
	}
}

// A zone with very little traffic keeps its average: 1 query in 1095 days
// is about 1.06e-8 queries per second, not 0.
func TestVendorDNSSummaryLowRate(t *testing.T) {
	vt := newVendorTest(t)
	vt.reader.queries = 1
	rec := vt.expect("/api/vendor/dns/summary/alpha", vt.staff(), http.StatusOK)
	vt.reader.takeCalls()

	var resp struct {
		Periods []struct {
			Period string
			AvgQPS *float64 `json:"avg_qps"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	days := map[string]float64{"7d": 7, "30d": 30, "365d": 365, "1095d": 1095}
	for _, p := range resp.Periods {
		want := 1 / (days[p.Period] * 86400)
		if p.AvgQPS == nil || *p.AvgQPS != want {
			t.Errorf("period %s: avg_qps %v, want %g", p.Period, p.AvgQPS, want)
		}
	}
	if !strings.Contains(rec.Body.String(), `"avg_qps":1.0569930661254863e-8`) {
		t.Errorf("body %s, want the 1095d avg_qps unrounded", rec.Body.String())
	}
}

func TestVendorDNSSummaryNoPeak(t *testing.T) {
	vt := newVendorTest(t)
	vt.reader.queries = 100
	vt.reader.noPeak = true
	rec := vt.expect("/api/vendor/dns/summary/alpha", vt.staff(), http.StatusOK)
	vt.reader.takeCalls()
	if n := strings.Count(rec.Body.String(), `"peak_qps":null,"peak_at":null,"max_p95_qps":null`); n != 4 {
		t.Errorf("%d periods with null peaks, want 4: %s", n, rec.Body.String())
	}
}

// A period starts no earlier than the zone's first hour with queries, and
// its average is over the hours from then.
func TestVendorDNSSummaryFirstQuery(t *testing.T) {
	vt := newVendorTest(t)
	to := vendorTestNow.Truncate(time.Hour)
	day := 24 * time.Hour
	vt.reader.queries = 864000

	check := func(name, token string, first time.Time, want map[string]time.Time) {
		t.Helper()
		vt.reader.firstQuery = &first
		rec := vt.expect("/api/vendor/dns/summary/alpha", token, http.StatusOK)
		vt.reader.takeCalls()
		var resp struct {
			Periods []struct {
				Period string
				From   time.Time
				AvgQPS *float64 `json:"avg_qps"`
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Periods) != len(want) {
			t.Fatalf("%s: %d periods, want %d", name, len(resp.Periods), len(want))
		}
		for _, p := range resp.Periods {
			from := want[p.Period]
			wantAvg := 864000 / to.Sub(from).Seconds()
			if !p.From.Equal(from) || p.AvgQPS == nil || *p.AvgQPS != wantAvg {
				t.Errorf("%s %s: from %s avg %v, want %s %g", name, p.Period, p.From, p.AvgQPS, from, wantAvg)
			}
		}
	}

	// Staff, first query 100 days back: 7d and 30d are whole, 365d and
	// 1095d start at the first query.
	first := to.Add(-100 * day)
	check("staff", vt.staff(), first, map[string]time.Time{
		"7d": to.Add(-7 * day), "30d": to.Add(-30 * day), "365d": first, "1095d": first,
	})

	// Grant holder, first query before since: since limits the periods.
	since := vendorTestSinceHour
	check("member", vt.member(), first, map[string]time.Time{
		"7d": to.Add(-7 * day), "30d": since, "365d": since, "1095d": since,
	})

	// First query 3 days back, after since: every period starts there.
	first = to.Add(-3 * day)
	all := map[string]time.Time{"7d": first, "30d": first, "365d": first, "1095d": first}
	check("staff 3d", vt.staff(), first, all)
	check("member 3d", vt.member(), first, all)
}

func TestRoundUp(t *testing.T) {
	base := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in, want time.Time
		d        time.Duration
	}{
		{base, base, time.Hour},
		{base.Add(time.Second), base.Add(time.Hour), time.Hour},
		{base.Add(59 * time.Minute), base.Add(time.Hour), time.Hour},
		{base.Add(5 * time.Minute), base.Add(5 * time.Minute), 5 * time.Minute},
		{base.Add(5*time.Minute + time.Nanosecond), base.Add(10 * time.Minute), 5 * time.Minute},
	} {
		if got := roundUp(tc.in, tc.d); !got.Equal(tc.want) {
			t.Errorf("roundUp(%s, %s) = %s, want %s", tc.in, tc.d, got, tc.want)
		}
	}
}
