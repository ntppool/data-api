//go:build clickhouse

// These tests need the fixture ClickHouse from scripts/test-clickhouse:
//
//	./scripts/test-clickhouse ./chdb -run 'TestVendorDNSClickHouse'

package chdb

import (
	"errors"
	"os"
	"strconv"
	"testing"
	"time"
)

const day = 24 * time.Hour

// testClickHouse connects to the fixture and returns the hour the fixture
// rows are relative to.
func testClickHouse(t *testing.T) (*ClickHouse, time.Time) {
	t.Helper()
	dsn := os.Getenv("DATA_API_CLICKHOUSE_TEST_DSN")
	anchor, err := strconv.ParseInt(os.Getenv("DATA_API_CLICKHOUSE_TEST_ANCHOR"), 10, 64)
	if dsn == "" || err != nil {
		t.Fatal("run these tests with scripts/test-clickhouse")
	}
	conn, err := open(t.Context(), "logs", DBConfig{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &ClickHouse{Logs: conn}, time.Unix(anchor, 0).UTC()
}

type wantPoint struct {
	window          time.Time
	queries         uint64
	peak, p95       uint64
	notRefreshedYet bool
}

func checkPoints(t *testing.T, name string, got []VendorDNSPoint, want []wantPoint) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d points, want %d: %+v", name, len(got), len(want), got)
		return
	}
	for i, w := range want {
		g := got[i]
		if !g.Window.Equal(w.window) || g.Queries != w.queries {
			t.Errorf("%s[%d]: window %s queries %d, want %s %d", name, i, g.Window, g.Queries, w.window, w.queries)
		}
		if w.notRefreshedYet {
			if g.PeakQPS != nil || g.P95QPS != nil {
				t.Errorf("%s[%d]: peak %v p95 %v, want nil", name, i, g.PeakQPS, g.P95QPS)
			}
			continue
		}
		if g.PeakQPS == nil || *g.PeakQPS != w.peak || g.P95QPS == nil || *g.P95QPS != w.p95 {
			t.Errorf("%s[%d]: peak %v p95 %v, want %d %d", name, i, g.PeakQPS, g.P95QPS, w.peak, w.p95)
		}
	}
}

func TestVendorDNSClickHouseSeries(t *testing.T) {
	ch, h := testClickHouse(t)
	ctx := t.Context()
	m5 := 5 * time.Minute

	alpha5m := []wantPoint{
		{window: h.Add(-30 * day), queries: 400, peak: 8, p95: 6},
		{window: h.Add(-3 * day), queries: 300, peak: 7, p95: 4},
		// Two parts: 100 + 50 queries, the larger peak and p95.
		{window: h.Add(-2 * day), queries: 150, peak: 6, p95: 3},
		{window: h.Add(-time.Hour), queries: 60, notRefreshedYet: true},
	}

	got, err := ch.VendorDNS(ctx, "alpha.pool.ntp.org", m5, h.Add(-31*day), h)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, "alpha 5m", got, alpha5m)

	// From a grant's since 10 days back: the 30-day window is left out.
	got, err = ch.VendorDNS(ctx, "alpha.pool.ntp.org", m5, h.Add(-10*day), h)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, "alpha 5m since", got, alpha5m[1:])

	// [from, to): the window at to is not included.
	got, err = ch.VendorDNS(ctx, "alpha.pool.ntp.org", m5, h.Add(-3*day), h.Add(-2*day))
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, "alpha 5m [3d, 2d)", got, alpha5m[1:2])

	got, err = ch.VendorDNS(ctx, "alpha.pool.ntp.org", time.Hour, h.Add(-1100*day), h)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, "alpha 1h", got, []wantPoint{
		{window: h.Add(-1000 * day), queries: 72000, peak: 40, p95: 35},
		{window: h.Add(-200 * day), queries: 36000, peak: 50, p95: 30},
		{window: h.Add(-20 * day), queries: 7200, peak: 20, p95: 15},
		{window: h.Add(-7 * day), queries: 7, peak: 1, p95: 1},
		{window: h.Add(-5 * day), queries: 5400, peak: 12, p95: 7},
		{window: h.Add(-time.Hour), queries: 100, notRefreshedYet: true},
	})

	for _, tc := range []struct {
		key  string
		want []wantPoint
	}{
		{"bravo.pool.ntp.org", []wantPoint{{window: h.Add(-2 * day), queries: 900, peak: 9, p95: 8}}},
		{"delta.pool.ntp.org", []wantPoint{{window: h.Add(-2 * day), queries: 70, peak: 2, p95: 1}}},
		{"zulu.pool.ntp.org", nil},
	} {
		got, err := ch.VendorDNS(ctx, tc.key, m5, h.Add(-7*day), h)
		if err != nil {
			t.Fatal(err)
		}
		checkPoints(t, tc.key, got, tc.want)
	}

	if _, err := ch.VendorDNS(ctx, "alpha.vendors.example.net", m5, h.Add(-day), h); !errors.Is(err, ErrRootNotServed) {
		t.Errorf("other root: err = %v, want ErrRootNotServed", err)
	}
	if got, err := ch.VendorDNS(ctx, "alpha.pool.ntp.org", m5, h, h); err != nil || len(got) != 0 {
		t.Errorf("empty range: %+v, %v", got, err)
	}
}

type wantPeriod struct {
	queries   uint64
	peak, p95 uint64
	peakAt    time.Time
	noPeak    bool
}

