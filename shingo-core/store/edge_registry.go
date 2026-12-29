package store

// Delegate file: edge-registry CRUD lives in store/registry/.
// This file preserves the *store.DB method surface so external callers
// don't need to change.

import (
	"database/sql"
	"time"

	"shingocore/store/bins"
	"shingocore/store/registry"
)

// EnrollEdge mints a station: a Core-owned uid plus an operator-owned display
// name. INSERT-only — see registry.Enroll for why minting and updating are
// separate functions rather than one upsert.
func (db *DB) EnrollEdge(uid, displayName string) (*registry.Edge, error) {
	return registry.Enroll(db.DB, uid, displayName)
}

// RegisterEdge records that an enrolled station is up and reports a binding
// conflict (nil when there is none). UPDATE-only: an unknown uid returns
// registry.ErrUnknownStation and writes nothing.
//
// The conflict is returned rather than swallowed so the caller can put it
// somewhere the operator will see; it is already logged by registry.Register,
// so a caller that has nothing better to do with it may ignore it.
func (db *DB) RegisterEdge(uid, hostname, instance, version, timezone string, schemaVersion sql.NullInt64) (*registry.Conflict, error) {
	return registry.Register(db.DB, uid, hostname, instance, version, timezone, schemaVersion)
}

// RebindEdgeHostname moves a station's binding to a new machine and clears its
// conflict record. Reports whether the station existed.
func (db *DB) RebindEdgeHostname(uid, hostname string) (bool, error) {
	return registry.Rebind(db.DB, uid, hostname)
}

// RenameEdge sets the operator-facing display name. Safe by construction: it
// is not an identifier anywhere.
func (db *DB) RenameEdge(uid, displayName string) (bool, error) {
	return registry.SetDisplayName(db.DB, uid, displayName)
}

// UpdateHeartbeat marks an enrolled station alive. found=false means no
// enrolled station carries the uid, which is the signal to ask it to register.
// The timezone is the zone the edge process reports being on — written from
// the wire on every heartbeat so the /edges table tracks a restart even when
// no register follows it. clockOffsetMS is the edge's clock minus Core's as
// the heartbeat implied it (nil leaves the last reading). placedSeqHigh is the
// highest placement stamp the heartbeat named (0 for none), kept if above the
// row's. displayName is the row's display_name, read back by the same
// statement for the ack. lb is the station's log and Core's answer to it, nil
// for the old stream.
func (db *DB) UpdateHeartbeat(uid, timezone string, clockOffsetMS *int64, placedSeqHigh int64,
	lb *LogBeat) (displayName string, found bool, err error) {
	return registry.UpdateHeartbeat(db.DB, uid, timezone, clockOffsetMS, placedSeqHigh, lb)
}

// CatchUpPlacementSeqToStations moves the placement sequence up to the highest
// stamp any station's heartbeat has named (edge_registry.placed_seq_high),
// when the sequence is behind it: the boot's step, before its first move,
// beside the heartbeat's own catch-up (bins.CatchUpPlacementSeq). high is that
// stamp (0 for none); from and moved are as bins.CatchUpPlacementSeq's. Two
// statements.
// PIN: TestPlacementSeq_ABootMovesItAboveEveryStationsToldStamp
func (db *DB) CatchUpPlacementSeqToStations() (high, from int64, moved bool, err error) {
	if high, err = registry.HighestPlacedSeq(db.DB); err != nil || high == 0 {
		return high, 0, false, err
	}
	from, moved, err = bins.CatchUpPlacementSeq(db.DB, high)
	return high, from, moved, err
}

func (db *DB) ListEdges() ([]registry.Edge, error) { return registry.List(db.DB) }

// GetEdgeByUID is the read the hardware-replacement procedure runs: the new Pi
// needs the EXISTING uid, and Core is the only thing that still holds it.
func (db *DB) GetEdgeByUID(uid string) (*registry.Edge, error) {
	return registry.GetByUID(db.DB, uid)
}

func (db *DB) MarkStaleEdges(threshold time.Duration) ([]string, error) {
	return registry.MarkStale(db.DB, threshold)
}

// IntroduceEdge records an edge that arrived with a uid Core has never seen.
// The row is created UNCLAIMED — see registry.Introduce.
func (db *DB) IntroduceEdge(uid, hostname, version string) (*registry.Edge, error) {
	return registry.Introduce(db.DB, uid, hostname, version)
}

// ClaimEdge records a human's answer to "what is this station?".
func (db *DB) ClaimEdge(uid, displayName string) (bool, error) {
	return registry.Claim(db.DB, uid, displayName)
}

// LogBeat is a station's log on its heartbeat and Core's answer to it.
type LogBeat = registry.LogBeat
