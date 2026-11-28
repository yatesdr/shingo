package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// seedSwapClaim builds a node + claim for a two-robot swap mode.
func seedSwapClaim(t *testing.T, db *store.DB, swapMode protocol.SwapMode) (nodeID int64, node *processes.Node, claim *processes.NodeClaim) {
	t.Helper()
	processID, err := db.CreateProcess("SUP-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PRESS", Code: "sup-press", Name: "PRESS", Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("SUP-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")
	// A paired back position for every mode that pairs. single_robot does
	// not: flowspec's row forbids paired_core_node there and the store
	// refuses it (D4), so the seed leaves it blank for that mode — nothing a
	// single_robot leg builds reads the pairing.
	paired := "INDEX-B"
	if swapMode == protocol.SwapModeSingleRobot {
		paired = ""
	}
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "PRESS",
		Role:                "produce",
		SwapMode:            swapMode,
		PayloadCode:         "WIDGET-A",
		UOPCapacity:         100,
		InboundSource:       "MARKET-EMPTIES",
		InboundStaging:      "IN-STAGING",
		OutboundStaging:     "OUT-STAGING",
		OutboundDestination: "MARKET",
		PairedCoreNode:      paired,
	})
	testutil.MustNoErr(t, err, "upsert claim")
	node, err = db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")
	claim = requestedClaimAtNode(db, node)
	if claim == nil {
		t.Fatal("claim not found — seed contract changed")
	}
	return nodeID, node, claim
}

// mkSwapLeg creates one leg of a swap pair with its steps.
func mkSwapLeg(t *testing.T, db *store.DB, nodeID int64, uuid string, steps []protocol.ComplexOrderStep, deliveryNode string) *storeorders.Order {
	t.Helper()
	stepsJSON, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal steps "+uuid)
	id, err := db.CreateOrder(uuid, orders.TypeComplex, &nodeID, false, 1, deliveryNode, "", "", protocol.Height{}, false, "WIDGET-A", "", "")
	testutil.MustNoErr(t, err, "create order "+uuid)
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(id, string(stepsJSON)), "steps "+uuid)
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "get order "+uuid)
	return o
}

