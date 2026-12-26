package plc

import (
	"time"

	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// TickKind is how a counted tick was attributed (engine attributeTick).
type TickKind string

const (
	// TickToday: the point's style, or the active style's own part — the
	// attribution every tick had before the PLC's part was read.
	TickToday TickKind = "today"
	// TickTarget: the PLC's part is the open changeover's target's.
	TickTarget TickKind = "target"
	// TickOffPlan: the part is one other style's, the active set proven.
	TickOffPlan TickKind = "off-plan"
	// TickHeld: the part is no style's, or several's, the active set proven.
	TickHeld TickKind = "held"
)

// TickIdentity is what a counted tick is stamped with before its snapshot row
// is written: the style it counts under, the PLC's part and how it was decided.
type TickIdentity struct {
	StyleID int64
	CATID   string
	Kind    TickKind
}

// CountedRead is one counted read of a reporting point: the point, its
// process, the count it read and the delta from the last, the anomaly
// (CalculateDelta), the identity AttributeTick gave it, and when. Write writes
// the point's own rows on the count's handle (the snapshot and the point's
// last count, with reading, the read's reading row the count wrote before it,
// as the point's newest counted reading when the read counted parts); false is
// a point re-pointed since the list, and nothing is counted.
type CountedRead struct {
	PointID   int64
	ProcessID int64
	PLCName   string
	TagName   string
	Delta     int64
	NewCount  int64
	Anomaly   string
	// CatchUp is why the read is a catch-up (catch_up.go), "" for none.
	CatchUp string
	ID      TickIdentity
	At      time.Time
	Write   func(ex counters.DBTX, reading stationlog.Ref) (bool, error)
}

// CountedLineRead is a station counter's counted read: the tags that moved
// (each its reading and its own delta), the strokes' sum and identity, and
// Write, which writes every moved tag's reading on ex, only while the row
// still reads that tag. A tag's write refused writes and counts nothing.
type CountedLineRead struct {
	CounterID int64
	ProcessID int64
	PLCName   string
	Tags      []LineTagRead
	Delta     int64
	Anomaly   string
	CatchUp   string
	ID        TickIdentity
	At        time.Time
	Write     func(ex counters.DBTX) (bool, error)
	// DeepestRunOut is the counter's as the pass listed it: the count stores a
	// deeper one.
	DeepestRunOut int64
}

// LineTagRead is one moved tag of a station counter's read.
type LineTagRead struct {
	Second bool
	Name   string
	Value  int64
	Delta  int64
}

// EventEmitter is the interface the PLC package uses to emit events.
// The engine package implements this via an adapter to avoid import cycles.
type EventEmitter interface {
	EmitCounterRead(rpID int64, plcName, tagName string, value int64)
	// AttributeTick decides a counted tick's identity for a process whose
	// reporting point is on pointStyleID. Called by the poll before the
	// snapshot INSERT; it must never wait on the CATID monitor.
	AttributeTick(processID, pointStyleID int64) TickIdentity
	// CountRead counts one counted read (CountedRead) as one transaction: the
	// point's rows (r.Write), the read's record and its strokes' effects
	// commit together or not at all. It reports whether the count committed;
	// false leaves the point's last count where it was, so the next pass
	// reads the strokes again.
	CountRead(r CountedRead) bool
	// CountLineRead counts a station counter's counted read
	// (CountedLineRead) as one transaction, as CountRead does a point's.
	CountLineRead(r CountedLineRead) bool
	EmitPLCConnected(plcName string)
	EmitPLCDisconnected(plcName string, err error)
	EmitPLCHealthAlert(plcName string, errMsg string)
	EmitPLCHealthRecover(plcName string)
	EmitCounterReadError(rpID int64, plcName, tagName, errMsg string)
	// EmitCounterSeeded says plcName/tagName's first read seeded it: its stop
	// ended with no count, and nothing a later stop keeps is the ended one's.
	EmitCounterSeeded(plcName, tagName string)
	EmitWarLinkConnected()
	EmitWarLinkDisconnected(err error)
	// EmitCurtainChanged says a curtain tag a station view reads changed its
	// reading in the cache (Manager.WatchCurtainTag).
	EmitCurtainChanged()
}
