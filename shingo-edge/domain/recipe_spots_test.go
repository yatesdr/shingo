package domain

import (
	"reflect"
	"testing"

	"shingo/protocol"
)

// recipe_spots_test.go — what Press 6 cannot show: two moves each legal alone
// that together pair a press with an on-deck spot no recipe set up. Press 6's
// own shape is pinned through the router and the HMI
// (www/handlers_flow_spots_test.go, composer-modal.test.js).

func deckCell(head, deck string) FlowCell {
	return FlowCell{CoreNodeName: head, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PairedCoreNode: deck}
}

func TestRecipeSpots_TwoLegalMovesThatMakeAnUnknownPairingAreRefused(t *testing.T) {
	t.Parallel()
	station := int64(1)
	var positions []Node
	for i, n := range []string{"P1", "P2", "P3", "D1", "D2"} {
		positions = append(positions, Node{CoreNodeName: n, Sequence: i + 1, OperatorStationID: &station})
	}
	recipe := []FlowCell{deckCell("P1", "D1")}
	rules := SpotRules{Positions: positions, Enabled: [][]FlowCell{
		recipe,
		{deckCell("P2", "D1")}, // P2 runs with the same deck
		{deckCell("P1", "D2")}, // P1 may take D2 as its deck
	}}
	got := map[string]RecipeSpot{}
	for _, s := range RecipeSpots(recipe, nil, nil, rules) {
		got[s.Node] = s
	}
	want := map[string]RecipeSpot{
		"P1": {Node: "P1", Job: SpotJobSpot, Targets: []string{"P1", "P2"}},
		"D1": {Node: "D1", Job: SpotJobOnDeck, Of: "P1", Targets: []string{"D1", "D2"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spots = %+v, want %+v", got, want)
	}

	for _, tc := range []struct {
		moves map[string]string
		says  string
	}{
		{map[string]string{"D1": "P3"}, "P3 is not an on-deck spot your recipes set up for P1 — an engineer adds one on the desktop"},
		// Each alone is a target; together they pair P2 with D2, which no
		// recipe does (D2 of DECISIONS-spots-v0).
		{map[string]string{"P1": "P2", "D1": "D2"}, "P2 and D2 are not a pairing your recipes set up — an engineer adds one on the desktop"},
	} {
		err := RefuseSpotMoves(recipe, nil, nil, rules, tc.moves)
		if err == nil || err.Error() != tc.says {
			t.Errorf("%v: %v, want %q", tc.moves, err, tc.says)
		}
	}
	for _, ok := range []map[string]string{{"P1": "P2"}, {"D1": "D2"}} {
		if err := RefuseSpotMoves(recipe, nil, nil, rules, ok); err != nil {
			t.Errorf("%v refused: %v", ok, err)
		}
	}
	// The pre-fill obeys the same rule: the pair the server would refuse is
	// not suggested.
	if got := LegalSpotMoves(recipe, nil, nil, rules, map[string]string{"P1": "P2", "D1": "D2"}); got != nil {
		t.Errorf("pre-fill = %v, want none", got)
	}
}

// TestRecipeSpots_ALaneNothingReadsIsNoPlace pins the owner's seventh answers,
// A1, on the HMI composer's Spots step: a staging shows only where the type's
// own swap reads it. So a 1-Robot Swap's two and a 2-Robot Swap's inbound
// staging are lane places on the card; an Index Swap's and a Sequential A/B's
// inbound staging (read by a tool change alone, picked in the Advanced
// sheet's Tool change block) and every outbound staging but a 1-Robot Swap's
// (read by the carry-over alone, which no minted style has) are not. Hidden,
// never cleared: the server still knows the place and takes a move of it, as
// a group's spot carries it along.
func TestRecipeSpots_ALaneNothingReadsIsNoPlace(t *testing.T) {
	t.Parallel()
	station := int64(1)
	var positions []Node
	for i, n := range []string{"P1", "D1", "P2", "P3", "P4"} {
		positions = append(positions, Node{CoreNodeName: n, Sequence: i + 1, OperatorStationID: &station})
	}
	ix := deckCell("P1", "D1")
	ix.InboundStaging, ix.OutboundStaging = "L1", "L2"
	cell := func(node string, mode protocol.SwapMode, in, out string) FlowCell {
		return FlowCell{CoreNodeName: node, Role: protocol.ClaimRoleConsume, SwapMode: mode, InboundStaging: in, OutboundStaging: out}
	}
	recipe := []FlowCell{ix, cell("P2", protocol.SwapModeSingleRobot, "L3", "L4"),
		cell("P3", protocol.SwapModeSequential, "L5", "L6"), cell("P4", protocol.SwapModeTwoRobot, "L7", "L8")}
	rules := SpotRules{Positions: positions, Lanes: []string{"L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9"}}
	var lanes []string
	for _, s := range RecipeSpots(recipe, nil, nil, rules) {
		if s.Job == SpotJobLane {
			lanes = append(lanes, s.Node)
		}
	}
	if want := []string{"L3", "L4", "L7"}; !reflect.DeepEqual(lanes, want) {
		t.Errorf("the card's lanes are %v, want %v: L1, L2, L5, L6 and L8 are read by no swap a minted style runs", lanes, want)
	}
	for _, hidden := range []string{"L1", "L2", "L5"} {
		if err := RefuseSpotMoves(recipe, nil, nil, rules, map[string]string{hidden: hidden}); err != nil {
			t.Errorf("the server no longer knows the hidden place %s: %v", hidden, err)
		}
	}
}
