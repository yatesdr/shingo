package store

// containment.go — the quality-containment state (v100): the per-payload
// containment flag and the per-bin hold marker, plus the reads dispatch and
// the UIs consume.
//
// OWNERSHIP MAP, because this state is read from three places:
//
//	payload_containment.active  — dispatch's divert reads it at resolution
//	                              time (placeForContainment); the Core
//	                              payloads screen writes it (a quality alert
//	                              on a part turns it on; clearing turns it
//	                              off, which RELEASES NOTHING — held bins are
//	                              individually verified).
//	bins.quality_hold           — the station's "Send to Quality Hold" sets
//	                              it, and "Verify Good" clears it, in the
//	                              birth transaction of the order that takes
//	                              the bin away (HoldMark, MarkHoldTx), and
//	                              a release that ends before its lift puts
//	                              it back (holdAgainTx); the
//	                              containment screen's unhold, and an Edge
//	                              that predates that, write it through the
//	                              Core API's hold door. The source finder
//	                              refuses held bins so a held bin cannot be
//	                              quietly sourced back into the ordinary
//	                              flow while it waits.
//
// Every write stamps who and when. Containment nobody can attribute is
// containment nobody can defend — these are not optional columns.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"shingo/protocol"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/internal/nodetree"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// PayloadContainmentRow is one payload's containment state as the UI reads it.
// Domain-owned so the www handlers can name it without importing store; store
// callers compile unchanged through the alias (the demand_origins.go pattern).
type PayloadContainmentRow = domain.PayloadContainmentRow

// SetPayloadContainment activates or deactivates containment for one payload,
// upserting the row and stamping the audit columns for THIS transition only —
// activating clears the deactivation pair and vice versa, so the row always
// names the most recent action on each side of its history.
func (db *DB) SetPayloadContainment(payloadCode, reason, by string, active bool) error {
	if payloadCode == "" {
		return fmt.Errorf("payload code is required")
	}
	now := time.Now().UTC()
	if active {
		_, err := db.DB.Exec(`INSERT INTO payload_containment
			(payload_code, active, reason, activated_by, activated_at, deactivated_by, deactivated_at, updated_at)
			VALUES ($1, TRUE, $2, $3, $4, '', NULL, $4)
			ON CONFLICT (payload_code) DO UPDATE SET
				active = TRUE, reason = $2, activated_by = $3, activated_at = $4,
				deactivated_by = '', deactivated_at = NULL, updated_at = $4`,
			payloadCode, reason, by, now)
		return err
	}
	_, err := db.DB.Exec(`INSERT INTO payload_containment
		(payload_code, active, reason, activated_by, activated_at, deactivated_by, deactivated_at, updated_at)
		VALUES ($1, FALSE, $2, '', NULL, $3, $4, $4)
		ON CONFLICT (payload_code) DO UPDATE SET
			active = FALSE, reason = $2, deactivated_by = $3, deactivated_at = $4, updated_at = $4`,
		payloadCode, reason, by, now)
	return err
}

// PayloadContainmentActive reports whether containment is ACTIVE for a payload.
// The dispatch divert reads this on the hot path; an unknown payload reads as
// not-contained, which is the standing default.
func (db *DB) PayloadContainmentActive(payloadCode string) (bool, error) {
	if payloadCode == "" {
		return false, nil
	}
	var active bool
	err := db.DB.QueryRow(
		`SELECT active FROM payload_containment WHERE payload_code = $1`, payloadCode,
	).Scan(&active)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return active, nil
}

