package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
)

// cell_staging_test.go — a staging slot is drawn, and it is not a position:
// it rides its own list (CellPicture.Staging), so no reader of Positions has
// to guard against claiming a supermarket lane as a cell position, a write
// the store refuses (ErrRoutingNodeIsPosition) only for a routing row.

func stagingNodes(names ...string) []Node {
	out := make([]Node, 0, len(names))
	for i, n := range names {
		id := int64(5)
		out = append(out, Node{
			CoreNodeName: n, Sequence: i + 1, Enabled: true, OperatorStationID: &id,
		})
	}
	return out
}

// TestBuildCellPicture_StagingTheRunningFlowNames: on the board's own picture
// the staging list is the names the active claims park at, and none of them
// is a position.
func TestBuildCellPicture_StagingTheRunningFlowNames(t *testing.T) {
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("PLN_01", "PLN_04"),
		Claims: map[string]NodeClaim{
			"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				InboundStaging: "SLN_07"},
			"PLN_04": {CoreNodeName: "PLN_04", SwapMode: protocol.SwapModeSingleRobot,
				InboundStaging: "SLN_08", OutboundStaging: "SLN_09"},
		},
	})
	if len(pic.Staging) != 3 {
		t.Fatalf("%d staging cards, want three: %+v", len(pic.Staging), pic.Staging)
	}
	by := map[string]CellStaging{}
	for _, s := range pic.Staging {
		by[s.CoreNodeName] = s
	}
	if s := by["SLN_07"]; s.PartnerOf != "PLN_01" || s.Field != "inbound_staging" {
		t.Errorf("SLN_07 = %+v, want inbound_staging for PLN_01", s)
	}
	if s := by["SLN_09"]; s.PartnerOf != "PLN_04" || s.Field != "outbound_staging" {
		t.Errorf("SLN_09 = %+v, want outbound_staging for PLN_04", s)
	}
	// AND NONE OF THEM IS A POSITION. This is the whole rule.
	for _, p := range pic.Positions {
		if p.CoreNodeName == "SLN_07" || p.CoreNodeName == "SLN_08" || p.CoreNodeName == "SLN_09" {
			t.Errorf("%s is drawn as a position; a staging lane is not a position an operator may claim",
				p.CoreNodeName)
		}
	}
}

// TestBuildCellPicture_AStagingNodeThatIsAPositionStaysOne: a press that parks
// on its own back slots (PLN_02 and PLN_05 are process_nodes rows of the cell
// and the staging fields of its claims) keeps those cards as positions, not
// moved, duplicated or turned into staging cards.
func TestBuildCellPicture_AStagingNodeThatIsAPositionStaysOne(t *testing.T) {
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("PLN_01", "PLN_02"),
		Claims: map[string]NodeClaim{
			"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				InboundStaging: "PLN_02"},
		},
	})
	if len(pic.Staging) != 0 {
		t.Errorf("PLN_02 is a position of this cell and was also drawn as a staging card: %+v", pic.Staging)
	}
	p := cellPositionNamed(pic, "PLN_02")
	if p == nil || p.PartnerKind != "staging" || p.PartnerOf != "PLN_01" {
		t.Errorf("PLN_02 = %+v, want the position it always was, captioned as PLN_01's staging slot", p)
	}
}

// TestBuildCellPicture_OfferedStagingHasNoPartner: the composer's picture
// offers what the cell could park at, the process's enabled staging-role
// routing nodes, whether or not the running flow names them. An offered card
// carries no partner: nothing uses it yet.
func TestBuildCellPicture_OfferedStagingHasNoPartner(t *testing.T) {
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("PLN_01"),
		Claims: map[string]NodeClaim{
			"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				InboundStaging: "SLN_07"},
		},
		StagingOffers: []string{"SLN_07", "SLN_08"},
	})
	if len(pic.Staging) != 2 {
		t.Fatalf("%d staging cards, want the used one and the offered one: %+v", len(pic.Staging), pic.Staging)
	}
	by := map[string]CellStaging{}
	for _, s := range pic.Staging {
		by[s.CoreNodeName] = s
	}
	if s := by["SLN_07"]; s.PartnerOf != "PLN_01" {
		t.Errorf("SLN_07 is in the running flow and lost its partner: %+v", s)
	}
	if s, ok := by["SLN_08"]; !ok || s.PartnerOf != "" || s.Field != "" {
		t.Errorf("SLN_08 = %+v, want an offered card with no partner", s)
	}
	// An offer that is a position is not an offer either: the routing set and
	// the nodes are written at different times.
	for _, s := range pic.Staging {
		if cellPositionNamed(pic, s.CoreNodeName) != nil {
			t.Errorf("%s is both a position and a staging card", s.CoreNodeName)
		}
	}
}

