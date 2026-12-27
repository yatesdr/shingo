// Package orders holds order-aggregate persistence for shingo-core: order
// CRUD, history, filters and the order_bins rows. The outer store package keeps
// one-line delegate methods on *store.DB, and callers name orders.Order
// directly. Writes that change bins in the same transaction (a dig leg's steal
// and pencil, HoldLegTx; FailOrderAtomic; ApplyMultiBinArrival) are composition
// methods of the outer store; the single-bin arrival is BinService.ApplyArrival.
package orders

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/internal/nodetree"
	"shingocore/store/reservations"
)

// Order is the order domain entity, domain.Order, aliased so this package and
// the outer store's delegates name it orders.Order. History and Filter live in
// domain too, so www handlers can return an order with its history, and build
// a filter, without importing this package.
type Order = domain.Order

// History is the order-history audit row, domain.OrderHistory.
type History = domain.OrderHistory

// SelectCols is the column list every order read here scans with ScanOrder;
// exported for this package's black-box tests.
//
// The last column is the order's carts (order_bins, one row per lift), read in
// the same statement over idx_order_bins_order: every reader of an order has
// its carts for no further statement. It names the outer row as orders.id, so
// a statement using SelectCols reads FROM orders unaliased (all of them do).
// source_node is where the order lifts from (SourceNodeSQL).
var SelectCols = `id, edge_uuid, station_uid, requested_by, order_type, status, quantity, ` + SourceNodeSQL("orders") + `, delivery_node, process_node, vendor_order_id, vendor_state, robot_id, priority, payload_desc, error_detail, created_at, updated_at, completed_at, parent_order_id, sequence, steps_json, payload_code, wait_index, queue_reason, queue_code, queue_cause, skip_auto_confirm, sibling_order_uuid, key_route, key_task, source_intent, coordinated, remaining_uop, remaining_uop_log_era, remaining_uop_log_id, origin_id, origin_class, open_for_children, recovers_order_id, named_bin_id, station_unaware, projects_to_station_uid, plan, want, steps_done, version, asked_vendor_order_id, block_actions, ` + CartsColSQL

// SourceNodeSQL is where the order lifts from (helpers.SourceNodeSQL).
func SourceNodeSQL(alias string) string { return helpers.SourceNodeSQL(alias) }

// CartsColSQL is the order's carts as one JSON text column: an array of
// [bin_id, pick_step, drop_step], in plan order (a carried-over row, with no
// steps, first). '[]' for an order that carries none.
const CartsColSQL = `COALESCE((SELECT json_agg(json_build_array(ob.bin_id, ob.pick_step, ob.drop_step)
	ORDER BY ob.pick_step NULLS FIRST, ob.id) FROM order_bins ob WHERE ob.order_id = orders.id)::text, '[]')`

// scanCarts reads CartsColSQL's text into the order's carts.
func scanCarts(o *Order, text string) error {
	var raw [][3]*int64
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return fmt.Errorf("order %d: read its carts %q: %w", o.ID, text, err)
	}
	o.Carts = nil // an order that carries no cart has none, not an empty list
	for _, r := range raw {
		if r[0] == nil {
			return fmt.Errorf("order %d: a cart row with no bin in %q", o.ID, text)
		}
		c := domain.Cart{BinID: *r[0]}
		if r[1] != nil {
			p := int(*r[1])
			c.PickStep = &p
		}
		if r[2] != nil {
			d := int(*r[2])
			c.DropStep = &d
		}
		o.Carts = append(o.Carts, c)
	}
	return nil
}

// The admin list queries (List, ListFiltered, ListActive, ListActiveBoard,
// CountActive) return every order type, Core's own compound parents included:
// those can strand at `reshuffling`, and the sweeps that resolve them are easier
// to trust when their subjects are visible. Hiding housekeeping orders is the
// UI's choice, not the store's.

// ScanOrder reads a single orders row.
// Exported for cross-aggregate readers at the outer store/ level.
func ScanOrder(row interface{ Scan(...any) error }) (*Order, error) {
	var o Order
	var parentOrderID, recoversOrderID, namedBinID sql.NullInt64
	var remainingUOP, remainingUOPLogEra, remainingUOPLogID sql.NullInt64
	var queueCode, queueCause sql.NullString
	// origin_id is a nullable UUID — NULL is the honest reading for an order
	// nothing asked for, and it is what the partial index on the column keys off.
	var originID sql.NullString
	// key_route is a JSON array in one TEXT column; '' is the ordinary state.
	var keyRouteJSON string
	// plan is the birth pick as JSON in one TEXT column (v147); '' is none.
	var planJSON string
	// want is the stated height in its one spelling (protocol.Height, v166).
	var want string
	// block_actions is JSONB (v179); NULL is an order sent before the record.
	var blockActions sql.NullString
	// carts is CartsColSQL's text, the order's order_bins rows.
	var carts string
	err := row.Scan(&o.ID, &o.EdgeUUID, &o.StationUID, &o.RequestedBy, &o.OrderType, &o.Status,
		&o.Quantity,
		&o.SourceNode, &o.DeliveryNode, &o.ProcessNode, &o.VendorOrderID, &o.VendorState, &o.RobotID,
		&o.Priority, &o.PayloadDesc, &o.ErrorDetail, &o.CreatedAt, &o.UpdatedAt, &o.CompletedAt,
		&parentOrderID, &o.Sequence, &o.StepsJSON, &o.PayloadCode, &o.WaitIndex, &o.QueueReason, &queueCode, &queueCause,
		&o.SkipAutoConfirm, &o.SiblingOrderUUID, &keyRouteJSON, &o.KeyTask,
		&o.SourceIntent, &o.Coordinated, &remainingUOP, &remainingUOPLogEra, &remainingUOPLogID,
		&originID, &o.OriginClass, &o.OpenForChildren, &recoversOrderID, &namedBinID, &o.StationUnaware, &o.ProjectsToStationUID, &planJSON, &want, &o.StepsDone, &o.Version, &o.AskedVendorOrderID, &blockActions, &carts)
	if err != nil {
		return nil, err
	}
	// AN UNREADABLE CARTS READ FAILS THE ORDER'S READ: a reader that cannot
	// know which carts the order carries must not go on as if it carried none.
	if err := scanCarts(&o, carts); err != nil {
		return nil, err
	}
	if blockActions.Valid {
		// Core writes the column from the blocks it sent, so an unreadable
		// value is a hand edit. It reads as NULL: the block subscriber then
		// reads this order's blocks by their names.
		// PIN: TestCensus_TheBlockRecordIsWrittenWhereBlocksAreSent
		if err := json.Unmarshal([]byte(blockActions.String), &o.BlockActions); err != nil || o.BlockActions == nil {
			log.Printf("orders: order %d has unreadable block_actions %q: %v — read by block names", o.ID, blockActions.String, err)
			o.BlockActions = nil
		}
	}
	if err := o.Want.UnmarshalText([]byte(want)); err != nil {
		// Core writes the column from a want the wire decoded, so this is a
		// hand edit; it reads as none, as an unreadable plan does.
		log.Printf("orders: order %d has unreadable want %q: %v — read as none", o.ID, want, err)
	}
	if planJSON != "" {
		// Unreadable reads as no plan: acquiring then picks its own.
		var p domain.PlannedPick
		if err := json.Unmarshal([]byte(planJSON), &p); err != nil {
			log.Printf("orders: order %d has unparseable plan %q: %v — acquiring will pick", o.ID, planJSON, err)
		} else {
			o.Plan = &p
		}
	}
	if keyRouteJSON != "" {
		// A malformed route reads as none. It cannot be repaired here, and a
		// scan error would take out every query that touches orders; with no
		// route the fleet picks its own path.
		if err := json.Unmarshal([]byte(keyRouteJSON), &o.KeyRoute); err != nil {
			log.Printf("orders: order %d has unparseable key_route %q: %v — dispatching with no route", o.ID, keyRouteJSON, err)
			o.KeyRoute = nil
		}
	}
	if originID.Valid {
		o.OriginID = originID.String
	}
	if parentOrderID.Valid {
		o.ParentOrderID = &parentOrderID.Int64
	}
	if recoversOrderID.Valid {
		o.RecoversOrderID = &recoversOrderID.Int64
	}
	if namedBinID.Valid {
		o.NamedBinID = &namedBinID.Int64
	}
	if remainingUOP.Valid {
		v := int(remainingUOP.Int64)
		o.RemainingUOP = &v
	}
	o.RemainingUOPLogEra, o.RemainingUOPLogID = remainingUOPLogEra.Int64, remainingUOPLogID.Int64
	if queueCode.Valid {
		o.QueueCode = queueCode.String
	}
	if queueCause.Valid {
		o.QueueCause = queueCause.String
	}
	return &o, nil
}

