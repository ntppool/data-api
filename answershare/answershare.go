// Package answershare computes a server's share of DNS answers per
// answering zone, and the share its netspeed history leads us to expect.
package answershare

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// pointBasis is the scale of Points and Netspeed: 10000 is all answers.
const pointBasis = 10000

// windowLength is the length of the window that Window returns.
const windowLength = 72 * time.Hour

// Bucket is one 5-minute bucket of answers for one zone: the server's
// answers (Count) and all answers from the zone (Total).
type Bucket struct {
	TS    time.Time
	Zone  string
	Count uint64
	Total uint64
}

// ZoneNetspeed is a row from the zone netspeed log.
type ZoneNetspeed struct {
	TS             time.Time
	NetspeedActive uint64
}

// ServerNetspeed is a row from the server netspeed log.
type ServerNetspeed struct {
	TS       time.Time
	Netspeed uint64
	InDNS    bool
}

// Input is everything Compute needs for one server.
type Input struct {
	Zones       []string                  // the server's current zones
	Buckets     []Bucket                  // any order
	ZoneLog     map[string][]ZoneNetspeed // ascending TS per zone
	ServerLog   []ServerNetspeed          // ascending TS
	GlobalTotal uint64                    // all answers of the query type in the window
}

// Global is the server's answers in its current zones as a share of all
// answers of the query type.
type Global struct {
	Count  uint64
	Points float64
}

// Zone is the server's share of the answers from one zone, and the share
// its netspeed history leads us to expect. Netspeed is nil when the zone
// has no netspeed history in the window.
type Zone struct {
	Zone     string
	Count    uint64
	Points   float64
	Netspeed *float64 `json:",omitempty"`
}

// Response is the DNS answers result by answering zone.
type Response struct {
	Global      Global
	Zones       []Zone
	PointSymbol string
}

// Window returns the 72 hours ending at the last 5-minute boundary at or
// before now, in UTC.
func Window(now time.Time) (start, end time.Time) {
	end = now.UTC().Truncate(5 * time.Minute)
	return end.Add(-windowLength), end
}

// Compute returns the server's Points and expected share (Netspeed) per
// zone. Zones without answers are left out; the rest are sorted by Count,
// largest first. PointSymbol is left for the caller to set.
func Compute(in Input) Response {
	buckets := slices.Clone(in.Buckets)
	slices.SortFunc(buckets, func(a, b Bucket) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return a.TS.Compare(b.TS)
	})
	byZone := map[string][]Bucket{}
	for i := 0; i < len(buckets); {
		j := i + 1
		for j < len(buckets) && buckets[j].Zone == buckets[i].Zone {
			j++
		}
		byZone[buckets[i].Zone] = buckets[i:j]
		i = j
	}

	resp := Response{Zones: []Zone{}}
	for _, name := range in.Zones {
		z, ok := computeZone(name, byZone[name], in.ZoneLog[name], in.ServerLog)
		if !ok {
			continue
		}
		resp.Zones = append(resp.Zones, z)
		resp.Global.Count += z.Count
	}

	slices.SortFunc(resp.Zones, func(a, b Zone) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return strings.Compare(a.Zone, b.Zone)
	})

	if in.GlobalTotal > 0 {
		resp.Global.Points = pointBasis * float64(resp.Global.Count) / float64(in.GlobalTotal)
	}

	return resp
}

// computeZone works out one zone from its buckets in ascending TS order.
// It returns false when the server had no answers from the zone.
func computeZone(name string, buckets []Bucket, zoneLog []ZoneNetspeed, serverLog []ServerNetspeed) (Zone, bool) {
	var (
		count, total uint64

		// Sums over the buckets that have a zone log row at or before them.
		weighted, netspeedTotal float64

		zi, si = -1, -1 // last log row at or before the bucket
	)

	for _, b := range buckets {
		count += b.Count
		total += b.Total

		for zi+1 < len(zoneLog) && !zoneLog[zi+1].TS.After(b.TS) {
			zi++
		}
		for si+1 < len(serverLog) && !serverLog[si+1].TS.After(b.TS) {
			si++
		}

		if zi < 0 {
			// No zone total to divide by yet.
			continue
		}

		var server uint64
		if si >= 0 && serverLog[si].InDNS {
			server = serverLog[si].Netspeed
		}
		zone := zoneLog[zi].NetspeedActive
		if zone == 0 {
			zone = server
		}
		var share float64
		if server > 0 {
			share = float64(server) / float64(zone)
		}

		weighted += float64(b.Total) * share
		netspeedTotal += float64(b.Total)
	}

	if count == 0 {
		return Zone{}, false
	}

	z := Zone{
		Zone:   name,
		Count:  count,
		Points: pointBasis * float64(count) / float64(total),
	}
	if netspeedTotal > 0 {
		ns := pointBasis * weighted / netspeedTotal
		z.Netspeed = &ns
	}
	return z, true
}
