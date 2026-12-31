// Package demands holds Core's demand registry (demand_registry): the derived
// map from a payload code to the manual_swap nodes that accept it, and the
// per-(loader, payload) replenishment threshold hung off it. The `demands`
// table it is named for is gone; the registry is the demand model that
// stayed. The store package keeps one-line delegates on *store.DB
// (store/demand_registry.go).
package demands

import (
	"database/sql"
	"log"
	"strings"
	"time"

	"shingo/protocol"
)

// RegistryEntry maps a payload code to a manual_swap node that accepts it,
// derived by Core from the bin_loaders aggregate
// (store.BuildDemandRegistryFromAggregate).
//
// ReplenishUOPThreshold is the per-(loader, payload) level below which Core's
// threshold monitor orders for the loader itself. Zero is the opt-out: Core
// does not monitor the pair, and what feeds the loader is its replenishment
// mode's (docs/uop-threshold-replenishment.md, "Opt-out / opt-in semantics").
type RegistryEntry struct {
	ID           int64  `json:"id"`
	StationUID   string `json:"station_uid"`
	CoreNodeName string `json:"core_node_name"`
	// LoaderID is the owning loader's id, set from the aggregate at re-derive
	// time; 0 (NULL) for a row with no loader. The threshold monitor orders for
	// the loader it names (LoadReplenishConfig, dispatch.ReplenishLoader).
	LoaderID              int64              `json:"loader_id,omitempty"`
	Role                  protocol.ClaimRole `json:"role"` // "produce" or "consume"
	PayloadCode           string             `json:"payload_code"`
	OutboundDest          string             `json:"outbound_dest"`
	ReplenishUOPThreshold int                `json:"replenish_uop_threshold"`
	UpdatedAt             time.Time          `json:"updated_at"`
	// InboundSource is the owning loader's inbound source (where its empties
	// come from). Filled by ListThresholds only; blank elsewhere and for a
	// legacy row with no loader.
	InboundSource string `json:"-"`
}

// registrySelectCols is the column list for demand_registry reads, in the
// order scanRegistryEntry and ListThresholds scan it: a column added here
// is added to both scans.
const registrySelectCols = `id, station_uid, core_node_name, role, payload_code, outbound_dest, replenish_uop_threshold, loader_id, updated_at`

func scanRegistryEntry(row interface{ Scan(...any) error }) (RegistryEntry, error) {
	var e RegistryEntry
	var loaderID sql.NullInt64
	err := row.Scan(&e.ID, &e.StationUID, &e.CoreNodeName, &e.Role, &e.PayloadCode, &e.OutboundDest, &e.ReplenishUOPThreshold, &loaderID, &e.UpdatedAt)
	if loaderID.Valid {
		e.LoaderID = loaderID.Int64
	}
	return e, err
}

// RegistryChange describes one (loader, payload) row whose
// replenish_uop_threshold moved in a sync. ThresholdMonitor.OnThresholdChanges
// reads it to clear the place's debounce and warm-up, close its open episode
// and evaluate it at once.
type RegistryChange struct {
	StationID    string
	CoreNodeName string
	PayloadCode  string
	OldThreshold int
	NewThreshold int
}

// SyncRegistry replaces all demand_registry entries for a station atomically.
// It returns the (loader, payload) rows whose threshold changed, a new row
// counting from 0 and a vanished one going to 0; empty when none moved. It
// never refuses: an empty entries slice empties the station. The loader derive
// goes through SyncDerivedRegistry, which can.
func SyncRegistry(db *sql.DB, stationID string, entries []RegistryEntry) ([]RegistryChange, error) {
	out, err := SyncDerivedRegistry(db, stationID, entries, false)
	return out.Changes, err
}

// SyncOutcome is what SyncDerivedRegistry did to one station.
type SyncOutcome struct {
	Changes   []RegistryChange
	PriorRows int  // rows the station held before this sync
	Refused   bool // an unresolved empty derivation; nothing was written
}

