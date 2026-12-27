package domain

import "time"

// RegistryEdge is a row in the edge_registry table — one entry per
// shingo-edge instance that has registered with core. Tracks
// hostname, version, line assignments, and heartbeat status so the
// admin UI and registry service can show which edges are up. It lives in
// domain so handlers and the node-page builder can return registered-edge
// data without importing shingo-core/store/registry, which aliases it as
// registry.Edge.
type RegistryEdge struct {
	ID int64 `json:"id"`
	// StationUID is the identity Core minted at enrollment and correlates all
	// history to, and the transport routing selector (protocol.Address.Station).
	// It stays the same when the display name changes and when the hardware is
	// replaced.
	StationUID string `json:"station_uid"`
	// DisplayName is the operator's string, e.g. "SPRINGFIELD / EDGE-2".
	// Freely editable, read by nothing but a human, and not an identifier on
	// the wire, so a rename is safe.
	DisplayName string `json:"display_name"`
	// Hostname is the last hostname to register this station, overwritten on
	// every register; BoundHostname below is the first.
	Hostname      string     `json:"hostname"`
	Version       string     `json:"version"`
	RegisteredAt  time.Time  `json:"registered_at"`
	LastHeartbeat *time.Time `json:"last_heartbeat"`
	Status        string     `json:"status"`

	// BoundHostname is the first hostname to have registered this station.
	// Hostname above is LAST-SEEN and is overwritten on every register; this
	// one is not, which is what makes a second machine visible at all.
	BoundHostname string `json:"bound_hostname"`
	// BoundInstance is the per-process id of the edge that currently holds the
	// lease; PrevInstance is the one it displaced. A single Pi never reuses an
	// instance it has been displaced from — every boot draws a fresh value and
	// a live process reuses the one it holds — so PrevInstance coming back is
	// the signature of two live machines, including the SD-card-clone case the
	// hostname check cannot see.
	BoundInstance string     `json:"bound_instance"`
	PrevInstance  string     `json:"prev_instance"`
	BoundAt       *time.Time `json:"bound_at"`
	// ClaimedAt is NULL until a human has said what this station is. An edge
	// may introduce itself and run; only a person can say WHICH station it is.
	// Never cleared — it records whether anybody ever looked, not current state.
	ClaimedAt *time.Time `json:"claimed_at"`
	// ConflictHostname / ConflictCount / ConflictAt record the most recent
	// register that conflicted with the binding. Count 0 means it has never
	// happened. A count that keeps climbing means two machines are alive and
	// taking turns; a count frozen at a small number with an old ConflictAt
	// means the station moved boxes once and nobody ran registry.Rebind.
	ConflictHostname string     `json:"conflict_hostname"`
	ConflictCount    int64      `json:"conflict_count"`
	ConflictAt       *time.Time `json:"conflict_at"`

	// Timezone is the plant display zone this edge's process is ON (IANA
	// name), reported on register and heartbeat. Empty means unconfigured —
	// the /edges table shows the blank rather than guessing, because a
	// guessed zone is exactly the wrongness this column exists to surface.
	Timezone string `json:"timezone"`

	// SchemaVersion is the applied schema_migrations version the edge's
	// register reported (see protocol.EdgeRegister.SchemaVersion). Nil means
	// no register has carried one — a pre-v137 Core or an edge predating the
	// wire field; the /edges table renders the blank as "unknown" rather
	// than 0, because 0 is a real answer (a database that predates the
	// versioned runner) and nil is the absence of the question. Written only
	// from the wire, never by a human.
	SchemaVersion *int `json:"schema_version"`

	// ClockOffsetMS is this edge's clock minus Core's, as the edge last measured
	// it (protocol.EdgeHeartbeat.ClockOffsetMS), or a later heartbeat's ts
	// showed it further ahead. Nil until a heartbeat carried a reading. The Edges
	// page flags one above the flush window (protocol.InventoryDeltaFlushWindow),
	// the bound the deleted delta applier's lift time rule read.
	ClockOffsetMS *int64 `json:"clock_offset_ms"`

	// LogEra and LogHead are the era and head of the station's log as its last
	// heartbeat named them (protocol.LogHead); LogCoreEra and LogApplied are
	// Core's era and applied row as that ack answered (protocol.LogAnswer),
	// or, while Core holds the station's era open below its own, that era and
	// the row Core applied there (registry.LogBeat). All nil when its last
	// heartbeat named no log, or none came: a station on the old stream, or a
	// log Edge's while it starts (helpers.OldStreamSQL tells the two apart).
	// The Edges page shows them.
	LogEra     *int64 `json:"log_era"`
	LogHead    *int64 `json:"log_head"`
	LogCoreEra *int64 `json:"log_core_era"`
	LogApplied *int64 `json:"log_applied"`
	// LogStoodAcks is how many acks running the station's oldest unapplied row
	// has stood (registry.UpdateHeartbeat); 0 with nothing unapplied, and on
	// the old stream. The Core Health strip names a station at 3.
	LogStoodAcks int `json:"log_stood_acks"`
}

// LogPageFault is why Core cannot apply the next page of a station's log, and
// since when this Core has not (store.DB.ApplyLogPage).
type LogPageFault struct {
	Since  time.Time
	Reason string
}
