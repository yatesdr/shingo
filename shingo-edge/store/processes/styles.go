// styles.go — style persistence: a process runs a style, a style has claims
// on Core nodes, and a changeover moves a process between styles. Function
// names carry the Style suffix to tell them from the package's process, node,
// claim and changeover functions.

package processes

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// Style is a product (recipe) style that maps to a BOM, an alias of the
// domain type.
type Style = domain.Style

// styleSelectColumns is the column list every style SELECT shares, so the
// scan order in scanStyle stays in lockstep.
const styleSelectColumns = `id, name, description, COALESCE(process_id, 0) as process_id, created_at, COALESCE(expected_catid, '') as expected_catid, deleted_at`

// liveStyles is the WHERE fragment for "styles an operator may still choose".
// It belongs where the answer is "what may I pick now", and should not be
// applied where it is "what was this": the pickers (ListStyles,
// ListStylesByProcess) and the reads that decide live behaviour filter, so a
// retired part is not selectable and a re-created style is not ambiguous with
// its tombstone; the display joins (changeovers.go, store/counters) and
// GetStyle do not, so a row that already happened still renders its style.
const liveStyles = ` deleted_at IS NULL`

func scanStyle(scanner interface{ Scan(...any) error }) (Style, error) {
	var s Style
	var createdAt string
	var deletedAt sql.NullString
	if err := scanner.Scan(&s.ID, &s.Name, &s.Description, &s.ProcessID, &createdAt, &s.ExpectedCATID, &deletedAt); err != nil {
		return s, err
	}
	s.CreatedAt = helpers.ScanTime(createdAt)
	s.DeletedAt = helpers.ScanTimePtr(deletedAt)
	return s, nil
}

func scanStyles(rows *sql.Rows) ([]Style, error) {
	var styles []Style
	for rows.Next() {
		s, err := scanStyle(rows)
		if err != nil {
			return nil, err
		}
		styles = append(styles, s)
	}
	return styles, rows.Err()
}