// ScanOrders reads all orders rows from a *sql.Rows.
func ScanOrders(rows *sql.Rows) ([]*Order, error) {
	var orders []*Order
	for rows.Next() {
		o, err := ScanOrder(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// Create inserts a new order row, the rows of the carts it is born holding
// (Order.HoldFromBirth) and its birth history row on the caller's transaction,
// so the three commit together, and sets o.ID.
// PIN: TestCreateOrder_TheOrderAndItsBirthRowCommitTogether
//
// Every order is born through this one INSERT, so its timeline starts with
// its birth row whatever its door; the queue-wait measures anchor on it.
// PIN: TestCreate_WritesABirthHistoryRow
// PIN: TestCensus_OrdersTableInsertStatements
//
// created_at and updated_at come from clock.Now(), not NOW(): an order's age is
// measured on its transitions' clock.
// Scar: store-orders-created-at-on-the-process-clock
func Create(db helpers.QueryRower, o *Order) error {
	now := clock.Now().UTC()
	// The carts it is born holding are written in the INSERT's own statement.
	carts := RowsOf(o.Carts)
	cb, cp, cd := cartArrays(carts)
	id, err := helpers.InsertID(db, `WITH ins AS (INSERT INTO orders (edge_uuid, station_uid, order_type, status, quantity, source_node, delivery_node, process_node, priority, payload_desc, parent_order_id, sequence, steps_json, payload_code, skip_auto_confirm, sibling_order_uuid, key_route, key_task, source_intent, coordinated, origin_id, origin_class, recovers_order_id, named_bin_id, station_unaware, projects_to_station_uid, plan, robot_id, want, requested_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $26, $27, $28, $29, $30, $34, $25, $25) RETURNING id),
		carts AS (INSERT INTO order_bins (order_id, bin_id, pick_step, drop_step)
		          SELECT ins.id, r.bin, r.pick, NULLIF(r.drop, -1)
		            FROM ins, unnest($31::bigint[], $32::bigint[], $33::bigint[]) AS r(bin, pick, drop))
		SELECT id FROM ins`,
		o.EdgeUUID, o.StationUID, o.OrderType, o.Status,
		o.Quantity,
		o.SourceNode, o.DeliveryNode, o.ProcessNode, o.Priority, o.PayloadDesc,
		helpers.NullableInt64(o.ParentOrderID), o.Sequence, o.StepsJSON,
		o.PayloadCode, o.SkipAutoConfirm, o.SiblingOrderUUID,
		marshalKeyRoute(o.KeyRoute), o.KeyTask, o.SourceIntent, o.Coordinated,
		helpers.NullableText(o.OriginID), o.OriginClass,
		helpers.NullableInt64(o.RecoversOrderID),
		helpers.NullableInt64(o.NamedBinID),
		now, o.StationUnaware, o.ProjectsToStationUID, marshalPlan(o.Plan), o.RobotID, o.Want.String(),
		cb, cp, cd, o.RequestedBy)
	if err != nil {
		return fmt.Errorf("create order: %w", err)
	}
	o.ID = id
	// Born at version 1, the column's default (v181): the projection that
	// announces the order carries it.
	o.Version = 1
	o.Carts = nil
	for _, r := range carts {
		p, d := r.PickStep, r.DropStep
		c := domain.Cart{BinID: r.BinID, PickStep: &p}
		if d != OpenLift {
			c.DropStep = &d
		}
		o.Carts = append(o.Carts, c)
	}
	// InsertID rather than Exec: Create takes a QueryRower so it can run inside
	// the issue's transaction, and RETURNING id is how a QueryRower
	// executes an INSERT. The id is discarded.
	if _, err := helpers.InsertID(db,
		`INSERT INTO order_history (order_id, status, detail, created_at)
		 VALUES ($1, $2, 'order created', $3) RETURNING id`,
		id, o.Status, now); err != nil {
		return fmt.Errorf("create order %d birth history: %w", id, err)
	}
	return nil
}

// marshalPlan stores the birth pick. None stays blank rather than 'null', as
// key_route does.
func marshalPlan(p *domain.PlannedPick) string {
	if p == nil {
		return ""
	}
	data, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return string(data)
}

// marshalKeyRoute stores the ordered via-point list. Empty stays blank rather
// than 'null', so the column reads the same whether an order predates the
// feature or simply has no route.
func marshalKeyRoute(points []string) string {
	if len(points) == 0 {
		return ""
	}
	data, err := json.Marshal(points)
	if err != nil {
		return ""
	}
	return string(data)
}

// ListChildren returns all child orders for a parent order.
func ListChildren(db *sql.DB, parentOrderID int64) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE parent_order_id=$1 ORDER BY sequence`, SelectCols), parentOrderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// AwaitingFleetSQL renders "Core has not yet handed this leg to the fleet",
// the question the compound re-drives ask. vendor_order_id is the authority:
// it is set once a leg is handed over and survives a crash. The status half is
// the pre-dispatch family with no ask open (PreDispatchSQL), derived rather
// than listed, so a leg the fleet refused and parked under its cause
// (parkLegOnFleetRefusal) is re-driven, and a leg Core is asking for is not.
// PIN: TestCompound_FleetRefusalParksTheLegAndKeepsTheDemand
//
// alias is the caller's table alias ("" for an unaliased `orders`). The
// spelling lives in helpers.AwaitingFleetSQL, where the burial guard's holder
// arm (helpers.ComingForBinSQL) reads it.
func AwaitingFleetSQL(alias string) string {
	return helpers.AwaitingFleetSQL(alias)
}

// GetNextChild returns the next child order a compound has not yet handed to
// the fleet — see AwaitingFleetSQL for why that is not the same as `pending`.
func GetNextChild(db *sql.DB, parentOrderID int64) (*Order, error) {
	row := db.QueryRow(fmt.Sprintf(
		`SELECT %s FROM orders WHERE parent_order_id=$1 AND %s ORDER BY sequence LIMIT 1`,
		SelectCols, AwaitingFleetSQL("")), parentOrderID)
	return ScanOrder(row)
}

// annotateEpisodeRow writes a cause onto the row that opened the order's current
// passage through `status` (the latest row in it), for a status that is not a
// park: the cause annotates that passage rather than opening one. An order with
// no such row (written before birth rows existed) gets one, dated now.
func annotateEpisodeRow(tx *sql.Tx, id int64, status, reason, code string) error {
	res, err := tx.Exec(
		`UPDATE order_history SET code = $2
		 WHERE id = (SELECT id FROM order_history
		             WHERE order_id = $1 AND status = $3
		             ORDER BY id DESC LIMIT 1)`, id, code, status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = tx.Exec(
		`INSERT INTO order_history (order_id, status, detail, code, created_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		id, status, reason, code, clock.Now().UTC())
	return err
}

// waitEndsSQL is the SET fragment that clears an order's wait when it moves to
// a status that cannot hold one (protocol.CanHoldWait), and "" otherwise. The
// queue columns say what the order waits for now, so a move into a moving
// status clears them in the status's own write, and a move between waiting
// statuses (pending to queued) keeps them. The history keeps the wait's code
// either way.
// PIN: TestWaitEndsWhenTheOrderMoves
func waitEndsSQL(to string) string {
	if protocol.CanHoldWait(protocol.Status(to)) {
		return ""
	}
	return `, queue_reason='', queue_code=NULL, queue_cause=NULL`
}

// UpdateStatusFrom is the compare-and-swap status write: the row moves only if
// its status is still `from`, and false (no error) means a concurrent writer
// moved it first. So a terminal status is absorbing against a caller holding a
// stale snapshot (the lifecycle guard validates against the caller's copy),
// not only against sequential writers.
// PIN: TestLifecycle_StaleCallerCannotResurrectTerminal
//
// It refuses a terminal status: terminal transitions go through
// TerminalizeOrder, which also releases claims and reservations.
// PIN: TestUpdateStatusFrom_RefusesTerminal
func UpdateStatusFrom(db *sql.DB, id int64, from, to, detail string) (bool, error) {
	_, moved, err := UpdateStatusFromWithReason(db, id, from, to, detail, "", "", nil)
	return moved, err
}

// UpdateStatusFromWithReason is UpdateStatusFrom plus the typed reason for the
// history row: code, actor and the JSON reference (nil stores SQL NULL, which
// keeps the partial index small). The code on the history row is what makes a
// wait's cause a time series; orders.queue_code holds only the live one. It
// returns the version the write left on the row (orders.version).
//
// It queues no tell, since this package cannot reach the outbox: production
// writes go through store.DB.UpdateOrderStatusFromWithReason, which runs the Tx
// form and queues the station's tell in the same transaction.
func UpdateStatusFromWithReason(db *sql.DB, id int64, from, to, detail, code, actor string, refJSON any) (int64, bool, error) {
	if protocol.IsTerminal(protocol.Status(to)) {
		return 0, false, fmt.Errorf("UpdateStatusFrom: refusing raw terminal write to %q (id=%d) — route terminal transitions through TerminalizeOrder", to, id)
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	told, moved, err := UpdateStatusFromWithReasonTx(tx, id, from, to, detail, code, actor, refJSON, "")
	if err != nil || !moved {
		return 0, moved, err
	}
	return told.Version, true, tx.Commit()
}

// Told is an order's row as a write its station is told about leaves it, read
// back in that write's own statement (ToldReturning): what the station is sent,
// and whether there is a station to send it to.
type Told struct {
	EdgeUUID       string
	StationUID     string
	RequestedBy    string
	StationUnaware bool
	IsLeg          bool
	Status         protocol.Status
	RobotID        string
	QueueReason    string
	QueueCode      string
	Version        int64
}

// Requester is who asked for the told order: its station, or its Core actor
// (domain.Order.Requester).
func (t Told) Requester() string {
	if t.StationUID != "" {
		return t.StationUID
	}
	return t.RequestedBy
}

// ToldReturning is the RETURNING clause that reads a Told; ScanTold scans it.
// The values are the row's after the write.
const ToldReturning = ` RETURNING edge_uuid, station_uid, requested_by, station_unaware, parent_order_id IS NOT NULL,
	status, robot_id, COALESCE(queue_reason, ''), COALESCE(queue_code, ''), version`

// ScanTold scans ToldReturning's columns, followed by any extra the caller's
// RETURNING appends.
func ScanTold(row interface{ Scan(...any) error }, extra ...any) (Told, error) {
	var t Told
	dest := append([]any{&t.EdgeUUID, &t.StationUID, &t.RequestedBy, &t.StationUnaware, &t.IsLeg,
		&t.Status, &t.RobotID, &t.QueueReason, &t.QueueCode, &t.Version}, extra...)
	err := row.Scan(dest...)
	return t, err
}

// UpdateStatusFromWithReasonTx is the status compare-and-swap plus its history
// row, on the caller's transaction. False (nothing written) means the order is
// no longer in `from`, or has an ask open (ask.go: only the fleet's answer or an
// ending moves it); the caller rolls back and yields, as LifecycleService does
// on a ConcurrentTransition. Terminal writes are refused, as in the wrapper.
// PIN: TestAskClause_OnlyTheAnswerOrAnEndingMovesAnAskedRow
//
// The write bumps orders.version and reads the row back (Told) in its own
// statement, so the caller tells the station what was written. robotID, when
// named, rides the same statement (a move to in_transit names the robot), so
// the vendor write after it tells nothing more; empty keeps the stored robot.
func UpdateStatusFromWithReasonTx(tx *sql.Tx, id int64, from, to, detail, code, actor string, refJSON any, robotID string) (Told, bool, error) {
	if protocol.IsTerminal(protocol.Status(to)) {
		return Told{}, false, fmt.Errorf("UpdateStatusFrom: refusing raw terminal write to %q (id=%d) — route terminal transitions through TerminalizeOrder", to, id)
	}
	// error_detail is cleared: a failed or cancelled write, the statuses that
	// keep one, never reaches here, because both are terminal and refused above.
	told, err := ScanTold(tx.QueryRow(`UPDATE orders SET status=$1, error_detail='', updated_at=$3, version=version+1,
		robot_id=COALESCE(NULLIF($5, ''), robot_id)`+waitEndsSQL(to)+`
		WHERE id=$2 AND status=$4 AND asked_vendor_order_id=''`+ToldReturning,
		to, id, clock.Now().UTC(), from, robotID))
	if errors.Is(err, sql.ErrNoRows) {
		return Told{}, false, nil
	}
	if err != nil {
		return Told{}, false, err
	}
	if _, err := tx.Exec(
		`INSERT INTO order_history (order_id, status, detail, code, actor, ref, created_at)
		 VALUES ($1, $2, $3, NULLIF($4,''), NULLIF($5,''), $6, $7)`,
		id, to, detail, code, actor, refJSON, clock.Now().UTC()); err != nil {
		return Told{}, false, err
	}
	return told, true, nil
}

// ErrWaitIndexMoved is a wait_index write refused because the row is no longer
// at the wait the write advances from: another writer moved it first.
var ErrWaitIndexMoved = errors.New("wait_index is no longer at the wait this write advances from")

// UpdateWaitIndex moves a complex order's wait_index from `from` to `to` after
// one wait segment is released, compare-and-set: a row not at `from` is left
// alone and the answer is ErrWaitIndexMoved, so a settle and a late writer
// cannot both advance one wait. Leaving a wait ends it (waitEndsSQL's rule), so
// the same statement clears the live wait columns rather than leave them to
// LifecycleService.Release, which dispatch.Dispatcher.appendSegmentAndAdvance
// calls after it. The next wait's refusal writes its own cause.
// PIN: TestF1Pin_AWaitIndexAdvanceEndsTheWaitItLeft
// PIN: TestUpdateWaitIndex_AdvancesOnlyFromTheWaitItNames
func UpdateWaitIndex(db *sql.DB, id int64, from, to int) error {
	res, err := db.Exec(`UPDATE orders SET wait_index=$1, updated_at=$3,
		queue_reason='', queue_code=NULL, queue_cause=NULL WHERE id=$2 AND wait_index=$4`,
		to, id, clock.Now().UTC(), from)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("order %d to wait %d: %w", id, to, ErrWaitIndexMoved)
	}
	return nil
}

// AdvanceStepsDone raises steps_done to n, never lowers it: a block replayed
// or delivered out of turn cannot walk the count back. It writes nothing else,
// not even updated_at, which other readers take as the row's last change of
// state; a block finishing is not one.
func AdvanceStepsDone(db *sql.DB, id int64, n int) error {
	_, err := db.Exec(`UPDATE orders SET steps_done = GREATEST(steps_done, $2) WHERE id = $1`, id, n)
	return err
}

// ClaimAppend is the compare-and-set a fleet append is made under: it touches
// the row only while the order is non-terminal, still at waitIndex and still
// carrying stepsJSON (the plan the caller cut its segment from), and reports
// whether it did. A cancel that wrote first, or a plan rewritten since (a claim
// exchange re-pointing a later pickup, dispatch/claim_exchange.go), makes it
// answer false and the caller appends nothing; its updated_at bump refuses an
// exchange that read the row before it. The segment's blocks (actions, block id
// to action) are merged into block_actions in the same statement, which stays
// NULL on an order sent before the record; a refused append's entries are
// re-cut with the same ids on retry (dispatch.mintBlockID).
// PIN: TestCensus_TheBlockRecordIsWrittenWhereBlocksAreSent
func ClaimAppend(db *sql.DB, id int64, waitIndex int, stepsJSON string, actions map[string]string) (bool, error) {
	raw, err := blockActionsJSON(actions)
	if err != nil {
		return false, err
	}
	res, err := db.Exec(fmt.Sprintf(`UPDATE orders SET updated_at=$3,
		block_actions = CASE WHEN block_actions IS NULL THEN NULL ELSE block_actions || $5::jsonb END
		WHERE id=$1 AND wait_index=$2 AND steps_json=$4 AND status NOT IN (%s)`, protocol.TerminalStatusSQLList()),
		id, waitIndex, clock.Now().UTC(), stepsJSON, raw)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// blockActionsJSON is a block record as block_actions stores it: a JSON object,
// '{}' for none (never JSON null, which would read back as unreadable).
func blockActionsJSON(actions map[string]string) (string, error) {
	if len(actions) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return "", fmt.Errorf("encode block actions: %w", err)
	}
	return string(raw), nil
}

// Wait is what an order is waiting on, as its row carries it: the code and the
// sentence the station reads, and the cause, which stays in Core.
type Wait struct {
	Code, Cause, Reason string
}

// WaitTold reports whether a station that holds prev is told next: a new code,
// or a new cause that reads as a new sentence. The wire carries the status, the
// sentence and the code, not the cause, so a cause alone is not news, and a
// sentence whose code and cause are unchanged (a count in it moved) is not a new
// wait. The first wait (prev has no code) reaches the station with the order's
// announcement, not here, and a clear (next has no code) is not a wait. It is
// the one predicate for a change of wait: WaitTells asks it before a tell, and
// WaitOpens before a history row.
// PIN: TestWaitOpens_TheHistoryOpensARowWhereTheStationIsTold
func WaitTold(prev, next Wait) bool {
	return prev.Code != "" && next.Code != "" &&
		(prev.Code != next.Code || (prev.Cause != next.Cause && prev.Reason != next.Reason))
}

// WaitTells reports whether a write of next over prev is told to the order's
// station: a change WaitTold tells, on an order that is waiting (`queued`,
// IsWaiting), that is not a compound leg. A `pending` order's first cause is
// told by the park that follows it, whose status write carries it; a leg's wait
// is its parent's business. The write that tells bumps orders.version in the
// same statement.
func WaitTells(status protocol.Status, isLeg bool, prev, next Wait) bool {
	return !isLeg && protocol.IsWaiting(status) && WaitTold(prev, next)
}

// WaitOpens reports whether next opens a row of its own on the order's history:
// the first wait (prev has no code), or a change WaitTold tells. A change it
// does not tell (a count in the sentence, a cause under the same sentence)
// rewrites the live columns and opens no row; the row it would have opened
// carries the same code and sentence as the one before it.
func WaitOpens(prev, next Wait) bool {
	return next.Code != "" && (prev.Code == "" || WaitTold(prev, next))
}

// SetQueueDetail stores why an order waits, in one write: the generated
// sentence (queue_reason), its wire code (queue_code) and Core's call-site tag
// (queue_cause). All empty clears them (LifecycleService.Restart does, for a
// parent back from its dig). NULL code or cause is a cleared reason or a row
// from before the columns.
//
// It is the general writer of the three: the store's TakeSoftHolds, takeSlotTx
// and MarkCompoundLegsWaiting write a wait in their own statements, and a status
// move (waitEndsSQL), UpdateWaitIndex and the terminal write clear them. Waits
// should come through dispatch's formatter, so no free-text reason lands.
func SetQueueDetail(db *sql.DB, id int64, reason, code, cause string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if _, _, err := SetQueueDetailTx(tx, id, reason, code, cause); err != nil {
		return err
	}
	return tx.Commit()
}

// SetQueueDetailTx is SetQueueDetail on the caller's transaction, returning the
// row as written and whether the station is told (WaitTells), for the caller to
// queue on tx. A terminal order is not written, columns or history.
// PIN: TestSetQueueDetail_LeavesATerminalRowAlone
//
// A wait's code lands on order_history by the status the row rests in, read
// under its lock: a waiting status, or a compound leg resting `pending` until
// its hand, opens a row per change of wait (WaitOpens); a plain `pending`
// order's door is about to move it, and the code rides that transition
// (LifecycleService.historyReason); any other status annotates the row that
// opened it. A clear leaves history alone.
// PIN: TestSetQueueDetail_EachCauseChangeIsItsOwnRow
// PIN: TestSetQueueDetail_EveryLegWaitLandsInHistory
// PIN: TestSetQueueDetail_APendingNonLegStillWritesNoRow
func SetQueueDetailTx(tx *sql.Tx, id int64, reason, code, cause string) (Told, bool, error) {
	// The row as it was, locked, when this write is a wait: its status and
	// parent say where a history row lands, and its wait is the prev WaitOpens
	// compares. A clear reads nothing.
	var status string
	var parentOrderID sql.NullInt64
	var prev Wait
	if code != "" {
		if err := tx.QueryRow(`SELECT status, parent_order_id, COALESCE(queue_code, ''),
			COALESCE(queue_cause, ''), COALESCE(queue_reason, '')
			FROM orders WHERE id=$1 FOR UPDATE`, id).
			Scan(&status, &parentOrderID, &prev.Code, &prev.Cause, &prev.Reason); err != nil {
			return Told{}, false, err
		}
	}
	// A WAIT THE STATION IS TOLD BUMPS THE VERSION, in this statement: a
	// changed wait on a waiting order that is not a compound leg (WaitTells).
	// Any other write here is not told and leaves the version alone.
	tells := code != "" && WaitTells(protocol.Status(status), parentOrderID.Valid, prev,
		Wait{Code: code, Cause: cause, Reason: reason})
	told, err := ScanTold(tx.QueryRow(fmt.Sprintf(
		`UPDATE orders SET queue_reason=$1, queue_code=$4, queue_cause=$5, updated_at=$3,
		 version=version+CASE WHEN $6 THEN 1 ELSE 0 END
		 WHERE id=$2 AND status NOT IN (%s)`+ToldReturning, protocol.TerminalStatusSQLList()),
		reason, id, clock.Now().UTC(), helpers.NullableText(code), helpers.NullableText(cause), tells))
	if errors.Is(err, sql.ErrNoRows) {
		// A terminal order: nothing written, nothing to stamp, nothing told.
		return Told{}, false, nil
	}
	if err != nil {
		return Told{}, false, err
	}

	// The wait's history row, by the status read above (the doc says where).
	if code != "" {
		opens := WaitOpens(prev, Wait{Code: code, Cause: cause, Reason: reason})
		s := protocol.Status(status)
		switch {
		case protocol.IsTerminal(s):
			// Nothing. A QueueCode over a TermCode is a category error.
		case s == protocol.StatusPending && parentOrderID.Valid:
			// A leg rests `pending` until its hand: each wait is a row of its own.
			if !opens {
				break
			}
			if _, err := tx.Exec(
				`INSERT INTO order_history (order_id, status, detail, code, created_at)
				 VALUES ($1, $2, $3, $4, $5)`,
				id, status, reason, code, clock.Now().UTC()); err != nil {
				return Told{}, false, err
			}
		case s == protocol.StatusPending:
			// Nothing. The door that wrote this is about to move the order, and
			// its code rides the transition onto the new row.
		default:
			// A park (IsWaiting) opens a row per change of wait, one per park and
			// not one per pass (WaitOpens). A status the fleet reported, such as a
			// `staged` order labelled with its station wait (MarkStationWaitIfOwned),
			// is not a park: its cause annotates the row that opened it.
			if !protocol.IsWaiting(s) {
				if err := annotateEpisodeRow(tx, id, status, reason, code); err != nil {
					return Told{}, false, err
				}
				break
			}
			if !opens {
				break
			}
			if _, err := tx.Exec(
				`INSERT INTO order_history (order_id, status, detail, code, created_at)
				 VALUES ($1, $2, $3, $4, $5)`,
				id, status, reason, code, clock.Now().UTC()); err != nil {
				return Told{}, false, err
			}
		}
	}
	return told, tells, nil
}

// LinkSiblingsByEdgeUUID records a two-robot swap pairing (supply ↔ evac)
// on Core, setting each order's sibling_order_uuid to the other.
//
// Keyed on edge_uuid because the pairing is expressed in the two legs' own
// UUIDs, independent of Core's ids and of which leg's ComplexOrderRequest
// landed first. The link rides the second leg's ComplexOrderRequest, in its
// SiblingOrderUUID field; no message of its own carries it.
//
// One statement sets both directions; idempotent. Returns the number of order
// rows updated (0, 1, or 2).
func LinkSiblingsByEdgeUUID(db *sql.DB, uuidA, uuidB string) (int64, error) {
	res, err := db.Exec(`UPDATE orders SET
		sibling_order_uuid = CASE edge_uuid WHEN $1 THEN $2 WHEN $2 THEN $1 END,
		updated_at = $3
		WHERE edge_uuid IN ($1, $2)`, uuidA, uuidB, clock.Now().UTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// BindTradeLegTx rewrites an unsent order's plan and names its sibling in one
// statement: a home clear's partial move becoming one leg of the two-robot
// trade (dispatch/clear_home.go, issueClearTrade). Guarded on no vendor order
// and a live status, so a move the fleet already has is not re-planned.
// Its carts move with the plan in the same transaction (rows: the walk over
// the new plan, ReplaceOrderBins). Reports whether the row was written.
func BindTradeLegTx(tx *sql.Tx, id int64, stepsJSON, siblingUUID string, rows []OrderBinRow) (bool, error) {
	res, err := tx.Exec(fmt.Sprintf(`UPDATE orders SET steps_json=$2, sibling_order_uuid=$3, updated_at=$4
		WHERE id=$1 AND vendor_order_id = '' AND status NOT IN (%s)`, protocol.TerminalStatusSQLList()),
		id, stepsJSON, siblingUUID, clock.Now().UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, ReplaceOrderBins(tx, id, rows)
}

// ReleaseTerminalEdgeUUID blanks edge_uuid on terminal orders holding it, so a
// deterministic uuid can be minted again, and returns how many rows it cleared.
// idx_orders_uuid is unique over a non-blank edge_uuid, and carried-bin
// recovery mints its uuid from its subject (the bin and the robot), so a racing
// double-create collides on the index instead of putting two robots on one bin;
// a dead order holding that uuid would leave the subject unactionable. Terminal
// only: a live holder is doing the work, and freeing its uuid would let a second
// order be minted for the same subject. The row and its history are kept; only
// the index entry is given up.
func ReleaseTerminalEdgeUUID(db *sql.DB, uuid string) (int64, error) {
	if uuid == "" {
		return 0, nil
	}
	terminals := protocol.TerminalStatuses()
	names := make([]string, len(terminals))
	for i, t := range terminals {
		names[i] = string(t)
	}
	res, err := db.Exec(`UPDATE orders SET edge_uuid='', updated_at=$3
		WHERE edge_uuid=$1 AND status = ANY($2)`, uuid, names, clock.Now().UTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SiblingUUID returns the order's two-robot swap sibling edge UUID, or "".
func SiblingUUID(db *sql.DB, id int64) (string, error) {
	var s string
	err := db.QueryRow(`SELECT sibling_order_uuid FROM orders WHERE id=$1`, id).Scan(&s)
	return s, err
}

// UpdateVendorKeepingRobot stores vendor-side identifiers on an order in one
// statement when the write cannot change what its station is told: it names no
// robot (the robot is written blank, as a redirect clears it) or the robot the
// row already holds. It reports whether it wrote; false means the write would
// change the robot, and the caller takes the telling path (UpdateVendorTx).
func UpdateVendorKeepingRobot(db *sql.DB, id int64, vendorOrderID, vendorState, robotID string) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET vendor_order_id=$1, vendor_state=$2, robot_id=$3, updated_at=$5
		WHERE id=$4 AND ($3 = '' OR robot_id = $3)`, vendorOrderID, vendorState, robotID, id, clock.Now().UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RobotIDKeepingRobot is UpdateVendorKeepingRobot for a bare robot write: one
// statement when it names no robot or the one held.
func RobotIDKeepingRobot(db *sql.DB, id int64, robotID string) (bool, error) {
	res, err := db.Exec(`UPDATE orders SET robot_id=$1, updated_at=$3 WHERE id=$2 AND ($1 = '' OR robot_id = $1)`,
		robotID, id, clock.Now().UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// UpdateVendor stores vendor-side identifiers on an order, on its own
// transaction. It queues no tell: production writes go through
// store.DB.UpdateOrderVendor, which runs UpdateVendorTx and tells the station.
func UpdateVendor(db *sql.DB, id int64, vendorOrderID, vendorState, robotID string) error {
	return inTx(db, func(tx *sql.Tx) error {
		_, _, err := UpdateVendorTx(tx, id, vendorOrderID, vendorState, robotID)
		return err
	})
}

// UpdateVendorTx stores vendor-side identifiers on an order, on the caller's
// transaction. It returns the row as written and whether the write changed the
// robot to a named one: the one write here its station is told, which bumps
// orders.version in the same statement. A write that names no robot (a
// redirect's clear) or the robot already held changes nothing the station
// hears: told none, the station keeps the robot it has.
func UpdateVendorTx(tx *sql.Tx, id int64, vendorOrderID, vendorState, robotID string) (Told, bool, error) {
	was, err := lockRobot(tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Told{}, false, nil
	}
	if err != nil {
		return Told{}, false, err
	}
	changed := robotID != "" && robotID != was
	told, err := ScanTold(tx.QueryRow(`UPDATE orders SET vendor_order_id=$1, vendor_state=$2, robot_id=$3, updated_at=$5,
		version=version+CASE WHEN $6 THEN 1 ELSE 0 END
		WHERE id=$4`+ToldReturning,
		vendorOrderID, vendorState, robotID, id, clock.Now().UTC(), changed))
	return told, changed, err
}

// lockRobot reads the order's robot and locks its row for the write that
// follows on tx, so whether that write changes the robot is decided against
// the row it then writes.
func lockRobot(tx *sql.Tx, id int64) (string, error) {
	var was string
	err := tx.QueryRow(`SELECT robot_id FROM orders WHERE id=$1 FOR UPDATE`, id).Scan(&was)
	return was, err
}

// inTx runs fn on a transaction of its own and commits it.
func inTx(db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SetCompoundOpen writes orders.open_for_children, whether a compound parent
// may still gain children; dispatch.Dispatcher.advanceCompoundChapterEnd and
// engine.ReconciliationService.AdvanceStuckReshuffleParents read it. Both
// directions go through this function, the value a parameter. An order is born
// sealed by the column's default (Create does not bind it), and nothing seals a
// compound when its last leg completes: a reshuffle between moves has every
// child terminal and is not finished. No product code calls it. A write that
// matches no row is an error: a dropped seal would surface as a reshuffle that
// completed half dug.
// PIN: TestCompoundSealed_BornSealed
// PIN: TestCompoundSealed_MissingOrderIsAnError
func SetCompoundOpen(db *sql.DB, parentOrderID int64, open bool) error {
	res, err := db.Exec(`UPDATE orders SET open_for_children=$1, updated_at=$3 WHERE id=$2`,
		open, parentOrderID, clock.Now().UTC())
	if err != nil {
		return fmt.Errorf("set open_for_children=%t on order %d: %w", open, parentOrderID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set open_for_children on order %d: rows affected: %w", parentOrderID, err)
	}
	if n == 0 {
		return fmt.Errorf("set open_for_children=%t: order %d does not exist", open, parentOrderID)
	}
	return nil
}

// UpdateDeliveryNode rewrites the delivery_node field.
func UpdateDeliveryNode(db *sql.DB, id int64, deliveryNode string) error {
	_, err := db.Exec(`UPDATE orders SET delivery_node=$1, updated_at=$3 WHERE id=$2`,
		deliveryNode, id, clock.Now().UTC())
	return err
}

// UpdateRemainingUOP rewrites the remaining_uop field: the operator's declared
// release-correction count carried to the scanner's bin claim, with the row of
// the order's station's log it stands at (logEra, logID; both zero for none,
// written NULL). nil clears it to NULL (a plain claim, no manifest sync).
// Planning writes it at intake (applyTransport) so the scanner, which has no
// envelope, can seed the same claim and sync.
func UpdateRemainingUOP(db *sql.DB, id int64, remainingUOP *int, logEra, logID int64) error {
	var era, row sql.NullInt64
	if logEra != 0 || logID != 0 {
		era, row = sql.NullInt64{Int64: logEra, Valid: true}, sql.NullInt64{Int64: logID, Valid: true}
	}
	_, err := db.Exec(`UPDATE orders SET remaining_uop=$1, remaining_uop_log_era=$4, remaining_uop_log_id=$5,
		updated_at=$3 WHERE id=$2`, helpers.NullableInt(remainingUOP), id, clock.Now().UTC(), era, row)
	return err
}

// Complete marks an order as completed (timestamp only; status transitions
// happen via UpdateStatusFromWithReason and TerminalizeOrder).
func Complete(db helpers.Execer, id int64) error {
	_, err := db.Exec(`UPDATE orders SET completed_at=$2, updated_at=$2 WHERE id=$1`, id, clock.Now().UTC())
	return err
}

// Get fetches an order by ID, on a connection of its own or on a caller's
// transaction.
func Get(db helpers.QueryRower, id int64) (*Order, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s FROM orders WHERE id=$1`, SelectCols), id)
	return ScanOrder(row)
}

// GetByUUID fetches the most recent order for the given edge UUID.
func GetByUUID(db *sql.DB, uuid string) (*Order, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s FROM orders WHERE edge_uuid=$1 ORDER BY id DESC LIMIT 1`, SelectCols), uuid)
	return ScanOrder(row)
}

// GetRecovering returns the order that recovers cancelledID -- the return
// order whose recovers_order_id names it -- or (nil, nil) when there is none.
// Newest first: an order that left several bins has a return for each, and
// the page shows the one made last. Served by the partial index v140 builds.
func GetRecovering(db *sql.DB, cancelledID int64) (*Order, error) {
	row := db.QueryRow(fmt.Sprintf(
		`SELECT %s FROM orders WHERE recovers_order_id=$1 ORDER BY id DESC LIMIT 1`, SelectCols), cancelledID)
	o, err := ScanOrder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("order recovering %d: %w", cancelledID, err)
	}
	return o, nil
}

// GetByVendorID fetches an order by its vendor-side order ID.
func GetByVendorID(db *sql.DB, vendorOrderID string) (*Order, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s FROM orders WHERE vendor_order_id=$1 LIMIT 1`, SelectCols), vendorOrderID)
	return ScanOrder(row)
}

// List returns up to `limit` orders, optionally filtered by status.
func List(db *sql.DB, status string, limit int) ([]*Order, error) {
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE status=$1 ORDER BY id DESC LIMIT $2`, SelectCols), status, limit)
	} else {
		rows, err = db.Query(fmt.Sprintf(`SELECT %s FROM orders ORDER BY id DESC LIMIT $1`, SelectCols), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// Filter supports filtered, paginated order queries. See domain.OrderFilter.
type Filter = domain.OrderFilter

// RequesterColumn is the orders or mission_telemetry column requester r lives
// in (helpers.RequesterColumn): requested_by for a Core actor, else station_uid.
func RequesterColumn(r string) string { return helpers.RequesterColumn(r) }

// RequesterSQL is the requester of the orders or mission_telemetry row named by
// alias, as one SQL expression (helpers.RequesterSQL).
func RequesterSQL(alias string) string { return helpers.RequesterSQL(alias) }

// likeEscaper escapes a search term's own wildcards, so a search for "ALN_00"
// means that and not "ALN" + any character + "00".
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// searchColumns are what the orders board prints in a row: the id, the route's
// three nodes, the requester (its station, or a Core actor), type, payload,
// status, robot and the wait sentence.
var searchColumns = []string{"CAST(id AS text)", SourceNodeSQL("orders"), "process_node", "delivery_node",
	"station_uid", "requested_by", "order_type", "payload_code", "payload_desc", "status", "robot_id", "queue_reason"}

// filterWhere builds the WHERE clause and its arguments for a Filter. ONE
// builder for ListFiltered and CountFiltered, so a page and its total cannot
// describe different sets.
func filterWhere(f Filter) (string, []any) {
	where := ` WHERE true`
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	in := func(n int, at func(int) any) string {
		ph := make([]string, n)
		for i := range n {
			ph[i] = arg(at(i))
		}
		return strings.Join(ph, ", ")
	}

	if len(f.Statuses) > 0 {
		where += ` AND status IN (` + in(len(f.Statuses), func(i int) any { return f.Statuses[i] }) + `)`
	}
	if f.ActiveOnly {
		where += fmt.Sprintf(` AND status NOT IN (%s)`, protocol.TerminalStatusSQLList())
	}
	if len(f.IDs) > 0 {
		where += ` AND id IN (` + in(len(f.IDs), func(i int) any { return f.IDs[i] }) + `)`
	}
	if q := strings.TrimSpace(f.Search); q != "" {
		p := arg("%" + likeEscaper.Replace(q) + "%")
		ors := make([]string, len(searchColumns))
		for i, c := range searchColumns {
			ors[i] = c + " ILIKE " + p
		}
		where += ` AND (` + strings.Join(ors, " OR ") + `)`
	}
	if f.StationID != "" {
		where += ` AND ` + RequesterColumn(f.StationID) + ` = ` + arg(f.StationID)
	}
	if f.Since != nil {
		where += ` AND created_at >= ` + arg(*f.Since)
	}
	return where, args
}

// ListFiltered returns the orders a filter matches, newest first: one page, or
// every row when NoLimit says so.
func ListFiltered(db *sql.DB, f Filter) ([]*Order, error) {
	where, args := filterWhere(f)
	query := fmt.Sprintf(`SELECT %s FROM orders`, SelectCols) + where + ` ORDER BY id DESC`
	if !f.NoLimit {
		if f.Limit <= 0 {
			f.Limit = 100
		}
		args = append(args, f.Limit, f.Offset)
		query += fmt.Sprintf(` LIMIT $%d OFFSET $%d`, len(args)-1, len(args))
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// CountFiltered is how many orders the filter matches with no page applied —
// the total a paged board states beside its page.
func CountFiltered(db *sql.DB, f Filter) (int, error) {
	where, args := filterWhere(f)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM orders`+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count filtered orders: %w", err)
	}
	return n, nil
}

// ActiveIDsByRobot maps each robot carrying a live order to that order's id;
// a robot with none is absent. It backs robot_confidence_samples.order_id,
// the mission a localization reading was taken on, which cannot be rebuilt
// once the orders age out. The status term is the positive IN, so
// idx_orders_status serves it where NOT IN would scan the whole history.
// DISTINCT ON takes the most recently updated live order when a robot has two,
// as it does during a handoff.
func ActiveIDsByRobot(db *sql.DB) (map[string]int64, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT DISTINCT ON (robot_id) robot_id, id
		 FROM orders
		 WHERE robot_id <> '' AND status IN (%s)
		 ORDER BY robot_id, updated_at DESC, id DESC`, protocol.NonTerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var robot string
		var id int64
		if err := rows.Scan(&robot, &id); err != nil {
			return nil, err
		}
		out[robot] = id
	}
	return out, rows.Err()
}

// OrderRobot is one order's station and robot, as the live robot feed reads
// them (engine/robot_watch.go).
type OrderRobot struct {
	UUID       string
	StationUID string
	RobotID    string
}

// RobotsByUUID returns the station and robot of each order among uuids that
// the fleet holds on a robot: one statement, on idx_orders_uuid. "The fleet
// holds it" is protocol.IsVendorTracked (dispatched, in transit, staged or
// faulted), not merely "not terminal": robot_id is not cleared when an order
// goes back to queued, so a queued order can name the robot of a vendor leg
// that was cancelled, and a delivered or terminal one the robot that has
// driven off to other work. An order not found, not
// held by the fleet, or with no robot is absent. No uuids, no statement.
func RobotsByUUID(db *sql.DB, uuids []string) ([]OrderRobot, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(uuids))
	args := make([]any, len(uuids))
	for i, u := range uuids {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = u
	}
	rows, err := db.Query(fmt.Sprintf(
		`SELECT edge_uuid, station_uid, robot_id FROM orders
		  WHERE edge_uuid IN (%s) AND robot_id <> '' AND status IN (%s)`,
		strings.Join(ph, ", "), protocol.VendorTrackedStatusSQLList()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrderRobot
	for rows.Next() {
		var r OrderRobot
		if err := rows.Scan(&r.UUID, &r.StationUID, &r.RobotID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListActive returns all orders in non-terminal statuses.
func ListActive(db *sql.DB) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE status NOT IN (%s) ORDER BY id DESC`, SelectCols, protocol.TerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListActiveByStation returns the non-terminal orders for one station.
//
// It backs the healing half of the order reconcile: Core answers an Edge's
// status request with these, minus the ones the Edge already named, so an order
// Core authored and the Edge never heard about gets a row. Same non-terminal
// predicate as ListActive, so the two cannot disagree about what "active" means.
func ListActiveByStation(db *sql.DB, stationID string) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT %s FROM orders WHERE %s = $1 AND status NOT IN (%s) ORDER BY id DESC`,
		SelectCols, RequesterColumn(stationID), protocol.TerminalStatusSQLList()), stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ActiveByDeliveryNodes returns non-terminal orders whose delivery_node is one of
// the given names — the active stores targeting a lane (the tiered-entry gate's
// input). Empty names → no orders.
func ActiveByDeliveryNodes(db *sql.DB, names []string) ([]*Order, error) {
	if len(names) == 0 {
		return nil, nil
	}
	ph := make([]string, len(names))
	args := make([]any, len(names))
	for i, n := range names {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = n
	}
	rows, err := db.Query(fmt.Sprintf(
		`SELECT %s FROM orders WHERE delivery_node IN (%s) AND status NOT IN (%s) ORDER BY id`,
		SelectCols, strings.Join(ph, ", "), protocol.TerminalStatusSQLList()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ActiveGateCandidates returns every live order that could be parked at a lane
// wait: one the fleet has (a vendor order) that carries a plan. The lane is the
// wait step's (WaitLane) inside steps_json, which is TEXT, and the wait that
// matters is the one at wait_index, so the wait-step test is in Go
// (dispatch.gateStagedForGroup); an endpoint match against the lane's slots
// would miss an order whose lane entry is interior to its plan. Each row also
// carries, in the same statement, the node its first cart reads at (a dig leg
// waits at its lane once its blocker is lifted) and the demand it presents
// (LoadDemandRank's columns), which the group gate orders its waiters by
// (DemandRank.Precedes), so no reader reads a bin or a rank per order.
func ActiveGateCandidates(db *sql.DB) ([]*GateCandidate, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT q.*, %s
		   FROM (SELECT %s,
		                COALESCE((SELECT n.name FROM order_bins ob JOIN bins b ON b.id = ob.bin_id
		                            JOIN nodes n ON n.id = b.node_id
		                           WHERE ob.order_id = orders.id
		                           ORDER BY ob.pick_step NULLS FIRST, ob.id LIMIT 1), '') AS gate_bin_node
		           FROM orders
		          WHERE vendor_order_id <> '' AND steps_json <> ''
		            AND status NOT IN (%s)) q
		   LEFT JOIN orders gp ON gp.id = q.parent_order_id
		  ORDER BY q.id`,
		helpers.DemandRankColumnsSQL("q", "gp"), SelectCols, protocol.TerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*GateCandidate
	for rows.Next() {
		c := &GateCandidate{}
		o, err := ScanOrder(withTrailing{rows, []any{&c.BinNode, &c.Rank.Priority, &c.Rank.CreatedAt, &c.Rank.ID}})
		if err != nil {
			return nil, err
		}
		c.Order = o
		out = append(out, c)
	}
	return out, rows.Err()
}

// WaitSpotsBound is, per spot of spots, how many live fleet orders other than
// exceptOrderID are bound for it: the order's plan holds a lane wait at that
// spot and the step after it, the entry into the lane, is not done (steps_done,
// which the block subscriber advances). A robot let in still drives through
// its spot, so it stays bound until it is known to be in the lane; a lost
// count keeps it bound longer, never shorter. A spot no order is bound for is
// absent. One statement; dispatch reads it to choose a waiting spot.
// PIN: TestWaitSpot_TheFirstOrderGetsTheSpotNearestTheWayIn
func WaitSpotsBound(db *sql.DB, spots []string, exceptOrderID int64) (map[string]int, error) {
	raw, err := json.Marshal(spots)
	if err != nil {
		return nil, err
	}
	// st.pos counts from 1, so the step after the wait is done once steps_done
	// reaches st.pos + 1.
	rows, err := db.Query(fmt.Sprintf(`SELECT st.step->>'node', count(DISTINCT o.id)
		  FROM orders o CROSS JOIN LATERAL jsonb_array_elements(
		         CASE WHEN left(COALESCE(o.steps_json, ''), 1) = '[' THEN o.steps_json::jsonb ELSE '[]'::jsonb END
		       ) WITH ORDINALITY AS st(step, pos)
		 WHERE o.vendor_order_id <> '' AND o.status NOT IN (%[1]s) AND o.id <> $2
		   AND st.step->>'action' = '%[2]s' AND st.step->>'wait_kind' = '%[3]s'
		   AND st.step->>'node' IN (SELECT jsonb_array_elements_text($1::jsonb))
		   AND o.steps_done <= st.pos
		 GROUP BY 1`, protocol.TerminalStatusSQLList(), protocol.ActionWait, protocol.WaitKindLane),
		string(raw), exceptOrderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var spot string
		var n int
		if err := rows.Scan(&spot, &n); err != nil {
			return nil, err
		}
		out[spot] = n
	}
	return out, rows.Err()
}

// GateCandidate is one ActiveGateCandidates row: the order, the name of the
// node its bin reads at ("" when it has no bin or the bin is on no node), and
// the demand it presents at a rank comparison.
type GateCandidate struct {
	*Order
	BinNode string
	Rank    DemandRank
}

// withTrailing scans a row whose columns are an order's followed by extras.
type withTrailing struct {
	row   interface{ Scan(...any) error }
	extra []any
}

func (w withTrailing) Scan(dest ...any) error {
	return w.row.Scan(append(dest, w.extra...)...)
}

// CountActive returns the number of orders in non-terminal statuses, using
// the same WHERE clause as ListActive so the count matches the list exactly.
// Backs the dashboard "in flight" KPI.
func CountActive(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders WHERE status NOT IN (%s)`,
		protocol.TerminalStatusSQLList())).Scan(&n)
	return n, err
}

// ListActiveBoard returns active non-terminal orders with an assigned robot,
// ordered oldest-first for the task board display.
func ListActiveBoard(db *sql.DB) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT %s FROM orders WHERE status NOT IN (%s) AND robot_id != '' ORDER BY created_at ASC`,
		SelectCols, protocol.TerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListDistinctStations returns the distinct requesters seen on orders, sorted:
// every station uid and every Core actor. These are the values a dashboard's
// station scope can actually match — the board filter below compares each
// exactly with station_uid or requested_by, so offering anything else in a
// picker would silently empty the board.
func ListDistinctStations(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT r FROM (SELECT station_uid AS r FROM orders UNION SELECT requested_by FROM orders) s
		WHERE r <> '' ORDER BY r`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListActiveBoardFiltered is ListActiveBoard scoped to a set of requesters, the
// server-side "area" filter for a dashboard (dashboards.stations_json); no
// stations means plant-wide, as ListActiveBoard. Each entry is matched in the
// column its kind lives in (RequesterColumn): a Core actor against
// requested_by, anything else against station_uid. A blank entry, which the
// stations picker does not offer (apiStations skips blank uids), would also
// match a Core actor's orders (RequesterColumn says why).
func ListActiveBoardFiltered(db *sql.DB, stations []string) ([]*Order, error) {
	if len(stations) == 0 {
		return ListActiveBoard(db)
	}
	var args []any
	in := map[string][]string{}
	for _, s := range stations {
		args = append(args, s)
		col := RequesterColumn(s)
		in[col] = append(in[col], fmt.Sprintf("$%d", len(args)))
	}
	var scope []string
	if ph := in["station_uid"]; len(ph) > 0 {
		scope = append(scope, "station_uid IN ("+strings.Join(ph, ",")+")")
	}
	if ph := in["requested_by"]; len(ph) > 0 {
		scope = append(scope, "requested_by IN ("+strings.Join(ph, ",")+")")
	}
	query := fmt.Sprintf(
		`SELECT %s FROM orders WHERE status NOT IN (%s) AND robot_id != '' AND (%s) ORDER BY created_at ASC`,
		SelectCols, protocol.TerminalStatusSQLList(), strings.Join(scope, " OR "))
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListHistory returns the audit log entries for an order, oldest first.
func ListHistory(db *sql.DB, orderID int64) ([]*History, error) {
	rows, err := db.Query(`SELECT id, order_id, status, detail, code, actor, ref, created_at
		FROM order_history WHERE order_id=$1 ORDER BY id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var history []*History
	for rows.Next() {
		var h History
		var code, actor sql.NullString
		var ref []byte
		if err := rows.Scan(&h.ID, &h.OrderID, &h.Status, &h.Detail, &code, &actor, &ref, &h.CreatedAt); err != nil {
			return nil, err
		}
		h.Code, h.Actor = code.String, actor.String
		// A malformed ref is left nil rather than failing the whole read: the
		// history row's job is the timeline, and one bad JSON blob must not
		// hide an order's transitions.
		if len(ref) > 0 {
			var r protocol.TermRef
			if err := json.Unmarshal(ref, &r); err == nil {
				h.Ref = &r
			}
		}
		history = append(history, &h)
	}
	return history, rows.Err()
}

// LatestHistoryTimesForStatus is LatestHistoryForStatus over many orders in one
// round trip: order id -> when that order most recently reached the status, the
// instant alone. Its readers want a set (the health gauge's faulted orders, a
// robot's order on the robots page), and a query per order made a fleet-wide
// dropout's poll as many queries as it had faults. DISTINCT ON orders by id
// DESC, as the single-row read does, so the two agree on which row is latest.
// An empty id list is a nil map and no query.
func LatestHistoryTimesForStatus(db *sql.DB, orderIDs []int64, status protocol.Status) (map[int64]time.Time, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	// The id set is a positional IN list.
	ph := make([]string, len(orderIDs))
	args := make([]any, 0, len(orderIDs)+1)
	for i, id := range orderIDs {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args = append(args, id)
	}
	args = append(args, string(status))
	rows, err := db.Query(`SELECT DISTINCT ON (order_id) order_id, created_at
		FROM order_history WHERE order_id IN (`+strings.Join(ph, ",")+`)
		  AND status=$`+strconv.Itoa(len(orderIDs)+1)+`
		ORDER BY order_id, id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("latest %s history for %d orders: %w", status, len(orderIDs), err)
	}
	defer rows.Close()
	out := make(map[int64]time.Time, len(orderIDs))
	for rows.Next() {
		var id int64
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// LaneWitness is what Tier 2 reads of a never-dispatched order that might wall
// a lane: whether it holds a slot row (an active slot reservation) in that lane,
// and when it last moved (its newest history row's time; zero when it has none).
type LaneWitness struct {
	HoldsSlot bool
	LastMoved time.Time
}

// LaneWitnesses reads, in one statement, LaneWitness for each of orderIDs
// against laneID's slots. An order with no row in orders is absent.
func LaneWitnesses(db *sql.DB, laneID int64, orderIDs []int64) (map[int64]LaneWitness, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	ph := make([]string, len(orderIDs))
	args := make([]any, 0, len(orderIDs)+1)
	args = append(args, laneID)
	for i, id := range orderIDs {
		ph[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, id)
	}
	rows, err := db.Query(`SELECT o.id,
		       EXISTS (SELECT 1 FROM reservations r JOIN nodes n ON n.id = r.node_id
		                WHERE r.order_id = o.id AND r.resource_kind = 'slot'
		                  AND r.`+reservations.ActiveStateSQL("")+` AND n.parent_id = $1),
		       (SELECT h.created_at FROM order_history h WHERE h.order_id = o.id ORDER BY h.id DESC LIMIT 1)
		FROM orders o WHERE o.id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("lane witnesses for %d orders: %w", len(orderIDs), err)
	}
	defer rows.Close()
	out := make(map[int64]LaneWitness, len(orderIDs))
	for rows.Next() {
		var id int64
		var w LaneWitness
		var at sql.NullTime
		if err := rows.Scan(&id, &w.HoldsSlot, &at); err != nil {
			return nil, err
		}
		if at.Valid {
			w.LastMoved = at.Time
		}
		out[id] = w
	}
	return out, rows.Err()
}

// LatestHistoryTimes is LatestHistoryTimesForStatus without the status filter:
// order id -> the instant of that order's newest history row, whatever its
// status, for a caller asking whether an order has gone quiet. Same DISTINCT ON
// ordering as the per-status read, so the two agree on which row is latest; an
// order with no history row is absent, and the caller says what that means.
// Every row reads as motion: a status move, the fleet's yes, and a change of
// wait, which opens a row of its own (SetQueueDetailTx, WaitOpens); a wait
// written again unchanged opens none.
func LatestHistoryTimes(db *sql.DB, orderIDs []int64) (map[int64]time.Time, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	ph := make([]string, len(orderIDs))
	args := make([]any, 0, len(orderIDs))
	for i, id := range orderIDs {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args = append(args, id)
	}
	rows, err := db.Query(`SELECT DISTINCT ON (order_id) order_id, created_at
		FROM order_history WHERE order_id IN (`+strings.Join(ph, ",")+`)
		ORDER BY order_id, id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("latest history for %d orders: %w", len(orderIDs), err)
	}
	defer rows.Close()
	out := make(map[int64]time.Time, len(orderIDs))
	for rows.Next() {
		var id int64
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// LatestHistoryForStatus returns the most recent history row an order recorded
// for a status, or nil when it recorded none. The most recent, not the first:
// an order can fault more than once, and "when did this fault start" is the
// last faulted row. Not orders.updated_at, which UpdateOrderVendor rewrites on
// every fleet poll. ORDER BY id DESC, since two rows in one clock tick sort by
// insertion; served by idx_order_history_order.
func LatestHistoryForStatus(db *sql.DB, orderID int64, status protocol.Status) (*History, error) {
	var h History
	var code, actor sql.NullString
	var ref []byte
	err := db.QueryRow(`SELECT id, order_id, status, detail, code, actor, ref, created_at
		FROM order_history WHERE order_id=$1 AND status=$2 ORDER BY id DESC LIMIT 1`,
		orderID, string(status)).
		Scan(&h.ID, &h.OrderID, &h.Status, &h.Detail, &code, &actor, &ref, &h.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		// Never recorded that status. Not an error — the caller asking "when
		// did this fault start" for an order that never faulted gets nil and
		// decides what that means.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("order %d latest %s history: %w", orderID, status, err)
	}
	h.Code, h.Actor = code.String, actor.String
	// Same tolerance as ListHistory: a malformed ref is left nil rather than
	// failing the read.
	if len(ref) > 0 {
		var r protocol.TermRef
		if err := json.Unmarshal(ref, &r); err == nil {
			h.Ref = &r
		}
	}
	return &h, nil
}

// EverReachedStatus reports whether the order ever recorded the given status.
//
// Asked of order_history rather than of the order's current status, because
// the question is about the PAST: an order that is now `cancelled` may or may
// not have had a robot moving for it, and only the history distinguishes those
// two. Uses idx_order_history_order.
func EverReachedStatus(db *sql.DB, orderID int64, status string) (bool, error) {
	var found bool
	err := db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM order_history WHERE order_id=$1 AND status=$2)`,
		orderID, status).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("order %d ever %s: %w", orderID, status, err)
	}
	return found, nil
}

// UpdatePriority rewrites the priority field.
func UpdatePriority(db *sql.DB, id int64, priority int) error {
	_, err := db.Exec(`UPDATE orders SET priority=$1, updated_at=$3 WHERE id=$2`,
		priority, id, clock.Now().UTC())
	return err
}

// ListByStation returns up to `limit` orders the given requester asked for: a
// station's uid, or a Core actor (the test page lists core-test's and
// core-direct's this way).
func ListByStation(db *sql.DB, stationID string, limit int) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE %s=$1 ORDER BY id DESC LIMIT $2`,
		SelectCols, RequesterColumn(stationID)), stationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// CountActiveByDeliveryNodeExcluding counts the non-terminal orders targeting
// a delivery node, `queued` included, with the asking order left out, so an
// order resolving its own drop does not count itself as traffic to the node it
// is choosing. An excludeID of 0 leaves nothing out.
// PIN: TestCountByDeliveryNode
// PIN: TestKanbanAskReads_AnswerAsTheSingleReads (an asker left out, against the memo read)
func CountActiveByDeliveryNodeExcluding(db *sql.DB, nodeName string, excludeID int64) (int, error) {
	var count int
	err := db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders WHERE delivery_node=$1 AND id != $2 AND status NOT IN (%s)`,
		protocol.TerminalStatusSQLList()), nodeName, excludeID).Scan(&count)
	return count, err
}

