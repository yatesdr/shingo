package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// legLeftNoBinHereByDesign reports whether the delivered leg's own steps say it
// was never going to leave a bin at the process node the order names, the
// ordinary shape of a press-index R1, which sets its two carried bins down
// elsewhere: a nil BinID on such a leg is the plan, not a gap. Every uncertain
// answer is false, so the alarm still fires: an unreadable node, steps that
// cannot load or decode, and an absent or empty step list (a simple order,
// where a missing bin id is the real gap), since `null` and `[]` decode
// cleanly and protocol.PlacesBinAt answers false for them as for an evac leg.
// PIN: TestF1bBackstop_PressIndexR1IsSilent, TestF1bBackstop_NoStepsStillAlarms
func (e *Engine) legLeftNoBinHereByDesign(delivered OrderDeliveredEvent) bool {
	node, err := e.db.GetProcessNode(*delivered.ProcessNodeID)
	if err != nil {
		return false
	}
	stepsJSON, err := e.db.GetOrderStepsJSON(delivered.OrderID)
	if err != nil {
		return false
	}
	steps, err := decodeSteps(stepsJSON)
	if err != nil || len(steps) == 0 {
		// An empty step list is a leg we know nothing about: alarm.
		return false
	}
	if protocol.PlacesBinAt(steps, node.CoreNodeName) {
		return false
	}
	e.debugFn("delivered: order %d leg places no bin at %s (steps say so) — nil bin id is the plan, not a gap; no alarm",
		delivered.OrderID, node.CoreNodeName)
	return true
}

// handleNodeOrderDelivered closes the delivered side of an order and binds
// nothing: the carrier Core placed is bound by its landing (HandleBinLanded),
// in the transaction that moved the bin. It keeps one check,
// checkDeliveredCarrier, for a delivery whose bin came to rest at this Edge's
// seat (deliveredAtNode), with the by-name fallback and the multi-bin backstop
// where the event names no process node or no bin, and for a noticed delivery
// the pullback auto-clear, a declared clear. Whether an order.delivered is
// behind the event is its own fact (OrderDeliveredEvent.FromNotice); a
// version-0 reconcile snapshot (orders.ApplyCoreStatusSnapshot), the origin
// without one, is said and clears nothing.
// PIN: TestDeliveredNotBound_TheCheckCoversEveryOrigin, TestFloorWire_ADeliveredWithNoNoticeOfItsOwn
func (e *Engine) handleNodeOrderDelivered(delivered OrderDeliveredEvent) {
	if delivered.ProcessNodeID == nil || delivered.BinID == nil {
		switch {
		case delivered.ProcessNodeID == nil && delivered.BinID != nil && delivered.DeliveryNode != "":
			// No Edge process node on the order, but a bin and a destination name
			// are present: a Core-admin order with no Edge order row, or an Edge
			// order whose row carries no process_node_id (a manual move order is
			// created against a Core node name). Both resolve by name.
			e.handleFallbackDelivered(delivered)
		case delivered.ProcessNodeID != nil && delivered.BinID == nil:
			// Multi-bin delivery whose envelope carries no per-bin id: Core
			// resolved NO order_bin to this process node — a genuine gap worth
			// naming, unless the leg was never going to leave a bin here (a
			// press-index R1 sets its two carried bins down elsewhere, and Core
			// is right to ship nil). Alarm, bind nothing.
			if e.legLeftNoBinHereByDesign(delivered) {
				return
			}
			e.raiseDeliveredNotBound(delivered, "", "multi-bin delivery carried no bin id — no bin resolved to this node (F1b backstop)")
		default:
			if delivered.FromNotice {
				// The landing is the bind; a delivered with nothing to check
				// against is just a closed order.
				return
			}
			// No order.delivered behind it, and nothing to check against: said,
			// so a delivery that matches no path is not silent.
			// PIN: TestDeliveredNotBound_TheCheckCoversEveryOrigin
			e.raiseDeliveredNotBound(delivered, "",
				"delivery matched no bind path (process_node_id and delivery_node both absent, or bin id missing) — nothing bound")
		}
		return
	}
	order, err := e.db.GetOrder(delivered.OrderID)
	if err != nil {
		return
	}
	node, err := e.db.GetProcessNode(*delivered.ProcessNodeID)
	if err != nil {
		return
	}
	if !e.deliveredAtNode(order, node, delivered) {
		return
	}
	e.checkDeliveredCarrier(node, delivered)
	if !delivered.FromNotice {
		return
	}

	// Auto-clear: if this was a pull-from-market delivery, zero the bin UOP
	// immediately so the operator doesn't need to hit a separate Clear Bin button.
	// The intent is read off the order row, so it fires after an Edge restart
	// too; the take is exactly-once, so a replayed delivery does not clear twice.
	if _, isPullback := e.takeOrderIntent(order.ID, intentPullback); isPullback {
		// The auto-clear is for the carrier this delivery brought (0 from a Core
		// that sent no bin id): Core refuses it if another stands there.
		var deliveredBin int64
		if delivered.BinID != nil {
			deliveredBin = *delivered.BinID
		}
		req := protocol.BinClearRequest{NodeName: node.CoreNodeName, BinID: deliveredBin}
		answered := func(cleared *BinClearResponse, err error) {
			if err != nil {
				log.Printf("market_pullback: auto-clear bin at %s: %v", node.CoreNodeName, e.refused(err))
				return
			}
			log.Printf("market_pullback: auto-cleared bin at %s on delivery", node.CoreNodeName)
			// The stamp and the identity: the auto-clear started this carrier's
			// next life, and it is known-empty now (the Clear button's shape).
			// The claim is the seat's own, from the read the zero is guarded by.
			rt, rerr := e.db.GetProcessNodeRuntime(node.ID)
			if rerr != nil || rt == nil {
				log.Printf("market_pullback: read the seat at %s to record the clear: %v", node.CoreNodeName, rerr)
				return
			}
			if err := e.carrierClearedInPlace(processes.CarrierOf(rt), node.CoreNodeName, rt.ActiveClaimID, cleared.BinID, cleared.DeltaEpoch, byMarketClear); err != nil {
				log.Printf("market_pullback: record the clear at %s: %v", node.CoreNodeName, err)
			}
		}
		// An ask (bin.clear); an answer after the wait is taken the same way
		// when it comes.
		cleared, err := askLateOrRefuse(e, protocol.AskBinClear, req, answered)
		if errors.Is(err, ErrAskPending) {
			log.Printf("market_pullback: auto-clear at %s sent to Core, not answered yet", node.CoreNodeName)
			return
		}
		answered(cleared, err)
	}
}

