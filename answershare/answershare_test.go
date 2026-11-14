package answershare

import (
	"math"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)

// at returns the start of the i'th 5-minute bucket from t0.
func at(i int) time.Time {
	return t0.Add(time.Duration(i) * 5 * time.Minute)
}

func inDelta(t *testing.T, name string, want, got float64) {
	t.Helper()
	if math.Abs(want-got) > 1e-9 {
		t.Errorf("%s: got %v, want %v", name, got, want)
	}
}

func findZone(t *testing.T, r Response, name string) Zone {
	t.Helper()
	for _, z := range r.Zones {
		if z.Zone == name {
			return z
		}
	}
	t.Fatalf("zone %q not in response %+v", name, r.Zones)
	return Zone{}
}

func netspeed(t *testing.T, z Zone) float64 {
	t.Helper()
	if z.Netspeed == nil {
		t.Fatalf("zone %q: Netspeed is nil", z.Zone)
	}
	return *z.Netspeed
}

// steady is one zone "dk" with a zone netspeed of 100000 and a server
// netspeed of 1000 in DNS, both from an hour before the window.
func steady() Input {
	return Input{
		Zones: []string{"dk"},
		Buckets: []Bucket{
			{TS: at(0), Zone: "dk", Count: 10, Total: 1000},
			{TS: at(1), Zone: "dk", Count: 10, Total: 1000},
		},
		ZoneLog: map[string][]ZoneNetspeed{
			"dk": {{TS: t0.Add(-time.Hour), NetspeedActive: 100000}},
		},
		ServerLog: []ServerNetspeed{
			{TS: t0.Add(-time.Hour), Netspeed: 1000, InDNS: true},
		},
	}
}

func TestComputeSteadyState(t *testing.T) {
	r := Compute(steady())
	dk := findZone(t, r, "dk")
	if dk.Count != 20 {
		t.Errorf("Count: got %d, want 20", dk.Count)
	}
	inDelta(t, "Points", 100, dk.Points)
	inDelta(t, "Netspeed", 100, netspeed(t, dk))
}

func TestComputeNetspeedChange(t *testing.T) {
	in := steady()
	in.ServerLog = append(in.ServerLog, ServerNetspeed{TS: at(1), Netspeed: 3000, InDNS: true})
	// Buckets out of order: Compute must not rely on ClickHouse order.
	in.Buckets[0], in.Buckets[1] = in.Buckets[1], in.Buckets[0]

	dk := findZone(t, Compute(in), "dk")
	// 10000 × (1000×0.01 + 1000×0.03) / 2000
	inDelta(t, "Netspeed", 200, netspeed(t, dk))
	inDelta(t, "Points", 100, dk.Points)
}

func TestComputeVolumeWeighted(t *testing.T) {
	in := steady()
	in.Buckets = []Bucket{
		{TS: at(0), Zone: "dk", Count: 30, Total: 3000},
		{TS: at(1), Zone: "dk", Count: 10, Total: 1000},
	}
	in.ServerLog = append(in.ServerLog, ServerNetspeed{TS: at(1), Netspeed: 3000, InDNS: true})

	dk := findZone(t, Compute(in), "dk")
	// 10000 × (3000×0.01 + 1000×0.03) / 4000
	inDelta(t, "Netspeed", 150, netspeed(t, dk))
}

func TestComputeServerOutOfDNS(t *testing.T) {
	in := steady()
	in.Buckets[0].Count = 5
	in.Buckets[1].Count = 5
	in.ServerLog = []ServerNetspeed{{TS: t0.Add(-time.Hour), Netspeed: 1000, InDNS: false}}

	dk := findZone(t, Compute(in), "dk")
	if dk.Points <= 0 {
		t.Errorf("Points: got %v, want > 0", dk.Points)
	}
	inDelta(t, "Netspeed", 0, netspeed(t, dk))
}

func TestComputeServerBeforeFirstRow(t *testing.T) {
	in := steady()
	in.ServerLog = []ServerNetspeed{{TS: at(1), Netspeed: 1000, InDNS: true}}

	dk := findZone(t, Compute(in), "dk")
	// First bucket has share 0 and stays in the sums:
	// 10000 × (1000×0 + 1000×0.01) / 2000
	inDelta(t, "Netspeed", 50, netspeed(t, dk))
}

func TestComputeZoneLogStartsMidWindow(t *testing.T) {
	in := steady()
	in.Buckets = []Bucket{
		{TS: at(0), Zone: "dk", Count: 50, Total: 1000},
		{TS: at(1), Zone: "dk", Count: 30, Total: 3000},
	}
	in.ZoneLog["dk"] = []ZoneNetspeed{{TS: at(1), NetspeedActive: 100000}}

	dk := findZone(t, Compute(in), "dk")
	// Points from both buckets: 10000 × 80 / 4000.
	inDelta(t, "Points", 200, dk.Points)
	// Netspeed from the second bucket only: 10000 × (3000×0.01) / 3000.
	inDelta(t, "Netspeed", 100, netspeed(t, dk))
}

func TestComputeZoneLogAfterAllBuckets(t *testing.T) {
	in := steady()
	in.ZoneLog["dk"] = []ZoneNetspeed{{TS: at(2), NetspeedActive: 100000}}

	dk := findZone(t, Compute(in), "dk")
	if dk.Netspeed != nil {
		t.Errorf("Netspeed: got %v, want nil", *dk.Netspeed)
	}
	inDelta(t, "Points", 100, dk.Points)
}

