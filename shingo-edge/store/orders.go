package store

import (
	"time"

	"shingo/protocol"
	"shingoedge/store/orders"
)

// ListOrders returns every order, newest first.
func (db *DB) ListOrders() ([]orders.Order, error) {
	return orders.List(db.DB)
}

// ListOrdersByProcess returns every order for one process, newest first.
func (db *DB) ListOrdersByProcess(processID int64) ([]orders.Order, error) {
	return orders.ListByProcess(db.DB, processID)
}

// ListOrdersPage returns one page of orders, newest first, and the number the
// filter matches in total (status and process filtered in the SQL).
func (db *DB) ListOrdersPage(q orders.PageQuery) ([]orders.Order, int, error) {
	return orders.ListPage(db.DB, q)
}

// ListActiveOrders returns the orders the operator's orders screen shows,
// newest first: live ones whatever their age, confirmed and failed for 7 days
// (orders.ListActive). ListActiveOrdersStrict is the non-terminal set.
func (db *DB) ListActiveOrders() ([]orders.Order, error) {
	return orders.ListActive(db.DB)
}

// ListActiveOrdersStrict returns the non-terminal orders, the predicate
// Core's active list uses, with no recent history (orders.ListActiveStrict).
func (db *DB) ListActiveOrdersStrict() ([]orders.Order, error) {
	return orders.ListActiveStrict(db.DB)
}

// ListActiveOrdersByProcessStrict returns non-terminal orders for one
// process, scoped to the "in flight" set (no recent-history inclusion).
func (db *DB) ListActiveOrdersByProcessStrict(processID int64) ([]orders.Order, error) {
	return orders.ListActiveStrictByProcess(db.DB, processID)
}

// CountActiveOrders returns the count of non-terminal orders.
func (db *DB) CountActiveOrders() int {
	return orders.CountActive(db.DB)
}

// ListActiveOrdersByProcess returns one process's orders under
// ListActiveOrders' window (orders.ListActiveByProcess).
func (db *DB) ListActiveOrdersByProcess(processID int64) ([]orders.Order, error) {
	return orders.ListActiveByProcess(db.DB, processID)
}

// GetOrder returns one order by id.
func (db *DB) GetOrder(id int64) (*orders.Order, error) {
	return orders.Get(db.DB, id)
}

// GetOrderByUUID returns one order by uuid.
func (db *DB) GetOrderByUUID(uuid string) (*orders.Order, error) {
	return orders.GetByUUID(db.DB, uuid)
}

// CreateOrder inserts an order and returns the new row id. originID and
// originClass are the demand attribution of the order this Edge is creating —
// see orders.Create for why the row has to carry it, and why blank is an answer
// rather than an omission.
func (db *DB) CreateOrder(uuid string, orderType protocol.OrderType, processNodeID *int64, retrieveEmpty bool, quantity int64, deliveryNode, stagingNode, sourceNode string, want protocol.Height, autoConfirm bool, payloadCode, originID, originClass string) (int64, error) {
	return orders.Create(db.DB, uuid, orderType, processNodeID, retrieveEmpty, quantity, deliveryNode, stagingNode, sourceNode, want, autoConfirm, payloadCode, originID, originClass)
}

// UpdateOrderProcessNode rebinds an order to a different process_node.
func (db *DB) UpdateOrderProcessNode(id int64, processNodeID *int64) error {
	return orders.UpdateProcessNode(db.DB, id, processNodeID)
}

// AdoptAskedOrder records this Edge's own part of an order Core made for its
// ask; see orders.AdoptAsked.
func (db *DB) AdoptAskedOrder(id int64, processNodeID *int64, stagingNode string, autoConfirm bool) error {
	return orders.AdoptAsked(db.DB, id, processNodeID, stagingNode, autoConfirm)
}

// UpdateOrderStatus changes the order status and bumps updated_at.
func (db *DB) UpdateOrderStatus(id int64, newStatus string) error {
	return orders.UpdateStatus(db.DB, id, newStatus)
}

// UpdateOrderWaybill writes the carrier waybill and ETA fields, and the robot
// when the waybill names one ("" leaves the stored robot).
func (db *DB) UpdateOrderWaybill(id int64, waybillID, robotID, eta string) error {
	return orders.UpdateWaybill(db.DB, id, waybillID, robotID, eta)
}

