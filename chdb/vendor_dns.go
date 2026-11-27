package chdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"go.ntppool.org/common/tracing"
)

// ErrRootNotServed is returned for a vendor zone key in a DNS root with no
// series in ClickHouse.
var ErrRootNotServed = errors.New("no DNS data for this root")

// defaultVendorRoot is the root a bare label in a request means.
const defaultVendorRoot = "pool.ntp.org"

// vendorRoots maps each DNS root with a series to how its Vendor value is
// made from the key. chgw sets Vendor only for pool.ntp.org, to the zone
// label. Roots stored by FQDN later get an entry returning the key.
var vendorRoots = map[string]func(label, key string) string{
	"pool.ntp.org": func(label, _ string) string { return label },
}

// ParseVendorZoneKey returns the canonical key for a vendor zone selector:
// the zone's lowercase FQDN without a trailing dot. The selector is a bare
// label (meaning label.pool.ntp.org) or label.origin. The label is 3 to 63
// characters of [a-z0-9-], not starting or ending with "-". Input is ASCII
// lowercased first, and one trailing dot is removed.
func ParseVendorZoneKey(raw string) (string, error) {
	name := asciiLower(raw)
	name = strings.TrimSuffix(name, ".")
	if len(name) > 253 {
		return "", errors.New("zone name is longer than 253 characters")
	}

	label, origin, found := strings.Cut(name, ".")
	if !found {
		origin = defaultVendorRoot
	}
	if !validZoneLabel(label) {
		return "", fmt.Errorf("invalid zone label %q", label)
	}
	if !validHostname(origin) {
		return "", fmt.Errorf("invalid DNS root %q", origin)
	}

	key := label + "." + origin
	if len(key) > 253 {
		return "", errors.New("zone name is longer than 253 characters")
	}
	return key, nil
}

// VendorRootServed returns ErrRootNotServed if the key's DNS root has no
// series. key is a canonical key from ParseVendorZoneKey.
func VendorRootServed(key string) error {
	_, err := vendorValue(key)
	return err
}

