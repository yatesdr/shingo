// Package processes holds the process aggregate's persistence for shingo-edge:
// processes, their styles and claims, their process_nodes, and each node's
// runtime row (the active claim, the bound carrier and its count, the order
// pointers). The outer store package keeps one-line delegate methods on
// *store.DB.
package processes

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"shingoedge/store/stationlog"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// Process, Node, NodeInput and RuntimeState are aliases of the domain types
// (www names them through shingoedge/domain, without importing this package).
type (
	Process      = domain.Process
	Node         = domain.Node
	NodeInput    = domain.NodeInput
	RuntimeState = domain.RuntimeState
)

// --- processes ---

func scanProcess(scanner interface{ Scan(...any) error }) (Process, error) {
	var p Process
	var createdAt string
	var groupID sql.NullInt64
	var deletedAt sql.NullString
	var flipID sql.NullInt64
	var flip domain.AutoReorderFlip
	var flipAt string
	if err := scanner.Scan(&p.ID, &p.Name, &p.Description, &p.ActiveStyleID, &p.TargetStyleID, &p.CounterPLCName, &p.CounterTagName, &p.CounterEnabled,
		&p.IdentityTagName, &p.IdentityNone, &p.IdentityWarlinkManaged, &p.ChangeoverAutoArm, &groupID, &p.FlowComposerEnabled, &createdAt, &p.AutoReorderSwitchHMI,
		&deletedAt, &flipID, &flip.TurnedOn, &flip.By, &flip.Source, &flipAt); err != nil {
		return p, err
	}
	p.CreatedAt = helpers.ScanTime(createdAt)
	p.DeletedAt = helpers.ScanTimePtr(deletedAt)
	if flipID.Valid {
		flip.ID, flip.ProcessID, flip.At = flipID.Int64, p.ID, helpers.ScanTime(flipAt)
		p.AutoReorderLastFlip = &flip
	}
	if groupID.Valid {
		id := groupID.Int64
		p.GroupID = &id
	}
	return p, nil
}

// processSelect is a process row and its newest auto-reorder flip (the
// line's switch, Process.AutoReorderLastFlip), in one statement: every read of
// a process carries the switch both keepers read.
const processSelect = `processes.id, name, description, active_style_id, target_style_id, counter_plc_name, counter_tag_name, counter_enabled,
	identity_tag_name, identity_none, identity_warlink_managed, changeover_auto_arm, group_id, flow_composer_enabled, created_at,
	auto_reorder_switch_hmi, deleted_at, f.id, COALESCE(f.turned_on, 1), COALESCE(f.by, ''), COALESCE(f.source, ''), COALESCE(f.at, '')
	FROM processes
	LEFT JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = processes.id)`

// liveProcessRow is the WHERE fragment for "this processes row is not a
// tombstone" (Edge v64). Every process-row write in this package carries it
// (Delete spells it out in its tombstone UPDATE), so a tombstone takes no
// write and is tombstoned once.
const liveProcessRow = ` AND deleted_at IS NULL`