// UpdateOrderETA sets the ETA on an order.
func (db *DB) UpdateOrderETA(id int64, eta string) error {
	return orders.UpdateETA(db.DB, id, eta)
}

// UpdateOrderFinalCount writes the final count and operator-confirmation
// flag.
func (db *DB) UpdateOrderFinalCount(id int64, finalCount int64, confirmed bool) error {
	return orders.UpdateFinalCount(db.DB, id, finalCount, confirmed)
}

// UpdateOrderDeliveryNode rebinds the delivery node on an order.
func (db *DB) UpdateOrderDeliveryNode(id int64, deliveryNode string) error {
	return orders.UpdateDeliveryNode(db.DB, id, deliveryNode)
}

// UpdateOrderStepsJSON stores an order's steps document
// (orders.UpdateStepsJSON). Tests seed steps with it; no product code calls it.
func (db *DB) UpdateOrderStepsJSON(id int64, stepsJSON string) error {
	return orders.UpdateStepsJSON(db.DB, id, stepsJSON)
}

// UpdateOrderStepsAndFacts stores an order's steps and their release facts.
func (db *DB) UpdateOrderStepsAndFacts(id int64, stepsJSON, factsJSON string) error {
	return orders.UpdateStepsAndFacts(db.DB, id, stepsJSON, factsJSON)
}

// GetOrderStepsJSON returns the raw steps_json document for an order.
func (db *DB) GetOrderStepsJSON(id int64) (string, error) {
	return orders.GetStepsJSON(db.DB, id)
}

// UpdateOrderBinID sets (or, with nil, clears) an order's Core bin id
// (orders.UpdateBinID).
func (db *DB) UpdateOrderBinID(id int64, binID *int64) error {
	return orders.UpdateBinID(db.DB, id, binID)
}

// MarkOrderDeparted stamps, once, the instant a leg stopped being its cell's
// business and reports whether the stamp landed: a replayed BinPickedUp
// returns changed=false and writes nothing (orders.MarkDeparted).
func (db *DB) MarkOrderDeparted(id int64, at time.Time) (bool, error) {
	return orders.MarkDeparted(db.DB, id, at)
}

// MarkOrderLeftCell stamps the instant the robot left the cell's NODES and
// reports whether the stamp landed. It is HALF of a departure: the leg is not
// departed until its own placement at the line position is also recorded. Same
// stamp-once guard as MarkOrderDeparted. See orders.MarkLeftCell.
func (db *DB) MarkOrderLeftCell(id int64, at time.Time) (bool, error) {
	return orders.MarkLeftCell(db.DB, id, at)
}

// SetOrderQueueReason writes (or clears) the blocking reason and its structured
// code on a queued order. Called from the edge handler when Core pushes an
// OrderUpdate (or boot snapshot) with QueueReason + QueueCode.
func (db *DB) SetOrderQueueReason(uuid, reason, code string) error {
	return orders.SetQueueReason(db.DB, uuid, reason, code)
}

// SetOrderFaultClock writes (or clears) the fault window on an order. Called
// from the edge handler when Core pushes an OrderUpdate (or boot snapshot)
// carrying fault_since / fault_deadline / fault_notice_after_s.
func (db *DB) SetOrderFaultClock(uuid string, since, deadline *time.Time, noticeAfterS int, ref string) error {
	return orders.SetFaultClock(db.DB, uuid, since, deadline, noticeAfterS, ref)
}

// SetOrderRobotID writes the robot an order.update names; a no-op when the
// row already holds it.
func (db *DB) SetOrderRobotID(uuid, robotID string) error {
	return orders.SetRobotID(db.DB, uuid, robotID)
}

// LinkOrderSiblings writes a bidirectional sibling_order_id pointer between
// the two orders of a pair (orders.LinkSiblings: a two-robot swap's, or a
// sequential line's A and B), so the supply guard, the release gate and the
// sequential backfill find the pair without the volatile runtime slots.
func (db *DB) LinkOrderSiblings(orderA, orderB int64) error {
	return orders.LinkSiblings(db.DB, orderA, orderB)
}

// ClearOrderSibling unidirectionally nulls the sibling pointer on one
// order. Test-only helper for simulating single-leg flows or silent
// linkage failures.
func (db *DB) ClearOrderSibling(orderID int64) error {
	return orders.ClearSibling(db.DB, orderID)
}

