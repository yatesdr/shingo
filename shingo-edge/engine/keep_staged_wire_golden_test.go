package engine

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"testing"

	"shingo/protocol"
)

// THE WIRE A KEEP-STAGED SWAP EMITS, frozen.
//
// A keep-staged claim's swap and changeover fetch the spare standing on its
// spot. Every byte of what they send Core is captured here, for both roles of
// single_robot and two_robot, steady state and changeover, the incoming part
// the same and changed, so a rework of how those step lists are built is held
// to the same wire. The normal swap is the orders a REQUEST sends with the
// spare standing (requestSwapSent); it was a dump of SwapDispatch until brief
// M (2026-11-28), and the work folder's m-door/prove-wire-golden.py shows the
// two describe the same orders.
//
// Regenerate only on a deliberate wire change:
//
//	go test ./engine -run TestKeepStagedWireGolden -update-keep-staged-wire-golden
var updateKeepStagedWireGolden = flag.Bool("update-keep-staged-wire-golden", false,
	"rewrite testdata/keep_staged_wire_golden.json")

const keepStagedWireGoldenPath = "testdata/keep_staged_wire_golden.json"

func buildKeepStagedWireGolden(t *testing.T) map[string]any {
	t.Helper()
	golden := map[string]any{}
	eng := testEngine(t, testEngineDB(t))
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot} {
			// The spare standing on the spot: the REQUEST takes it (requestClaim).
			entry := map[string]any{"normal": requestSwapSent(t, eng, keepStagedClaim(role, mode, "P-FROM"))}
			for _, pay := range []struct{ name, to string }{{"samePayload", "P-FROM"}, {"newPayload", "P-TO"}} {
				for _, situation := range []ChangeoverSituation{SituationSwap} {
					// The outgoing claim keeps no spare; the incoming one does.
					from := goldenClaim(role, mode, "P-FROM", false)
					from.PairedCoreNode = ""
					to := keepStagedClaim(role, mode, pay.to)
					entry[fmt.Sprintf("BuildChangeoverPlan/%s/%s", situation, pay.name)] = renderPlanActions(
						[]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: situation, FromClaim: from, ToClaim: to}})
				}
			}
			golden[fmt.Sprintf("%s/%s", role, mode)] = entry
		}
	}
	return golden
}

func TestKeepStagedWireGolden(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildKeepStagedWireGolden(t), "", "  ")
	if err != nil {
		t.Fatalf("marshal golden: %v", err)
	}
	got = append(got, '\n')
	if *updateKeepStagedWireGolden {
		if err := os.WriteFile(keepStagedWireGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(keepStagedWireGoldenPath)
	if err != nil {
		t.Fatalf("read %s (run with -update-keep-staged-wire-golden to create it): %v", keepStagedWireGoldenPath, err)
	}
	if string(got) != string(want) {
		t.Fatalf("the orders a keep-staged swap sends moved: its normal swap and changeover must send the same "+
			"orders. Find the change with go test ./engine -run TestKeepStagedWireGolden "+
			"-update-keep-staged-wire-golden and git diff %s; keep the regenerated file only for a named wire change",
			keepStagedWireGoldenPath)
	}
}
