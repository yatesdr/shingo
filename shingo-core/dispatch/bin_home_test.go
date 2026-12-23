package dispatch

import (
	"slices"
	"testing"

	"shingo/protocol"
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
