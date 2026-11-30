package protocol

import (
	"encoding/json"
	"strings"
	"testing"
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
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// New Core reads it.
	var got ComplexOrderStep
	if err := json.Unmarshal(buf, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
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
	if err := json.Unmarshal(buf, &oldCore); err != nil {
		t.Fatalf("an old Core must ignore the field, not fail on it: %v", err)
	}
	if oldCore.Node != "SYN_PRESS_EMPTIES" || !oldCore.Empty {
		t.Errorf("old Core lost the leg it understood: %+v", oldCore)
	}
}

// A step that says nothing about payload must SEND nothing, so the wire is
// unchanged for every leg that does not need this — the omitempty half of the
// compatibility claim.
func TestComplexOrderStep_PayloadCode_OmittedWhenUnset(t *testing.T) {
	buf, err := json.Marshal(ComplexOrderStep{Action: ActionDropoff, Node: "PLN_001"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(buf), "payload_code") {
		t.Errorf("an unset payload was serialised anyway: %s", buf)
	}
}
