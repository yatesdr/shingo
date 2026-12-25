// distinct_bin_pure_test.go: what complexPickups reads a pickup as, from the
// step list alone.

package dispatch

import (
	"testing"

	"shingo/protocol"
)

// TestComplexPickups_KindAndSetDown: each pickup says what it is and where its
// carrier is next set down. The lift of the line's old bin is a removal (an Empty
// flag there changes nothing: the line is cleared whatever stands on it); any
// other Empty-flagged pickup is an empty supply; any other is a part supply.
// Set-down is the next dropoff after the pickup, "" when the pickup is the last
// step that moves anything.
func TestComplexPickups_KindAndSetDown(t *testing.T) {
	t.Parallel()

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Takes: protocol.TakesOld, Node: "line", Empty: true}, // 0 removal
		{Action: protocol.ActionDropoff, Node: "outbound"},                                   // 1
		{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "emptyPool", Empty: true},
		{Action: "wait", Node: "line"},
		{Action: protocol.ActionDropoff, Node: "line"},
		{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "market"},
	}
	pks := complexPickups(steps)
	want := []struct {
		kind    pickupKind
		setDown string
	}{{pickupRemoval, "outbound"}, {pickupEmptySupply, "line"}, {pickupPartSupply, ""}}
	if len(pks) != len(want) {
		t.Fatalf("complexPickups = %d pickups, want %d", len(pks), len(want))
	}
	for i, w := range want {
		if pks[i].kind != w.kind || pks[i].setDown != w.setDown {
			t.Errorf("pickup at %s: kind %d set down on %q, want kind %d set down on %q",
				pks[i].step.Node, pks[i].kind, pks[i].setDown, w.kind, w.setDown)
		}
	}
}
