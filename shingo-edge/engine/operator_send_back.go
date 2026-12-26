package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// operator_send_back.go — SEND BACK on a tote press: the route, its CANCEL,
// and a changeover's step. The line is decided pure (domain.SendBackLine); here are
// the reads it is decided from, under the line's lock, and the two orders.
//
// SEND BACK sends the cart standing on the press's outside position to the
// claim's outbound (the unloader's card decides what it goes back as) and
// pulls tops & bottoms of the press's tote to the outside in its place. Both
// orders are created on the OUTSIDE's own process node, auto-confirmed (the
// outside has no tile and nobody receives them) and owed to no demand
// (NoDemand). Neither ever touches the press's runtime slots.

// SendBackResult is the two orders SEND BACK made.
type SendBackResult struct {
	Move *domain.Order `json:"move"`
	Pull *domain.Order `json:"pull"`
}

// sendBackCell is what the route and CANCEL read of one press: its
// claim, the outside's process node and its live orders.
type sendBackCell struct {
	node    *processes.Node
	claim   *processes.NodeClaim
	outside *processes.Node // nil when the outside has no process node row
}

// sendBackCellOf finds a press's outside process node on its process (one
// read). nil outside is no refusal here; the line says absent.
func (e *Engine) sendBackCellOf(node *processes.Node, claim *processes.NodeClaim) (sendBackCell, error) {
	c := sendBackCell{node: node, claim: claim}
	if claim == nil || claim.PairedCoreNode == "" {
		return c, nil
	}
	nodes, err := e.db.ListProcessPositionsByProcess(node.ProcessID)
	if err != nil {
		return c, fmt.Errorf("process nodes of %s: %w", node.Name, err)
	}
	for i := range nodes {
		if nodes[i].CoreNodeName == claim.PairedCoreNode {
			c.outside = &nodes[i]
			break
		}
	}
	return c, nil
}

// sendBackFacts reads the line's facts for a press, as the board reads them
// from its own rows: the claim's style's claims by core node (whether one
// stands on the paired position, domain.PairedClaimed), the press's and the
// outside's live orders and its runtime slots, the bins copy's rows for the
// outside and the press, and whether a changeover is armed on the process.
func (e *Engine) sendBackFacts(c sendBackCell, runtime *processes.RuntimeState) (domain.SendBackFacts, error) {
	f := domain.SendBackFacts{Produce: c.claim.Role == protocol.ClaimRoleProduce, Paired: c.claim.PairedCoreNode,
		Outbound: c.claim.OutboundDestination, OutsideNode: c.outside != nil}
	if c.claim.PairedCoreNode != "" {
		byStyle, err := processes.ClaimsByNodeForStyles(e.db.DB, []int64{c.claim.StyleID})
		if err != nil {
			return f, fmt.Errorf("claims of %s's style: %w", c.node.Name, err)
		}
		f.PairedClaimed = domain.PairedClaimed(c.claim, byStyle[c.claim.StyleID])
	}
	if !f.Produce || !domain.FedShape(f.Paired, f.PairedClaimed) || c.outside == nil {
		return f, nil
	}
	press, err := e.db.ListActiveOrdersByProcessNode(c.node.ID)
	if err != nil {
		return f, fmt.Errorf("orders of %s: %w", c.node.Name, err)
	}
	outside, err := e.db.ListActiveOrdersByProcessNode(c.outside.ID)
	if err != nil {
		return f, fmt.Errorf("orders of %s: %w", c.outside.Name, err)
	}
	var slots []*int64
	if runtime != nil {
		slots = []*int64{runtime.ActiveOrderID, runtime.StagedOrderID}
	}
	f.OrderFacts(press, outside, slots...)
	rows, err := e.pressedRows(c.claim.PairedCoreNode, c.claim.CoreNodeName)
	if err != nil {
		return f, err
	}
	if r, ok := rows[c.claim.PairedCoreNode]; ok {
		f.Outside = &r
	}
	if r, ok := rows[c.claim.CoreNodeName]; ok {
		f.Core = &r
	}
	co, err := e.db.GetActiveProcessChangeover(c.node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return f, fmt.Errorf("changeover of %s: %w", c.node.Name, err)
	}
	f.ChangeoverArmed = err == nil && co != nil
	return f, nil
}