// InsertOrderHistory writes one order_history row.
func (db *DB) InsertOrderHistory(orderID int64, oldStatus, newStatus, detail string) error {
	return orders.InsertHistory(db.DB, orderID, oldStatus, newStatus, detail)
}

// LastDeliveryOfBin is the order of a process node's that last delivered a
// bin, and its history row — see orders.LastDeliveryOfBin.
func (db *DB) LastDeliveryOfBin(processNodeID, binID int64) (orderID, historyID int64, found bool, err error) {
	return orders.LastDeliveryOfBin(db.DB, processNodeID, binID)
}

// OrdersMovedSince is each order of a process node's that moved after a
// history row — see orders.MovedSince.
func (db *DB) OrdersMovedSince(processNodeID, afterID, exceptOrderID int64) ([]orders.NodeMove, error) {
	return orders.MovedSince(db.DB, processNodeID, afterID, exceptOrderID)
}

// LatestOrderHistoryTimesForStatus is the batch "when did each of these orders
// most recently enter this status" read — see orders.LatestHistoryTimesForStatus.
func (db *DB) LatestOrderHistoryTimesForStatus(orderIDs []int64, status string) (map[int64]time.Time, error) {
	return orders.LatestHistoryTimesForStatus(db.DB, orderIDs, status)
}

// LatestOrderHistoryDetailsForStatus returns each order's newest history
// detail into status (orders.LatestHistoryDetailsForStatus).
func (db *DB) LatestOrderHistoryDetailsForStatus(orderIDs []int64, status string) (map[int64]string, error) {
	return orders.LatestHistoryDetailsForStatus(db.DB, orderIDs, status)
}

// ListStagedOrdersByProcessNode returns staged orders linked to a
// specific process_node.
func (db *DB) ListStagedOrdersByProcessNode(processNodeID int64) ([]orders.Order, error) {
	return orders.ListStagedByProcessNode(db.DB, processNodeID)
}

// ListActiveOrdersByProcessNodeAndType returns non-terminal orders for
// a process node filtered by order type.
func (db *DB) ListActiveOrdersByProcessNodeAndType(processNodeID int64, orderType protocol.OrderType) ([]orders.Order, error) {
	return orders.ListActiveByProcessNodeAndType(db.DB, processNodeID, orderType)
}

// ListActiveOrdersByBinAndType returns non-terminal orders of one type that
// carry the bin, wherever they are tracked; see orders.ListActiveByBinAndType.
func (db *DB) ListActiveOrdersByBinAndType(binID int64, orderType protocol.OrderType) ([]orders.Order, error) {
	return orders.ListActiveByBinAndType(db.DB, binID, orderType)
}

// ListActiveOrdersByProcessNode returns non-terminal orders for a
// process node.
func (db *DB) ListActiveOrdersByProcessNode(processNodeID int64) ([]orders.Order, error) {
	return orders.ListActiveByProcessNode(db.DB, processNodeID)
}

// ListDeliveredRetrieveByDeliveryNode returns delivered retrieve orders matching
// retrieveEmpty whose delivery_node is the given Core node, whichever
// process_node row tracks them (orders.ListDeliveredRetrieveByDeliveryNode).
func (db *DB) ListDeliveredRetrieveByDeliveryNode(deliveryNode string, retrieveEmpty bool) ([]orders.Order, error) {
	return orders.ListDeliveredRetrieveByDeliveryNode(db.DB, deliveryNode, retrieveEmpty)
}

// LiveOrderPlacing reports, for each node, whether a live order is placing a
// carrier there, in one statement. See orders.PlacingAt.
func (db *DB) LiveOrderPlacing(nodes ...string) (map[string]orders.Placing, error) {
	return orders.PlacingAt(db.DB, nodes...)
}

// ListActiveOrdersByDeliveryNodeSet returns non-terminal orders whose
// delivery_node is in the given set, in one query, so a count across a
// loader's windows reads one snapshot (orders.ListActiveByDeliveryNodeSet).
func (db *DB) ListActiveOrdersByDeliveryNodeSet(deliveryNodes []string) ([]orders.Order, error) {
	return orders.ListActiveByDeliveryNodeSet(db.DB, deliveryNodes)
}

