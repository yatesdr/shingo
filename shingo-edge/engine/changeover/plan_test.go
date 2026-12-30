package changeover

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/release"
)

// plan_test.go — the preview's reading of a tool change's hold (PreviewSpec.Hold),
// over each step shape the planner writes. The engine's tooling tests read the
// same field off the real builders' legs
// (TestToolChange_ThePreviewSaysWhereEachNewBinWaits).

func step(action, node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: action, Node: node}
}

func toolingWait(node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionWait, Node: node, WaitKind: "station",
		Purpose: string(release.PurposeToolingDone)}
}

func complexOf(steps ...protocol.ComplexOrderStep) *OrderSpec {
	return &OrderSpec{Complex: &ComplexOrderSpec{DeliveryNode: "LINE", Steps: steps}}
}

// TestToPreviewSpec_TheHoldIsReadOffTheSteps: where a tool change holds an
// order's bin until Tooling done, where that bin was lifted, and where the
// order first took a bin it lifted before it, read off the order's own steps;
// none for an order nothing holds for Tooling done.
func TestToPreviewSpec_TheHoldIsReadOffTheSteps(t *testing.T) {
	t.Parallel()
	pick, drop := protocol.ActionPickup, protocol.ActionDropoff
	for _, tc := range []struct {
		name string
		spec *OrderSpec
		want *PreviewHold
	}{
		{"the clearing leg, held at its pick (buildToolingEvacSteps)",
			complexOf(step(pick, "LINE"), step(drop, "OUT"), step(pick, "IN"), toolingWait("STAGE"), step(drop, "LINE")),
			&PreviewHold{At: "STAGE", From: "IN", ClearedTo: "OUT"}},
		{"the clearing leg, held at its source",
			complexOf(step(pick, "LINE"), step(drop, "OUT"), toolingWait("IN"), step(pick, "IN"), step(drop, "LINE")),
			&PreviewHold{At: "IN", AtSource: true, From: "IN", ClearedTo: "OUT"}},
		{"an Add held at its pick (holdInbound)",
			complexOf(step(pick, "IN"), toolingWait("STAGE"), step(drop, "LINE")),
			&PreviewHold{At: "STAGE", From: "IN"}},
		{"an Add held at its source",
			complexOf(toolingWait("IN"), step(pick, "IN"), step(drop, "LINE")),
			&PreviewHold{At: "IN", AtSource: true, From: "IN"}},
		{"a swap's supply staged first, then held (holdComplexInbound)",
			complexOf(step(pick, "IN"), step(drop, "STAGE"), protocol.ComplexOrderStep{Action: protocol.ActionWait,
				Node: "STAGE", Purpose: string(release.PurposeReady)}, protocol.ComplexOrderStep{Action: pick, Node: "STAGE", Takes: protocol.TakesOwn},
				toolingWait("HOLD"), step(drop, "LINE")),
			&PreviewHold{At: "HOLD", From: "IN"}},
		{"the same bin out and back (setCarryoverRoundTrip)",
			complexOf(step(pick, "LINE"), step(drop, "OUT-STAGE"), toolingWait("OUT-STAGE"),
				protocol.ComplexOrderStep{Action: pick, Node: "OUT-STAGE", ElseFrom: "IN", Takes: protocol.TakesOwn}, step(drop, "LINE")),
			&PreviewHold{At: "OUT-STAGE", From: "LINE"}},
		{"the old bin out to where the new one is fetched",
			complexOf(step(pick, "LINE"), step(drop, "IN"), toolingWait("IN"),
				protocol.ComplexOrderStep{Action: pick, Node: "IN", Takes: protocol.TakesNew}, step(drop, "LINE")),
			&PreviewHold{At: "IN", AtSource: true, From: "IN", ClearedTo: "IN"}},
		{"what stands in the way cleared first, to where the new one is fetched (carryOutFirst)",
			complexOf(step(pick, "LINE"), step(drop, "OUT"), protocol.ComplexOrderStep{Action: pick, Node: "STAGE", Takes: protocol.TakesClear}, step(drop, "IN"),
				step(pick, "IN"), toolingWait("STAGE"), step(drop, "LINE")),
			&PreviewHold{At: "STAGE", From: "IN", ClearedTo: "OUT"}},
		{"an ordinary changeover leg: a Ready wait holds nothing for Tooling done",
			complexOf(protocol.ComplexOrderStep{Action: protocol.ActionWait, Node: "LINE", Purpose: string(release.PurposeReady)},
				step(pick, "LINE"), step(drop, "OUT")),
			nil},
		{"a retrieve", &OrderSpec{Retrieve: &RetrieveOrderSpec{SourceNode: "IN", DeliveryNode: "LINE"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ToPreviewSpec(tc.spec).Hold
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("hold = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The hold rides the preview's JSON as "hold", and an order nothing holds
// carries no key: the preview of an ordinary changeover is byte for byte what
// it was.
func TestToPreviewSpec_TheHoldOnTheWire(t *testing.T) {
	t.Parallel()
	held, err := json.Marshal(ToPreviewSpec(complexOf(step(protocol.ActionPickup, "IN"), toolingWait("IN-STAGE"),
		step(protocol.ActionDropoff, "LINE"))))
	testutil.MustNoErr(t, err, "")
	want := `{"kind":"complex","delivery_node":"LINE","from":"IN","to":"LINE","step_count":3,"auto_confirm":false,` +
		`"hold":{"at":"IN-STAGE","from":"IN"}}`
	if string(held) != want {
		t.Errorf("held order = %s\nwant %s", held, want)
	}
	plain, err := json.Marshal(ToPreviewSpec(complexOf(step(protocol.ActionPickup, "IN"), step(protocol.ActionDropoff, "LINE"))))
	testutil.MustNoErr(t, err, "")
	if want := `{"kind":"complex","delivery_node":"LINE","from":"IN","to":"LINE","step_count":2,"auto_confirm":false}`; string(plain) != want {
		t.Errorf("plain order = %s\nwant %s", plain, want)
	}
}