// deliveredAtNode reports whether the order's carried bin came to rest at
// node, which decides whether the check is about this seat. Its caller passes
// an event with a process node and a bin id: an order whose notice named
// where its bin rests is judged by its BinDestNode; else (an older Core) a
// complex order by its steps' final dropoff, any other by its DeliveryNode.
// A complex order's DeliveryNode is not its bin's rest: the order has many
// dropoffs, and a press-index R1 leg's process node is the line while its
// bin is staged at the paired index node.
// Scar: edge-engine-wiring-delivered-complex-dest
func (e *Engine) deliveredAtNode(order *storeorders.Order, node *processes.Node, delivered OrderDeliveredEvent) bool {
	switch {
	case delivered.BinDestNode != "":
		// Core named where the bin it shipped rests: for a multi-tote order
		// the one bin destined for the consuming node.
		return delivered.BinDestNode == node.CoreNodeName
	case order.OrderType == protocol.OrderTypeComplex:
		stepsJSON, sErr := e.db.GetOrderStepsJSON(order.ID)
		if sErr != nil {
			log.Printf("delivered: order %d — cannot load steps to resolve complex destination: %v", order.ID, sErr)
			return false
		}
		dest := finalDropoffNode(stepsJSON)
		if dest == "" {
			log.Printf("delivered: order %d (complex) has no resolvable final dropoff — steps missing or dropoff-less; node %s not checked", order.ID, node.CoreNodeName)
			return false
		}
		return dest == node.CoreNodeName
	default:
		return order.DeliveryNode == node.CoreNodeName
	}
}

