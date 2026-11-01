package logscores

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/data-api/chdb"
	"go.ntppool.org/data-api/ntpdb"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type LogScoreHistory struct {
	LogScores []ntpdb.LogScore
	// Monitors has a display name for every monitor ID in LogScores.
	Monitors map[int]string
	// MonitorRows has the monitors row for each monitor ID in LogScores
	// that has one.
	MonitorRows map[int]ntpdb.Monitor
}

func GetHistoryClickHouse(ctx context.Context, ch *chdb.ClickHouse, db *pgxpool.Pool, serverID, monitorID int64, since time.Time, count int, fullHistory bool) (*LogScoreHistory, error) {
	log := logger.FromContext(ctx)
	ctx, span := tracing.Tracer().Start(ctx, "logscores.GetHistoryClickHouse",
		trace.WithAttributes(
			attribute.Int64("server", serverID),
			attribute.Int64("monitor", monitorID),
			attribute.Bool("full_history", fullHistory),
		),
	)
	defer span.End()

	log.DebugContext(ctx, "GetHistoryCH", "server", serverID, "monitor", monitorID, "since", since, "count", count, "full_history", fullHistory)

	ls, err := ch.Logscores(ctx, int(serverID), int(monitorID), since, count, fullHistory)
	if err != nil {
		log.ErrorContext(ctx, "clickhouse logscores", "err", err)
		return nil, err
	}

	q := ntpdb.NewWrappedQuerier(ntpdb.New(db))

	return NewLogScoreHistory(ctx, q, serverID, ls)
}

func GetHistoryPostgres(ctx context.Context, db *pgxpool.Pool, serverID, monitorID int64, since time.Time, count int) (*LogScoreHistory, error) {
	log := logger.FromContext(ctx)
	ctx, span := tracing.Tracer().Start(ctx, "logscores.GetHistoryPostgres")
	defer span.End()

	span.SetAttributes(
		attribute.Int64("server", serverID),
		attribute.Int64("monitor", monitorID),
	)

	log.Debug("GetHistoryPostgres", "server", serverID, "monitor", monitorID, "since", since, "count", count)

	q := ntpdb.NewWrappedQuerier(ntpdb.New(db))

	var ls []ntpdb.LogScore
	var err error
	if monitorID > 0 {
		ls, err = q.GetServerLogScoresByMonitorID(ctx, ntpdb.GetServerLogScoresByMonitorIDParams{
			ServerID:  int64(serverID),
			MonitorID: pgtype.Int8{Int64: int64(monitorID), Valid: true},
			Limit:     int32(count),
		})
	} else {
		ls, err = q.GetServerLogScores(ctx, ntpdb.GetServerLogScoresParams{
			ServerID: int64(serverID),
			Limit:    int32(count),
		})
	}
	if err != nil {
		return nil, err
	}

	return NewLogScoreHistory(ctx, q, serverID, ls)
}

// NewLogScoreHistory builds a LogScoreHistory for ls, loading the monitors
// rows for the monitor IDs in the data. Every monitor ID in ls (other than
// 0) gets a name; a monitor ID with no monitors row is named by its ID and
// logged.
func NewLogScoreHistory(ctx context.Context, q ntpdb.Querier, serverID int64, ls []ntpdb.LogScore) (*LogScoreHistory, error) {
	h := &LogScoreHistory{
		LogScores:   ls,
		Monitors:    map[int]string{},
		MonitorRows: map[int]ntpdb.Monitor{},
	}

	monitorIDs := []int64{}
	for _, l := range ls {
		// ClickHouse stores a NULL monitor_id (the server's overall
		// score in old data) as 0; neither is a monitor.
		if l.MonitorID.Valid && l.MonitorID.Int64 != 0 {
			monitorIDs = append(monitorIDs, l.MonitorID.Int64)
		}
	}
	slices.Sort(monitorIDs)
	monitorIDs = slices.Compact(monitorIDs)

	if len(monitorIDs) == 0 {
		return h, nil
	}

	dbmons, err := q.GetMonitorsByID(ctx, monitorIDs)
	if err != nil {
		return nil, err
	}
	for _, m := range dbmons {
		h.MonitorRows[int(m.ID)] = m
	}

	for _, id := range monitorIDs {
		if m, ok := h.MonitorRows[int(id)]; ok {
			h.Monitors[int(id)] = m.DisplayName()
			continue
		}
		logger.FromContext(ctx).WarnContext(ctx, "monitor in log scores has no monitors row",
			"server_id", serverID, "monitor_id", id)
		h.Monitors[int(id)] = (&ntpdb.Monitor{ID: id}).DisplayName()
	}

	return h, nil
}
