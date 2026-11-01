package chdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	clickhousedriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// queryRecorder records the query and args of each Query call and fails it.
type queryRecorder struct {
	clickhouse.Conn
	query string
	args  []any
}

func (q *queryRecorder) Query(_ context.Context, query string, args ...any) (clickhousedriver.Rows, error) {
	q.query = query
	q.args = args
	return nil, errors.New("recorded")
}

func countWeekPredicates(query string) int {
	return strings.Count(query, "toStartOfWeek(ts)")
}

func TestLogscoresWeekBound(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	// Sunday 05:00 in Tokyo is still Saturday in UTC.
	since := time.Date(2026, 9, 13, 5, 0, 0, 0, tokyo)

	for _, monitorID := range []int{0, 24} {
		rec := &queryRecorder{}
		ch := &ClickHouse{Scores: rec}
		_, _ = ch.Logscores(context.Background(), 21950, monitorID, since, 100, false)

		if n := countWeekPredicates(rec.query); n != 1 {
			t.Errorf("monitor %d: %d toStartOfWeek(ts) predicates, want 1: %s", monitorID, n, rec.query)
		}
		if !strings.Contains(rec.query, "toStartOfWeek(ts) >= toStartOfWeek(toDateTime(?))") {
			t.Errorf("monitor %d: week lower bound missing: %s", monitorID, rec.query)
		}
		if got, want := strings.Count(rec.query, "?"), len(rec.args); got != want {
			t.Fatalf("monitor %d: %d placeholders, %d args", monitorID, got, want)
		}
		// args end with since, since as Unix seconds, limit
		n := len(rec.args)
		if got := rec.args[n-3]; got != since {
			t.Errorf("monitor %d: ts arg = %v, want %v", monitorID, got, since)
		}
		if got := rec.args[n-2]; got != since.Unix() {
			t.Errorf("monitor %d: week arg = %#v, want int64 %d", monitorID, got, since.Unix())
		}
	}
}

func TestLogscoresFullHistoryHasNoWeekBound(t *testing.T) {
	rec := &queryRecorder{}
	ch := &ClickHouse{Scores: rec}
	_, _ = ch.Logscores(context.Background(), 21950, 24, time.Time{}, 0, true)

	if n := countWeekPredicates(rec.query); n != 0 {
		t.Errorf("%d toStartOfWeek(ts) predicates, want 0: %s", n, rec.query)
	}
}

func TestLogscoresTimeRangeWeekBounds(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 9, 12, 20, 0, 0, 0, la)
	to := time.Date(2026, 9, 19, 20, 0, 0, 0, la)

	for _, monitorID := range []int{0, 24} {
		rec := &queryRecorder{}
		ch := &ClickHouse{Scores: rec}
		_, _ = ch.LogscoresTimeRange(context.Background(), 21950, monitorID, from, to, 1000)

		if n := countWeekPredicates(rec.query); n != 2 {
			t.Errorf("monitor %d: %d toStartOfWeek(ts) predicates, want 2: %s", monitorID, n, rec.query)
		}
		if got, want := strings.Count(rec.query, "?"), len(rec.args); got != want {
			t.Fatalf("monitor %d: %d placeholders, %d args", monitorID, got, want)
		}
		// server_id, from, to, from as Unix seconds, to as Unix seconds, ...
		want := []any{21950, from, to, from.Unix(), to.Unix()}
		for i, w := range want {
			if rec.args[i] != w {
				t.Errorf("monitor %d: arg %d = %#v, want %#v", monitorID, i, rec.args[i], w)
			}
		}
	}
}

// columnRows scans rows through the clickhouse-go column types that a
// log_scores select returns, so NULL handling matches the driver.
type columnRows struct {
	cols []column.Interface
	row  int
}

func (r *columnRows) Scan(dest ...any) error {
	for i, d := range dest {
		if err := r.cols[i].ScanRow(d, r.row); err != nil {
			return err
		}
	}
	return nil
}

func newLogScoreColumns(t *testing.T, rows ...[]any) *columnRows {
	t.Helper()
	types := []column.Type{
		"UInt32", "UInt32", "DateTime", "Float64", "Float64",
		"Nullable(Float64)", "Nullable(UInt32)", "Nullable(UInt8)",
		"LowCardinality(Nullable(String))", "LowCardinality(Nullable(String))",
	}
	cr := &columnRows{}
	for i, typ := range types {
		col, err := typ.Column(fmt.Sprintf("c%d", i), &column.ServerContext{})
		if err != nil {
			t.Fatalf("column %s: %v", typ, err)
		}
		for _, r := range rows {
			if err := col.AppendRow(r[i]); err != nil {
				t.Fatalf("append %s %v: %v", typ, r[i], err)
			}
		}
		// Round-trip through the wire format: LowCardinality only builds
		// its key index when encoded, as it is when received from a server.
		var buf proto.Buffer
		if cs, ok := col.(column.CustomSerialization); ok {
			if err := cs.WriteStatePrefix(&buf); err != nil {
				t.Fatalf("write prefix %s: %v", typ, err)
			}
		}
		col.Encode(&buf)
		decoded, err := typ.Column(col.Name(), &column.ServerContext{})
		if err != nil {
			t.Fatalf("column %s: %v", typ, err)
		}
		reader := proto.NewReader(bytes.NewReader(buf.Buf))
		if cs, ok := decoded.(column.CustomSerialization); ok {
			if err := cs.ReadStatePrefix(reader); err != nil {
				t.Fatalf("read prefix %s: %v", typ, err)
			}
		}
		if err := decoded.Decode(reader, len(rows)); err != nil {
			t.Fatalf("decode %s: %v", typ, err)
		}
		cr.cols = append(cr.cols, decoded)
	}
	return cr
}

func TestScanLogScoreNulls(t *testing.T) {
	ts := time.Unix(1793800000, 0).UTC()
	rows := newLogScoreColumns(t,
		[]any{uint32(24), uint32(21950), ts, 19.5, 1.0, nil, nil, nil, nil, nil},
		[]any{uint32(24), uint32(21950), ts, -5.0, -2.0, 0.25, uint32(1200), uint8(1), "warn", "err"},
	)

	row, err := scanLogScore(rows)
	if err != nil {
		t.Fatalf("NULL row: %v", err)
	}
	if row.Offset.Valid || row.Rtt.Valid {
		t.Errorf("NULL row: offset valid %v, rtt valid %v, want both false", row.Offset.Valid, row.Rtt.Valid)
	}
	if row.Attributes.Leap != 0 || row.Attributes.Warning != "" || row.Attributes.Error != "" {
		t.Errorf("NULL row: attributes = %+v, want zero leap/warning/error", row.Attributes)
	}

	rows.row = 1
	row, err = scanLogScore(rows)
	if err != nil {
		t.Fatalf("value row: %v", err)
	}
	if row.Offset.Float64 != 0.25 || !row.Offset.Valid || row.Rtt.Int32 != 1200 || !row.Rtt.Valid {
		t.Errorf("value row: offset %+v, rtt %+v", row.Offset, row.Rtt)
	}
	if row.Attributes.Leap != 1 || row.Attributes.Warning != "warn" || row.Attributes.Error != "err" {
		t.Errorf("value row: attributes = %+v", row.Attributes)
	}
}