// ListStalledChapters returns compound parents in `reshuffling` or `staged`
// that still have a non-terminal child and whose whole family has gone quiet:
// nothing in the parent or any of its children written since `since`. It is
// the stalled-chapter floor's population (dispatch/chapter_floor.go), the half
// AdvanceStuckReshuffleParents (every child terminal) does not reach. Quiet is
// asked of the whole family because a parent's own updated_at does not move
// while its legs run.
// PIN: TestStagedParent_StaleChapter_WatchdogSeesIt
func ListStalledChapters(db *sql.DB, since time.Time, limit int) ([]int64, error) {
	rows, err := db.Query(fmt.Sprintf(`
		SELECT p.id
		FROM orders p
		WHERE p.status IN ('reshuffling', 'staged')
		  AND p.updated_at < $1
		  AND EXISTS (
			SELECT 1 FROM orders c
			WHERE c.parent_order_id = p.id AND c.status NOT IN (%s)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM orders c
			WHERE c.parent_order_id = p.id AND c.updated_at >= $1
		  )
		ORDER BY p.id
		LIMIT $2`, protocol.TerminalStatusSQLList()), since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListReleasedOpenVendorOrderIDs returns the vendor ids of orders the station
// released past a wait that are still open: in_transit with wait_index > 0.
// Boot re-arms them (fleet.ReleasedOrderRearmer).
func ListReleasedOpenVendorOrderIDs(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT vendor_order_id FROM orders WHERE vendor_order_id != '' AND status = $1 AND wait_index > 0`,
		string(protocol.StatusInTransit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListEndedWithLiveVendorState returns orders Core has ENDED (cancelled or
// failed) whose last-seen fleet state is still a live one, last touched between
// since and settled — the candidates for "shingo ended it, the fleet may still be
// running it" (engine.chaseUnterminatedOrders). A fleet that took the terminate
// reports STOPPED within a poll and the row drops out; a grace-expired order
// stays FAILED because the poller untracked it, which is why the caller asks the
// fleet rather than trusting this column. Bounded by limit.
func ListEndedWithLiveVendorState(db *sql.DB, since, settled time.Time, limit int) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE status IN ($1, $2) AND vendor_order_id <> ''
		  AND vendor_state NOT IN ('', 'FINISHED', 'STOPPED')
		  AND updated_at BETWEEN $3 AND $4
		ORDER BY id LIMIT $5`, SelectCols),
		string(protocol.StatusCancelled), string(protocol.StatusFailed), since.UTC(), settled.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListTrackedVendorOrderIDs returns the vendor order ids of the orders the
// fleet still holds (protocol.VendorTrackedStatusSQLList, faulted included).
// It re-registers them with the poller after a restart, so an order missing
// here is one nothing polls, and a faulted order's grace period, which runs
// only while the poller watches it, would never expire.
// PIN: TestListTrackedVendorOrderIDs
func ListTrackedVendorOrderIDs(db *sql.DB) ([]string, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT vendor_order_id FROM orders WHERE vendor_order_id != '' AND status IN (%s)`, protocol.VendorTrackedStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListOpenPlannedOrderIDs returns the ids of the orders the fleet still holds
// (protocol.VendorTrackedStatusSQLList) that carry a stored plan: the ones that
// can owe a segment after a wait. Boot settles each against the fleet
// (dispatch.Dispatcher.SettleAtBoot), released or not.
func ListOpenPlannedOrderIDs(db *sql.DB) ([]int64, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT id FROM orders WHERE vendor_order_id != '' AND steps_json != ''
		AND status IN (%s) ORDER BY id`, protocol.VendorTrackedStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListActiveBySourceRef returns orders at rest before the fleet (PreDispatchSQL:
// pending or queued, no ask open) that lift from one of the names (SourceNodeSQL)
// or asked for it as their source: a waiting order picks again from the source it
// asked for if it loses its bin. An order Core is asking the fleet for is out of
// it, as one the fleet has is. Used by reparent/delete guards to detect orders
// that would break.
// PIN: TestWaitingPick_ItKeepsTheSourceItAskedFor (engine)
func ListActiveBySourceRef(db *sql.DB, names []string) ([]*Order, error) {
	if len(names) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, n := range names {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = n
	}
	q := fmt.Sprintf(`SELECT %s FROM orders WHERE (source_node IN (%[2]s) OR %[3]s IN (%[2]s)) AND %[4]s ORDER BY created_at ASC`,
		SelectCols, strings.Join(placeholders, ","), SourceNodeSQL("orders"), PreDispatchSQL(""))
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListAcquiring returns every top-level order Core may ask the fleet for now
// (AcquiringSQL: pending or queued, no ask open), the fulfillment scanner's
// population, in the plant's ranked order: its ORDER BY is DemandRankOrderBySQL,
// the ranking's SQL twin, and an unset priority (0) falls to oldest first. A
// compound child is not in it: a dig leg rests `pending` until the compound
// machinery dispatches it. An order Core is asking the fleet for is not either:
// the pass that asked owns it until the fleet answers.
// PIN: TestDemandRank_TheScanOrderIsTheComparator
func ListAcquiring(db *sql.DB) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE %s AND parent_order_id IS NULL ORDER BY %s`,
		SelectCols, AcquiringSQL(""), DemandRankOrderBySQL()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// UpdatePayloadCode sets the payload_code on an order.
func UpdatePayloadCode(db *sql.DB, orderID int64, payloadCode string) error {
	_, err := db.Exec(`UPDATE orders SET payload_code = $1, updated_at = $3 WHERE id = $2`, payloadCode, orderID, clock.Now().UTC())
	return err
}

// InFlightForDropoffSQL renders "this order is bringing a bin somewhere": the
// order holds a claimed bin, whatever its status, or it is a compound leg not
// yet sent that carries a cart row (a dig leg's parent holds the lane, and the
// leg takes its claim at its handover, store.ClaimCompoundLegBinTx). A
// reservation is a plan and does not count: two orders parked on paper for one
// node are kept apart by the gate re-running before every dispatch, not by
// this. Where it takes the bin is takingSpotSQL's, its one reader.
// PIN: TestInFlightForDropoff_CountsHoldersNotStatuses
// PIN: TestDropoffGate_TwoShoppersForOneExclusiveDropoffOneGoes
// PIN: TestFleetRecovery_TwoDemotedOrdersToOneLineOnlyOneGoes
// PIN: TestCensus_DropoffCapacityGateSites
func InFlightForDropoffSQL() string {
	return `(EXISTS (SELECT 1 FROM bins b WHERE b.claimed_by = orders.id)
	         OR (orders.parent_order_id IS NOT NULL
	             AND EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id)
	             AND ` + AwaitingFleetSQL("orders") + `))`
}

// takingSpotSQL is the FROM and WHERE of "the orders that take these nodes", $1
// the nodes' names (text[]): the dropoff-capacity gate's population, a row per
// order and node (at.node). The order has a bin (InFlightForDropoffSQL) and sets
// one down there, or its robot will stand there with one until the station
// releases it (at.holds, for one that only stands). It is the SQL twin of
// domain.SpotUse, which has what each of the two reads. The delivery node counts
// as long as the order holds a bin. A plan is read once however many nodes are
// asked, and only a holder's; delivery_node or status is what the indexes serve.
// PIN: TestTakingSpot_TheSQLAndTheGoAgree
// PIN: TestASwapStagingAtTheSpotAndARefillOfIt_OnlyOneIsSent (engine)
func takingSpotSQL() string {
	live := `orders.status IN (` + protocol.NonTerminalStatusSQLList() + `)`
	return `
		  FROM orders CROSS JOIN LATERAL (
		       SELECT spot.node, bool_and(spot.holds) FROM (
		              SELECT orders.delivery_node AS node, false AS holds
		               UNION ALL
		              SELECT plan.node, plan.action = '` + protocol.ActionWait + `' FROM (
		                     SELECT rest.step->>'node' AS node, rest.step->>'action' AS action, rest.pos,
		                            COALESCE(rest.step->>'wait_kind', '') IN ('', '` + protocol.WaitKindStation + `') AS stations,
		                            COUNT(*) FILTER (WHERE rest.step->>'action' = '` + protocol.ActionWait + `') OVER ahead AS waits,
		                            MAX(rest.pos) FILTER (WHERE rest.step->>'action' = '` + protocol.ActionPickup + `') OVER ahead AS lifted,
		                            MAX(rest.pos) FILTER (WHERE rest.step->>'action' = '` + protocol.ActionDropoff + `') OVER ahead AS set_down
		                       FROM jsonb_array_elements(
		                            CASE WHEN left(COALESCE(orders.steps_json, ''), 1) = '[' THEN orders.steps_json::jsonb ELSE '[]'::jsonb END
		                            ) WITH ORDINALITY AS rest(step, pos)
		                     WINDOW ahead AS (ORDER BY rest.pos ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
		                     ) plan
		               WHERE ` + live + ` AND (
		                     (plan.action = '` + protocol.ActionDropoff + `' AND plan.pos > orders.steps_done)
		                  OR (plan.action = '` + protocol.ActionWait + `' AND plan.stations AND plan.waits >= orders.wait_index
		                      AND plan.lifted > COALESCE(plan.set_down, 0)))
		              ) spot GROUP BY spot.node
		       ) AS at(node, holds)
		  LEFT JOIN orders parent ON parent.id = orders.parent_order_id
		 WHERE (orders.delivery_node = ANY($1::text[]) OR ` + live + `)
		   AND ` + InFlightForDropoffSQL() + `
		   AND at.node = ANY($1::text[])`
}

// settingDownSQL is takingSpotSQL's narrower question, "the orders that will set
// a bin down on these nodes": without the robots that only stand there. Who waits
// for a bin to land asks this one, since a robot's own bin never does.
// PIN: TestListInFlightByDeliveryNodes_IsTheGatesSet
func settingDownSQL() string {
	return takingSpotSQL() + ` AND NOT at.holds`
}

// CountInFlightByDeliveryNode counts the orders that take a node (takingSpotSQL).
func CountInFlightByDeliveryNode(db *sql.DB, deliveryNode string) (int, error) {
	return CountInFlightByDeliveryNodeExcluding(db, deliveryNode, 0)
}

// CountInFlightByDeliveryNodeExcluding is the same count but excludes
// a specific order ID. Used by capacity gates that check from inside the
// order's own dispatch path — without exclusion an order re-checking after it
// has claimed would count itself. Pass excludeID=0 to count all orders (no
// exclusion).
func CountInFlightByDeliveryNodeExcluding(db *sql.DB, deliveryNode string, excludeID int64) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*)`+takingSpotSQL()+` AND orders.id != $2`,
		[]string{deliveryNode}, excludeID).Scan(&count)
	return count, err
}

// DropoffInbound is one order counted as on its way to a node
// (settingDownSQL): the node as it was asked, the order's id, the UUID of the
// order its station made, and its delivery node as it names it, a later one
// when it sets a bin down at Node on its way there; Holds, that it sets none down
// at Node and its robot stands there with one. EdgeUUID is the station's
// order, not the claim's holder: the order a notice about it names
// (helpers.SpeaksAsUUIDSQL, domain.Order.SpeaksAsParent), a dig leg's
// parent's, since a leg's UUID is one Core minted (dispatch legNeed) and no
// Edge has a row for it; every other order's own, a home clear's leg included.
// PIN: TestListInFlightByDeliveryNodes_ADigLegIsNamedByItsStationsOrder
type DropoffInbound struct {
	Node         string
	OrderID      int64
	EdgeUUID     string
	DeliveryNode string
	Holds        bool
}

// ListInFlightByDeliveryNodes lists the orders that will set a bin down on any of
// many nodes, in one statement (settingDownSQL), in order id order. An order that
// sets a bin down on two of them has a row for each. It is what
// CountInFlightByDeliveryNodeExcluding counts, less the robots that only stand
// there.
// PIN: TestListInFlightByDeliveryNodes_IsTheGatesSet
func ListInFlightByDeliveryNodes(db helpers.RowsQuerier, deliveryNodes []string) ([]DropoffInbound, error) {
	return listInbound(db, settingDownSQL(), deliveryNodes)
}

// listInbound is population's orders (takingSpotSQL, settingDownSQL) at nodes.
func listInbound(db helpers.RowsQuerier, population string, nodes []string) ([]DropoffInbound, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	rows, err := db.Query(`SELECT at.node, orders.id, `+helpers.SpeaksAsUUIDSQL("orders", "parent")+`,
		       orders.delivery_node, at.holds`+population+`
		 ORDER BY orders.id, at.node`, nodes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DropoffInbound
	for rows.Next() {
		var in DropoffInbound
		if err := rows.Scan(&in.Node, &in.OrderID, &in.EdgeUUID, &in.DeliveryNode, &in.Holds); err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// ListSettingDownAt is ListInFlightByDeliveryNodes for one node: whether a bin is
// about to land there (dispatch's binComing).
// PIN: TestHold_AnotherOrdersFetchThatNamesTheSpotGoesToTheMarket (engine)
func ListSettingDownAt(db helpers.RowsQuerier, node string) ([]DropoffInbound, error) {
	return ListInFlightByDeliveryNodes(db, []string{node})
}

// ListTakingSpot is the orders CountInFlightByDeliveryNode counts, as rows: the
// ones a person's doors name when they refuse the node (service.BinService's
// refuseOccupied).
// PIN: TestRefuseOccupied_AnOrderStillToSetABinDownThereIsRefusedAtEveryDoor (service)
func ListTakingSpot(db helpers.RowsQuerier, node string) ([]DropoffInbound, error) {
	return listInbound(db, takingSpotSQL(), []string{node})
}

// CountLiveByOrigin returns a demand episode's own live order count, a bare
// total, zero when nothing is outstanding. It counts `queued`, unlike the
// in-flight counts above: they answer "is something on its way here", and this
// answers "what has this demand already asked for", which includes an order
// that asked and could not yet source. Which windows are free is the window
// choice's question (plan.LoaderWindows): a window can be spoken for by an order
// this episode never heard of. It reads idx_orders_origin_id.
// PIN: TestCountLiveByOrigin
func CountLiveByOrigin(db *sql.DB, originID string) (int, error) {
	var count int
	err := db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders WHERE origin_id = $1 AND status NOT IN (%s)`, protocol.TerminalStatusSQLList()), originID).Scan(&count)
	return count, err
}

// CountLiveRootsByOrigin is CountLiveByOrigin restricted to root orders, the
// asks a demand episode made and not the legs they grew: a dig's legs inherit
// their parent's origin (dispatch writeCompoundChildren), so one ask that trips
// a reshuffle would read as several, and a keeper subtracting what it has asked
// for from its gap would stop refilling a group that is still short. `queued`
// counts, as in CountLiveByOrigin.
// PIN: TestCountLiveRootsByOrigin_DigChildDoesNotCount
func CountLiveRootsByOrigin(db *sql.DB, originID string) (int, error) {
	if originID == "" {
		// origin_id is a UUID column; comparing it to "" is a type error rather
		// than an empty result. Same guard KanbanEpisodeForOrigin carries.
		return 0, nil
	}
	var count int
	err := db.QueryRow(fmt.Sprintf(
		`SELECT COUNT(*) FROM orders
		  WHERE origin_id = $1 AND parent_order_id IS NULL AND status NOT IN (%s)`,
		protocol.TerminalStatusSQLList()), originID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count live roots by origin %s: %w", originID, err)
	}
	return count, nil
}

// CountTypedInboundToGroup counts the carriers of one type already on their way
// into a group that the keeper did not ask for (an unloader's empty pushed back,
// a changeover's evac, a person's move): ListTypedInboundToGroup's rows,
// counted by LevelComing. What counts as coming is docs/terminology.md,
// "Coming"; the statement is typedInboundSQL. Its status term is the positive
// IN (NonTerminalStatusSQLList), measured far cheaper than NOT IN over the
// whole orders table; a row in an off-spec status reads as not coming, and an
// under-count only makes the keeper over-ask, the safe direction.
// PIN: TestCountTypedInboundToGroup_FourShapes
// PIN: TestUnloaderEmptyOut_NamedBinCountsAsComingBeforeItIsSourced
func CountTypedInboundToGroup(db *sql.DB, groupNodeID int64, groupNodeName, binTypeCode string) (int, error) {
	inbound, err := ListTypedInboundToGroup(db, groupNodeID, groupNodeName, binTypeCode)
	return LevelComing(inbound), err
}

// InboundCarrier is one carrier on its way into a group: the carrier the order
// carries (a row of its order's, else the cart its asker named)
// and the totes on it, nil when unknown.
type InboundCarrier struct {
	BinID       int64
	TotesOnCart *int
	// State is the cart's carrier state (helpers.CarrierStateSQL, in the same
	// statement): the keeper's coming counts every one but tops & bottoms
	// (LevelComing), a group's tops & bottoms row counts those that are.
	State protocol.CarrierState
}

// LevelComing is the keeper's coming: the inbound carriers that are stock of
// the level, every one but a known tops & bottoms. An unknown count is
// unverified, not tops & bottoms, and is coming: excluding it would leave the
// keeper short of a cart already on its way, and it would ask again every tick.
func LevelComing(inbound []InboundCarrier) int {
	n := 0
	for _, c := range inbound {
		if c.State != protocol.CarrierTopsAndBottoms {
			n++
		}
	}
	return n
}

// ListTypedInboundToGroup is the inbound set CountTypedInboundToGroup counts,
// as rows: each carrier once, in bin id order, read by typedInboundSQL.
func ListTypedInboundToGroup(db *sql.DB, groupNodeID int64, groupNodeName, binTypeCode string) ([]InboundCarrier, error) {
	if binTypeCode == "" || groupNodeName == "" {
		return nil, nil
	}
	rows, err := db.Query(nodetree.DescendantsOf(1)+typedInboundSQL(typedInboundScope{
		rows:  `bt.code = $2 AND (` + typedInboundDropSQL + ` = $3 OR dn.id IN (SELECT id FROM descendants))`,
		named: `bt.code = $2 AND (o.delivery_node = $3 OR dn.id IN (SELECT id FROM descendants))`,
		kind:  "$4",
	})+`
		ORDER BY bin_id`,
		groupNodeID, binTypeCode, groupNodeName, protocol.EpisodeKindKanban)
	if err != nil {
		return nil, fmt.Errorf("list typed inbound to group %s (%s): %w", groupNodeName, binTypeCode, err)
	}
	defer rows.Close()
	var out []InboundCarrier
	for rows.Next() {
		var c InboundCarrier
		if err := rows.Scan(&c.BinID, &c.TotesOnCart, &c.State); err != nil {
			return nil, fmt.Errorf("scan inbound carrier: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// typedInboundScope is what one read of the inbound set narrows it by: what it
// selects ahead of the carrier (cols inside, outer around them), what it joins, and
// the predicate on each arm over its delivery node dn and carrier type bt. rows is
// the arm over an order's cart rows, whose delivery node is the row's drop step
// (typedInboundDropSQL); named is the arm over a cart an order names and holds no
// row for, delivered to the order's delivery node. kind is the expression carrying
// the kanban kind.
type typedInboundScope struct {
	cols, outer, joins string
	rows, named        string
	kind               string
}

// typedInboundDropSQL is where a cart row sets its cart down: its drop step in the
// order's plan.
var typedInboundDropSQL = helpers.StepNodeSQL("o", "ob.drop_step")

// typedInboundSQL is the inbound statement's one spelling, its two arms over
// the scope; what it counts is docs/terminology.md, "Coming". A level is of
// empties: the blank-payload test is one of the fragments a kanban of fulls
// would widen.
func typedInboundSQL(s typedInboundScope) string {
	status, state := protocol.NonTerminalStatusSQLList(), helpers.CarrierStateSQL("b", "bt")
	notAsked := `NOT EXISTS (
		           SELECT 1 FROM demand_origins d
		            WHERE d.origin_id = o.origin_id AND d.kind = ` + s.kind + ` AND ` + helpers.DemandOpenSQL("d") + `)`
	return `
		SELECT DISTINCT ` + s.outer + `bin_id, totes_on_cart, state FROM (
		    SELECT ` + s.cols + `ob.bin_id AS bin_id, b.totes_on_cart, ` + state + ` AS state
		      FROM order_bins ob
		      JOIN orders o ON o.id = ob.order_id
		      JOIN bins b  ON b.id = ob.bin_id
		      JOIN bin_types bt ON bt.id = b.bin_type_id
		      LEFT JOIN nodes dn ON dn.name = ` + typedInboundDropSQL + `
		      ` + s.joins + `
		     WHERE o.status IN (` + status + `)
		       AND COALESCE(b.payload_code, '') = ''
		       AND ` + s.rows + `
		       AND ` + notAsked + `
		    UNION ALL
		    SELECT ` + s.cols + `b.id AS bin_id, b.totes_on_cart, ` + state + ` AS state
		      FROM orders o
		      JOIN bins b  ON b.id = o.named_bin_id
		      JOIN bin_types bt ON bt.id = b.bin_type_id
		      LEFT JOIN nodes dn ON dn.name = o.delivery_node
		      ` + s.joins + `
		     WHERE o.status IN (` + status + `)
		       AND NOT EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id)
		       AND COALESCE(b.payload_code, '') = ''
		       AND ` + s.named + `
		       AND ` + notAsked + `
		) AS inbound`
}

// KanbanComingOfTypeSQL is the comings of one carrier type as a fragment a
// door's one read composes: per group of the walk the caller's statement names
// (kanban_tree(kanban, id), whose first row per group is the group itself), the
// stock coming and the carts at 0 coming. typeExpr, selfExpr and kindExpr carry
// the type's id, the asking order's id (0 for one with no row yet) and the
// kanban kind. The asker and the pushes behind it do not count: a parked push
// is coming from its birth, so it would read itself, and two parked pushes
// would each read the other and neither be admitted. A push reads the coming
// carts born before it, and any already bound for a child of the group.
// PIN: TestKanbanDoor_TwoParkedPushesDoNotWaitOnEachOther
func KanbanComingOfTypeSQL(typeExpr, selfExpr, kindExpr string) string {
	behind := "bt.id = " + typeExpr + " AND o.id <> " + selfExpr +
		" AND NOT (" + selfExpr + " <> 0 AND o.id > " + selfExpr + " AND dn.id = kt.kanban)"
	return `SELECT kanban,
			COUNT(*) FILTER (WHERE state <> '` + string(protocol.CarrierTopsAndBottoms) + `') AS stock,
			COUNT(*) FILTER (WHERE state = '` + string(protocol.CarrierTopsAndBottoms) + `') AS at_zero
		  FROM (` + typedInboundSQL(typedInboundScope{
		cols:  "kt.kanban AS kanban, ",
		outer: "kanban, ",
		joins: "JOIN kanban_tree kt ON kt.id = dn.id",
		rows:  behind,
		named: behind,
		kind:  kindExpr,
	}) + `) AS coming
		 GROUP BY kanban`
}

// CountLiveCarrierRequestsByDeliveryNode counts the live orders delivering to
// a window whose source_intent is this ask's ('empty' for a loader's empties;
// blank for a full, which is also a complex order's), `queued` included and
// from any origin: a demand that has asked for a carrier does not ask again,
// and a return that asked for none (a move; a swap's evac against an empty's
// ask) does not hold the window. A moving return is the dropoff gate's
// in-flight arm. A Core ask holds its window's slot row from its issue
// (plan.LoaderWindows asks it first), so this count serves the orders that
// name a window and hold no row: an Edge order before its acquire, and the
// complex family.
// PIN: TestLoaderWindows_AClaimDrivenDeliveryIsSeenByItsArm
func CountLiveCarrierRequestsByDeliveryNode(db *sql.DB, deliveryNode, intent string) (int, error) {
	var count int
	err := db.QueryRow(fmt.Sprintf(
		`SELECT COUNT(*) FROM orders WHERE delivery_node = $1 AND source_intent = $2 AND status NOT IN (%s)`,
		protocol.TerminalStatusSQLList()), deliveryNode, intent).Scan(&count)
	return count, err
}

// PartAtLoader is what a no-episode ask (a release's full-in) has to subtract
// and to stop for, about one part at one loader.
type PartAtLoader struct {
	// Live is the live orders of the ask's intent carrying the part to any of
	// the loader's windows.
	Live int
	// Standing is the target windows with a bin of the part standing on them.
	Standing map[string]bool
}

// ReadPartAtLoader reads a part's live orders across a loader's windows and the
// target windows a bin of the part stands on, in ONE statement. An ask with no
// episode has no outstanding-order count of its own, so this is its
// subtraction: a release's full-in subtracts what is already coming for the
// part to any window of the unloader, and stops for a full of the part already
// standing on a target window (dispatch's subtracted reads both).
// Windows and targets are node names; empty lists read nothing.
func ReadPartAtLoader(db helpers.RowsQuerier, windows, targets []string, payloadCode, intent string) (PartAtLoader, error) {
	out := PartAtLoader{Standing: map[string]bool{}}
	if len(windows) == 0 && len(targets) == 0 {
		return out, nil
	}
	args := []any{payloadCode, intent}
	in := func(names []string) string {
		if len(names) == 0 {
			return "NULL"
		}
		ph := make([]string, len(names))
		for i, n := range names {
			args = append(args, n)
			ph[i] = fmt.Sprintf("$%d", len(args))
		}
		return strings.Join(ph, ",")
	}
	q := fmt.Sprintf(`SELECT 'live', delivery_node FROM orders
		 WHERE delivery_node IN (%s) AND payload_code = $1 AND source_intent = $2 AND status NOT IN (%s)
		UNION ALL
		SELECT 'standing', n.name FROM bins b JOIN nodes n ON n.id = b.node_id
		 WHERE n.name IN (%s) AND b.payload_code = $1 AND b.status != 'retired'`,
		in(windows), protocol.TerminalStatusSQLList(), in(targets))
	rows, err := db.Query(q, args...)
	if err != nil {
		return out, fmt.Errorf("read part %s at loader windows: %w", payloadCode, err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, node string
		if err := rows.Scan(&kind, &node); err != nil {
			return out, fmt.Errorf("scan part %s at loader windows: %w", payloadCode, err)
		}
		if kind == "live" {
			out.Live++
		} else {
			out.Standing[node] = true
		}
	}
	return out, rows.Err()
}

// ActOrderUUID is the uuid of the nth order made for a person's act (a request
// for carriers), under prefix, so that the act tried again finds what it made.
func ActOrderUUID(prefix, act string, n int) string {
	return fmt.Sprintf("%sact-%s-%d", prefix, act, n)
}

// MadeForAct is the orders made for act so far, of the most it asks for, in the
// order they were made. One statement.
func MadeForAct(db *sql.DB, prefix, act string, most int) ([]*Order, error) {
	uuids := make([]string, most)
	for i := range uuids {
		uuids[i] = ActOrderUUID(prefix, act, i+1)
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE edge_uuid = ANY($1::text[]) ORDER BY id`, SelectCols), uuids)
	if err != nil {
		return nil, fmt.Errorf("read the orders made for act %s: %w", act, err)
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// CarriersOrderedSince is the window of each pull (a retrieve or a
// retrieve_empty; of payloadCode, "" for any) that came to be at windows for
// station after the station saw them as seen: an order it did not know of, live,
// or ended with its bin standing at a window where the station saw another or
// none. The bin's last order is what brought it. One that came and has gone
// again is not found, nor is another station's, which the asker is never told of,
// nor one made for an act (ActOrderUUID): a station's acts run in the order they
// were pressed, so that one too had been asked for before this. One statement.
func CarriersOrderedSince(db *sql.DB, windows []string, pull protocol.OrderType, payloadCode, station string, seen protocol.LoaderSeen) ([]string, error) {
	at, bin := make([]string, 0, len(seen.Bins)), make([]int64, 0, len(seen.Bins))
	for node, id := range seen.Bins {
		at, bin = append(at, node), append(bin, id)
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT delivery_node FROM orders
		 WHERE delivery_node = ANY($1::text[]) AND order_type = $2 AND ($3 = '' OR payload_code = $3)
		   AND CASE WHEN station_unaware THEN projects_to_station_uid ELSE station_uid END = $4
		   AND edge_uuid <> ALL($5::text[]) AND edge_uuid NOT LIKE 'core-__-act-%%'
		   AND (status NOT IN (%s) OR id IN (
		        SELECT (SELECT max(ob.order_id) FROM order_bins ob WHERE ob.bin_id = b.id)
		          FROM unnest($6::text[], $7::bigint[]) AS saw(node, bin)
		          JOIN nodes n ON n.name = saw.node
		          JOIN bins b ON b.node_id = n.id AND b.id <> saw.bin))
		 ORDER BY delivery_node`, protocol.TerminalStatusSQLList()),
		windows, pull, payloadCode, station, append([]string{}, seen.Orders...), at, bin)
	if err != nil {
		return nil, fmt.Errorf("read the carriers ordered since a request was pressed: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var node string
		if err := rows.Scan(&node); err != nil {
			return nil, fmt.Errorf("scan a carrier ordered since a request was pressed: %w", err)
		}
		out = append(out, node)
	}
	return out, rows.Err()
}

// UpdateRobotID rewrites just the robot_id field, on its own transaction. It
// queues no tell: production writes go through store.DB.UpdateOrderRobotID.
func UpdateRobotID(db *sql.DB, id int64, robotID string) error {
	return inTx(db, func(tx *sql.Tx) error {
		_, _, err := UpdateRobotIDTx(tx, id, robotID)
		return err
	})
}

// UpdateRobotIDTx rewrites the robot on the caller's transaction, by
// UpdateVendorTx's rule: it returns the row as written and whether the robot
// changed to a named one, the write the station is told.
func UpdateRobotIDTx(tx *sql.Tx, id int64, robotID string) (Told, bool, error) {
	was, err := lockRobot(tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Told{}, false, nil
	}
	if err != nil {
		return Told{}, false, err
	}
	changed := robotID != "" && robotID != was
	told, err := ScanTold(tx.QueryRow(`UPDATE orders SET robot_id=$1, updated_at=$3,
		version=version+CASE WHEN $4 THEN 1 ELSE 0 END
		WHERE id=$2`+ToldReturning,
		robotID, id, clock.Now().UTC(), changed))
	return told, changed, err
}

// ForgetHeldCart forgets the cart an order was going to take: its rows, in one
// statement. The plain scanner routes on the rows (Order.OnlyBin), so the
// finder picks again from nothing. Its caller is the held-bin path giving up a
// stale hold that has been reaped (fulfillment.dispatchHeldBin). A named order
// keeps its row for the cart it names, since re-finding could fetch only that
// cart: the held-bin path holds it again instead (reholdNamedCart).
func ForgetHeldCart(db *sql.DB, orderID int64) error {
	_, err := db.Exec(`WITH unrowed AS (
		DELETE FROM order_bins ob USING orders o
		 WHERE o.id = $1 AND ob.order_id = o.id AND ob.bin_id IS DISTINCT FROM o.named_bin_id)
		UPDATE orders SET updated_at=$2 WHERE id=$1`, orderID, clock.Now().UTC())
	return err
}

// EndedWithARelaySince lists, oldest first, the cancelled and failed orders
// whose end is at or after since, that are no order's return themselves, and
// that carry a bin with a drop before its last, or one a person had set down for
// them (helpers.LiftsOwnSQL): only such a bin can be set down short. updated_at
// is no clock of the end (a vendor update moves it), but it is never before the
// end, so it narrows the status index's rows and the terminal history row
// decides.
func EndedWithARelaySince(db *sql.DB, since time.Time) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE status IN ($2, $3) AND recovers_order_id IS NULL AND updated_at >= $1
		  AND EXISTS (SELECT 1 FROM order_history h
		               WHERE h.order_id = orders.id AND h.status = orders.status AND h.created_at >= $1)
		  AND EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id AND ob.drop_step IS NOT NULL
		               GROUP BY ob.bin_id HAVING count(*) > 1 OR `+helpers.LiftsOwnSQL("orders", "min(ob.pick_step)")+`)
		ORDER BY id`, SelectCols), since, string(protocol.StatusCancelled), string(protocol.StatusFailed))
	if err != nil {
		return nil, fmt.Errorf("orders ended since %s with a relay: %w", since.Format(time.RFC3339), err)
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ListByBinID returns recent orders involving a specific bin.
// Owned by orders/ because the return type is *Order.
func ListByBinID(db *sql.DB, binID int64, limit int) ([]*Order, error) {
	// A cart's orders are the orders with a row for it (order_bins_by_bin, newest
	// first): live or ended, whichever cart of its order it was.
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders WHERE id IN (
		SELECT DISTINCT ob.order_id FROM order_bins ob WHERE ob.bin_id = $1 ORDER BY ob.order_id DESC LIMIT $2)
		ORDER BY id DESC`, SelectCols), binID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// ActiveByBinID returns the non-terminal orders that carry a bin: a live order
// with a row for it, any cart of the order. BinService consults it to refuse a
// manual retire or move that would orphan a live order. Core clears
// bins.claimed_by on arrival (ApplyArrival), so the order's rows are the
// durable tie a post-delivery guard keys on. No LIMIT: the guard cannot rest on
// a bin's live order being among its newest rows.
// PIN: TestBinService_Retire_RefusesWhenBinBoundToLiveOrder
func ActiveByBinID(db *sql.DB, binID int64) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT %s FROM orders WHERE status NOT IN (%s)
		   AND id IN (SELECT ob.order_id FROM order_bins ob WHERE ob.bin_id = $1) ORDER BY id DESC`,
		SelectCols, protocol.TerminalStatusSQLList()), binID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// VacateWaitCandidates answers "who waits on this bin": the orders a vacate
// hold can stand on. Two shapes, one population (PopVacateHeld):
//
//   - committed (a vendor order), staged or in transit, whose plan carries a
//     held vacate stamp or a stored vacate wait — and, for a stored vacate wait
//     only, dispatched too: a home clear's trade leg is with the fleet before
//     its robot has moved, and its partner's lift may come first. The plan
//     decides whether the order is parked at that wait now
//     (dispatch.coreOwnsWait);
//   - a compound child not yet handed to the fleet whose drop carries a vacate
//     stamp: a home clear's partial move, held before dispatch until the stamp's
//     bin leaves (dispatch/clear_home.go, clearDropHeld).
//
// binID, when not 0, narrows to the rows with a stamp naming that bin — the
// lift's read, which returns no row when nothing waits on the lifted bin. 0
// returns them all (an order's end, the floor). orderID, when not 0, is the
// order whose pickup lifted the bin: its own committed row comes back too when
// its plan carries a stored vacate wait, because a trade leg's own stamp names
// the other bin, not the one it lifts. One statement either way.
func VacateWaitCandidates(db *sql.DB, binID, orderID int64) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE ((vendor_order_id <> '' AND (
		          (status IN ($1, $2) AND (steps_json LIKE '%%"held_at":%%' OR steps_json LIKE '%%"wait_kind":"vacate"%%'))
		       OR (status = $5 AND steps_json LIKE '%%"wait_kind":"vacate"%%')))
		    OR (parent_order_id IS NOT NULL AND %s AND steps_json LIKE '%%"vacate":%%'))
		  AND ($3 = 0
		    OR ($4 <> 0 AND id = $4 AND steps_json LIKE '%%"wait_kind":"vacate"%%')
		    OR CASE WHEN steps_json LIKE '[%%' THEN EXISTS (
		        SELECT 1 FROM jsonb_array_elements(steps_json::jsonb) st
		         WHERE (st->'vacate'->>'bin')::bigint = $3) ELSE false END)
		ORDER BY id`, SelectCols, AwaitingFleetSQL("")),
		string(protocol.StatusStaged), string(protocol.StatusInTransit), binID, orderID,
		string(protocol.StatusDispatched))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// TurnWaitCandidates is the table turn's population (dispatch/table_turn.go):
// every live fleet order, staged or driving, whose plan carries a turn wait
// Core inserted or a station wait whose release Core took before the table was
// turned. Not "orders at a turn node": an order held at a node whose angle has
// since been cleared is still in it, and its re-driver appends it. One
// statement, the floor's and the robot poll's.
func TurnWaitCandidates(db *sql.DB) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE vendor_order_id <> '' AND status IN ($1, $2)
		  AND (steps_json LIKE '%%"wait_kind":"turn"%%' OR steps_json LIKE '%%"turn_held_at":%%')
		ORDER BY id`, SelectCols),
		string(protocol.StatusStaged), string(protocol.StatusInTransit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// HeldWaitCandidates is the population of a release Core holds on a station
// wait by a mark in the plan (dispatch/settle_hold.go's "settle",
// dispatch/redirect_home.go's "redirect", the mark's JSON key): every live fleet
// order, staged or driving, whose plan carries the mark. The mark can sit on a
// wait the row has passed; the re-driver asks only the wait the row is at. One
// statement, the floor's.
func HeldWaitCandidates(db *sql.DB, mark string) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE vendor_order_id <> '' AND status IN ($1, $2)
		  AND steps_json LIKE $3
		ORDER BY id`, SelectCols),
		string(protocol.StatusStaged), string(protocol.StatusInTransit), `%"`+mark+`":%`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// stepsNameNodeSQL is that a step of the order's plan names node $1.
const stepsNameNodeSQL = `CASE WHEN steps_json LIKE '[%' THEN steps_json::jsonb @> jsonb_build_array(jsonb_build_object('node', $1::text))
		               ELSE false END`

// ListLiveNaming is the live orders that name node as where they lift from, go
// to, or work on the way, oldest first; what each still has to do there is the
// reader's to say from its plan and steps_done (dispatch's KeepSpare).
func ListLiveNaming(db *sql.DB, node string) ([]*Order, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM orders
		WHERE status IN (%s) AND (%s = $1 OR delivery_node = $1 OR %s) ORDER BY id`,
		SelectCols, protocol.NonTerminalStatusSQLList(), SourceNodeSQL("orders"), stepsNameNodeSQL), node)
	if err != nil {
		return nil, fmt.Errorf("live orders naming %s: %w", node, err)
	}
	defer rows.Close()
	return ScanOrders(rows)
}

// CarrierComingTo reports whether a live order other than the asker and its
// partner leaves a carrier at node: protocol.OrderPlacesBinAt over the live
// rows whose delivery_node is node or any of whose steps names it, read in one
// statement on idx_orders_status (NonTerminalStatusSQLList) and decided in Go
// by type: a complex order by its steps (a leg that lifts from node and sets
// nothing down there is not coming), any other by its delivery node. A complex
// row whose steps do not decode reads as coming. The partner is excluded in
// either direction, since the supply-to-evac back-link is best-effort and a
// pair should not wait on its own refill. Its readers are dispatch's allocator
// (asking as its order) and freeWindows, which asks as the zero order.
func CarrierComingTo(db *sql.DB, node string, asker *Order) (bool, error) {
	rows, err := db.Query(`SELECT order_type, steps_json, delivery_node FROM orders
		WHERE status IN (`+protocol.NonTerminalStatusSQLList()+`)
		  AND id <> $2
		  AND NOT ($3 <> '' AND edge_uuid = $3)
		  AND NOT ($4 <> '' AND sibling_order_uuid = $4)
		  AND (delivery_node = $1 OR `+stepsNameNodeSQL+`)`,
		node, asker.ID, asker.SiblingOrderUUID, asker.EdgeUUID)
	if err != nil {
		return false, fmt.Errorf("carriers coming to %s: %w", node, err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderType protocol.OrderType
		var stepsJSON, deliveryNode string
		if err := rows.Scan(&orderType, &stepsJSON, &deliveryNode); err != nil {
			return false, fmt.Errorf("carriers coming to %s: %w", node, err)
		}
		var steps []protocol.ComplexOrderStep
		if orderType == protocol.OrderTypeComplex && stepsJSON != "" {
			if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
				return true, nil // undecodable: read as coming, so nothing is fetched on a guess
			}
		}
		if protocol.OrderPlacesBinAt(orderType, steps, deliveryNode, node) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// LiveNamedMoveOff reports whether a live order other than the asker is a
// station's move for one carrier that lifts it from node: a wrong carrier's
// clear or SEND BACK's move, taking the cart away whether or not it has claimed
// it yet. named_bin_id is written for every order issued for one carrier (a
// person's bin move, a drain's, stage 2's, a recovery's), so the station's is
// the one its station knows (station_unaware false): Core's own errands off a
// position hold no pair there. One statement.
// PIN: TestIssueCensus_ADrainMoveOffAnOnDeckDoesNotHoldThePair
func LiveNamedMoveOff(db *sql.DB, node string, askerID int64) (bool, error) {
	var lifting bool
	err := db.QueryRow(fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM orders
		WHERE status IN (%s) AND named_bin_id IS NOT NULL AND NOT station_unaware
		  AND source_node = $1 AND id <> $2)`,
		protocol.NonTerminalStatusSQLList()), node, askerID).Scan(&lifting)
	if err != nil {
		return false, fmt.Errorf("live named move off %s: %w", node, err)
	}
	return lifting, nil
}
