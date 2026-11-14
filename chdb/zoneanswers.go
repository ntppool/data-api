package chdb

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"go.ntppool.org/common/tracing"

	"go.ntppool.org/data-api/answershare"
)

// ZoneAnswerBuckets returns, per 5-minute bucket and zone in [start, end),
// all answers of the query type from the zone and the server's share of them.
// Buckets where the zone gave no answers are left out.
func (d *ClickHouse) ZoneAnswerBuckets(ctx context.Context, serverIP, qtype string, zones []string, start, end time.Time) ([]answershare.Bucket, error) {
	ctx, span := tracing.Tracer().Start(ctx, "ZoneAnswerBuckets")
	defer span.End()

	rows, err := d.Logs.Query(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
	), `
	SELECT t.dt, t.Zone, c.count, t.total
	FROM (
		SELECT dt, Zone, sum(queries) AS total
		FROM dns.by_zone_5m
		WHERE Zone IN ? AND Qtype = ? AND dt >= ? AND dt < ?
		GROUP BY dt, Zone
	) t
	LEFT JOIN (
		SELECT dt, Zone, sum(queries) AS count
		FROM dns.by_zone_server_ip_5m
		WHERE Zone IN ? AND Qtype = ? AND ServerIP = ? AND dt >= ? AND dt < ?
		GROUP BY dt, Zone
	) c ON t.dt = c.dt AND t.Zone = c.Zone
	WHERE t.total > 0`,
		zones, qtype, start, end,
		zones, qtype, serverIP, start, end,
	)
	if err != nil {
		return nil, fmt.Errorf("zone answer buckets: %w", err)
	}
	defer rows.Close()

	var rv []answershare.Bucket
	for rows.Next() {
		var b answershare.Bucket
		if err := rows.Scan(&b.TS, &b.Zone, &b.Count, &b.Total); err != nil {
			return nil, fmt.Errorf("zone answer buckets scan: %w", err)
		}
		rv = append(rv, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("zone answer buckets: %w", err)
	}
	return rv, nil
}

// GlobalAnswerTotal returns all answers of the query type in [start, end).
func (d *ClickHouse) GlobalAnswerTotal(ctx context.Context, qtype string, start, end time.Time) (uint64, error) {
	ctx, span := tracing.Tracer().Start(ctx, "GlobalAnswerTotal")
	defer span.End()

	var total uint64
	err := d.Logs.QueryRow(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
	), `
	SELECT sum(queries) FROM dns.by_zone_5m
	WHERE Qtype = ? AND dt >= ? AND dt < ?`,
		qtype, start, end,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("global answer total: %w", err)
	}
	return total, nil
}

// ServerAnswerTotal returns the server's answers of the query type in
// [start, end), from every zone.
func (d *ClickHouse) ServerAnswerTotal(ctx context.Context, serverIP, qtype string, start, end time.Time) (uint64, error) {
	ctx, span := tracing.Tracer().Start(ctx, "ServerAnswerTotal")
	defer span.End()

	var total uint64
	err := d.Logs.QueryRow(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
	), `
	SELECT sum(queries) FROM dns.by_zone_server_ip_5m
	WHERE ServerIP = ? AND Qtype = ? AND dt >= ? AND dt < ?`,
		serverIP, qtype, start, end,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("server answer total: %w", err)
	}
	return total, nil
}

// ZoneNetspeedLog returns each zone's netspeed log rows in [start, end) plus
// its last row before start, in ascending time order per zone. A zone with
// no rows has no map entry.
func (d *ClickHouse) ZoneNetspeedLog(ctx context.Context, ipVersion string, zones []string, start, end time.Time) (map[string][]answershare.ZoneNetspeed, error) {
	ctx, span := tracing.Tracer().Start(ctx, "ZoneNetspeedLog")
	defer span.End()

	// The aggregates need their own aliases: "max(ts) AS ts" would shadow
	// ts in the WHERE. The union takes its column names from the first SELECT.
	rows, err := d.Logs.Query(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
	), `
	SELECT zone, ts, netspeed_active FROM (
		SELECT zone, ts, netspeed_active FROM dns.zone_netspeed_log
		WHERE ip_version = ? AND zone IN ? AND ts >= ? AND ts < ?
		UNION ALL
		SELECT zone, max(ts) AS last_ts, argMax(netspeed_active, ts) AS last_netspeed FROM dns.zone_netspeed_log
		WHERE ip_version = ? AND zone IN ? AND ts < ? GROUP BY zone
	)
	ORDER BY zone, ts`,
		ipVersion, zones, start, end,
		ipVersion, zones, start,
	)
	if err != nil {
		return nil, fmt.Errorf("zone netspeed log: %w", err)
	}
	defer rows.Close()

	rv := map[string][]answershare.ZoneNetspeed{}
	for rows.Next() {
		var (
			zone string
			z    answershare.ZoneNetspeed
		)
		if err := rows.Scan(&zone, &z.TS, &z.NetspeedActive); err != nil {
			return nil, fmt.Errorf("zone netspeed log scan: %w", err)
		}
		rv[zone] = append(rv[zone], z)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("zone netspeed log: %w", err)
	}
	return rv, nil
}

// ServerNetspeedLog returns the server's netspeed log rows in [start, end)
// plus its last row before start, in ascending time order.
func (d *ClickHouse) ServerNetspeedLog(ctx context.Context, serverIP string, start, end time.Time) ([]answershare.ServerNetspeed, error) {
	ctx, span := tracing.Tracer().Start(ctx, "ServerNetspeedLog")
	defer span.End()

	// GROUP BY server_ip makes the second half return no row, rather than
	// one row of default values, when the server has no row before start.
	rows, err := d.Logs.Query(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
	), `
	SELECT ts, netspeed, in_dns FROM (
		SELECT ts, netspeed, in_dns FROM dns.server_netspeed_log
		WHERE server_ip = ? AND ts >= ? AND ts < ?
		UNION ALL
		SELECT max(ts) AS last_ts, argMax(netspeed, ts) AS last_netspeed, argMax(in_dns, ts) AS last_in_dns FROM dns.server_netspeed_log
		WHERE server_ip = ? AND ts < ? GROUP BY server_ip
	)
	ORDER BY ts`,
		serverIP, start, end,
		serverIP, start,
	)
	if err != nil {
		return nil, fmt.Errorf("server netspeed log: %w", err)
	}
	defer rows.Close()

	var rv []answershare.ServerNetspeed
	for rows.Next() {
		var (
			s     answershare.ServerNetspeed
			inDNS uint8
		)
		if err := rows.Scan(&s.TS, &s.Netspeed, &inDNS); err != nil {
			return nil, fmt.Errorf("server netspeed log scan: %w", err)
		}
		s.InDNS = inDNS != 0
		rv = append(rv, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("server netspeed log: %w", err)
	}
	return rv, nil
}
