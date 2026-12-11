package domain

import (
	"testing"

	"shingo/protocol"
)

// cell_picture_version_test.go — the token the poll carries instead of the
// picture, and the doors it has to move on: the page fetches the picture only
// when the token it holds stops matching, which is safe only if the token
// moves whenever the picture would. The node generation is an input here;
// store/processes/node_generation_drift_test.go holds its writers.

func versionInput() CellPictureVersionInput {
	return CellPictureVersionInput{
		StationID:       5,
		ProcessID:       1,
		ActiveStyleID:   7,
		NodeGeneration:  100,
		PlantGeneration: 200,
		Claims: []NodeClaim{
			{StyleID: 7, CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobotPressIndex,
				PayloadCode: "PART-A", PairedCoreNode: "PLN_02",
				InboundSource: "SMN_A", OutboundDestination: "SMN_B"},
			{StyleID: 7, CoreNodeName: "PLN_04", SwapMode: protocol.SwapModeTwoRobot,
				PayloadCode: "PART-B", InboundStaging: "PLN_05",
				InboundSource: "SMN_A", OutboundDestination: "SMN_B"},
			{StyleID: 9, CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				PayloadCode: "PART-C", InboundStaging: "PLN_02"},
		},
	}
}

// TestCellPictureVersion_IsStableOverTheSameFacts: two builds over the same facts have to agree,
// or every poll would send every board to fetch a picture nothing changed.
func TestCellPictureVersion_IsStableOverTheSameFacts(t *testing.T) {
	in := versionInput()
	if a, b := CellPictureVersion(in), CellPictureVersion(versionInput()); a != b {
		t.Fatalf("two builds over the same facts gave %q and %q; every poll would refetch", a, b)
	}
	if CellPictureVersion(in) == "" {
		t.Fatal("the version is empty; the page has nothing to compare")
	}
}

// TestCellPictureVersion_DoesNotDependOnClaimOrder: the claims arrive in Go
// map order (liveClaimsByStyle), so a version that hashed them in sequence
// would differ on every poll of an unchanged cell and every board would
// refetch its picture each poll.
func TestCellPictureVersion_DoesNotDependOnClaimOrder(t *testing.T) {
	in := versionInput()
	shuffled := versionInput()
	shuffled.Claims = []NodeClaim{in.Claims[2], in.Claims[0], in.Claims[1]}
	if a, b := CellPictureVersion(in), CellPictureVersion(shuffled); a != b {
		t.Errorf("the same claims in another order gave %q and %q", a, b)
	}
}

