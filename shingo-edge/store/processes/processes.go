// Package processes holds process, process_node, and
// process_node_runtime persistence for shingo-edge. All three sit on
// the same aggregate: a process owns a set of process_nodes, each of
// which has a runtime row that tracks the active claim, remaining UOP,
// and currently-tracked orders.
//
// Phase 5b of the architecture plan moved this CRUD out of the flat
// store/ package and into this sub-package. The outer store/ keeps
// one-line delegate methods on *store.DB; callers name processes.Process
// and its siblings directly.
package processes

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// Process, Node, NodeInput, and RuntimeState are the process-aggregate
// data types. The structs live in shingoedge/domain (Stage 2A.2);
// these aliases keep the unprefixed processes.X names used by every
// scan helper, Create/Update call site, and the outer store/
// re-exports. www handlers reference the types via shingoedge/domain
// instead of importing this persistence sub-package.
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
	if err := scanner.Scan(&p.ID, &p.Name, &p.Description, &p.ActiveStyleID, &p.TargetStyleID, &p.CounterPLCName, &p.CounterTagName, &p.CounterEnabled,
		&p.IdentityTagName, &p.IdentityNone, &p.IdentityWarlinkManaged, &p.ChangeoverAutoArm, &groupID, &p.FlowComposerEnabled, &createdAt, &p.AutoReorderSwitchHMI,
		&deletedAt); err != nil {
		return p, err
	}
	p.CreatedAt = helpers.ScanTime(createdAt)
	p.DeletedAt = helpers.ScanTimePtr(deletedAt)
	if groupID.Valid {
		id := groupID.Int64
		p.GroupID = &id
	}
	return p, nil
}

const processSelect = `id, name, description, active_style_id, target_style_id, counter_plc_name, counter_tag_name, counter_enabled,
	identity_tag_name, identity_none, identity_warlink_managed, changeover_auto_arm, group_id, flow_composer_enabled, created_at,
	auto_reorder_switch_hmi, deleted_at`

// liveProcessRow is the WHERE fragment for "this processes row is not a
// tombstone" (Edge v64): every write of a process row but the delete's carries
// it, so a tombstone is written once, by the delete, as the row went before.
const liveProcessRow = ` AND deleted_at IS NULL`