// ListStyles returns all live styles ordered by name: the plant-wide picker
// (service StyleService.List; see liveStyles).
func ListStyles(db *sql.DB) ([]Style, error) {
	rows, err := db.Query(`SELECT ` + styleSelectColumns + ` FROM styles WHERE` + liveStyles + ` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStyles(rows)
}

// ListStylesByProcess returns the live styles of one process: a picker (see
// liveStyles), what the process may run now.
func ListStylesByProcess(db *sql.DB, processID int64) ([]Style, error) {
	rows, err := db.Query(`SELECT `+styleSelectColumns+` FROM styles WHERE process_id = ? AND`+liveStyles+` ORDER BY name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStyles(rows)
}

// scanFunc adapts a function to the Scan interface scanStyle reads, so a query
// that selects the style columns plus more can still scan them in one place.
type scanFunc func(dest ...any) error

func (f scanFunc) Scan(dest ...any) error { return f(dest...) }

// positionSep separates the names ListStylesAndPositionsByProcess packs into
// one column (the ASCII unit separator, char(31), which no node name carries).
const positionSep = "\x1f"

// ListStylesAndPositionsByProcess is ListStylesByProcess plus the process's
// positions: the core node names of its live positions (positionNodes) that
// no live, non-manual_swap claim on a live style names as its own node or a
// paired one, the seats Loader.SynthClaim serves with no claim row (loader
// windows and homes, FG drains). One statement, the positions an uncorrelated
// scalar column, because the plant-claims publisher (messaging) builds every
// process's report on every heartbeat's reconcile. A process with no live
// style returns no rows, so no positions, and Core drops its mirror.
func ListStylesAndPositionsByProcess(db *sql.DB, processID int64) ([]Style, []string, error) {
	rows, err := db.Query(`SELECT `+styleSelectColumns+`,
		COALESCE((SELECT group_concat(core_node_name, char(31)) FROM (
			SELECT DISTINCT n.core_node_name FROM process_nodes n
			 WHERE n.process_id = ?1 AND`+positionNodes+` AND n.core_node_name <> ''
			   AND NOT EXISTS (SELECT 1 FROM style_node_claims WHERE`+liveClaims+`
			          AND swap_mode <> 'manual_swap'
			          AND n.core_node_name IN (core_node_name, paired_core_node)
			          AND style_id IN (SELECT id FROM styles WHERE process_id = ?1 AND`+liveStyles+`)))), '')
		FROM styles WHERE process_id = ?1 AND`+liveStyles+` ORDER BY name`, processID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var styles []Style
	var packed string
	withPositions := scanFunc(func(dest ...any) error { return rows.Scan(append(dest, &packed)...) })
	for rows.Next() {
		s, err := scanStyle(withPositions)
		if err != nil {
			return nil, nil, err
		}
		styles = append(styles, s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var positions []string
	if packed != "" {
		positions = strings.Split(packed, positionSep)
		slices.Sort(positions)
	}
	return styles, positions, nil
}

// GetStyle looks up a single style by id, a retired one included: every
// caller already holds the id (a changeover row, a process's active style, a
// claim, a CATID monitor) and asks "what is this", so a retired style still
// renders its name. A caller that needs liveness checks DeletedAt.
func GetStyle(db DBTX, id int64) (*Style, error) {
	s, err := scanStyle(db.QueryRow(`SELECT `+styleSelectColumns+` FROM styles WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// CreateStyle inserts a new style and returns the new row id.
func CreateStyle(db DBTX, name, description string, processID int64) (int64, error) {
	res, err := db.Exec(`INSERT INTO styles (name, description, process_id) VALUES (?, ?, ?)`, name, description, processID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateStyle modifies an existing style. A move to another process clears
// the newest counted reading of the style's reporting points
// (last_counted_era, last_counted_id), in the same transaction: their counts
// no longer answer for any process (stationlog.LastCounted), as a point
// re-pointed to another process's style does not (counters.UpdateReportingPoint).
// PIN: TestCountedReads_ARepointedPointDoesNotAnswerForItsOldProcess
func UpdateStyle(db *sql.DB, id int64, name, description string, processID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE reporting_points SET last_counted_era = NULL, last_counted_id = NULL
		WHERE style_id = ?1 AND EXISTS (SELECT 1 FROM styles WHERE id = ?1 AND process_id IS NOT ?2 AND`+liveStyles+`)`,
		id, processID); err != nil {
		return err
	}
	// Guarded on liveness: editing a retired style should not silently succeed.
	if _, err := tx.Exec(`UPDATE styles SET name=?, description=?, process_id=? WHERE id=? AND`+liveStyles, name, description, processID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetStyleExpectedCATID sets (or clears, when empty) the style's expected PLC
// part-identity value, its own setter so Create/UpdateStyle's callers do not
// carry an optional field the style editor writes beside a save. The caller
// trims the value.
func SetStyleExpectedCATID(db *sql.DB, id int64, expectedCATID string) error {
	_, err := db.Exec(`UPDATE styles SET expected_catid=? WHERE id=? AND`+liveStyles, expectedCATID, id)
	return err
}

// DeleteStyle retires a style: it sets deleted_at, so nothing that points at
// the row dangles, changeover history keeps its name, and RestoreStyle undoes
// it. Its reporting points are disabled in the same transaction (enabled is
// the poll gate, counters.ListPolledReportingPoints): a retired style stops
// counting, and its readings stay attributable. StyleDeleteImpact counts what
// the confirmation says it carries; docs/data-model.md, "Deleting on the
// Edge", says why a style is retired, not deleted.
func DeleteStyle(db *sql.DB, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE styles SET deleted_at = datetime('now') WHERE id=? AND`+liveStyles, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE reporting_points SET enabled = 0 WHERE style_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreStyle un-retires a style, the undo that makes the delete reversible.
// DeleteStyle retires no claim, so the style's live claims come back with it,
// and each is asked what a claim write is asked of Core's list: one naming a
// node another station claims refuses the restore, with the same exemption
// (refuseClaimedElsewhere), before the one write. It does not re-enable the
// reporting points: resuming a PLC poll is its own deliberate act, not a side
// effect of undoing a delete.
// PIN: TestRestoreStyle_ANodeAnotherStationClaimsIsRefusedByName.
func RestoreStyle(db *sql.DB, kinds domain.CoreNodeKinds, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := refuseRestoredClaims(tx, kinds, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE styles SET deleted_at = NULL WHERE id=? AND deleted_at IS NOT NULL`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// refuseRestoredClaims is refuseClaimedElsewhere over the live claims of the
// style a restore brings back. A list that marks no node reads nothing.
func refuseRestoredClaims(tx *sql.Tx, kinds domain.CoreNodeKinds, styleID int64) error {
	if len(kinds.ClaimedBy) == 0 {
		return nil
	}
	rows, err := tx.Query(`SELECT core_node_name, COALESCE(paired_core_node, '') FROM style_node_claims
		WHERE style_id = ? AND`+liveClaims, styleID)
	if err != nil {
		return err
	}
	var claims []NodeClaimInput
	for rows.Next() {
		var in NodeClaimInput
		if err := rows.Scan(&in.CoreNodeName, &in.PairedCoreNode); err != nil {
			rows.Close()
			return err
		}
		claims = append(claims, in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, in := range claims {
		if err := refuseClaimedElsewhere(tx, kinds, in); err != nil {
			return err
		}
	}
	return nil
}

// cloneClaimColumns is the verbatim-copy column list for cloneStyleTx, one
// const so the SELECT and the INSERT cannot drift apart. It should name every
// column of UpsertClaim's INSERT but id, style_id, created_at and the
// attribution (source, called_by, updated_at: a clone is its own write), and
// retired_at (only live claims are cloned). keep_staged_node is copied and
// meets the dedicated-spot check at the end of the transaction
// (CheckKeepStagedSpots); source_preset_id and _version are copied, a clone
// of a preset-built flow being that preset's shape.
// PIN: TestCloneStyle_CopiesClaimsVerbatim
const cloneClaimColumns = `core_node_name, role, swap_mode, payload_code,
	reorder_point, auto_reorder, inbound_staging, outbound_staging,
	inbound_source, outbound_destination, containment_destination, partial_destination, curtain_required, strict_pack, pack_tolerance_pct, hold_limit, allowed_payload_codes,
	keep_staged_node, paired_core_node, auto_confirm, sequence,
	lineside_soft_threshold, reuse_compatible_bins, auto_push,
	changeover_evac_nodes,
	refill_by, key_route, key_task, changeover_carryover_disposition, changeover_paired_staging,
	source_preset_id, source_preset_version`

// notLoaderClaim is the WHERE fragment the style copy (cloneStyleTx) selects
// by, beside liveClaims, so the copy, which never meets UpsertClaim, leaves
// behind what the write gate refuses rather than spreading it:
//
//   - a manual_swap claim: not a configurable mode, and the first non-empty
//     loader sync quarantines a stored one (QuarantineLoaderClaims); a copy
//     made before that would be a second authority for a loader Core owns,
//     on a style the quarantine never saw;
//   - a retired claim (liveClaims): copying one would revive a deleted claim.
//
// PIN: TestCloneStyle_LeavesWithheldConfigurationBehind
const notLoaderClaim = ` swap_mode != '` + string(protocol.SwapModeManualSwap) + `'`

// cloneStyleTx inserts a new style in src's process and copies src's live
// claims verbatim, less what notLoaderClaim leaves behind, in the caller's
// transaction, stamping the copies with source and calledBy: a clone is its
// own act. It returns the new style id (CloneStyle). A copied claim naming a
// lane on any leg refuses the clone, naming the source style, the claim's node
// and the leg (refuseStoredLegs): the source is fixed first, nothing is
// cleared on the way. The dedicated-spot check is the caller's.
func cloneStyleTx(tx *sql.Tx, kinds domain.CoreNodeKinds, src *Style, name, description, source, calledBy string) (int64, error) {
	res, err := tx.Exec(
		`INSERT INTO styles (name, description, process_id) VALUES (?, ?, ?)`,
		name, description, src.ProcessID)
	if err != nil {
		return 0, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	// Attributed to this write, not carrying src's.
	_, err = tx.Exec(`INSERT INTO style_node_claims (style_id, source, called_by, updated_at, `+cloneClaimColumns+`)
		SELECT ?, ?, ?, datetime('now'), `+cloneClaimColumns+` FROM style_node_claims
		WHERE style_id = ? AND`+notLoaderClaim+` AND`+liveClaims,
		newID, source, calledBy, src.ID)
	if err != nil {
		return 0, err
	}
	if err := refuseStoredLegs(tx, kinds, newID, fmt.Sprintf("style %q", src.Name)); err != nil {
		return 0, err
	}
	return newID, nil
}

// CloneStyle creates a new style in the same process as src, copying src's
// style_node_claims verbatim, less what the write gate refuses (see
// cloneStyleTx). Returns the new style id. The new style
// starts inactive — cloning is a config-time scaffold, not a changeover
// trigger. Operators use this to add a style whose robot choreography matches
// an existing one, then edit only the per-payload fields on the result. The
// copies are attributed source='cloned', called_by=calledBy.
func CloneStyle(db *sql.DB, kinds domain.CoreNodeKinds, srcID int64, name, description, calledBy string) (int64, error) {
	src, err := GetStyle(db, srcID)
	if err != nil {
		return 0, err
	}
	if src == nil {
		return 0, fmt.Errorf("source style %d not found", srcID)
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	newID, err := cloneStyleTx(tx, kinds, src, name, description, domain.ClaimSourceCloned, calledBy)
	if err != nil {
		return 0, err
	}
	if _, err := CheckKeepStagedSpots(tx, nil); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newID, nil
}

// copiedClaim is the slice of a freshly copied claim row the clone's lane
// refusal reads (readCopiedClaims, refuseCopiedLegs).
type copiedClaim struct {
	node                               string
	swapMode                           protocol.SwapMode
	payload                            string
	allowed                            []string
	inboundSource, outboundDestination string
	inboundStaging, outboundStaging    string
	containment                        string
	partial                            string
	paired                             string
	keepStagedNode                     string
	pairedStaging                      string
}

// legs is the copied row's legs (domain.ClaimLegs) as a claim input, for the
// lane refusal.
func (c *copiedClaim) legs() NodeClaimInput {
	return NodeClaimInput{
		InboundSource: c.inboundSource, OutboundDestination: c.outboundDestination,
		ContainmentDestination: c.containment,
		PartialDestination:     c.partial,
		InboundStaging:         c.inboundStaging, OutboundStaging: c.outboundStaging,
		KeepStagedNode:          &c.keepStagedNode,
		ChangeoverPairedStaging: &c.pairedStaging,
	}
}

// refuseStoredLegs reads one style's live claims as this transaction has
// written them and refuses the first leg the leg rule refuses. One SELECT, and
// none when no node list is heard (empty kinds refuse nothing).
func refuseStoredLegs(tx *sql.Tx, kinds domain.CoreNodeKinds, styleID int64, from string) error {
	if kinds.Empty() {
		return nil
	}
	rows, err := readCopiedClaims(tx, styleID)
	if err != nil {
		return fmt.Errorf("read copied claims for the lane check: %w", err)
	}
	return refuseCopiedLegs(kinds, rows, from)
}

// refuseCopiedLegs refuses the first copied claim, by node name, with a
// refused leg: "<from>, claim at <node>: <leg>: <sentence>".
func refuseCopiedLegs(kinds domain.CoreNodeKinds, rows map[string]*copiedClaim, from string) error {
	nodes := make([]string, 0, len(rows))
	for node := range rows {
		nodes = append(nodes, node)
	}
	slices.Sort(nodes)
	for _, node := range nodes {
		if err := kinds.RefuseLegs(rows[node].legs()); err != nil {
			return fmt.Errorf("%s, claim at %s: %w", from, node, err)
		}
	}
	return nil
}

// readCopiedClaims loads the just-inserted copies for the lane refusal. An
// allowed_payload_codes value that does not parse (the column's legacy empty
// default) reads as no allowed list.
func readCopiedClaims(tx *sql.Tx, targetID int64) (map[string]*copiedClaim, error) {
	gr, err := tx.Query(`SELECT core_node_name, swap_mode, payload_code, allowed_payload_codes,
		inbound_source, outbound_destination, inbound_staging, outbound_staging,
		containment_destination, partial_destination,
		paired_core_node, keep_staged_node, changeover_paired_staging FROM style_node_claims WHERE style_id = ? AND`+liveClaims, targetID)
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	out := map[string]*copiedClaim{}
	for gr.Next() {
		var c copiedClaim
		var allowed string
		if err := gr.Scan(&c.node, &c.swapMode, &c.payload, &allowed, &c.inboundSource,
			&c.outboundDestination, &c.inboundStaging, &c.outboundStaging,
			&c.containment, &c.partial, &c.paired, &c.keepStagedNode, &c.pairedStaging); err != nil {
			return nil, err
		}
		var allowedList []string
		_ = json.Unmarshal([]byte(allowed), &allowedList)
		c.allowed = allowedList
		out[c.node] = &c
	}
	return out, gr.Err()
}

// StyleImpact is what a style carries, counted so a confirmation can say it.
// Each field is a row count a hard delete would destroy under the schema's
// declared foreign-key actions; DeleteStyle retires the row instead, so these
// answer "what am I retiring" and what a purge would cost. The shape matters
// more than the total: the counter readings of a long-running style's
// reporting points can outnumber everything else by thousands. Snapshots is
// the station log's readings of those points, one per counted read; its JSON
// key keeps the counter_snapshots table's name, which Edge migration v73
// dropped.
type StyleImpact struct {
	StyleID int64  `json:"style_id"`
	Name    string `json:"name"`
	Retired bool   `json:"retired"`

	Claims          int `json:"claims"`
	ReportingPoints int `json:"reporting_points"`
	Snapshots       int `json:"counter_snapshots"`
	HourlyCounts    int `json:"hourly_counts"`
	PartsCounted    int `json:"parts_counted"`
	ChangeoversTo   int `json:"changeovers_to"`
	NodeTasks       int `json:"changeover_node_tasks"`
	StationTasks    int `json:"changeover_station_tasks"`
	Participants    int `json:"changeover_participants"`

	// ChangeoversFrom is SET NULL, not CASCADE: those changeover rows survive a
	// hard delete and merely lose the pointer that says what they came from.
	// Reported separately because "60 rows lose a field" and "60 rows cease to
	// exist" should never share a total.
	ChangeoversFrom int `json:"changeovers_from_detached"`

	// TotalDeleted is the sum of the CASCADE side plus the style row itself.
	TotalDeleted int `json:"total_deleted"`
}

// StyleDeleteImpact counts everything a hard delete of styleID would take.
//
// It walks the cascade explicitly rather than trusting the declared actions to
// be what anybody expects. The readings are the second hop, styles ->
// reporting_points -> the station log's readings of those points, and that
// hop is where the volume lives; the log names a point by id in its body, with
// no foreign key, so no declared action reaches it. The count includes the
// readings history (Edge migration v71).
// PIN: TestCountedReads_TheStyleImpactIsTheSnapshotsOnOneInput
func StyleDeleteImpact(db *sql.DB, styleID int64) (*StyleImpact, error) {
	imp := &StyleImpact{StyleID: styleID}
	var deletedAt sql.NullString
	err := db.QueryRow(`SELECT name, deleted_at FROM styles WHERE id = ?`, styleID).Scan(&imp.Name, &deletedAt)
	if err != nil {
		return nil, err
	}
	imp.Retired = deletedAt.Valid

	for _, q := range []struct {
		dst *int
		sql string
	}{
		{&imp.Claims, `SELECT count(*) FROM style_node_claims WHERE style_id = ? AND retired_at IS NULL`},
		{&imp.ReportingPoints, `SELECT count(*) FROM reporting_points WHERE style_id = ?`},
		{&imp.Snapshots, `SELECT count(*) FROM station_log WHERE kind = 'reading'
			AND json_extract(body, '$.point') IN (SELECT id FROM reporting_points WHERE style_id = ?)`},
		{&imp.HourlyCounts, `SELECT count(*) FROM hourly_counts WHERE style_id = ?`},
		{&imp.PartsCounted, `SELECT COALESCE(SUM(delta), 0) FROM hourly_counts WHERE style_id = ?`},
		{&imp.ChangeoversTo, `SELECT count(*) FROM process_changeovers WHERE to_style_id = ?`},
		{&imp.NodeTasks, `SELECT count(*) FROM changeover_node_tasks
			WHERE process_changeover_id IN (SELECT id FROM process_changeovers WHERE to_style_id = ?)`},
		{&imp.StationTasks, `SELECT count(*) FROM changeover_station_tasks
			WHERE process_changeover_id IN (SELECT id FROM process_changeovers WHERE to_style_id = ?)`},
		{&imp.Participants, `SELECT count(*) FROM changeover_participants
			WHERE process_changeover_id IN (SELECT id FROM process_changeovers WHERE to_style_id = ?)`},
		{&imp.ChangeoversFrom, `SELECT count(*) FROM process_changeovers WHERE from_style_id = ?`},
	} {
		if err := db.QueryRow(q.sql, styleID).Scan(q.dst); err != nil {
			return nil, fmt.Errorf("style %d impact: %w", styleID, err)
		}
	}
	imp.TotalDeleted = 1 + imp.Claims + imp.ReportingPoints + imp.Snapshots + imp.HourlyCounts +
		imp.ChangeoversTo + imp.NodeTasks + imp.StationTasks + imp.Participants
	return imp, nil
}
