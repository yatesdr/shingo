package domain

import (
	"testing"
	"time"

	"shingo/protocol"
)

// buttonClaims is one line's containment route, its destination a group of one
// spot, and holdsSpot its membership.
var buttonClaims = []NodeClaim{{CoreNodeName: "LINE", ContainmentDestination: "QH", OutboundDestination: "FG"}, {CoreNodeName: "OTHER"}}

func holdsSpot(dest, node string) bool { return dest == node || (dest == "QH" && node == "QH-1") }

func TestQualityButton_IsToldByTheRoute(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		kind     protocol.OrderType
		from, to string
		want     string
	}{
		{"off the line", protocol.OrderTypeMove, "LINE", "QH", ButtonQualityHold},
		{"off the line behind a curtain", protocol.OrderTypeComplex, "LINE", "QH", ButtonQualityHold},
		{"off the outbound", protocol.OrderTypeMove, "FG", "QH", ButtonRecall},
		{"out of the group's spot", protocol.OrderTypeMove, "QH-1", "FG", ButtonVerifyGood},
		{"out of the destination itself", protocol.OrderTypeMove, "QH", "FG", ButtonVerifyGood},
		{"the line's own swap", protocol.OrderTypeComplex, "LINE", "FG", ""},
		{"a move from the line to its outbound", protocol.OrderTypeMove, "LINE", "FG", ""},
		{"a bin from elsewhere", protocol.OrderTypeMove, "SHELF", "QH", ""},
		{"a retrieve", protocol.OrderTypeRetrieve, "QH-1", "LINE", ""},
		{"no destination, as a claim with none", protocol.OrderTypeMove, "OTHER", "", ""},
	} {
		o := Order{OrderType: c.kind, SourceNode: c.from, DeliveryNode: c.to}
		if got := QualityButton(&o, buttonClaims, holdsSpot); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestButtonWaits_TheTileSaysItsOwn(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 1, 10, 42, 0, 0, time.Local)
	hold := Order{OrderType: protocol.OrderTypeMove, SourceNode: "LINE", DeliveryNode: "QH", Status: protocol.StatusSubmitted, CreatedAt: at}
	back := Order{OrderType: protocol.OrderTypeMove, SourceNode: "OUT", DeliveryNode: "FG", Status: protocol.StatusSubmitted, CreatedAt: at}
	pull := Order{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "OUT", Status: protocol.StatusSubmitted, CreatedAt: at}
	taken := func(o Order) Order { o.CoreVersion = 1; return o }
	off := func(o Order, refused string) Order { o.CancelSentAt, o.CancelRefused = &at, refused; return o }
	for _, c := range []struct {
		name   string
		orders []Order
		own    []Order
		want   string
	}{
		{"a quality hold Core has not taken", []Order{pull, hold}, nil, PressWaits(ButtonQualityHold, at)},
		{"one it has", []Order{taken(hold)}, nil, ""},
		{"a SEND BACK whose cart's move Core has not taken", nil, []Order{back, pull}, PressWaits(ButtonSendBack, at)},
		{"one whose pull alone waits", nil, []Order{taken(back), pull}, ""},
		{"a CANCEL SEND BACK before Core has the move", nil, []Order{back, off(pull, "")}, PressWaits("CANCEL SEND BACK", at)},
		{"one Core has not answered", nil, []Order{off(taken(back), ""), off(taken(pull), "")}, PressWaits("CANCEL SEND BACK", at)},
		{"one it refused", nil, []Order{off(taken(back), ""), off(taken(pull), "the robot has it")}, "CANCEL SEND BACK refused: the robot has it"},
	} {
		n := StationNodeView{Orders: c.orders, SendBackFacts: &SendBackFacts{Own: c.own}}
		got := ""
		if p := n.ButtonWaits(buttonClaims, holdsSpot); p != nil {
			got = p.Text
		}
		if got != c.want {
			t.Errorf("%s: the tile says %q, want %q", c.name, got, c.want)
		}
	}
}