// List returns every live process row sorted by name: a tombstone (a deleted
// process the delete kept, Edge v64) is left out. Get reads one.
func List(db *sql.DB) ([]Process, error) {
	rows, err := db.Query(`SELECT ` + processSelect + ` WHERE deleted_at IS NULL ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Process
	for rows.Next() {
		l, err := scanProcess(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Get returns one process by id, a tombstone included (DeletedAt set), as
// GetStyle reads a deleted style: history that names a deleted process reads
// its row. A door that acts on the process asks GetLive.
func Get(db DBTX, id int64) (*Process, error) {
	l, err := scanProcess(db.QueryRow(`SELECT `+processSelect+` WHERE processes.id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// GetLive is Get for a door that acts on the process: a tombstone is
// sql.ErrNoRows, the answer the deleted row gave before Edge v64.
func GetLive(db DBTX, id int64) (*Process, error) {
	p, err := Get(db, id)
	if err == nil && p.DeletedAt != nil {
		return nil, sql.ErrNoRows
	}
	return p, err
}

// Create inserts a process and returns the new row id; a name another process
// holds is ErrNameTaken.
func Create(db *sql.DB, name, description string, counterPLC, counterTag string, counterEnabled bool) (int64, error) {
	res, err := db.Exec(`INSERT INTO processes (name, description, counter_plc_name, counter_tag_name, counter_enabled) VALUES (?, ?, ?, ?, ?)`,
		name, description, counterPLC, counterTag, counterEnabled)
	if err != nil {
		return 0, nameTakenOr(err)
	}
	return res.LastInsertId()
}

// Update modifies a process row.
func Update(db *sql.DB, id int64, name, description string) error {
	_, err := db.Exec(`UPDATE processes SET name=?, description=? WHERE id=?`+liveProcessRow, name, description, id)
	return nameTakenOr(err)
}

// ErrNameTaken is a create or a rename to a name another process holds
// (processes.name is UNIQUE). A person's to fix, so it is said as one; the
// handler answers it 409 on the name field.
var ErrNameTaken = errors.New("another process already has that name")

// nameTakenOr is err, or ErrNameTaken when err is the name's UNIQUE refusal.
// modernc.org/sqlite has no sentinel to errors.Is against, so it is read off
// the message, as process_groups' isUniqueViolation does.
func nameTakenOr(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: processes.name") {
		return ErrNameTaken
	}
	return err
}

// NameTaken reports whether a process other than exceptID is called name,
// by the column's own comparison. A rename asks it before any of its writes:
// the counter edit lands first, and the UNIQUE refusal alone would come after it.
func NameTaken(db *sql.DB, name string, exceptID int64) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM processes WHERE name = ? AND id <> ?`, name, exceptID).Scan(&n)
	return n > 0, err
}

// SetCounter writes the process's counter and part-identity configuration.
// Its one caller is the engine's counter edit (EditProcessCounter), which
// holds the changeover door's lock across it.
func SetCounter(db *sql.DB, id int64, plcName, tagName string, enabled bool, identityTag string, identityNone bool) error {
	_, err := db.Exec(`UPDATE processes SET counter_plc_name=?, counter_tag_name=?, counter_enabled=?,
		identity_tag_name=?, identity_none=? WHERE id=?`+liveProcessRow,
		plcName, tagName, enabled, identityTag, identityNone, id)
	return err
}

// SetIdentityManaged records whether shingo enabled the identity tag's WarLink
// publishing.
func SetIdentityManaged(db *sql.DB, id int64, managed bool) error {
	_, err := db.Exec(`UPDATE processes SET identity_warlink_managed=? WHERE id=?`+liveProcessRow, managed, id)
	return err
}

// CounterOwner returns the id of a process other than exceptID that counts
// on (plcName, tagName), or 0 when none does.
func CounterOwner(db *sql.DB, plcName, tagName string, exceptID int64) (int64, error) {
	var id int64
	err := db.QueryRow(`SELECT id FROM processes WHERE counter_plc_name = ? AND counter_tag_name = ? AND id <> ? LIMIT 1`,
		plcName, tagName, exceptID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// Delete tombstones a process and retires the rows that mean nothing without
// it, each the way deleting it alone would: styles soft-deleted with their
// reporting points off and their claims retired, nodes retired with their
// runtime rows and piles gone, stations tombstoned, and the routing set,
// payload list, sourcing_state and demand_origins_open rows deleted.
// hourly_counts, process_changeovers and orders are history and are not
// touched. Edge SQLite runs with foreign keys off, so no cascade does any of
// it; why each child goes as it does is docs/data-model.md, "Deleting on the
// Edge". A person's delete goes through Engine.DeleteProcess, which closes the
// open demand episodes with Core first; a direct call tells Core nothing.
// PIN: TestDeleteProcess_RetiresItsChildren
// PIN: TestDeleteProcess_LeavesTheProductionRecord
// PIN: TestDeleteProcess_RetiresItsClaims
func Delete(db *sql.DB, id int64) error {
	// sourcing_state and demand_origins_open key on the process NAME, so it is
	// read before the row goes. The demand_origins_open delete is a backstop
	// that should find nothing (Engine.DeleteProcess closed each episode): a row
	// that escaped the close must not pass to the next process of this name.
	// PIN: TestDeleteProcess_DropsOpenEpisodesAndTellsCoreNothing
	var name string
	var tombstone bool
	switch err := db.QueryRow(`SELECT name, deleted_at IS NOT NULL FROM processes WHERE id=?`, id).Scan(&name, &tombstone); {
	case errors.Is(err, sql.ErrNoRows), err == nil && tombstone:
		return nil // already gone; deleting twice is not an error
	case err != nil:
		return fmt.Errorf("process %d: %w", id, err)
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	steps := []struct {
		q   string
		arg any
	}{
		{`UPDATE style_node_claims SET retired_at = datetime('now'), updated_at = datetime('now')
			WHERE retired_at IS NULL AND style_id IN (SELECT id FROM styles WHERE process_id=?)`, id},
		{`UPDATE styles SET deleted_at = datetime('now') WHERE process_id=? AND` + liveStyles, id},
		{`UPDATE reporting_points SET enabled = 0 WHERE style_id IN (SELECT id FROM styles WHERE process_id=?)`, id},
		{`DELETE FROM process_node_runtime_states WHERE process_node_id IN (SELECT id FROM process_nodes WHERE process_id=?)`, id},
		// The process's lineside piles go with it, active and stranded. A
		// BACKSTOP: Engine.DeleteProcess retires every node first (RetireNode
		// deletes each node's piles and sends their levels as 0), so this
		// should find nothing; a pile it does find is deleted unannounced.
		{`DELETE FROM node_lineside_bucket WHERE node_id IN (SELECT id FROM process_nodes WHERE process_id=?)`, id},
		// Every node is retired and loses its station pointer (the station
		// goes next), the nodes already retired included: Engine.DeleteProcess
		// retires each node first (RetireNode).
		// PIN: TestDeleteProcess_ThroughTheEngineLeavesNoOrphan
		{`UPDATE process_nodes SET deleted_at = COALESCE(deleted_at, datetime('now')), updated_at = datetime('now'),
			operator_station_id = NULL
			WHERE process_id=? AND (deleted_at IS NULL OR operator_station_id IS NOT NULL)`, id},
		// The stations are tombstoned, not deleted (Edge v64, when changeover
		// history named them; since Edge v78 none does). Their code and loader
		// are freed.
		{`UPDATE operator_stations SET deleted_at = datetime('now'), updated_at = datetime('now'), enabled = 0,
			core_loader_key = '', code = code || '~deleted-' || id WHERE process_id=? AND deleted_at IS NULL`, id},
		// Its routing set and its payload list are configuration of this
		// process and of nothing else: nothing reads them without its id.
		{`DELETE FROM process_routing_nodes WHERE process_id=?`, id},
		{`DELETE FROM process_payloads WHERE process_id=?`, id},
		{`DELETE FROM sourcing_state WHERE process_id=?`, name},
		{`DELETE FROM demand_origins_open WHERE process_id=?`, name},
		// THE ROW IS TOMBSTONED, NOT DELETED (Edge v64): history names it
		// (process_changeovers, hourly_counts), and so do its retired styles,
		// nodes and stations. What a live row may want from it is freed: the
		// UNIQUE name, its counter and identity tags (one counter per PLC
		// tag), its group, its style pointers. Lists leave it out (List).
		{`UPDATE processes SET deleted_at = datetime('now'), name = name || ' (deleted ' || id || ')',
			active_style_id = NULL, target_style_id = NULL, counter_plc_name = '', counter_tag_name = '',
			counter_enabled = 0, identity_tag_name = '', identity_warlink_managed = 0, group_id = NULL,
			flow_composer_enabled = 0, auto_reorder_switch_hmi = 0 WHERE id=? AND deleted_at IS NULL`, id},
	}
	seats, err := seatsOfProcess(tx, id)
	if err != nil {
		return fmt.Errorf("process %d delete: %w", id, err)
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.q, s.arg); err != nil {
			return fmt.Errorf("process %d delete: %w", id, err)
		}
	}
	for _, seat := range seats {
		if _, err := stationlog.AppendSeat(tx, stationlog.KindSeatDeleted, seat, stationlog.Change{Seat: seat, Reason: "process deleted"}); err != nil {
			return fmt.Errorf("process %d delete: seat %d's row: %w", id, seat, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Deleting a process retires every one of its nodes (the process_nodes
	// step above), so every board of it has a picture that is now empty.
	BumpNodeGeneration()
	return nil
}

// SetActiveStyle changes the active_style_id on a process.
func SetActiveStyle(db *sql.DB, processID int64, styleID *int64) error {
	_, err := db.Exec(`UPDATE processes SET active_style_id=? WHERE id=?`+liveProcessRow, styleID, processID)
	return err
}

// SetTargetStyle changes the target_style_id on a process (used during
// changeovers).
func SetTargetStyle(db *sql.DB, processID int64, styleID *int64) error {
	_, err := db.Exec(`UPDATE processes SET target_style_id=? WHERE id=?`+liveProcessRow, styleID, processID)
	return err
}

// GetActiveStyleID returns just the active_style_id pointer for a
// process.
func GetActiveStyleID(db *sql.DB, processID int64) (*int64, error) {
	var id *int64
	err := db.QueryRow(`SELECT active_style_id FROM processes WHERE id = ?`, processID).Scan(&id)
	if err != nil {
		return nil, err
	}
	return id, nil
}

// SetChangeoverAutoArm writes the process's CATID changeover_auto_arm mode,
// normalized to auto, prompt or off (empty or unknown is auto).
func SetChangeoverAutoArm(db *sql.DB, processID int64, mode string) error {
	_, err := db.Exec(`UPDATE processes SET changeover_auto_arm=? WHERE id=?`+liveProcessRow, domain.NormalizeChangeoverAutoArm(mode), processID)
	return err
}

// SetGroupID assigns a process to a group, or unassigns it (pass nil) back
// to "Ungrouped". Pure UI taxonomy: no engine or service decision reads
// group_id.
func SetGroupID(db *sql.DB, processID int64, groupID *int64) error {
	_, err := db.Exec(`UPDATE processes SET group_id=? WHERE id=?`+liveProcessRow, groupID, processID)
	return err
}

// SetFlowComposerEnabled opens or closes the HMI flow composer for a process;
// the Processes page flips it from its own control, apart from a name edit.
func SetFlowComposerEnabled(db *sql.DB, processID int64, enabled bool) error {
	_, err := db.Exec(`UPDATE processes SET flow_composer_enabled=? WHERE id=?`+liveProcessRow, enabled, processID)
	return err
}

// --- process nodes ---

const nodeSelect = `n.id, n.process_id, n.operator_station_id, n.core_node_name, n.code, n.name,
	n.sequence, n.enabled, n.created_at, n.updated_at, n.deleted_at,
	n.curtain_enabled, n.curtain_plc_name, n.curtain_tag_name, n.curtain_safe_value,
	COALESCE(s.name, ''), COALESCE(p.name, ''), lc.id, n.loader_window, n.derived`

// liveNodes is the WHERE fragment for "process_nodes that still exist as far as
// the plant is concerned". Applied to the LIST paths, which are pickers and
// board sources, and NOT to GetNode / GetNodeByCoreNodeName, which resolve an
// id or a name somebody already holds — the same split as liveStyles.
const liveNodes = ` n.deleted_at IS NULL`

// positionNodes is the WHERE fragment for "a person's position": a live row
// that is not a derived seat (Node.Derived). The readers of positions apply
// it (ListPositions, ListPositionsByProcess, the one-slot rule's
// LivePositionsOfOtherProcesses); the readers of seats do not.
const positionNodes = liveNodes + ` AND n.derived = 0`

// liveProcess is the WHERE fragment for "the node's process still exists", on
// nodeJoin's p. A node whose process row is gone or tombstoned is retired to
// the readers that resolve a Core node to a process node, whatever its own
// deleted_at says: it takes no landing or count (GetNodeByCoreNodeName) and
// refuses no save (LivePositionsOfOtherProcesses). The list paths (liveNodes)
// still list it: ListNodes, and ListNodesByStation for a station left behind.
// PIN: TestLanding_ANodeOfAGoneProcessReadsAsRetired
// PIN: TestOperatorStations_SetStationClaimedNodes_ANodeOfAGoneProcessDoesNotRefuse
const liveProcess = ` p.id IS NOT NULL AND p.deleted_at IS NULL`

// onAScreen is "the node is on a screen": its station row exists, on
// nodeJoin's s. GetNodeByCoreNodeNameForOrder ranks a window on a screen over
// one on no screen.
const onAScreen = `s.id IS NOT NULL AND s.deleted_at IS NULL`

const nodeJoin = `FROM process_nodes n
	LEFT JOIN operator_stations s ON s.id = n.operator_station_id
	LEFT JOIN processes p ON p.id = n.process_id
	LEFT JOIN line_counters lc ON lc.id = n.line_counter_id`

func scanNode(scanner interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var createdAt, updatedAt string
	var stationID sql.NullInt64
	var deletedAt sql.NullString
	var curtainSafe sql.NullBool
	var lineCounter sql.NullInt64
	err := scanner.Scan(
		&n.ID, &n.ProcessID, &stationID, &n.CoreNodeName, &n.Code, &n.Name,
		&n.Sequence, &n.Enabled, &createdAt, &updatedAt, &deletedAt,
		&n.CurtainEnabled, &n.CurtainPLCName, &n.CurtainTagName, &curtainSafe,
		&n.StationName, &n.ProcessName, &lineCounter, &n.LoaderWindow, &n.Derived,
	)
	if err != nil {
		return n, err
	}
	n.CreatedAt = helpers.ScanTime(createdAt)
	n.UpdatedAt = helpers.ScanTime(updatedAt)
	n.DeletedAt = helpers.ScanTimePtr(deletedAt)
	if curtainSafe.Valid {
		v := curtainSafe.Bool
		n.CurtainSafeValue = &v
	}
	if stationID.Valid {
		id := stationID.Int64
		n.OperatorStationID = &id
	}
	if lineCounter.Valid {
		id := lineCounter.Int64
		n.LineCounterID = &id
	}
	return n, nil
}

func scanNodes(rows helpers.RowScanner) ([]Node, error) {
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListNodes returns every LIVE process_nodes row, derived seats included: the
// readers of seats list here. A reader of positions lists ListPositions.
func ListNodes(db *sql.DB) ([]Node, error) {
	rows, err := db.Query(`SELECT ` + nodeSelect + ` ` + nodeJoin + ` WHERE` + liveNodes + ` ORDER BY n.process_id, n.sequence, n.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListNodesByProcess returns one process's live process_nodes rows, derived
// seats included (ListNodes).
func ListNodesByProcess(db DBTX, processID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+` WHERE n.process_id=? AND`+liveNodes+` ORDER BY n.sequence, n.name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListPositions is ListNodes without the derived seats: every live row a
// person put on a screen or on no screen, or a changeover's mint made. The
// readers of positions list here (positionNodes): what a person sees or picks
// is what it was before the seat derivation.
// PIN: TestBoard_AClaimOnlyBackPosition
func ListPositions(db *sql.DB) ([]Node, error) {
	rows, err := db.Query(`SELECT ` + nodeSelect + ` ` + nodeJoin + ` WHERE` + positionNodes + ` ORDER BY n.process_id, n.sequence, n.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListPositionsByProcess is ListNodesByProcess without the derived seats
// (ListPositions).
func ListPositionsByProcess(db *sql.DB, processID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+` WHERE n.process_id=? AND`+positionNodes+` ORDER BY n.sequence, n.name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListNodesByStation returns process_nodes rows for one operator_station.
func ListNodesByStation(db *sql.DB, stationID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+` WHERE n.operator_station_id=? AND`+liveNodes+` ORDER BY n.sequence, n.name`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListCurtainedNodes returns every LIVE process_nodes row whose curtain
// interlock is on, plant-wide.
func ListCurtainedNodes(db *sql.DB) ([]Node, error) {
	rows, err := db.Query(`SELECT ` + nodeSelect + ` ` + nodeJoin + ` WHERE n.curtain_enabled = 1 AND` + liveNodes + ` ORDER BY n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// GetNode returns one process_node row by id.
func GetNode(db *sql.DB, id int64) (*Node, error) {
	n, err := scanNode(db.QueryRow(`SELECT `+nodeSelect+` `+nodeJoin+` WHERE n.id=?`, id))
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// GetNodeByCoreNodeName returns the process_node a Core node name resolves to,
// for a caller that names no order (a UOP adjustment, a bin-epoch refresh, the
// changeover cancel's reseat, the unloader's own-window test). A name is unique
// on Core but not here (a shared loader window has a row per process), and an
// error would stop UOP tracking at a shared loader, so a row is chosen, not
// refused: live before retired; a node of the order's process
// (GetNodeByCoreNodeNameForOrder); a node on a screen (onAScreen); the lowest
// id. Live rows tied to the last rule are logged with their processes. A node
// of a gone process (liveProcess) never resolves, a name only retired rows
// carry resolves to one of them, and no row is sql.ErrNoRows. One statement.
// PIN: TestGetProcessNodeByCoreNodeName_IsStableWhenTheNameIsAmbiguous
// PIN: TestGetProcessNodeByCoreNodeName_PrefersTheLiveRow
// PIN: TestGetProcessNodeByCoreNodeName_MissStaysErrNoRows
// PIN: TestLanding_BindsAtTheProcessWhoseOrderItIs
// PIN: TestSharedWindow_TheReadersWithNoOrderTakeTheScreen
func GetNodeByCoreNodeName(db *sql.DB, coreNodeName string) (*Node, error) {
	return GetNodeByCoreNodeNameForOrder(db, coreNodeName, "")
}

// GetNodeByCoreNodeNameForOrder is GetNodeByCoreNodeName for a caller that
// names the order that brought it ("" for none): among the live rows, a node
// of the process whose order it is (the order's process node's process) wins
// first. An order this Edge does not hold, or one with no process node, names
// no process.
func GetNodeByCoreNodeNameForOrder(db *sql.DB, coreNodeName, orderUUID string) (*Node, error) {
	var order any // NULL for no order: no row is of it
	if orderUUID != "" {
		order = orderUUID
	}
	rows, err := db.Query(`SELECT `+nodeSelect+`,
		n.process_id IS (SELECT pn.process_id FROM orders o JOIN process_nodes pn ON pn.id = o.process_node_id
			WHERE o.uuid = ?2) AS of_order,
		`+onAScreen+` AS on_screen
		`+nodeJoin+`
		WHERE n.core_node_name = ?1 AND`+liveProcess+`
		ORDER BY n.deleted_at IS NOT NULL, of_order DESC, on_screen DESC, n.id`, coreNodeName, order)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		firstLive    *Node
		firstKey     [2]bool
		tied         []string // the live rows no rule tells from the first
		firstRetired *Node
	)
	for rows.Next() {
		var key [2]bool
		n, serr := scanNode(scanWith{rows, []any{&key[0], &key[1]}})
		if serr != nil {
			return nil, serr
		}
		switch {
		case n.DeletedAt != nil:
			if firstRetired == nil {
				node := n
				firstRetired = &node
			}
		case firstLive == nil:
			node := n
			firstLive, firstKey = &node, key
			tied = append(tied, fmt.Sprintf("process=%d node=%s", n.ProcessID, n.Name))
		case key == firstKey:
			tied = append(tied, fmt.Sprintf("process=%d node=%s", n.ProcessID, n.Name))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if firstLive != nil {
		if len(tied) > 1 {
			log.Printf("WARN: core node %q maps to %d LIVE process_node rows that neither an order of this Edge's "+
				"nor a screen tells apart (%s) — resolving to the lowest id, which is STABLE but arbitrary. "+
				"If the rows belong to different processes, some caller is getting a node it did not mean — "+
				"a UOP adjustment applied here is a count written to one process's slot on behalf of another's.",
				coreNodeName, len(tied), strings.Join(tied, "; "))
		}
		return firstLive, nil
	}
	// Retired rows only. The ErrNoRows contract holds when there is nothing
	// at all — the "not ours" answer resolveProjectionNode and the delivered
	// fallback both branch on.
	if firstRetired == nil {
		return nil, sql.ErrNoRows
	}
	return firstRetired, nil
}

// scanWith is a row that scans nodeSelect's columns into scanNode's
// destinations and the columns after them into tail.
type scanWith struct {
	row  interface{ Scan(...any) error }
	tail []any
}

func (s scanWith) Scan(dest ...any) error { return s.row.Scan(append(dest, s.tail...)...) }

// LivePositionsOfOtherProcesses maps each core_node_name a LIVE node of a live
// process other than excludeProcessID holds to that process's name: the first
// such row in ListNodes' order (process, sequence, name). The one-slot rule
// reads it (StationService.setPositions, StationService.DeriveSeats). A node
// of a gone process (liveProcess) holds nothing here, and neither does a
// derived seat (positionNodes): another process's claims naming a node do not
// refuse this process's screen.
// PIN: TestSeat_AnotherProcessesSaveIsNotRefused
// One statement.
func LivePositionsOfOtherProcesses(db *sql.DB, excludeProcessID int64) (map[string]string, error) {
	rows, err := db.Query(`SELECT n.core_node_name, p.name FROM process_nodes n
		LEFT JOIN processes p ON p.id = n.process_id
		WHERE n.process_id <> ? AND`+positionNodes+` AND`+liveProcess+`
		ORDER BY n.process_id, n.sequence, n.name`, excludeProcessID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]string{}
	for rows.Next() {
		var name, process string
		if err := rows.Scan(&name, &process); err != nil {
			return nil, err
		}
		if _, seen := held[name]; !seen {
			held[name] = process
		}
	}
	return held, rows.Err()
}

// NodesHoldingBin returns every process_nodes row whose seat holds binID,
// open (its active bin) or closed (stationlog.ClosedCartSQL: a produce RELEASE
// shipped its count), lowest id first: the pickup's question, a carrier lifted at a
// place leaving every seat there that holds it (Engine.leaveSeatsAtLift; the
// caller matches the place). Retired rows are included: the landing binds a
// retired row when no live row carries the name (GetNodeByCoreNodeName), so
// the lift that ends that stay must find it. More than one row is a carrier
// recorded at two places.
func NodesHoldingBin(db *sql.DB, binID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+`
		JOIN process_node_runtime_states rs ON rs.process_node_id = n.id
		WHERE (rs.active_bin_id = ?1 OR `+stationlog.ClosedCartSQL("rs")+` = ?1) ORDER BY n.id`, binID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// CreateNode inserts a process_node row, generating the code and
// sequence number when not supplied.
func CreateNode(db *sql.DB, in NodeInput) (int64, error) {
	in.CoreNodeName = strings.TrimSpace(in.CoreNodeName)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = in.CoreNodeName
	}
	if in.OperatorStationID != nil && *in.OperatorStationID <= 0 {
		in.OperatorStationID = nil
	}
	if in.Code == "" {
		code, err := generateNodeCode(db, in.ProcessID, in.CoreNodeName, in.Name)
		if err != nil {
			return 0, err
		}
		in.Code = code
	}
	if in.Sequence <= 0 {
		next, err := nextNodeSequence(db, in.ProcessID)
		if err != nil {
			return 0, err
		}
		in.Sequence = next
	}
	res, err := db.Exec(`INSERT INTO process_nodes (
		process_id, operator_station_id, core_node_name, code, name, sequence, enabled
	) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.ProcessID, in.OperatorStationID, in.CoreNodeName, in.Code, in.Name, in.Sequence, in.Enabled,
	)
	if err != nil {
		return 0, err
	}
	BumpNodeGeneration()
	return res.LastInsertId()
}

// AdoptDerivedNode writes CreateNode's input onto the process's derived seat
// at the input's node (Node.Derived), if it has one, and clears its mark:
// the code and sequence as CreateNode makes them when the input leaves them
// blank. Its runtime row (cart, count, pull side) stays the node's. adopted
// false, with no write, when the process has no derived seat there. A door
// that creates a person's row by name adopts first (ProcessService.CreateNode),
// so a create cannot collide with the one live row per process and node.
// PIN: TestCreateNode_AdoptsADerivedSeat
func AdoptDerivedNode(db *sql.DB, in NodeInput) (id int64, adopted bool, err error) {
	in.CoreNodeName = strings.TrimSpace(in.CoreNodeName)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = in.CoreNodeName
	}
	if in.OperatorStationID != nil && *in.OperatorStationID <= 0 {
		in.OperatorStationID = nil
	}
	switch err := db.QueryRow(`SELECT id FROM process_nodes
		WHERE process_id = ? AND core_node_name = ? AND deleted_at IS NULL AND derived = 1`,
		in.ProcessID, in.CoreNodeName).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	if in.Code == "" {
		if in.Code, err = generateNodeCode(db, in.ProcessID, in.CoreNodeName, in.Name); err != nil {
			return 0, false, err
		}
	}
	if in.Sequence <= 0 {
		if in.Sequence, err = nextNodeSequence(db, in.ProcessID); err != nil {
			return 0, false, err
		}
	}
	if _, err := db.Exec(`UPDATE process_nodes SET operator_station_id = ?, code = ?, name = ?, sequence = ?,
		enabled = ?, derived = 0, updated_at = datetime('now') WHERE id = ?`,
		in.OperatorStationID, in.Code, in.Name, in.Sequence, in.Enabled, id); err != nil {
		return 0, false, err
	}
	BumpNodeGeneration()
	return id, true, nil
}

// UpdateNode modifies an existing process_node row, falling back to
// the existing code/sequence when the input leaves them blank.
func UpdateNode(db *sql.DB, id int64, in NodeInput) error {
	existing, err := GetNode(db, id)
	if err != nil {
		return err
	}
	in.CoreNodeName = strings.TrimSpace(in.CoreNodeName)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = in.CoreNodeName
	}
	if in.OperatorStationID != nil && *in.OperatorStationID <= 0 {
		in.OperatorStationID = nil
	}
	if in.Code == "" {
		in.Code = existing.Code
	}
	if in.Sequence <= 0 {
		in.Sequence = existing.Sequence
	}
	_, err = db.Exec(`UPDATE process_nodes SET
		process_id=?, operator_station_id=?, core_node_name=?, code=?, name=?,
		sequence=?, enabled=?, updated_at=datetime('now')
		WHERE id=?`,
		in.ProcessID, in.OperatorStationID, in.CoreNodeName, in.Code, in.Name,
		in.Sequence, in.Enabled, id,
	)
	if err == nil {
		BumpNodeGeneration()
	}
	return err
}

// ErrCurtainPolarityUnset refuses an enabled curtain interlock whose release
// value was never chosen. See domain.Node.CurtainSafeValue.
var ErrCurtainPolarityUnset = errors.New("choose which curtain tag value allows the release (TRUE or FALSE) before enabling the curtain interlock")

// ErrCurtainPointersMissing refuses an enabled curtain interlock with no PLC
// or tag to read: the gate would refuse every release at the node.
var ErrCurtainPointersMissing = errors.New("a PLC name and a tag name are required when the curtain interlock is enabled")

// MarkLoaderWindows sets loader_window on the given process_nodes rows: a
// Core loader holds each one's node as a window or a home
// (StationService.TakeLoaders decides which). It only ever sets the
// mark, so a window Core later removes is still known as one. One statement;
// no ids, no statement.
func MarkLoaderWindows(db *sql.DB, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	_, err := db.Exec(`UPDATE process_nodes SET loader_window = 1 WHERE loader_window = 0 AND id IN (`+
		strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")+`)`, args...)
	return err
}

// SetNodeCurtain writes one node's FG light-curtain interlock settings. A
// targeted UPDATE of the four curtain columns, so the general UpdateNode
// (whose NodeInput knows nothing of them) cannot clear them on a rename.
//
// THE REFUSALS LIVE HERE, not only in the service, because this is the one
// statement that writes the columns: an enabled interlock needs both
// pointers and an explicit polarity, and no caller gets to store one
// without. A disabled interlock stores whatever it is given, so switching
// it off keeps the pointers and the polarity for the next switch-on.
func SetNodeCurtain(db *sql.DB, id int64, enabled bool, plcName, tagName string, safeValue *bool) error {
	if enabled && (plcName == "" || tagName == "") {
		return ErrCurtainPointersMissing
	}
	if enabled && safeValue == nil {
		return ErrCurtainPolarityUnset
	}
	var safe sql.NullBool
	if safeValue != nil {
		safe = sql.NullBool{Bool: *safeValue, Valid: true}
	}
	res, err := db.Exec(`UPDATE process_nodes SET curtain_enabled=?, curtain_plc_name=?, curtain_tag_name=?,
		curtain_safe_value=?, updated_at=datetime('now') WHERE id=?`,
		enabled, plcName, tagName, safe, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	BumpNodeGeneration()
	return nil
}

// DeleteNode retires a process_node: in one transaction it sets deleted_at,
// deletes the node's runtime row (stale runtime state for a node nobody can
// address shows as a phantom badge), its keeper rows (a hold at a position
// nobody can restart) and its lineside piles (stock at a retired cell is a
// number Core would mirror with no place to put it). A
// runtime row with a cart bound is kept, the cart's pointer and count with it,
// so the lift should still flush the count and leave the seat
// (Engine.leaveSeatsAtLift finds the seats by bin, retired or not). The node
// row stays because changeover history names it; why, with the process
// delete's other children, is docs/data-model.md, "Deleting on the Edge".
// PIN: TestRetireNode_DeletesThePileRowsAndKeepsTheNode, TestRetireNode_ACartBound
func DeleteNode(db *sql.DB, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE process_nodes SET deleted_at = datetime('now'), updated_at = datetime('now')
		WHERE id=? AND deleted_at IS NULL`, id); err != nil {
		return err
	}
	seat, err := oneRow(tx.Exec(`DELETE FROM process_node_runtime_states WHERE process_node_id = ? AND active_bin_id IS NULL`,
		id))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM keeper_states WHERE process_node_id = ?`, id); err != nil {
		return err
	}
	if seat {
		if _, err := stationlog.AppendSeat(tx, stationlog.KindSeatDeleted, id, stationlog.Change{Seat: id, Reason: "node retired"}); err != nil {
			return err
		}
	}
	piles, err := tx.Query(`DELETE FROM node_lineside_bucket WHERE node_id = ? RETURNING payload_code, qty`, id)
	if err != nil {
		return err
	}
	var offs []stationlog.Change
	for piles.Next() {
		c := stationlog.Change{Seat: id, Reason: "node retired"}
		if err := piles.Scan(&c.Part, &c.Parts); err != nil {
			piles.Close()
			return err
		}
		offs = append(offs, c)
	}
	piles.Close()
	if err := piles.Err(); err != nil {
		return err
	}
	for _, c := range offs {
		if _, err := stationlog.AppendSeat(tx, stationlog.KindWriteOff, id, c); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	BumpNodeGeneration()
	return nil
}

func nextNodeSequence(db *sql.DB, processID int64) (int, error) {
	var maxSeq sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(sequence) FROM process_nodes WHERE process_id=?`, processID).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if !maxSeq.Valid {
		return 1, nil
	}
	return int(maxSeq.Int64) + 1, nil
}

func generateNodeCode(db *sql.DB, processID int64, coreNodeName, name string) (string, error) {
	base := helpers.SlugName(coreNodeName, "")
	if base == "" {
		base = helpers.SlugName(name, "")
	}
	return helpers.GenerateUniqueCode(db, "process_nodes", "process_id", processID, base, "node")
}

// --- process node runtime states ---

// closedCart is a runtime row's closed cart in its writes' guards, read from
// the log (runtimeSelect reads it for ClosedBinID under its alias).
var closedCart = stationlog.ClosedCartSQL("process_node_runtime_states")

// runtimeSelect is a runtime row and its position's auto-reorder keeper row
// (RuntimeState.AutoReorder), in one statement: the sweep's batched read
// carries the hold it decides on.
var runtimeSelect = `SELECT r.id, r.process_node_id, active_claim_id, active_bin_id, active_bin_epoch, lineside_payload_code,
		lineside_payload_known, lineside_source, lineside_at, remaining_uop_cached,
		pending_uop_delta, pending_uop_payload, hold_stopped, ` + keeperCols + `,
		active_order_id, staged_order_id, active_pull, updated_at, ` + stationlog.ClosedCartSQL("r") + `, placed_seq, told_seq
		FROM process_node_runtime_states r
		LEFT JOIN keeper_states k ON k.process_node_id = r.process_node_id AND k.keeper = '` + string(domain.KeeperAutoReorder) + `'`

func scanRuntime(scanner interface{ Scan(...any) error }) (RuntimeState, error) {
	var r RuntimeState
	var updatedAt, linesideAt string
	var ks keeperScan
	err := scanner.Scan(&r.ID, &r.ProcessNodeID, &r.ActiveClaimID, &r.ActiveBinID, &r.ActiveBinEpoch,
		&r.LinesidePayloadCode, &r.LinesidePayloadKnown, &r.LinesideSource, &linesideAt, &r.RemainingUOPCached,
		&r.PendingUOPDelta, &r.PendingUOPPayload, &r.HoldStopped,
		&ks.held, &ks.at, &ks.by, &ks.why, &ks.restarted, &r.ActiveOrderID, &r.StagedOrderID, &r.ActivePull, &updatedAt,
		&r.ClosedBinID, &r.PlacedSeq, &r.ToldSeq)
	if err != nil {
		return r, err
	}
	r.UpdatedAt = helpers.ScanTime(updatedAt)
	r.LinesideAt = helpers.ScanTime(linesideAt)
	r.AutoReorder = ks.state()
	return r, nil
}

// MaxToldSeq is the highest told stamp (told_seq, TellSeats) any seat holds,
// or a placed_seq above it, 0 for none: what the heartbeat names from Start
// (engine PlacedSeqHigh). A bind's stamp is told before it (the engine's
// landCarrier), so placed_seq should matter only as the floor a failed tell
// leaves.
// PIN: TestPlacedSeqHigh_IsTheHighestToldStamp
func MaxToldSeq(db *sql.DB) (int64, error) {
	var high int64
	err := db.QueryRow(`SELECT COALESCE(MAX(MAX(COALESCE(told_seq, 0), COALESCE(placed_seq, 0))), 0)
		FROM process_node_runtime_states`).Scan(&high)
	return high, err
}

// SeatStamp is a seat as it stood when its counter stopped: its told stamp
// (told_seq, nil for none), its cart (active_bin_id, 0 for none) and the
// cart's count (remaining_uop_cached).
type SeatStamp struct {
	Told  *int64
	Cart  int64
	Count int
}

// SeatStamps is every seat's SeatStamp, by process_node_id: what a catch-up's
// draws carry from the stop or the start (engine catchUpTolds). A seat absent
// was made after it.
type SeatStamps map[int64]SeatStamp

// ToldStamps is every seat's SeatStamp as it stands, one statement. A
// catch-up's draws carry the stamps their seat had when the counter stopped
// (engine noteCountStop).
func ToldStamps(db DBTX) (SeatStamps, error) {
	rows, err := db.Query(`SELECT process_node_id, told_seq, COALESCE(active_bin_id, 0), remaining_uop_cached
		FROM process_node_runtime_states`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := SeatStamps{}
	for rows.Next() {
		var id int64
		var told sql.NullInt64
		var s SeatStamp
		if err := rows.Scan(&id, &told, &s.Cart, &s.Count); err != nil {
			return nil, err
		}
		if told.Valid {
			v := told.Int64
			s.Told = &v
		}
		out[id] = s
	}
	return out, rows.Err()
}

// RuntimesForNodes returns the existing runtime rows for a set of
// process_nodes in one query, keyed by process_node_id; a node with no row is
// absent. It is EnsureRuntime's read half without the insert, so a caller
// walking a node set pays one SELECT, not one per node (store.Open sets
// SetMaxOpenConns(1)). A caller standing in for EnsureRuntime ensures the ids
// that come back missing; one standing in for GetRuntime skips them.
func RuntimesForNodes(db DBTX, processNodeIDs []int64) (map[int64]*RuntimeState, error) {
	out := map[int64]*RuntimeState{}
	if len(processNodeIDs) == 0 {
		return out, nil
	}
	seen := make(map[int64]bool, len(processNodeIDs))
	args := make([]any, 0, len(processNodeIDs))
	var placeholders strings.Builder
	for _, id := range processNodeIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if placeholders.Len() > 0 {
			placeholders.WriteByte(',')
		}
		placeholders.WriteByte('?')
		args = append(args, id)
	}
	rows, err := db.Query(runtimeSelect+` WHERE r.process_node_id IN (`+placeholders.String()+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRuntime(rows)
		if err != nil {
			return nil, err
		}
		state := r
		out[r.ProcessNodeID] = &state
	}
	return out, rows.Err()
}

// EnsureRuntime returns the runtime row for a process_node, inserting a fresh
// one when none exists; INSERT OR IGNORE keeps concurrent callers (the tick,
// an HMI handler, the station service) from racing. The line's auto-reorder
// switch is the line's setting (Process.AutoReorderOff), so a fresh row copies
// nothing of it.
func EnsureRuntime(db *sql.DB, processNodeID int64) (*RuntimeState, error) {
	if r, err := GetRuntime(db, processNodeID); err == nil {
		return r, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if _, err := EnsureRuntimeRow(db, processNodeID, true); err != nil {
		return nil, err
	}
	return GetRuntime(db, processNodeID)
}

// writeEnsureRuntimeRow is EnsureRuntime's insert, for a caller in a transaction
// or one that needs no row back: one INSERT OR IGNORE of a node that exists.
// activePull is the new row's pull side; an existing row is left as it is.
// Every writer of a fresh seat row inserts through here (EnsureRuntime,
// InsertSeat, ChangeoverService.Create, StationService.ensureSeat).
func writeEnsureRuntimeRow(ex DBTX, processNodeID int64, activePull bool) (bool, error) {
	return oneRow(ex.Exec(`INSERT OR IGNORE INTO process_node_runtime_states (process_node_id, active_pull)
		SELECT pn.id, ? FROM process_nodes pn WHERE pn.id = ?`, activePull, processNodeID))
}

// GetRuntime returns the runtime row for a process_node.
func GetRuntime(db DBTX, processNodeID int64) (*RuntimeState, error) {
	r, err := scanRuntime(db.QueryRow(runtimeSelect+` WHERE r.process_node_id=?`, processNodeID))
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// SetRuntime writes the active claim and the cached count on a runtime row,
// leaving the bin pointer alone (SetRuntimeWithBin writes all three). No
// production caller; test fixtures seed runtime rows with it.
func SetRuntime(db *sql.DB, processNodeID int64, activeClaimID *int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, remaining_uop_cached=?, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeClaimID, remainingUOPCached, processNodeID)
	return err
}

// SetRuntimeClaim points the runtime row at a claim and writes nothing else.
// A claim change does not write the count: the count belongs to the carrier,
// and a count read earlier and written back with the claim would erase a tick
// that landed in between.
// PIN: TestPinH_ClaimAdvanceLeavesTheCount
// PIN: TestPinH_ClaimAdvanceStatementWritesNoCount
func SetRuntimeClaim(db DBTX, processNodeID int64, activeClaimID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeClaimID, processNodeID)
	return err
}

// writeRuntimeClaimCountAndEpoch writes active_claim_id and
// remaining_uop_cached and moves the stamp forward (epochAssignForBoundBin)
// for binID, the carrier Core named, leaving the bin pointer alone: a count
// Core made with its new stamp (a clear's zero, an unfenced Record Count;
// engine setSeatCountLocked). It lands while binID is bound, by the bin and
// not the epoch (a clear for reuse is the same carrier's next generation), or,
// when the act read the seat with no cart (read), while it holds none as read.
// Its count row ends the seat's closed cart when it names it: the count is
// open again, and the cart binds by Core's broadcast of the count, as at an
// empty seat. landed is false otherwise: nothing is written.
// PIN: TestClearBin_TheZeroLandsOnlyOnTheClearedCarrier, TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
func writeRuntimeClaimCountAndEpoch(db DBTX, read Carrier, activeClaimID *int64, remainingUOPCached int, binID, deltaEpoch int64) (landed bool, err error) {
	readNone := boolInt(read.binID == nil)
	args := []any{activeClaimID, remainingUOPCached}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, read.nodeID, binID, readNone, read.epoch)
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, remaining_uop_cached=?, `+epochAssignForBoundBin+`, updated_at=datetime('now')
		WHERE process_node_id=? AND (active_bin_id=? OR (?=1 AND active_bin_id IS NULL AND active_bin_epoch=?))`, args...))
}

// writeCountFromCore writes Core's count, the claim and Core's stamp (forward
// only) for binID, the carrier Core named, only while it is the one bound
// here; it moves no pointer. landed is false when another carrier, or none, is bound: nothing is written. db is a DBTX
// so a person's count shares a transaction with the hold it clears.
// PIN: TestUOPAdjustment_CoresCountBindsNothing, TestUOPAdjustment_OlderCoreKeepsItsEpoch
func writeCountFromCore(db DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOPCached int) (landed bool, err error) {
	args := []any{activeClaimID}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, remainingUOPCached, processNodeID, binID)
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, `+epochAssignOnBind+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id=?`, args...))
}

// RefreshEpoch moves the stamp of binID forward to deltaEpoch, and writes
// nothing else, only while binID is the one bound here and its stamp is
// older (HandleBinEpochRefresh, and the seat repair's compare). landed is
// false otherwise: another carrier or none bound, or a stamp already as new.
// PIN: TestBinEpochRefresh_RebindsNothing, TestBinEpochRefresh_NeverWalksTheStampBackwards
func RefreshEpoch(db *sql.DB, processNodeID, binID, deltaEpoch int64) (landed bool, err error) {
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET active_bin_epoch=?, updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id=? AND active_bin_epoch<?`,
		deltaEpoch, processNodeID, binID, deltaEpoch))
}

// SetRuntimeWithBin writes active_claim_id, active_bin_id and
// remaining_uop_cached in one statement. No production caller; test fixtures
// seed runtime rows with it. It writes no lineside identity: that goes through
// the engine's doorway (Engine.recordLinesideCarrier), which names who said it.
func SetRuntimeWithBin(db *sql.DB, processNodeID int64, activeClaimID, activeBinID *int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeClaimID, activeBinID, remainingUOPCached, processNodeID)
	return err
}

