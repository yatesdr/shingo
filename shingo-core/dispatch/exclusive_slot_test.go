package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// exclusive_slot_test.go — the flag survives every hop, and losing it is silent.
// ExclusiveSlot is read off the persisted steps by slotNeedsOver on the intake pass
// and every scanner replay, so it must survive wire → resolvedStep → steps_json →
// resolvedStep at every point that rebuilds a step (reResolveComplexStepsFor and
// stepsAsResolved among them). False is no error anywhere: the node is not
// reserved, the order dispatches, and a robot finds an occupied staging node on the
// first retry. Empty is threaded through the same points for the same reason.

// TestExclusiveSlot_SurvivesTheStepsJSONRoundTrip pins the persistence hop:
// steps_json is the replay input.
//
// MUTATION: drop `exclusive_slot` from resolvedStep's json tag (or the field): the
// declared step comes back false.
func TestExclusiveSlot_SurvivesTheStepsJSONRoundTrip(t *testing.T) {
	t.Parallel()
	in := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "SRC"},
		{Action: protocol.ActionDropoff, Node: "STAGING", ExclusiveSlot: true},
		{Action: protocol.ActionWait, Node: "STAGING"},
		{Action: protocol.ActionPickup, Node: "STAGING"},
		{Action: protocol.ActionDropoff, Node: "LINE"},
	}
	j, err := json.Marshal(in)
	testutil.MustNoErr(t, err, "marshal steps")
	var out []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal(j, &out), "unmarshal steps")
	if len(out) != len(in) {
		t.Fatalf("round-trip returned %d steps, want %d", len(out), len(in))
	}
	if !out[1].ExclusiveSlot {
		t.Errorf("the staging dropoff came back undeclared after a steps_json round-trip.\n"+
			"slotNeedsOver reads this off the persisted steps on every scanner replay, so an order "+
			"would reserve its staging node on the first pass and silently stop on the retry.\n"+
			"json: %s", j)
	}
	// And the plain dropoff must NOT acquire it — omitempty plus a bare literal
	// has to still mean "no".
	if out[4].ExclusiveSlot {
		t.Error("a plain LINE dropoff came back declared exclusive. Gating a line node re-creates " +
			"the deadlock 2b05dce fixed, so the default has to survive as false")
	}
}

// TestExclusiveSlot_StepsAsResolvedCarriesIt pins stepsAsResolved, the
// capacity-error path: when intake resolution fails because a group is full, the
// original wire steps are kept so DispatchPreparedComplex can re-resolve on each
// replay, so a field dropped here is dropped for the orders most likely to retry.
//
// MUTATION: remove ExclusiveSlot from the literal in stepsAsResolved.
func TestExclusiveSlot_StepsAsResolvedCarriesIt(t *testing.T) {
	t.Parallel()
	got := stepsAsResolved([]protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "SRC"},
		{Action: protocol.ActionDropoff, Node: "STAGING", ExclusiveSlot: true},
		{Action: protocol.ActionDropoff, Node: "LINE"},
	})
	if len(got) != 3 {
		t.Fatalf("stepsAsResolved returned %d steps, want 3", len(got))
	}
	if !got[1].ExclusiveSlot {
		t.Error("stepsAsResolved dropped the declaration on the staging dropoff. This is the " +
			"group-was-full path, so the order it drops the flag for is one already guaranteed " +
			"to be replayed")
	}
	if got[2].ExclusiveSlot {
		t.Error("stepsAsResolved invented a declaration on a plain LINE dropoff")
	}
}

// TestExclusiveSlot_IsDropoffOnly states the contract the Edge side is held to,
// so that a reader of either side finds the same rule.
//
// The field is meaningless on a pickup or a wait — a robot removing a bin does
// not need the node reserved against other placements — and Core reads it only
// after testing ActionDropoff. Asserted here rather than left implicit because
// "ignored on other actions" is the kind of claim that quietly stops being true.
func TestExclusiveSlot_IsDropoffOnly(t *testing.T) {
	t.Parallel()
	// A step set where every NON-dropoff carries the flag. slotNeedsOver must return
	// nothing from it — the Action test comes first, and no amount of declaring
	// makes a pickup a placement.
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "SRC", ExclusiveSlot: true},
		{Action: protocol.ActionWait, Node: "STAGING", ExclusiveSlot: true},
		{Action: protocol.ActionDropoff, Node: "", ExclusiveSlot: true}, // deferred destination
	}
	a := &Allocator{} // nil db is safe: no arm below reaches isStorageDropoff
	if needs, err := a.slotNeedsOver(a.db, steps); len(needs) != 0 || err != nil {
		t.Errorf("slotNeedsOver returned %+v, %v for a set with no concrete dropoff — a declared PICKUP or "+
			"WAIT must not reserve a node, and a blank dropoff has no node to reserve", needs, err)
	}
}
