package server

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGlobalTotalCache(t *testing.T) {
	ctx := context.Background()
	end1 := time.Date(2026, 11, 5, 12, 5, 0, 0, time.UTC)
	end2 := end1.Add(5 * time.Minute)

	var (
		g     globalTotalCache
		calls int
		fail  error
	)
	// The loaded value encodes the query type and end, so a stale or
	// mixed-up cache entry shows up as a wrong value.
	load := func(_ context.Context, qtype string, start, end time.Time) (uint64, error) {
		calls++
		if fail != nil {
			return 0, fail
		}
		if !start.Equal(end.Add(-72 * time.Hour)) {
			t.Errorf("load: start %v doesn't match end %v", start, end)
		}
		v := uint64(end.Unix())
		if qtype == "AAAA" {
			v += 1
		}
		return v, nil
	}

	check := func(step, qtype string, end time.Time, want uint64, wantCalls int) {
		t.Helper()
		got, err := g.get(ctx, qtype, end.Add(-72*time.Hour), end, load)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", step, err)
		}
		if got != want {
			t.Errorf("%s: got %d, want %d", step, got, want)
		}
		if calls != wantCalls {
			t.Errorf("%s: load called %d times, want %d", step, calls, wantCalls)
		}
	}

	a1 := uint64(end1.Unix())
	a2 := uint64(end2.Unix())

	check("first A", "A", end1, a1, 1)
	check("cached A", "A", end1, a1, 1)
	check("first AAAA", "AAAA", end1, a1+1, 2)
	check("A still cached", "A", end1, a1, 2)
	check("A new end", "A", end2, a2, 3)

	fail = errors.New("clickhouse down")
	if _, err := g.get(ctx, "AAAA", end2.Add(-72*time.Hour), end2, load); !errors.Is(err, fail) {
		t.Fatalf("load error: got %v, want %v", err, fail)
	}
	if calls != 4 {
		t.Errorf("load error: load called %d times, want 4", calls)
	}
	fail = nil
	check("AAAA after error", "AAAA", end2, a2+1, 5)
}
