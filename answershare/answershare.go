// Package answershare computes a server's share of DNS answers per
// answering zone, and the share its netspeed history leads us to expect.
package answershare

import "time"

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
