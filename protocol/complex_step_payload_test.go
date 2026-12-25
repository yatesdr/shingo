package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestComplexOrderStep_PayloadCode_MixedVersion holds ComplexOrderStep's
// PayloadCode across versions: additive, omitempty, no migration, as
// TestOrderUpdate_Fault_MixedVersion holds the fault fields. It travels Edge
// to Core and an old Core degrades materially: it ignores the field and
// resolves the refill against the order's payload, as plan.StepPayload does
// for a step that names none, which on a changeover is the outgoing style's,
// the wrong carrier. Deploy Core first.
func TestComplexOrderStep_PayloadCode_MixedVersion(t *testing.T) {
	step := ComplexOrderStep{
		Action:      ActionPickup,
		Node:        "SYN_PRESS_EMPTIES",
		Empty:       true,
		PayloadCode: "PANEL-C",
	}
	buf, err := json.Marshal(step)
	testutil.MustNoErr(t, err, "marshal")

	// New Core reads it.
	var got ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal(buf, &got), "unmarshal")
	if got.PayloadCode != "PANEL-C" {
		t.Errorf("round-trip lost PayloadCode: %+v", got)
	}
	if !got.Empty || got.Node != "SYN_PRESS_EMPTIES" {
		t.Errorf("round-trip disturbed the fields around it: %+v", got)
	}

	// Old Core — a decoder that never heard of the field — still reads the leg
	// it always understood, and does NOT error.
	var oldCore struct {
		Action string `json:"action"`
		Node   string `json:"node"`
		Empty  bool   `json:"empty"`
	}
	testutil.MustNoErr(t, json.Unmarshal(buf, &oldCore), "an old Core must ignore the field, not fail on it")
	if oldCore.Node != "SYN_PRESS_EMPTIES" || !oldCore.Empty {
		t.Errorf("old Core lost the leg it understood: %+v", oldCore)
	}
}

// TestComplexOrderStep_SpareNode_MixedVersion: a fetch that names a kept spot
// reads, at a Core that never heard of the field, as the same fetch from its
// source; a fetch that names none sends nothing.
func TestComplexOrderStep_SpareNode_MixedVersion(t *testing.T) {
	step := ComplexOrderStep{Action: ActionPickup, Node: "MARKET", Empty: true, PayloadCode: "PANEL-C", BinID: 7}
	plain, err := json.Marshal(step)
	testutil.MustNoErr(t, err, "marshal")
	if strings.Contains(string(plain), "spare_node") {
		t.Errorf("a fetch with no kept spot sends one: %s", plain)
	}
	named := step
	named.SpareNode = "SPOT"
	buf, err := json.Marshal(named)
	testutil.MustNoErr(t, err, "marshal")
	var got ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal(buf, &got), "unmarshal")
	if got != named {
		t.Errorf("round trip: %+v, want %+v", got, named)
	}
	var oldCore struct {
		Action      string `json:"action"`
		Node        string `json:"node"`
		Empty       bool   `json:"empty"`
		PayloadCode string `json:"payload_code"`
		BinID       int64  `json:"bin_id"`
	}
	testutil.MustNoErr(t, json.Unmarshal(buf, &oldCore), "an old Core must ignore the field, not fail on it")
	if oldCore.Action != step.Action || oldCore.Node != step.Node || !oldCore.Empty ||
		oldCore.PayloadCode != step.PayloadCode || oldCore.BinID != step.BinID {
		t.Errorf("an old Core reads %+v, want the fetch from its source", oldCore)
	}
}

// TestComplexOrderStep_ElseFrom_MixedVersion: a lift that names where to fetch
// from reads, at a Core that never heard of the field, as the same lift at its
// own node; a lift that names nowhere sends nothing.
func TestComplexOrderStep_ElseFrom_MixedVersion(t *testing.T) {
	step := ComplexOrderStep{Action: ActionPickup, Node: "BACK", Empty: true, PayloadCode: "PANEL-C"}
	plain, err := json.Marshal(step)
	testutil.MustNoErr(t, err, "marshal")
	if strings.Contains(string(plain), "else_from") {
		t.Errorf("a lift that names nowhere to fetch from sends one: %s", plain)
	}
	named := step
	named.ElseFrom = "MARKET"
	buf, err := json.Marshal(named)
	testutil.MustNoErr(t, err, "marshal")
	var got ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal(buf, &got), "unmarshal")
	if got != named {
		t.Errorf("round trip: %+v, want %+v", got, named)
	}
	var oldCore struct {
		Action      string `json:"action"`
		Node        string `json:"node"`
		Empty       bool   `json:"empty"`
		PayloadCode string `json:"payload_code"`
	}
	testutil.MustNoErr(t, json.Unmarshal(buf, &oldCore), "an old Core must ignore the field, not fail on it")
	if oldCore.Action != step.Action || oldCore.Node != step.Node || !oldCore.Empty || oldCore.PayloadCode != step.PayloadCode {
		t.Errorf("an old Core reads %+v, want the lift at its own node", oldCore)
	}
}

// TestComplexOrderStep_Takes_MixedVersion: a lift that says which bin it is for
// reads, at a Core that never heard of the field, as a plain lift there; an older
// station's lift says nothing.
func TestComplexOrderStep_Takes_MixedVersion(t *testing.T) {
	step := ComplexOrderStep{Action: ActionPickup, Node: "SPOT"}
	plain, err := json.Marshal(step)
	testutil.MustNoErr(t, err, "marshal")
	if strings.Contains(string(plain), "takes") {
		t.Errorf("a lift that does not say which bin it is for sends a word: %s", plain)
	}
	clears := step
	clears.Takes = TakesClear
	buf, err := json.Marshal(clears)
	testutil.MustNoErr(t, err, "marshal")
	var got ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal(buf, &got), "unmarshal")
	if got != clears {
		t.Errorf("round trip: %+v, want %+v", got, clears)
	}
	var oldCore struct {
		Action      string `json:"action"`
		Node        string `json:"node"`
		PayloadCode string `json:"payload_code"`
		BinID       int64  `json:"bin_id"`
	}
	testutil.MustNoErr(t, json.Unmarshal(buf, &oldCore), "an old Core must ignore the field, not fail on it")
	if oldCore.Action != ActionPickup || oldCore.Node != "SPOT" || oldCore.PayloadCode != "" || oldCore.BinID != 0 {
		t.Errorf("an old Core reads %+v, want the plain lift", oldCore)
	}
}

// A step that says nothing about payload must SEND nothing, so the wire is
// unchanged for every leg that does not need this — the omitempty half of the
// compatibility claim.
func TestComplexOrderStep_PayloadCode_OmittedWhenUnset(t *testing.T) {
	buf, err := json.Marshal(ComplexOrderStep{Action: ActionDropoff, Node: "PLN_001"})
	testutil.MustNoErr(t, err, "marshal")
	if strings.Contains(string(buf), "payload_code") {
		t.Errorf("an unset payload was serialised anyway: %s", buf)
	}
}
