package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestBuildView_AHeldTileCarriesItsChip: a held tile's JSON carries the chip
// (domain.ReorderHoldChip) and the decider's sentence for its panel, and not
// the kind, which the board no longer reads. The chip reads the keeper row
// (an idle hold by the idle rule says LINE IDLE, a person's says STOPPED), the
// line's switch and the process's switch flag (the line switched off draws no
// chip where the header carries the switch; the sentence stays). A row's hold
// offers the restart on its chip (auto_reorder_restart); the line's does not.
func TestBuildView_AHeldTileCarriesItsChip(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		hold     domain.KeeperHold
		by       string
		lineOff  bool
		switchOn bool
		chip     any
		restart  any
	}{
		{"the idle rule's hold", domain.HoldIdle, "the idle rule", false, false, "REORDER AT 110: LINE IDLE", true},
		{"a person's hold", domain.HoldPerson, "Pat", false, true, "REORDER AT 110: STOPPED", true},
		{"the line switched off, no switch on the board", domain.HoldNone, "", true, false, "REORDER AT 110: SWITCHED OFF", nil},
		{"the line switched off, the switch on the board", domain.HoldNone, "", true, true, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			processID, err := db.CreateProcess("SYN-HOLD-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "process")
			stationID, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-HOLD-ST", Name: "HOLD", Sequence: 1, Enabled: true})
			testutil.MustNoErr(t, err, "station")
			nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processID, OperatorStationID: &stationID,
				CoreNodeName: "SYN-WLN-1", Code: "WLN1", Name: "WLN 1", Sequence: 1, Enabled: true})
			testutil.MustNoErr(t, err, "node")
			styleID, err := db.CreateStyle("SYN-STYLE", "", processID)
			testutil.MustNoErr(t, err, "style")
			testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "active style")
			if _, err := db.Exec(`INSERT INTO payload_catalog (id, name, code, uop_capacity) VALUES (1, 'SYN-PART-240', 'SYN-PART-240', 240)`); err != nil {
				t.Fatalf("catalog: %v", err)
			}
			armed := true
			if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
				StyleID: styleID, CoreNodeName: "SYN-WLN-1", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
				PayloadCode: "SYN-PART-240", InboundStaging: "SYN-STG", InboundSource: "SYN-SRC", OutboundDestination: "SYN-DOCK",
				ReorderPoint: 110, AutoReorder: &armed,
			}); err != nil {
				t.Fatalf("claim: %v", err)
			}
			if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
				t.Fatalf("runtime: %v", err)
			}
			if c.hold != domain.HoldNone {
				if _, err := processes.HoldKeeper(db.DB, nodeID, processes.KeeperHoldRow{Keeper: domain.KeeperAutoReorder,
					Held: c.hold, At: time.Now(), By: c.by, Why: "fixture"}); err != nil {
					t.Fatalf("hold: %v", err)
				}
			}
			if c.lineOff {
				testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, processID, false, "LINE-OPS", domain.FlipFromProcesses,
					time.Now()), "the line switched off")
			}
			testutil.MustNoErr(t, processes.SetAutoReorderSwitchHMI(db.DB, processID, c.switchOn), "switch on the board")

			view, err := NewStationService(db).BuildView(context.Background(), stationID)
			testutil.MustNoErr(t, err, "BuildView")
			if len(view.Nodes) != 1 {
				t.Fatalf("nodes = %d, want 1", len(view.Nodes))
			}
			raw, err := json.Marshal(view.Nodes[0])
			testutil.MustNoErr(t, err, "marshal tile")
			tile := map[string]any{}
			testutil.MustNoErr(t, json.Unmarshal(raw, &tile), "read tile")
			if got := tile["auto_reorder_chip"]; got != c.chip {
				t.Errorf("auto_reorder_chip = %v, want %v", got, c.chip)
			}
			if got := tile["auto_reorder_restart"]; got != c.restart {
				t.Errorf("auto_reorder_restart = %v, want %v", got, c.restart)
			}
			p, err := db.GetProcess(processID)
			testutil.MustNoErr(t, err, "the process")
			want := domain.AutoReorderHeld(view.Nodes[0].ActiveClaim, p.AutoReorderOff(), view.Nodes[0].Runtime, time.Now()).Sentence
			if got := tile["auto_reorder_note"]; want == "" || got != want {
				t.Errorf("auto_reorder_note = %v, want the decider's %q", got, want)
			}
			if _, ok := tile["auto_reorder_hold"]; ok {
				t.Error("the tile's JSON carries auto_reorder_hold; the board reads the chip")
			}
		})
	}
}