// TestCellPictureVersion_MovesOnEveryDoor: each door is a thing that changes
// the picture, and each has to change the string. They are named for the
// event an engineer would recognise, not for the field.
//
// Scar: the version is derived from the facts rather than announced on an
// event because the event stream has stalled in production: an SSE stall at
// Springfield killed its own refresh loop, and a board that waits for an
// announcement would have gone on drawing a stale cell.
func TestCellPictureVersion_MovesOnEveryDoor(t *testing.T) {
	base := CellPictureVersion(versionInput())

	for _, tc := range []struct {
		door  string
		apply func(*CellPictureVersionInput)
	}{
		{"a cutover — the running style changes", func(in *CellPictureVersionInput) {
			in.ActiveStyleID = 9
		}},
		{"a flow save moves a choreography", func(in *CellPictureVersionInput) {
			in.Claims[0].SwapMode = protocol.SwapModeSingleRobot
		}},
		{"a flow save moves a part onto another position", func(in *CellPictureVersionInput) {
			in.Claims[0].PayloadCode = "PART-Z"
		}},
		{"a flow save re-pairs a position", func(in *CellPictureVersionInput) {
			in.Claims[0].PairedCoreNode = "PLN_06"
		}},
		{"a flow save changes an inbound staging slot", func(in *CellPictureVersionInput) {
			in.Claims[1].InboundStaging = "PLN_06"
		}},
		{"a flow save changes an outbound staging slot", func(in *CellPictureVersionInput) {
			in.Claims[1].OutboundStaging = "PLN_07"
		}},
		{"a flow save changes the dock", func(in *CellPictureVersionInput) {
			in.Claims[0].OutboundDestination = "SMN_C"
		}},
		{"a save changes which robot refills an index press's back", func(in *CellPictureVersionInput) {
			in.Claims[0].RefillBy = protocol.RefillByOwnRobot
		}},
		{"a claim is deleted", func(in *CellPictureVersionInput) {
			in.Claims = in.Claims[:2]
		}},
		{"a claim is added", func(in *CellPictureVersionInput) {
			in.Claims = append(in.Claims, NodeClaim{
				StyleID: 7, CoreNodeName: "PLN_06", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-D"})
		}},
		{"a station's node list is set — process_nodes moved", func(in *CellPictureVersionInput) {
			in.NodeGeneration++
		}},
		{"a changeover start minted a position", func(in *CellPictureVersionInput) {
			in.NodeGeneration += 3
		}},
		{"the geometry cache was replaced", func(in *CellPictureVersionInput) {
			in.PlantGeneration++
		}},
		{"another station of the same cell", func(in *CellPictureVersionInput) {
			in.StationID = 6
		}},
	} {
		in := versionInput()
		tc.apply(&in)
		if got := CellPictureVersion(in); got == base {
			t.Errorf("%s: the version did not move (%q). Every board holding this string "+
				"goes on drawing the cell as it was, and nothing says so", tc.door, got)
		}
	}
}

// TestCellPictureVersion_TellsTwoStylesApart: a claim moved to another style
// is a different picture the moment either style runs, so the style id is part
// of each claim's contribution and two claims that differ only by style do
// not cancel out.
func TestCellPictureVersion_TellsTwoStylesApart(t *testing.T) {
	a := versionInput()
	b := versionInput()
	b.Claims[2].StyleID = 11
	if CellPictureVersion(a) == CellPictureVersion(b) {
		t.Error("moving a claim to another style left the version alone")
	}
}

// TestBackPositionNames_IsEveryPartnerSlotOfEveryLiveClaim: every position any
// live claim of the process names as a partner slot (paired, inbound or
// outbound staging), whichever style is running, and nothing else.
func TestBackPositionNames_IsEveryPartnerSlotOfEveryLiveClaim(t *testing.T) {
	got := BackPositionNames(versionInput().Claims)
	for _, want := range []string{"PLN_02", "PLN_05"} {
		if !got[want] {
			t.Errorf("%s is named as a partner slot and is not a back position: %v", want, got)
		}
	}
	// A FRONT POSITION IS NOT A BACK POSITION because it carries a claim. Only
	// the four partner FIELDS make one, which is what the caption means.
	for _, no := range []string{"PLN_01", "PLN_04", "SMN_A", "SMN_B"} {
		if got[no] {
			t.Errorf("%s is a claim's own position or its dock, not a partner slot: %v", no, got)
		}
	}
	if len(got) != 2 {
		t.Errorf("back positions = %v, want exactly PLN_02 and PLN_05", got)
	}
}

// TestBuildCellPicture_CarriesOnlyTheGroupsItsClaimsName: the picture carries
// the NGRP entries its claims name and no other: the dock strip's member line
// indexes the inbound source and the outbound destination only. The input
// holds two groups no claim names, so carrying the whole map shows.
func TestBuildCellPicture_CarriesOnlyTheGroupsItsClaimsName(t *testing.T) {
	claims := map[string]NodeClaim{
		"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
			InboundSource: "SMN_SOURCE", OutboundDestination: "SMN_DEST"},
	}
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes: []Node{
			{CoreNodeName: "PLN_01", Sequence: 1, Enabled: true, OperatorStationID: ptrInt64(5)},
		},
		Claims: claims,
		Groups: map[string][]string{
			"SMN_SOURCE": {"SMN_01", "SMN_02"},
			"SMN_DEST":   {"SMN_09"},
			"SMN_ELSE":   {"SMN_77"},
			"PLN_FAR":    {"PLN_99"},
		},
	})
	if len(pic.Groups) != 2 {
		t.Fatalf("the picture carries %d groups (%v); it names two", len(pic.Groups), pic.Groups)
	}
	if got := pic.Groups["SMN_SOURCE"]; len(got) != 2 {
		t.Errorf("the source group lost its members: %v", got)
	}
	if _, carried := pic.Groups["SMN_ELSE"]; carried {
		t.Error("a group no claim of this picture names is on the picture")
	}
}

func ptrInt64(v int64) *int64 { return &v }

// TestCellPictureVersion_MovesWhenTheKeyRouteDoes: the picture draws the key
// route (CellClaim.KeyRoute), so a waypoint added, dropped, reversed or
// cleared moves the version.
func TestCellPictureVersion_MovesWhenTheKeyRouteDoes(t *testing.T) {
	base := versionInput()
	base.Claims[0].KeyRoute = []string{"LM11", "LM13"}
	before := CellPictureVersion(base)

	for _, tc := range []struct {
		door  string
		route []string
	}{
		{"a waypoint was added", []string{"LM11", "LM13", "LM17"}},
		{"a waypoint was dropped", []string{"LM11"}},
		{"the route was REVERSED — a different drive", []string{"LM13", "LM11"}},
		{"the route was cleared", nil},
	} {
		in := versionInput()
		in.Claims[0].KeyRoute = tc.route
		if got := CellPictureVersion(in); got == before {
			t.Errorf("%s: the version did not move", tc.door)
		}
	}
}
