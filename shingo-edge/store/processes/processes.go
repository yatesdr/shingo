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
	"strings"
	"time"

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
// tombstone" (Edge v64). Every process-row write in this package carries it
// (Delete spells it out in its tombstone UPDATE), so a tombstone takes no
// write and is tombstoned once.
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
	COALESCE(s.name, ''), COALESCE(p.name, ''), lc.id, n.loader_window`

// liveNodes is the WHERE fragment for "process_nodes that still exist as far as
// the plant is concerned". Applied to the LIST paths, which are pickers and
// board sources, and NOT to GetNode / GetNodeByCoreNodeName, which resolve an
// id or a name somebody already holds — the same split as liveStyles.
const liveNodes = ` n.deleted_at IS NULL`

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
// its active bin, lowest id first: the pickup's question, a carrier lifted at
// a place leaving every seat there that holds it (Engine.leaveSeatsAtLift;
// the caller matches the place). Retired rows are included: the landing binds
// a retired row when no live row carries the name (GetNodeByCoreNodeName), so
// the lift that ends that stay must find it. More than one row is a carrier
// recorded at two places.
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

// DeleteNode retires a process_node: in one transaction it sets deleted_at,
// deletes the node's runtime row (stale runtime state for a node nobody can
// address shows as a phantom badge) and deletes its lineside piles (stock at a
// retired cell is a number Core would mirror with no place to put it). The row
// stays because changeover history names it; why, with the process delete's
// other children, is docs/data-model.md, "Deleting on the Edge".
// PIN: TestRetireNode_DeletesThePileRowsAndKeepsTheNode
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

// RuntimesForNodes returns the existing runtime rows for a set of
// process_nodes in one query, keyed by process_node_id; a node with no row is
// absent. It is EnsureRuntime's read half without the insert, so a caller
// walking a node set pays one SELECT, not one per node (store.Open sets
// SetMaxOpenConns(1)). A caller standing in for EnsureRuntime ensures the ids
// that come back missing; one standing in for GetRuntime skips them.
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

// EnsureRuntime returns the runtime row for a process_node, inserting a fresh
// one when none exists; INSERT OR IGNORE keeps concurrent callers (the tick,
// an HMI handler, the station service) from racing. A fresh row takes the
// line's auto-reorder switch: a line whose last flip (auto_reorder_flips,
// FlipAutoReorder) switched it off starts the new position off, with that
// flip's who and when, in the same INSERT; a line never flipped, or last
// switched on, starts it on.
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

// SetRuntimeClaimCountAndEpoch writes active_claim_id and
// remaining_uop_cached and advances the stamp for the carrier the write
// names, leaving the bin pointer alone: a count Core made for the bound
// carrier with its new stamp (a clear's zero, an unfenced Record Count;
// engine setSeatCountLocked), the carrier not moving. binID is the carrier
// Core named; the epoch lands only if it is the one bound here
// (epochAssignForBoundBin).
func SetRuntimeClaimCountAndEpoch(db *sql.DB, processNodeID int64, activeClaimID *int64, remainingUOPCached int, binID, deltaEpoch int64) error {
	args := []any{activeClaimID, remainingUOPCached}
	args = append(args, epochArgs(binID, deltaEpoch)...)
	args = append(args, processNodeID)
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_claim_id=?, remaining_uop_cached=?, `+epochAssignForBoundBin+`, updated_at=datetime('now')
		WHERE process_node_id=?`, args...)
	return err
}