// ListActiveOrdersByProcessNodeOrSource returns non-terminal orders tracked at
// the process node or sourcing from sourceNodeName, so Engine.outboundMoveInFlight
// sees a move off a shared loader's slot tracked against a sibling process_node
// row (orders.ListActiveByProcessNodeOrSource).
func (db *DB) ListActiveOrdersByProcessNodeOrSource(processNodeID int64, sourceNodeName string) ([]orders.Order, error) {
	return orders.ListActiveByProcessNodeOrSource(db.DB, processNodeID, sourceNodeName)
}

// ListOrderHistory returns the status history for one order, oldest
// first.
func (db *DB) ListOrderHistory(orderID int64) ([]orders.History, error) {
	return orders.ListHistory(db.DB, orderID)
}

// SetOrderWaitPoint records the station wait and wait kind Core staged an order
// at (protocol.OrderStaged).
func (db *DB) SetOrderWaitPoint(uuid string, stationWait *int, waitKind string) error {
	return orders.SetWaitPoint(db.DB, uuid, stationWait, waitKind)
}

// SetOrderReleaseIntent writes (or, with "", clears) an order's release intent.
func (db *DB) SetOrderReleaseIntent(id int64, intent string) error {
	return orders.SetReleaseIntent(db.DB, id, intent)
}

// MarkReleaseIntentUnsettled marks an order's sent release as one Core holds
// while it settles (orders.MarkReleaseIntentUnsettled).
func (db *DB) MarkReleaseIntentUnsettled(id int64, sentAt string) (bool, error) {
	return orders.MarkReleaseIntentUnsettled(db.DB, id, sentAt)
}

// SetOrderReleaseHeld writes the chip's sentence for an order's held release.
func (db *DB) SetOrderReleaseHeld(id int64, sentence string) error {
	return orders.SetReleaseHeld(db.DB, id, sentence)
}

// ListReleaseIntentNodes returns the process nodes holding an unsent release
// intent (orders.ListReleaseIntentNodes).
func (db *DB) ListReleaseIntentNodes() ([]int64, error) { return orders.ListReleaseIntentNodes(db.DB) }

// ListReleaseIntentOrders returns the live orders at a process node that hold
// a release intent (orders.ListReleaseIntentOrders).
func (db *DB) ListReleaseIntentOrders(nodeID int64) ([]int64, error) {
	return orders.ListReleaseIntentOrders(db.DB, nodeID)
}

// SetOrderPendingIntent arms (or, with "", disarms) the order's future action.
// See orders.SetPendingIntent.
func (db *DB) SetOrderPendingIntent(id int64, intent string) error {
	return orders.SetPendingIntent(db.DB, id, intent)
}

// GetOrderPendingIntent reads the order's armed intent ("" = none). See
// orders.GetPendingIntent.
func (db *DB) GetOrderPendingIntent(id int64) (string, error) {
	return orders.GetPendingIntent(db.DB, id)
}

// TakeOrderPendingIntent clears the intent iff it still equals expected and
// reports whether this call took it — the exactly-once gate. See
// orders.TakePendingIntent.
func (db *DB) TakeOrderPendingIntent(id int64, expected string) (bool, error) {
	return orders.TakePendingIntent(db.DB, id, expected)
}

// ApplyCoreWord writes a word of Core's onto the order when its version is
// newer than the last applied (orders.ApplyCoreWord). Reports whether it wrote.
func (db *DB) ApplyCoreWord(id int64, w orders.CoreWordRow) (bool, error) {
	return orders.ApplyCoreWord(db.DB, id, w)
}

// NoteCoreVersion records a newer version read for an order whose status it
// does not move (orders.NoteCoreVersion).
func (db *DB) NoteCoreVersion(id, version int64) error {
	return orders.NoteCoreVersion(db.DB, id, version)
}

// LiveMoveOffNode reports whether a live move already takes a carrier off
// node (orders.LiveMoveOffNode).
func (db *DB) LiveMoveOffNode(node string) (bool, error) {
	return orders.LiveMoveOffNode(db.DB, node)
}

// CancelledAtAWaitWithNothingSince lists the cancels at a station wait whose
// carrier may still be owed a send-back (orders.CancelledAtAWaitWithNothingSince).
func (db *DB) CancelledAtAWaitWithNothingSince() ([]int64, error) {
	return orders.CancelledAtAWaitWithNothingSince(db.DB)
}
