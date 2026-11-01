package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.ntppool.org/data-api/logscores"
	"go.ntppool.org/data-api/ntpdb"
)

var testScoreTs = pgtype.Timestamptz{Time: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Valid: true}

func logScore(monitorID int64, rttMicros int32, rttValid bool) ntpdb.LogScore {
	return ntpdb.LogScore{
		MonitorID: pgtype.Int8{Int64: monitorID, Valid: true},
		Rtt:       pgtype.Int4{Int32: rttMicros, Valid: rttValid},
	}
}

func scoresRow(monitorID int64, raw float64, status ntpdb.ServerScoresStatus) ntpdb.GetServerScoresByMonitorIDsRow {
	return ntpdb.GetServerScoresByMonitorIDsRow{
		MonitorID: monitorID,
		ScoreRaw:  raw,
		ScoreTs:   testScoreTs,
		Status:    status,
	}
}

func TestMonitorEntriesMonitorWithoutServerScore(t *testing.T) {
	history := &logscores.LogScoreHistory{
		LogScores: []ntpdb.LogScore{
			logScore(10, 10000, true),
			logScore(10, 20000, true),
			logScore(20, 0, false),
		},
		Monitors: map[int]string{10: "fra1", 20: "recentmedian (20)"},
		MonitorRows: map[int]ntpdb.Monitor{
			10: {ID: 10, Type: ntpdb.MonitorsTypeMonitor},
			20: {ID: 20, Type: ntpdb.MonitorsTypeScore},
		},
	}
	scores := []ntpdb.GetServerScoresByMonitorIDsRow{
		scoresRow(10, 19.47, ntpdb.ServerScoresStatusActive),
	}

	got := monitorEntries(history, scores)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}

	m10 := got[0]
	if m10.ID != 10 || m10.Name != history.Monitors[10] || m10.Type != "monitor" {
		t.Errorf("entry 10 = %+v", m10)
	}
	if m10.Ts == nil || *m10.Ts != "2026-11-01T12:00:00Z" {
		t.Errorf("entry 10 ts = %v", m10.Ts)
	}
	if m10.Score == nil || *m10.Score != 19.5 {
		t.Errorf("entry 10 score = %v", m10.Score)
	}
	if m10.Status == nil || *m10.Status != "active" {
		t.Errorf("entry 10 status = %v", m10.Status)
	}
	if m10.AvgRtt == nil || *m10.AvgRtt != 15.0 {
		t.Errorf("entry 10 avg_rtt = %v", m10.AvgRtt)
	}

	m20 := got[1]
	if m20.ID != 20 || m20.Name != history.Monitors[20] || m20.Type != "score" {
		t.Errorf("entry 20 = %+v", m20)
	}
	if m20.Ts != nil || m20.Score != nil || m20.Status != nil || m20.AvgRtt != nil {
		t.Errorf("entry 20 has values, want nil: %+v", m20)
	}

	b, err := json.Marshal(m20)
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{`"ts":null`, `"score":null`, `"status":null`} {
		if !strings.Contains(js, want) {
			t.Errorf("JSON %s missing %s", js, want)
		}
	}
	if strings.Contains(js, "avg_rtt") {
		t.Errorf("JSON %s has avg_rtt", js)
	}
}

func TestMonitorEntriesSortedByID(t *testing.T) {
	history := &logscores.LogScoreHistory{
		LogScores: []ntpdb.LogScore{logScore(30, 0, false), logScore(10, 0, false)},
		Monitors:  map[int]string{10: "a", 30: "b"},
		MonitorRows: map[int]ntpdb.Monitor{
			10: {ID: 10, Type: ntpdb.MonitorsTypeMonitor},
			30: {ID: 30, Type: ntpdb.MonitorsTypeMonitor},
		},
	}
	scores := []ntpdb.GetServerScoresByMonitorIDsRow{
		scoresRow(30, 10, ntpdb.ServerScoresStatusActive),
		scoresRow(10, 10, ntpdb.ServerScoresStatusActive),
	}

	got := monitorEntries(history, scores)
	if len(got) != 2 || got[0].ID != 10 || got[1].ID != 30 {
		ids := []int64{}
		for _, e := range got {
			ids = append(ids, e.ID)
		}
		t.Errorf("IDs = %v, want [10 30]", ids)
	}
}

func TestMonitorEntriesMissingMonitorRow(t *testing.T) {
	history := &logscores.LogScoreHistory{
		LogScores:   []ntpdb.LogScore{logScore(42, 0, false)},
		Monitors:    map[int]string{42: "42"},
		MonitorRows: map[int]ntpdb.Monitor{},
	}

	got := monitorEntries(history, nil)
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1: %+v", len(got), got)
	}
	e := got[0]
	if e.ID != 42 || e.Name != "42" || e.Type != "" || e.Ts != nil || e.Score != nil || e.Status != nil {
		t.Errorf("entry = %+v", e)
	}
}

func TestMonitorEntriesEmptyHistory(t *testing.T) {
	history := &logscores.LogScoreHistory{
		Monitors:    map[int]string{},
		MonitorRows: map[int]ntpdb.Monitor{},
	}

	got := monitorEntries(history, nil)
	if got != nil {
		t.Errorf("got %#v, want nil", got)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "null" {
		t.Errorf("JSON = %s, want null", b)
	}
}

func TestMonitorEntriesNullScoreTsUnchanged(t *testing.T) {
	history := &logscores.LogScoreHistory{
		LogScores:   []ntpdb.LogScore{logScore(10, 0, false)},
		Monitors:    map[int]string{10: "fra1"},
		MonitorRows: map[int]ntpdb.Monitor{10: {ID: 10, Type: ntpdb.MonitorsTypeMonitor}},
	}
	row := scoresRow(10, 20, ntpdb.ServerScoresStatusActive)
	row.ScoreTs = pgtype.Timestamptz{}

	got := monitorEntries(history, []ntpdb.GetServerScoresByMonitorIDsRow{row})
	if len(got) != 1 || got[0].Ts == nil || *got[0].Ts != "0001-01-01T00:00:00Z" {
		t.Errorf("entries = %+v", got)
	}
}
