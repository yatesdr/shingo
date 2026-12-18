// Package orders holds the Edge's orders and order_history rows. The root
// store keeps one-line delegate methods on *store.DB; callers name
// orders.Order and orders.History directly.
package orders

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store/internal/helpers"
)

// Execer is the database or a transaction, for a writer that can run inside
// one: Create, UpdateStepsJSON, UpdateStepsAndFacts, UpdateBinID, AskCancel
// and ResentCancel.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Querier is the database or a transaction, for a reader that can run inside
// a caller's transaction (the counted poll's).
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Order and History are the edge-order types, declared in shingoedge/domain
// (domain.Order, domain.OrderHistory); the aliases keep the orders.Order and
// orders.History names this package and the root store use.
type (
	Order   = domain.Order
	History = domain.OrderHistory
)

const selectCols = `o.id, o.uuid, o.order_type, o.status, o.process_node_id, o.retrieve_empty, o.quantity,
	o.delivery_node, o.staging_node, o.source_node, o.want,
	o.waybill_id, o.robot_id, o.external_ref, o.final_count,
	o.count_confirmed, o.eta, o.auto_confirm, o.staged_expire_at, o.bin_id, o.payload_code, o.payload_desc, o.sibling_order_id, o.queue_reason, o.queue_code, o.authored_by, o.origin_id, o.origin_class,
	o.fault_since, o.fault_deadline, o.fault_notice_after_s, o.fault_ref, o.departed_at, o.cell_left_at, o.station_wait, o.wait_kind, COALESCE(o.release_facts, ''), o.release_intent, o.release_held, o.cancel_intent, o.staged_at, o.core_version, o.created_at, o.updated_at,
	COALESCE(pl.name, ''), COALESCE(n.name, ''), COALESCE(os.name, ''),
	CASE WHEN o.status = 'staged' AND COALESCE(o.steps_json, '') = '' THEN 1 ELSE 0 END`

const joinClause = `FROM orders o
	LEFT JOIN process_nodes n ON n.id = o.process_node_id
	LEFT JOIN operator_stations os ON os.id = n.operator_station_id
	LEFT JOIN processes pl ON pl.id = n.process_id`