// checkSummary checks the periods and the first hour with queries; a zero
// first means none.
func checkSummary(t *testing.T, name string, summary *VendorDNSSummary, periods []SummaryPeriod, first time.Time, want []wantPeriod) {
	t.Helper()
	switch {
	case first.IsZero() && summary.FirstQuery != nil:
		t.Errorf("%s: first query %s, want none", name, summary.FirstQuery)
	case !first.IsZero() && (summary.FirstQuery == nil || !summary.FirstQuery.Equal(first)):
		t.Errorf("%s: first query %v, want %s", name, summary.FirstQuery, first)
	}
	got := summary.Periods
	if len(got) != len(want) {
		t.Fatalf("%s: %d periods, want %d", name, len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Name != periods[i].Name || !g.From.Equal(periods[i].From) || g.Queries != w.queries {
			t.Errorf("%s %s: name %s from %s queries %d, want %s %s %d", name, periods[i].Name, g.Name, g.From, g.Queries, periods[i].Name, periods[i].From, w.queries)
		}
		if w.noPeak {
			if g.PeakQPS != nil || g.PeakAt != nil || g.MaxP95QPS != nil {
				t.Errorf("%s %s: peak %v at %v p95 %v, want nil", name, g.Name, g.PeakQPS, g.PeakAt, g.MaxP95QPS)
			}
			continue
		}
		if g.PeakQPS == nil || *g.PeakQPS != w.peak || g.PeakAt == nil || !g.PeakAt.Equal(w.peakAt) || g.MaxP95QPS == nil || *g.MaxP95QPS != w.p95 {
			t.Errorf("%s %s: peak %v at %v p95 %v, want %d at %s, %d", name, g.Name, g.PeakQPS, g.PeakAt, g.MaxP95QPS, w.peak, w.peakAt, w.p95)
		}
	}
}

func TestVendorDNSClickHouseSummary(t *testing.T) {
	ch, h := testClickHouse(t)
	ctx := t.Context()

	full := []SummaryPeriod{
		{Name: "7d", From: h.Add(-7 * day)},
		{Name: "30d", From: h.Add(-30 * day)},
		{Name: "365d", From: h.Add(-365 * day)},
		{Name: "1095d", From: h.Add(-1095 * day)},
	}
	// The 1200-day row is the first hour with queries, though it is in no
	// period.
	alphaFirst := h.Add(-1200 * day)
	got, err := ch.VendorDNSSummary(ctx, "alpha.pool.ntp.org", full, h)
	if err != nil {
		t.Fatal(err)
	}
	// Each period counts its first hour (the 7-day row is in 7d) and not
	// the hour at to (77777 queries, peak 999).
	checkSummary(t, "alpha", got, full, alphaFirst, []wantPeriod{
		{queries: 5507, peak: 12, p95: 7, peakAt: h.Add(-5 * day)},
		{queries: 12707, peak: 20, p95: 15, peakAt: h.Add(-20 * day)},
		{queries: 48707, peak: 50, p95: 30, peakAt: h.Add(-200 * day)},
		// The highest p95 is the 1000-day row, not the peak's hour; the
		// 1200-day row is outside every period.
		{queries: 120707, peak: 50, p95: 35, peakAt: h.Add(-200 * day)},
	})

	// A grant's since 10 days back, as the handler sets it.
	since := h.Add(-10 * day)
	clamped := []SummaryPeriod{
		{Name: "7d", From: h.Add(-7 * day)},
		{Name: "30d", From: since},
		{Name: "365d", From: since},
		{Name: "1095d", From: since},
	}
	got, err = ch.VendorDNSSummary(ctx, "alpha.pool.ntp.org", clamped, h)
	if err != nil {
		t.Fatal(err)
	}
	five := wantPeriod{queries: 5507, peak: 12, p95: 7, peakAt: h.Add(-5 * day)}
	checkSummary(t, "alpha since", got, clamped, alphaFirst, []wantPeriod{five, five, five, five})

	// Only the last hour, which has no peak yet; and a period starting at
	// to (since in the current hour).
	edge := []SummaryPeriod{
		{Name: "2h", From: h.Add(-2 * time.Hour)},
		{Name: "empty", From: h},
	}
	got, err = ch.VendorDNSSummary(ctx, "alpha.pool.ntp.org", edge, h)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, "alpha edge", got, edge, alphaFirst, []wantPeriod{
		{queries: 100, noPeak: true},
		{queries: 0, noPeak: true},
	})

	got, err = ch.VendorDNSSummary(ctx, "zulu.pool.ntp.org", full, h)
	if err != nil {
		t.Fatal(err)
	}
	none := wantPeriod{noPeak: true}
	checkSummary(t, "zulu", got, full, time.Time{}, []wantPeriod{none, none, none, none})

	// bravo's peak-only hour 40 days back has no queries, so the first
	// query is 2 days back.
	got, err = ch.VendorDNSSummary(ctx, "bravo.pool.ntp.org", full[:1], h)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, "bravo", got, full[:1], h.Add(-2*day), []wantPeriod{{queries: 1800, peak: 3, p95: 2, peakAt: h.Add(-2 * day)}})

	got, err = ch.VendorDNSSummary(ctx, "delta.pool.ntp.org", full[:1], h)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, "delta", got, full[:1], h.Add(-2*day), []wantPeriod{{queries: 360, peak: 1, p95: 1, peakAt: h.Add(-2 * day)}})

	if _, err := ch.VendorDNSSummary(ctx, "alpha.vendors.example.net", full, h); !errors.Is(err, ErrRootNotServed) {
		t.Errorf("other root: err = %v, want ErrRootNotServed", err)
	}
}