// epochAssignOnBind is the active_bin_epoch rule for a statement that binds a
// carrier (writes active_bin_id). The column copies Core's bins.delta_epoch,
// the generation Core uses to discard a bin's previous life's counts, and
// Core's messages can arrive out of order (one the broker goes on refusing
// stays pending while the ones behind it go). So for the same bin the stamp only moves
// forward, and a different bin binds at any stamp (each bin counts its own
// generations). The rule guards the column: an older stamp still lands its
// count and pointer. Right-hand columns read the row before the write, so
// active_bin_id is the bin that was bound. Three bind parameters (epochArgs).
// PIN: TestActiveBinEpoch_NeverGoesBackwardForTheSameBin
// PIN: TestActiveBinEpoch_ADifferentBinBindsAtAnyEpoch
const epochAssignOnBind = `active_bin_epoch=CASE
			WHEN active_bin_id IS ? AND active_bin_epoch > ? THEN active_bin_epoch
			ELSE ? END`

// epochAssignForBoundBin is the rule for a statement that does not move the
// bin pointer: the stamp names a carrier and lands only if that carrier is the
// one bound, and then only forward; otherwise the column keeps what it has. A
// stamp-only write is about the carrier held, so a stamp for another carrier
// would put one carrier's generation on another's counts. Three bind
// parameters (epochArgs).
// PIN: TestClearBin_IgnoresTheEpochWhenADifferentCarrierIsBound
const epochAssignForBoundBin = `active_bin_epoch=CASE
			WHEN active_bin_id IS ? AND active_bin_epoch < ? THEN ?
			ELSE active_bin_epoch END`