// SetRuntimeWithBin writes active_claim_id, active_bin_id and
// remaining_uop_cached in one statement. No production caller; test fixtures
// seed runtime rows with it. It writes no lineside identity: that goes through
// the engine's doorway (Engine.recordLinesideCarrier), which names who said it.
func SetRuntimeWithBin(db *sql.DB, processNodeID int64, activeClaimID, activeBinID *int64, remainingUOPCached int) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET
		`+releasedEmptyOnBind+`, active_claim_id=?, active_bin_id=?, `+rememberDepartedBin+`, remaining_uop_cached=?,
		updated_at=datetime('now')
		WHERE process_node_id=?`,
		activeBinID, remainingUOPCached, activeClaimID, activeBinID, remainingUOPCached, processNodeID)
	return err
}

// epochAssignOnBind is the active_bin_epoch rule for a statement that binds a
// carrier (writes active_bin_id). The column copies Core's bins.delta_epoch,
// the generation Core uses to discard a bin's previous life's counts, and
// Core's messages can arrive out of order (a failed publish stays pending
// while the ones behind it go). So for the same bin the stamp only moves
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
// would put one carrier's generation on another's counts. HandleBinEpochRefresh
// writes through SetActiveBinIDAndEpoch (the binding rule), safe only because
// it refuses a carrier not bound here before it reaches the store. Three bind
// parameters (epochArgs).
// PIN: TestClearBin_IgnoresTheEpochWhenADifferentCarrierIsBound
// PIN: TestBinEpochRefresh_IgnoredWhenTheCarrierIsNotBoundHere
const epochAssignForBoundBin = `active_bin_epoch=CASE
			WHEN active_bin_id IS ? AND active_bin_epoch < ? THEN ?
			ELSE active_bin_epoch END`

// rememberDepartedBin rides every statement that writes active_bin_id but
// LeaveAtPickup (which writes its own variant): last_bin_id / last_bin_epoch
// become the bin the slot held before the write, at its stamp (right-hand
// columns read the row as it was); an already-empty slot keeps what it had.
// No bind parameters, no statement of its own. The departed guards of
// BindEmptySlotUnlessDeparted and BindLanding read it.
const rememberDepartedBin = `last_bin_id=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_id ELSE last_bin_id END,
		last_bin_epoch=CASE WHEN active_bin_id IS NOT NULL THEN active_bin_epoch ELSE last_bin_epoch END`

// releasedEmptyOnBind keeps or clears released_empty on a statement that
// writes active_bin_id and the count. The flag belongs to the carrier the
// release declared empty: another carrier (or none) clears it, and so does the
// same carrier given a count above 0 (a LOAD, or Core announcing parts in it).
// The same carrier re-bound at 0 keeps it: the release's own echo (Core's
// generation bump, uop_adjustment {B, 0, E+1}) re-binds it through
// SetRuntimeWithBinAndEpoch, and clearing there would charge the released bin
// again. Two bind parameters: the incoming bin, then the incoming count.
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

// SetRuntimeWithBinAndEpoch is SetRuntimeWithBin that also writes the epoch
// (under epochAssignOnBind), for an epoch that arrives outside the delivery
// envelope. Two callers: ManualLoad (the operator's load, epoch from Core's
// LoadBin reply) and BindFromCore (Core's count adjustment for the bound bin).
// It leaves hold_stopped alone: a hand load lifts the stop, and Core's count
// lifts it only when a person counted, each caller in the transaction it runs
// this write in (LiftSeatStop). db is a DBTX so that transaction also holds the
// hold's drop and its row.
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
// for the carrier bound at this slot and records its AsOfSeq with that carrier
// and generation, in one statement; it reports whether it landed. It does not
// land when the slot no longer holds binID at deltaEpoch, or already took a
// fenced count for the same carrier and generation at a higher AsOfSeq (a late
// delivery of an older count); an equal AsOfSeq lands (a redelivery). The seq
// is kept with its (bin, epoch) because writers that know nothing of it change
// the carrier. db is a DBTX so a person's count shares a transaction with the
// hold it clears.
// PIN: TestFence_OlderAdjustmentIsIgnored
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

// BindEmptySlotUnlessDeparted is SetRuntimeWithBinAndEpoch for a bind into a
// slot the caller read as empty, refused when binID last left this slot at a
// newer stamp (the record rememberDepartedBin keeps): epochAssignOnBind cannot
// guard it, an empty slot having no bound bin to compare. A different bin, or
// the same bin at an equal or newer stamp, binds. The refusal is the bind's
// WHERE (no statement of its own); a bind that lands clears hold_stopped. It
// reports whether it landed; db is a DBTX so a person's count that binds over
// a pile drops it in the same transaction (engine bindEndingHold).
// PIN: TestEmptySlotBind_RefusesADepartedCarriersOldStamp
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
}

// BindLanding is the landing's bind, one statement whose WHERE refuses a
// stamped landing not newer than the seat's placed_seq (a redelivery or an
// overtaken one), the carrier that last left this empty slot at a newer
// generation, and an unstamped bind onto another carrier. It writes the
// pointer, the generation (epochAssignOnBind) and, stamped, placed_seq (its
// one writer). The same bin already bound at an equal or newer generation
// keeps its count and released_empty (its ticks since arrival are the Edge's);
// else the count is Core's and released_empty follows releasedEmptyOnBind.
// hold_stopped stays for the same bin, clears for another. The claim stays; the
// caller writes the identity (Engine.recordLinesideCarrier) and gets activePull.
// PIN: TestPinH4_RedeliveredLandingKeepsTheTicks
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

// ClearActiveBinAndCount clears active_bin_id and zeroes remaining_uop_cached
// and released_empty in one statement, leaving the claim and the order
// pointers alone: the pointer/count half of the carrier-left verb
// (Engine.carrierLeft, through uop.Mutator.ClearActiveBin). One statement,
// because a tick between two writes would see an empty slot still carrying the
// departed bin's count. The identity half is the verb's, through the engine's
// lineside doorway. wasBound reports whether a carrier was bound, as the
// statement's own answer; an already-empty seat takes a second statement that
// zeroes its count and flag.
func ClearActiveBinAndCount(db *sql.DB, processNodeID int64) (wasBound bool, err error) {
	// released_empty goes with the carrier it describes.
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
// pointer and the count go, in one statement, only while binID is bound, so a
// carrier that landed after the caller's read (the admin Move's Released,
// Order B's completion) keeps both, at no read of its own. endedSeq is the
// placement stamp of the move that ended the stay
// (protocol.UOPAdjustment.PlacedSeq on a Released), 0 for none: a seat bound at
// a newer stamp is the carrier landed again and is not written; a seat with no
// stamp is cleared. cleared reports whether binID was cleared.
// PIN: TestCarrierLeftIfBound_ALandingInTheWindowStands
// PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain
// PIN: TestEmptySlotGuard_CostsNoStatement
func ClearActiveBinIfBound(db *sql.DB, processNodeID, binID, endedSeq int64) (cleared bool, err error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		active_bin_id=NULL, `+rememberDepartedBin+`, remaining_uop_cached=0, released_empty=0,
		updated_at=datetime('now')
		WHERE process_node_id=? AND active_bin_id=?
		  AND (? = 0 OR placed_seq IS NULL OR placed_seq <= ?)`,
		processNodeID, binID, endedSeq, endedSeq)
	return oneRow(res, err)
}

