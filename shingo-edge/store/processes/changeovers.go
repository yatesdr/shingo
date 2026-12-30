// changeovers.go — process_changeovers persistence: a changeover owns a
// station task per operator station and a node task per process_node it
// touches. Creating one is not here: it is one transaction that also sets
// the process's target_style_id and inserts process_nodes and runtime rows,
// so it lives in service ChangeoverService.Create.

package processes

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// Changeover, NodeTask and NodeTaskInput are aliases of the domain
// changeover types.
type (
	Changeover    = domain.Changeover
	NodeTask      = domain.NodeTask
	NodeTaskInput = domain.NodeTaskInput
)

// --- changeover header ---

const changeoverSelect = `c.id, c.process_id, c.from_style_id, c.to_style_id, c.state, c.called_by, c.notes,
		c.started_at, COALESCE(c.completed_at, ''), COALESCE(c.triggered_by, ''), COALESCE(c.verify_live_catid, ''),
		c.start_catid, c.end_catid, c.updated_at,
		COALESCE(p.name, ''), COALESCE(fs.name, ''), COALESCE(ts.name, '')`

func scanChangeover(scanner interface{ Scan(...any) error }) (Changeover, error) {
	var c Changeover
	var startedAt, completedAt, updatedAt string
	err := scanner.Scan(&c.ID, &c.ProcessID, &c.FromStyleID, &c.ToStyleID, &c.State, &c.CalledBy, &c.Notes,
		&startedAt, &completedAt, &c.TriggeredBy, &c.VerifyLiveCATID, &c.StartCATID, &c.EndCATID, &updatedAt,
		&c.ProcessName, &c.FromStyleName, &c.ToStyleName)
	if err != nil {
		return c, err
	}
	c.StartedAt = helpers.ScanTime(startedAt)
	if completedAt != "" {
		t := helpers.ScanTime(completedAt)
		c.CompletedAt = &t
	}
	c.UpdatedAt = helpers.ScanTime(updatedAt)
	return c, nil
}

// ListChangeovers returns every process_changeover for a process,
// newest first.
func ListChangeovers(db *sql.DB, processID int64) ([]Changeover, error) {
	return listChangeovers(db, processID, 0)
}

// ListRecentChangeovers is ListChangeovers bounded to the newest `limit` rows,
// for a caller asking what happened lately (service StationService's
// composer, engine's CATID suggestion and flow mint): the history grows for
// the plant's life, and idx_changeovers_process_started makes this an index
// scan that stops at the limit.
func ListRecentChangeovers(db *sql.DB, processID int64, limit int) ([]Changeover, error) {
	return listChangeovers(db, processID, limit)
}

