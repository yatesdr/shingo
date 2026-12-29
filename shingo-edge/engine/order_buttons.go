package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// order_buttons.go: a button that sends an order for a bin (QUALITY HOLD, VERIFY
// GOOD, a recall, SEND BACK) while Core has not answered, and what a line's tile
// says of its request once Core has refused it. The order's row is the
// record of the press, and its message never expires: the button waits while Core
// has not taken the order (domain.Order.AwaitsCore), across a restart. Core
// refuses one whose bin has changed since (protocol.OrderRequest.Epoch), and its
// refusal stands where the button was pressed, as a press's does (tilePresses).

// WHICH ROAD A PRESS TAKES: a press that changes what a bin holds, or that Core
// sizes and sends itself, is a row of the station's log (acts.go). One that makes
// an order of the station's own goes with the station's orders, as these do and a
// line's REQUEST: it can be called off while it waits, and Core reads it in line
// with the line's other orders.

// oneMoveAtATime refuses button at node while a move from there is live: the
// order layer has no dedup for moves, so a second tap would file a second move of
// the bin. One of button's own to dest that Core has not taken is answered with
// what it waits on, as a second press is.
func (e *Engine) oneMoveAtATime(node *processes.Node, button, dest string) error {
	live, err := e.db.ListActiveOrdersByProcessNodeAndType(node.ID, protocol.OrderTypeMove)
	switch {
	case err != nil:
		return fmt.Errorf("check in-flight move: %w", err)
	case len(live) == 0:
		return nil
	}
	if out := buttonWaits(button, dest, live); out != nil {
		return out
	}
	return fmt.Errorf("a move order (%d) is already in flight for node %s", live[0].ID, node.Name)
}

// buttonWaits is the answer to a second press of button while Core has not taken
// the first one's order to dest, among live; nil when none waits.
// PIN: TestOrderButton_WhileCoreIsSilent, TestOrderButton_AcrossARestart
func buttonWaits(button, dest string, live []domain.Order) error {
	for i := range live {
		if live[i].DeliveryNode == dest && live[i].AwaitsCore() {
			return &PressOut{Says: domain.PressWaits(button, live[i].CreatedAt)}
		}
	}
	return nil
}

// buttonRefused shows where it was pressed, until the next press there, that Core
// refused o at its birth, when o is one of these buttons' and nothing pressed
// there since waits. A refused SEND BACK takes its pull with it while a cart
// still stands outside: the tops & bottoms have nowhere to go.
// PIN: TestOrderButton_WhileCoreIsSilent, TestSendBack_RefusedTakesItsPullWithIt
func (e *Engine) buttonRefused(node *processes.Node, o *domain.Order, why string) {
	button, place := e.buttonOf(node, o)
	if button == "" {
		return
	}
	p := &press{NodeName: place, place: place, PayloadCode: o.PayloadCode, button: button, at: o.CreatedAt,
		answered: true, refused: why}
	if o.BinID != nil {
		p.BinID = *o.BinID
	}
	e.asks.mu.Lock()
	// A pair is two orders and one press: the first refusal of it stands.
	if held := e.asks.lastLocked(place); held == nil || (held.press.answered && held.press.button != button) {
		e.asks.dropLocked(func(p *press) bool { return p.answered && p.place == place })
		e.asks.joinLocked(place, &pendingAsk{press: p})
	}
	e.asks.mu.Unlock()
	if button == domain.ButtonSendBack {
		if row, ok := e.copies.BinsRow(o.SourceNode); !ok || row.Occupied {
			e.cancelRefusedPull(o)
		}
	}
	e.announceCrossings(true, button != domain.ButtonSendBack)
}

// buttonOf is the button that made o, and the core node of the tile it was
// pressed on; "" when none of these did. node is o's process node. SEND BACK's
// move is on the outside's, and was pressed on the line the outside feeds. A
// line's request is said beside the presses on its bin (requestsAt).
func (e *Engine) buttonOf(node *processes.Node, o *domain.Order) (button, place string) {
	claims, err := e.db.ListAllContainmentClaims()
	if err != nil {
		e.logFn("order %d refused: read the containment claims: %v", o.ID, err)
	}
	if button := domain.QualityButton(o, claims, e.containmentNodeMatches); button != "" {
		return button, node.CoreNodeName
	}
	if o.OrderType == protocol.OrderTypeMove && o.SourceNode == node.CoreNodeName {
		nodes, err := e.db.ListProcessPositionsByProcess(node.ProcessID)
		if err != nil {
			e.logFn("order %d refused: read the process's nodes: %v", o.ID, err)
		}
		for i := range nodes {
			c := e.claimAtNode(&nodes[i])
			if c != nil && c.Role == protocol.ClaimRoleProduce && c.PairedCoreNode == o.SourceNode && c.OutboundDestination == o.DeliveryNode {
				return domain.ButtonSendBack, c.CoreNodeName
			}
		}
	}
	if isLineRequest(e, node, o) {
		return domain.ButtonRequest, requestsAt(node.CoreNodeName)
	}
	return "", ""
}

// isLineRequest reports whether o, on node, is what the line's tile says "Request
// sent" of (coreWaitAt), but for a changeover's leg: its position's task says what
// became of that one.
func isLineRequest(e *Engine, node *processes.Node, o *domain.Order) bool {
	claim := e.claimAtNode(node)
	if claim == nil || claim.IsLoaderNode() || !isForTheLine(o, claim) {
		return false
	}
	_, task, err := e.openTaskAt(node.ProcessID, node.ID)
	return err == nil && (task == nil || !taskLinksLeg(task, o))
}

// cancelRefusedPull calls off the tops & bottoms of the SEND BACK whose move was
// refused, unless a robot has moved for them.
func (e *Engine) cancelRefusedPull(move *domain.Order) {
	rows, err := e.db.ListActiveOrdersByProcessNode(*move.ProcessNodeID)
	if err != nil {
		e.logFn("send back: order %d refused, and the orders at %s could not be read: %v", move.ID, move.SourceNode, err)
		return
	}
	var legs []sendBackLeg
	for _, o := range domain.SendBackOrders(rows, move.SourceNode) {
		legs = append(legs, sendBackLeg{move.SourceNode, o})
	}
	e.cancelSendBack(legs, "SEND BACK was refused at Core")
}

// refusedButtons is every button whose order Core refused, a SEND BACK and a
// line's REQUEST with them, for the containment page, which shows those of its own
// two (www containmentMoves). Memory only.
func (e *Engine) refusedButtons() (out []domain.RefusedButton) {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, held := range e.asks.madeLocked() {
		p := held.press
		if says, ok := held.says(); ok && p.button != "" {
			out = append(out, domain.RefusedButton{Button: p.button, Node: p.NodeName, PayloadCode: p.PayloadCode, BinID: p.BinID, Says: says})
		}
	}
	return out
}