// List returns every live process row sorted by name: a tombstone (a deleted
// process the delete kept, Edge v64) is left out. Get reads one.
func List(db *sql.DB) ([]Process, error) {
	rows, err := db.Query(`SELECT ` + processSelect + ` FROM processes WHERE deleted_at IS NULL ORDER BY name`)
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
	l, err := scanProcess(db.QueryRow(`SELECT `+processSelect+` FROM processes WHERE id = ?`, id))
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

// Create inserts a process and returns the new row id. (The productionState
// parameter is gone with the column: migration v16, the state words derive
// from the style pointers.)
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

// Delete removes a process and retires the rows that are meaningless without it.
//
// IT IS REACHED THROUGH Engine.DeleteProcess, which closes the process's open
// demand episodes first. Reaching it any other way still removes those episodes'
// rows — and still tells Core nothing about them, which is the whole reason the
// engine verb exists. See the demand_origins_open note inside.
//
// It used to be one statement — `DELETE FROM processes WHERE id=?` — with the
// children left to ON DELETE CASCADE. THAT CASCADE NEVER FIRES: edge SQLite runs
// with foreign keys OFF, so every process ever deleted left its styles, nodes and
// stations behind. The live Springfield edge carries five orphaned styles, two
// stale sourcing_state rows, and — until 2026-08-26 — an orphaned process_node
// from a process deleted an hour earlier, which SetNodes was still willing to
// ADOPT by core_node_name onto a live station.
//
// Each child is retired exactly the way deleting it on its own would, rather than
// uniformly hard-deleted, because both soft deletes exist for reasons that do not
// stop applying just because the parent is going:
//
//   - STYLES are soft-deleted and their reporting points disabled, mirroring
//     DeleteStyle. hourly_counts keys on style_id, so hard-deleting
//     a style strands the production record it counted — the exact defect soft
//     delete was introduced to fix.
//   - PROCESS_NODES are soft-deleted and their runtime states dropped, mirroring
//     DeleteNode. changeover_node_tasks.process_node_id is NOT NULL ON DELETE
//     CASCADE, so a hard delete destroys per-node changeover detail rather than
//     detaching it. Soft delete is also what closes the adoption hole:
//     ListNodesByProcess filters on liveNodes, so a retired row can no longer be
//     adopted by name.
//   - STATIONS are tombstoned (Edge v64: changeover history names them), and
//     every node of the process loses its pointer to one. The ROUTING SET
//     and the PAYLOAD LIST are deleted: configuration of this process alone,
//     which the delete used to leave behind.
//
// THE CLAIMS ARE RETIRED WITH THE STYLES, not deleted: changeover history still
// names them by id (GetClaim reads retired rows), so they stay readable, and a
// retired claim reads as absent to everything live. They used to be left live
// "so restoring the style is still a restore", but a deleted process has no
// restore — its row is tombstoned below — and a live claim of a dead process
// was still a candidate for "where does this bin belong" (SPR: a deleted
// process's claim at a staging spot).
//
// DELIBERATELY NOT TOUCHED: hourly_counts (the permanent production record —
// a config action must not be able to reach it, and since the daily roll-up was
// dropped this is the only copy), and process_changeovers and orders (history
// that stays readable).
func Delete(db *sql.DB, id int64) error {
	// sourcing_state and demand_origins_open key on the process NAME, not its id,
	// so the name must be read before the row goes.
	//
	// THE TWO ROWS ARE NOT THE SAME KIND OF LEFTOVER, and this comment used to
	// say they were. For sourcing_state the sentence holds as written: it is a
	// cached verdict, nothing outside this database reads it, and leaving it
	// means a later process created with the same name inherits the stale state.
	//
	// A demand_origins_open row has a second half on Core, and that is the cost
	// local inheritance was hiding. Deleting it here tells Core nothing, so
	// Core's copy of the episode stays open with the only row that could close it
	// already gone. Engine.DeleteProcess is therefore the entry point for a
	// delete: it closes each of them through the ordinary close writer first —
	// the close reaches the durable outbox before this transaction opens — and
	// the statement below is what it leaves behind, a BACKSTOP that should find
	// nothing. It is kept because a row that escaped the close (written between
	// that list and this transaction, or carrying a name the close could not
	// match) must still not be inherited by the next process of this name.
	//
	// Calling Delete directly is the old behaviour, silence included.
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
		// Every node of the process is retired here and loses its station
		// pointer, because the station row itself goes in the next statement:
		// a retired node pointing at a deleted station is a dangling id. The
		// pointer is cleared on the nodes already retired too. Through the one
		// door a person uses every node is (Engine.DeleteProcess retires each
		// first, RetireNode), and the clear used to match live nodes only, so
		// through the engine no pointer was cleared. Pin:
		// TestDeleteProcess_ThroughTheEngineLeavesNoOrphan.
		{`UPDATE process_nodes SET deleted_at = COALESCE(deleted_at, datetime('now')), updated_at = datetime('now'),
			operator_station_id = NULL
			WHERE process_id=? AND (deleted_at IS NULL OR operator_station_id IS NOT NULL)`, id},
		// The stations are tombstoned, not deleted: changeover history names
		// them (changeover_station_tasks). Their code and loader are freed.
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
	for _, s := range steps {
		if _, err := tx.Exec(s.q, s.arg); err != nil {
			return fmt.Errorf("process %d delete: %w", id, err)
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

// SetChangeoverAutoArm writes the changeover_auto_arm mode on a process,
// normalized to one of auto|prompt|off (empty/unknown ⇒ auto). Kept as a focused
// setter rather than another positional arg on Create/Update so the CATID auto-arm
// mode threads through without churning every process-CRUD call site.
func SetChangeoverAutoArm(db *sql.DB, processID int64, mode string) error {
	_, err := db.Exec(`UPDATE processes SET changeover_auto_arm=? WHERE id=?`+liveProcessRow, domain.NormalizeChangeoverAutoArm(mode), processID)
	return err
}

// SetGroupID assigns a process to a group, or unassigns it (pass nil) back
// to "Ungrouped". Pure UI taxonomy — the runtime never reads group_id.
func SetGroupID(db *sql.DB, processID int64, groupID *int64) error {
	_, err := db.Exec(`UPDATE processes SET group_id=? WHERE id=?`+liveProcessRow, groupID, processID)
	return err
}

// SetFlowComposerEnabled opens or closes the HMI flow composer for a process.
// A focused setter, like SetChangeoverAutoArm, so the gate threads through
// without churning every process-CRUD call site; it is flipped from its own
// control on the Processes page, never alongside a name edit.
func SetFlowComposerEnabled(db *sql.DB, processID int64, enabled bool) error {
	_, err := db.Exec(`UPDATE processes SET flow_composer_enabled=? WHERE id=?`+liveProcessRow, enabled, processID)
	return err
}

// --- process nodes ---

const nodeSelect = `n.id, n.process_id, n.operator_station_id, n.core_node_name, n.code, n.name,
	n.sequence, n.enabled, n.created_at, n.updated_at, n.deleted_at,
	n.curtain_enabled, n.curtain_plc_name, n.curtain_tag_name, n.curtain_safe_value,
	COALESCE(s.name, ''), COALESCE(p.name, ''), lc.id, n.loader_window`

// liveNodes is the WHERE fragment for "process_nodes that still exist as far as
// the plant is concerned". Applied to the LIST paths, which are pickers and
// board sources, and NOT to GetNode / GetNodeByCoreNodeName, which resolve an
// id or a name somebody already holds — the same split as liveStyles.
const liveNodes = ` n.deleted_at IS NULL`

// liveProcess is the WHERE fragment for "the node's process still exists", on
// nodeJoin's p. A node of a process whose row is gone is retired to the
// readers that resolve a Core node to a process node, whatever its own
// deleted_at says: one plant holds a live node of a process deleted before
// the delete retired its nodes, and it took the landings and counts at its
// spot (GetNodeByCoreNodeName) and refused saves naming it
// (LivePositionsOfOtherProcesses). Pins:
// TestLanding_ANodeOfAGoneProcessReadsAsRetired,
// TestOperatorStations_SetStationClaimedNodes_ANodeOfAGoneProcessDoesNotRefuse.
//
// The list paths (liveNodes) still list such a node: ListNodes, and
// ListNodesByStation for a station the same delete left behind.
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
		&n.StationName, &n.ProcessName, &lineCounter, &n.LoaderWindow,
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

// ListNodes returns every LIVE process_nodes row.
func ListNodes(db *sql.DB) ([]Node, error) {
	rows, err := db.Query(`SELECT ` + nodeSelect + ` ` + nodeJoin + ` WHERE` + liveNodes + ` ORDER BY n.process_id, n.sequence, n.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListNodesByProcess returns process_nodes rows for one process.
func ListNodesByProcess(db *sql.DB, processID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+` WHERE n.process_id=? AND`+liveNodes+` ORDER BY n.sequence, n.name`, processID)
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

// GetNodeByCoreNodeName returns one process_node row by its
// core_node_name, for a caller that names no order (a UOP adjustment, a
// bin-epoch refresh, the reseat answer, the unloader's own-window test). The
// landing, the order projection and the delivered fallback name theirs
// (GetNodeByCoreNodeNameForOrder).
//
// ── CORE_NODE_NAME IS NOT UNIQUE HERE, AND THIS USED TO PRETEND IT WAS ────
//
// A core node name is plant-unique on CORE (nodes.name is TEXT NOT NULL
// UNIQUE). It is NOT unique in process_nodes: one physical slot can be named by
// several processes — a shared loader window is the ordinary case, and the
// manual_swap scoping note in operator_bin_ops calls it out in as many words
// ("a shared node has many process_node rows for one slot").
//
// This was a bare QueryRow, which takes whatever row the engine hands back
// first. With no ORDER BY that is not merely unscoped, it is UNSTABLE: the same
// question can answer differently across restarts, index changes or a VACUUM,
// and every caller believed it had THE node. Its callers all resolve a
// Core-originated name to an Edge row: the landing, a UOP adjustment, a
// bin-epoch refresh, the changeover cancel's reseat answer, the unloader's
// own-window test, the order projection, and the delivered fallback. (This
// said six callers and two loader demand paths; at 07e0fa1a there are seven
// and one.) An adjustment applied to the wrong process's row is a count
// written to the wrong slot.
//
// ── THE RULES, IN ORDER ───────────────────────────────────────────────────
//
// No caller has a process to scope by: it is handed a Core node name and the
// process is the thing it is trying to learn. What some callers do have is
// the order that brought them, and two lines sharing an unloader's window is
// a real setup (owner, brief M eighth answers Q3: not refused), so the row is
// chosen, never refused:
//
//  1. live rows before retired ones;
//  2. a node of the process whose order it is (the caller names an order this
//     Edge holds; its process node's process);
//  3. a node on a screen (onAScreen) before one on no screen;
//  4. the lowest id.
//
// A live answer that fell to rule 4 between rows rules 2 and 3 cannot tell
// apart is reported with the processes named: STABLE but arbitrary. The
// disposition is unchanged — every caller still gets a node — because turning
// this into an error would stop UOP tracking on a shared loader, which is a
// working configuration. Pins: TestLanding_BindsAtTheProcessWhoseOrderItIs,
// TestSharedWindow_TheReadersWithNoOrderTakeTheScreen.
//
// LIVE BEFORE RETIRED, because the two classes answer different questions. A
// position removed and re-added under the same Core name leaves a tombstone
// and a live row (soft delete is a foreign-key decision — see DeleteNode), and
// lowest-id across both classes together answered the TOMBSTONE: the
// adjustment landed on a slot nobody can see while the live tile's count never
// moved. A name held only by retired rows still resolves to one of them, which
// is the callers' unchanged fallback for a name whose live position is gone.
//
// A NODE OF A GONE PROCESS IS IN NEITHER CLASS (liveProcess): it never
// resolves, so a name only such nodes carry is a miss (sql.ErrNoRows), the
// "not ours" answer.
//
// One statement, as before: rule 2's order is a subquery of it (an index
// probe of orders.uuid, then process_nodes' key) and rule 3 its station join.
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
// reads it (StationService.setPositions). A node of a gone process
// (liveProcess) holds nothing here. One statement.
func LivePositionsOfOtherProcesses(db *sql.DB, excludeProcessID int64) (map[string]string, error) {
	rows, err := db.Query(`SELECT n.core_node_name, p.name FROM process_nodes n
		LEFT JOIN processes p ON p.id = n.process_id
		WHERE n.process_id <> ? AND`+liveNodes+` AND`+liveProcess+`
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

// NodesHoldingBin returns every process_nodes row whose seat names binID as
// its active bin, lowest id first. The pickup asks it: a carrier lifted at a
// place leaves every seat there that holds it (Engine.leaveSeatsAtLift), and
// the place is matched by the caller, where the pickup's location rules live.
//
// RETIRED ROWS ARE INCLUDED. The landing binds a retired row when no live row
// carries the name (GetNodeByCoreNodeName's fallback), so the lift that ends
// that carrier's stay has to be able to find it there too. The match is on the
// carrier's identity, so a retired row that holds some other bin is not read.
//
// Normally zero or one row; more than one is a carrier recorded at two places.
func NodesHoldingBin(db *sql.DB, binID int64) ([]Node, error) {
	rows, err := db.Query(`SELECT `+nodeSelect+` `+nodeJoin+`
		JOIN process_node_runtime_states rs ON rs.process_node_id = n.id
		WHERE rs.active_bin_id = ? ORDER BY n.id`, binID)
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

// DeleteNode RETIRES a process_node: it sets deleted_at rather than removing
// the row.
//
// The reason is narrower and sharper than the styles one.
// changeover_node_tasks.process_node_id is NOT NULL and declares ON DELETE
// CASCADE, so a hard delete does not detach that node's per-node changeover
// detail — it destroys it, with no SET NULL alternative available. The
// Springfield edge already carries 118 such rows whose node is gone while all
// 118 parent changeovers survive: a changeover you can open and read, with the
// part that says what each node was supposed to do missing.
//
// It also cascades into process_node_runtime_states, which is genuinely
// ephemeral, so that row IS deleted here — carrying stale runtime state for a
// node nobody can address is how a phantom badge appears.
//
// The node's lineside pile rows are deleted too: the pile is the node's
// stock, and stock at a retired cell is a number Core still mirrors without a
// place to put it. The bucket table has no FK to process_nodes (its node_id
// is bare), so no cascade reaches them — the delete is explicit here, inside
// the retire's transaction.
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
	if _, err := tx.Exec(`DELETE FROM process_node_runtime_states WHERE process_node_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM node_lineside_bucket WHERE node_id = ?`, id); err != nil {
		return err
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

func scanRuntime(scanner interface{ Scan(...any) error }) (RuntimeState, error) {
	var r RuntimeState
	var updatedAt, linesideAt, holdAt, goAt string
	err := scanner.Scan(&r.ID, &r.ProcessNodeID, &r.ActiveClaimID, &r.ActiveBinID, &r.ActiveBinEpoch,
		&r.LinesidePayloadCode, &r.LinesidePayloadKnown, &r.LinesideSource, &linesideAt, &r.RemainingUOPCached,
		&r.PendingUOPDelta, &r.PendingUOPPayload, &r.ReleasedEmpty, &r.HoldStopped,
		&r.ReorderHold, &holdAt, &r.ReorderHoldNote, &goAt, &r.ActiveOrderID, &r.StagedOrderID, &r.ActivePull, &updatedAt)
	if err != nil {
		return r, err
	}
	r.UpdatedAt = helpers.ScanTime(updatedAt)
	r.LinesideAt = helpers.ScanTime(linesideAt)
	r.ReorderHoldAt = helpers.ScanTime(holdAt)
	r.ReorderGoAt = helpers.ScanTime(goAt)
	return r, nil
}

// RuntimesForNodes returns the existing runtime rows for a set of process_nodes
// in ONE query, keyed by process_node_id. Nodes with no row yet are simply
// absent from the map.
//
// This is the read half of EnsureRuntime, split out so a caller walking a whole
// node set can do one SELECT instead of one per node — every read serialises on
// a single connection (store.Open sets SetMaxOpenConns(1)).
//
// IT DELIBERATELY DOES NOT INSERT, and what a caller does about that depends on
// which per-node read it is standing in for. A board builder replacing
// EnsureRuntime falls back to EnsureRuntime for exactly the ids that come back
// missing, so the write happens for the same set of nodes as before and the
// "ensure" semantics are preserved rather than reinterpreted. A walker
// replacing GetRuntime — which never inserted either — reads a missing id as
// the absence it already was and skips that node.
func RuntimesForNodes(db *sql.DB, processNodeIDs []int64) (map[int64]*RuntimeState, error) {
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
	rows, err := db.Query(`SELECT id, process_node_id, active_claim_id, active_bin_id, active_bin_epoch, lineside_payload_code,
		lineside_payload_known, lineside_source, lineside_at, remaining_uop_cached,
		pending_uop_delta, pending_uop_payload, released_empty, hold_stopped, reorder_hold, reorder_hold_at, reorder_hold_note, reorder_go_at,
		active_order_id, staged_order_id, active_pull, updated_at
		FROM process_node_runtime_states WHERE process_node_id IN (`+placeholders.String()+`)`, args...)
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

// EnsureRuntime returns the runtime row for a process_node, inserting
// a fresh row when none exists yet. INSERT OR IGNORE makes the
// check-then-insert race-safe when concurrent callers (engine tick,
// HMI handler, station service) hit a node whose runtime row hasn't
// been materialized yet.
//
// A FRESH ROW TAKES THE LINE'S SWITCH. A line switched off (its last flip in
// auto_reorder_flips, FlipAutoReorder) writes a person's off at the rows that
// exist; a position added since, or one with no row at the flip, gets the same
// off here, with that flip's who and when, in the same INSERT. A line never
// flipped, or last switched on, starts its new position on.
func EnsureRuntime(db *sql.DB, processNodeID int64) (*RuntimeState, error) {
	if r, err := GetRuntime(db, processNodeID); err == nil {
		return r, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO process_node_runtime_states (process_node_id, reorder_hold, reorder_hold_at, reorder_hold_note)
		SELECT pn.id,
		       CASE WHEN f.turned_on = 0 THEN ? ELSE '' END,
		       CASE WHEN f.turned_on = 0 THEN f.at ELSE '' END,
		       CASE WHEN f.turned_on = 0 THEN f.by ELSE '' END
		FROM process_nodes pn
		LEFT JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = pn.process_id)
		WHERE pn.id = ?`, string(domain.ReorderHoldPersonOff), processNodeID); err != nil {
		return nil, err
	}
	return GetRuntime(db, processNodeID)
}

// GetRuntime returns the runtime row for a process_node.
func GetRuntime(db *sql.DB, processNodeID int64) (*RuntimeState, error) {
	r, err := scanRuntime(db.QueryRow(`SELECT id, process_node_id, active_claim_id, active_bin_id, active_bin_epoch, lineside_payload_code,
		lineside_payload_known, lineside_source, lineside_at, remaining_uop_cached,
		pending_uop_delta, pending_uop_payload, released_empty, hold_stopped, reorder_hold, reorder_hold_at, reorder_hold_note, reorder_go_at,
		active_order_id, staged_order_id, active_pull, updated_at
		FROM process_node_runtime_states WHERE process_node_id=?`, processNodeID))
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// SetRuntime updates the active claim and the cached UOP on a runtime
// row. Does NOT touch active_bin_id — callers that need to set or
// clear the bin pointer in the same write should use SetRuntimeWithBin
// (atomic three-field update) instead. Existing code paths that
// don't have a meaningful bin pointer (test setup, A/B flips, etc.)
// can keep calling this without churn.
func SetRuntime(db *sql.DB, processNodeID int64, activeClaimID *int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, remaining_uop_cached=?, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeClaimID, remainingUOPCached, processNodeID)
	return err
}

// SetRuntimeClaim points the runtime row at a claim and writes nothing else.
//
// A CLAIM CHANGE DOES NOT WRITE THE COUNT. The claim advances during a
// changeover (the staged delivery, the release's completion, the switch, the
// restore) all used SetRuntime and passed back a count read earlier, so a tick
// landing between that read and the write was erased. The count belongs to the
// carrier, not to the claim, and the carrier did not change (DESIGN-H §9.1;
// pins TestPinH_ClaimAdvanceLeavesTheCount,
// TestPinH_ClaimAdvanceStatementWritesNoCount). One statement, as before, with
// one column less.
func SetRuntimeClaim(db DBTX, processNodeID int64, activeClaimID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeClaimID, processNodeID)
	return err
}

// SetRuntimeClaimCountAndEpoch writes active_claim_id and
// remaining_uop_cached and advances the stamp for the carrier the write
// names, leaving the bin pointer alone. Used by the clear routes: Core
// starts a new life for the carrier when it clears it and returns the new
// stamp in the same reply, but the carrier itself does not move, so the
// pointer must not be rewritten. binID is the carrier Core named; the
// epoch lands only if that carrier is the one bound here — see
// epochAssignForBoundBin.
func SetRuntimeClaimCountAndEpoch(db *sql.DB, processNodeID int64, activeClaimID *int64, remainingUOPCached int, binID, deltaEpoch int64) error {
	args := []any{activeClaimID, remainingUOPCached}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, processNodeID)
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, remaining_uop_cached=?, `+epochAssignForBoundBin+`, updated_at=datetime('now')
		WHERE process_node_id=?`, args...)
	return err
}

// SetRuntimeWithBin updates active_claim_id, active_bin_id, and
// remaining_uop_cached in one atomic write.
//
// NO PRODUCTION CALLER. The departure it served (uop.ClearActiveAndReset, deleted)
// collapsed into the one carrier-left verb, which writes through
// ClearActiveBinAndCount; test fixtures seed runtime rows with it.
//
// Pointer and count only. The lineside identity is not this statement's to
// write: it goes through the engine's doorway (recordLinesideCarrier), which
// names who said it.
func SetRuntimeWithBin(db *sql.DB, processNodeID int64, activeClaimID, activeBinID *int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnBind+`, active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeBinID, remainingUOPCached, activeClaimID, activeBinID, remainingUOPCached, processNodeID)
	return err
}

// epochAssignOnBind is the monotonicity rule for active_bin_epoch on
// statements that also write active_bin_id — the write is binding a
// carrier to the slot and carrying that carrier's stamp with it.
//
// active_bin_epoch is a copy of Core's bins.delta_epoch — a generation
// stamp the Edge puts on every count it reports, and that Core uses to
// discard counts belonging to a bin's previous life. Five separate paths
// write it, and last-write-wins is only safe while messages arrive in the
// order Core sent them. They do not: the outbox drainer publishes in id
// order but retries a failed message in place, so one failure reorders
// everything behind it. A message that lost the race then stamps an old
// generation over a new one and every count reported afterwards is thrown
// away at Core, silently.
//
// So: for the SAME bin the stamp only ever moves forward. When the bin at
// the slot changes, any stamp binds — each bin carries its own generation
// counter, so an arriving bin's 4 is not "older" than the departing bin's
// 9, it is unrelated. Refusing it would make the new carrier report under
// a stamp that was never its own.
//
// The rule guards the epoch COLUMN, not the statement: a write carrying an
// older stamp still lands its count and its bin pointer. Those are separate
// facts and the count is the one the operator's tile renders.
//
// Column references on the right-hand side of an UPDATE read the row as it
// was before the write, so `active_bin_id` here is the bin that was bound.
// Takes three bind parameters, in epochArgs order.
const epochAssignOnBind = `active_bin_epoch=CASE
			WHEN active_bin_id IS ? AND active_bin_epoch > ? THEN active_bin_epoch
			ELSE ? END`

// epochAssignForBoundBin is the same rule for statements that do NOT move
// the bin pointer. Here the stamp arrives naming a carrier, so it lands only
// if that carrier is the one already bound at the slot — and then only
// forward. The default is to keep what is there.
//
// The difference from epochAssignOnBind is deliberate and is the whole
// distinction between the two shapes. A binding write says "this carrier is
// here now, at this generation", so a stamp for a different carrier is the
// point of the write. A stamp-only write says "the carrier you are holding
// has moved on a generation", and if the slot is holding something else then
// the message is about a carrier that is not here — writing it would put one
// carrier's generation on another's counts.
//
// ONE STAMP-ONLY WRITE DOES NOT USE THIS RULE. HandleBinEpochRefresh routes
// through SetActiveBinIDAndEpoch, which uses epochAssignOnBind, and is correct
// only because the handler refuses the not-here case in Go before it reaches
// the store. Deleting that guard on the reasoning that the SQL covers it would
// let a refresh for a departed carrier bind its stamp at this slot.
//
// Takes the same three bind parameters, in the same epochArgs order.
const epochAssignForBoundBin = `active_bin_epoch=CASE
			WHEN active_bin_id IS ? AND active_bin_epoch < ? THEN ?
			ELSE active_bin_epoch END`

// rememberDepartedBin records, on every statement that writes active_bin_id,
// the bin the slot held before the write and that bin's stamp. Right-hand
// columns read the row as it was, so when the write empties the slot (or
// replaces the bin) last_bin_id / last_bin_epoch become the carrier that just
// left, at the generation it left with. When the slot was already empty they
// keep what they had. It takes no bind parameters and rides the statement that
// already moves the pointer, so remembering costs no statement.
//
// Read by BindEmptySlotUnlessDeparted, and by nothing else.
const rememberDepartedBin = `last_bin_id=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_id ELSE last_bin_id END,
		last_bin_epoch=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_epoch ELSE last_bin_epoch END`

// releasedEmptyOnBind keeps or clears released_empty (Lane H R3, DECISIONS
// D12) on a statement that writes active_bin_id and the count. The flag
// belongs to the carrier the release declared empty, so a different carrier
// (or none) clears it, and so does the same carrier given a count above 0 (a
// LOAD, or Core announcing parts in it). The same carrier re-bound at 0 keeps
// it, and that case is not hypothetical: the release's own echo (Core's
// generation bump after an empty release, uop_adjustment {B, 0, E+1}) re-binds
// the released carrier through SetRuntimeWithBinAndEpoch, and clearing there
// would charge the released bin again for the rest of its stay.
//
// Right-hand columns read the row as it was. Takes two bind parameters: the
// incoming bin, then the incoming count. No statement of its own.
const releasedEmptyOnBind = `released_empty=CASE WHEN active_bin_id IS ? AND ? <= 0 THEN released_empty ELSE 0 END`

// releasedEmptyOnPointer is the same rule for a pointer write that carries no
// count (SetActiveBinID, SetActiveBinIDAndEpoch): the same carrier keeps the
// flag, any other clears it. One bind parameter: the incoming bin.
const releasedEmptyOnPointer = `released_empty=CASE WHEN active_bin_id IS ? THEN released_empty ELSE 0 END`

// epochArgs supplies either rule's three bind parameters: the bin the write
// is for, then the incoming stamp twice (once to compare, once to store).
func epochArgs(activeBinID any, deltaEpoch int64) []any {
	return []any{activeBinID, deltaEpoch, deltaEpoch}
}

// SetRuntimeWithBinAndEpoch updates active_claim_id, active_bin_id,
// active_bin_epoch, and remaining_uop_cached atomically. Same as
// SetRuntimeWithBin but also writes the epoch.
//
// Used where the epoch arrives OUTSIDE the delivery envelope, and there are two
// such callers, not one: ManualLoad (the operator imprint, epoch from Core's
// LoadBin reply) and BindFromCore (Core's count adjustment for the bound bin,
// handler_uop_adjustment.go). Naming only ManualLoad is how a second writer went
// missing from every doc that lists who stamps this column. (The
// changeover-cancel re-bind wrote here too, from a node-bins poll; it binds on
// Core's landing now, the reseat, through BindLanding.)
//
// The epoch is subject to epochAssignOnBind; the other three columns are
// written unconditionally. It does NOT touch hold_stopped: its callers are a
// hand load, which lifts the stop, and Core's count, which lifts it only when
// a person counted (U1); each caller lifts it in its own transaction
// (LiftSeatStop). db is a DBTX so a hand load (D4) or a person's count (D5)
// shares a transaction with the hold's drop and its row.
func SetRuntimeWithBinAndEpoch(db DBTX, processNodeID int64, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOPCached int) error {
	args := []any{activeBinID, remainingUOPCached, activeClaimID, activeBinID}
	args = append(args, epochArgs(activeBinID, deltaEpoch)...)
	args = append(args, remainingUOPCached, processNodeID)
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnBind+`, active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`, args...)
	return err
}

// SetCountFenced writes a count Core fenced (protocol.UOPAdjustment.AsOfNet)
// for the carrier bound at this slot, and records the count's AsOfSeq with the
// carrier and generation it belongs to, in the same statement. Reports whether
// it landed.
//
// It does not land when the slot no longer holds binID at deltaEpoch (the
// caller read the runtime row before computing the count), or when the slot
// has already taken a fenced count for the same carrier and generation at a
// higher AsOfSeq: that count was taken later in the station's stream, and this
// one is a late delivery of an older count. An equal AsOfSeq lands (a
// redelivery, or two counts with no message applied between them). Both
// refusals are the WHERE clause of the write, so they cost no statement. db is
// a DBTX so a person's count shares a transaction with the hold it clears (D5).
//
// The seq is kept with its (bin, epoch) rather than alone because the carrier
// at a slot changes through writers that know nothing of it: a seq recorded for
// one carrier's stream says nothing about another's.
func SetCountFenced(db DBTX, processNodeID, binID, deltaEpoch int64, remainingUOPCached int, asOfSeq int64) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached=?, adj_bin_id=?, adj_bin_epoch=?, adj_as_of_seq=?, updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id=? AND active_bin_epoch=?
		  AND NOT (adj_bin_id IS ? AND adj_bin_epoch=? AND adj_as_of_seq > ?)`,
		remainingUOPCached, binID, deltaEpoch, asOfSeq,
		processNodeID, binID, deltaEpoch,
		binID, deltaEpoch, asOfSeq)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// BindEmptySlotUnlessDeparted is SetRuntimeWithBinAndEpoch for a bind into
// a slot the caller read as empty, refused when the bin is the one that last
// left this slot and the stamp is older than the one it left with. Reports
// whether the bind landed.
//
// It is the one epoch write the same-bin rule cannot guard. An empty slot has
// no bound bin to compare with, so epochAssignOnBind sees a change of carrier
// and takes any stamp. A delayed correction for a carrier that has since left
// would then rebind it here, under a generation that has ended. The slot's
// record of what left it (last_bin_id / last_bin_epoch, see
// rememberDepartedBin) makes the comparison possible. A different bin, or the
// same bin at an equal or newer stamp, binds as before.
//
// The refusal is the WHERE clause of the bind itself, so it costs no
// statement. A bind that lands clears hold_stopped (D3, U1: a person's count
// binding a cart). db is a DBTX so a person's count that binds over a seat's
// pile drops it in the same transaction (U2, engine bindEndingHold).
func BindEmptySlotUnlessDeparted(db DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOPCached int) (bool, error) {
	args := []any{binID, remainingUOPCached, activeClaimID, binID}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, remainingUOPCached, processNodeID, binID, deltaEpoch)
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnBind+`, active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, remaining_uop_cached=?,
		hold_stopped=0, updated_at=datetime('now')
		WHERE process_node_id=?
		  AND NOT (active_bin_id IS NULL AND last_bin_id IS ? AND last_bin_epoch > ?)`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// LandingBind is one landing's bind (Lane H, H.4): the carrier Core placed at
// this seat, its count and generation, and its placement stamp.
//
// PlacedSeq nil is a bind with no stamp: it lands only into an empty slot or
// onto the same bin, never over a different carrier. A stamped landing ignores
// that: the stamp decides.
type LandingBind struct {
	BinID     int64
	Epoch     int64
	Count     int
	PlacedSeq *int64
}

// BindLanding is THE landing bind (Lane H, H.4; DECISIONS D10): one statement
// whose refusals are its WHERE, the shape of BindEmptySlotUnlessDeparted.
// Reports whether it landed.
//
// Refused, writing nothing:
//   - a stamped landing not newer than the one the seat last bound
//     (placed_seq IS NULL OR placed_seq < :seq). This is the general guard:
//     a redelivered landing carries the stamp it bound with, an overtaken one
//     an older stamp, so neither re-binds a carrier that has left, whatever
//     way it left and whatever has been bound since (DESIGN-H §5 L1–L10). The
//     one-deep last_bin memory and the generation cannot see those;
//   - the carrier that last left this empty slot at a newer generation (the
//     departed guard, kept for the unstamped binds);
//   - an unstamped bind onto a different carrier.
//
// Landed: the pointer and the generation (epochAssignOnBind, forward only for
// the same bin), and placed_seq when stamped. THE SAME BIN ALREADY BOUND AT AN
// EQUAL OR NEWER GENERATION KEEPS ITS COUNT (H.4): Core's number is the
// arrival's, and the ticks the line counted since are in the Edge's. It keeps
// released_empty with it (R3: the carrier the release declared empty stays
// declared). Otherwise the count is Core's, and released_empty follows
// releasedEmptyOnBind. hold_stopped (D3) goes the same way: kept for the same
// bin (a re-landing is not a new cart), cleared by any other carrier.
//
// The claim is left as it is: a carrier arriving changes what is on the seat,
// not what the node makes or uses. The identity is written by the caller
// through the lineside doorway (Engine.recordLinesideCarrier).
//
// placed_seq is written here and nowhere else. Every leave keeps it; a
// person's bind (ManualLoad, the count correction, the cancel reconcile)
// leaves it as it is.
//
// activePull is the seat's active_pull as the bind left it (the statement's
// RETURNING, no read of its own), for the landing's relight of a dark
// sequential pair (engine lightDarkSequentialPair). db is a DBTX so a bind
// that ends a hold (D4: a cart no order of this Edge's delivered) shares a
// transaction with the hold's drop and its row (engine landSeat).
func BindLanding(db DBTX, processNodeID int64, l LandingBind) (landed, activePull bool, err error) {
	var seq any
	if l.PlacedSeq != nil {
		seq = *l.PlacedSeq
	}
	args := []any{
		// released_empty: kept with the kept count, else releasedEmptyOnBind.
		l.BinID, l.Epoch, l.BinID, l.Count,
		// remaining_uop_cached: kept for the same bin at >= generation.
		l.BinID, l.Epoch, l.Count,
		// hold_stopped: kept for the same bin, cleared by another carrier.
		l.BinID,
		l.BinID,
	}
	args = append(args, epochArgs(l.BinID, l.Epoch)...)
	args = append(args, seq, seq,
		processNodeID,
		seq, seq,
		seq, l.BinID,
		l.BinID, l.Epoch)
	err = db.QueryRow(`UPDATE process_node_runtime_states SET
		released_empty=CASE WHEN active_bin_id IS ? AND active_bin_epoch >= ? THEN released_empty
		                    ELSE (CASE WHEN active_bin_id IS ? AND ? <= 0 THEN released_empty ELSE 0 END) END,
		remaining_uop_cached=CASE WHEN active_bin_id IS ? AND active_bin_epoch >= ? THEN remaining_uop_cached ELSE ? END,
		hold_stopped=CASE WHEN active_bin_id IS ? THEN hold_stopped ELSE 0 END,
		active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`,
		placed_seq=CASE WHEN ? IS NULL THEN placed_seq ELSE ? END,
		updated_at=datetime('now')
		WHERE process_node_id=?
		  AND (? IS NULL OR placed_seq IS NULL OR placed_seq < ?)
		  AND (? IS NOT NULL OR active_bin_id IS NULL OR active_bin_id = ?)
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

// SetActiveBinID writes only the active_bin_id pointer on a runtime
// row, leaving the claim, UOP, and order pointers untouched. NO PRODUCTION
// CALLER: a carrier leaves through carrierLeft / carrierLeftAtPickup
// (ClearActiveBinAndCount, LeaveAtPickup), which clear the count with the
// pointer, and a carrier binds through the landing and bind writers. Test
// fixtures bind and clear a seat with it.
func SetActiveBinID(db *sql.DB, processNodeID int64, activeBinID *int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnPointer+`, active_bin_id=?, `+rememberDepartedBin+`, updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeBinID, activeBinID, processNodeID)
	return err
}

// ClearActiveBinAndCount clears active_bin_id and zeroes
// remaining_uop_cached in ONE statement, leaving the claim and both order
// pointers alone. The pointer/count half of the carrier-left verb
// (uop.ClearActiveBin, called only from Engine.carrierLeft): the count on the
// row is the departed bin's, and a count surviving the bin it describes is
// read by the pickup→delivery window's readers as material that is no longer
// there. Atomic because a tick landing between two separate writes could see
// an empty slot still carrying its old count, which is exactly the state the
// departure exists to end.
//
// The identity half is NOT here: the verb records the departure through the
// engine's lineside doorway right after this statement, so the one place
// that writes the identity also names who cleared it.
//
// wasBound reports whether a carrier was bound before the clear, which the
// verb needs to record a departure only when one happened. It is the
// statement's own answer, so a seat with a carrier costs one statement as
// before; an already-empty seat takes a second, which zeroes its count and
// flag as the one statement always did.
func ClearActiveBinAndCount(db *sql.DB, processNodeID int64) (wasBound bool, err error) {
	// released_empty goes with the carrier it describes (Lane H R3, D12).
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=NULL, `+rememberDepartedBin+`, remaining_uop_cached=0, released_empty=0,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id IS NOT NULL`,
		processNodeID)
	if bound, err := oneRow(res, err); err != nil || bound {
		return bound, err
	}
	_, err = db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=0, released_empty=0,
		updated_at=datetime('now') WHERE process_node_id=?`, processNodeID)
	return false, err
}

// ClearActiveBinIfBound is ClearActiveBinAndCount for one named carrier: the
// pointer and the count go, in one statement, only while binID is the carrier
// bound. A caller that read the seat before taking countMu (the admin Move's
// Released announcement, Order B's completion) names the carrier it saw, and
// a carrier that landed in between keeps its pointer and its count: the check
// and the clear are one statement, so nothing can land between them and the
// clear costs no read of its own (TestEmptySlotGuard_CostsNoStatement). A seat
// bound to another carrier, or to none, is not written. cleared reports
// whether binID was the one bound. Pinned by
// TestCarrierLeftIfBound_ALandingInTheWindowStands.
//
// endedSeq is the placement stamp of the move that ended the carrier's stay
// (protocol.UOPAdjustment.PlacedSeq on a Released), 0 for none. A seat bound at
// a newer stamp holds a landing that move did not end, the same carrier
// brought back, and is not written: a late Released no longer clears it. The
// refusal is the statement's WHERE, +0 statements. A seat with no stamp (bound
// by a path that sends none) is cleared as before. Pinned by
// TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain.
func ClearActiveBinIfBound(db *sql.DB, processNodeID, binID, endedSeq int64) (cleared bool, err error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=NULL, `+rememberDepartedBin+`, remaining_uop_cached=0, released_empty=0,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id=?
		  AND (? = 0 OR placed_seq IS NULL OR placed_seq <= ?)`,
		processNodeID, binID, endedSeq, endedSeq)
	return oneRow(res, err)
}

// LeaveAtPickup is ClearActiveBinAndCount for the robot's pickup (Lane H,
// DECISIONS D11), in the same one statement (+0):
//
//   - last_bin_epoch remembers max(active_bin_epoch, pickupEpoch): the lift
//     ended the carrier's generation at pickupEpoch, so a redelivered landing
//     of it at the generation it held here is refused by the departed rule
//     (DESIGN-H §11(e); L1/L2 of §5);
//   - hold ticks are added to pending_uop_delta with part holdPart: the ticks
//     counted after the lift that had been charged to the carrier (R4), which
//     the next carrier of the part takes (R2). The caller decides hold under
//     D12's rule (a hold of another part is kept, and these are not held).
//
// pickupEpoch 0 (a Core that predates it) and hold 0 write what
// ClearActiveBinAndCount writes.
func LeaveAtPickup(db *sql.DB, processNodeID, pickupEpoch int64, hold int, holdPart string) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		last_bin_id=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_id ELSE last_bin_id END,
		last_bin_epoch=CASE WHEN active_bin_id IS NOT NULL THEN MAX(active_bin_epoch, ?) ELSE last_bin_epoch END,
		active_bin_id=NULL, remaining_uop_cached=0, released_empty=0,
		pending_uop_delta=pending_uop_delta + ?,
		pending_uop_payload=CASE WHEN ? != 0 THEN ? ELSE pending_uop_payload END,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		pickupEpoch, hold, hold, holdPart, processNodeID)
	return err
}

// SetActiveBinIDAndEpoch writes active_bin_id and active_bin_epoch
// together without touching claim or count. Two callers: BindActiveBin (L1
// retrieve confirm at a loader, epoch from Core's LoadBin reply, count already
// set by the delivery handler) and HandleBinEpochRefresh (a stamp-only
// re-anchor from Core's push, which passes the bound bin id straight back).
// The epoch is subject to epochAssignOnBind.
func SetActiveBinIDAndEpoch(db *sql.DB, processNodeID int64, activeBinID *int64, deltaEpoch int64) error {
	args := []any{activeBinID, activeBinID}
	args = append(args, epochArgs(activeBinID, deltaEpoch)...)
	args = append(args, processNodeID)
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnPointer+`, active_bin_id=?, `+rememberDepartedBin+`, `+epochAssignOnBind+`, updated_at=datetime('now')
		WHERE process_node_id=?`, args...)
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
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		lineside_payload_code=?, lineside_payload_known=?, lineside_source=?, lineside_at=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		payloadCode, known, source, clock.Now().UTC().Format(helpers.TimeLayout), processNodeID)
	return err
}

// UpdateRuntimeOrders writes BOTH order pointers on a runtime row.
//
// PREFER SetRuntimeActiveOrder / SetRuntimeStagedOrder. This one is an absolute
// two-column write: whatever you pass for a slot becomes that slot's value,
// including NULL, so calling it to set one pointer silently destroys the other.
// That is the hazard ClearRuntimeOrderRefs below was written to avoid and this
// function was not — the clear path got the identity-preserving CASE treatment,
// the set path stayed blind.
//
// The overwhelmingly common mistake is `UpdateRuntimeOrders(node, &order.ID, nil)`
// to mean "this node's active order is now N". It also means "and this node has
// no staged order", which is a claim the caller usually has no business making:
// a two-robot swap's sibling leg lives in the other slot.
//
// Legitimate uses are the ones that genuinely decide both slots at once — a swap
// dispatch that just created (or deliberately did not create) each leg. Those
// callers know both answers. Everyone else wants a partial setter.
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

// ClearRuntimeOrderRefs nulls every runtime order pointer that references
// orderID, leaving the sibling slot and every other row untouched. Called
// when an order reaches a non-success terminal state, so a dead order can
// never keep a node's slot occupied.
//
// The two slots are cleared independently: a two-robot swap whose supply
// leg is skipped must keep pointing at its surviving evac leg, and vice
// versa. A blanket (nil, nil) write would drop the live sibling too.
//
// Keyed by order id rather than by node because one Core node fans out to
// several process_nodes rows and an order's own process_node_id may be
// nil — "wherever this order is referenced" is the only formulation that
// reliably drops every reference. Mirrors the boot-time cleanup in
// migrations.go (v25b), which is otherwise the only thing that clears
// these pointers.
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

// SetRuntimeReleaseCount writes the outgoing carrier's count at its release,
// whether the release declared it empty, and the release itself, in one
// statement.
//
// released_empty is set when the release declares 0 or below (RELEASE EMPTY,
// an underpack, a send-back with nothing left, a cart drawn past 0) and
// cleared when it declares a count: a bin released as empty is not charged
// afterwards (the pile, then the strokes are logged), while a count release
// keeps charging the bin until the lift (Lane H R1/R3, DECISIONS D12; decision
// 55). The release is recorded as released_bin_id / released_count /
// released_at (at, the engine's clock), the last cart off a stroke logged with
// no cart of its part names. It rides the count write the release already
// ran, so it costs no statement.
func SetRuntimeReleaseCount(db *sql.DB, processNodeID int64, remainingUOPCached int, at time.Time) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached=?, released_empty=?, released_bin_id=active_bin_id, released_count=?, released_at=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		remainingUOPCached, remainingUOPCached <= 0, remainingUOPCached, at.UTC().Format(helpers.TimeLayout), processNodeID)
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

// SeatAsRead is the seat a PLC tick read before it took the Edge's count lock:
// the carrier bound (nil for none) and its generation, whether it was released
// empty, and the hold. The tick's write names it in its WHERE, so a release, a
// pickup, a landing or a replayed hold written between the read and the write
// refuses the write instead of being overwritten.
//
// Count is the bound carrier's count as read. Only ChargeSeatUOPStrict names it
// in its WHERE: its split between the bin and the hold is decided on that
// count. The other writers move the count by a delta, so a count written in
// between stands and the tick lands on top of it; seatUnchangedSQL leaves it
// out for them.
//
// Stopped is the seat's stop flag (hold_stopped) as read: a seat stopped or
// unstopped since the read refuses the write, like a hold written since.
type SeatAsRead struct {
	BinID         *int64
	Epoch         int64
	ReleasedEmpty bool
	Pending       int64
	Count         int
	Stopped       bool
}

// SeatAsReadOf is the seat as rt holds it.
func SeatAsReadOf(rt *RuntimeState) SeatAsRead {
	return SeatAsRead{BinID: rt.ActiveBinID, Epoch: rt.ActiveBinEpoch, ReleasedEmpty: rt.ReleasedEmpty,
		Pending: rt.PendingUOPDelta, Count: rt.RemainingUOPCached, Stopped: rt.HoldStopped}
}

// SeatUnchanged is the WHERE that refuses a seat changed since it was read,
// with its arguments, for a statement on another table that is guarded by the
// seat (store.DB.LogNoCartStroke): it reads process_node_runtime_states.
func SeatUnchanged(processNodeID int64, seat SeatAsRead) (string, []any) {
	return seatUnchangedSQL, seatArgs(processNodeID, seat)
}

// seatUnchangedSQL is the WHERE that refuses a seat changed since it was read
// (its args are seatArgs).
const seatUnchangedSQL = `process_node_id=? AND active_bin_id IS ? AND active_bin_epoch=?
		AND released_empty=? AND pending_uop_delta=? AND hold_stopped=?`

func seatArgs(processNodeID int64, seat SeatAsRead) []any {
	var bin any
	if seat.BinID != nil {
		bin = *seat.BinID
	}
	return []any{processNodeID, bin, seat.Epoch, boolInt(seat.ReleasedEmpty), seat.Pending, boolInt(seat.Stopped)}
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
// was still as read; false writes nothing. db is a DBTX so the write can share
// a transaction with the hold_dropped rows that end a no-bin episode.
func ChargeSeatUOP(db DBTX, processNodeID int64, delta int, clearPending bool, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached = remaining_uop_cached + ?,
		pending_uop_delta = CASE WHEN ? = 1 THEN 0 ELSE pending_uop_delta END,
		pending_uop_payload = CASE WHEN ? = 1 THEN '' ELSE pending_uop_payload END,
		updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{delta, boolInt(clearPending), boolInt(clearPending)}, seatArgs(processNodeID, seat)...)...)
	return oneRow(res, err)
}

// ChargeSeatUOPStrict is the strict-pack charge (engine chargeStrict): the
// bound carrier takes MAX(0, MIN(avail, pack - count)) of the avail offered to
// it, and the seat's hold becomes hold of holdPart, in one statement, on the
// seat as the tick read it AND the count it read. avail is the tick's input,
// plus the hold when the hold is the tick's part and not over the pack.
//
// THE COUNT IS PINNED because the caller split avail between the bin and the
// hold on the count it read: a count written in between (a person's, a
// landing's) refuses the write, and the tick re-reads the seat and splits
// again. The MIN/MAX in the statement is the guard the caller's split mirrors:
// a count at or past the pack takes 0 and is never written down.
//
// db is a DBTX so the write can share a transaction with the hold_dropped
// outbox rows it describes. Reports whether the seat was still as read; false
// writes nothing.
func ChargeSeatUOPStrict(db DBTX, processNodeID int64, avail, pack, hold int, holdPart string, seat SeatAsRead) (bool, error) {
	args := append([]any{avail, pack, hold, holdPart}, seatArgs(processNodeID, seat)...)
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		remaining_uop_cached = remaining_uop_cached + MAX(0, MIN(?, ? - remaining_uop_cached)),
		pending_uop_delta = ?, pending_uop_payload = ?,
		updated_at=datetime('now')
		WHERE `+seatUnchangedSQL+` AND remaining_uop_cached=?`,
		append(args, seat.Count)...)
	return oneRow(res, err)
}

// HoldSeatUOP adds delta to the seat's hold and records its part (Lane H R2,
// DECISIONS D12), on the seat as the tick read it: with no carrier chargeable,
// or one released empty. A carrier bound since refuses it, and the tick charges
// that carrier instead. Reports whether the seat was still as read. db is a
// DBTX for the same reason as ChargeSeatUOP's.
func HoldSeatUOP(db DBTX, processNodeID int64, delta int, part string, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = pending_uop_delta + ?, pending_uop_payload=?, updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{delta, part}, seatArgs(processNodeID, seat)...)...)
	return oneRow(res, err)
}

// SetSeatHold replaces the seat's hold with hold of part (0 and "" drop it),
// on the seat as the caller read it: a carrier bound or left, a released-empty
// flag or a hold written since refuses it (seatUnchangedSQL). It never moves
// the count. The produce hold's
// drops write through it (engine writeSeatWithDrops), and a drop that is
// refused writes no hold_dropped row. db is a DBTX so the write shares a
// transaction with the rows that describe it. Reports whether the seat was
// still as read.
func SetSeatHold(db DBTX, processNodeID int64, hold int, part string, seat SeatAsRead) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = ?, pending_uop_payload = ?, updated_at=datetime('now')
		WHERE `+seatUnchangedSQL,
		append([]any{hold, part}, seatArgs(processNodeID, seat)...)...)
	return oneRow(res, err)
}

// DropSeatHold drops a seat's standing hold of pile, which the caller read
// under the engine's count lock: a bind no order of this Edge's placed (D4) or
// a person's count (D5) ends it. It runs on the transaction of that bind or
// count, beside the hold_dropped row that records it; a hold that is no longer
// pile refuses (false), and the caller rolls the whole transaction back.
func DropSeatHold(db DBTX, processNodeID, pile int64) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = 0, pending_uop_payload = '', updated_at=datetime('now')
		WHERE process_node_id=? AND pending_uop_delta=?`, processNodeID, pile)
	return oneRow(res, err)
}

// StopSeatHold sets the produce seat's stop flag (hold_stopped, D3): the seat
// threw away a pile that would have passed one pack and sets nothing aside
// until another cart binds here or a person enters a count (U1). Unguarded:
// its one caller, engine throwAwayPile, runs it on the transaction of the
// seat's own guarded write, after that write landed, under the engine's count
// lock.
func StopSeatHold(db DBTX, processNodeID int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET hold_stopped=1, updated_at=datetime('now')
		WHERE process_node_id=?`, processNodeID)
	return err
}

// LiftSeatStop clears the produce seat's stop flag (hold_stopped): a person's
// count, on any path, or a hand load lifts it (U1). The landing and the staged
// bind clear it in their own statements (another cart; a re-landing of the
// cart bound keeps it). Unguarded: its callers (engine writeCountClearingHold,
// bindEndingHold) run it on the transaction of their write, after that write
// landed, under the engine's count lock, and only for a seat they read
// stopped.
func LiftSeatStop(db DBTX, processNodeID int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET hold_stopped=0, updated_at=datetime('now')
		WHERE process_node_id=?`, processNodeID)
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

// activePullExecer is the minimal write-only interface satisfied by
// both *sql.DB and *sql.Tx. SetActivePull accepts it so the A/B flip
// path can wrap its two writes in a single transaction (Item 5);
// callers without a tx pass *sql.DB and get autocommit behavior.
type activePullExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// SetActivePull marks a node as the active pull point for A/B cycling.
// Only the active-pull node gets counter delta decrements.
func SetActivePull(db activePullExecer, processNodeID int64, active bool) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET active_pull=?, updated_at=datetime('now') WHERE process_node_id=?`,
		active, processNodeID)
	return err
}