// List returns every order, newest first.
func List(db *sql.DB) ([]Order, error) {
	rows, err := db.Query(`SELECT ` + selectCols + ` ` + joinClause + ` ORDER BY o.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListByProcess returns every order for one process, newest first.
// Mirrors List's predicate (no status filtering) but scopes to one process.
func ListByProcess(db *sql.DB, processID int64) ([]Order, error) {
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+`
		WHERE pl.id = ?
		ORDER BY o.created_at DESC`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// PageQuery picks one page of the orders history (the Orders page's All tab
// and its status pills). Status "" means every status; ProcessID 0 means every
// process. Limit <= 0 returns no rows (the count still answers).
type PageQuery struct {
	Status    string
	ProcessID int64
	Limit     int
	Offset    int
}

// ListPage returns one page of orders, newest first, and how many orders the
// filter matches in total. The status filter is in the SQL, so a pill reads
// its own rows. List and ListByProcess return every row; tests read them.
func ListPage(db *sql.DB, q PageQuery) ([]Order, int, error) {
	var where []string
	var args []any
	if q.Status != "" {
		where = append(where, "o.status = ?")
		args = append(args, q.Status)
	}
	if q.ProcessID > 0 {
		where = append(where, "pl.id = ?")
		args = append(args, q.ProcessID)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := db.QueryRow(`SELECT COUNT(*) `+joinClause+cond, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count orders page: %w", err)
	}
	if q.Limit <= 0 {
		return nil, total, nil
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+cond+`
		ORDER BY o.created_at DESC, o.id DESC LIMIT ? OFFSET ?`, append(args, q.Limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	list, err := scanOrders(rows)
	if err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

// operatorWindowSQL is the orders-history visibility rule, shared by
// ListActive and ListActiveByProcess.
//
// Shown whatever their age: non-terminal statuses (queued, in_transit, staged,
// …), faulted among them: a grace state the operator still has to act on.
// Shown for 7 days: confirmed, failed — recent history without accumulating
// months of noise.
// Not shown: cancelled, skipped — the operator has nothing to do with these.
const operatorWindowSQL = `o.status NOT IN ('cancelled','skipped')
		AND (o.status NOT IN ('confirmed','failed') OR o.created_at > datetime('now', '-7 days'))`

// ListActive returns orders visible on the edge HMI orders history screen
// (operatorWindowSQL).
func ListActive(db *sql.DB) ([]Order, error) {
	rows, err := db.Query(`SELECT ` + selectCols + ` ` + joinClause + `
		WHERE ` + operatorWindowSQL + `
		ORDER BY o.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListActiveStrict returns the non-terminal orders (protocol.IsTerminal), the
// predicate Core's orders.ListActive uses: it excludes confirmed, failed,
// cancelled and skipped, and keeps faulted, which can still move. Use it
// where the UI wants the set still being worked, as opposed to ListActive,
// which carries recent history for the operator HMI.
func ListActiveStrict(db *sql.DB) ([]Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s
		WHERE o.status NOT IN (%s)
		ORDER BY o.created_at DESC`, selectCols, joinClause, protocol.TerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListActiveStrictByProcess mirrors ListActiveStrict, scoped to one process.
func ListActiveStrictByProcess(db *sql.DB, processID int64) ([]Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s
		WHERE o.status NOT IN (%s)
		AND pl.id = ?
		ORDER BY o.created_at DESC`, selectCols, joinClause, protocol.TerminalStatusSQLList()), processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// CountActive returns the count of non-terminal orders. Logs and
// returns 0 on error to keep dashboards alive. Semantically distinct
// from ListActive — this is the "still being worked on" count (excludes
// failed), not the operator-visible-things-on-screen count.
func CountActive(db *sql.DB) int {
	var count int
	if err := db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders WHERE status NOT IN (%s)`, protocol.TerminalStatusSQLList())).Scan(&count); err != nil {
		log.Printf("count active orders: %v", err)
		return 0
	}
	return count
}

// ListActiveByProcess returns orders for one process, under ListActive's
// window (operatorWindowSQL).
func ListActiveByProcess(db *sql.DB, processID int64) ([]Order, error) {
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+`
		WHERE `+operatorWindowSQL+`
		AND pl.id = ?
		ORDER BY o.created_at DESC`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

func scanOrders(rows *sql.Rows) ([]Order, error) {
	var out []Order
	for rows.Next() {
		var o Order
		var stagedExpireAt sql.NullString
		var faultSince, faultDeadline, faultRef sql.NullString
		var departedAt, cellLeftAt, stagedAt sql.NullString
		var binID, siblingID, stationWait sql.NullInt64
		var createdAt, updatedAt, want string
		var laneHeld int
		if err := rows.Scan(&o.ID, &o.UUID, &o.OrderType, &o.Status, &o.ProcessNodeID, &o.RetrieveEmpty, &o.Quantity,
			&o.DeliveryNode, &o.StagingNode, &o.SourceNode, &want,
			&o.WaybillID, &o.RobotID, &o.ExternalRef, &o.FinalCount,
			&o.CountConfirmed, &o.ETA, &o.AutoConfirm, &stagedExpireAt, &binID, &o.PayloadCode, &o.PayloadDesc, &siblingID, &o.QueueReason, &o.QueueCode, &o.AuthoredBy, &o.OriginID, &o.OriginClass,
			&faultSince, &faultDeadline, &o.FaultNoticeAfterS, &faultRef, &departedAt, &cellLeftAt, &stationWait, &o.WaitKind, &o.ReleaseFacts, &o.ReleaseIntent, &o.ReleaseHeld, &o.CancelIntent, &stagedAt, &o.CoreVersion, &createdAt, &updatedAt,
			&o.ProcessName, &o.ProcessNodeName, &o.StationName, &laneHeld); err != nil {
			return nil, err
		}
		readWant(&o, want)
		o.StagedAt = helpers.ScanTimePtr(stagedAt)
		o.SentHome = release.SentHomeIn(o.ReleaseFacts)
		o.ReleaseSent = o.Status == protocol.StatusStaged &&
			(o.SentHome || release.ReleasedFromWait(o.Status, nullInt(stationWait), o.ReleaseIntent))
		o.ReleaseUnsettled = o.ReleaseSent && release.Unsettled(o.ReleaseIntent)
		applyCancelIntent(&o)
		o.LaneHeld = laneHeld == 1
		o.StationWait = nullInt(stationWait)
		applyFaultClock(&o, faultSince, faultDeadline, faultRef)
		applyDeparture(&o, departedAt, cellLeftAt)
		if stagedExpireAt.Valid {
			t := helpers.ScanTime(stagedExpireAt.String)
			o.StagedExpireAt = &t
		}
		if binID.Valid {
			v := binID.Int64
			o.BinID = &v
		}
		if siblingID.Valid {
			v := siblingID.Int64
			o.SiblingOrderID = &v
		}
		o.CreatedAt = helpers.ScanTime(createdAt)
		o.UpdatedAt = helpers.ScanTime(updatedAt)
		out = append(out, o)
	}
	return out, rows.Err()
}

// readWant reads the want column's one spelling (protocol.Height). Only this
// Edge writes it, from a want it built, so an unreadable one is a hand edit:
// it reads as none and is logged, rather than failing every list the row is in.
func readWant(o *Order, text string) {
	if err := o.Want.UnmarshalText([]byte(text)); err != nil {
		log.Printf("orders: order %d has unreadable want %q: %v — read as none", o.ID, text, err)
	}
}

func scanOrder(o *Order, scanner interface{ Scan(...any) error }) error {
	var stagedExpireAt sql.NullString
	var faultSince, faultDeadline, faultRef sql.NullString
	var departedAt, cellLeftAt, stagedAt sql.NullString
	var binID, siblingID, stationWait sql.NullInt64
	var createdAt, updatedAt, want string
	var laneHeld int
	if err := scanner.Scan(&o.ID, &o.UUID, &o.OrderType, &o.Status, &o.ProcessNodeID, &o.RetrieveEmpty, &o.Quantity,
		&o.DeliveryNode, &o.StagingNode, &o.SourceNode, &want,
		&o.WaybillID, &o.RobotID, &o.ExternalRef, &o.FinalCount,
		&o.CountConfirmed, &o.ETA, &o.AutoConfirm, &stagedExpireAt, &binID, &o.PayloadCode, &o.PayloadDesc, &siblingID, &o.QueueReason, &o.QueueCode, &o.AuthoredBy, &o.OriginID, &o.OriginClass,
		&faultSince, &faultDeadline, &o.FaultNoticeAfterS, &faultRef, &departedAt, &cellLeftAt, &stationWait, &o.WaitKind, &o.ReleaseFacts, &o.ReleaseIntent, &o.ReleaseHeld, &o.CancelIntent, &stagedAt, &o.CoreVersion, &createdAt, &updatedAt,
		&o.ProcessName, &o.ProcessNodeName, &o.StationName, &laneHeld); err != nil {
		return err
	}
	readWant(o, want)
	o.StagedAt = helpers.ScanTimePtr(stagedAt)
	o.SentHome = release.SentHomeIn(o.ReleaseFacts)
	o.ReleaseSent = o.Status == protocol.StatusStaged &&
		(o.SentHome || release.ReleasedFromWait(o.Status, nullInt(stationWait), o.ReleaseIntent))
	o.ReleaseUnsettled = o.ReleaseSent && release.Unsettled(o.ReleaseIntent)
	applyCancelIntent(o)
	o.LaneHeld = laneHeld == 1
	o.StationWait = nullInt(stationWait)
	applyFaultClock(o, faultSince, faultDeadline, faultRef)
	applyDeparture(o, departedAt, cellLeftAt)
	if stagedExpireAt.Valid {
		t := helpers.ScanTime(stagedExpireAt.String)
		o.StagedExpireAt = &t
	}
	if binID.Valid {
		v := binID.Int64
		o.BinID = &v
	}
	if siblingID.Valid {
		v := siblingID.Int64
		o.SiblingOrderID = &v
	}
	o.CreatedAt = helpers.ScanTime(createdAt)
	o.UpdatedAt = helpers.ScanTime(updatedAt)
	return nil
}

// Get returns one order by id.
func Get(db *sql.DB, id int64) (*Order, error) {
	o := &Order{}
	if err := scanOrder(o, db.QueryRow(`SELECT `+selectCols+` `+joinClause+` WHERE o.id = ?`, id)); err != nil {
		return nil, err
	}
	return o, nil
}

// GetByUUID returns one order by uuid.
func GetByUUID(db *sql.DB, uuid string) (*Order, error) {
	o := &Order{}
	if err := scanOrder(o, db.QueryRow(`SELECT `+selectCols+` `+joinClause+` WHERE o.uuid = ?`, uuid)); err != nil {
		return nil, err
	}
	return o, nil
}

// Create inserts an order and returns the new row id. db is the database or a
// transaction: a create writes its row and its message to Core in one
// (shingoedge/orders Manager.createAndQueue).
//
// originID and originClass are the order's demand attribution, in the same
// INSERT. An episode is a window in time and no later join recovers which one
// asked, so the stamp is taken at creation or not at all. Blank is an answer
// (shingoedge/orders Origin): no_demand carries a class and no id, "belongs to
// no demand episode by construction".
func Create(db Execer, uuid string, orderType protocol.OrderType, processNodeID *int64, retrieveEmpty bool, quantity int64, deliveryNode, stagingNode, sourceNode string, want protocol.Height, autoConfirm bool, payloadCode, originID, originClass string) (int64, error) {
	res, err := db.Exec(`
		INSERT INTO orders (uuid, order_type, process_node_id, retrieve_empty, quantity, delivery_node, staging_node, source_node, want, auto_confirm, payload_code, origin_id, origin_class)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid, orderType, processNodeID, retrieveEmpty, quantity, deliveryNode, stagingNode, sourceNode, want.String(), autoConfirm, payloadCode, originID, originClass)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ProjectionRow is one Core-authored order as it lands in the Edge table. It is
// the projection payload with process_node_id already resolved, because that is
// an Edge-local id Core has never had.
type ProjectionRow struct {
	UUID          string
	OrderType     protocol.OrderType
	Status        string
	ProcessNodeID *int64
	RetrieveEmpty bool
	Quantity      int64
	SourceNode    string
	DeliveryNode  string
	PayloadCode   string
	PayloadDesc   string
	QueueReason   string
	QueueCode     string

	// OriginID and OriginClass are the demand attribution Core stamped on the
	// order. Blank means "not recorded", not "empty": Core sends blank for an
	// order it never classified, so UpsertProjection keeps a stored value over
	// a blank arrival.
	OriginID    string
	OriginClass string

	// Version is Core's order version on the projection (0 from an older Core).
	// A new row is born holding it. On an existing row a versioned projection
	// writes no status and no queue text: Core's word on those goes through the
	// versioned applier (shingoedge/orders Manager.ApplyCoreWord), newer only,
	// with its history row and event.
	Version int64
}

// AuthoredByEdge is orders.authored_by on a row this Edge created and sent up
// (the column's default); UpsertProjection's INSERT stamps 'core'. The idle
// rule (engine/idle_cancel.go) sends back a row this Edge authored, not Core's.
const AuthoredByEdge = "edge"

// UpsertProjection writes a Core-authored order row, creating or updating it in
// place by uuid, and reports whether it created it; a re-sent projection makes
// no second row. It writes no outbox row: the operator doors are what enqueue
// to Core. The conflict arm keeps what the Edge already answered: authored_by
// (the INSERT arm alone stamps 'core'), a stored process_node_id (the incoming
// one is ApplyOrderProjection's guess from the delivery node), a stored origin
// over a blank one, created_at, bin_id, staged_expire_at, the waybill and the
// counts. A versioned projection writes no status or queue text (Version), an
// older version writes nothing, and a row that has ended is not written at all.
// PIN: TestProjection_WritesNothingToTheOutbox
// PIN: TestProjection_OverAnEdgeAuthoredRow_Authorship
// PIN: TestProjection_InsertArmStampsCore
// PIN: TestEcho_KeepsTheEdgesOwnProcessNode
// PIN: TestProjection_BlankOriginOverAStoredOne
// PIN: TestCoreWord_AVersionedProjectionGoesThroughTheApplier
// PIN: TestStatusMirrorPin_ALostCancelAndTheUnlistedProjectionLeaveACancelledRowCancelled
func UpsertProjection(db *sql.DB, r ProjectionRow) (created bool, err error) {
	// A terminal projection lands with no queue text, as UpdateStatus clears it:
	// an ended order is not waiting for anything.
	if protocol.IsTerminal(protocol.Status(r.Status)) {
		r.QueueReason, r.QueueCode = "", ""
	}
	var existed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM orders WHERE uuid=?`, r.UUID).Scan(&existed); err != nil {
		return false, fmt.Errorf("check existing order %s: %w", r.UUID, err)
	}
	_, err = db.Exec(`
		INSERT INTO orders (uuid, order_type, status, process_node_id, retrieve_empty, quantity,
			source_node, delivery_node, payload_code, payload_desc, queue_reason, queue_code,
			origin_id, origin_class, authored_by, core_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,'core',?)
		ON CONFLICT(uuid) DO UPDATE SET
			order_type=excluded.order_type,
			status=CASE WHEN excluded.core_version > 0 THEN orders.status ELSE excluded.status END,
			process_node_id=COALESCE(orders.process_node_id, excluded.process_node_id),
			retrieve_empty=excluded.retrieve_empty,
			quantity=excluded.quantity,
			source_node=excluded.source_node,
			delivery_node=excluded.delivery_node,
			payload_code=excluded.payload_code,
			payload_desc=excluded.payload_desc,
			queue_reason=CASE WHEN excluded.core_version > 0 THEN orders.queue_reason ELSE excluded.queue_reason END,
			queue_code=CASE WHEN excluded.core_version > 0 THEN orders.queue_code ELSE excluded.queue_code END,
			origin_id=COALESCE(NULLIF(excluded.origin_id, ''), orders.origin_id),
			origin_class=COALESCE(NULLIF(excluded.origin_class, ''), orders.origin_class),
			updated_at=datetime('now')
		WHERE orders.status NOT IN (`+protocol.TerminalStatusSQLList()+`)
		  AND (excluded.core_version = 0 OR excluded.core_version > orders.core_version)`,
		r.UUID, r.OrderType, r.Status, r.ProcessNodeID, r.RetrieveEmpty, r.Quantity,
		r.SourceNode, r.DeliveryNode, r.PayloadCode, r.PayloadDesc, r.QueueReason, r.QueueCode,
		r.OriginID, r.OriginClass, r.Version)
	if err != nil {
		return false, fmt.Errorf("upsert projected order %s: %w", r.UUID, err)
	}
	return existed == 0, nil
}

// UpdateProcessNode rebinds an order to a different process_node.
func UpdateProcessNode(db *sql.DB, id int64, processNodeID *int64) error {
	_, err := db.Exec(`UPDATE orders SET process_node_id=?, updated_at=datetime('now') WHERE id=?`, processNodeID, id)
	return err
}

// AdoptAsked writes what this Edge alone holds of an order Core made for a
// manual retrieve it asked: the asking node (when one is named, else the
// projection's stays), the staging node the orders page shows, and
// auto_confirm, which the Edge's delivery handler acts on. Core reads none of
// them, so the projection carries none, and UpsertProjection writes neither
// staging_node nor auto_confirm, so a later projection keeps them.
func AdoptAsked(db *sql.DB, id int64, processNodeID *int64, stagingNode string, autoConfirm bool) error {
	_, err := db.Exec(`UPDATE orders SET process_node_id=COALESCE(?, process_node_id), staging_node=?, auto_confirm=?,
		updated_at=datetime('now') WHERE id=?`, processNodeID, stagingNode, autoConfirm, id)
	return err
}

// UpdateStatus changes the order status and bumps updated_at. A terminal
// status clears queue_reason, queue_code and cancel_intent in the same
// statement: Core's reason the order waits, and the cancel it asked, end with
// it (a cancelled row left in place went on reading "Waiting for a slot at
// ..."). A non-terminal write leaves them alone; the queue-reason write owns
// them while the order lives. Staged also stamps staged_at with the engine's
// clock, when the robot parked, which the idle rule's hour does not start
// before; a leg staged again at a later wait is stamped again.
// PIN: TestCancelledRowDropsItsQueueText
func UpdateStatus(db *sql.DB, id int64, newStatus string) error {
	switch st := protocol.Status(newStatus); {
	case protocol.IsTerminal(st):
		_, err := db.Exec(`UPDATE orders SET status=?, queue_reason='', queue_code='', cancel_intent='', updated_at=datetime('now') WHERE id=?`,
			newStatus, id)
		return err
	case st == protocol.StatusStaged:
		_, err := db.Exec(`UPDATE orders SET status=?, staged_at=?, updated_at=datetime('now') WHERE id=?`,
			newStatus, clock.Now().UTC().Format(helpers.TimeLayout), id)
		return err
	}
	_, err := db.Exec(`UPDATE orders SET status=?, updated_at=datetime('now') WHERE id=?`, newStatus, id)
	return err
}

// UpdateWaybill writes the carrier waybill and ETA fields, and the robot when
// the waybill names one. The waybill Core sends at dispatch names none (there is
// no robot yet), and an empty robot leaves the stored one: on the wire an
// empty omitempty field is indistinguishable from a missing one, so it is
// absent, not a clear (domain.Order.QueueReason). One statement either way.
func UpdateWaybill(db *sql.DB, id int64, waybillID, robotID, eta string) error {
	_, err := db.Exec(`UPDATE orders SET waybill_id=?, eta=?,
		robot_id=CASE WHEN ?='' THEN robot_id ELSE ? END, updated_at=datetime('now') WHERE id=?`,
		waybillID, eta, robotID, robotID, id)
	return err
}

// SetRobotID writes the robot an order.update names. The handler calls it only
// with a non-empty robot, for the reason UpdateWaybill gives. A NO-OP WHEN THE
// ROBOT IS UNCHANGED, as SetFaultClock is: Core puts the robot on every update
// once it holds one, and rewriting the same value would bump updated_at on
// every push.
func SetRobotID(db *sql.DB, uuid, robotID string) error {
	_, err := db.Exec(`UPDATE orders SET robot_id=?, updated_at=datetime('now') WHERE uuid=? AND robot_id<>?`,
		robotID, uuid, robotID)
	return err
}

// UpdateETA sets the ETA on an order.
func UpdateETA(db *sql.DB, id int64, eta string) error {
	_, err := db.Exec(`UPDATE orders SET eta=?, updated_at=datetime('now') WHERE id=?`, eta, id)
	return err
}

// UpdateFinalCount writes the final count and operator-confirmation
// flag.
func UpdateFinalCount(db *sql.DB, id int64, finalCount int64, confirmed bool) error {
	_, err := db.Exec(`UPDATE orders SET final_count=?, count_confirmed=?, updated_at=datetime('now') WHERE id=?`, finalCount, confirmed, id)
	return err
}

// UpdateDeliveryNode rebinds the delivery node on an order.
func UpdateDeliveryNode(db *sql.DB, id int64, deliveryNode string) error {
	_, err := db.Exec(`UPDATE orders SET delivery_node=?, updated_at=datetime('now') WHERE id=?`, deliveryNode, id)
	return err
}

// UpdateStepsJSON stores the per-order steps document used by the
// scenesync runtime.
func UpdateStepsJSON(db Execer, id int64, stepsJSON string) error {
	_, err := db.Exec(`UPDATE orders SET steps_json=?, updated_at=datetime('now') WHERE id=?`, stepsJSON, id)
	return err
}

// UpdateStepsAndFacts stores an order's steps with the release facts computed
// from them (release.Facts), in one statement: the facts never describe steps
// the row does not hold.
func UpdateStepsAndFacts(db Execer, id int64, stepsJSON, factsJSON string) error {
	_, err := db.Exec(`UPDATE orders SET steps_json=?, release_facts=?, updated_at=datetime('now') WHERE id=?`,
		stepsJSON, factsJSON, id)
	return err
}

// MarkSentHome records on a live order's release facts that Core's changeover
// act sent it home (release.Facts.SentHome), in one statement, a row with no
// facts (NULL or empty) included. Its one writer is the act's answer
// (engine.applyChangeoverAct); the keeper hold reads it (orders holdKeeperAt).
func MarkSentHome(db Execer, uuid string) error {
	_, err := db.Exec(`UPDATE orders SET release_facts = json_set(CASE WHEN COALESCE(release_facts, '') = '' THEN '{}'
		ELSE release_facts END, '$.sent_home', json('true')), updated_at = datetime('now')
		WHERE uuid = ? AND status NOT IN ('confirmed', 'cancelled', 'failed')`, uuid)
	return err
}

// GetStepsJSON returns the raw steps_json document for an order, or "" when the
// order has none. A complex order leaves Order.DeliveryNode blank and carries
// its per-leg destinations here, so the engine's readers of where a leg goes
// read this.
func GetStepsJSON(db *sql.DB, id int64) (string, error) {
	var s sql.NullString
	if err := db.QueryRow(`SELECT steps_json FROM orders WHERE id=?`, id).Scan(&s); err != nil {
		return "", err
	}
	return s.String, nil
}

// UpdateBinID writes the bin's Core-side ID, at a create that names its bin
// and from the order.delivered envelope. PLC tick attribution at
// consume/produce time looks up the active order's BinID for delta envelope
// routing. nil clears the column.
func UpdateBinID(db Execer, id int64, binID *int64) error {
	if binID == nil {
		_, err := db.Exec(`UPDATE orders SET bin_id=NULL, updated_at=datetime('now') WHERE id=?`, id)
		return err
	}
	_, err := db.Exec(`UPDATE orders SET bin_id=?, updated_at=datetime('now') WHERE id=?`, *binID, id)
	return err
}

// SetQueueReason writes (or clears) Core's reason an order waits and its
// structured code (protocol.QueueCode as a raw string), from an order.update
// or a boot snapshot. Pass "" for both to clear.
//
// A no-op when nothing changes, as SetFaultClock is. The handler clears the
// reason on every non-waiting order.update, and a rewrite bumps updated_at,
// which reads as the order advancing to the stuck-order and
// unconfirmed-delivery anomalies (reconciliation.ListAnomalies) and to
// keep-staged's pause (engine spotPause).
// PIN: TestSetQueueReason_AnUnchangedReasonWritesNothing
func SetQueueReason(db *sql.DB, uuid, reason, code string) error {
	_, err := db.Exec(`UPDATE orders SET queue_reason=?, queue_code=?, updated_at=datetime('now')
		WHERE uuid=? AND (queue_reason<>? OR queue_code<>?)`, reason, code, uuid, reason, code)
	return err
}

// SetFaultClock writes (or clears) the fault window on an order, from an
// order.update or a boot snapshot: the two instants as RFC3339 text, the
// threshold in seconds. Pass "", "", 0 to clear. The handler decides when from
// the status, not from an empty pushed value, which is indistinguishable from
// an absent one (domain.Order.QueueReason).
func SetFaultClock(db *sql.DB, uuid string, since, deadline *time.Time, noticeAfterS int, ref string) error {
	// The WHERE's second half makes this a no-op when nothing changes: the
	// handler calls it on every order.update (the clear rides the else branch),
	// and a rewrite would bump updated_at, which staleness sweeps read.
	sinceS, deadlineS := faultInstant(since), faultInstant(deadline)
	_, err := db.Exec(`UPDATE orders SET fault_since=?, fault_deadline=?, fault_notice_after_s=?,
		fault_ref=?, updated_at=datetime('now')
		WHERE uuid=?
		  AND (fault_since<>? OR fault_deadline<>? OR fault_notice_after_s<>? OR fault_ref<>?)`,
		sinceS, deadlineS, noticeAfterS, ref, uuid,
		sinceS, deadlineS, noticeAfterS, ref)
	return err
}

// faultInstant renders an optional instant in the schema's own time layout —
// the one applyFaultClock reads back. "" for absent.
func faultInstant(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(helpers.TimeLayout)
}

// applyDeparture puts the two scanned instants onto the order and derives the
// boolean the HMI reads. NULL (a row that has not departed, or one older than
// v39) leaves them zero: "still working the cell", the fail-closed answer. The
// two are independent columns and Departed follows departed_at alone:
// cell_left_at with departed_at NULL is a leg that left the cell's nodes
// without its placement on the books, still the cell's business, which
// Engine.settleCellPlacement finishes.
func applyDeparture(o *Order, departedAt, cellLeftAt sql.NullString) {
	if cellLeftAt.Valid && cellLeftAt.String != "" {
		t := helpers.ScanTime(cellLeftAt.String)
		o.CellLeftAt = &t
	}
	if !departedAt.Valid || departedAt.String == "" {
		return
	}
	t := helpers.ScanTime(departedAt.String)
	o.DepartedAt = &t
	o.Departed = true
}

// MarkDeparted stamps the instant this leg stopped being its cell's business,
// and reports whether the stamp landed. It stamps once, in the WHERE clause:
// Core's rds.Poller holds its block states in memory, so a Core restart
// re-fires every finished block and the same BinPickedUp arrives again, and a
// last-write-wins update would move the instant to when the robot was nowhere
// near the cell. changed=false is a replay's normal outcome, and keeps the
// caller's log line to one.
// PIN: TestMarkOrderDeparted_StampsOnce
func MarkDeparted(db *sql.DB, id int64, at time.Time) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET departed_at=?, updated_at=datetime('now')
		WHERE id=? AND departed_at IS NULL`,
		at.UTC().Format(helpers.TimeLayout), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// MarkLeftCell stamps the instant the robot left the cell's nodes, half of a
// departure and on its own no admission answer, and reports whether the stamp
// landed. It stamps once, for MarkDeparted's reason; changed=false keeps the
// caller's "left the cell, placement not recorded" line to one per leg.
// PIN: TestMarkOrderLeftCell_IsIndependentOfDeparture
func MarkLeftCell(db *sql.DB, id int64, at time.Time) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET cell_left_at=?, updated_at=datetime('now')
		WHERE id=? AND cell_left_at IS NULL`,
		at.UTC().Format(helpers.TimeLayout), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// applyFaultClock puts the two scanned instants onto the order. Empty text (the
// column default, and every pre-v36 row) leaves them nil — the board then has
// no clock to tick, which is correct: it does not know when the fault started.
func applyFaultClock(o *Order, since, deadline, ref sql.NullString) {
	if since.Valid && since.String != "" {
		t := helpers.ScanTime(since.String)
		o.FaultSince = &t
	}
	if deadline.Valid && deadline.String != "" {
		t := helpers.ScanTime(deadline.String)
		o.FaultDeadline = &t
	}
	// A malformed ref leaves the order without one rather than failing the read:
	// the board's job is the order list, and one bad blob must not hide it, as
	// Core's orders.ListHistory tolerates a malformed ref.
	if ref.Valid && ref.String != "" {
		var r protocol.TermRef
		if err := json.Unmarshal([]byte(ref.String), &r); err == nil && !r.Empty() {
			o.FaultRef = &r
		}
	}
}

// LinkSiblings sets a bidirectional sibling pointer between the two orders of
// a pair, so either half finds the other by its SiblingOrderID: a two-robot
// swap's, and a sequential line's Order A and its backfill B. Both halves are
// written in one transaction, and each UPDATE must touch exactly one row: an
// order that is not there refuses the link and nothing is written. Re-linking
// the same pair succeeds (SQLite counts a matched row as changed); linking an
// order to itself writes nothing and succeeds. It opens its own transaction on
// db, so no caller may hold one: the store is one connection (store.Open), and
// a transaction already open on it would leave this Begin waiting for ever.
// PIN: TestLinkOrderSiblings_AMissingOrderRefusesTheLink, TestLinkOrderSiblings_RelinkingThePairSucceeds
func LinkSiblings(db *sql.DB, orderA, orderB int64) error {
	if orderA == orderB {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, half := range [][2]int64{{orderA, orderB}, {orderB, orderA}} {
		res, err := tx.Exec(`UPDATE orders SET sibling_order_id=?, updated_at=datetime('now') WHERE id=?`, half[1], half[0])
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("link orders %d and %d as siblings: order %d matched %d rows, want 1", orderA, orderB, half[0], n)
		}
	}
	return tx.Commit()
}

// ClearSibling unidirectionally nulls the sibling pointer on one order. Tests
// use it to simulate single-leg flows or a lost LinkSiblings. The column's
// ON DELETE SET NULL is not enforced (the Edge opens with foreign_keys off,
// store Open), so a deleted sibling leaves its id behind.
func ClearSibling(db *sql.DB, orderID int64) error {
	_, err := db.Exec(`UPDATE orders SET sibling_order_id=NULL, updated_at=datetime('now') WHERE id=?`, orderID)
	return err
}

// InsertHistory writes one order_history row, stamped on the engine's clock
// (clock.Now, to the second, as datetime('now') wrote it): the clock the
// ledger's rows and the seat's identity are stamped on, so a delivery's time
// compares with them, and the server's now the board's wait clock counts from
// (shared/clock.js serverNow). The column's datetime('now') default is the
// wall's, which a sim clock runs away from.
// PIN: TestOrders_HistoryIsOnTheEnginesClock
func InsertHistory(db *sql.DB, orderID int64, oldStatus, newStatus, detail string) error {
	_, err := db.Exec(`INSERT INTO order_history (order_id, old_status, new_status, detail, created_at) VALUES (?, ?, ?, ?, ?)`,
		orderID, oldStatus, newStatus, detail, clock.Now().UTC().Format(helpers.TimeLayout))
	return err
}

// LatestHistoryDetailsForStatus is LatestHistoryTimesForStatus for the DETAIL:
// each order's newest history row into status, keyed by order id — for an
// ended order, the reason it ended (Core's, as mirrored). One read for the list.
func LatestHistoryDetailsForStatus(db *sql.DB, orderIDs []int64, status string) (map[int64]string, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	ph := make([]string, len(orderIDs))
	args := make([]any, 0, len(orderIDs)+1)
	for i, id := range orderIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, status)
	rows, err := db.Query(`SELECT order_id, detail FROM order_history WHERE id IN (
		SELECT MAX(id) FROM order_history
		WHERE order_id IN (`+strings.Join(ph, ",")+`) AND new_status = ?
		GROUP BY order_id)`, args...)
	if err != nil {
		return nil, fmt.Errorf("latest %s detail for %d orders: %w", status, len(orderIDs), err)
	}
	defer rows.Close()
	out := make(map[int64]string, len(orderIDs))
	for rows.Next() {
		var id int64
		var detail string
		if err := rows.Scan(&id, &detail); err != nil {
			return nil, err
		}
		out[id] = detail
	}
	return out, rows.Err()
}

// LatestHistoryTimesForStatus returns, for each of orderIDs, when it most
// recently entered status (order id -> instant), in one round trip; an order
// that never reached the status is absent, and no ids is a nil map and no
// query. It answers "how long has this order been waiting" for the board: the
// Edge writes a history row on every transition it applies, Core's included.
// orders.updated_at is the wrong clock: it means touched, not progressed, and
// every push moves it, so an order Core re-parks every tick would show a clock
// that keeps resetting.
func LatestHistoryTimesForStatus(db *sql.DB, orderIDs []int64, status string) (map[int64]time.Time, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	ph := make([]string, len(orderIDs))
	args := make([]any, 0, len(orderIDs)+1)
	for i, id := range orderIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, status)
	rows, err := db.Query(`SELECT order_id, MAX(created_at) FROM order_history
		WHERE order_id IN (`+strings.Join(ph, ",")+`) AND new_status = ?
		GROUP BY order_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("latest %s history for %d orders: %w", status, len(orderIDs), err)
	}
	defer rows.Close()
	out := make(map[int64]time.Time, len(orderIDs))
	for rows.Next() {
		var id int64
		var at string
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		// An unparseable timestamp is left out rather than rendered as a
		// duration from year one: the row still shows its cause, with no clock.
		if t := helpers.ScanTime(at); !t.IsZero() {
			out[id] = t
		}
	}
	return out, rows.Err()
}

// LastDeliveryOfBin is the order of process node processNodeID's that last
// delivered bin binID (orders.bin_id, the bin Core named at the delivery), and
// where in the history: the id of its first history row into delivered, else
// into confirmed (Core's word may move an order past delivered with no
// delivered row; the confirm is then no earlier than the delivery). found is
// false when no order of the node carrying the bin has reached either. One
// statement, narrowed by the node's index (idx_orders_process_node_id), not a
// scan of every order the Edge keeps: an order delivering here under another
// node's id is not found. It says nothing of where the order left the bin;
// the caller asks.
func LastDeliveryOfBin(db *sql.DB, processNodeID, binID int64) (orderID, historyID int64, found bool, err error) {
	err = db.QueryRow(`SELECT o.id, MIN(h.id) FROM orders o
		JOIN order_history h ON h.order_id = o.id AND h.new_status IN (?, ?)
		WHERE o.process_node_id = ? AND o.bin_id = ?
		GROUP BY o.id ORDER BY MIN(h.id) DESC LIMIT 1`,
		string(protocol.StatusDelivered), string(protocol.StatusConfirmed), processNodeID, binID).Scan(&orderID, &historyID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("the last delivery of bin %d at process node %d: %w", binID, processNodeID, err)
	}
	return orderID, historyID, true, nil
}

// NodeMove is an order of a process node's that moved (MovedSince), with the
// ids of its first history rows into a moving status (Moved: in_transit,
// staged, delivered or confirmed) and into delivered or confirmed (Done, 0 for
// none).
type NodeMove struct {
	OrderID, Moved, Done int64
}

// MovedSince is each order of process node processNodeID's but exceptOrderID
// with a history row into a moving status after history row afterID
// (NodeMove), by order id. One statement: the history rows after afterID by
// their key, then each order's first rows by idx_order_history_order_id.
func MovedSince(db *sql.DB, processNodeID, afterID, exceptOrderID int64) ([]NodeMove, error) {
	moving := []any{string(protocol.StatusInTransit), string(protocol.StatusStaged),
		string(protocol.StatusDelivered), string(protocol.StatusConfirmed)}
	args := slices.Concat(moving, []any{string(protocol.StatusDelivered), string(protocol.StatusConfirmed),
		processNodeID, exceptOrderID, afterID}, moving)
	rows, err := db.Query(`SELECT o.id,
		(SELECT MIN(x.id) FROM order_history x WHERE x.order_id = o.id AND x.new_status IN (?, ?, ?, ?)),
		COALESCE((SELECT MIN(x.id) FROM order_history x WHERE x.order_id = o.id AND x.new_status IN (?, ?)), 0)
		FROM orders o
		WHERE o.process_node_id = ? AND o.id <> ? AND o.id IN (
			SELECT h.order_id FROM order_history h WHERE h.id > ? AND h.new_status IN (?, ?, ?, ?))
		ORDER BY o.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("the orders of process node %d moved since history row %d: %w", processNodeID, afterID, err)
	}
	defer rows.Close()
	var out []NodeMove
	for rows.Next() {
		var m NodeMove
		if err := rows.Scan(&m.OrderID, &m.Moved, &m.Done); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListStagedByProcessNode returns staged orders linked to a specific
// process_node.
func ListStagedByProcessNode(db *sql.DB, processNodeID int64) ([]Order, error) {
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.process_node_id = ? AND o.status = 'staged'
		ORDER BY o.created_at`, processNodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListActiveByBinAndType returns non-terminal orders of one type that carry the
// bin (bin_id: Core's id, which a move naming its bin records at its birth and
// every order learns at delivery), oldest first, wherever they are tracked.
func ListActiveByBinAndType(db *sql.DB, binID int64, orderType protocol.OrderType) ([]Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.bin_id = ? AND o.order_type = ? AND o.status NOT IN (%s)
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList()), binID, orderType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListActiveByProcessNodeAndType returns non-terminal orders for a
// process node filtered by order type.
func ListActiveByProcessNodeAndType(db *sql.DB, processNodeID int64, orderType protocol.OrderType) ([]Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.process_node_id = ? AND o.order_type = ? AND o.status NOT IN (%s)
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList()), processNodeID, orderType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListDeliveredRetrieveByDeliveryNode returns delivered retrieve orders matching
// retrieveEmpty whose delivery_node is the given Core node, whichever
// process_node row tracks them; the loader and unloader confirm-on-action
// paths use it. Either type spelling matches and the flag discriminates: an
// Edge-created empty-in is retrieve + retrieve_empty=1, and Core's echo writes
// order_type retrieve_empty over it. By delivery node because a loader shared
// across styles or cells has one process_node row per style or process, and
// the side-cycle order is staged at whichever one the demand resolver walked
// to; a Core node is one physical slot, so one delivered order is there.
// PIN: TestPinD3a_LoadAfterEcho_ConfirmsTheL1AndFilesOneL2
func ListDeliveredRetrieveByDeliveryNode(db *sql.DB, deliveryNode string, retrieveEmpty bool) ([]Order, error) {
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.delivery_node = ? AND o.order_type IN (?, ?) AND o.retrieve_empty = ? AND o.status = ?
		ORDER BY o.created_at`, deliveryNode, protocol.OrderTypeRetrieve, protocol.OrderTypeRetrieveEmpty,
		retrieveEmpty, protocol.StatusDelivered)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// Placing is PlacingAt's answer.
type Placing int

const (
	// PlacingNone: no live order leaves a carrier at the node.
	PlacingNone Placing = iota
	// PlacingUnreadable: none does that can be read, and a live leg's release
	// facts do not parse, so one might. A caller treats it as placing (it
	// drops nothing) and says so.
	PlacingUnreadable
	// PlacingCarrier: a live order leaves a carrier at the node.
	PlacingCarrier
)

// placingAtSQL answers PlacingAt in one statement over the live rows for every
// asked node (?1, a JSON array). It is the SQL twin of protocol.OrderPlacesBinAt,
// keyed on the type as that rule is, and reads a complex leg as the release
// does (engine legFacts, release.Facts):
//
//   - any other type: a plain order (retrieve, store, move, ...), which leaves
//     its bin at delivery_node whatever plan it carries. Only that node is
//     read, by the join.
//   - a complex leg whose steps_json is "null" or "[]": a leg with no steps,
//     which leaves a bin nowhere (legFacts.none). Excluded by the join.
//   - a complex leg with no release_facts: its steps were never stored (a row
//     Core projected down) or it is older than the column. Read as placing at
//     every asked node: its shape cannot be established here, and the answer
//     must not drop a hold a carrier is coming for.
//   - release_facts that are not JSON: unreadable (1). The CASE keeps
//     json_each off them, which would fail the whole statement.
//   - otherwise release.Facts.Places, the nodes the leg leaves a bin at
//     (protocol.PlacesBinAt): a departing leg's places do not name the node it
//     lifts from, and delivery_node on a complex leg is display only, so a leg
//     whose delivery_node is blank is still found by its places.
//
// No part is read: a changeover's and a press-index leg carry the outgoing part
// on the leg that places the incoming carrier. MAX ranks placing (2) over
// unreadable (1) over none (0). The status term is TerminalStatusSQLList's
// spelling, so the read walks idx_orders_live_process_node's live rows.
// PIN: TestComingVectors_TheEdgesReadersAgree
// PIN: TestLiveOrderPlacing_ReadsTheLiveRowsThroughTheLiveIndex
var placingAtSQL = `SELECT a.value, COALESCE(MAX(CASE
		WHEN o.id IS NULL THEN 0
		WHEN o.order_type <> '` + string(protocol.OrderTypeComplex) + `' THEN 2
		WHEN COALESCE(o.release_facts, '') = '' THEN 2
		WHEN NOT json_valid(o.release_facts) THEN 1
		WHEN EXISTS (SELECT 1 FROM json_each(o.release_facts, '$.places') p WHERE p.value = a.value) THEN 2
		ELSE 0 END), 0)
	FROM json_each(?1) a
	LEFT JOIN orders o ON o.status NOT IN (` + protocol.TerminalStatusSQLList() + `)
	  AND CASE o.order_type WHEN '` + string(protocol.OrderTypeComplex) + `' THEN o.steps_json NOT IN ('null', '[]')
	      ELSE o.delivery_node = a.value END
	GROUP BY a.value`

// PlacingAt reports, for each node, whether a live order is placing a carrier
// there: the produce hold's question (an unbound produce seat holds its ticks,
// never past one pack, while one is, or between bins without one) and
// REQUEST's (which of a press's dependent positions a
// carrier is already coming to). One statement and one snapshot for the whole
// set; see placingAtSQL for how each row is read. Every asked node has an
// entry; no nodes asks nothing.
func PlacingAt(db Querier, nodes ...string) (map[string]Placing, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	asked, err := json.Marshal(nodes)
	if err != nil {
		return nil, fmt.Errorf("live orders placing at %v: %w", nodes, err)
	}
	rows, err := db.Query(placingAtSQL, string(asked))
	if err != nil {
		return nil, fmt.Errorf("live orders placing at %v: %w", nodes, err)
	}
	defer rows.Close()
	out := make(map[string]Placing, len(nodes))
	for rows.Next() {
		var node string
		var p Placing
		if err := rows.Scan(&node, &p); err != nil {
			return nil, fmt.Errorf("live orders placing at %v: %w", nodes, err)
		}
		out[node] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("live orders placing at %v: %w", nodes, err)
	}
	return out, nil
}

// ListActiveByDeliveryNodeSet returns non-terminal orders whose delivery_node is
// in the given set, in one query: a count across a loader's delivery nodes
// (engine unloaderPullsCovered) reads one snapshot, not N that a count-then-fire
// race could fall between. An empty set returns no orders; duplicate node names
// are harmless.
func ListActiveByDeliveryNodeSet(db *sql.DB, deliveryNodes []string) ([]Order, error) {
	if len(deliveryNodes) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(deliveryNodes))
	args := make([]any, len(deliveryNodes))
	for i, n := range deliveryNodes {
		placeholders[i] = "?"
		args[i] = n
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.delivery_node IN (%s) AND o.status NOT IN (%s)
		ORDER BY o.created_at`, strings.Join(placeholders, ","), protocol.TerminalStatusSQLList()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListKeptSpotRows is the keep-staged keeper's one read for a line and its
// spot: the line's live orders plus, in any status, the newest refill (a
// retrieve to the spot), the newest return off the spot to anywhere but the
// line newer than it, and the newest other order of the line.
//
// It reads no history: the live rows come through idx_orders_live_process_node,
// the refill is one seek on idx_orders_process_node_delivery_id, the return is
// searched above the refill's id, and the newest other order stops at the
// first row walking back. The keeper runs it on every sweep, against a table
// the Edge does not prune.
// PIN: TestKeptSpotRows_LiveRowsAndTheThreeNewest
// PIN: TestKeptSpotRows_ReadsNoHistory
func ListKeptSpotRows(db *sql.DB, processNodeID int64, spot, line string) ([]Order, error) {
	q, args := KeptSpotRowsQuery(processNodeID, spot, line)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// KeptSpotRowsQuery is ListKeptSpotRows' statement and arguments, exported so
// the plan test reads the statement the keeper runs, not a copy of it.
func KeptSpotRowsQuery(processNodeID int64, spot, line string) (string, []any) {
	newestRefill := `SELECT MAX(r.id) FROM orders r
			WHERE r.process_node_id = ? AND r.delivery_node = ? AND r.order_type IN (?, ?)`
	q := fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.id IN (
			SELECT l.id FROM orders l WHERE l.process_node_id = ? AND l.status NOT IN (%s)
			UNION ALL
			`+newestRefill+`
			UNION ALL
			SELECT * FROM (SELECT m.id FROM orders m
				WHERE m.process_node_id = ? AND m.id > COALESCE((`+newestRefill+`), 0)
				  AND m.order_type = ? AND m.source_node = ? AND m.delivery_node <> ?
				ORDER BY m.id DESC LIMIT 1)
			UNION ALL
			SELECT * FROM (SELECT x.id FROM orders x
				WHERE x.process_node_id = ?
				  AND NOT (x.delivery_node = ? AND x.order_type IN (?, ?, ?))
				  AND NOT (x.order_type = ? AND x.source_node = ? AND x.delivery_node <> ?)
				ORDER BY x.id DESC LIMIT 1))
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList())
	return q, keptSpotArgs(processNodeID, spot, line)
}

// keptSpotArgs is ListKeptSpotRows' arguments in statement order.
func keptSpotArgs(processNodeID int64, spot, line string) []any {
	retrieve, retrieveEmpty, move := string(protocol.OrderTypeRetrieve), string(protocol.OrderTypeRetrieveEmpty), string(protocol.OrderTypeMove)
	return []any{
		processNodeID,
		processNodeID, spot, retrieve, retrieveEmpty,
		processNodeID, processNodeID, spot, retrieve, retrieveEmpty, move, spot, line,
		processNodeID, spot, retrieve, retrieveEmpty, move, move, spot, line,
	}
}

// ListActiveByProcessNode returns non-terminal orders for a process
// node.
func ListActiveByProcessNode(db *sql.DB, processNodeID int64) ([]Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.process_node_id = ? AND o.status NOT IN (%s)
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList()), processNodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// NodeKey identifies one operator-board tile for the batched active-order
// lookup: its process_node row and the Core node name it maps to (which may be
// empty).
type NodeKey struct {
	ProcessNodeID int64
	CoreNodeName  string
}

// ListActiveByNodeKeys is the batched form of ListActiveByProcessNodeOrSource:
// one query for a whole board, returning each tile's orders keyed by
// process_node_id. Motivation is query count — every read serialises on one
// connection (store.Open sets SetMaxOpenConns(1)), so a query per tile is a
// query multiplied by the tile count.
//
// Two things make this more than a mechanical IN-list rewrite:
//
//   - An order is matched by process_node_id OR source_node, so ONE order can
//     legitimately belong to SEVERAL tiles (a loader's order is tracked at the
//     line node but sources from the loader node). It is therefore fanned out to
//     every key it matches, never assigned to just one — that is what the
//     per-node calls did.
//   - A tile with an EMPTY CoreNodeName must match on process_node_id only.
//     ListActiveByProcessNodeOrSource routes those to ListActiveByProcessNode,
//     which has no source_node term; folding "" into the source_node set would
//     wrongly hand such a tile every order with an empty source_node.
//
// Ordering within each tile is o.created_at, matching both per-node forms.
func ListActiveByNodeKeys(db *sql.DB, keys []NodeKey) (map[int64][]Order, error) {
	out := map[int64][]Order{}
	if len(keys) == 0 {
		return out, nil
	}
	var idPlaceholders, namePlaceholders strings.Builder
	idArgs := make([]any, 0, len(keys))
	nameArgs := make([]any, 0, len(keys))
	seenID := make(map[int64]bool, len(keys))
	seenName := make(map[string]bool, len(keys))
	for _, k := range keys {
		if !seenID[k.ProcessNodeID] {
			seenID[k.ProcessNodeID] = true
			if idPlaceholders.Len() > 0 {
				idPlaceholders.WriteByte(',')
			}
			idPlaceholders.WriteByte('?')
			idArgs = append(idArgs, k.ProcessNodeID)
		}
		if k.CoreNodeName != "" && !seenName[k.CoreNodeName] {
			seenName[k.CoreNodeName] = true
			if namePlaceholders.Len() > 0 {
				namePlaceholders.WriteByte(',')
			}
			namePlaceholders.WriteByte('?')
			nameArgs = append(nameArgs, k.CoreNodeName)
		}
	}

	match := `o.process_node_id IN (` + idPlaceholders.String() + `)`
	args := idArgs
	if len(nameArgs) > 0 {
		match += ` OR o.source_node IN (` + namePlaceholders.String() + `)`
		args = append(args, nameArgs...)
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE (`+match+`)
		  AND o.status NOT IN (%s)
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found, err := scanOrders(rows)
	if err != nil {
		return nil, err
	}

	for _, k := range keys {
		if _, done := out[k.ProcessNodeID]; done {
			continue // duplicate key (a node listed twice on one board)
		}
		var mine []Order
		for _, o := range found {
			if o.ProcessNodeID != nil && *o.ProcessNodeID == k.ProcessNodeID {
				mine = append(mine, o)
				continue
			}
			if k.CoreNodeName != "" && o.SourceNode == k.CoreNodeName {
				mine = append(mine, o)
			}
		}
		if mine != nil {
			out[k.ProcessNodeID] = mine
		}
	}
	return out, nil
}

// ListActiveByProcessNodeOrSource returns non-terminal orders tracked at the
// process node or sourcing from sourceNodeName (orders.source_node, the Core
// node name), so a loader sees the demand for orders that take its bins but
// are tracked at the line node. An empty sourceNodeName skips the source match
// (ListActiveByProcessNode).
func ListActiveByProcessNodeOrSource(db *sql.DB, processNodeID int64, sourceNodeName string) ([]Order, error) {
	if sourceNodeName == "" {
		return ListActiveByProcessNode(db, processNodeID)
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT `+selectCols+` `+joinClause+`
		WHERE (o.process_node_id = ? OR o.source_node = ?)
		  AND o.status NOT IN (%s)
		ORDER BY o.created_at`, protocol.TerminalStatusSQLList()), processNodeID, sourceNodeName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// ListHistory returns the status history for one order, oldest first.
func ListHistory(db *sql.DB, orderID int64) ([]History, error) {
	rows, err := db.Query(`SELECT id, order_id, old_status, new_status, detail, created_at FROM order_history WHERE order_id = ? ORDER BY created_at`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []History
	for rows.Next() {
		var h History
		var createdAt string
		if err := rows.Scan(&h.ID, &h.OrderID, &h.OldStatus, &h.NewStatus, &h.Detail, &createdAt); err != nil {
			return nil, err
		}
		h.CreatedAt = helpers.ScanTime(createdAt)
		out = append(out, h)
	}
	return out, rows.Err()
}

// SetPendingIntent writes the order's armed future action (pending_intent, an
// opaque string the engine encodes; "" disarms). It does NOT bump updated_at:
// the intent is bookkeeping for a later event, not a change to the order, and
// updated_at is read by staleness sweeps (see SetFaultClock).
func SetPendingIntent(db *sql.DB, id int64, intent string) error {
	_, err := db.Exec(`UPDATE orders SET pending_intent=? WHERE id=?`, intent, id)
	return err
}

// GetPendingIntent returns the order's armed intent, "" when none is armed.
// sql.ErrNoRows when the order does not exist.
func GetPendingIntent(db *sql.DB, id int64) (string, error) {
	var s string
	err := db.QueryRow(`SELECT pending_intent FROM orders WHERE id=?`, id).Scan(&s)
	return s, err
}

// TakePendingIntent clears the order's intent iff it still equals expected,
// and reports whether THIS call cleared it. The conditional UPDATE is the
// exactly-once decision: of any number of takers racing one intent (a replayed
// Core event, two handlers), one sees RowsAffected == 1 and fires; the rest see
// 0 and do nothing. No updated_at bump, as SetPendingIntent.
func TakePendingIntent(db *sql.DB, id int64, expected string) (bool, error) {
	if expected == "" {
		return false, nil
	}
	res, err := db.Exec(`UPDATE orders SET pending_intent='' WHERE id=? AND pending_intent=?`, id, expected)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// nullInt converts a nullable integer column to *int.
func nullInt(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

// SetReleaseIntent writes an order's release intent (release.Intent JSON;
// "" clears it).
func SetReleaseIntent(db *sql.DB, id int64, intent string) error {
	_, err := db.Exec(`UPDATE orders SET release_intent=?, updated_at=datetime('now') WHERE id=?`, intent, id)
	return err
}

// MarkReleaseIntentSent stamps the intent's sent_at and the release's envelope
// id (release.Intent.Env), through ex: the transaction the release's outbox row
// is written in. A new release is not one Core holds, so unsettled comes off.
// An order with no intent is left alone.
func MarkReleaseIntentSent(ex interface {
	Exec(query string, args ...any) (sql.Result, error)
}, id int64, at, env string) error {
	_, err := ex.Exec(`UPDATE orders SET release_intent =
			json_remove(json_set(release_intent, '$.sent_at', ?, '$.env', ?), '$.unsettled')
		WHERE id = ? AND release_intent <> ''`, at, env, id)
	return err
}

// MarkReleaseIntentUnsettled marks the sent release whose sent_at is sentAt
// as one Core holds while it settles (release.Intent.Unsettled). It reports
// whether the row still held that release.
func MarkReleaseIntentUnsettled(db *sql.DB, id int64, sentAt string) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET release_intent = json_set(release_intent, '$.unsettled', json('true')),
			updated_at = datetime('now')
		WHERE id = ? AND release_intent <> '' AND json_extract(release_intent, '$.sent_at') = ?`, id, sentAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetReleaseHeld writes the sentence the board's chip shows for an order's
// held or rejected release ("" clears it).
func SetReleaseHeld(db *sql.DB, id int64, sentence string) error {
	_, err := db.Exec(`UPDATE orders SET release_held=?, updated_at=datetime('now') WHERE id=?`, sentence, id)
	return err
}

// AskCancel writes the cancel this station asks Core for (domain.CancelIntent
// JSON) through ex, in the transaction that queues its order.cancel, only
// while the row reads what the door read (status at version): a word of
// Core's that moved the row since makes it write nothing, reported false, and
// the door answers by the row as it now stands. No status, no history row.
// One statement.
func AskCancel(ex Execer, id int64, intent, status string, version int64) (bool, error) {
	res, err := ex.Exec(`UPDATE orders SET cancel_intent=?, updated_at=datetime('now')
		WHERE id=? AND status=? AND core_version=?`, intent, id, status, version)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ResentCancel records the envelope a resend of the cancel went in, so a
// refusal of that copy is the one that matches (RefuseCancel). One statement.
func ResentCancel(ex Execer, id int64, env string) error {
	_, err := ex.Exec(`UPDATE orders SET cancel_intent = json_set(cancel_intent, '$.env', ?)
		WHERE id = ? AND cancel_intent <> ''`, env, id)
	return err
}

// RefuseCancel writes Core's sentence onto the cancel this station asked, only
// when the refusal answers it: the envelope it replies to (corID, the
// cancel's envelope id) is the one the cancel last went in, and the cancel is
// unanswered. A stale or repeated refusal matches nothing, and a refusal and
// Core's tell commute: they write different columns. Reports whether it
// wrote. One statement.
func RefuseCancel(db *sql.DB, id int64, corID, sentence string) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET cancel_intent = json_set(cancel_intent, '$.refused', ?),
		updated_at=datetime('now')
		WHERE id = ? AND cancel_intent <> '' AND json_extract(cancel_intent, '$.env') = ?
		  AND COALESCE(json_extract(cancel_intent, '$.refused'), '') = ''`, sentence, id, corID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListReleaseIntentNodes returns the process nodes of every live order that
// holds an unsent release intent: the intent worker's boot and floor sweep. A
// sent intent lingers until Core stages the leg again or it ends, and has
// nothing for the floor to do.
func ListReleaseIntentNodes(db *sql.DB) ([]int64, error) {
	rows, err := db.Query(`SELECT DISTINCT process_node_id FROM orders
		WHERE release_intent <> '' AND json_extract(release_intent, '$.sent_at') IS NULL
		AND process_node_id IS NOT NULL
		AND status NOT IN (` + protocol.TerminalStatusSQLList() + `)`)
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

// ListReleaseIntentOrders returns the live orders at a process node that hold
// a release intent.
func ListReleaseIntentOrders(db *sql.DB, nodeID int64) ([]int64, error) {
	rows, err := db.Query(`SELECT id FROM orders WHERE release_intent <> '' AND process_node_id = ?
		AND status NOT IN (`+protocol.TerminalStatusSQLList()+`) ORDER BY id`, nodeID)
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

// SetWaitPoint records where Core staged an order: the station wait's ordinal
// (nil at a lane wait) and the wait's kind.
func SetWaitPoint(db *sql.DB, uuid string, stationWait *int, waitKind string) error {
	_, err := db.Exec(`UPDATE orders SET station_wait=?, wait_kind=?, updated_at=datetime('now') WHERE uuid=?`,
		stationWait, waitKind, uuid)
	return err
}

// ListQueuedWithReasonAt returns the orders tracked at a set of process nodes
// that are queued with Core's reason for the wait: what a served cell is
// waiting on, in one query. No ids, no statement.
func ListQueuedWithReasonAt(db *sql.DB, processNodeIDs []int64) ([]Order, error) {
	if len(processNodeIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(processNodeIDs)+1)
	marks := make([]string, 0, len(processNodeIDs))
	for _, id := range processNodeIDs {
		args = append(args, id)
		marks = append(marks, "?")
	}
	args = append(args, string(protocol.StatusQueued))
	rows, err := db.Query(`SELECT `+selectCols+` `+joinClause+`
		WHERE o.process_node_id IN (`+strings.Join(marks, ",")+`)
		  AND o.status = ? AND o.queue_reason != ''
		ORDER BY o.created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrders(rows)
}

// applyCancelIntent sets the read fields of the cancel this station asked for
// (domain.CancelIntent): sent while unanswered, refused with Core's sentence,
// on a live row only (an ended row's intent was cleared with its terminal; a
// row an older build ended keeps none). An intent that will not decode reads
// as none and is logged: only this Edge writes the column.
func applyCancelIntent(o *Order) {
	if o.CancelIntent == "" || protocol.IsTerminal(o.Status) {
		return
	}
	in, err := domain.DecodeCancelIntent(o.CancelIntent)
	if err != nil {
		log.Printf("orders: order %d has an unreadable cancel intent: %v — read as none", o.ID, err)
		return
	}
	if in.Unanswered() {
		o.CancelSent = true
		if t := in.SentTime(); !t.IsZero() {
			o.CancelSentAt = &t
		}
	}
	o.CancelRefused = in.Refused
}
