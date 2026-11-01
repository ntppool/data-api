package logscores

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"go.ntppool.org/data-api/ntpdb"
)

type fakeQuerier struct {
	ntpdb.Querier
	monitors []ntpdb.Monitor
	err      error
}

func (f *fakeQuerier) GetMonitorsByID(ctx context.Context, ids []int64) ([]ntpdb.Monitor, error) {
	return f.monitors, f.err
}

func ls(ids ...int64) []ntpdb.LogScore {
	r := make([]ntpdb.LogScore, 0, len(ids))
	for _, id := range ids {
		r = append(r, ntpdb.LogScore{MonitorID: pgtype.Int8{Int64: id, Valid: true}})
	}
	return r
}

func TestNewLogScoreHistoryKeepsMonitorRows(t *testing.T) {
	q := &fakeQuerier{monitors: []ntpdb.Monitor{
		{ID: 10, TlsName: pgtype.Text{String: "fra1.example.com", Valid: true}, Type: ntpdb.MonitorsTypeMonitor},
		{ID: 20, Type: ntpdb.MonitorsTypeScore, Location: "recentmedian"},
	}}
	data := ls(10, 20, 10)

	h, err := NewLogScoreHistory(context.Background(), q, 1, data)
	if err != nil {
		t.Fatalf("NewLogScoreHistory: %v", err)
	}

	want := map[int]string{10: "fra1", 20: "recentmedian (20)"}
	if !maps.Equal(h.Monitors, want) {
		t.Errorf("Monitors = %v, want %v", h.Monitors, want)
	}
	if got := h.MonitorRows[10].Type; got != ntpdb.MonitorsTypeMonitor {
		t.Errorf("MonitorRows[10].Type = %q, want %q", got, ntpdb.MonitorsTypeMonitor)
	}
	if got := h.MonitorRows[20].Type; got != ntpdb.MonitorsTypeScore {
		t.Errorf("MonitorRows[20].Type = %q, want %q", got, ntpdb.MonitorsTypeScore)
	}
	if !slices.Equal(h.LogScores, data) {
		t.Errorf("LogScores not the input")
	}
}

func TestNewLogScoreHistoryMissingMonitorRow(t *testing.T) {
	q := &fakeQuerier{monitors: []ntpdb.Monitor{
		{ID: 10, TlsName: pgtype.Text{String: "fra1.example.com", Valid: true}},
	}}

	h, err := NewLogScoreHistory(context.Background(), q, 1, ls(10, 42))
	if err != nil {
		t.Fatalf("NewLogScoreHistory: %v", err)
	}
	if got := h.Monitors[42]; got != "42" {
		t.Errorf("Monitors[42] = %q, want %q", got, "42")
	}
	if _, ok := h.MonitorRows[42]; ok {
		t.Errorf("MonitorRows[42] present, want absent")
	}
}

func TestNewLogScoreHistoryQueryError(t *testing.T) {
	qErr := errors.New("query failed")
	q := &fakeQuerier{err: qErr}

	_, err := NewLogScoreHistory(context.Background(), q, 1, ls(10))
	if !errors.Is(err, qErr) {
		t.Errorf("err = %v, want %v", err, qErr)
	}
}

// ClickHouse stores a NULL log_scores.monitor_id (the server's overall
// score) as 0; it is not a monitor.
func TestNewLogScoreHistoryIgnoresMonitorZero(t *testing.T) {
	q := &fakeQuerier{}

	h, err := NewLogScoreHistory(context.Background(), q, 1, ls(0))
	if err != nil {
		t.Fatalf("NewLogScoreHistory: %v", err)
	}
	if name, ok := h.Monitors[0]; ok {
		t.Errorf("Monitors[0] = %q, want absent", name)
	}
}