// rememberDepartedBin rides every statement that writes active_bin_id but
// LeaveSeat (which writes its own variant): last_bin_id / last_bin_epoch
// become the bin the slot held before the write, at its stamp (right-hand
// columns read the row as it was); an already-empty slot keeps what it had.
// Its writer's bind row ends a closed cart (RuntimeState.ClosedBinID, through
// stationlog.AppendSeat): a pointer write is another stay at the seat, or the
// closed cart bound again. No bind parameters, no statement of its own. The departed guards of
// BindEmptySlotUnlessDeparted and BindLanding read it.
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
const rememberDepartedBin = `last_bin_id=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_id ELSE last_bin_id END,
		last_bin_epoch=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_epoch ELSE last_bin_epoch END`

// epochArgs supplies either rule's three bind parameters: the bin the write
// is for, then the incoming stamp twice (once to compare, once to store).
func epochArgs(activeBinID any, deltaEpoch int64) []any {
	return []any{activeBinID, deltaEpoch, deltaEpoch}
}

// SetRuntimeWithBinAndEpoch is SetRuntimeWithBin that also writes the epoch
// (under epochAssignOnBind), by the node alone. Test fixtures seed a seat
// with it; a LOAD writes the same columns through SetRuntimeForLoad.
func SetRuntimeWithBinAndEpoch(db DBTX, processNodeID int64, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOPCached int) error {
	args := []any{activeClaimID, activeBinID}
	args = append(args, epochArgs(activeBinID, deltaEpoch)...)
	args = append(args, remainingUOPCached, processNodeID)
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`, args...)
	return err
}

// writeRuntimeForLoad writes a LOAD's claim, carrier, stamp (epochAssignOnBind)
// and Core's count in one statement. A LOAD naming its carrier binds it
// whatever the seat holds: Core loaded the carrier the tap read in its bins
// table and refuses the LOAD when that changed. One naming none (activeBinID
// nil, from a Core whose reply predates the bin) is a clear, so it lands only
// while the seat holds the cart the tap read (read, by the bin, including
// none); landed is false otherwise and nothing is written. It leaves
// hold_stopped alone: the hand load lifts the stop in its own transaction
// (LiftSeatStop), which db, a DBTX, shares.
// PIN: TestLoadBin_ALoadNamingNoBinWritesOnlyOverTheCartTheTapRead
func writeRuntimeForLoad(db DBTX, read Carrier, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOPCached int) (landed bool, err error) {
	args := []any{activeClaimID, activeBinID}
	args = append(args, epochArgs(activeBinID, deltaEpoch)...)
	args = append(args, remainingUOPCached, read.nodeID, activeBinID, read.binID)
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=? AND (? IS NOT NULL OR active_bin_id IS ?)`, args...))
}

