package service

import (
	"encoding/json"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store"
)

// TestDeriveCellConfig pins the Q-034 auto-derive: a catalog cell (PLC +
// process bindings) becomes a display CellConfig — label as id/name, one binding
// primary, the rest satellites — and degrades safely on empty/bad
// bindings (the heartbeat must never error on a malformed catalog row).
func TestDeriveCellConfig(t *testing.T) {
	bindings, _ := json.Marshal([]map[string]any{
		{"process_id": 10, "style_id": 14, "plc_name": "PRESS-1", "tag_name": "T1"},
		{"process_id": 20, "style_id": 14, "plc_name": "PRESS-1", "tag_name": "T2"},
	})
	cfg, ok := deriveCellConfig(store.EdgeCell{StationUID: "SNF2", CellLabel: "PRESS-1", Bindings: bindings})
	if !ok {
		t.Fatal("expected a derived cell")
	}
	if cfg.CellLabel != "PRESS-1" || cfg.StationUID != "SNF2" || cfg.DisplayName != "PRESS-1" {
		t.Errorf("identity wrong: %+v", cfg)
	}
	if cfg.PrimaryProcessID != 10 {
		t.Errorf("primary = %d, want 10 (first binding)", cfg.PrimaryProcessID)
	}
	if len(cfg.SubProcessIDs) != 1 || cfg.SubProcessIDs[0] != 20 {
		t.Errorf("subs = %v, want [20]", cfg.SubProcessIDs)
	}

	// Empty bindings → nothing to pulse → not a cell.
	if _, ok := deriveCellConfig(store.EdgeCell{CellLabel: "X", Bindings: json.RawMessage("[]")}); ok {
		t.Error("empty bindings should derive nothing")
	}
	// Malformed bindings → not a cell, no panic.
	if _, ok := deriveCellConfig(store.EdgeCell{CellLabel: "X", Bindings: json.RawMessage("not json")}); ok {
		t.Error("bad bindings should derive nothing")
	}
}

// TestDeriveCellConfig_TheFirstThatRunsAStyleIsPrimary: a process is in the
// catalog as soon as it has a counter, so the first binding may be one that never
// ran. The cell's pulse is the first process with a style; with none in any, the
// first. The others keep their order.
func TestDeriveCellConfig_TheFirstThatRunsAStyleIsPrimary(t *testing.T) {
	t.Parallel()
	type binding = protocol.CellProcessBinding
	for _, c := range []struct {
		name     string
		bindings []binding
		primary  int64
		subs     []int64
	}{
		{"the lower never ran", []binding{{ProcessID: 10}, {ProcessID: 20, StyleID: 4}}, 20, []int64{10}},
		{"two never ran", []binding{{ProcessID: 10}, {ProcessID: 20}, {ProcessID: 30, StyleID: 4}, {ProcessID: 40, StyleID: 5}}, 30, []int64{10, 20, 40}},
		{"both run", []binding{{ProcessID: 10, StyleID: 4}, {ProcessID: 20, StyleID: 5}}, 10, []int64{20}},
		{"the higher never ran", []binding{{ProcessID: 10, StyleID: 4}, {ProcessID: 20}}, 10, []int64{20}},
		{"neither runs", []binding{{ProcessID: 10}, {ProcessID: 20}}, 10, []int64{20}},
		{"one, that never ran", []binding{{ProcessID: 10}}, 10, []int64{}},
	} {
		body, err := json.Marshal(c.bindings)
		testutil.MustNoErr(t, err, "bindings")
		cfg, ok := deriveCellConfig(store.EdgeCell{StationUID: "S", CellLabel: "PLC-1", Bindings: body})
		if !ok || cfg.PrimaryProcessID != c.primary || !slices.Equal(cfg.SubProcessIDs, c.subs) {
			t.Errorf("%s: primary %d and others %v (a cell: %v), want primary %d and others %v",
				c.name, cfg.PrimaryProcessID, cfg.SubProcessIDs, ok, c.primary, c.subs)
		}
	}
}
