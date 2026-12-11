package binsource

import (
	"testing"

	"shingocore/domain"
)

// TestPin_LabelledCarrierAtZeroIsNeitherStockNorContainer pins Core's half of
// a carrier still labelled X that reads 0 units: it is not stock of X (Drain,
// "uop<=0") and not a container for X (Fill, "full-not-a-container"), so a
// dedicated loader's pool holding only it finds nothing either way
// (plan.CauseFinderPoolEmpty). Edge's half is shingo-edge engine
// TestPin_LoaderRefusesALabelledCarrierAtZero.
func TestPin_LabelledCarrierAtZeroIsNeitherStockNorContainer(t *testing.T) {
	c := Cand{BinID: 1, Payload: X, UOP: 0, Cap: cap10, CreatedAt: tOld, ManifestConfirmed: true,
		Status: domain.BinStatusAvailable}
	if got := RejectReason(c, Want{Payload: X, Intent: Drain}); got != "uop<=0" {
		t.Errorf("Drain of %s: reject = %q, want uop<=0", X, got)
	}
	if got := RejectReason(c, Want{Payload: X, Intent: Fill}); got != "full-not-a-container" {
		t.Errorf("Fill of %s: reject = %q, want full-not-a-container", X, got)
	}
	if _, ok := Source([]Cand{c}, Want{Payload: X, Intent: Drain}); ok {
		t.Error("the pool sourced a labelled carrier at 0 as stock")
	}
	if _, ok := Source([]Cand{c}, Want{Payload: X, Intent: Fill}); ok {
		t.Error("the pool sourced a labelled carrier at 0 as an empty")
	}
}