// writeBindEmptySlotUnlessDeparted is SetRuntimeWithBinAndEpoch for a bind into a
// slot the caller read as empty, landing only while it is still empty. It is
// refused when binID last left this slot at the count's stamp or a newer one
// (last_bin_id, last_bin_epoch): the word that the cart left ends that stay, so
// a count of that load (a copy redelivered after the pickup, a late
// correction) binds nothing. A different bin, or the same bin at a newer stamp (Core's
// count for its next life, as after a produce RELEASE's ingest), binds. Both
// refusals are the bind's WHERE; a bind that lands clears hold_stopped. It
// reports whether it landed; db is a DBTX so a person's count that binds over a
// pile drops it in the same transaction (engine bindEndingHold).
// PIN: TestEmptySlotBind_RefusesADepartedCarriersOldStamp, TestUOPAdjustment_AStagedBindDisplacesNoCart
// PIN: TestEmptySlotBind_TheCarrierThatLeftIsNotBoundAtTheStampItLeftAt, TestRunTwice_EveryInboundKey
func writeBindEmptySlotUnlessDeparted(db DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOPCached int) (bool, error) {
	args := []any{activeClaimID, binID}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, remainingUOPCached, processNodeID, binID, deltaEpoch)
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, remaining_uop_cached=?,
		hold_stopped=0, updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id IS NULL
		  AND NOT (last_bin_id IS ? AND last_bin_epoch >= ?)`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// LandingBind is one landing's bind: the carrier Core placed at this seat, its
// count and generation, and its placement stamp.
//
// PlacedSeq nil is a bind with no stamp: it lands only into an empty slot or
// onto the same bin, never over a different carrier. A stamped landing ignores
// that: the stamp decides.
type LandingBind struct {
	BinID     int64
	Epoch     int64
	Count     int
	PlacedSeq *int64
	// Repair is a seat repair's bind (protocol.BinLanded.Repair): what the
	// asking seat held. It lands only while the seat holds exactly that, the
	// open cart, the closed cart and the stamp, none included, and may then
	// replace the open cart, or the closed cart with another (never with
	// itself: TestRepairLanding_NeverOpensTheSeatsClosedCart). Its PlacedSeq is the stamp of the placement that
	// put the cart there, nil where Core had none (placed_seq then stays as it
	// is); it lands onto a placed_seq equal to it as well as a lower one, so a
	// move Core stamped after that placement still outranks it.
	// PIN: TestRepairLanding_NeverOutranksAMove, TestRepairLanding_BindsOnlyOverWhatTheAskSaw, TestRepairLanding_ASeatEmptiedByALoadNamingNoCartIsReboundToTheSameCart
	Repair *protocol.SeatSaw
	// Told is the seat's told stamp as the landing's word read it before
	// telling its own (Engine.landCarrier's read under the count lock), nil
	// for none: the landing tells the seats first, in the bind's transaction,
	// so the column no longer holds it. It decides the keep-or-take for the
	// cart the seat holds (takesCoresCount).
	Told *int64
	// By names the word that bound, for the bind row (the landing and its
	// order, a seat repair).
	By string
}

// takesCoresCount reports whether a landing of the cart a seat holds binds
// Core's count over the seat's own by the stamps: its placement stamp (none:
// 0) is above the told stamp the seat held before the landing's word (none:
// 0). At an equal stamp or a lower one the seat keeps its own count. The
// generation does not decide it; writeBindLanding reads it
// only as the load's identity, so a landing of an older load never binds its
// count over a newer one.
// PIN: TestLanding_TheSameCartTakesCoresCountOnlyAboveTheToldStamp, TestUOPAdjustmentEpoch_BoundSiteNeverGoesBackward
func takesCoresCount(l LandingBind) bool {
	var seq, told int64
	if l.PlacedSeq != nil {
		seq = *l.PlacedSeq
	}
	if l.Told != nil {
		told = *l.Told
	}
	return seq > told
}

// writeBindLanding is the landing's bind, one statement whose WHERE refuses a
// stamped landing not newer than the seat's placed_seq (a repair's, only one
// older), the carrier that last left this empty slot at a newer generation, an
// unstamped bind onto another carrier but a repair's (l.Repair), a repair over
// anything but what its ask saw, and a repair of the cart the seat holds
// closed, whatever Core's copy of the log has applied. It writes the pointer,
// the generation (epochAssignOnBind) and, stamped, placed_seq (its one writer).
// The bin the seat holds keeps its count unless takesCoresCount, of a load not older; hold_stopped stays for it only.
// The claim stays; Engine.recordLinesideCarrier writes the identity.
// PIN: TestPinH4_RedeliveredLandingKeepsTheTicks, TestLanding_TheSameCartTakesCoresCountOnlyAboveTheToldStamp
// PIN: TestUOPAdjustmentEpoch_BoundSiteNeverGoesBackward
func writeBindLanding(db DBTX, processNodeID int64, l LandingBind) (landed, activePull bool, err error) {
	var seq any
	if l.PlacedSeq != nil {
		seq = *l.PlacedSeq
	}
	take := 0
	if takesCoresCount(l) {
		take = 1
	}
	repair, sawOpen, sawClosed, sawSeq := sawArgs(l.Repair)
	args := []any{
		// remaining_uop_cached: kept for the same bin unless take, but over a
		// newer load.
		l.BinID, take, l.Epoch, l.Count,
		// hold_stopped: kept for the same bin, cleared by another carrier.
		l.BinID,
		l.BinID,
	}
	args = append(args, epochArgs(l.BinID, l.Epoch)...)
	args = append(args, seq, seq,
		processNodeID,
		seq, seq, repair, seq,
		repair, seq, l.BinID,
		repair, sawOpen, sawClosed, sawSeq, sawClosed, l.BinID,
		l.BinID, l.Epoch)
	err = db.QueryRow(`UPDATE process_node_runtime_states SET
		remaining_uop_cached=CASE WHEN active_bin_id IS ? AND (? = 0 OR active_bin_epoch > ?) THEN remaining_uop_cached ELSE ? END,
		hold_stopped=CASE WHEN active_bin_id IS ? THEN hold_stopped ELSE 0 END,
		active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`,
		placed_seq=CASE WHEN ? IS NULL THEN placed_seq ELSE ? END,
		updated_at=datetime('now')
		WHERE process_node_id=?
		  AND (? IS NULL OR placed_seq IS NULL OR placed_seq < ? OR (? = 1 AND placed_seq = ?))
		  AND (? = 1 OR ? IS NOT NULL OR active_bin_id IS NULL OR active_bin_id = ?)
		  AND (? = 0 OR (active_bin_id IS ? AND `+closedCart+` IS ? AND placed_seq IS ? AND ? IS NOT ?))
		  AND NOT (active_bin_id IS NULL AND last_bin_id IS ? AND last_bin_epoch > ?)
		RETURNING active_pull`, args...).Scan(&activePull)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, activePull, nil
}

// sawArgs is a seat's saw (protocol.SeatSaw) as a statement's guard binds it:
// 1 with the open cart, the closed cart and the stamp, each NULL for none, or
// 0 and NULLs for no saw.
func sawArgs(saw *protocol.SeatSaw) (guarded int, open, closed, seq any) {
	if saw == nil {
		return 0, nil, nil, nil
	}
	if saw.BinID != 0 {
		open = saw.BinID
	}
	if saw.ClosedBinID != 0 {
		closed = saw.ClosedBinID
	}
	if saw.PlacedSeq != nil {
		seq = *saw.PlacedSeq
	}
	return 1, open, closed, seq
}

// SetActiveBinID writes only the active_bin_id pointer on a runtime
// row, leaving the claim, UOP, and order pointers untouched. NO PRODUCTION
// CALLER: a cart leaves through the engine's leaveSeat (LeaveSeat), which
// clears the count with the pointer, and a cart binds through the landing and
// bind writers. Test fixtures bind and clear a seat with it.
func SetActiveBinID(db *sql.DB, processNodeID int64, activeBinID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=?, `+rememberDepartedBin+`, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeBinID, processNodeID)
	return err
}

// ClearActiveBinAndCount clears active_bin_id and zeroes remaining_uop_cached
// in one statement, whatever is bound, leaving the claim and
// the order pointers alone. Test fixtures only (store
// ClearProcessNodeActiveBinAndCount): a cart leaves a seat in production
// through LeaveSeat, which names the cart. wasBound reports whether a carrier
// was bound; an already-empty seat takes a second statement that zeroes its
// count. A closed cart stays: it ends by a row (EndClosedCart).
func ClearActiveBinAndCount(db *sql.DB, processNodeID int64) (wasBound bool, err error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=NULL, `+rememberDepartedBin+`, remaining_uop_cached=0,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id IS NOT NULL`,
		processNodeID)
	if bound, err := oneRow(res, err); err != nil || bound {
		return bound, err
	}
	_, err = db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=0,
		updated_at=datetime('now') WHERE process_node_id=?`, processNodeID)
	return false, err
}