// LeaveAtPickup is ClearActiveBinAndCount for the robot's pickup, in one
// statement. last_bin_epoch remembers max(active_bin_epoch, pickupEpoch): the
// lift ended the carrier's generation, so a redelivered landing of it at the
// generation it held here is refused as departed. hold ticks of holdPart are
// added to pending_uop_delta: ticks counted after the lift and charged to the
// carrier, which the part's next carrier takes; the caller decides hold (a hold
// of another part is kept, and these are then not held). pickupEpoch 0 (from a
// Core that predates it) and hold 0 write what ClearActiveBinAndCount writes.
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

// SetRuntimeReleaseCount writes the outgoing carrier's count at its release,
// whether the release declared it empty, and the release itself, in the one
// count statement the release runs. released_empty is set when the release
// declares 0 or below (RELEASE EMPTY, an underpack, a send-back with nothing
// left, a cart drawn past 0) and cleared for a count: a bin released empty is
// not charged afterwards (its pile, then its strokes are logged), a counted one
// is charged until the lift. released_bin_id / released_count / released_at
// (at, the engine's clock) are the last cart off that LogNoCartStroke names.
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
// the carrier bound (nil for none) and its generation, the released-empty
// flag, the hold, the count and the stop flag (hold_stopped). The tick's write
// names it in its WHERE (seatUnchangedSQL), so a release, pickup, landing,
// replayed hold or stop written between the read and the write refuses the
// write instead of being overwritten. Count is in the WHERE of
// ChargeSeatUOPStrict alone, whose split between bin and hold is decided on
// it; the other writers move the count by a delta, so a count written in
// between stands and the tick lands on top.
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
// bound carrier takes MAX(0, MIN(avail, pack - count)) of avail and the seat's
// hold becomes hold of holdPart, in one statement, on the seat and the count
// as the tick read them. avail is the tick's input, plus the hold when it is
// the tick's part and not over the pack. The count is in the WHERE because the
// caller split avail on it: a count written in between (a person's, a
// landing's) refuses the write and the tick splits again. A count at or past
// the pack takes 0. db is a DBTX for the hold_dropped outbox rows; it reports
// whether the seat was still as read (false writes nothing).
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

// HoldSeatUOP adds delta to the seat's hold and records its part, on the seat
// as the tick read it: with no carrier chargeable, or one released empty. A
// carrier bound since refuses it, and the tick charges that carrier instead.
// Reports whether the seat was still as read. db is a DBTX for the same reason
// as ChargeSeatUOP's.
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
// under the engine's count lock: a bind no order of this Edge's placed or a
// person's count ends it. It runs on the transaction of that bind or
// count, beside the hold_dropped row that records it; a hold that is no longer
// pile refuses (false), and the caller rolls the whole transaction back.
func DropSeatHold(db DBTX, processNodeID, pile int64) (bool, error) {
	res, err := db.Exec(`UPDATE process_node_runtime_states SET
		pending_uop_delta = 0, pending_uop_payload = '', updated_at=datetime('now')
		WHERE process_node_id=? AND pending_uop_delta=?`, processNodeID, pile)
	return oneRow(res, err)
}

// StopSeatHold sets the produce seat's stop flag (hold_stopped): the seat
// threw away a pile that would have passed one pack and sets nothing aside
// until another cart binds here or a person enters a count. Unguarded:
// its one caller, engine throwAwayPile, runs it on the transaction of the
// seat's own guarded write, after that write landed, under the engine's count
// lock.
func StopSeatHold(db DBTX, processNodeID int64) error {
	_, err := db.Exec(`UPDATE process_node_runtime_states SET hold_stopped=1, updated_at=datetime('now')
		WHERE process_node_id=?`, processNodeID)
	return err
}

// LiftSeatStop clears the produce seat's stop flag (hold_stopped): a person's
// count, on any path, or a hand load lifts it. The landing and the staged bind
// clear it in their own statements (another cart; a re-landing of the cart
// bound keeps it). Unguarded: its caller (engine writeEndingHold, under
// writeCountClearingHold and bindEndingHold) runs it on the transaction of
// their write, after that write landed, under the engine's count lock, and
// only for a seat read stopped.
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