// SyncDerivedRegistry is SyncRegistry for a derivation that knows whether it
// resolved all of its inputs. inputsUnresolved says it skipped something it
// could not resolve (a home whose node is gone, a shared_window loader with
// no resolvable window). When it also produced NO entries and the station
// holds any rows, thresholded or not, the sync is refused: the rows stay and
// no change is reported, because an empty result the derivation cannot vouch
// for is no evidence the station has no demand. The check reads the rows this
// transaction already snapshots, so it costs no statement and no other
// writer's commit lands between it and the DELETE.
// PIN: TestDeriveDemandRegistry_RefusesOnlyTheUnresolvedEmpty
func SyncDerivedRegistry(db *sql.DB, stationID string, entries []RegistryEntry, inputsUnresolved bool) (SyncOutcome, error) {
	tx, err := db.Begin()
	if err != nil {
		return SyncOutcome{}, err
	}
	defer tx.Rollback()

	prior, priorRows, err := snapshotThresholds(tx, stationID)
	if err != nil {
		return SyncOutcome{}, err
	}
	if inputsUnresolved && len(entries) == 0 && priorRows > 0 {
		return SyncOutcome{PriorRows: priorRows, Refused: true}, nil
	}

	if _, err := tx.Exec(`DELETE FROM demand_registry WHERE station_uid = $1`, stationID); err != nil {
		return SyncOutcome{}, err
	}

	var changes []RegistryChange
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		// Trim CoreNodeName and warn when that changes it: a node name with
		// whitespace is non-canonical data from whatever wrote the entries.
		coreNodeName := strings.TrimSpace(e.CoreNodeName)
		if coreNodeName != e.CoreNodeName {
			log.Printf("WARNING demand sync: Edge sent CoreNodeName with whitespace: %q (station=%q)", e.CoreNodeName, stationID)
			e.CoreNodeName = coreNodeName
		}
		var lid any
		if e.LoaderID > 0 {
			lid = e.LoaderID // NULL for a row with no loader
		}
		if _, err := tx.Exec(`INSERT INTO demand_registry (station_uid, core_node_name, role, payload_code, outbound_dest, replenish_uop_threshold, loader_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			stationID, e.CoreNodeName, e.Role, e.PayloadCode, e.OutboundDest, e.ReplenishUOPThreshold, lid); err != nil {
			return SyncOutcome{}, err
		}
		key := priorKey(e.CoreNodeName, e.PayloadCode)
		seen[key] = true
		old := prior[key]
		if old != e.ReplenishUOPThreshold {
			changes = append(changes, RegistryChange{
				StationID:    stationID,
				CoreNodeName: e.CoreNodeName,
				PayloadCode:  e.PayloadCode,
				OldThreshold: old,
				NewThreshold: e.ReplenishUOPThreshold,
			})
		}
	}
	changes = append(changes, vanishedThresholds(stationID, prior, seen)...)

	if err := tx.Commit(); err != nil {
		return SyncOutcome{}, err
	}
	return SyncOutcome{Changes: changes, PriorRows: priorRows}, nil
}

// priorKey is the (core_node_name, payload_code) composite a loader binding is
// identified by.
func priorKey(node, payload string) string { return node + "\x00" + payload }

// snapshotThresholds reads a station's existing thresholds for change
// detection, keyed by priorKey, and counts its rows.
func snapshotThresholds(tx *sql.Tx, stationID string) (map[string]int, int, error) {
	rows, err := tx.Query(`SELECT core_node_name, payload_code, replenish_uop_threshold FROM demand_registry WHERE station_uid = $1`, stationID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	prior := make(map[string]int)
	n := 0
	for rows.Next() {
		var node, payload string
		var thr int
		if err := rows.Scan(&node, &payload, &thr); err != nil {
			return nil, 0, err
		}
		prior[priorKey(node, payload)] = thr
		n++
	}
	return prior, n, rows.Err()
}

// vanishedThresholds reports the deleted rows whose old threshold was non-zero,
// so the monitor clears their timers and closes their episodes, and a later
// re-create at any threshold engages cleanly.
func vanishedThresholds(stationID string, prior map[string]int, seen map[string]bool) []RegistryChange {
	var changes []RegistryChange
	for k, old := range prior {
		if seen[k] || old == 0 {
			continue
		}
		before, after, ok := strings.Cut(k, "\x00")
		if !ok {
			continue
		}
		changes = append(changes, RegistryChange{
			StationID:    stationID,
			CoreNodeName: before,
			PayloadCode:  after,
			OldThreshold: old,
			NewThreshold: 0,
		})
	}
	return changes
}

// LookupThresholdsByPayload returns every demand_registry binding for the
// given payload with a non-zero replenish_uop_threshold: the (loader, payload)
// pairs Core's threshold monitor answers for. A pair at 0 has opted out and is
// left out.
func LookupThresholdsByPayload(db *sql.DB, payloadCode string) ([]RegistryEntry, error) {
	rows, err := db.Query(`SELECT `+registrySelectCols+`
		FROM demand_registry
		WHERE payload_code = $1 AND replenish_uop_threshold > 0`, payloadCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []RegistryEntry
	for rows.Next() {
		e, err := scanRegistryEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ListThresholds returns every demand_registry binding with a non-zero
// replenish_uop_threshold across all payloads, for the threshold monitor's
// sweeps and the sourceability monitor's loader samples. Each entry carries its
// loader's inbound source (InboundSource), joined on the loader's primary key
// in the same statement: the forecaster plans a loader place's refill from it.
func ListThresholds(db *sql.DB) ([]RegistryEntry, error) {
	rows, err := db.Query(`SELECT ` + prefixed("r", registrySelectCols) + `, COALESCE(l.inbound_source, '')
		FROM demand_registry r
		LEFT JOIN bin_loaders l ON l.id = r.loader_id
		WHERE r.replenish_uop_threshold > 0
		ORDER BY r.station_uid, r.core_node_name, r.payload_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []RegistryEntry
	for rows.Next() {
		var e RegistryEntry
		var loaderID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.StationUID, &e.CoreNodeName, &e.Role, &e.PayloadCode, &e.OutboundDest,
			&e.ReplenishUOPThreshold, &loaderID, &e.UpdatedAt, &e.InboundSource); err != nil {
			return nil, err
		}
		if loaderID.Valid {
			e.LoaderID = loaderID.Int64
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// prefixed qualifies a comma-separated column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// ListRegistry returns every demand_registry entry.
func ListRegistry(db *sql.DB) ([]RegistryEntry, error) {
	rows, err := db.Query(`SELECT ` + registrySelectCols + `
		FROM demand_registry ORDER BY station_uid, core_node_name, payload_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []RegistryEntry
	for rows.Next() {
		e, err := scanRegistryEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