// Leave is what a cart leaving a seat names (LeaveSeat): the cart the act
// read bound (BinID; nil: none), and what the leave carries. EndedSeq is the
// placement stamp of the move that ended the stay (a Released's or a pickup's
// PlacedSeq; 0: none). PickupEpoch is the cart's generation as Core's pickup
// names it (0: none): a seat that missed a load's word remembers the newer
// one. Close is the produce RELEASE's leave: the cart's count is shipped and
// closed, and the cart has not left, so the seat keeps it as its closed cart
// (RuntimeState.ClosedBinID); its row is the RELEASE's (Release, a KindRelease
// row), not a leave row.
type Leave struct {
	BinID       *int64
	EndedSeq    int64
	PickupEpoch int64
	Close       bool
	// Release is a Close leave's row: the RELEASE's count, settings, outcome
	// and declaration, its seat, cart and Close set by LeaveSeat.
	Release stationlog.Release
	// Saw, when set, is what the act read beside BinID (a seat repair's or a
	// reseat's ask): the leave lands only while the seat's closed cart and
	// placed_seq are still exactly the read's, so a cart that landed again
	// since, the same cart included, keeps its seat.
	// PIN: TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw
	Saw *protocol.SeatSaw
	// By names the act that let the cart go, for the leave row.
	By string
}

// writeLeaveSeat is the one statement a cart leaves a seat by: the pointer goes,
// the count is zeroed, last_bin_id / last_bin_epoch
// remember the cart and max(its stamp, l.PickupEpoch); the claim and the order
// pointers stay. Its row (LeaveSeat) keeps the cart closed for a Close leave
// and ends a closed cart for any other. It lands only while the seat holds l.BinID (none: only
// while still empty), by the bin and not the epoch; with l.EndedSeq, not on a
// seat bound at a newer placement stamp; with l.Saw, only while its closed
// cart and stamp are the read's. left is false otherwise: nothing is written.
// db is a DBTX: the produce RELEASE closes its cart in the shipping transaction.
// PIN: TestCarrierLeftIfBound_ALandingInTheWindowStands, TestBinPickedUp_ACartLandedSinceTheReadIsNotLeft
// PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain, TestCarrierLeft_TheProduceReleaseLeavesOnlyTheCartItRead
// PIN: TestEmptySlotGuard_CostsNoStatement, TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
func writeLeaveSeat(db DBTX, processNodeID int64, l Leave) (left bool, err error) {
	saw, _, sawClosed, sawSeq := sawArgs(l.Saw)
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET
		last_bin_id=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_id ELSE last_bin_id END,
		last_bin_epoch=CASE WHEN active_bin_id IS NOT NULL THEN MAX(active_bin_epoch, ?) ELSE last_bin_epoch END,
		active_bin_id=NULL, remaining_uop_cached=0,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id IS ?
		  AND (? = 0 OR placed_seq IS NULL OR placed_seq <= ?)
		  AND (? = 0 OR (`+closedCart+` IS ? AND placed_seq IS ?))`,
		l.PickupEpoch, processNodeID, l.BinID, l.EndedSeq, l.EndedSeq,
		saw, sawClosed, sawSeq))
}

// writeEndClosedCart is the guard of a closed cart's end (EndClosedCart): the
// lift of binID, or Core's Released naming it, which its leave row ends. It
// lands (writing updated_at alone) only while the seat still holds binID
// closed and no cart open, and, with endedSeq, not on a seat bound at a newer
// placement stamp (a late lift of an earlier stay). ended is false otherwise:
// nothing is written.
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
func writeEndClosedCart(db DBTX, processNodeID, binID, endedSeq int64) (ended bool, err error) {
	return oneRow(db.Exec(`UPDATE process_node_runtime_states SET updated_at=datetime('now')
		WHERE process_node_id=? AND `+closedCart+`=? AND active_bin_id IS NULL
		  AND (? = 0 OR placed_seq IS NULL OR placed_seq <= ?)`,
		processNodeID, binID, endedSeq, endedSeq))
}

// writeTellSeats is a cart word's one statement on the told stamp (told_seq): it
// moves the told stamp of every seat at coreNode, a runtime row of any
// process_nodes row of that name, up to seq, the placement stamp the word
// carries, whatever cart each seat holds, and never down. A seq of 0 or below
// is a word with no stamp (an older Core's, a repair at a node with no
// placement): no statement, and a seat with no told stamp keeps none. moved
// reports whether any seat's stamp rose. updated_at is left alone: the stamp
// is not a change to the seat's cart or count. Not placed_seq, which only
// BindLanding writes.
// PIN: TestToldStamp_APickupAndARetireOfAnotherCartMoveIt, TestToldStamp_OutOfOrderWordsLeaveTheHigher
// PIN: TestToldStamp_TwoSeatsOnOneNodeBothMove, TestToldStamp_NeitherAFeedRowNorAnUnstampedWordMovesIt
func writeTellSeats(db DBTX, coreNode string, seq int64) (moved bool, err error) {
	if seq <= 0 {
		return false, nil
	}
	res, err := db.Exec(`UPDATE process_node_runtime_states SET told_seq=?
		WHERE (told_seq IS NULL OR told_seq < ?)
		  AND process_node_id IN (SELECT id FROM process_nodes WHERE core_node_name=?)`,
		seq, seq, coreNode)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetActiveBinIDAndEpoch writes active_bin_id and active_bin_epoch
// together without touching claim or count. Its caller is BindActiveBin (L1
// retrieve confirm at a loader, epoch from Core's LoadBin reply, count already
// set by the delivery handler); test fixtures seed with it. The epoch is
// subject to epochAssignOnBind.
func SetActiveBinIDAndEpoch(db *sql.DB, processNodeID int64, activeBinID *int64, deltaEpoch int64) error {
	var cart int64
	if activeBinID != nil {
		cart = *activeBinID
	}
	_, err := logged(db, func(ex DBTX) (bool, error) {
		args := []any{activeBinID}
		args = append(args, epochArgs(activeBinID, deltaEpoch)...)
		args = append(args, processNodeID)
		return oneRow(ex.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, updated_at=datetime('now')
		WHERE process_node_id=?`, args...))
	}, seatRow(stationlog.KindBind, processNodeID, stationlog.Change{Seat: processNodeID, Cart: cart, Gen: deltaEpoch,
		Reason: "load_confirmed", By: "edge:load-confirm"}))
	return err
}

// SetRuntimeLinesidePayload records what the carrier standing at this node is,
// as told by Core on the delivery envelope. Pass "" to forget it — which the
// carrier leaving must do, or the next occupant inherits its identity. db is a
// transaction when the write must land with a seat write (the produce hold's
// drop at the pack, Engine.recordLinesideCarrierIn). lineside_at is the
// process clock's, as a changeover's started_at is: the flip compares the two
// (a seat bound since the changeover it completes started).
func SetRuntimeLinesidePayload(db DBTX, processNodeID int64, payloadCode string, known bool, source string) error {
	_, err := writeRuntimeLineside(db, processNodeID, newLineside(payloadCode, known, source), nil)
	return err
}

// Lineside is a seat's identity as its four columns store it, lineside_at
// unparsed, so RestoreRuntimeLinesidePayload puts one back exactly.
type Lineside struct {
	Code   string
	Known  bool
	Source string
	At     string
}

func newLineside(payloadCode string, known bool, source string) Lineside {
	return Lineside{Code: payloadCode, Known: known, Source: source, At: clock.Now().UTC().Format(helpers.TimeLayout)}
}

// writeRuntimeLineside is the one statement that writes a seat's identity
// (TestArch_ResidentPayloadHasOneDoorway): put, over whatever is there, or
// (ifHolds not nil) only while the seat holds ifHolds. It reports a write.
func writeRuntimeLineside(db DBTX, processNodeID int64, put Lineside, ifHolds *Lineside) (bool, error) {
	guarded, held := 0, Lineside{}
	if ifHolds != nil {
		guarded, held = 1, *ifHolds
	}
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		lineside_payload_code=?, lineside_payload_known=?, lineside_source=?, lineside_at=?,
		updated_at=datetime('now')
		WHERE process_node_id=? AND (?=0 OR
			(lineside_payload_code, lineside_payload_known, lineside_source, lineside_at) = (?, ?, ?, ?))`,
		put.Code, put.Known, put.Source, put.At,
		processNodeID, guarded, held.Code, held.Known, held.Source, held.At)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SwapRuntimeLinesidePayload is SetRuntimeLinesidePayload that returns, from
// one transaction, the identity it replaced (was) and the one it wrote.
func SwapRuntimeLinesidePayload(db *sql.DB, processNodeID int64, payloadCode string, known bool, source string) (was, wrote Lineside, err error) {
	wrote = newLineside(payloadCode, known, source)
	tx, err := db.Begin()
	if err != nil {
		return was, wrote, err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT lineside_payload_code, lineside_payload_known, lineside_source, lineside_at
		FROM process_node_runtime_states WHERE process_node_id=?`, processNodeID).
		Scan(&was.Code, &was.Known, &was.Source, &was.At); err != nil {
		return was, wrote, err
	}
	if _, err := writeRuntimeLineside(tx, processNodeID, wrote, nil); err != nil {
		return was, wrote, err
	}
	return was, wrote, tx.Commit()
}

// RestoreRuntimeLinesidePayload undoes a SwapRuntimeLinesidePayload: it puts
// was back only while the seat still holds wrote, so an identity written
// since stays, and reports whether it put it back.
// PIN: TestRecordLinesideCarrierUndoably_PutsBackOnlyWhatItWrote
func RestoreRuntimeLinesidePayload(db DBTX, processNodeID int64, was, wrote Lineside) (bool, error) {
	return writeRuntimeLineside(db, processNodeID, was, &wrote)
}

// UpdateRuntimeOrders writes both order pointers on a runtime row, NULL
// included, so `UpdateRuntimeOrders(node, &order.ID, nil)` also says the node
// has no staged order, where a two-robot swap's sibling leg lives. It is for a
// caller that decides both slots at once (a swap dispatch that created, or
// chose not to create, each leg); one that sets one pointer uses
// SetRuntimeActiveOrder or SetRuntimeStagedOrder, and one that drops an order
// uses ClearRuntimeOrderRefs.
func UpdateRuntimeOrders(db *sql.DB, processNodeID int64, activeOrderID, stagedOrderID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET active_order_id=?, staged_order_id=?, updated_at=datetime('now') WHERE process_node_id=?`,
		activeOrderID, stagedOrderID, processNodeID)
	return err
}

// SetRuntimeActiveOrder writes the active order pointer and LEAVES STAGED
// ALONE. Pass nil to clear just the active slot.
func SetRuntimeActiveOrder(db *sql.DB, processNodeID int64, activeOrderID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET active_order_id=?, updated_at=datetime('now') WHERE process_node_id=?`,
		activeOrderID, processNodeID)
	return err
}

