package chdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgtype"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/data-api/ntpdb"
)

// scanLogScore reads one ClickHouse log_scores row into an ntpdb.LogScore.
// The ClickHouse columns are unsigned (monitor_id/server_id UInt32, rtt UInt32),
// but the PostgreSQL-generated model uses signed/pgtype fields, so
// the row is scanned into locals matching the ClickHouse types and then converted.
// leap, warning and error are Nullable in ClickHouse; LogScoreAttributes has no
// NULL, so a NULL becomes the zero value (omitted from the JSON attributes).
func scanLogScore(rows interface{ Scan(...any) error }) (ntpdb.LogScore, error) {
	row := ntpdb.LogScore{}

	var (
		monitorID uint32
		serverID  uint32
		ts        time.Time
		offset    sql.NullFloat64
		rtt       sql.NullInt32
		leap      sql.Null[uint8]
		warning   sql.NullString
		errMsg    sql.NullString
	)

	if err := rows.Scan(
		&monitorID,
		&serverID,
		&ts,
		&row.Score,
		&row.Step,
		&offset,
		&rtt,
		&leap,
		&warning,
		&errMsg,
	); err != nil {
		return row, err
	}

	row.MonitorID = pgtype.Int8{Int64: int64(monitorID), Valid: true}
	row.ServerID = int64(serverID)
	row.Ts = pgtype.Timestamptz{Time: ts, Valid: true}
	row.Offset = pgtype.Float8{Float64: offset.Float64, Valid: offset.Valid}
	row.Rtt = pgtype.Int4{Int32: rtt.Int32, Valid: rtt.Valid}
	row.Attributes.Leap = int8(leap.V)
	row.Attributes.Warning = warning.String
	row.Attributes.Error = errMsg.String

	return row, nil
}

// weekBoundArgs documents how the toStartOfWeek(toDateTime(?)) bounds are
// bound: as Unix seconds, so toDateTime converts them in the server's default
// time zone, the same one ts and the table's toStartOfWeek(ts) key use.
// Binding a time.Time instead would make clickhouse-go send
// toDateTime('...', '<zone>') for any Location other than Local or the
// server's zone, and toStartOfWeek would then compute the week in that zone
// and could drop rows near a Sunday midnight.
func weekBoundArgs(t ...time.Time) []any {
	rv := make([]any, len(t))
	for i, v := range t {
		rv[i] = v.Unix()
	}
	return rv
}

func (d *ClickHouse) Logscores(ctx context.Context, serverID, monitorID int, since time.Time, limit int, fullHistory bool) ([]ntpdb.LogScore, error) {
	log := logger.Setup()
	ctx, span := tracing.Tracer().Start(ctx, "CH Logscores")
	defer span.End()

	recentFirst := true

	if since.IsZero() && !fullHistory {
		since = time.Now().Add(4 * -24 * time.Hour)
	} else {
		recentFirst = false
	}

	args := []interface{}{serverID}
	query := `select monitor_id,server_id,ts,
                toFloat64(score),toFloat64(step),toFloat64(offset),
                rtt,leap,warning,error
              from log_scores
              where
                server_id = ?`

	if monitorID > 0 {
		query = `select monitor_id,server_id,ts,
                toFloat64(score),toFloat64(step),toFloat64(offset),
                rtt,leap,warning,error
              from log_scores
              where
                server_id = ?
                and monitor_id = ?`
		args = []interface{}{serverID, monitorID}
	}

	if fullHistory {
		query += " order by ts"
		if recentFirst {
			query += " desc"
		}
	} else {
		// The toStartOfWeek predicate never drops a row that ts > ? keeps;
		// it is there so ClickHouse can use the toStartOfWeek(ts) part of
		// the log_scores_shard4 sort key. See weekBoundArgs.
		query += " and ts > ? and toStartOfWeek(ts) >= toStartOfWeek(toDateTime(?)) order by ts "
		if recentFirst {
			query += "desc "
		}
		query += "limit ?"
		args = append(args, since)
		args = append(args, weekBoundArgs(since)...)
		args = append(args, limit)
	}

	log.DebugContext(ctx, "clickhouse query", "query", query, "args", args)

	rows, err := d.Scores.Query(
		clickhouse.Context(
			ctx, clickhouse.WithSpan(span.SpanContext()),
		),
		query, args...,
	)
	if err != nil {
		log.ErrorContext(ctx, "query error", "err", err)
		return nil, fmt.Errorf("database error")
	}

	rv := []ntpdb.LogScore{}

	for rows.Next() {
		row, err := scanLogScore(rows)
		if err != nil {
			// Fail the whole request so the caller returns a 500 rather than
			// silently serving partial/empty data. If this turns into frequent
			// user-facing errors, we could tolerate a few (or a small
			// percentage of) row errors per request when the rest is good data.
			log.ErrorContext(ctx, "could not parse row", "err", err)
			return nil, fmt.Errorf("could not parse log_scores row: %w", err)
		}
		rv = append(rv, row)
	}
	if err := rows.Err(); err != nil {
		log.ErrorContext(ctx, "rows error", "err", err)
		return nil, fmt.Errorf("database error")
	}

	return rv, nil
}