// TestBuildCellPicture_UnplacedStagingDoesNotFlipTheCellToSchematic: staging
// is placed by the position join rule (the GeneralLocation point of that
// name); a lane the map does not carry is drawn in the band without
// coordinates and does not drag the cell into the schematic.
func TestBuildCellPicture_UnplacedStagingDoesNotFlipTheCellToSchematic(t *testing.T) {
	geom := twoPointScene(t)
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("PLN_01", "PLN_04"),
		Claims: map[string]NodeClaim{
			"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				InboundStaging: "SLN_NOWHERE"},
		},
		Geometry: geom,
	})
	if !pic.Geometry {
		t.Error("a staging lane the map does not place flipped the whole cell to the schematic; " +
			"Geometry is about the POSITIONS, which are all placed here")
	}
	if len(pic.Staging) != 1 || pic.Staging[0].X != nil {
		t.Errorf("staging = %+v, want one card with no coordinates", pic.Staging)
	}
}

func cellPositionNamed(pic *CellPicture, name string) *CellPosition {
	for i := range pic.Positions {
		if pic.Positions[i].CoreNodeName == name {
			return &pic.Positions[i]
		}
	}
	return nil
}

func twoPointScene(t *testing.T) *SceneGeometry {
	t.Helper()
	at := func(v float64) *float64 { return &v }
	g, err := NewSceneGeometry("staging-scene", []protocol.ScenePointInfo{
		{InstanceName: "PLN_01", ClassName: "GeneralLocation", PosX: at(1), PosY: at(1)},
		{InstanceName: "PLN_04", ClassName: "GeneralLocation", PosX: at(2), PosY: at(1)},
		{InstanceName: "LM100", ClassName: "LocationMark", PosX: at(1.5), PosY: at(1.4)},
	}, []protocol.SceneEdgeInfo{
		{From: "PLN_01", To: "LM100", FromX: at(1), FromY: at(1), ToX: at(1.5), ToY: at(1.4)},
		{From: "LM100", To: "PLN_04", FromX: at(1.5), FromY: at(1.4), ToX: at(2), ToY: at(1)},
	})
	if err != nil {
		t.Fatalf("scene: %v", err)
	}
	return g
}

// TestBuildCellPicture_CarriesTheKeyRouteAndNoCoordinates: the route strip is
// drawn from the claim's own key_route, by name, in order and direction, so
// the picture carries the route and no map coordinate. Asserted here because
// the JS can only draw what this hands it.
func TestBuildCellPicture_CarriesTheKeyRouteAndNoCoordinates(t *testing.T) {
	at := func(v float64) *float64 { return &v }
	g, err := NewSceneGeometry("no-lm-scene", []protocol.ScenePointInfo{
		{InstanceName: "PLN_01", ClassName: "GeneralLocation", PosX: at(10), PosY: at(10)},
		{InstanceName: "LM_NEAR", ClassName: "LocationMark", PosX: at(11), PosY: at(11)},
	}, []protocol.SceneEdgeInfo{
		{From: "PLN_01", To: "LM_NEAR", FromX: at(10), FromY: at(10), ToX: at(11), ToY: at(11)},
	})
	if err != nil {
		t.Fatalf("scene: %v", err)
	}
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("PLN_01"),
		Claims: map[string]NodeClaim{
			"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot,
				InboundStaging: "SLN_07", KeyRoute: []string{"LM_A", "LM_B"}},
		},
		Geometry: g,
	})
	pos := cellPositionNamed(pic, "PLN_01")
	if pos == nil || pos.Claim == nil {
		t.Fatalf("PLN_01 = %+v", pos)
	}
	if got := pos.Claim.KeyRoute; len(got) != 2 || got[0] != "LM_A" || got[1] != "LM_B" {
		t.Errorf("key route = %v, want [LM_A LM_B] IN ORDER — the order is the route", got)
	}
	// AND NOT A COORDINATE ANYWHERE. Asserted on the serialised form, because
	// what matters is what crosses the wire to a Pi-served HMI.
	raw, err := json.Marshal(pic)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, gone := range []string{`"lms"`, "LM_NEAR"} {
		if strings.Contains(string(raw), gone) {
			t.Errorf("the picture carries %s; LM geography is the plant map's (the desktop's Map, "+
				"the robot panel's /scene), not the picture's", gone)
		}
	}
}

