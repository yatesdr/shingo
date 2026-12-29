package store

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"shingo/protocol"
)

// Migration 72: the cutover. Below its cutover row an upgraded Edge's
// strokes reached Core as bin deltas; above it Core counts them from the log.
// In one transaction, before the outbox drainer starts (store.Open), it writes
// the cutover row carrying each cart's bin scope of its latest generation at
// its next seq and net (v72Carried), for Core to add what it had not applied;
// marks every unsent bin delta sent, the carry holding its strokes; and drops
// every open CATID hold with one hold_dropped row per seat and part
// (v72DropHolds). An Edge with no bin scope sent no bin delta and writes no
// cutover row, like a database born at the head: Core counts either from its
// log's start. A second run writes no second cutover row.
// PIN: TestV72_TheCutoverCarriesEveryBinScopeAndDropsTheHolds
// PIN: TestV72_ABornEdgeWritesNoCutoverRow

// v72By and v72Reason are the actor and reason of the hold_dropped rows v72
// writes and its down step reopens by: not protocol.HoldDropCutover, which
// names a style flip's drop.
const (
	v72By     = "edge:upgrade"
	v72Reason = "upgrade"
)

// v72Carry is one carried bin scope in the cutover row's body, as Core's
// cutover apply reads it.
type v72Carry struct {
	Bin   int64 `json:"bin"`
	Epoch int64 `json:"epoch"`
	Seq   int64 `json:"seq"`
	Net   int64 `json:"net"`
}

// v72Drop is a hold_dropped row's body: the seat, the part and its parts, as
// stationlog.Change encodes them.
type v72Drop struct {
	Seat   int64  `json:"seat"`
	Part   string `json:"part,omitempty"`
	Parts  int64  `json:"parts,omitempty"`
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"`
}

// v72AppendSQL appends one row to the newest live era at the id after its
// highest, as stationlog.Append does; frozen here as of v72.
const v72AppendSQL = `INSERT INTO station_log (era, id, kind, body)
	SELECT h.era, COALESCE((SELECT MAX(id) FROM station_log WHERE era = h.era), 0) + 1, ?, ?
	  FROM (SELECT COALESCE(MAX(era), 1) AS era FROM station_log WHERE era > 0) h`

func v72Append(tx *sql.Tx, kind string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode the %s row: %w", kind, err)
	}
	if _, err := tx.Exec(v72AppendSQL, kind, string(b)); err != nil {
		return fmt.Errorf("append the %s row: %w", kind, err)
	}
	return nil
}

func v72Up(tx *sql.Tx) error {
	var cut bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM station_log WHERE era > 0 AND kind = 'cutover')`).Scan(&cut); err != nil {
		return fmt.Errorf("read the log's cutover row: %w", err)
	}
	carried, err := v72Carried(tx)
	if err != nil {
		return err
	}
	if !cut && len(carried) > 0 {
		if err := v72Append(tx, "cutover", struct {
			Carried []v72Carry `json:"carried"`
		}{carried}); err != nil {
			return err
		}
	}
	// The subject's wire string, as the old stream wrote it: protocol no
	// longer declares it.
	if _, err := tx.Exec(`UPDATE outbox SET sent_at = datetime('now') WHERE sent_at IS NULL AND msg_type = ?`,
		"inventory.bin_uop_delta"); err != nil {
		return fmt.Errorf("mark the unsent bin deltas sent: %w", err)
	}
	return v72DropHolds(tx)
}

// v72Carried is each cart's bin scope of its latest generation, by cart:
// next_seq is the last seq allocated and net every stroke flushed.
func v72Carried(tx *sql.Tx) ([]v72Carry, error) {
	rows, err := tx.Query(`SELECT CAST(s.scope_key AS INTEGER), s.epoch, s.next_seq, s.net FROM inventory_delta_seq s
		WHERE s.scope_kind = ? AND s.epoch = (SELECT MAX(o.epoch) FROM inventory_delta_seq o
		                                       WHERE o.scope_kind = s.scope_kind AND o.scope_key = s.scope_key)
		ORDER BY CAST(s.scope_key AS INTEGER)`, protocol.InvDeltaScopeBin)
	if err != nil {
		return nil, fmt.Errorf("read the bin scopes to carry: %w", err)
	}
	defer rows.Close()
	carried := []v72Carry{}
	for rows.Next() {
		var c v72Carry
		if err := rows.Scan(&c.Bin, &c.Epoch, &c.Seq, &c.Net); err != nil {
			return nil, fmt.Errorf("read a bin scope to carry: %w", err)
		}
		carried = append(carried, c)
	}
	return carried, rows.Err()
}

// v72DropHolds resolves every open CATID hold as dropped by the upgrade and
// writes one hold_dropped row per seat and part, holding the parts held there.
func v72DropHolds(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT process_node_id, payload_code, SUM(qty) FROM catid_holds
		WHERE resolved_at IS NULL GROUP BY process_node_id, payload_code ORDER BY process_node_id, payload_code`)
	if err != nil {
		return fmt.Errorf("read the open CATID holds: %w", err)
	}
	var drops []v72Drop
	for rows.Next() {
		d := v72Drop{Reason: v72Reason, By: v72By}
		if err := rows.Scan(&d.Seat, &d.Part, &d.Parts); err != nil {
			rows.Close()
			return fmt.Errorf("read an open CATID hold: %w", err)
		}
		drops = append(drops, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the open CATID holds: %w", err)
	}
	for _, d := range drops {
		if err := v72Append(tx, "hold_dropped", d); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE catid_holds SET resolved_at = datetime('now'), resolution = 'dropped', resolved_by = ?
		WHERE resolved_at IS NULL`, v72By); err != nil {
		return fmt.Errorf("drop the open CATID holds: %w", err)
	}
	return nil
}

// v72Down reopens the holds v72 dropped. The log's rows stay (an id is never
// reused; Core may hold them) and so do the outbox's marks (the cutover row
// carried those deltas): an Edge rolled back below the flip is recounted by
// hand.
// PIN: TestV72_TheDownStepReopensTheHoldsItDropped
func v72Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE catid_holds SET resolved_at = NULL, resolution = '', resolved_by = ''
		WHERE resolution = 'dropped' AND resolved_by = ?`, v72By); err != nil {
		return fmt.Errorf("reopen the CATID holds v72 dropped: %w", err)
	}
	return nil
}