// SetRuntimeStagedOrder writes the staged order pointer and LEAVES ACTIVE
// ALONE. Pass nil to clear just the staged slot.
func SetRuntimeStagedOrder(db *sql.DB, processNodeID int64, stagedOrderID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET staged_order_id=?, updated_at=datetime('now') WHERE process_node_id=?`,
		stagedOrderID, processNodeID)
	return err
}

// ClearRuntimeOrders drops BOTH order pointers on one node.
//
// Named rather than spelled `UpdateRuntimeOrders(node, nil, nil)` so that
// throwing away a slot you may not own is a decision with a word for it, and so
// the sites that mean it can be told apart from the sites that meant to set one
// pointer and took the other with them. Prefer ClearRuntimeOrderRefs when you
// know the order id — it drops that order's references wherever they are and
// never touches a sibling.
func ClearRuntimeOrders(db *sql.DB, processNodeID int64) error {
	return UpdateRuntimeOrders(db, processNodeID, nil, nil)
}

// ClearRuntimeOrderRefs nulls every runtime order pointer that names orderID,
// each slot on its own, so an ended or superseded order frees its slot while a
// two-robot swap's surviving leg keeps the other. It is keyed by order, not
// node, because one Core node fans out to several process_nodes rows and an
// order's own process_node_id may be nil. A start clears the pointers at ended
// orders the same way (clearEndedOrderPointers, shingo-edge/store/startup.go).
func ClearRuntimeOrderRefs(db *sql.DB, orderID int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_order_id = CASE WHEN active_order_id=? THEN NULL ELSE active_order_id END,
		staged_order_id = CASE WHEN staged_order_id=? THEN NULL ELSE staged_order_id END,
		updated_at = datetime('now')
		WHERE active_order_id=? OR staged_order_id=?`,
		orderID, orderID, orderID, orderID)
	return err
}

// UpdateRuntimeUOP writes the cached UOP on a runtime row.
func UpdateRuntimeUOP(db *sql.DB, processNodeID int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=?, updated_at=datetime('now') WHERE process_node_id=?`,
		remainingUOPCached, processNodeID)
	return err
}

// AddPendingUOPDelta accumulates count change held while no bin is bound
// at the slot (hold-and-replay). Signed: consume holds positive magnitude
// to subtract on bind, produce holds positive to add. Atomic increment.
// Test fixtures seed holds with it; the tick holds through HoldSeatUOP.
func AddPendingUOPDelta(db *sql.DB, processNodeID int64, delta int, part string) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = pending_uop_delta + ?, pending_uop_payload=?, updated_at=datetime('now')
		WHERE process_node_id=?`,
		delta, part, processNodeID)
	return err
}

// Carrier is the cart a write of a cart's fact is meant for, as a read of the
// seat found it: the node, the bin bound there (nil: none) and its
// generation. A statement that writes a cart's fact names that cart in its own
// WHERE, so the fact lands only while the seat still holds it: the Edge's own
// (a tick, a release's count) by the cart as read (carrierStandsSQL), Core's
// by the bin Core named (SetCountFromCore, RefreshEpoch). The fields are
// unexported, so the only way to have one is CarrierOf, from a seat read; the
// zero Carrier names no seat. A place's fact (the claim, the order pointers,
// the pull side) is keyed by the node alone.
// PIN: TestCountWindow_AReleaseInTheWindowStands, TestCountWindow_AnUnchangedSeatIsOneWrite, TestReleaseCount_GoesOnlyToTheCartThePressRead
type Carrier struct {
	nodeID int64
	binID  *int64
	epoch  int64
}

// CarrierOf is the cart rt found at its seat.
func CarrierOf(rt *RuntimeState) Carrier {
	return Carrier{nodeID: rt.ProcessNodeID, binID: rt.ActiveBinID, epoch: rt.ActiveBinEpoch}
}

// carrierStandsSQL is the one spelling of "the seat still holds the cart as
// read" (its args are Carrier.args). seatUnchangedSQL begins with it.
const carrierStandsSQL = `process_node_id=? AND active_bin_id IS ? AND active_bin_epoch=?`

func (c Carrier) args() []any {
	var bin any
	if c.binID != nil {
		bin = *c.binID
	}
	return []any{c.nodeID, bin, c.epoch}
}

// NodeID is the seat the read was of.
func (c Carrier) NodeID() int64 { return c.nodeID }

// BinID is the bin the read found bound; ok is false when it found none.
func (c Carrier) BinID() (bin int64, ok bool) {
	if c.binID == nil {
		return 0, false
	}
	return *c.binID, true
}

// Epoch is the generation the read found (active_bin_epoch).
func (c Carrier) Epoch() int64 { return c.epoch }

// String names the cart for a log line: "bin 4401 epoch 3", or "no cart".
func (c Carrier) String() string {
	if c.binID == nil {
		return "no cart"
	}
	return fmt.Sprintf("bin %d epoch %d", *c.binID, c.epoch)
}

// CarrierStands is the WHERE that refuses a seat no longer holding c as read,
// with its arguments, for a statement built outside this package
// (store.DB.ReleaseCount): it reads process_node_runtime_states.
func CarrierStands(c Carrier) (string, []any) {
	return carrierStandsSQL, c.args()
}

// SeatAsRead is the seat a PLC tick read before it took the Edge's count lock:
// the carrier bound (nil for none) and its generation, the hold, the count
// and the stop flag (hold_stopped). The tick's write
// names it in its WHERE (seatUnchangedSQL), so a release, pickup, landing,
// replayed hold or stop written between the read and the write refuses the
// write instead of being overwritten. Count is in the WHERE of
// ChargeSeatUOPStrict alone, whose split between bin and hold is decided on
// it; the other writers move the count by a delta, so a count written in
// between stands and the tick lands on top.
type SeatAsRead struct {
	Carrier
	Pending int64
	Count   int
	Stopped bool
}

// SeatAsReadOf is the seat as rt holds it.
func SeatAsReadOf(rt *RuntimeState) SeatAsRead {
	return SeatAsRead{Carrier: CarrierOf(rt), Pending: rt.PendingUOPDelta, Count: rt.RemainingUOPCached,
		Stopped: rt.HoldStopped}
}

// SeatStillAsRead reports whether the seat is still as it was read
// (seatUnchangedSQL), in one read on db, for a stroke that writes no seat
// column but must not land on a seat changed since: a consume stroke with no
// cart of its part, whose draw row is its record.
// PIN: engine TestNoCart_AStrokeOnASeatChangedSinceItsReadReReadsIt
func SeatStillAsRead(db DBTX, seat SeatAsRead) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM process_node_runtime_states WHERE `+seatUnchangedSQL, seatArgs(seat)...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// seatUnchangedSQL is the WHERE that refuses a seat changed since it was read
// (its args are seatArgs).
const seatUnchangedSQL = carrierStandsSQL + `
		AND pending_uop_delta=? AND hold_stopped=?`

func seatArgs(seat SeatAsRead) []any {
	return append(seat.args(), seat.Pending, boolInt(seat.Stopped))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ChargeSeatUOP adds delta to the bound carrier's count, and with clearPending
// clears the hold the delta replays, in one statement, on the seat as the tick
// read it. A delta, not a count: an operator's count written under the lock
// before it stands, and the tick is charged on top. Reports whether the seat
// was still as read; false writes nothing. db is a DBTX so the write rides the
// caller's transaction (the open count's).
func ChargeSeatUOP(db DBTX, delta int, clearPending bool, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached = remaining_uop_cached + ?,
		pending_uop_delta = CASE WHEN ? = 1 THEN 0 ELSE pending_uop_delta END,
		pending_uop_payload = CASE WHEN ? = 1 THEN '' ELSE pending_uop_payload END,
		updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{delta, boolInt(clearPending), boolInt(clearPending)}, seatArgs(seat)...)...)
	return oneRow(res, err)
}

// ChargeSeatUOPStrict is the strict-pack charge (engine chargeStrict): the
// bound carrier takes MAX(0, MIN(avail, pack - count)) of avail and the seat's
// hold becomes hold of holdPart, in one statement, on the seat and the count
// as the tick read them. avail is the tick's input, plus the hold when it is
// the tick's part and not over the pack. The count is in the WHERE because the
// caller split avail on it: a count written in between (a person's, a
// landing's) refuses the write and the tick splits again. A count at or past
// the pack takes 0. db is a DBTX for the hold_dropped outbox rows; it reports
// whether the seat was still as read (false writes nothing).
func ChargeSeatUOPStrict(db DBTX, avail, pack, hold int, holdPart string, seat SeatAsRead) (bool, error) {
	args := append([]any{avail, pack, hold, holdPart}, seatArgs(seat)...)
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached = remaining_uop_cached + MAX(0, MIN(?, ? - remaining_uop_cached)),
		pending_uop_delta = ?, pending_uop_payload = ?,
		updated_at=datetime('now')
		WHERE `+seatUnchangedSQL+` AND remaining_uop_cached=?`,
		append(args, seat.Count)...)
	return oneRow(res, err)
}

// HoldSeatUOP adds delta to the seat's hold and records its part, on the seat
// as the tick read it: with no carrier chargeable, or one released empty. A
// carrier bound since refuses it, and the tick charges that carrier instead.
// Reports whether the seat was still as read. db is a DBTX for the same reason
// as ChargeSeatUOP's.
func HoldSeatUOP(db DBTX, delta int, part string, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = pending_uop_delta + ?, pending_uop_payload=?, updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{delta, part}, seatArgs(seat)...)...)
	return oneRow(res, err)
}

// writeSeatHold replaces the seat's hold with hold of part (0 and "" drop it),
// on the seat as the caller read it: a carrier bound or left, a released-empty
// flag or a hold written since refuses it (seatUnchangedSQL). It never moves
// the count. The produce hold's
// drops write through it (engine writeSeatWithDrops), and a drop that is
// refused writes no hold_dropped row. db is a DBTX so the write shares a
// transaction with the rows that describe it. Reports whether the seat was
// still as read.
func writeSeatHold(db DBTX, hold int, part string, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = ?, pending_uop_payload = ?, updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{hold, part}, seatArgs(seat)...)...)
	return oneRow(res, err)
}

// writeDropSeatHold drops a seat's standing hold of pile, which the caller read
// under the engine's count lock: a bind no order of this Edge's placed or a
// person's count ends it. It runs on the transaction of that bind or
// count, beside the hold_dropped row that records it; a hold that is no longer
// pile refuses (false), and the caller rolls the whole transaction back.
func writeDropSeatHold(db DBTX, processNodeID, pile int64) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = 0, pending_uop_payload = '', updated_at=datetime('now')
		WHERE process_node_id=? AND pending_uop_delta=?`, processNodeID, pile)
	return oneRow(res, err)
}

// StopSeatHold sets the produce seat's stop flag (hold_stopped): the seat
// threw away a pile that would have passed one pack and sets nothing aside
// until another cart binds here or a person enters a count, with its stop row.
// Guarded only on the flag (a stop already set writes nothing and no row): its
// one caller, engine throwAwayPile, runs it on the transaction of the seat's
// own guarded write, after that write landed, under the engine's count lock;
// its row names by.
func StopSeatHold(db DBTX, processNodeID int64, by string) error {
	_, err := logged(db, func(ex DBTX) (bool, error) {
		return oneRow(ex.Exec(`UPDATE process_node_runtime_states SET hold_stopped=1, updated_at=datetime('now')
		WHERE process_node_id=? AND hold_stopped=0`, processNodeID))
	}, seatRow(stationlog.KindStop, processNodeID, stationlog.Change{Seat: processNodeID, Reason: "past one pack", By: by}))
	return err
}

// LiftSeatStop clears the produce seat's stop flag (hold_stopped): a person's
// count, on any path, or a hand load lifts it. The landing and the staged bind
// clear it in their own statements (another cart; a re-landing of the cart
// bound keeps it). Guarded only on the flag (a seat not stopped writes nothing
// and no stop-lifted row): its caller (engine writeEndingHold, under
// writeCountClearingHold and bindEndingHold) runs it on the transaction of
// their write, after that write landed, under the engine's count lock, and
// only for a seat read stopped. Its row names by.
func LiftSeatStop(db DBTX, processNodeID int64, by string) error {
	_, err := logged(db, func(ex DBTX) (bool, error) {
		return oneRow(ex.Exec(`UPDATE process_node_runtime_states SET hold_stopped=0, updated_at=datetime('now')
		WHERE process_node_id=? AND hold_stopped=1`, processNodeID))
	}, seatRow(stationlog.KindStopLifted, processNodeID, stationlog.Change{Seat: processNodeID, By: by}))
	return err
}

func oneRow(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// DBTX is what a reader or writer in this package needs from database/sql,
// and both *sql.DB and *sql.Tx satisfy it. The claim, style, process,
// changeover and routing readers and writers the flow composer's save uses
// take it so the save can run in ONE transaction and check its fingerprint
// inside it: on a store pinned to a single SQLite connection the tx holds
// that connection, so a call on *sql.DB from inside would wait on itself.
// Callers without a tx pass *sql.DB and get autocommit behaviour, as before.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// activePullExecer is the write-only interface both *sql.DB and *sql.Tx
// satisfy, so the A/B pull-side write (engine writePullSide) can put its two
// SetActivePull writes in one transaction.
type activePullExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// SetActivePull marks a node as the active pull point of its A/B pair. The
// PLC tick does not charge a paired node whose flag is off
// (isInactivePairedNode in shingo-edge/engine/wiring.go).
func SetActivePull(db activePullExecer, processNodeID int64, active bool) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET active_pull=?, updated_at=datetime('now') WHERE process_node_id=?`,
		active, processNodeID)
	return err
}