// ── a lane two flows share ───────────────────────────────────────────────────

// TestBuildCellPicture_ASharedLaneIsCaptionedInPictureOrder: two flows parking
// at one lane are captioned for the first position in the picture on every
// read; the claims arrive from a map, whose order changes between reads.
func TestBuildCellPicture_ASharedLaneIsCaptionedInPictureOrder(t *testing.T) {
	for i := 0; i < 50; i++ {
		pic := BuildCellPicture(CellPictureInput{
			StationID: 5,
			Nodes:     stagingNodes("PLN_01", "PLN_02", "PLN_03", "PLN_04"),
			Claims: map[string]NodeClaim{
				"PLN_01": {CoreNodeName: "PLN_01", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_07"},
				"PLN_02": {CoreNodeName: "PLN_02", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_07"},
				"PLN_03": {CoreNodeName: "PLN_03", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_07"},
				"PLN_04": {CoreNodeName: "PLN_04", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_07"},
			},
		})
		if len(pic.Staging) != 1 || pic.Staging[0].PartnerOf != "PLN_01" {
			t.Fatalf("read %d: staging %+v, want one SLN_07 card for PLN_01", i, pic.Staging)
		}
	}
}

// TestBuildCellPicture_ALaneNamesEverySpotItServes: the relation picture
// centres a lane under the spots whose running claims stage at it, in or
// out, all of them, in picture order; PartnerOf keeps its first claim.
// Asserted on the wire, where the picture lane reads it.
func TestBuildCellPicture_ALaneNamesEverySpotItServes(t *testing.T) {
	pic := BuildCellPicture(CellPictureInput{
		StationID: 5,
		Nodes:     stagingNodes("ALN_011", "ALN_012", "ALN_013", "ALN_014"),
		Claims: map[string]NodeClaim{
			"ALN_011": {CoreNodeName: "ALN_011", SwapMode: protocol.SwapModeSingleRobot, InboundStaging: "SLN_010", OutboundStaging: "SLN_010"},
			"ALN_012": {CoreNodeName: "ALN_012", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_010"},
			"ALN_013": {CoreNodeName: "ALN_013", SwapMode: protocol.SwapModeSingleRobot, InboundStaging: "SLN_011", OutboundStaging: "SLN_010"},
			"ALN_014": {CoreNodeName: "ALN_014", SwapMode: protocol.SwapModeTwoRobot, InboundStaging: "SLN_011"},
		},
		StagingOffers: []string{"SLN_012"},
	})
	raw, err := json.Marshal(pic.Staging)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var cards []map[string]any
	if err := json.Unmarshal(raw, &cards); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[string]string{}
	for _, c := range cards {
		got[c["core_node_name"].(string)] = fmt.Sprint(c["serves"], " ", c["partner_of"])
	}
	want := map[string]string{
		"SLN_010": "[ALN_011 ALN_012 ALN_013] ALN_011",
		"SLN_011": "[ALN_013 ALN_014] ALN_013",
		"SLN_012": "<nil> <nil>",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("staging serves = %v, want %v", got, want)
	}
}