// TestIsSupplyOrderInTwoRobotSwap_ClassifiesByPlacedBin pins the supply/evac
// classifier across both two-robot modes, flipped and not.
//
// The steps come from the REAL builders via BuildSwapDispatch — not from
// hand-written JSON: a fixture that restates what the builder produces can only
// ever pin what its author already believed. The classifier asks where a bin
// comes to rest (protocol.PlacesBinAt), never where the leg ends: a flipped R2
// sets the press's bin down and then fetches the back's, so it ends at the back.
//
// Each leg is stored with the delivery_node production would give it (leg A's
// derived value, blanked when auto-confirmed; leg B's always blank) — proving
// the classifier no longer depends on that column in either direction.
func TestIsSupplyOrderInTwoRobotSwap_ClassifiesByPlacedBin(t *testing.T) {
	cases := []struct {
		name       string
		mode       protocol.SwapMode
		flipped    bool // "" = 2-position press-index
		legB       bool // false = leg A (two_robot supply / press-index R1)
		wantSupply bool
		why        string
	}{
		{
			name:       "two_robot A delivers the fresh bin to the press",
			mode:       protocol.SwapModeTwoRobot,
			wantSupply: true,
			why:        "A ends dropoff(PRESS) and never picks it back up — it IS the supply leg",
		},
		{
			name:       "two_robot B carries the spent bin away",
			mode:       protocol.SwapModeTwoRobot,
			legB:       true,
			wantSupply: false,
			why:        "B picks up FROM the press and drops at the market — evac",
		},
		{
			name:       "press-index 2-pos R1 clears the press and stages an empty at the index",
			mode:       protocol.SwapModeTwoRobotPressIndex,
			wantSupply: false,
			why:        "R1 lifts the spent bin OFF the press — it is the EVAC, whatever delivery_node says",
		},
		{
			name:       "press-index 2-pos R2 sets a bin on the press",
			mode:       protocol.SwapModeTwoRobotPressIndex,
			legB:       true,
			wantSupply: true,
			why:        "R2 indexes the staged bin onto the press — it IS the supply leg",
		},
		// ── THE FLIP DOES NOT MOVE THE ROLES ──────────────────────────────
		//
		// R1 still lifts the bin off the press and R2 still puts one on it;
		// what changes is which of them fetches the replacement. If the flip
		// ever DID move the roles, Core would wipe the manifest of the bin it
		// had just supplied — the ALN_002 shape — so the classifier's answer
		// under the flip is pinned rather than assumed to follow.
		{
			name:       "press-index FLIPPED 2-pos R1 clears the press and stops",
			mode:       protocol.SwapModeTwoRobotPressIndex,
			flipped:    true,
			wantSupply: false,
			why:        "R1 is evac-only under the flip — no supermarket trip, still the evac",
		},
		{
			name:       "press-index FLIPPED 2-pos R2 sets a bin on the press, then refills the index",
			mode:       protocol.SwapModeTwoRobotPressIndex,
			legB:       true,
			flipped:    true,
			wantSupply: true,
			why:        "R2 indexes onto the press AND fetches the replacement; its dropoff(PRESS) has no later pickup(PRESS), so the press bin stays — supply",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testEngineDB(t)
			nodeID, node, claim := seedSwapClaim(t, db, tc.mode)
			if tc.flipped {
				claim.RefillBy = protocol.RefillByIndexRobot
			}
			eng := testEngine(t, db)

			// The steps a real dispatch would issue, for this exact claim.
			disp, err := BuildSwapDispatch(node, claim)
			testutil.MustNoErr(t, err, "build swap dispatch")

			steps, deliveryNode := disp.steps(0), disp.Orders[0].DeliveryNode
			if disp.Orders[0].AutoConfirm {
				deliveryNode = "" // dispatchComplexLeg blanks it for auto-confirm legs
			}
			if tc.legB {
				// Leg B's delivery_node is blank at every call site AND blanked
				// again because it auto-confirms — no value can ever identify it.
				steps, deliveryNode = disp.steps(1), ""
			}
			if len(steps) == 0 {
				t.Fatal("builder produced no steps — claim seed is missing a required field")
			}

			leg := mkSwapLeg(t, db, nodeID, "uuid-leg", steps, deliveryNode)
			sibling := mkSwapLeg(t, db, nodeID, "uuid-sibling",
				[]protocol.ComplexOrderStep{{Action: protocol.ActionDropoff, Node: "NOWHERE"}}, "")
			testutil.MustNoErr(t, db.LinkOrderSiblings(leg.ID, sibling.ID), "link siblings")
			leg, _ = db.GetOrder(leg.ID)

			got, err := eng.isSupplyLeg(nil, leg, node, claim)
			testutil.MustNoErr(t, err, "classify leg")
			if got != tc.wantSupply {
				t.Errorf("isSupply = %v, want %v — %s\nsteps: %v", got, tc.wantSupply, tc.why, steps)
			}
		})
	}
}

// A leg with no sibling is not part of a swap pair and must never classify as supply.
func TestIsSupplyOrderInTwoRobotSwap_RequiresSibling(t *testing.T) {
	db := testEngineDB(t)
	nodeID, node, claim := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	eng := testEngine(t, db)

	lone := mkSwapLeg(t, db, nodeID, "uuid-lone", []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "INDEX-B"},
		{Action: protocol.ActionDropoff, Node: "PRESS"},
	}, "PRESS")
	got, err := eng.isSupplyLeg(nil, lone, node, claim)
	testutil.MustNoErr(t, err, "classify lone leg")
	if got {
		t.Error("a leg with no sibling classified as supply — the swap pair is the precondition")
	}
}

// An unreadable leg is REFUSED, not guessed. Returning false here would mean
// "evac", which is the branch that clears the bin's manifest — the ALN_002 wipe.
func TestIsSupplyOrderInTwoRobotSwap_UnreadableStepsError(t *testing.T) {
	db := testEngineDB(t)
	nodeID, node, claim := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	eng := testEngine(t, db)

	leg := mkSwapLeg(t, db, nodeID, "uuid-broken", []protocol.ComplexOrderStep{
		{Action: protocol.ActionDropoff, Node: "PRESS"},
	}, "")
	sibling := mkSwapLeg(t, db, nodeID, "uuid-broken-sib", []protocol.ComplexOrderStep{
		{Action: protocol.ActionDropoff, Node: "NOWHERE"},
	}, "")
	testutil.MustNoErr(t, db.LinkOrderSiblings(leg.ID, sibling.ID), "link siblings")
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(leg.ID, `{"not":"a step list"}`), "corrupt steps")
	leg, _ = db.GetOrder(leg.ID)

	if _, err := eng.isSupplyLeg(nil, leg, node, claim); err == nil {
		t.Error("undecodable steps classified silently — an unclassifiable leg must refuse, not guess evac")
	}
}