func vendorValue(key string) (string, error) {
	label, origin, _ := strings.Cut(key, ".")
	f, ok := vendorRoots[origin]
	if !ok {
		return "", ErrRootNotServed
	}
	return f(label, key), nil
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func validZoneLabel(l string) bool {
	return len(l) >= 3 && validLabel(l)
}

func validHostname(h string) bool {
	if h == "" {
		return false
	}
	for l := range strings.SplitSeq(h, ".") {
		if !validLabel(l) {
			return false
		}
	}
	return true
}

// validLabel matches [a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?.
func validLabel(l string) bool {
	if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// VendorDNSPoint is one window of a vendor zone's query series.
type VendorDNSPoint struct {
	Window  time.Time
	Queries uint64
	// PeakQPS and P95QPS are nil while the hourly refresh hasn't filled
	// the window (queries > 0 and peak_qps = 0).
	PeakQPS *uint64
	P95QPS  *uint64
}

// SummaryPeriod is one period of a summary, [From, to).
type SummaryPeriod struct {
	Name string
	From time.Time
}

// VendorDNSSummary is a vendor zone's summary periods.
type VendorDNSSummary struct {
	// FirstQuery is the zone's first hour with queries before to, in all
	// the data, not only the periods. It is nil when the zone has none.
	FirstQuery *time.Time
	Periods    []VendorDNSPeriod
}

// VendorDNSPeriod is the summary for one period.
type VendorDNSPeriod struct {
	Name    string
	From    time.Time
	Queries uint64
	// PeakQPS, PeakAt and MaxP95QPS are nil when no hour in the period
	// has a peak yet.
	PeakQPS   *uint64
	PeakAt    *time.Time
	MaxP95QPS *uint64
}

func vendorTable(step time.Duration) (string, error) {
	switch step {
	case 5 * time.Minute:
		return "dns.by_vendor_5m", nil
	case time.Hour:
		return "dns.by_vendor_1h", nil
	default:
		return "", fmt.Errorf("no vendor table for step %s", step)
	}
}

func chDateTime(t time.Time) string {
	return t.UTC().Format(time.DateTime)
}

// VendorDNS returns the windows of the vendor zone's series in [from, to)
// with queries, in time order. key is a canonical key; step is 5m or 1h.
func (d *ClickHouse) VendorDNS(ctx context.Context, key string, step time.Duration, from, to time.Time) ([]VendorDNSPoint, error) {
	vendor, err := vendorValue(key)
	if err != nil {
		return nil, err
	}
	table, err := vendorTable(step)
	if err != nil {
		return nil, err
	}
	if !from.Before(to) {
		return nil, nil
	}

	ctx, span := tracing.Tracer().Start(ctx, "VendorDNS")
	defer span.End()

	// GROUP BY: unmerged parts can hold more than one row per window.
	rows, err := d.Logs.Query(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
		clickhouse.WithParameters(clickhouse.Parameters{
			"vendor": vendor,
			"from":   chDateTime(from),
			"to":     chDateTime(to),
		}),
	), `
	SELECT window, sum(queries) AS queries, max(peak_qps) AS peak_qps, max(p95_qps) AS p95_qps
	FROM `+table+`
	WHERE Vendor = {vendor:String}
	  AND window >= {from:DateTime('UTC')} AND window < {to:DateTime('UTC')}
	GROUP BY window
	ORDER BY window`)
	if err != nil {
		return nil, fmt.Errorf("vendor dns: %w", err)
	}
	defer rows.Close()

	var rv []VendorDNSPoint
	for rows.Next() {
		var (
			p         VendorDNSPoint
			peak, p95 uint64
		)
		if err := rows.Scan(&p.Window, &p.Queries, &peak, &p95); err != nil {
			return nil, fmt.Errorf("vendor dns scan: %w", err)
		}
		p.Window = p.Window.UTC()
		if !(p.Queries > 0 && peak == 0) {
			p.PeakQPS, p.P95QPS = &peak, &p95
		}
		rv = append(rv, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("vendor dns: %w", err)
	}
	return rv, nil
}

// VendorDNSSummary returns, for each period, the vendor zone's queries,
// highest peak (and its hour) and highest hourly p95 in [period.From, to),
// and the zone's first hour with queries, from the hourly table in one
// query. key is a canonical key.
func (d *ClickHouse) VendorDNSSummary(ctx context.Context, key string, periods []SummaryPeriod, to time.Time) (*VendorDNSSummary, error) {
	vendor, err := vendorValue(key)
	if err != nil {
		return nil, err
	}
	if len(periods) == 0 {
		return nil, errors.New("vendor dns summary: no periods")
	}

	ctx, span := tracing.Tracer().Start(ctx, "VendorDNSSummary")
	defer span.End()

	params := clickhouse.Parameters{
		"vendor": vendor,
		"to":     chDateTime(to),
	}
	cols := make([]string, 0, 4*len(periods)+1)
	for i, p := range periods {
		f := fmt.Sprintf("{f%d:DateTime('UTC')}", i)
		params[fmt.Sprintf("f%d", i)] = chDateTime(p.From)
		cols = append(cols,
			"sumIf(q, window >= "+f+")",
			"maxIf(p, window >= "+f+")",
			"argMaxIf(window, p, window >= "+f+")",
			"maxIf(p95, window >= "+f+")",
		)
	}
	// The first hour with queries; the refresh's rows add peaks with 0
	// queries.
	cols = append(cols, "minIfOrNull(window, q > 0)")

	// The inner query reads every hour before to, for the first hour with
	// queries. Its GROUP BY sums the rows unmerged parts can hold for one
	// window. A peak of 0 is the column default before the refresh.
	query := `
	SELECT ` + strings.Join(cols, ",\n\t  ") + `
	FROM (
	  SELECT window, sum(queries) AS q, max(peak_qps) AS p, max(p95_qps) AS p95
	  FROM dns.by_vendor_1h
	  WHERE Vendor = {vendor:String} AND window < {to:DateTime('UTC')}
	  GROUP BY window
	)`

	type periodRow struct {
		queries, peak, p95 uint64
		peakAt             time.Time
	}
	vals := make([]periodRow, len(periods))
	var firstQuery *time.Time
	dest := make([]any, 0, 4*len(periods)+1)
	for i := range vals {
		dest = append(dest, &vals[i].queries, &vals[i].peak, &vals[i].peakAt, &vals[i].p95)
	}
	dest = append(dest, &firstQuery)

	err = d.Logs.QueryRow(clickhouse.Context(ctx,
		clickhouse.WithSpan(span.SpanContext()),
		clickhouse.WithParameters(params),
	), query).Scan(dest...)
	if err != nil {
		return nil, fmt.Errorf("vendor dns summary: %w", err)
	}

	rv := &VendorDNSSummary{Periods: make([]VendorDNSPeriod, len(periods))}
	if firstQuery != nil {
		t := firstQuery.UTC()
		rv.FirstQuery = &t
	}
	for i, p := range periods {
		v := vals[i]
		rv.Periods[i] = VendorDNSPeriod{Name: p.Name, From: p.From, Queries: v.queries}
		if p.From.Before(to) && v.peak > 0 {
			peakAt := v.peakAt.UTC()
			rv.Periods[i].PeakQPS, rv.Periods[i].PeakAt, rv.Periods[i].MaxP95QPS = &v.peak, &peakAt, &v.p95
		}
	}
	return rv, nil
}