func listChangeovers(db *sql.DB, processID int64, limit int) ([]Changeover, error) {
	q := `SELECT ` + changeoverSelect + `
		FROM process_changeovers c
		LEFT JOIN processes p ON p.id = c.process_id
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id
		WHERE c.process_id = ?
		ORDER BY c.started_at DESC`
	args := []any{processID}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Changeover
	for rows.Next() {
		c, err := scanChangeover(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetActiveChangeover returns the active (non-completed,
// non-cancelled) changeover for a process; sql.ErrNoRows when none is open.
func GetActiveChangeover(db DBTX, processID int64) (*Changeover, error) {
	c, err := scanChangeover(db.QueryRow(`SELECT `+changeoverSelect+`
		FROM process_changeovers c
		LEFT JOIN processes p ON p.id = c.process_id
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id
		WHERE c.process_id = ? AND c.state NOT IN ('completed', 'cancelled')
		ORDER BY c.started_at DESC LIMIT 1`, processID))
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// LatestChangeover is the process's open changeover, else the last one made,
// in one read; nil when it has none.
// PIN: TestLatestChangeover_TheOpenOneElseTheLastMade
func LatestChangeover(db DBTX, processID int64) (*Changeover, error) {
	c, err := scanChangeover(db.QueryRow(`SELECT `+changeoverSelect+`
		FROM process_changeovers c
		LEFT JOIN processes p ON p.id = c.process_id
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id
		WHERE c.id = (SELECT id FROM process_changeovers WHERE process_id = ?
			ORDER BY state IN ('completed', 'cancelled'), id DESC LIMIT 1)`, processID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// LastCompletedChangeovers is each process's last completed changeover, by
// process id: a cutover, or a switch that ran none. An open or a cancelled one
// made since flipped nothing and is passed over. One statement, a few newest
// rows of each process by idx_changeovers_process_started; a process none was
// completed at is absent.
func LastCompletedChangeovers(db DBTX) (map[int64]Changeover, error) {
	rows, err := db.Query(`SELECT ` + changeoverSelect + `
		FROM processes p
		JOIN process_changeovers c ON c.id = (SELECT id FROM process_changeovers
			WHERE process_id = p.id AND state = 'completed' AND completed_at IS NOT NULL ORDER BY started_at DESC, id DESC LIMIT 1)
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id`)
	if err != nil {
		return nil, fmt.Errorf("each process's last completed changeover: %w", err)
	}
	defer rows.Close()
	out := map[int64]Changeover{}
	for rows.Next() {
		c, err := scanChangeover(rows)
		if err != nil {
			return nil, fmt.Errorf("each process's last completed changeover: %w", err)
		}
		out[c.ProcessID] = c
	}
	return out, rows.Err()
}

// GetChangeoverByID returns one changeover, or nil when the row is gone.
//
// The demand reconciler needs the row BY ID rather than by process:
// "is this process mid-changeover" and "did THIS changeover end, and how"
// are different questions, and only the second can distinguish
// changeover_complete from cancelled. Merging them would hide every
// abandoned changeover behind the successful one that followed it.
func GetChangeoverByID(db *sql.DB, id int64) (*Changeover, error) {
	c, err := scanChangeover(db.QueryRow(`SELECT `+changeoverSelect+`
		FROM process_changeovers c
		LEFT JOIN processes p ON p.id = c.process_id
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id
		WHERE c.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// UpdateChangeoverState changes the state on a process_changeover,
// setting completed_at when transitioning to a terminal state. Does
// NOT touch triggered_by — callers that record a trigger source should
// call UpdateChangeoverStateWithTrigger. A row that has ended is not written
// (UpdateChangeoverStateWithTrigger).
func UpdateChangeoverState(db *sql.DB, id int64, state domain.ChangeoverState) error {
	return UpdateChangeoverStateWithTrigger(db, id, state, "", "")
}

// ErrChangeoverEnded is a terminal write to a changeover that has already
// ended: nothing was written.
var ErrChangeoverEnded = errors.New("the changeover has already ended")

// UpdateChangeoverStateWithTrigger writes the state and, when non-empty, the
// triggered_by audit field (empty leaves it as stored). notes, when non-empty,
// is appended to the row's notes: the door writes there the blockers a forced
// completion overrode. A row that has ended is not written: a non-terminal
// write is a silent no-op (a demand episode is keyed by the changeover, and a
// revived one would reopen a demand that ended), and a terminal write returns
// ErrChangeoverEnded, so a second completion keeps the first's completed_at
// and triggered_by and a cancel cannot overwrite a completion.
// PIN: TestUpdateChangeoverState_AnEndedRowStaysEnded
// PIN: TestDoor_TerminalWriteLatchedForCompleteAndCancel
func UpdateChangeoverStateWithTrigger(db DBTX, id int64, state domain.ChangeoverState, triggeredBy, notes string) error {
	completedAt := sql.NullString{}
	if state.IsTerminal() {
		completedAt = sql.NullString{Valid: true, String: clock.Now().UTC().Format(helpers.TimeLayout)}
	}
	now := clock.Now().UTC().Format(helpers.TimeLayout)

	res, err := db.Exec(`UPDATE process_changeovers SET state=?,
		completed_at=CASE WHEN ? != '' THEN ? ELSE completed_at END,
		triggered_by=CASE WHEN ? != '' THEN ? ELSE triggered_by END,
		notes=CASE WHEN ? = '' THEN notes WHEN notes = '' THEN ? ELSE notes || '; ' || ? END,
		updated_at=? WHERE id=? AND completed_at IS NULL`,
		state, completedAt.String, completedAt.String,
		triggeredBy, triggeredBy, notes, notes, notes, now, id)
	if err != nil {
		return err
	}
	if !state.IsTerminal() {
		return nil
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrChangeoverEnded
	}
	return nil
}

// InsertCompletedChangeover records a style switch that ran no changeover: a
// row born completed (started_at = completed_at), with no node tasks, orders
// or demand episode. The admin switch with no changeover open and the
// admin's switch to a third style write one, so every switch leaves a trace.
func InsertCompletedChangeover(db *sql.DB, processID int64, fromStyleID *int64, toStyleID int64, calledBy, triggeredBy, notes string) (int64, error) {
	now := clock.Now().UTC().Format(helpers.TimeLayout)
	res, err := db.Exec(`INSERT INTO process_changeovers (process_id, from_style_id, to_style_id, state, called_by, notes,
		started_at, completed_at, triggered_by, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		processID, fromStyleID, toStyleID, domain.ChangeoverCompleted, calledBy, notes, now, now, triggeredBy, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SetChangeoverStartCATID records the PLC's confirmed CATID at the start.
func SetChangeoverStartCATID(db *sql.DB, changeoverID int64, catid string) error {
	_, err := db.Exec(`UPDATE process_changeovers SET start_catid=? WHERE id=?`, catid, changeoverID)
	return err
}

// SetChangeoverEndCATID records the PLC's confirmed CATID when the
// post-cutover watch closed.
func SetChangeoverEndCATID(db *sql.DB, changeoverID int64, catid string) error {
	_, err := db.Exec(`UPDATE process_changeovers SET end_catid=? WHERE id=?`, catid, changeoverID)
	return err
}

// SetChangeoverVerifyMismatch records (or clears, when liveCATID is empty) the
// live PLC part id that disagreed with the changeover's new active style during
// post-cutover verification. Empty clears the flag (verified or dismissed).
func SetChangeoverVerifyMismatch(db *sql.DB, changeoverID int64, liveCATID string) error {
	_, err := db.Exec(`UPDATE process_changeovers SET verify_live_catid=?, updated_at=? WHERE id=?`,
		liveCATID, clock.Now().UTC().Format(helpers.TimeLayout), changeoverID)
	return err
}

// LatestFlaggedChangeover returns the most recent changeover for a process that
// carries a post-cutover verification flag (verify_live_catid set) no START has
// acted on since, or (nil, nil) for none. A START made after it (its row has an
// episode, which a switch's record has not) acts on the flag unless Core refused
// it (domain.TriggeredStartRefused): that one was taken back, and the flag
// stands with its one-tap start.
// PIN: TestLatestFlagged_AStartActsOnItUnlessCoreRefusedIt
func LatestFlaggedChangeover(db *sql.DB, processID int64) (*Changeover, error) {
	c, err := scanChangeover(db.QueryRow(`SELECT `+changeoverSelect+`
		FROM process_changeovers c
		LEFT JOIN processes p ON p.id = c.process_id
		LEFT JOIN styles fs ON fs.id = c.from_style_id
		LEFT JOIN styles ts ON ts.id = c.to_style_id
		WHERE c.process_id = ? AND c.verify_live_catid != ''
		  AND NOT EXISTS (SELECT 1 FROM process_changeovers n WHERE n.process_id = c.process_id
			AND n.id > c.id AND n.origin_id <> '' AND n.triggered_by <> ?)
		ORDER BY c.id DESC LIMIT 1`, processID, domain.TriggeredStartRefused))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// --- node tasks ---

func scanNodeTask(scanner interface{ Scan(...any) error }) (NodeTask, error) {
	var t NodeTask
	var updatedAt string
	if err := scanner.Scan(&t.ID, &t.ProcessChangeoverID, &t.ProcessNodeID,
		&t.FromClaimID, &t.ToClaimID, &t.Situation, &t.State,
		&t.NextMaterialOrderID, &t.OldMaterialReleaseOrderID,
		&t.SkipNote,
		&updatedAt, &t.NodeName); err != nil {
		return t, err
	}
	t.UpdatedAt = helpers.ScanTime(updatedAt)
	return t, nil
}

func listNodeTasksQuery(db *sql.DB, changeoverID int64, extraWhere string, extraArgs ...any) ([]NodeTask, error) {
	query := `SELECT t.id, t.process_changeover_id, t.process_node_id,
		t.from_claim_id, t.to_claim_id, t.situation, t.state,
		t.next_material_order_id, t.old_material_release_order_id,
		COALESCE(t.skip_note, ''),
		t.updated_at, COALESCE(n.name, '')
		FROM changeover_node_tasks t
		LEFT JOIN process_nodes n ON n.id = t.process_node_id
		WHERE t.process_changeover_id=?`
	args := []any{changeoverID}
	if extraWhere != "" {
		query += " AND " + extraWhere
		args = append(args, extraArgs...)
	}
	query += " ORDER BY n.sequence, n.name"
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeTask
	for rows.Next() {
		t, err := scanNodeTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListChangeoverNodeTasks returns every changeover_node_task for a
// changeover.
func ListChangeoverNodeTasks(db *sql.DB, changeoverID int64) ([]NodeTask, error) {
	return listNodeTasksQuery(db, changeoverID, "")
}

// ListChangeoverNodeTasksByStation filters node tasks to those whose
// process node belongs to the given operator_station.
func ListChangeoverNodeTasksByStation(db *sql.DB, changeoverID, stationID int64) ([]NodeTask, error) {
	return listNodeTasksQuery(db, changeoverID, "n.operator_station_id=?", stationID)
}

// GetChangeoverNodeTaskByNode returns the node task for one
// (changeover, node) pair.
func GetChangeoverNodeTaskByNode(db *sql.DB, changeoverID, processNodeID int64) (*NodeTask, error) {
	t, err := scanNodeTask(db.QueryRow(`SELECT t.id, t.process_changeover_id, t.process_node_id,
		t.from_claim_id, t.to_claim_id, t.situation, t.state,
		t.next_material_order_id, t.old_material_release_order_id,
		COALESCE(t.skip_note, ''),
		t.updated_at, COALESCE(n.name, '')
		FROM changeover_node_tasks t
		LEFT JOIN process_nodes n ON n.id = t.process_node_id
		WHERE t.process_changeover_id=? AND t.process_node_id=? LIMIT 1`, changeoverID, processNodeID))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// FindChangeoverNodeTaskByOrderID returns the node task that names orderID as
// its NextMaterialOrderID or OldMaterialReleaseOrderID, with its changeover's
// state, whatever that state is: engine's orphan and straggler handlers
// (handleOrphanedTaskOrderCompleted, stampStragglerFailure) reach a task whose
// changeover has already finalized, which the active-changeover walk cannot.
// sql.ErrNoRows when no task names the order.
func FindChangeoverNodeTaskByOrderID(db *sql.DB, orderID int64) (*NodeTask, domain.ChangeoverState, error) {
	row := db.QueryRow(`SELECT t.id, t.process_changeover_id, t.process_node_id,
		t.from_claim_id, t.to_claim_id, t.situation, t.state,
		t.next_material_order_id, t.old_material_release_order_id,
		COALESCE(t.skip_note, ''),
		t.updated_at, COALESCE(n.name, ''), c.state
		FROM changeover_node_tasks t
		LEFT JOIN process_nodes n ON n.id = t.process_node_id
		JOIN process_changeovers c ON c.id = t.process_changeover_id
		WHERE t.next_material_order_id=? OR t.old_material_release_order_id=?
		LIMIT 1`, orderID, orderID)
	var t NodeTask
	var updatedAt string
	var coState domain.ChangeoverState
	if err := row.Scan(&t.ID, &t.ProcessChangeoverID, &t.ProcessNodeID,
		&t.FromClaimID, &t.ToClaimID, &t.Situation, &t.State,
		&t.NextMaterialOrderID, &t.OldMaterialReleaseOrderID,
		&t.SkipNote,
		&updatedAt, &t.NodeName, &coState); err != nil {
		return nil, "", err
	}
	t.UpdatedAt = helpers.ScanTime(updatedAt)
	return &t, coState, nil
}

// GetChangeoverNodeTaskByEvacOrderID returns the node task whose evac leg
// (OldMaterialReleaseOrderID) is orderID, or sql.ErrNoRows, the usual answer
// for an order that is no task's evac. Unlike FindChangeoverNodeTaskByOrderID
// it does not match the supply leg, so a supply leg's pickup is not read as
// its node's evac (engine advanceEvacDropOnPickup, and the release loader's
// drop decision, release.Leg.Drop).
func GetChangeoverNodeTaskByEvacOrderID(db *sql.DB, orderID int64) (*NodeTask, error) {
	t, err := scanNodeTask(db.QueryRow(`SELECT t.id, t.process_changeover_id, t.process_node_id,
		t.from_claim_id, t.to_claim_id, t.situation, t.state,
		t.next_material_order_id, t.old_material_release_order_id,
		COALESCE(t.skip_note, ''),
		t.updated_at, COALESCE(n.name, '')
		FROM changeover_node_tasks t
		LEFT JOIN process_nodes n ON n.id = t.process_node_id
		WHERE t.old_material_release_order_id=? LIMIT 1`, orderID))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ErrNodeTaskMove is a node-task write the transition table refuses
// (domain.NodeTaskState.CanMoveTo): nothing was written.
var ErrNodeTaskMove = errors.New("the node task's state may not move there")

// UpdateChangeoverNodeTaskState writes the state on a node task, guarded by
// the transition table: the write lands only while the task is in a state that
// may move to state (domain.NodeTaskStatesBefore), in the statement's own
// condition, so a late writer cannot move a task another writer has moved on.
// A refusal wraps ErrNodeTaskMove and names the state the task is in; a task
// that does not exist is written nothing.
// PIN: TestUpdateChangeoverNodeTaskState_RefusesAMoveTheTableDoesNotHold
func UpdateChangeoverNodeTaskState(db *sql.DB, id int64, state domain.NodeTaskState) error {
	from := domain.NodeTaskStatesBefore(state)
	args := []any{state, clock.Now().UTC().Format(helpers.TimeLayout), id}
	for _, s := range from {
		args = append(args, s)
	}
	res, err := db.Exec(`UPDATE changeover_node_tasks SET state=?, updated_at=? WHERE id=? AND state IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(from)), ",")+`)`, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var was domain.NodeTaskState
	if err := db.QueryRow(`SELECT state FROM changeover_node_tasks WHERE id=?`, id).Scan(&was); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("node task %d: %w", id, err)
	}
	return fmt.Errorf("node task %d is %s, not moved to %s: %w", id, was, state, ErrNodeTaskMove)
}

// MarkChangeoverCancellingIn marks the active changeover id cancelling inside
// tx, CANCEL's mark beside its act: only from active, in the statement's own
// condition. It reports whether this call marked it.
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow
func MarkChangeoverCancellingIn(tx *sql.Tx, id int64) (bool, error) {
	return moveChangeoverState(tx, id, domain.ChangeoverActive, domain.ChangeoverCancelling)
}

// ReopenCancellingChangeover puts the changeover id back to active from
// cancelling, Core's refusal of its CANCEL: only while it is cancelling, so a
// cancel already finished stays cancelled. It reports whether it reopened it.
// PIN: TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
func ReopenCancellingChangeover(db *sql.DB, id int64) (bool, error) {
	return moveChangeoverState(db, id, domain.ChangeoverCancelling, domain.ChangeoverActive)
}

// MarkStartRefused begins the taking back of the changeover id, whose START
// Core refused: it reads cancelling, with domain.TriggeredStartRefused and why
// (the sentence, appended to the notes), only while it is active and every
// position it changes still waits, so nothing of its own has been ordered; all
// in the statement's own condition. CANCEL's writes end it from there
// (engine cancelChangeoverWrites), at boot when the Edge stops in between. It
// reports whether this call marked it.
// PIN: TestMarkStartRefused_OnlyWhileEveryPositionWaits
func MarkStartRefused(db *sql.DB, id int64, why string) (bool, error) {
	res, err := db.Exec(`UPDATE process_changeovers SET state=?, triggered_by=?,
		notes=CASE WHEN notes = '' THEN ? ELSE notes || '; ' || ? END, updated_at=?
		WHERE id=? AND state=? AND completed_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM changeover_node_tasks t WHERE t.process_changeover_id = process_changeovers.id
			AND t.situation <> ? AND t.state <> ?)`,
		domain.ChangeoverCancelling, domain.TriggeredStartRefused, why, why,
		clock.Now().UTC().Format(helpers.TimeLayout), id, domain.ChangeoverActive,
		domain.SituationUnchanged, domain.NodeTaskWaiting)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// moveChangeoverState writes to on changeover id only while it is from.
func moveChangeoverState(ex interface {
	Exec(string, ...any) (sql.Result, error)
}, id int64, from, to domain.ChangeoverState) (bool, error) {
	res, err := ex.Exec(`UPDATE process_changeovers SET state=?, updated_at=? WHERE id=? AND state=? AND completed_at IS NULL`,
		to, clock.Now().UTC().Format(helpers.TimeLayout), id, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClaimWaitingNodeTask moves a waiting node task to to for the one caller that
// plans it: swap_required, its orders to be made, or unchanged, a position the
// plan moves nothing at, which is finished. Its note goes with the same write,
// whatever it says: it was why the position waited. Only while the task is
// waiting and its changeover is active, in the statement's own condition (a move
// the transition table holds, domain.NodeTaskState.CanMoveTo). It reports
// whether this call moved it; false is a task another caller claimed, one no
// longer waiting, or a changeover a CANCEL marked first.
// PIN: TestClaimWaitingNodeTask_OnceAndOnlyWhileItsChangeoverIsActive
func ClaimWaitingNodeTask(db *sql.DB, id int64, to domain.NodeTaskState) (bool, error) {
	if (to != domain.NodeTaskSwapRequired && to != domain.NodeTaskUnchanged) || !domain.NodeTaskWaiting.CanMoveTo(to) {
		return false, fmt.Errorf("node task %d not claimed to %s: %w", id, to, ErrNodeTaskMove)
	}
	res, err := db.Exec(`UPDATE changeover_node_tasks SET state=?, skip_note='', updated_at=? WHERE id=? AND state=?
		AND EXISTS (SELECT 1 FROM process_changeovers c
			WHERE c.id = changeover_node_tasks.process_changeover_id AND c.state=?)`,
		to, clock.Now().UTC().Format(helpers.TimeLayout), id, domain.NodeTaskWaiting,
		domain.ChangeoverActive)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PutBackReleasedNodeTask writes was on a node task still at released, for
// orderID's release that Core did not take, in one statement. It undoes only
// that release's mark: a task anything has moved on since, or one released by
// its other order's end (delivered, confirmed or skipped, as the completion
// chain and the skip write it), is left as it stands. A was the transition
// table does not allow out of released (CanPutBackTo) is refused with
// ErrNodeTaskMove and writes nothing.
func PutBackReleasedNodeTask(db *sql.DB, id, orderID int64, was domain.NodeTaskState) error {
	if !domain.NodeTaskReleased.CanPutBackTo(was) {
		return fmt.Errorf("node task %d not put back to %q: %w", id, was, ErrNodeTaskMove)
	}
	_, err := db.Exec(`UPDATE changeover_node_tasks SET state=?, updated_at=? WHERE id=? AND state=?
		AND NOT EXISTS (SELECT 1 FROM orders o
			WHERE o.id IN (changeover_node_tasks.next_material_order_id, changeover_node_tasks.old_material_release_order_id)
			  AND o.id <> ? AND o.status IN (?, ?, ?))`,
		was, clock.Now().UTC().Format(helpers.TimeLayout), id, domain.NodeTaskReleased,
		orderID, protocol.StatusDelivered, protocol.StatusConfirmed, protocol.StatusSkipped)
	return err
}

// SetChangeoverNodeTaskSkipNote writes the operator-facing skip message on
// a node task. Pass the empty string to clear it (e.g. when the next
// state-advancing operator action makes the chip stale).
func SetChangeoverNodeTaskSkipNote(db *sql.DB, id int64, note string) error {
	_, err := db.Exec(`UPDATE changeover_node_tasks SET skip_note=?, updated_at=? WHERE id=?`, note, clock.Now().UTC().Format(helpers.TimeLayout), id)
	return err
}

// LinkChangeoverNodeOrders associates the next/old material order ids
// with a node task. COALESCE preserves any existing values when nil is
// passed.
func LinkChangeoverNodeOrders(db *sql.DB, id int64, nextOrderID, oldOrderID *int64) error {
	_, err := db.Exec(`UPDATE changeover_node_tasks SET next_material_order_id=COALESCE(?, next_material_order_id),
		old_material_release_order_id=COALESCE(?, old_material_release_order_id), updated_at=?
		WHERE id=?`, nextOrderID, oldOrderID, clock.Now().UTC().Format(helpers.TimeLayout), id)
	return err
}

// ── Changeover participants ─────────────────────────────────────────
//
// The set of nodes a changeover physically touches, frozen at plan time.
// Superset of the task set: every task node is a participant, plus the
// press-index extension positions that are indexed over but mint no order.

const participantSelectCols = `p.id, p.process_changeover_id, p.core_node_name,
	p.process_node_id, p.role, p.owning_task_id, p.updated_at`

func scanParticipant(row interface{ Scan(...any) error }) (domain.Participant, error) {
	var p domain.Participant
	var updatedAt string
	err := row.Scan(&p.ID, &p.ProcessChangeoverID, &p.CoreNodeName,
		&p.ProcessNodeID, &p.Role, &p.OwningTaskID, &updatedAt)
	if err == nil {
		p.UpdatedAt = helpers.ScanTime(updatedAt)
	}
	return p, err
}

// ListChangeoverParticipants returns every participant row for a changeover.
// A changeover planned before the table existed has none but has tasks: its
// task-role participants are derived from the tasks on read
// (legacyParticipantsFromTasks), with no indexed_over rows, since that
// geometry was never captured and only the diff pipeline could recover it.
func ListChangeoverParticipants(db *sql.DB, changeoverID int64) ([]domain.Participant, error) {
	rows, err := db.Query(`SELECT `+participantSelectCols+`
		FROM changeover_participants p WHERE p.process_changeover_id=?
		ORDER BY p.role, p.core_node_name`, changeoverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Participant
	for rows.Next() {
		p, err := scanParticipant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		return out, nil
	}
	return legacyParticipantsFromTasks(db, changeoverID)
}

// legacyParticipantsFromTasks is the pre-table fallback described on
// ListChangeoverParticipants. Returns nil when there are no tasks either — an
// empty changeover legitimately has no participants.
func legacyParticipantsFromTasks(db *sql.DB, changeoverID int64) ([]domain.Participant, error) {
	tasks, err := ListChangeoverNodeTasks(db, changeoverID)
	if err != nil || len(tasks) == 0 {
		return nil, err
	}
	out := make([]domain.Participant, 0, len(tasks))
	for _, t := range tasks {
		if t.NodeName == "" {
			continue
		}
		nodeID := t.ProcessNodeID
		taskID := t.ID
		out = append(out, domain.Participant{
			ProcessChangeoverID: changeoverID,
			CoreNodeName:        t.NodeName,
			ProcessNodeID:       &nodeID,
			Role:                domain.ParticipantRoleTask,
			OwningTaskID:        &taskID,
		})
	}
	return out, nil
}

// IsChangeoverParticipant reports whether the core node takes part in the
// process's open changeover, and its role, in one indexed point query; (false,
// "", nil) when none is open or the node takes no part, neither an error.
// Every door call and level-sweep pass in a changeover asks it (engine
// changeoverHolds), so it should stay a point query and never re-run the diff
// pipeline: that is why participants are persisted, not derived on read.
func IsChangeoverParticipant(db *sql.DB, processID int64, coreNodeName string) (bool, string, error) {
	if coreNodeName == "" {
		return false, "", nil
	}
	var role string
	err := db.QueryRow(`SELECT p.role
		FROM changeover_participants p
		JOIN process_changeovers c ON c.id = p.process_changeover_id
		WHERE c.process_id = ?
		  AND c.state NOT IN ('completed','cancelled')
		  AND p.core_node_name = ?
		LIMIT 1`, processID, coreNodeName).Scan(&role)
	if err == sql.ErrNoRows {
		return legacyIsParticipantFromTasks(db, processID, coreNodeName)
	}
	if err != nil {
		return false, "", err
	}
	return true, role, nil
}

// legacyIsParticipantFromTasks is legacyParticipantsFromTasks for the point
// query: an open changeover with no participant rows gates on its task nodes.
// It runs on every participant miss, one more indexed lookup, so such a
// changeover still gates rather than opening every node.
func legacyIsParticipantFromTasks(db *sql.DB, processID int64, coreNodeName string) (bool, string, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(1)
		FROM changeover_node_tasks t
		JOIN process_changeovers c ON c.id = t.process_changeover_id
		JOIN process_nodes n ON n.id = t.process_node_id
		WHERE c.process_id = ?
		  AND c.state NOT IN ('completed','cancelled')
		  AND NOT EXISTS (SELECT 1 FROM changeover_participants p
		                  WHERE p.process_changeover_id = c.id)
		  AND n.core_node_name = ?`, processID, coreNodeName).Scan(&n)
	if err != nil {
		return false, "", err
	}
	if n == 0 {
		return false, "", nil
	}
	return true, domain.ParticipantRoleTask, nil
}

// ParticipantWithStation is a participant plus the operator station responsible
// for rendering its tile and accepting its release.
type ParticipantWithStation struct {
	domain.Participant
	// StationID is the resolved station, or nil when none could be resolved.
	// Nil on a task-role participant is a config gap worth reporting; nil on an
	// indexed_over participant just means it renders nowhere, which is benign
	// (it owns no work — it exists to be gated, not worked).
	StationID *int64
	// StationSource records WHICH rule resolved it, for logs and the advisory.
	// "own" | "owner" | "" (unresolved).
	StationSource string
}

// ListParticipantsWithStation resolves the release station of every
// participant in a changeover, in one query: its own node's station ("own"),
// else its owning task's node's station ("owner"), which puts a press-index
// extension position created with no station (service
// ChangeoverService.Create) on the board of the press it extends. The station
// view reads it (service StationService). The plan's single station and
// called_by are not applied: a guessed tile has the operator release at a
// station that does not own the node.
func ListParticipantsWithStation(db *sql.DB, changeoverID int64) ([]ParticipantWithStation, error) {
	rows, err := db.Query(`
		SELECT p.id, p.process_changeover_id, p.core_node_name, p.process_node_id,
		       p.role, p.owning_task_id, p.updated_at,
		       own.operator_station_id, ownerNode.operator_station_id
		FROM changeover_participants p
		LEFT JOIN process_nodes own            ON own.id = p.process_node_id
		LEFT JOIN changeover_node_tasks t      ON t.id = p.owning_task_id
		LEFT JOIN process_nodes ownerNode      ON ownerNode.id = t.process_node_id
		WHERE p.process_changeover_id = ?
		ORDER BY p.role, p.core_node_name`, changeoverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ParticipantWithStation
	for rows.Next() {
		var pw ParticipantWithStation
		var updatedAt string
		var ownStation, ownerStation *int64
		if err := rows.Scan(&pw.ID, &pw.ProcessChangeoverID, &pw.CoreNodeName,
			&pw.ProcessNodeID, &pw.Role, &pw.OwningTaskID, &updatedAt,
			&ownStation, &ownerStation); err != nil {
			return nil, err
		}
		pw.UpdatedAt = helpers.ScanTime(updatedAt)
		switch {
		case ownStation != nil:
			pw.StationID, pw.StationSource = ownStation, "own"
		case ownerStation != nil:
			pw.StationID, pw.StationSource = ownerStation, "owner"
		}
		out = append(out, pw)
	}
	return out, rows.Err()
}

// ChangeoverBounds is what the idle rule reads of a process's changeovers, in
// one statement: whether one is open, and when the last one ended (completed
// or cancelled; the engine's clock, zero when none has).
func ChangeoverBounds(db DBTX, processID int64) (open bool, lastEnd time.Time, err error) {
	var end string
	err = db.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM process_changeovers WHERE process_id = ? AND state NOT IN ('completed', 'cancelled')),
		COALESCE((SELECT MAX(completed_at) FROM process_changeovers WHERE process_id = ? AND completed_at IS NOT NULL), '')`,
		processID, processID).Scan(&open, &end)
	if err != nil {
		return false, time.Time{}, err
	}
	if end != "" {
		lastEnd = helpers.ScanTime(end)
	}
	return open, lastEnd, nil
}