// ListPayloadContainment returns every containment row, active first, then by
// most recently touched. The payloads screen's containment section and the
// containment admin page both read this.
func (db *DB) ListPayloadContainment() ([]PayloadContainmentRow, error) {
	rows, err := db.DB.Query(`SELECT payload_code, active, reason, activated_by, activated_at,
		deactivated_by, deactivated_at FROM payload_containment
		ORDER BY active DESC, updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayloadContainmentRow
	for rows.Next() {
		var r PayloadContainmentRow
		var activatedAt, deactivatedAt sql.NullTime
		if err := rows.Scan(&r.PayloadCode, &r.Active, &r.Reason, &r.ActivatedBy, &activatedAt,
			&r.DeactivatedBy, &deactivatedAt); err != nil {
			return nil, err
		}
		if activatedAt.Valid {
			t := activatedAt.Time
			r.ActivatedAt = &t
		}
		if deactivatedAt.Valid {
			t := deactivatedAt.Time
			r.DeactivatedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// markHoldSQL is the hold marker's write on its own: bin $1 held ($2) by $3, or
// not held, by nobody.
const markHoldSQL = `UPDATE bins SET quality_hold = $2, hold_by = CASE WHEN $2 THEN $3 ELSE '' END,
			hold_at = CASE WHEN $2 THEN NOW() END, updated_at = NOW()
			WHERE id = $1`

// HoldMark is what an order's birth writes on a bin's hold marker: Bin held,
// attributed to By, or released (Release), while it stands on At (a node, plain
// or PARENT.CHILD) and is what the person saw: Epoch the load it held and, on a
// release, HoldAt when the hold on it was put on, nil for none. Epoch 0 is an
// older station's, which says neither.
type HoldMark struct {
	Bin     int64
	At      string
	By      string
	Release bool
	Epoch   int64
	HoldAt  *time.Time
}

// MarkHoldTx writes m inside the caller's transaction: the order that takes the
// bin to containment or out of it is born with its hold or not at all. A hold
// needs its By, as SetBinQualityHold's does. A release leaves on the row who
// held the bin and since when, for holdAgainTx, until a robot lifts it
// (helpers.ReleasedHoldEndsSQL). A bin that does not stand on m.At is
// reservations.ErrNotTheNamedBin, one that is not what m saw is ErrLoadChanged
// or ErrHoldChanged, and nothing is written.
// PIN: TestQualityHold_TheMarkIsWrittenWhereTheBinStands, TestLateButtons_CoreRefusesWhatChangedSinceThePress
func MarkHoldTx(tx *sql.Tx, m HoldMark) error {
	if !m.Release && m.By == "" {
		return fmt.Errorf("quality hold requires an attribution (station)")
	}
	res, err := tx.Exec(`UPDATE bins SET quality_hold = $2, hold_by = CASE WHEN $2 THEN $3 ELSE hold_by END,
		hold_at = CASE WHEN $2 THEN NOW() ELSE hold_at END, updated_at = NOW()
		WHERE id = $1 AND `+binAtSQL("$4::text")+` AND ($5 = 0 OR (delta_epoch = $5
			AND ($2 OR NOT quality_hold OR hold_at IS NOT DISTINCT FROM $6::timestamptz)))`,
		m.Bin, !m.Release, m.By, m.At, m.Epoch, m.HoldAt)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var at, load bool
	switch err := tx.QueryRow(`SELECT `+binAtSQL("$3::text")+`, delta_epoch = $2 FROM bins WHERE id = $1`,
		m.Bin, m.Epoch, m.At).Scan(&at, &load); {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && !at):
		return reservations.ErrNotTheNamedBin
	case err != nil:
		return err
	case !load:
		return ErrLoadChanged
	}
	return ErrHoldChanged
}

// binAtSQL reports, in a statement on bins, whether the bin stands on the node
// arg names, plain or PARENT.CHILD.
func binAtSQL(arg string) string {
	return `EXISTS (SELECT 1 FROM nodes n WHERE n.id = bins.node_id AND ` + helpers.AtDotNameSQL("n", arg) + `)`
}

// releasedBinSQL is, in a statement on orders, the bin the order names while a
// release has that bin off quality hold and no robot has lifted it since
// (MarkHoldTx), 0 for none.
const releasedBinSQL = `COALESCE((SELECT b.id FROM bins b
	WHERE b.id = orders.named_bin_id AND NOT b.quality_hold AND b.hold_by <> ''), 0)`

// holdAgainTx puts bin binID, which order orderID named and ended without
// lifting, back on the quality hold a release took off it, by whom and since
// when it was held. A live order that names the bin leaves it off: that one
// carries the release on, and its own end decides. It reports whether the hold
// came back.
// PIN: TestQualityHold_AReleaseThatEndsBeforeItsLiftIsHeldAgain
func holdAgainTx(tx *sql.Tx, binID, orderID int64) (bool, error) {
	res, err := tx.Exec(`UPDATE bins SET quality_hold = TRUE, updated_at = NOW()
		WHERE id = $1 AND NOT quality_hold AND hold_by <> ''
		  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.named_bin_id = $1 AND o.id <> $2
			AND o.status IN (`+protocol.NonTerminalStatusSQLList()+`))`, binID, orderID)
	if err != nil {
		return false, fmt.Errorf("put bin %d back on quality hold: %w", binID, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetBinQualityHold sets or clears a bin's hold marker. `by` is station-level
// attribution (the same convention every operator action keeps). Clearing
// wipes the attribution with it, so no order's end puts the hold back
// (holdAgainTx).
//
// An id no bin has wraps sql.ErrNoRows: the UPDATE matched nothing, so nothing
// was held or cleared, and a caller must not report that as done. Read off the
// write's own row count, so the check costs no statement. then is markHold's.
func (db *DB) SetBinQualityHold(binID int64, hold bool, by string, then ...func(*sql.Tx) error) error {
	if hold && by == "" {
		return fmt.Errorf("quality hold requires an attribution (station)")
	}
	return db.markHold(func(tx *sql.Tx) error {
		res, err := tx.Exec(markHoldSQL, binID, hold, by)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return fmt.Errorf("bin %d: %w", binID, sql.ErrNoRows)
	}, then)
}

// markHold runs a hold marker's write, and then each of then, what its caller
// commits with it, in one transaction: an error undoes all of it.
// PIN: TestActs_BehindAnother (www)
func (db *DB) markHold(write func(*sql.Tx) error, then []func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := write(tx); err != nil {
		return err
	}
	for _, step := range then {
		if err := step(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrHoldChanged is the answer to a press on a bin that has been put on hold
// again since the person saw it, or, from ClearSeenHold, that holds another load.
var ErrHoldChanged = errors.New("the bin's hold is not the one that was seen")

// ErrLoadChanged is MarkHoldTx's answer for a bin that was loaded or cleared
// since the person saw it.
var ErrLoadChanged = errors.New("the bin holds another load than the one that was seen")

// ClearSeenHold takes off the hold put on bin binID at holdAt while the bin
// still holds the load epoch, the hold and the load a person's screen showed.
// Held again, loaded or cleared since, the bin keeps its hold (ErrHoldChanged).
// A release's end does not put it back (holdAgainTx).
// One that is not held any more is left as it is, with no error; an id no bin
// has wraps sql.ErrNoRows, as from SetBinQualityHold. then is markHold's.
// PIN: TestQualityHoldDoor_ACopyThatLandsAnHourLate
func (db *DB) ClearSeenHold(binID, epoch int64, holdAt time.Time, then ...func(*sql.Tx) error) error {
	return db.markHold(func(tx *sql.Tx) error {
		res, err := tx.Exec(markHoldSQL+` AND delta_epoch = $4 AND hold_at = $5`, binID, false, "", epoch, holdAt)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		var held bool
		if err := tx.QueryRow(`SELECT quality_hold FROM bins WHERE id = $1`, binID).Scan(&held); err != nil {
			return fmt.Errorf("bin %d: %w", binID, err)
		}
		if held {
			return ErrHoldChanged
		}
		return nil
	}, then)
}

// HoldBinForCarrierRule sets the hold marker on a full that is going into
// storage on a carrier its part may not ride.
// by names the rule it broke, mechanism first, as the divert's stamp does
// ("containment-divert"); the store path writes no audit row for it to go in.
//
// Guarded like StampContainmentArrival: an existing hold, an operator's or a
// mechanism's, is never overwritten, and a bin held twice is held once. It
// reports whether this call set it.
func (db *DB) HoldBinForCarrierRule(binID int64, by string) (bool, error) {
	res, err := db.DB.Exec(`UPDATE bins
		SET quality_hold = TRUE, hold_by = $2, hold_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND NOT COALESCE(quality_hold, false)`, binID, by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// BinQualityHold reports a bin's hold marker (false for an unknown bin).
func (db *DB) BinQualityHold(binID int64) (bool, string, error) {
	var hold bool
	var by string
	err := db.DB.QueryRow(`SELECT quality_hold, hold_by FROM bins WHERE id = $1`, binID).Scan(&hold, &by)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return hold, by, nil
}

// ListHeldBins returns every bin carrying the hold marker, whoever set it and
// wherever the bin is, oldest hold first: the containment screen's held list.
func (db *DB) ListHeldBins() ([]HeldBinRow, error) {
	rows, err := db.DB.Query(`SELECT b.id, b.label, b.payload_code,
		COALESCE(n.name, ''), b.hold_by, b.hold_at, b.delta_epoch
		FROM bins b LEFT JOIN nodes n ON n.id = b.node_id
		WHERE b.quality_hold = TRUE ORDER BY b.hold_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HeldBinRow
	for rows.Next() {
		var r HeldBinRow
		var holdAt sql.NullTime
		if err := rows.Scan(&r.BinID, &r.Label, &r.PayloadCode, &r.NodeName, &r.HoldBy, &holdAt, &r.Epoch); err != nil {
			return nil, err
		}
		if holdAt.Valid {
			t := holdAt.Time
			r.HoldAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HeldBinRow is one held bin as the containment screens read it. Domain-owned;
// see PayloadContainmentRow.
type HeldBinRow = domain.HeldBinRow

// containmentDestinationsSQL reads every containment destination the claim
// mirror names, with what stands there, in one statement — so the snapshot
// costs the same whatever the number of destinations.
//
// A name resolves as GetByDotName resolves it; a group destination's members
// are its direct non-synthetic, non-group children, named "<group>.<child>"; a
// destination with none is its own single member; each member shows its newest
// non-retired bin, if any. An unresolved name is a member with no node or bin.
const containmentDestinationsSQL = `
WITH dests AS (
	SELECT DISTINCT containment_destination AS dest FROM style_claims
	WHERE containment_destination <> ''
), resolved AS (
	SELECT d.dest, n.id, n.name, COALESCE(nt.code, '') AS type_code
	FROM dests d
	LEFT JOIN LATERAL (
		SELECT x.id, x.name, x.node_type_id FROM nodes x
		WHERE CASE WHEN strpos(d.dest, '.') = 0 THEN x.name = d.dest
			ELSE x.name = substr(d.dest, strpos(d.dest, '.') + 1)
				AND x.parent_id IN (SELECT p.id FROM nodes p WHERE p.name = split_part(d.dest, '.', 1))
			END
		ORDER BY x.id LIMIT 1
	) n ON TRUE
	LEFT JOIN node_types nt ON nt.id = n.node_type_id
), children AS (
	SELECT r.dest, c.id, r.name || '.' || c.name AS member
	FROM resolved r
	JOIN nodes c ON c.parent_id = r.id
	LEFT JOIN node_types ct ON ct.id = c.node_type_id
	WHERE r.type_code = 'NGRP' AND NOT c.is_synthetic AND COALESCE(ct.code, '') <> 'NGRP'
		AND r.name || '.' || c.name <> r.dest
), members AS (
	SELECT dest, id, member, TRUE AS is_child FROM children
	UNION ALL
	SELECT r.dest, r.id, r.dest, FALSE FROM resolved r
	WHERE NOT EXISTS (SELECT 1 FROM children ch WHERE ch.dest = r.dest)
)
SELECT m.dest, m.member, m.is_child, b.id, COALESCE(b.label, ''), COALESCE(b.payload_code, ''),
	COALESCE(b.uop_remaining, 0), COALESCE(b.delta_epoch, 0), b.hold_at
FROM members m
LEFT JOIN LATERAL (
	SELECT id, label, payload_code, uop_remaining, delta_epoch,
		CASE WHEN quality_hold THEN hold_at END AS hold_at FROM bins
	WHERE node_id = m.id AND status <> 'retired'
	ORDER BY id DESC LIMIT 1
) b ON TRUE
ORDER BY m.dest, m.member`

// ListContainmentDestinations returns every containment destination the claim
// mirror names, ordered by name, each with its group children and the occupied
// bins at it or at its children (containmentDestinationsSQL says how each part
// is read). Children and Bins are never nil, so a destination with none sends
// [] like every other empty list in the snapshot.
func (db *DB) ListContainmentDestinations() ([]protocol.ContainmentDestination, error) {
	rows, err := db.DB.Query(containmentDestinationsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.ContainmentDestination{}
	for rows.Next() {
		var dest, member, label, payload string
		var isChild bool
		var binID sql.NullInt64
		var uop int
		var epoch int64
		var holdAt *time.Time
		if err := rows.Scan(&dest, &member, &isChild, &binID, &label, &payload, &uop, &epoch, &holdAt); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Node != dest {
			out = append(out, protocol.ContainmentDestination{
				Node: dest, Children: []string{}, Bins: []protocol.ContainmentBin{},
			})
		}
		d := &out[len(out)-1]
		if isChild {
			d.Children = append(d.Children, member)
		}
		if binID.Valid {
			d.Bins = append(d.Bins, protocol.ContainmentBin{
				Node: member, BinID: binID.Int64, Label: label, PayloadCode: payload, UOP: uop, Epoch: epoch, HoldAt: holdAt,
			})
		}
	}
	return out, rows.Err()
}

// ContainmentRouteForNode resolves the quality-containment route the dispatch
// divert reads from the claim rows mirrored for one core node that declare a
// containment destination: the claim's ordinary outbound destination (so the
// divert scopes itself to the claim's own FG flow) and the containment
// destination. ambiguous reports more than one distinct containment destination mirrored
// for this node (claims disagreeing about where containment is). The caller
// refuses to divert on it: a wrong-parked bin is worse than an unparked one,
// and the operator fixes the config.
func (db *DB) ContainmentRouteForNode(coreNodeName string) (outbound, containment string, ambiguous bool, err error) {
	if coreNodeName == "" {
		return "", "", false, nil
	}
	rows, err := db.DB.Query(`SELECT DISTINCT outbound_destination, containment_destination
		FROM style_claims
		WHERE core_node_name = $1 AND containment_destination <> ''`, coreNodeName)
	if err != nil {
		return "", "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ob, ct string
		if err := rows.Scan(&ob, &ct); err != nil {
			return "", "", false, err
		}
		if containment == "" {
			outbound, containment = ob, ct
			continue
		}
		if ct != containment || (ob != "" && outbound != "" && ob != outbound) {
			return outbound, containment, true, rows.Err()
		}
	}
	return outbound, containment, false, rows.Err()
}

// ContainmentClaimsAt names, as "process / style", each claim at coreNodeName
// whose containment destination is containment: the claims a person corrects
// when that destination is wrong.
func (db *DB) ContainmentClaimsAt(coreNodeName, containment string) ([]string, error) {
	rows, err := db.DB.Query(`SELECT DISTINCT process_id || ' / ' || style_id FROM style_claims
		WHERE core_node_name = $1 AND containment_destination = $2 ORDER BY 1`, coreNodeName, containment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountContainmentRoutedPayloads reports how many claims declaring a
// containment destination exist for one payload code. The containment
// toggle's guard: activating containment for a payload whose claims name no
// route would silently do nothing — the FG deliveries would keep flowing —
// and a containment toggle that does nothing is the worst kind, because the
// floor believes the part is held. Zero → the caller refuses the toggle.
func (db *DB) CountContainmentRoutedPayloads(payloadCode string) (int, error) {
	var n int
	err := db.DB.QueryRow(`SELECT COUNT(*) FROM style_claims
		WHERE payload_code = $1 AND containment_destination <> ''`, payloadCode).Scan(&n)
	return n, err
}

// ProducerRoute is one process that PRODUCES a payload, with whether its
// claims carry a containment route.
type ProducerRoute struct {
	ProcessID string `json:"process_id"`
	Routed    bool   `json:"routed"`
}

// ListProducersByPayload names, for every payload, each process in the mirror
// whose PRODUCE claims cover it (the primary code or the claim's allowed set),
// and whether that process's covering claims route containment for it. This is
// the PARTIAL-CONTAINMENT read: a payload flagged while some of its producers
// lack a route keeps flowing to FG from exactly those processes, and the
// contain-confirmation names them — a warning the floor can act on (enable the
// hold on those processes) instead of a hole they discover by a shipped bin.
//
// One read of the produce claims serves the whole Payloads table.
func (db *DB) ListProducersByPayload() (map[string][]ProducerRoute, error) {
	rows, err := db.DB.Query(`SELECT process_id, payload_code, allowed_payload_codes, containment_destination
		FROM style_claims WHERE role = 'produce'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	covered := map[string]map[string]bool{} // payload → process → produces it
	routed := map[string]map[string]bool{}  // payload → process → a covering claim carries a route
	for rows.Next() {
		var processID, primary, allowedJSON, dest string
		if err := rows.Scan(&processID, &primary, &allowedJSON, &dest); err != nil {
			return nil, err
		}
		codes := []string{primary}
		if allowedJSON != "" {
			var allowed []string
			if json.Unmarshal([]byte(allowedJSON), &allowed) == nil {
				codes = append(codes, allowed...)
			}
		}
		for _, code := range codes {
			if covered[code] == nil {
				covered[code], routed[code] = map[string]bool{}, map[string]bool{}
			}
			covered[code][processID] = true
			if dest != "" {
				routed[code][processID] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string][]ProducerRoute, len(covered))
	for code, procs := range covered {
		list := make([]ProducerRoute, 0, len(procs))
		for processID := range procs {
			list = append(list, ProducerRoute{ProcessID: processID, Routed: routed[code][processID]})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ProcessID < list[j].ProcessID })
		out[code] = list
	}
	return out, nil
}

// StampContainmentArrival marks a just-landed bin with the quality-hold marker
// when it landed in a containment destination for its payload whose containment
// is still active, and reports whether this call wrote it. Every
// anti-resourcing rule keys on the marker, not the location, so the divert
// (dispatch's placeForContainment) stamps at arrival as a station hold does. The match is subtree-aware: the landed node's
// ancestor chain is matched against the claims' destinations, resolved through
// GetByDotName as the divert resolved them, so a child of a group destination
// finds the group's claim. The flag is re-checked at arrival, and the stamp
// leaves an existing hold alone. PIN: TestStampContainmentArrival
func (db *DB) StampContainmentArrival(binID, landedNodeID int64, payloadCode, by string) (bool, error) {
	if binID <= 0 || landedNodeID <= 0 || payloadCode == "" {
		return false, nil
	}
	active, err := db.PayloadContainmentActive(payloadCode)
	if err != nil || !active {
		return false, err
	}
	rows, err := db.DB.Query(`SELECT DISTINCT containment_destination FROM style_claims
		WHERE payload_code = $1 AND containment_destination <> ''`, payloadCode)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var destIDs []int64
	for rows.Next() {
		var dest string
		if err := rows.Scan(&dest); err != nil {
			return false, err
		}
		dn, err := nodes.GetByDotName(db.DB, dest)
		if err != nil || dn == nil {
			continue // a destination that resolves nowhere holds nothing
		}
		destIDs = append(destIDs, dn.ID)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(destIDs) == 0 {
		return false, nil
	}
	var holds bool
	err = db.DB.QueryRow(nodetree.AncestorsOf(1)+`
		SELECT EXISTS (
			SELECT 1 FROM ancestors a
			WHERE a.id = ANY($2)
		)`, landedNodeID, destIDs).Scan(&holds)
	if err != nil || !holds {
		return false, err
	}
	res, err := db.DB.Exec(`UPDATE bins
		SET quality_hold = TRUE, hold_by = $2, hold_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND NOT COALESCE(quality_hold, false)`, binID, by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// MemberLeg is a claim leg, in a role where Core picks, that names a member of
// a node group: the rule the Edge's claim editor now refuses (protocol
// MsgMemberIsCoresToPick), found among claims saved before it.
type MemberLeg struct {
	Process, Style, Node string // the claim: its process, its style, its position
	Leg                  string // the style_claims column naming the member
	Name                 string // the member
	Group                string // the group it is a member of
	LoaderHome           bool   // the member is also a loader's home or buffer (bin_loader_homes)
}

// ClaimPickLegsNamingMembers lists every claim leg where Core picks (a claim's
// inbound_source, outbound_destination, containment_destination and
// partial_destination) that names a member of a node group, with whether the
// member is a loader home, ordered by claim. A name that does not resolve to a
// node is not listed: it names no member.
func (db *DB) ClaimPickLegsNamingMembers() ([]MemberLeg, error) {
	rows, err := db.DB.Query(`
		SELECT process_id, style_id, core_node_name, leg, name FROM (
			SELECT process_id, style_id, core_node_name, 'inbound_source' AS leg, inbound_source AS name FROM style_claims
			UNION ALL SELECT process_id, style_id, core_node_name, 'outbound_destination', outbound_destination FROM style_claims
			UNION ALL SELECT process_id, style_id, core_node_name, 'containment_destination', containment_destination FROM style_claims
			UNION ALL SELECT process_id, style_id, core_node_name, 'partial_destination', partial_destination FROM style_claims
		) legs WHERE name <> ''
		ORDER BY process_id, style_id, core_node_name, leg`)
	if err != nil {
		return nil, fmt.Errorf("claim pick legs: %w", err)
	}
	var legs []MemberLeg
	for rows.Next() {
		var l MemberLeg
		if err := rows.Scan(&l.Process, &l.Style, &l.Node, &l.Leg, &l.Name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("claim pick legs: scan: %w", err)
		}
		legs = append(legs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim pick legs: %w", err)
	}
	type membership struct {
		group      string
		loaderHome bool
	}
	seen := map[string]*membership{}
	var out []MemberLeg
	for _, l := range legs {
		m, ok := seen[l.Name]
		if !ok {
			n, err := db.GetNodeByDotName(l.Name)
			if err != nil || n == nil {
				seen[l.Name] = nil
				continue
			}
			g, err := db.GroupOf(n.ID)
			if err != nil {
				return nil, fmt.Errorf("claim pick legs: group of %s: %w", l.Name, err)
			}
			if g != nil {
				m = &membership{group: g.Name}
				if err := db.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM bin_loader_homes WHERE position_node_id = $1)`,
					n.ID).Scan(&m.loaderHome); err != nil {
					return nil, fmt.Errorf("claim pick legs: loader home %s: %w", l.Name, err)
				}
			}
			seen[l.Name] = m
		}
		if m == nil {
			continue
		}
		l.Group, l.LoaderHome = m.group, m.loaderHome
		out = append(out, l)
	}
	return out, nil
}