func TestComputeZoneNoLog(t *testing.T) {
	in := steady()
	in.Zones = []string{"de", "dk"}
	in.Buckets = append(in.Buckets,
		Bucket{TS: at(0), Zone: "de", Count: 20, Total: 1000},
		Bucket{TS: at(1), Zone: "de", Count: 20, Total: 1000},
	)

	r := Compute(in)
	de := findZone(t, r, "de")
	if de.Netspeed != nil {
		t.Errorf("de Netspeed: got %v, want nil", *de.Netspeed)
	}
	inDelta(t, "de Points", 200, de.Points)
	inDelta(t, "dk Netspeed", 100, netspeed(t, findZone(t, r, "dk")))
}

func TestComputeZoneTotalZero(t *testing.T) {
	in := steady()
	in.ZoneLog["dk"] = []ZoneNetspeed{{TS: t0.Add(-time.Hour), NetspeedActive: 0}}

	dk := findZone(t, Compute(in), "dk")
	inDelta(t, "Netspeed", 10000, netspeed(t, dk))
}

func TestComputeZonesWithoutAnswers(t *testing.T) {
	in := steady()
	in.Zones = []string{"de", "dk", "europe"}
	in.Buckets = append(in.Buckets,
		Bucket{TS: at(0), Zone: "europe", Count: 0, Total: 5000},
	)
	in.ZoneLog["europe"] = []ZoneNetspeed{{TS: t0.Add(-time.Hour), NetspeedActive: 200000}}

	r := Compute(in)
	var got []string
	for _, z := range r.Zones {
		got = append(got, z.Zone)
	}
	if want := []string{"dk", "de", "europe"}; !slices.Equal(got, want) {
		t.Fatalf("Zones: got %v, want %v", got, want)
	}

	// Answers from the zone but none for the server: the expected share
	// is still there to compare against.
	europe := findZone(t, r, "europe")
	if europe.Count != 0 {
		t.Errorf("europe Count: got %d, want 0", europe.Count)
	}
	inDelta(t, "europe Points", 0, europe.Points)
	inDelta(t, "europe Netspeed", 50, netspeed(t, europe))

	// No answers from the zone at all in the window.
	de := findZone(t, r, "de")
	if de.Count != 0 {
		t.Errorf("de Count: got %d, want 0", de.Count)
	}
	inDelta(t, "de Points", 0, de.Points)
	if de.Netspeed != nil {
		t.Errorf("de Netspeed: got %v, want nil", *de.Netspeed)
	}
}

func TestComputeSortsByCount(t *testing.T) {
	in := Input{
		Zones: []string{"a", "b", "c"},
		Buckets: []Bucket{
			{TS: at(0), Zone: "a", Count: 10, Total: 1000},
			{TS: at(0), Zone: "c", Count: 30, Total: 1000},
			{TS: at(0), Zone: "b", Count: 30, Total: 1000},
		},
	}

	r := Compute(in)
	var got []string
	for _, z := range r.Zones {
		got = append(got, z.Zone)
	}
	want := []string{"b", "c", "a"}
	if !slices.Equal(got, want) {
		t.Errorf("Zones: got %v, want %v", got, want)
	}
}

func TestComputeGlobal(t *testing.T) {
	in := Input{
		Zones: []string{"@", "dk"},
		Buckets: []Bucket{
			{TS: at(0), Zone: "@", Count: 10, Total: 50000},
			{TS: at(0), Zone: "dk", Count: 30, Total: 1000},
		},
		// More than the 40 from the current zones: answers from zones
		// the server has left count too.
		ServerTotal: 50,
		GlobalTotal: 100000,
	}

	r := Compute(in)
	if r.Global.Count != 50 {
		t.Errorf("Global.Count: got %d, want 50", r.Global.Count)
	}
	inDelta(t, "Global.Points", 5, r.Global.Points)
}

func TestComputeEmpty(t *testing.T) {
	r := Compute(Input{})
	if r.Zones == nil {
		t.Error("Zones is nil, want empty slice")
	}
	if len(r.Zones) != 0 {
		t.Errorf("Zones: got %+v, want none", r.Zones)
	}
	if r.Global != (Global{}) {
		t.Errorf("Global: got %+v, want zero", r.Global)
	}
}

func TestComputeNoAnswers(t *testing.T) {
	r := Compute(Input{Zones: []string{"dk"}})
	if len(r.Zones) != 1 {
		t.Fatalf("Zones: got %+v, want dk only", r.Zones)
	}
	if want := (Zone{Zone: "dk"}); r.Zones[0] != want {
		t.Errorf("dk: got %+v, want %+v", r.Zones[0], want)
	}
	if r.Global != (Global{}) {
		t.Errorf("Global: got %+v, want zero", r.Global)
	}
}

func TestWindow(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 7, 31, 0, time.UTC)
	start, end := Window(now)
	wantEnd := time.Date(2026, 11, 5, 12, 5, 0, 0, time.UTC)
	wantStart := time.Date(2026, 11, 2, 12, 5, 0, 0, time.UTC)
	if !end.Equal(wantEnd) {
		t.Errorf("end: got %v, want %v", end, wantEnd)
	}
	if !start.Equal(wantStart) {
		t.Errorf("start: got %v, want %v", start, wantStart)
	}
}