// SendBack is the route's door: the press at nodeID (its core position's
// process node) sends the cart on its outside back and pulls tops & bottoms
// in its place. Under the line's lock it decides the line again from its
// own reads (SendBackLine) and acts only on enabled; then the named-bin move
// of the cart to the outbound (it keeps the drop Core chooses for it), and
// the pull, in that order, both on the outside's process node.
func (e *Engine) SendBack(nodeID int64) (*SendBackResult, error) {
	node, runtime, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return nil, err
	}
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	cellMu := e.cellLockFor(claim)
	cellMu.Lock()
	defer cellMu.Unlock()

	c, err := e.sendBackCellOf(node, claim)
	if err != nil {
		return nil, err
	}
	f, err := e.sendBackFacts(c, runtime)
	if err != nil {
		return nil, err
	}
	line := domain.SendBackLine(f)
	if line.State != domain.SendBackEnabled {
		return nil, e.sendBackRefusal(node, c, f, line)
	}
	if f.Outside == nil || f.Outside.BinID == 0 {
		return nil, fmt.Errorf("%s: the bin on %s is not known to Core", node.Name, f.Paired)
	}
	if err := requireInboundSource(node, claim); err != nil {
		return nil, err // before the move: a cart sent back with nothing to come
	}
	// Both orders are made on the outside's row, whose claim lookup finds no
	// claim (the press's claim is under the press's name), so each names the
	// press it serves itself.
	origin := ordermgr.NoDemand()
	move, err := e.orderMgr.CreateMoveOrderForBinServing(claim.CoreNodeName, &c.outside.ID, f.Paired,
		claim.OutboundDestination, f.Outside.PayloadCode, seenBin(*f.Outside), origin)
	if err != nil {
		return nil, fmt.Errorf("send back %s: %w", f.Paired, err)
	}
	e.buttonSent(claim.CoreNodeName)
	// The pull: an empty of the press's part from its inbound source, wanted
	// at exactly tops & bottoms, auto-confirmed (the outside has no tile and
	// no operator receives it).
	pull, err := e.orderMgr.CreateRetrieveOrder(ordermgr.RetrieveSpec{Process: &c.outside.ID, Delivery: f.Paired,
		Source: claim.InboundSource, Payload: claim.PayloadCode, Quantity: 1, Empty: true,
		Want: protocol.TopsAndBottomsOnly, AutoConfirm: true, Origin: origin, Press: claim.CoreNodeName})
	if err != nil {
		return &SendBackResult{Move: move}, fmt.Errorf("tops & bottoms to %s: %w", f.Paired, err)
	}
	e.logFn("send back: %s sent %s (bin %d) to %s, pull %d for tops & bottoms from %s",
		node.Name, f.Paired, f.Outside.BinID, claim.OutboundDestination, pull.ID, claim.InboundSource)
	return &SendBackResult{Move: move, Pull: pull}, nil
}

// sendBackLeg is one of SEND BACK's live orders at outside, a press's paired
// position (sendBackLegs).
type sendBackLeg struct {
	outside string
	order   domain.Order
}

// sendBackLegs is SEND BACK's orders among live at the fed outside of each
// press of claims that changes takes, on the outside's process node.
func sendBackLegs(claims []processes.NodeClaim, nodes []processes.Node, live []domain.Order,
	changes func(coreNode string) bool) []sendBackLeg {
	claimed := map[string]bool{}
	for i := range claims {
		claimed[claims[i].CoreNodeName] = true
	}
	var out []sendBackLeg
	for i := range claims {
		c := &claims[i]
		if !changes(c.CoreNodeName) || c.Role != protocol.ClaimRoleProduce ||
			!domain.FedShape(c.PairedCoreNode, domain.PairedClaimed(c, claimed)) {
			continue
		}
		outside := findNodeByCoreName(nodes, c.PairedCoreNode)
		if outside == nil {
			continue
		}
		var rows []domain.Order
		for _, o := range live {
			if o.ProcessNodeID != nil && *o.ProcessNodeID == outside.ID {
				rows = append(rows, o)
			}
		}
		for _, o := range domain.SendBackOrders(rows, c.PairedCoreNode) {
			out = append(out, sendBackLeg{c.PairedCoreNode, o})
		}
	}
	return out
}

// refuseMovingSendBack is START's SEND BACK refusal: one of SEND BACK's orders
// in a Block status at a press the changeover changes (changingNodeSet; an
// Unchanged press's is not read) refuses it, a faulted one naming the fault
// (maintenance's, not this screen's). The unmoved ones refuse nothing: the
// changeover's one point cancels them (cancelSendBack).
func refuseMovingSendBack(plan *changeoverPlan, live []domain.Order) error {
	changing := changingNodeSet(plan)
	for _, l := range sendBackLegs(plan.fromClaims, plan.nodes, live, func(n string) bool { return slices.Contains(changing, n) }) {
		switch {
		case protocol.ChangeoverStartActionFor(l.order.Status) != protocol.ChangeoverStartBlock:
		case l.order.Status == protocol.StatusFaulted:
			return fmt.Errorf("cannot start changeover — %s: order %d faulted mid-move and still holds its bin. "+
				"Needs maintenance or a team lead — it is not clearable from this screen", l.outside, l.order.ID)
		default:
			return fmt.Errorf("cannot start changeover — %s: SEND BACK in progress — start the changeover when it finishes", l.outside)
		}
	}
	return nil
}

