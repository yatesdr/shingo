package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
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

// resolveProjectionNode is this Edge's own process_node id for an order Core
// made, which the operator board joins on, or nil. It fills the node of an order
// this Edge first hears of from Core, never overriding one (UpsertProjection).
// It may fail: a manual move to storage, or another station's node, gets nil,
// and the row still lands. An order Core made for a keep-staged spot is the
// line's that keeps it, whether it brings a bin there or takes one home: the
// line's CANCEL and its chip hang on the row naming it. A move that takes a bin
// out of a loader's window is the window's (windowSentFrom).
// PIN: TestEcho_KeepsTheEdgesOwnProcessNode, TestProjection_UnresolvableDeliveryNodeStillLandsTheRow
// PIN: TestProjection_AKeptSpotsOrderIsItsLines, TestProjection_AMoveOutOfALoaderWindowIsTheWindows
func (e *Engine) resolveProjectionNode(p protocol.OrderProjection) *int64 {
	if id := e.spotLine(p.DeliveryNode); id != nil {
		return id
	}
	if p.DeliveryNode != "" {
		node, err := e.db.GetProcessNodeByCoreNodeNameForOrder(p.DeliveryNode, p.OrderUUID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			// A real read failure, not a miss. Worth a line: it means the row is
			// about to land unbound for a reason that is not "no such node here".
			e.debugFn.Log("order projection %s: resolving delivery node %q failed: %v",
				p.OrderUUID, p.DeliveryNode, err)
		}
		if err == nil && node != nil {
			return &node.ID
		}
	}
	if id := e.spotLine(p.SourceNode); id != nil {
		return id
	}
	return e.windowSentFrom(p)
}

// windowSentFrom is the process node of the loader window a Core-made move
// takes its bin out of, nil for any other order. The window's tile shows the
// move, and its landing asks for the window's next bin (applyManualSwap). A
// window whose loader names no outbound, or itself, as a loader's home, sends
// nothing out: a home clear's empty leg names no node.
func (e *Engine) windowSentFrom(p protocol.OrderProjection) *int64 {
	if p.OrderType != protocol.OrderTypeMove || p.SourceNode == "" {
		return nil
	}
	l, err := e.loaders().LoaderForNode(domain.NodeID(p.SourceNode))
	if err != nil || l == nil || l.OutboundDest() == "" || l.OutboundDest() == p.SourceNode {
		return nil
	}
	node, err := e.db.GetProcessNodeByCoreNodeNameForOrder(p.SourceNode, p.OrderUUID)
	if err != nil || node == nil {
		return nil
	}
	return &node.ID
}

// spotLine is the process node of the line that keeps spot, or kept it last
// and has not had it cleared (leftSpots); nil for a node that is no kept spot.
func (e *Engine) spotLine(spot string) *int64 {
	node, _, err := e.spotKeeper(spot)
	if err != nil {
		e.debugFn.Log("order projection: read who keeps %q: %v", spot, err)
		return nil
	}
	if node != nil {
		return &node.ID
	}
	if was, ok := e.leftSpots.Load(spot); ok {
		id := was.(int64)
		return &id
	}
	return nil
}
