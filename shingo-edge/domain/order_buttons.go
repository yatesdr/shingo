package domain

import "shingo/protocol"

// order_buttons.go: the buttons a person presses on a bin that send an order for
// it. The screens name one that Core has not taken, or refused, from the order.

const (
	ButtonQualityHold = "QUALITY HOLD"
	ButtonVerifyGood  = "VERIFY GOOD"
	ButtonRecall      = "RECALL"
	ButtonSendBack    = "SEND BACK"
	// ButtonRequest is a line's request, by whichever of its buttons or by its
	// automatic ask. The tile says "Request sent" of one (AwaitsCore).
	ButtonRequest = "Request"
)

// QualityButton is the button of quality containment that made o, "" for none,
// told by where o takes its bin: from a claim's line, or from its outbound, to
// its containment destination, or out of there to its outbound. claims are those
// that name a containment destination, and holds says whether one is, or has
// among its spots, a node.
// PIN: TestQualityButton_IsToldByTheRoute
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func QualityButton(o *Order, claims []NodeClaim, holds func(dest, node string) bool) string {
	move := o.OrderType == protocol.OrderTypeMove
	for i := range claims {
		c := &claims[i]
		switch {
		case o.DeliveryNode == "" || c.ContainmentDestination == "":
		case o.DeliveryNode == c.ContainmentDestination && move && o.SourceNode == c.OutboundDestination:
			return ButtonRecall
		case o.DeliveryNode == c.ContainmentDestination && (o.OrderType == protocol.OrderTypeComplex || (move && o.SourceNode == c.CoreNodeName)):
			return ButtonQualityHold
		case o.DeliveryNode == c.OutboundDestination && move && holds(c.ContainmentDestination, o.SourceNode):
			return ButtonVerifyGood
		}
	}
	return ""
}

// ButtonWaits is what tile n says of one of these buttons pressed there whose
// order Core has not taken, or of a CANCEL SEND BACK Core has not answered or has
// refused, from the orders the tile already holds; nil for none. claims and holds
// are QualityButton's.
// PIN: TestButtonWaits_TheTileSaysItsOwn
func (n *StationNodeView) ButtonWaits(claims []NodeClaim, holds func(dest, node string) bool) *TilePress {
	for i := range n.Orders {
		if o := &n.Orders[i]; o.AwaitsCore() {
			if button := QualityButton(o, claims, holds); button != "" {
				return &TilePress{Text: PressWaits(button, o.CreatedAt)}
			}
		}
	}
	if n.SendBackFacts == nil {
		return nil
	}
	var says *TilePress
	for i := range n.SendBackFacts.Own {
		switch o := &n.SendBackFacts.Own[i]; {
		case o.CancelRefused != "":
			return &TilePress{Text: PressRefused("CANCEL "+ButtonSendBack, o.CancelRefused), Refused: true}
		case o.CancelSentAt != nil:
			says = &TilePress{Text: PressWaits("CANCEL "+ButtonSendBack, *o.CancelSentAt)}
		case says == nil && o.OrderType == protocol.OrderTypeMove && o.AwaitsCore():
			says = &TilePress{Text: PressWaits(ButtonSendBack, o.CreatedAt)}
		}
	}
	return says
}

// RefusedButton is one of these buttons, on bin BinID at Node, that Core refused.
type RefusedButton struct {
	Button, Node, PayloadCode string
	BinID                     int64
	Says                      TilePress
}
