package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	ordermgr "shingoedge/orders"
	"shingoedge/store/orders"
)

// order_projection.go applies an order row Core authored. An order the Edge did
// not create has no row here, so the board cannot show it, the delivery handler
// cannot bind its bin, and nothing explains why a robot is coming; the
// projection gives the Edge the row. The push is not the only way it arrives:
// Core's outbox drops a message for good past its retry limit, so a projection
// that never lands is normal, and the order status reconcile carries the same
// rows back for anything missing and calls straight in here.

// ApplyOrderProjection writes a Core-authored order into the Edge's own orders
// table and reports whether the row was newly created. It is idempotent: the
// same projection may come twice (pushed, then through the reconcile) and the
// second changes nothing (UpsertProjection holds that; this resolves what the
// store cannot). It enqueues nothing back to Core: an Edge that answered a
// projection by telling Core about the order would loop.
// PIN: TestReconcile_HealingIsIdempotent, TestProjection_WritesNothingToTheOutbox
func (e *Engine) ApplyOrderProjection(p protocol.OrderProjection) (created bool, err error) {
	return e.applyOrderProjection(p, false)
}

// applyOrderProjection is ApplyOrderProjection; reconcile says the projection
// came back in the reconcile's Unlisted list rather than pushed (CoreWord.Reconcile).
//
// A VERSIONED PROJECTION OF A ROW THIS EDGE HOLDS writes the order's fields
// here and its status through the one applier (orders.Manager.ApplyCoreWord):
// newer only, with a history row and the event, an ended row kept as it ended,
// and an operator's cancel Core still holds live sent again.
// PIN: TestCoreWord_AVersionedProjectionGoesThroughTheApplier
func (e *Engine) applyOrderProjection(p protocol.OrderProjection, reconcile bool) (created bool, err error) {
	if p.OrderUUID == "" {
		return false, errors.New("order projection with no uuid")
	}

	row := orders.ProjectionRow{
		UUID:          p.OrderUUID,
		OrderType:     p.OrderType,
		Status:        p.Status,
		ProcessNodeID: e.resolveProjectionNode(p),
		RetrieveEmpty: p.RetrieveEmpty,
		Quantity:      p.Quantity,
		SourceNode:    p.SourceNode,
		DeliveryNode:  p.DeliveryNode,
		PayloadCode:   p.PayloadCode,
		PayloadDesc:   p.PayloadDesc,
		QueueReason:   p.QueueReason,
		QueueCode:     p.QueueCode,
		OriginID:      p.OriginID,
		OriginClass:   p.OriginClass,
		Version:       p.Version,
	}
	created, err = orders.UpsertProjection(e.db.DB, row)
	if err != nil {
		return false, fmt.Errorf("apply order projection %s: %w", p.OrderUUID, err)
	}
	if !created && p.Version > 0 {
		if werr := e.orderMgr.ApplyCoreWord(p.OrderUUID, ordermgr.CoreWord{
			Status:      protocol.Status(p.Status),
			Version:     p.Version,
			Detail:      "projected by Core",
			QueueReason: p.QueueReason,
			QueueCode:   p.QueueCode,
			Reconcile:   reconcile,
		}); werr != nil {
			e.debugFn.Log("order projection %s: apply its status: %v", p.OrderUUID, werr)
		}
	}
	e.debugFn.Log("order projection applied: uuid=%s type=%s status=%s delivery=%s created=%v",
		p.OrderUUID, p.OrderType, p.Status, p.DeliveryNode, created)
	// The row is on a station's tiles and nothing above emits (the door walk
	// found it: cmd/shingoedge door_walk_test.go). Named by its node, so only
	// the boards drawing it rebuild.
	e.Events.Emit(Event{Type: EventBoardNudge, Payload: BoardNudgeEvent{
		OrderUUID: p.OrderUUID, ProcessNodeID: row.ProcessNodeID,
	}})
	return created, nil
}

// resolveProjectionNode turns Core's delivery node name into this Edge's own
// process_node id, which the operator board joins on, or nil. It fills the node
// of an order this Edge first hears of from Core, never overriding one: for an
// order the Edge created the row names the node that asked, and
// UpsertProjection keeps it (the delivery node is where the bin goes, not who
// owns the order). The id is Edge-local, so the resolution is here and may
// fail: a manual move to storage, or another station's node, gets nil, as a
// manually created order to the same place does, and the row still lands.
// PIN: TestEcho_KeepsTheEdgesOwnProcessNode, TestProjection_UnresolvableDeliveryNodeStillLandsTheRow
func (e *Engine) resolveProjectionNode(p protocol.OrderProjection) *int64 {
	if p.DeliveryNode == "" {
		return nil
	}
	node, err := e.db.GetProcessNodeByCoreNodeNameForOrder(p.DeliveryNode, p.OrderUUID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			// A real read failure, not a miss. Worth a line: it means the row is
			// about to land unbound for a reason that is not "no such node here".
			e.debugFn.Log("order projection %s: resolving delivery node %q failed: %v",
				p.OrderUUID, p.DeliveryNode, err)
		}
		return nil
	}
	if node == nil {
		return nil
	}
	id := node.ID
	return &id
}
