package engine

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/dispatch"
)

// kanban_pins_test.go — characterization pins with no database.

// TestKanbanPin_LandedReceiptConfirmsFivePrefixesOnly: Core confirms a landed order
// of its own two window pulls, of the surplus arm, of a kept spot and of a tap's trip
// out of a loader's window, by prefix, and no other order it asked for: every other
// ask waits for its receipt or the auto-confirm sweep. Each prefix is its own: an
// order read as another arm's is counted as that arm's.
func TestKanbanPin_LandedReceiptConfirmsFivePrefixesOnly(t *testing.T) {
	t.Parallel()
	for uuid, want := range map[string]string{
		dispatch.Stage2EdgeUUIDPrefix + "1":  stage2Receipt,
		dispatch.DrainEdgeUUIDPrefix + "1":   drainReceipt,
		dispatch.SurplusEdgeUUIDPrefix + "1": surplusReceipt,
		dispatch.SpareEdgeUUIDPrefix + "1":   spareReceipt,
		dispatch.SendOutEdgeUUIDPrefix + "1": sendOutReceipt,
		"core-mnt-1":                         "",
		"core-l1-1":                          "",
		"edge-order-1":                       "",
		"":                                   "",
	} {
		if got := landedReceipt(uuid); got != want {
			t.Errorf("landedReceipt(%q) = %q, want %q", uuid, got, want)
		}
	}
	if dispatch.Stage2EdgeUUIDPrefix != "core-s2-" || dispatch.DrainEdgeUUIDPrefix != "core-dr-" || dispatch.SurplusEdgeUUIDPrefix != "core-sp-" ||
		dispatch.SpareEdgeUUIDPrefix != "core-ks-" || dispatch.SendOutEdgeUUIDPrefix != "core-out-" {
		t.Errorf("prefixes %q, %q, %q, %q and %q, want core-s2-, core-dr-, core-sp-, core-ks- and core-out-",
			dispatch.Stage2EdgeUUIDPrefix, dispatch.DrainEdgeUUIDPrefix, dispatch.SurplusEdgeUUIDPrefix, dispatch.SpareEdgeUUIDPrefix,
			dispatch.SendOutEdgeUUIDPrefix)
	}
}

// TestKanbanLineState_TheCardsJSON: what the card reads is on the wire, and the
// tick's own fields are not.
func TestKanbanLineState_TheCardsJSON(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(KanbanLineState{GroupNode: "K", BinTypeCode: "T", Want: 9, Base: 1, Created: 3,
		OriginID: "o", OpenedAt: time.Now(), HeldBy: "why", RunningProcesses: []string{"P"},
		NothingProcesses: []string{"N"}, FallbackProcesses: []string{"F"}})
	testutil.MustNoErr(t, err, "")
	var got map[string]any
	testutil.MustNoErr(t, json.Unmarshal(raw, &got), "")
	for _, gone := range []string{"created", "origin_id", "opened_at", "Created", "OriginID", "OpenedAt"} {
		if _, ok := got[gone]; ok {
			t.Errorf("%s is on the wire: %s", gone, raw)
		}
	}
	for _, kept := range []string{"want", "base", "held_by", "running_processes",
		"nothing_processes", "fallback_processes"} {
		if _, ok := got[kept]; !ok {
			t.Errorf("%s is not on the wire: %s", kept, raw)
		}
	}
}
