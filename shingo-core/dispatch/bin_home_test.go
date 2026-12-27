package dispatch

import (
	"slices"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// TestSpotStays_EverySentenceNeedsAPerson: a bin on a kept spot that Core has no
// move for stays until a person acts, and the station reads which bin, where and
// why back from each sentence. The sentences beside them read as no such bin.
// MUTATION: word one of them another way, "Please move it by hand" say.
func TestSpotStays_EverySentenceNeedsAPerson(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		bin  bins.Bin
		want string
		why  protocol.StuckWhy
	}{
		{bins.Bin{Locked: true, QualityHold: true}, "Bin B1 on SPOT is locked. Move it by hand.", protocol.StuckLocked},
		{bins.Bin{QualityHold: true}, "Bin B1 on SPOT is on quality hold. Move it by hand.", protocol.StuckOnHold},
		{bins.Bin{}, "Bin B1 on SPOT has nowhere to go. Move it by hand.", protocol.StuckNoHome},
	} {
		c.bin.Label, c.bin.NodeName = "B1", "SPOT"
		got := spotStays(&c.bin)
		stuck, ok := protocol.ReadStuckBin(got)
		if want := (protocol.StuckBin{Label: "B1", Spot: "SPOT", Why: c.why}); got != c.want || !ok || stuck != want {
			t.Errorf("%q reads as %+v (%v); want %q, %+v", got, stuck, ok, c.want, want)
		}
	}
	for _, say := range []string{"SPOT is switched off.", "Core has no node SPOT.",
		"No bin for SPOT can come from SRC. Check that source's setup.",
		FormatQueueSentence(protocol.QueueWaitingForOutside, QueueParams{Payload: "PART-A"})} {
		if _, ok := protocol.ReadStuckBin(say); ok {
			t.Errorf("%q reads as a bin a person must move", say)
		}
	}
}

// TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer: the process node an
// order names is the whole answer to whose claims are its own, and an order
// that names none has none, whatever nodes its cart was lifted and set down at.
func TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer(t *testing.T) {
	t.Parallel()
	pick, drop := 0, 1
	o := &orders.Order{SourceNode: "KAN-1", DeliveryNode: "POS"}
	o.Carts = []domain.Cart{{BinID: 5, PickStep: &pick, DropStep: &drop}}
	if got := ownProcessNodes(o); got != nil {
		t.Errorf("naming no process node: %v, want none (the cart's nodes are no guess)", got)
	}
	o.ProcessNode = "PRESS"
	if got := ownProcessNodes(o); !slices.Equal(got, []string{"PRESS"}) {
		t.Errorf("naming its process node: %v, want it alone", got)
	}
}

// TestSetDownAt_IsWhereTheBinHasBeen: of a plan that sets one bin down on two
// spots, a bin that stands on the first is there, and never on the second, whoever
// set it down; home is still where the plan as sent first lifts it.
// MUTATION: take any lift of the plan's own bin in setDownAt, not the first alone;
// or ask for it with a set-down behind at.
func TestSetDownAt_IsWhereTheBinHasBeen(t *testing.T) {
	t.Parallel()
	own := func(n string) resolvedStep {
		return resolvedStep{Action: protocol.ActionPickup, Node: n, Takes: protocol.TakesOwn}
	}
	sent := []resolvedStep{{Action: protocol.ActionPickup, Node: "LINE", Takes: protocol.TakesOld}, vsDrop("STG"), vsStation("STG"),
		own("STG"), vsDrop("STG-2"), vsStation("STG-2"), own("STG-2"), vsDrop("LINE")}
	byHand, _ := plan.Fit(sent, nil, plan.Floor{Line: "LINE", LineBare: true, Aside: plan.AsideBin{Node: "STG", Bin: 7}})
	for _, c := range []struct {
		name  string
		steps []resolvedStep
		first int
	}{{"by the robot", sent, 0}, {"by a person", byHand, slices.IndexFunc(byHand, func(s resolvedStep) bool { return s.Takes == protocol.TakesOwn })}} {
		o := onPlan(&orders.Order{}, c.steps)
		o.Carts = cartsOf(orders.CartRows(o, map[int]int64{c.first: 7}))
		for _, at := range []string{"STG", "STG-2"} {
			wait := slices.IndexFunc(c.steps, func(s resolvedStep) bool { return s.Action == protocol.ActionWait && s.Node == at })
			if got := setDownAt(o, c.steps, wait, 7); got != at {
				t.Errorf("set down %s: at the wait at %s the bin is set down at %q", c.name, at, got)
			}
		}
		if lift, _, _ := cartTrip(o, 7); lift != "LINE" {
			t.Errorf("set down %s: first lifted at %q, want LINE", c.name, lift)
		}
	}
}