// LogscoresTimeRange queries log scores within a specific time range for Grafana integration
func (d *ClickHouse) LogscoresTimeRange(ctx context.Context, serverID, monitorID int, from, to time.Time, limit int) ([]ntpdb.LogScore, error) {
	log := logger.Setup()
	ctx, span := tracing.Tracer().Start(ctx, "CH LogscoresTimeRange")
	defer span.End()

	args := []interface{}{serverID, from, to}
	args = append(args, weekBoundArgs(from, to)...)

	// The toStartOfWeek predicates are only for the sort key; see weekBoundArgs.
	query := `select monitor_id,server_id,ts,
                toFloat64(score),toFloat64(step),toFloat64(offset),
                rtt,leap,warning,error
              from log_scores
              where
                server_id = ?
                and ts >= ?
                and ts <= ?
                and toStartOfWeek(ts) >= toStartOfWeek(toDateTime(?))
                and toStartOfWeek(ts) <= toStartOfWeek(toDateTime(?))`

	if monitorID > 0 {
		query += " and monitor_id = ?"
		args = append(args, monitorID)
	}

	// Always order by timestamp ASC for Grafana convention
	query += " order by ts ASC"

	// Apply limit to prevent memory issues
	if limit > 0 {
		query += " limit ?"
		args = append(args, limit)
	}

	log.DebugContext(
		ctx, "clickhouse time range query",
		"query", query,
		"args", args,
		"server_id", serverID,
		"monitor_id", monitorID,
		"from", from.Format(time.RFC3339),
		"to", to.Format(time.RFC3339),
		"limit", limit,
		"full_sql_with_params", func() string {
			// Build a readable SQL query with parameters substituted for debugging
			sqlDebug := query
			paramIndex := 0
			for strings.Contains(sqlDebug, "?") && paramIndex < len(args) {
				var replacement string
				switch v := args[paramIndex].(type) {
				case int, int64:
					replacement = fmt.Sprintf("%d", v)
				case time.Time:
					replacement = fmt.Sprintf("'%s'", v.Format("2006-01-02 15:04:05"))
				default:
					replacement = fmt.Sprintf("'%v'", v)
				}
				sqlDebug = strings.Replace(sqlDebug, "?", replacement, 1)
				paramIndex++
			}
			return sqlDebug
		}(),
	)

	rows, err := d.Scores.Query(
		clickhouse.Context(
			ctx, clickhouse.WithSpan(span.SpanContext()),
		),
		query, args...,
	)
	if err != nil {
		log.ErrorContext(ctx, "time range query error", "err", err)
		return nil, fmt.Errorf("database error")
	}

	rv := []ntpdb.LogScore{}

	for rows.Next() {
		row, err := scanLogScore(rows)
		if err != nil {
			// Fail the whole request so the caller returns a 500 rather than
			// silently serving partial/empty data. If this turns into frequent
			// user-facing errors, we could tolerate a few (or a small
			// percentage of) row errors per request when the rest is good data.
			log.ErrorContext(ctx, "could not parse row", "err", err)
			return nil, fmt.Errorf("could not parse log_scores row: %w", err)
		}
		rv = append(rv, row)
	}
	if err := rows.Err(); err != nil {
		log.ErrorContext(ctx, "rows error", "err", err)
		return nil, fmt.Errorf("database error")
	}

	log.InfoContext(
		ctx, "time range query results",
		"rows_returned", len(rv),
		"server_id", serverID,
		"monitor_id", monitorID,
		"time_range", fmt.Sprintf("%s to %s", from.Format(time.RFC3339), to.Format(time.RFC3339)),
		"limit", limit,
		"sample_rows", func() []map[string]interface{} {
			samples := make([]map[string]interface{}, 0, 3)
			for i, row := range rv {
				if i >= 3 {
					break
				}
				samples = append(samples, map[string]interface{}{
					"monitor_id":   row.MonitorID,
					"ts":           row.Ts.Time.Format(time.RFC3339),
					"score":        row.Score,
					"rtt_valid":    row.Rtt.Valid,
					"offset_valid": row.Offset.Valid,
				})
			}
			return samples
		}(),
	)

	return rv, nil
}
