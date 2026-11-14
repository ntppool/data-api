package server

import (
	"context"
	"sync"
	"time"
)

// globalTotalCache holds the answer total of the query type for the most
// recent window. The total is the same for every server of an IP version,
// and the window only moves every 5 minutes.
type globalTotalCache struct {
	mu      sync.Mutex
	entries map[string]globalTotalEntry // by query type
}

type globalTotalEntry struct {
	end   time.Time
	total uint64
}

// get returns the cached total for qtype if it was loaded for the same end,
// and otherwise calls load and caches its result. Errors are not cached.
func (g *globalTotalCache) get(ctx context.Context, qtype string, start, end time.Time, load func(context.Context, string, time.Time, time.Time) (uint64, error)) (uint64, error) {
	g.mu.Lock()
	e, ok := g.entries[qtype]
	g.mu.Unlock()
	if ok && e.end.Equal(end) {
		return e.total, nil
	}

	// Loaded without the lock held, so a slow query doesn't hold up
	// requests for the other query type or a newer window.
	total, err := load(ctx, qtype, start, end)
	if err != nil {
		return 0, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries == nil {
		g.entries = map[string]globalTotalEntry{}
	}
	// Don't let a load for an older window replace a newer one.
	if cur, ok := g.entries[qtype]; !ok || !cur.end.After(end) {
		g.entries[qtype] = globalTotalEntry{end: end, total: total}
	}
	return total, nil
}
