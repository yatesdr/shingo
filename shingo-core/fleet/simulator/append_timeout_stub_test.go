//go:build !sim

package simulator

import (
	"errors"
	"testing"

	"shingocore/fleet"
)

// TestAppendTimeout_NoHookOutsideASimBuild pins that a build without -tags sim
// has no append-timeout injection: ReleaseOrder's hook takes the blocks and
// answers nil whatever is asked. The switch and its roll exist only in a sim
// build (deck_sim.go).
func TestAppendTimeout_NoHookOutsideASimBuild(t *testing.T) {
	take, err := New().appendTimeout("sim-1", []fleet.OrderBlock{{BlockID: "b1"}}, false)
	if !take || err != nil {
		t.Fatalf("outside a sim build the hook takes the blocks and answers nil; got take=%v err=%v", take, err)
	}
}

// TestAcceptHeld_NoHookOutsideASimBuild pins that a build without -tags sim
// has no accept-held switch: the hook answers false whatever it is asked, so
// ReleaseOrder refuses a segment repeating a held block id there
// (TestReleaseOrder_ARepeatedBlockIDIsRefused).
func TestAcceptHeld_NoHookOutsideASimBuild(t *testing.T) {
	if New().acceptHeld("sim-1", []fleet.OrderBlock{{BlockID: "b1"}}, errors.New("held")) {
		t.Fatal("outside a sim build the hook must answer false; it took a repeated segment")
	}
}