// checkDeliveredCarrier is the delivered's one check: the order delivered its
// carrier to this seat, its landing should have bound it, and the seat holds
// something else (or nothing). It says so once, by name, and asks Core the
// seat repair at once, naming the order (askDeliveredSeat), which binds the
// cart Core has there, as ours when it is that order's cart (repairsDelivery);
// the operator's Record Count on the bin tab binds it too. A delivered with no
// order.delivered behind it is said even where the seat holds the carrier:
// nothing from the wire says it landed, and the pullback auto-clear does not
// run for it. One read, the seat's runtime row, and the ask's outbox row.
func (e *Engine) checkDeliveredCarrier(node *processes.Node, delivered OrderDeliveredEvent) {
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		e.raiseDeliveredNotBound(delivered, node.CoreNodeName, "delivered here, and the seat has no runtime row — the landing bound nothing")
		return
	}
	if rt.ActiveBinID != nil && *rt.ActiveBinID == *delivered.BinID {
		if !delivered.FromNotice {
			e.raiseDeliveredNotBound(delivered, node.CoreNodeName,
				"delivered here with no order.delivered behind it — nothing bound or cleared")
		}
		return
	}
	bound := "nothing"
	if rt.ActiveBinID != nil {
		bound = fmt.Sprintf("bin %d", *rt.ActiveBinID)
	}
	e.raiseDeliveredNotBound(delivered, node.CoreNodeName,
		fmt.Sprintf("delivered here, but the seat holds %s — its landing has not bound it", bound))
	e.askDeliveredSeat(node, rt, *delivered.BinID, delivered.OrderUUID)
}

// handleFallbackDelivered is the delivered of an order with no Edge process
// node (a Core-admin order with no Edge row, or a manual move order created
// against a Core node name): the node is resolved by its Core dot-name, and
// the check runs against it.
func (e *Engine) handleFallbackDelivered(delivered OrderDeliveredEvent) {
	node, err := e.db.GetProcessNodeByCoreNodeNameForOrder(delivered.DeliveryNode, delivered.OrderUUID)
	if err != nil || node == nil {
		// NOT an alarm. Most deliveries that reach here land at a supermarket,
		// staging, or empty-tote node that is not an Edge process node at all.
		e.logFn("delivered fallback: %s is not an Edge process node — nothing to check", delivered.DeliveryNode)
		return
	}
	e.checkDeliveredCarrier(node, delivered)
}

// raiseDeliveredNotBound says a delivery to one of this Edge's seats that its
// landing did not bind, and changes no binding: one greppable log line naming
// the bin (else the order), the node, the reason and the operator's fix
// (Record Count on the bin tab), and an EventDeliveredNotBound, which no
// subscriber reads (the SSE hub drops it; tests capture it). coreNodeName may
// be "" (the multi-bin arm has no resolved node): it is then resolved from
// ProcessNodeID, then DeliveryNode.
//
// TODO: the alarm is the instrument, not the fix: its reasons are separate root
// causes under one label, to be read by reason and fixed at the source.
func (e *Engine) raiseDeliveredNotBound(delivered OrderDeliveredEvent, coreNodeName, reason string) {
	node := coreNodeName
	if node == "" && delivered.ProcessNodeID != nil {
		if n, err := e.db.GetProcessNode(*delivered.ProcessNodeID); err == nil && n != nil {
			node = n.CoreNodeName
		}
	}
	if node == "" {
		node = delivered.DeliveryNode
	}
	if node == "" {
		node = "unknown node"
	}

	// Name the subject: the carrier when we have a bin id, else the order.
	var subject string
	switch {
	case delivered.BinID != nil:
		subject = fmt.Sprintf("bin %d", *delivered.BinID)
	case delivered.OrderUUID != "":
		subject = fmt.Sprintf("order %s", delivered.OrderUUID)
	default:
		subject = fmt.Sprintf("order %d", delivered.OrderID)
	}

	const instruction = "Record Count on the bin tab to bind it"
	log.Printf("delivered but NOT bound: %s at %s — %s. %s", subject, node, reason, instruction)

	e.Events.Emit(Event{Type: EventDeliveredNotBound, Payload: DeliveredNotBoundEvent{
		OrderID:      delivered.OrderID,
		OrderUUID:    delivered.OrderUUID,
		CoreNodeName: node,
		BinID:        delivered.BinID,
		Reason:       reason,
		Instruction:  instruction,
	}})
}

// finalDropoffNode returns the node of the last "dropoff" step in a complex
// order's steps_json, or "" if the steps can't be parsed or hold no dropoff.
// It decodes and defers to finalDropoff, the helper the swap dispatch takes a
// first leg's DeliveryNode from, so the two agree on what a leg's destination
// is.
func finalDropoffNode(stepsJSON string) string {
	if stepsJSON == "" {
		return ""
	}
	var steps []protocol.ComplexOrderStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return ""
	}
	return finalDropoff(steps)
}