// logged runs a seat's write and, when it changed the seat, the seat's log
// row (row), in one transaction: ex when it is one, else one begun on it (a
// *sql.DB, or a type embedding one). A row that fails fails the write with it.
func logged(ex DBTX, write func(DBTX) (bool, error), row func(DBTX) error) (bool, error) {
	db, ok := ex.(interface{ Begin() (*sql.Tx, error) })
	if !ok {
		done, err := write(ex)
		if err != nil || !done {
			return done, err
		}
		if err := row(ex); err != nil {
			return false, err
		}
		return true, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	done, err := write(tx)
	if err != nil || !done {
		return done, err
	}
	if err := row(tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// seatRow is a row about seat on ex (stationlog.AppendSeat).
func seatRow(kind stationlog.Kind, seat int64, body any) func(DBTX) error {
	return func(ex DBTX) error {
		_, err := stationlog.AppendSeat(ex, kind, seat, body)
		return err
	}
}

// BindLanding is a cart's bind at the seat (writeBindLanding) with its bind
// row, one transaction.
func BindLanding(db DBTX, processNodeID int64, l LandingBind) (landed, activePull bool, err error) {
	count := l.Count
	landed, err = logged(db, func(ex DBTX) (bool, error) {
		var werr error
		landed, activePull, werr = writeBindLanding(ex, processNodeID, l)
		return landed, werr
	}, seatRow(stationlog.KindBind, processNodeID, stationlog.Change{Seat: processNodeID, Cart: l.BinID,
		Gen: l.Epoch, Count: &count, Reason: "landing", By: l.By}))
	return landed, activePull, err
}

// LeaveSeat is a cart's leave (writeLeaveSeat) with its row, one transaction:
// a leave row, or for a Close leave the RELEASE's row (l.Release, Close).
// PIN: TestProduceRelease_TheReleaseRowReachesCoreWhenTheReleaseRings
func LeaveSeat(db DBTX, processNodeID int64, l Leave) (left bool, err error) {
	var cart int64
	if l.BinID != nil {
		cart = *l.BinID
	}
	row := seatRow(stationlog.KindLeave, processNodeID, stationlog.Change{Seat: processNodeID, Cart: cart, Reason: "leave", By: l.By})
	if l.Close {
		rel := l.Release
		rel.Seat, rel.Cart, rel.Close = processNodeID, cart, true
		row = seatRow(stationlog.KindRelease, processNodeID, rel)
	}
	return logged(db, func(ex DBTX) (bool, error) { return writeLeaveSeat(ex, processNodeID, l) }, row)
}

// EndClosedCart is a closed cart's leave (writeEndClosedCart) with its leave
// row naming by, one transaction.
func EndClosedCart(db DBTX, processNodeID, binID, endedSeq int64, by string) (ended bool, err error) {
	return logged(db, func(ex DBTX) (bool, error) { return writeEndClosedCart(ex, processNodeID, binID, endedSeq) },
		seatRow(stationlog.KindLeave, processNodeID, stationlog.Change{Seat: processNodeID, Cart: binID,
			Reason: "closed_cart_left", By: by}))
}

// TellSeats is a cart word's stamp onto the seats at coreNode
// (writeTellSeats) with its told row, naming the word (a stationlog Word*)
// and the cart it names, one transaction, when a seat's stamp rose.
func TellSeats(db DBTX, coreNode string, seq int64, word string, cart int64) (moved bool, err error) {
	return logged(db, func(ex DBTX) (bool, error) { return writeTellSeats(ex, coreNode, seq) },
		func(ex DBTX) error {
			_, err := stationlog.Append(ex, stationlog.KindTold, stationlog.Told{Word: word, Node: coreNode, Stamp: seq, Cart: cart})
			return err
		})
}

// EnsureRuntimeRow makes the seat's runtime row when it has none
// (writeEnsureRuntimeRow), with its seat-created row, one transaction, and
// reports whether it made them: a seat just made, which a door that makes one
// reports to the engine after its commit, for the seat repair
// (Engine.askMadeSeats).
func EnsureRuntimeRow(ex DBTX, processNodeID int64, activePull bool) (made bool, err error) {
	return logged(ex, func(tx DBTX) (bool, error) { return writeEnsureRuntimeRow(tx, processNodeID, activePull) },
		seatRow(stationlog.KindSeatCreated, processNodeID, stationlog.Change{Seat: processNodeID}))
}

// cartOf is a cart pointer's id, 0 for none.
func cartOf(binID *int64) int64 {
	if binID == nil {
		return 0
	}
	return *binID
}

// SetRuntimeClaimCountAndEpoch is a count Core made for the seat's cart
// (writeRuntimeClaimCountAndEpoch) with its count row naming by (the door that
// asked Core), one transaction.
func SetRuntimeClaimCountAndEpoch(db DBTX, read Carrier, activeClaimID *int64, remainingUOPCached int, binID, deltaEpoch int64, by string) (landed bool, err error) {
	return logged(db, func(ex DBTX) (bool, error) {
		return writeRuntimeClaimCountAndEpoch(ex, read, activeClaimID, remainingUOPCached, binID, deltaEpoch)
	}, seatRow(stationlog.KindCount, read.nodeID, stationlog.Change{Seat: read.nodeID, Cart: binID, Gen: deltaEpoch,
		Count: &remainingUOPCached, Reason: "core_count", By: by}))
}

// SetCountFromCore is Core's count for the bound cart (writeCountFromCore)
// with its count row naming by (the adjustment's actor), one transaction.
func SetCountFromCore(db DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOPCached int, by string) (landed bool, err error) {
	return logged(db, func(ex DBTX) (bool, error) {
		return writeCountFromCore(ex, processNodeID, activeClaimID, binID, deltaEpoch, remainingUOPCached)
	}, seatRow(stationlog.KindCount, processNodeID, stationlog.Change{Seat: processNodeID, Cart: binID, Gen: deltaEpoch,
		Count: &remainingUOPCached, Reason: "core", By: by}))
}

// SetRuntimeForLoad is a hand load (writeRuntimeForLoad) with its bind row,
// one transaction. Its one door is the station's LOAD (by edge:manual-load).
func SetRuntimeForLoad(db DBTX, read Carrier, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOPCached int) (landed bool, err error) {
	return logged(db, func(ex DBTX) (bool, error) {
		return writeRuntimeForLoad(ex, read, activeClaimID, activeBinID, deltaEpoch, remainingUOPCached)
	}, seatRow(stationlog.KindBind, read.nodeID, stationlog.Change{Seat: read.nodeID, Cart: cartOf(activeBinID), Gen: deltaEpoch,
		Count: &remainingUOPCached, Reason: "load", By: "edge:manual-load"}))
}

// SetCountAtRow is a person's count of the cart bound at the seat, written as
// its count row: the seat's count set to count only while the seat holds
// binID at deltaEpoch (no new generation), then the row naming reason and by,
// whose after carries the count, and whose key it answers. Nothing is written,
// and no row, when the seat holds another cart or generation. Two statements.
// Its one door is the Material page's RELEASE (engine materialCount).
// PIN: TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
func SetCountAtRow(db DBTX, processNodeID, binID, deltaEpoch int64, count int, reason, by string) (at stationlog.Ref, landed bool, err error) {
	landed, err = logged(db, func(ex DBTX) (bool, error) {
		res, err := ex.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=?, updated_at=datetime('now')
			WHERE process_node_id=? AND active_bin_id=? AND active_bin_epoch=?`,
			count, processNodeID, binID, deltaEpoch)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}, func(ex DBTX) error {
		var err error
		at, err = stationlog.AppendSeat(ex, stationlog.KindCount, processNodeID, stationlog.Change{Seat: processNodeID,
			Cart: binID, Gen: deltaEpoch, Count: &count, Reason: reason, By: by})
		return err
	})
	if err != nil || !landed {
		return stationlog.Ref{}, false, err
	}
	return at, true, nil
}

// BindEmptySlotUnlessDeparted is a bind by count at an empty seat
// (writeBindEmptySlotUnlessDeparted) with its bind row naming by (the count's
// actor), one transaction.
func BindEmptySlotUnlessDeparted(db DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOPCached int, by string) (bool, error) {
	return logged(db, func(ex DBTX) (bool, error) {
		return writeBindEmptySlotUnlessDeparted(ex, processNodeID, activeClaimID, binID, deltaEpoch, remainingUOPCached)
	}, seatRow(stationlog.KindBind, processNodeID, stationlog.Change{Seat: processNodeID, Cart: binID, Gen: deltaEpoch,
		Count: &remainingUOPCached, Reason: "count", By: by}))
}

// SetSeatHold is a seat's hold set (writeSeatHold) with its row, one
// transaction: hold dropped when it sets none, else hold carried.
func SetSeatHold(db DBTX, hold int, part string, seat SeatAsRead) (bool, error) {
	kind := stationlog.KindHoldCarried
	if hold == 0 {
		kind = stationlog.KindHoldDropped
	}
	return logged(db, func(ex DBTX) (bool, error) { return writeSeatHold(ex, hold, part, seat) },
		seatRow(kind, seat.nodeID, stationlog.Change{Seat: seat.nodeID, Part: part, Parts: int64(hold),
			Reason: "was " + strconv.FormatInt(seat.Pending, 10)}))
}

// SetSeatHoldBesideDrops is SetSeatHold for a write whose drops are recorded
// beside it, one hold_dropped row each in the same transaction (engine
// writeSeatAndDropsIn). When dropped and the hold is set to none, the drops'
// rows are the hold's end, so it writes no row of its own: one drop, one row.
// Otherwise it is SetSeatHold.
// PIN: TestHoldDrop_EachDropIsOneRow
func SetSeatHoldBesideDrops(db DBTX, hold int, part string, seat SeatAsRead, dropped bool) (bool, error) {
	if hold != 0 || !dropped {
		return SetSeatHold(db, hold, part, seat)
	}
	return writeSeatHold(db, 0, part, seat)
}

// DropSeatHold is a seat's hold of pile ended (writeDropSeatHold) with its row
// of kind (hold cleared by a person's count, hold dropped by another cart's
// bind) naming by, one transaction.
func DropSeatHold(db DBTX, processNodeID, pile int64, kind stationlog.Kind, by string) (bool, error) {
	return logged(db, func(ex DBTX) (bool, error) { return writeDropSeatHold(ex, processNodeID, pile) },
		seatRow(kind, processNodeID, stationlog.Change{Seat: processNodeID, Parts: pile, By: by}))
}

// seatsOfProcess is the process node ids of processID's seats (runtime rows).
func seatsOfProcess(ex DBTX, processID int64) ([]int64, error) {
	rows, err := ex.Query(`SELECT process_node_id FROM process_node_runtime_states
		WHERE process_node_id IN (SELECT id FROM process_nodes WHERE process_id=?) ORDER BY process_node_id`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
