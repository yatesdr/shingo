package dispatch

import (
	"slices"
	"testing"

	"shingocore/domain"
	"shingocore/store/orders"
)

// TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer: the process node an
// order names is the whole answer to whose claims are its own, and an order
// that names none has none. The cart's own drop and pick nodes were the guess
// for it; they no longer are.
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