// cancelSendBack asks Core to cancel SEND BACK's orders that have not moved
// (protocol.ChangeoverStartActionFor says Cancel) among legs: the one cancel a
// changeover makes itself, beside Core's act, at its one point
// (planClearPositions), so a START Core refused has cancelled none. It decides
// the orders' spot (domain.CancelByDecided: their completion leaves the
// keep-staged keeper's pass to the changeover). One failure is logged and the
// rest proceed; one whose cancel is already out is not asked for again.
// A refused SEND BACK's pull is called off by it too (cancelRefusedPull). why is
// the reason each cancel gives.
// PIN: TestChangeoverStart_ARefusedStartLeavesSendBack
func (e *Engine) cancelSendBack(legs []sendBackLeg, why string) {
	for _, l := range legs {
		if l.order.CancelSent || protocol.ChangeoverStartActionFor(l.order.Status) != protocol.ChangeoverStartCancel {
			continue
		}
		if err := e.orderMgr.AskCancel(l.order.ID, ordermgr.CancelAsk{
			Reason: why, By: domain.CancelByDecided}); err != nil {
			e.logFn("send back: cancel %s order %d at %s: %v", l.order.Status, l.order.ID, l.outside, err)
		}
	}
}

// sendBackRefusal is why the route did not act, in the operator's words.
func (e *Engine) sendBackRefusal(node *processes.Node, c sendBackCell, f domain.SendBackFacts, line domain.SendBack) error {
	switch {
	case f.Produce && domain.FedShape(f.Paired, f.PairedClaimed) && c.outside == nil:
		return fmt.Errorf("%s has no process node on %s", f.Paired, e.processName(node.ProcessID))
	case line.State == domain.SendBackWaiting:
		if out := buttonWaits(domain.ButtonSendBack, f.Outbound, f.Own); out != nil {
			return out
		}
		return errors.New("SEND BACK is already in progress on " + f.Paired)
	case line.State == domain.SendBackDisabled && f.SwapLive:
		return fmt.Errorf("%s: a swap is queued or in flight", node.Name)
	case line.State == domain.SendBackDisabled:
		return fmt.Errorf("%s: another order is placing at %s", node.Name, f.Paired)
	case f.ChangeoverArmed:
		return fmt.Errorf("%s: a changeover is armed", node.Name)
	}
	return fmt.Errorf("%s: nothing to send back", node.Name)
}

// CancelSendBack cancels SEND BACK's orders on the press at nodeID that have
// not moved (protocol.ChangeoverStartActionFor says Cancel), under the line's
// lock. A moving one finishes. The one cancel door would cancel a moving one
// too, so this asks first. Each cancel asks Core (orders.Manager.AskCancel),
// and the count is of the cancels now out: an order whose cancel is already
// sent and unanswered is counted, and nothing is sent for it again. It does
// not wait for Core: it holds the line's lock.
func (e *Engine) CancelSendBack(nodeID int64) (int, error) {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return 0, err
	}
	if claim == nil {
		return 0, fmt.Errorf("node %s has no active claim", node.Name)
	}
	cellMu := e.cellLockFor(claim)
	cellMu.Lock()
	defer cellMu.Unlock()
	c, err := e.sendBackCellOf(node, claim)
	if err != nil {
		return 0, err
	}
	if c.outside == nil {
		return 0, fmt.Errorf("%s has no process node on %s", claim.PairedCoreNode, e.processName(node.ProcessID))
	}
	rows, err := e.db.ListActiveOrdersByProcessNode(c.outside.ID)
	if err != nil {
		return 0, fmt.Errorf("orders of %s: %w", c.outside.Name, err)
	}
	n := 0
	for _, o := range domain.SendBackOrders(rows, claim.PairedCoreNode) {
		if protocol.ChangeoverStartActionFor(o.Status) != protocol.ChangeoverStartCancel {
			continue
		}
		if err := e.orderMgr.AskCancel(o.ID, ordermgr.CancelAsk{Reason: "SEND BACK cancelled at " + node.Name}); err != nil {
			return n, fmt.Errorf("cancel order %d: %w", o.ID, err)
		}
		n++
	}
	return n, nil
}
