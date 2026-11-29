//go:build shots

package www

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// fixture_shots_test.go — the shots beside the mock (PROMPT-lead-recipe-
// groups, "Shots, beside the mock"), over SYNTHETIC cells written here.
//
// THE CELLS ARE INVENTED, IN THE REAL ONES' SHAPES. Round coordinates off an
// invented origin (the picture lane's geometry pins use the same numbers):
// Press 6's three columns of press spots (two 0.35 m apart, one across the
// press) in three rows 0.4 m apart with an on-deck spot beyond each end; the
// Hopkinsville press's two mirrored halves with their decks 0.15 m off the
// back line; a weld line of three that drifts 0.3 m. Node names are Press 6's
// where the cell is Press 6's shape, as v0's committed fixture names them; no
// coordinate of a plant is here.
//
// The same machinery as the real cells (seedRealCell, the drivers, shotProbe,
// INDEX.md), and two more things:
//
//   - the HMI's Which recipe and Go screens, and the desktop draft's states
//     (no focus, a group hovered, a row clicked, the Advanced sheet in group
//     scope, "On the floor") through the desktop lane's one-shot hash entries.
//     A state whose entry or marker this tree does not have yet is shot as
//     <state>-TODO.png and named in INDEX.md, not failed;
//   - plant A's board flow panel before and after: the u4- PNGs
//     TestComposerShots writes, from a run at the base and a run at this tree
//     (SPOTS_U4_BASE, SPOTS_U4_TIP), compared pixel for pixel. A cell the
//     scope gate leaves on today's picture must be identical, or this fails.
//
// Run through scripts/real-cell-shots.sh --fixtures, which sets:
//
//	SPOTS_FIXTURES_OUT   the folder for the PNGs and INDEX.md (created)
//	SPOTS_U4_BASE        a composer-shots folder from the base tree (optional)
//	SPOTS_U4_TIP         a composer-shots folder from this tree (optional)
//	SPOTS_U4_BASE_TREE   the base's name, for INDEX.md
//	SPOTS_SHOTS_TREE     this tree's, for INDEX.md
func TestFixtureShots(t *testing.T) {
	out := os.Getenv("SPOTS_FIXTURES_OUT")
	if out == "" {
		t.Skip("SPOTS_FIXTURES_OUT not set; run scripts/real-cell-shots.sh --fixtures")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}
	checkShotProbe(t, chrome, out)
	checkShotStill(t, chrome)
	var rows []cellRow
	for _, fx := range fixtureCells() {
		row := cellRow{title: fx.title, cell: fx.cell, modes: fx.cell.modes(), recipe: true,
			gateRelation: fx.cell.changeover(), recipeLines: fx.recipeLines, notes: fx.notes}
		t.Run(fx.key, func(t *testing.T) {
			sc := seedRealCell(t, fx.cell, fx.opts, mountRealCellDriver)
			row.grouped = sc.grouped
			cr := chromeRun{t: t, chrome: chrome, out: out}
			for _, s := range fx.shots(t, sc, fx.cell) {
				row.shots = append(row.shots, cr.measured(sc.srv.URL, fx.key+"-", s))
			}
			checkStill(t, row.shots)
		})
		rows = append(rows, row)
	}
	u4 := plantAU4(t, out)
	var also []string
	for _, r := range u4 {
		also = append(also, r.base, r.tip)
	}
	md := fixtureIndex(rows, u4, staleShots(t, out, rows, also...))
	if err := os.WriteFile(filepath.Join(out, "INDEX.md"), []byte(md), 0o644); err != nil {
		t.Fatalf("write INDEX.md: %v", err)
	}
	t.Logf("wrote %s", filepath.Join(out, "INDEX.md"))
}

// ── the cells ──────────────────────────────────────────────────────────────

// fixtureCell is one synthetic cell: how it is seeded and what is shot.
type fixtureCell struct {
	key         string // the PNGs' prefix
	title       string // its INDEX.md heading
	cell        realCell
	opts        seedOpts
	recipeLines []string
	notes       []string
	shots       func(t *testing.T, sc seededCell, c realCell) []shotSpec
}

// The invented origin, in metres; every coordinate below is off it.
const fxX0, fxY0 = 100.0, 200.0

// fxAt is a position at (x, y) off the origin, bound to station (0: none).
func fxAt(name string, seq int, x, y float64, station int64, claim *domain.CellClaim) domain.CellPosition {
	px, py := fxX0+x, fxY0+y
	return domain.CellPosition{CoreNodeName: name, Sequence: seq, X: &px, Y: &py, Kind: "front",
		StationID: station, Claim: claim}
}

func fxBack(p domain.CellPosition) domain.CellPosition { p.Kind = "back"; return p }

// fxOffMap is the position with no point on the plant map.
func fxOffMap(p domain.CellPosition) domain.CellPosition { p.X, p.Y = nil, nil; return p }

func fxLane(name string, x, y float64) domain.CellStaging {
	px, py := fxX0+x, fxY0+y
	return domain.CellStaging{CoreNodeName: name, X: &px, Y: &py}
}

func fxIndex(deck, from, to string) *domain.CellClaim {
	return &domain.CellClaim{SwapMode: string(protocol.SwapModeTwoRobotPressIndex), PairedCoreNode: deck,
		InboundSource: from, OutboundDestination: to}
}

func fxSwap(lane, from, to string) *domain.CellClaim {
	return &domain.CellClaim{SwapMode: string(protocol.SwapModeTwoRobot), InboundStaging: lane,
		InboundSource: from, OutboundDestination: to}
}

// fxOne is a 1‑Robot Swap position: in and park its two stagings, both blank
// for No staging (brief M answer 2).
func fxOne(in, park, from, to string) *domain.CellClaim {
	return &domain.CellClaim{SwapMode: string(protocol.SwapModeSingleRobot), InboundStaging: in, OutboundStaging: park,
		InboundSource: from, OutboundDestination: to}
}

// fxSeq is a Sequential A/B position: partner names its pair, blank a one-node
// line (final brief 2b).
func fxSeq(partner, from, to string) *domain.CellClaim {
	return &domain.CellClaim{SwapMode: string(protocol.SwapModeSequential), PairedCoreNode: partner,
		InboundSource: from, OutboundDestination: to}
}

// fxCell is a synthetic station 1 whose pull is itself.
func fxCell(code string, positions []domain.CellPosition, staging []domain.CellStaging, groups map[string][]string) realCell {
	pic := domain.CellPicture{Positions: positions, Staging: staging, Groups: groups, Geometry: true}
	for _, p := range positions {
		pic.Geometry = pic.Geometry && p.X != nil
	}
	return realCell{plant: "fx", station: 1, code: code, pic: pic,
		pull: &cellPull{Plant: "fx", Cells: map[int64]domain.CellPicture{1: pic}, StationIDs: true}}
}

func fxNames(names ...string) func(int64) string {
	return func(id int64) string {
		if int(id) >= 1 && int(id) <= len(names) {
			return names[id-1]
		}
		return fmt.Sprintf("Station %d", id)
	}
}

// press6Positions is the Press-6 shape with Press 6's node names: the middle
// row's outer spots (PLN_010, PLN_012) indexed from the decks at each end, as
// the plant runs it; the unloader's ULN_002 and ULN_005 another station's,
// far off.
func press6Positions() ([]domain.CellPosition, []domain.CellPosition) {
	const in = "Press Buffer Zone"
	return []domain.CellPosition{
			fxBack(fxAt("PLN_005", 1, 0, 0.55, 1, nil)),
			fxAt("PLN_006", 2, 0.6, 0, 1, nil),
			fxAt("PLN_007", 3, 3.5, 0, 1, nil),
			fxBack(fxAt("PLN_008", 4, 4.5, 0.6, 1, nil)),
			fxAt("PLN_009", 5, 0.95, 0, 1, nil),
			fxAt("PLN_010", 6, 0.6, 0.4, 1, fxIndex("PLN_005", in, "ULN_002")),
			fxAt("PLN_011", 7, 0.95, 0.4, 1, nil),
			fxAt("PLN_012", 8, 3.5, 0.4, 1, fxIndex("PLN_008", in, "ULN_005")),
			fxAt("PLN_013", 9, 0.6, 0.8, 1, nil),
			fxAt("PLN_015", 10, 3.5, 0.8, 1, nil),
			fxAt("PLN_014", 11, 0.95, 0.8, 1, nil),
		}, []domain.CellPosition{
			fxAt("ULN_002", 12, 60, 30, 2, nil),
			fxAt("ULN_005", 13, 62, 30, 2, nil),
		}
}

var press6DockGroups = map[string][]string{"Press Buffer Zone": {"SMN_B01", "SMN_B02", "SMN_B03", "SMN_B04"}}

const press6RecipeLine = "\"Two spot press index\" as SYNTH-round2 §2 writes it (PLN_006←PLN_005 → ULN_002, " +
	"PLN_007←PLN_008 → ULN_005, in from Press Buffer Zone), groups Left Hand and Right Hand, the running claims' " +
	"provenance on it: the card pre-fills PLN_006 → PLN_010 and PLN_007 → PLN_012"

// The draft states' markers: a state counts as reached when the page shows
// its marker, in the words the desktop's group editor draws.
const (
	draftCardsMarker = "Add a line spot"   // the group cards (SYNTH row 9's chip)
	draftFloorMarker = "Left Hand runs on" // the "On the floor" block (SYNTH row 10)
)

func fixtureCells() []fixtureCell {
	press, unloader := press6Positions()
	offMap := slices.Clone(press)
	for i := range offMap {
		if offMap[i].CoreNodeName == "PLN_008" {
			offMap[i] = fxOffMap(offMap[i])
		}
	}
	const (
		hkIn, hkOut = "Supermarket Empty Totes", "Supermarket Area"
	)
	hk := []domain.CellPosition{
		fxBack(fxAt("PLN_05", 1, 0, 0.15, 0, nil)),
		fxAt("PLN_01", 2, 5.0, 0, 1, nil),
		fxAt("PLN_03", 3, 4.5, 1.3, 1, fxSwap("PLN_02", hkIn, hkOut)),
		fxBack(fxAt("PLN_02", 4, 7.5, 0.15, 0, nil)),
		fxAt("PLN_04", 5, 2.5, 0, 1, nil),
		fxAt("PLN_06", 6, 3.0, 1.3, 1, fxSwap("PLN_05", hkIn, hkOut)),
	}
	hkCell := func(head, deck string, mode protocol.SwapMode) domain.FlowCell {
		c := domain.FlowCell{CoreNodeName: head, Role: protocol.ClaimRoleProduce, SwapMode: mode,
			InboundSource: hkIn, OutboundDestination: hkOut}
		if mode == protocol.SwapModeTwoRobotPressIndex {
			c.PairedCoreNode = deck
		} else {
			c.InboundStaging = deck
		}
		return c
	}
	weld := []domain.CellPosition{
		fxAt("ALN_01", 1, 0, 0, 1, fxSwap("SLN_01", "SMN_W01", "SMN_W01")),
		fxAt("ALN_02", 2, 2.5, 0.15, 1, fxSwap("SLN_02", "SMN_W02", "SMN_W02")),
		fxAt("ALN_03", 3, 5.0, 0.3, 1, fxSwap("SLN_02", "SMN_W03", "SMN_W03")),
	}
	grouped := recipeSeed{name: press6RecipeName, json: press6Recipe, stamp: true}
	// A CONSUME LINE WITH A ONE-NODE SEQUENTIAL A/B POSITION (final brief 2d):
	// SYN-CL-01 runs Sequential A/B with no partner, beside an A/B pair and a
	// 2‑Robot Swap; SYN-CL-05 is a free back position the partner pick offers.
	// A line 1.5 m a spot, invented. The fresh line has the same shape and no
	// flow yet, for Setup's First style.
	const clIn, clOut = "SYN-MKT-IN", "SYN-MKT-OUT"
	consumeLine := []domain.CellPosition{
		fxAt("SYN-CL-01", 1, 0, 0, 1, fxSeq("", clIn, clOut)),
		fxAt("SYN-CL-02", 2, 1.5, 0, 1, fxSeq("SYN-CL-03", clIn, clOut)),
		fxAt("SYN-CL-03", 3, 3.0, 0, 1, fxSeq("SYN-CL-02", clIn, clOut)),
		fxAt("SYN-CL-04", 4, 4.5, 0, 1, fxSwap("SYN-SLN-04", clIn, clOut)),
		fxBack(fxAt("SYN-CL-05", 5, 6.0, 1.2, 0, nil)),
	}
	freshLine := []domain.CellPosition{
		fxAt("SYN-FS-01", 1, 0, 0, 1, nil),
		fxAt("SYN-FS-02", 2, 1.5, 0, 1, nil),
		fxBack(fxAt("SYN-FS-03", 3, 3.0, 1.2, 0, nil)),
	}
	consume := func(string, string) protocol.ClaimRole { return protocol.ClaimRoleConsume }
	// THE TWO-ROBOT LINE THROUGH ITS HOME (brief G C): how a person sets up a
	// 2‑Robot Swap with no staging. SYN-HL-01 runs it the way the screen allows
	// at 9c282051, its home SYN-HOME-01 named as its source, its inbound
	// staging and its destination; SYN-HL-02 is a 2‑Robot Swap from one node
	// that stages at a lane; SYN-HL-03 one from a group (SYN-HL-MKT) that
	// stages at a lane too. A line 1.5 m a spot, invented. The fresh lines have one
	// position and no flow yet, for Setup's First style: the home in every box,
	// and the home in the inbound and outbound boxes only.
	const hlHome, hlHome2, hlMkt = "SYN-HOME-01", "SYN-HOME-02", "SYN-HL-MKT"
	homeLine := []domain.CellPosition{
		fxAt("SYN-HL-01", 1, 0, 0, 1, fxSwap(hlHome, hlHome, hlHome)),
		fxAt("SYN-HL-02", 2, 1.5, 0, 1, fxSwap("SYN-SLN-02", hlHome2, hlHome2)),
		fxAt("SYN-HL-03", 3, 3.0, 0, 1, fxSwap("SYN-SLN-03", hlMkt, hlMkt)),
	}
	homeFresh := []domain.CellPosition{fxAt("SYN-HF-01", 1, 0, 0, 1, nil)}
	// more are further homes in the Inbound box: First style's source is
	// changed to one (brief H H2).
	homeRouting := func(staging bool, more ...string) []domain.RoutingNodeInput {
		rows := []domain.RoutingNodeInput{{CoreNodeName: hlHome, Role: domain.RoutingRoleSource}}
		for _, n := range more {
			rows = append(rows, domain.RoutingNodeInput{CoreNodeName: n, Role: domain.RoutingRoleSource})
		}
		if staging {
			rows = append(rows, domain.RoutingNodeInput{CoreNodeName: hlHome, Role: domain.RoutingRoleStaging})
		}
		return append(rows, domain.RoutingNodeInput{CoreNodeName: hlHome, Role: domain.RoutingRoleDestination})
	}
	// THE SETUP CHECK (brief J, J4): lines through one home of each part on a
	// dedicated loader with no buffer, as Core's node list sends it. SYN-SC-01
	// runs Sequential A/B with no partner through SYN-SC-HOME-01, the owner's
	// case, and the bar notes it; SYN-SC-02 is the plant's line, a 2‑Robot Swap
	// whose home is its source and destination, saved with No staging (brief J
	// J1), and gets no note. The plant's line alone is SYN-PL-01, and SYN-SF-01
	// a line with no flow yet through SYN-SF-HOME, for Setup's First style. A
	// line 1.5 m a spot, invented; each home is pinned to its claim's part
	// (synCode: the cell codes SCP and PLP keep the parts' names off the
	// positions').
	noSpare := func(homes ...string) []protocol.LoaderInfo {
		var pos []protocol.LoaderPosition
		for i := 0; i+1 < len(homes); i += 2 {
			pos = append(pos, protocol.LoaderPosition{CoreNodeName: homes[i], PayloadCode: homes[i+1],
				HomeKind: protocol.LoaderHomeKindHome})
		}
		return []protocol.LoaderInfo{{Name: "SYN-LOADER", LoaderKey: "loader:1", Role: string(protocol.ClaimRoleProduce),
			Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: protocol.LoaderReplenishmentOperator,
			Positions: pos}}
	}
	checkLine := []domain.CellPosition{
		fxAt("SYN-SC-01", 1, 0, 0, 1, fxSeq("", "SYN-SC-HOME-01", "SYN-SC-HOME-01")),
		fxAt("SYN-SC-02", 2, 1.5, 0, 1, fxSwap("", "SYN-SC-HOME-02", "SYN-SC-HOME-02")),
	}
	plantLine := []domain.CellPosition{fxAt("SYN-PL-01", 1, 0, 0, 1, fxSwap("", "SYN-PL-HOME", "SYN-PL-HOME"))}
	// A 1‑ROBOT SWAP LINE (brief M answer 2): SYN-1R-01 with both its
	// stagings, SYN-1R-02 with No staging, both blank: one robot takes the old
	// bin out to SYN-1R-OUT, then brings the new one from SYN-1R-IN. Two
	// staging lanes under the line, 1.5 m a spot, invented. The fresh line has
	// one position and no flow yet, for Setup's First style.
	const orIn, orOut, orLaneA, orLaneB = "SYN-1R-IN", "SYN-1R-OUT", "SYN-SLN-1A", "SYN-SLN-1B"
	oneRobotLine := []domain.CellPosition{
		fxAt("SYN-1R-01", 1, 0, 0, 1, fxOne(orLaneA, orLaneB, orIn, orOut)),
		fxAt("SYN-1R-02", 2, 1.5, 0, 1, fxOne("", "", orIn, orOut)),
	}
	// A store before brief M answer 2 refuses a 1‑Robot Swap with No staging,
	// so a before tree cannot write SYN-1R-02 as it stands. It is written with
	// the two lanes and blanked in the database: the row the tip's save stores,
	// and on the old code a row its save refuses.
	oneRobotLanes := func(node string, in *processes.NodeClaimInput) {
		if node == "SYN-1R-02" {
			in.InboundStaging, in.OutboundStaging = orLaneA, orLaneB
		}
	}
	oneRobotBlank := []string{`UPDATE style_node_claims SET inbound_staging='', outbound_staging='' WHERE core_node_name='SYN-1R-02'`}
	// THE FOUR SWAP TYPES ON ONE LINE (the owner's fifth answers, rules 2 and
	// 3): SYN-PK-1R a 1‑Robot Swap with both stagings, SYN-PK-2R a 2‑Robot Swap
	// staging at a lane, SYN-PK-IX an Index Swap on its back SYN-PK-IXB with no
	// staging (as every plant's Index Swap is), SYN-PK-SA and SYN-PK-SB a
	// Sequential A/B pair. Six staging lanes under the line, 2.5 m a spot,
	// invented. Three setups of it: as it stands, every position marked for a
	// tool change, and every position keeping a staged spare.
	pkLine := pickerLine()
	pkLanes := []domain.CellStaging{fxLane("SYN-SLN-P1", 0, -1.2), fxLane("SYN-SLN-P2", 1.2, -1.2),
		fxLane("SYN-SLN-P3", 2.5, -1.2), fxLane("SYN-SLN-P4", 5.0, -1.6), fxLane("SYN-SLN-P5", 6.2, -1.6),
		fxLane("SYN-SLN-P6", 7.5, -1.2)}
	pkParts := []string{"SYN-PK-P1", "SYN-PK-P2", "SYN-PK-P3", "SYN-PK-P4", "SYN-PK-P5", "SYN-PK-P6", "SYN-PK-P7", "SYN-PK-P8"}
	pkRecipe := []recipeSeed{{name: pickerRecipe, fromStyle: true}}
	// Off the plant map, the station draws the module picture.
	offMapLine := slices.Clone(consumeLine)
	for i := range offMapLine {
		offMapLine[i] = fxOffMap(offMapLine[i])
	}

	return []fixtureCell{
		{
			key: "consumeline", title: "Consume line shape, one position on one node (final brief 2d)",
			cell: fxCell("CL", consumeLine, []domain.CellStaging{fxLane("SYN-SLN-04", 4.5, -1.2)}, nil),
			// No recipe: at 37146992 a recipe saved from this style is refused
			// (SYN-CL-01 has no partner), and the before shots need the same seed.
			opts: seedOpts{name: fxNames("Consume line shape"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-CL-P1", "SYN-CL-P2", "SYN-CL-P3", "SYN-CL-P4"}},
			notes: []string{"SYN-CL-01 is a Sequential A/B position with no partner: a one-node line"},
			shots: consumeLineShots,
		},
		{
			key: "consumeline-nomap", title: "The consume line shape off the plant map: the station's module picture (final brief 2d)",
			cell: fxCell("CN", offMapLine, nil, nil),
			opts: seedOpts{name: fxNames("Consume line shape, off the map"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-CN-P1", "SYN-CN-P2", "SYN-CN-P3", "SYN-CN-P4"}},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return []shotSpec{flowShot(sc, "no mock: final brief 2d")}
			},
		},
		{
			key: "freshline", title: "Consume line shape with no flow yet, for Setup's First style (final brief 2d)",
			cell: fxCell("FS", freshLine, nil, nil),
			opts: seedOpts{name: fxNames("Fresh line shape"), role: consume, parts: []string{"SYN-FS-P1", "SYN-FS-P2"},
				routing: []domain.RoutingNodeInput{
					{CoreNodeName: clIn, Role: domain.RoutingRoleSource},
					{CoreNodeName: clOut, Role: domain.RoutingRoleDestination},
				}},
			shots: freshLineShots,
		},
		{
			key: "homeline", title: "A 2‑Robot Swap line through its home, one node as its source (brief G C)",
			cell: fxCell("HL", homeLine, []domain.CellStaging{fxLane("SYN-SLN-02", 1.5, -1.2), fxLane("SYN-SLN-03", 3.0, -1.2)},
				map[string][]string{hlMkt: {"SYN-HL-MKT-1", "SYN-HL-MKT-2"}}),
			opts: seedOpts{name: fxNames("Home line shape"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-HL-P1", "SYN-HL-P2", "SYN-HL-P3"}},
			notes: []string{"SYN-HL-01 is seeded with its home SYN-HOME-01 as source, inbound staging and destination, as it was set up at 9c282051: the save stores that as No staging, its staging blank (brief J J1)"},
			shots: homeLineShots,
		},
		{
			key: "homefresh", title: "A line with no flow yet, its home in the inbound, staging and outbound boxes, for Setup's First style (brief G C); " +
				"a second home, SYN-HOME-02, in the inbound box (brief H H2)",
			cell: fxCell("HF", homeFresh, nil, nil),
			opts: seedOpts{name: fxNames("Home line, fresh"), role: consume, parts: []string{"SYN-HF-P1"},
				routing: homeRouting(true, hlHome2)},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return append(homeFreshShots(t, sc, c), homeFreshFirst(sc, "first-style-source-1440",
					"Setup › First style: SYN-HF-01 a 2‑Robot Swap with no staging, its source then changed to SYN-HOME-02",
					`[data-act="fs-pick"][data-pick="source"]`, `#pd-pop .picker-row[data-value="SYN-HOME-02"]`))
			},
		},
		{
			key: "homefresh-nostage", title: "The same, its home in the inbound and outbound boxes only (brief G C)",
			cell: fxCell("HN", homeFresh, nil, nil),
			opts: seedOpts{name: fxNames("Home line, fresh, no staging box"), role: consume, parts: []string{"SYN-HN-P1"},
				routing: homeRouting(false)},
			shots: homeFreshShots,
		},
		{
			key: "homefirst", title: "A line with no flow yet, its home and a group in the inbound box and a lane in the staging box, " +
				"for Setup's First style (brief J J1)",
			cell: fxCell("HS", homeFresh, []domain.CellStaging{fxLane("SYN-SLN-HF", 1.5, -1.2)},
				map[string][]string{hlMkt: {"SYN-HL-MKT-1", "SYN-HL-MKT-2"}}),
			opts: seedOpts{name: fxNames("Home line, first style"), role: consume, parts: []string{"SYN-HS-P1"},
				routing: []domain.RoutingNodeInput{
					{CoreNodeName: hlHome, Role: domain.RoutingRoleSource},
					{CoreNodeName: hlMkt, Role: domain.RoutingRoleSource},
					{CoreNodeName: "SYN-SLN-HF", Role: domain.RoutingRoleStaging},
					{CoreNodeName: hlHome, Role: domain.RoutingRoleDestination},
				}},
			shots: homeFirstShots,
		},
		{
			key: "j4-check", title: "The setup check: Sequential A/B through one home with no spare, beside the plant's line (brief J J4)",
			cell: fxCell("SCP", checkLine, nil, nil),
			opts: seedOpts{name: fxNames("Setup check line"), role: consume, recipes: []recipeSeed{},
				parts:   []string{"SYN-SCP-01", "SYN-SCP-02"},
				loaders: noSpare("SYN-SC-HOME-01", "SYN-SCP-01", "SYN-SC-HOME-02", "SYN-SCP-02")},
			notes: []string{"SYN-LOADER holds SYN-SC-HOME-01 and SYN-SC-HOME-02, one home of each part, and no buffer"},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return []shotSpec{stylesShot(sc, "SYN-SC-01's old bin",
					"the Styles tab: SYN-SC-01 Sequential A/B through one home, SYN-SC-02 the plant's line")}
			},
		},
		{
			key: "j4-plant", title: "The plant's line alone through its one home, no spare (brief J J4)",
			cell: fxCell("PLP", plantLine, nil, nil),
			opts: seedOpts{name: fxNames("Plant line"), role: consume, recipes: []recipeSeed{}, parts: []string{"SYN-PLP-01"},
				loaders: noSpare("SYN-PL-HOME", "SYN-PLP-01")},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return []shotSpec{stylesShot(sc, "SYN-PL-01", "the Styles tab: the plant's line, a 2‑Robot Swap through its home")}
			},
		},
		{
			key: "j4-fresh", title: "A line with no flow yet through one home with no spare, for Setup's First style (brief J J4)",
			cell: fxCell("SF", []domain.CellPosition{fxAt("SYN-SF-01", 1, 0, 0, 1, nil)}, nil, nil),
			opts: seedOpts{name: fxNames("Setup check, fresh"), role: consume, parts: []string{"SYN-SF-P1"},
				routing: []domain.RoutingNodeInput{
					{CoreNodeName: "SYN-SF-HOME", Role: domain.RoutingRoleSource},
					{CoreNodeName: "SYN-SF-HOME", Role: domain.RoutingRoleDestination},
				},
				loaders: noSpare("SYN-SF-HOME", "SYN-SF-P1")},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return []shotSpec{pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID),
					w: 1440, h: 900, svg: "#pd-svg", want: "Paired core node",
					clicks: []string{`[data-act="setup-style"]`, `[data-act="fs-mode"][data-mode="sequential"]`}},
					"first-style-1440", "Setup › First style: SYN-SF-01 set to Sequential A/B through SYN-SF-HOME",
					"no mock: brief J J4",
					"First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured")}
			},
		},
		{
			key: "onerobot", title: "A 1‑Robot Swap line: SYN-1R-01 with both stagings, SYN-1R-02 with No staging (brief M answer 2)",
			cell: fxCell("OR", oneRobotLine, []domain.CellStaging{fxLane(orLaneA, 0, -1.2), fxLane(orLaneB, 1.5, -1.2)}, nil),
			opts: seedOpts{name: fxNames("One robot line"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-OR-P1", "SYN-OR-P2"}, idle: true, claim: oneRobotLanes,
				sql: append(slices.Clone(oneRobotBlank),
					`UPDATE style_node_claims SET changeover_evac_nodes='["SYN-1R-02"]' WHERE core_node_name='SYN-1R-02'`)},
			notes: []string{"SYN-1R-02 is seeded with neither staging: the save stores it as No staging, one robot's direct trip",
				"SYN-1R-02 marks itself for a tool change: its carry-over cannot be Out and back, having no outbound staging",
				"the style is not running, so Save is a line's before it runs (seedOpts.idle)"},
			shots: oneRobotShots,
		},
		{
			key: "onerobot-fresh", title: "A line with no flow yet, two lanes in its staging box, for Setup's First style (brief M answer 2)",
			cell: fxCell("OF", []domain.CellPosition{fxAt("SYN-OF-01", 1, 0, 0, 1, nil)}, nil, nil),
			opts: seedOpts{name: fxNames("One robot line, fresh"), role: consume, parts: []string{"SYN-OF-P1"},
				routing: []domain.RoutingNodeInput{
					{CoreNodeName: orIn, Role: domain.RoutingRoleSource},
					{CoreNodeName: orLaneA, Role: domain.RoutingRoleStaging},
					{CoreNodeName: orLaneB, Role: domain.RoutingRoleStaging},
					{CoreNodeName: orOut, Role: domain.RoutingRoleDestination},
				}},
			shots: oneRobotFreshShots,
		},
		{
			key: "picker", title: "The four swap types on one line, no tool change, no keep-staged (owner's fifth answers, rules 2 and 3)",
			cell: fxCell("PK", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, idle: true},
			notes: []string{"SYN-PK-IX is an Index Swap with no staging set, as every Index Swap at both plants is (2026-11-26 copies)"},
			shots: pickerShots(false),
		},
		{
			key: "picker-marks", title: "The same line, every position marked for a tool change (owner's fifth answers, rules 2 and 3)",
			cell: fxCell("PM", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, tool change"), role: consume, recipes: pkRecipe, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerMarks},
			notes: []string{"every claim marks its tool-change positions (SYN-PK-IX both of its own); SYN-PK-IX holds at SYN-SLN-P4, " +
				"its carry-over Out and back to SYN-SLN-P5; SYN-PK-SA at SYN-SLN-P6; SYN-PK-SB marks itself and names no staging",
				"the style runs, so the recipe saved from it changes over to a tool change on the HMI's Go"},
			shots: pickerShots(true),
		},
		{
			key: "picker-keep", title: "The same line, every position keeping a staged spare at its inbound staging (owner's fifth answers, rule 3)",
			cell: fxCell("PS", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, keep-staged"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerKeep, idle: true},
			notes: []string{"SYN-PK-1R keeps its spare at SYN-SLN-P1, SYN-PK-2R at SYN-SLN-P3, SYN-PK-IX at SYN-SLN-P4 (its inbound staging), " +
				"SYN-PK-SA at SYN-SLN-P6 (its inbound staging); SYN-PK-SB keeps none"},
			shots: pickerShots(false),
		},
		{
			key: "picker-fresh", title: "A line with no flow yet, for Setup's First style in each of the four swap types (owner's fifth answers, rule 3)",
			cell: fxCell("PF", []domain.CellPosition{fxAt("SYN-PF-01", 1, 0, 0, 1, nil), fxBack(fxAt("SYN-PF-02", 2, 0, 0.6, 0, nil))}, nil, nil),
			opts: seedOpts{name: fxNames("Picker line, fresh"), role: consume, parts: []string{"SYN-PF-P1"},
				routing: []domain.RoutingNodeInput{
					{CoreNodeName: "SYN-PK-IN", Role: domain.RoutingRoleSource},
					{CoreNodeName: "SYN-SLN-P1", Role: domain.RoutingRoleStaging},
					{CoreNodeName: "SYN-SLN-P2", Role: domain.RoutingRoleStaging},
					{CoreNodeName: "SYN-PK-OUT", Role: domain.RoutingRoleDestination},
				}},
			shots: pickerFreshShots,
		},
		{
			key: "picker-holds", title: "The same line, no tool change, its Index Swap and Sequential A/B picking where a tool change into them holds the new bins (owner's sixth answers, item 1)",
			cell: fxCell("PH", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, hold picks"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerHolds, idle: true},
			notes: []string{"no position marked; SYN-PK-IX picks SYN-SLN-P4 and, for its back SYN-PK-IXB, SYN-SLN-P5; " +
				"SYN-PK-SA picks SYN-SLN-P6; SYN-PK-SB picks none (its source)"},
			shots: pickerShots(false),
		},
		{
			key: "picker-incoming", title: "The marked line beside two styles a tool change from it may bring in: one picking spots of its own, one the marked style's (owner's sixth answers, item 1)",
			cell: fxCell("PI", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, incoming styles"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerMarks,
				others: []styleSeed{{name: "SYN-PI-ALT", claim: pickerAlt}, {name: "SYN-PI-SAME", claim: pickerSame}}},
			notes: []string{"the running style marks as picker-marks does; SYN-PI-ALT holds SYN-PK-IX at SYN-SLN-P5 and SYN-PK-2R at " +
				"SYN-SLN-P1 (both differ) and picks nothing else; SYN-PI-SAME picks the marked style's spots",
				"the style runs, so the Styles tab opens on it"},
			shots: pickerShots(false),
		},
		{
			key: "picker-hidden", title: "The line storing stagings nothing reads: an Index Swap's outbound staging with no carry-over, a 2‑Robot Swap's and a Sequential A/B's outbound staging (owner's fifth answers, rule 3)",
			cell: fxCell("PX", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, hidden stagings"), role: consume, recipes: pkRecipe, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerHidden,
				sql: []string{`UPDATE style_node_claims SET outbound_staging='SYN-SLN-P2' WHERE core_node_name='SYN-PK-2R'`,
					`UPDATE style_node_claims SET outbound_staging='SYN-SLN-P6' WHERE core_node_name='SYN-PK-SA'`}},
			notes: []string{"SYN-PK-IX holds at SYN-SLN-P4 and stores outbound staging SYN-SLN-P5 with no carry-over; SYN-PK-2R " +
				"marks itself for a tool change and stores outbound staging SYN-SLN-P2, SYN-PK-SA SYN-SLN-P6, both as an older " +
				"Edge stored them (the save leaves a 2‑Robot Swap's or a Sequential A/B's stored one)",
				"the style runs, so the recipe saved from it is the HMI composer's card"},
			shots: pickerHiddenShots,
		},
		{
			key: "picker-elsewhere", title: "The line's running style marks nothing, another style of the process marks every position: a tool change is on for the process (owner's seventh answers, A1)",
			cell: fxCell("PE", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, marked elsewhere"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerHolds,
				others: []styleSeed{{name: "SYN-PE-MARKS", claim: pickerMarks}}},
			notes: []string{"the running style picks as picker-holds does and marks nothing; SYN-PE-MARKS marks as picker-marks does",
				"the style runs, so the Styles tab opens on it"},
			shots: pickerShots(false),
		},
		{
			key: "picker-outback", title: "Every position marked, its carry-over Out and back: a 2‑Robot Swap and a Sequential A/B step out to an outbound staging of their own (owner's seventh answers, A2)",
			cell: fxCell("PO", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, out and back"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerOutBack, idle: true,
				sql: []string{`UPDATE style_node_claims SET changeover_carryover_disposition='outbound_staging' WHERE core_node_name='SYN-PK-SB'`}},
			notes: []string{"every claim marks its own node, its carry-over Out and back: SYN-PK-1R to its own outbound staging " +
				"SYN-SLN-P2, SYN-PK-2R to SYN-SLN-P4, SYN-PK-IX to SYN-SLN-P5, SYN-PK-SA to SYN-SLN-P6, SYN-PK-SB to none " +
				"(every save door refuses it; written as a claim stored before the store did)"},
			shots: pickerOutBackShots,
		},
		// THE ANSWERS' OTHER SCREENS (the owner's fifth answers, rule 4: every
		// screen the second to fifth answers change, before and after). Each
		// line is invented, 2.5 m a spot.
		goFixture("go-plain", "GP", "a plain changeover: no position marked", nil, "CUTOVER"),
		goFixture("go-pick", "GK", "a tool change, each position marked, its new bin's wait picked (its inbound staging)",
			markOwn, goStarted),
		goFixture("go-mixed", "GX", "a tool change at one position, the other changing over as usual (sixth answers, item 7)",
			markFirst, goStarted),
		goFixture("go-keep", "GE", "a tool change on a line keeping a staged spare at each inbound staging (the kept spare and the hold on one node)",
			func(node string, in *processes.NodeClaimInput) {
				markOwn(node, in)
				in.KeepStagedNode = domain.Ptr(in.InboundStaging)
			}, "Core did not say"),
		{
			key: "go-source", title: "A tool change with nothing picked: an Index Swap with no staging (as at both plants) and a 2‑Robot Swap with No staging, every position marked",
			cell: fxCell("GS", []domain.CellPosition{
				fxAt("SYN-GS-IX", 1, 0, 0, 1, fxIndex("SYN-GS-IXB", "SYN-GS-IN", "SYN-GS-OUT")),
				fxBack(fxAt("SYN-GS-IXB", 2, 0, 0.6, 0, nil)),
				fxAt("SYN-GS-L2", 3, 2.5, 0, 1, fxSwap("", "SYN-GS-IN", "SYN-GS-OUT")),
			}, nil, nil),
			opts: seedOpts{name: fxNames("Go line, nothing picked"), role: consume, recipes: []recipeSeed{{name: goRecipe, fromStyle: true}},
				parts: []string{"SYN-GS-P1", "SYN-GS-P2"}, claim: markOwn},
			notes: []string{"SYN-GS-IX marks itself and SYN-GS-IXB; SYN-GS-L2 marks itself; no staging and no pick anywhere: each new bin waits at its source"},
			shots: goShots(goStarted),
		},
		{
			key: "go-index", title: "A tool change on an Index Swap with an inbound staging and no pick for its back position",
			cell: fxCell("GI", []domain.CellPosition{
				fxAt("SYN-GI-IX", 1, 0, 0, 1, &domain.CellClaim{SwapMode: string(protocol.SwapModeTwoRobotPressIndex),
					PairedCoreNode: "SYN-GI-IXB", InboundStaging: "SYN-SLN-GI1", InboundSource: "SYN-GI-IN", OutboundDestination: "SYN-GI-OUT"}),
				fxBack(fxAt("SYN-GI-IXB", 2, 0, 0.6, 0, nil)),
			}, []domain.CellStaging{fxLane("SYN-SLN-GI1", 0, -1.2)}, nil),
			opts: seedOpts{name: fxNames("Go line, Index Swap staged"), role: consume, recipes: []recipeSeed{{name: goRecipe, fromStyle: true}},
				parts: []string{"SYN-GI-P1"}, claim: markOwn},
			notes: []string{"SYN-GI-IX marks itself and SYN-GI-IXB; its inbound staging is SYN-SLN-GI1; nothing is picked for SYN-GI-IXB"},
			shots: goShots(goStarted),
		},
		{
			key: "members", title: "Lines whose source or destination is one member of a group: a loader home, a plain member (second and fourth answers)",
			cell: fxCell("GM", []domain.CellPosition{
				fxAt("SYN-GM-L1", 1, 0, 0, 1, fxSwap("SYN-SLN-M1", "SYN-GM-HOME", "SYN-GM-OUT")),
				fxAt("SYN-GM-L2", 2, 2.5, 0, 1, fxSwap("SYN-SLN-M2", "SYN-GM-SLOT", "SYN-GM-OUT")),
				fxAt("SYN-GM-L3", 3, 5.0, 0, 1, fxSwap("SYN-SLN-M3", "SYN-GM-MKT", "SYN-GM-HOME")),
			}, []domain.CellStaging{fxLane("SYN-SLN-M1", 0, -1.2), fxLane("SYN-SLN-M2", 2.5, -1.2), fxLane("SYN-SLN-M3", 5.0, -1.2)},
				map[string][]string{"SYN-GM-MKT": {"SYN-GM-HOME", "SYN-GM-SLOT"}}),
			opts: seedOpts{name: fxNames("Member line"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-GM-P1", "SYN-GM-P2", "SYN-GM-P3"},
				loaders: []protocol.LoaderInfo{{Name: "SYN-GM-LOADER", LoaderKey: "loader:1", Role: string(protocol.ClaimRoleProduce),
					Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: protocol.LoaderReplenishmentOperator,
					Positions: []protocol.LoaderPosition{{CoreNodeName: "SYN-GM-HOME", PayloadCode: "SYN-GM-01",
						HomeKind: protocol.LoaderHomeKindHome}}}}},
			notes: []string{"SYN-GM-MKT holds SYN-GM-HOME (a dedicated loader's home) and SYN-GM-SLOT (a plain member); " +
				"SYN-GM-L1 sources from the home, SYN-GM-L2 from the plain member, SYN-GM-L3 from the group and sets down on the home"},
			shots: func(t *testing.T, sc seededCell, c realCell) []shotSpec {
				return []shotSpec{pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 1500,
					svg: "#pd-svg", want: "SYN-GM-L3"}, "styles-1440", "the Styles tab: the picture, the table and the bar's save findings",
					"no mock: owner's second and fourth answers", "")}
			},
		},
		{
			key: "onerobot-equal", title: "A 1‑Robot Swap whose two stagings are set to one node (brief M, M6.3)",
			cell: fxCell("OE", oneRobotLine, []domain.CellStaging{fxLane(orLaneA, 0, -1.2), fxLane(orLaneB, 1.5, -1.2)}, nil),
			opts: seedOpts{name: fxNames("One robot line, equal stagings"), role: consume, recipes: []recipeSeed{},
				parts: []string{"SYN-OE-P1", "SYN-OE-P2"}, idle: true, claim: oneRobotLanes, sql: oneRobotBlank},
			shots: oneRobotEqualShots,
		},
		{
			key: "keep-moved", title: "The picker line keeping staged spares, one moved off its inbound staging (second answers 1b, a4b13047)",
			cell: fxCell("KM", pkLine, pkLanes, nil),
			opts: seedOpts{name: fxNames("Picker line, keep-staged moved"), role: consume, recipes: []recipeSeed{}, parts: pkParts,
				offers: []string{"SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}, claim: pickerKeep, idle: true},
			notes: []string{"as picker-keep; the shots move SYN-PK-2R's keep-staged spot from SYN-SLN-P3 (its inbound staging) to SYN-SLN-P4"},
			shots: keepMovedShots,
		},
		{
			key: "noarm", title: "A line with a stored claim of the retired swap type simple, beside a 2‑Robot Swap (brief M answer 3)",
			cell: fxCell("NA", []domain.CellPosition{
				fxAt("SYN-NA-L1", 1, 0, 0, 1, fxSwap("SYN-SLN-N1", "SYN-NA-IN", "SYN-NA-OUT")),
				fxAt("SYN-NA-L2", 2, 2.5, 0, 1, fxSwap("SYN-SLN-N2", "SYN-NA-IN", "SYN-NA-OUT")),
			}, []domain.CellStaging{fxLane("SYN-SLN-N1", 0, -1.2), fxLane("SYN-SLN-N2", 2.5, -1.2)}, nil),
			opts: seedOpts{name: fxNames("No arm line"), role: consume, recipes: []recipeSeed{}, parts: []string{"SYN-NA-P1", "SYN-NA-P2"},
				sql: []string{`UPDATE style_node_claims SET swap_mode='simple', inbound_staging='' WHERE core_node_name='SYN-NA-L2'`}},
			notes: []string{"SYN-NA-L2 is written as a 2‑Robot Swap and then set to simple in the database, as an older Edge stored it: the save refuses the type today"},
			shots: noArmShots,
		},
		{
			key: "press6", title: "Press 6 shape (Press 6's node names, invented coordinates)",
			cell: fxCell("P6", press, nil, press6DockGroups),
			opts: seedOpts{name: fxNames("Press 6 shape", "Unloader shape"), extra: unloader,
				recipes: []recipeSeed{grouped}, parts: []string{"SYN-P6-01", "SYN-P6-02", "SYN-P6-A", "SYN-P6-B"}},
			recipeLines: []string{press6RecipeLine},
			notes:       []string{"ULN_002 and ULN_005 are the unloader station's positions, 60 m off: the station's picture leaves them out, a process-wide one would not"},
			shots:       press6Shots,
		},
		{
			key: "hkpress", title: "Hopkinsville-press shape (two mirrored halves, PLN_01–06, decks just off the back line)",
			cell: fxCell("HP", hk, nil, map[string][]string{
				hkIn: {"SMN_E1", "SMN_E2", "SMN_E3", "SMN_E4"}, hkOut: {"SMN_A1", "SMN_A2", "SMN_A3", "SMN_A4"}}),
			opts: seedOpts{name: fxNames("Hopkinsville press shape"),
				role: func(string, string) protocol.ClaimRole { return protocol.ClaimRoleProduce },
				recipes: []recipeSeed{
					{name: "Two spot press index", cells: []domain.FlowCell{
						hkCell("PLN_04", "PLN_05", protocol.SwapModeTwoRobotPressIndex),
						hkCell("PLN_01", "PLN_02", protocol.SwapModeTwoRobotPressIndex)}},
					{name: "Two spot swap", stamp: true, cells: []domain.FlowCell{
						hkCell("PLN_06", "PLN_05", protocol.SwapModeTwoRobot),
						hkCell("PLN_03", "PLN_02", protocol.SwapModeTwoRobot)}},
				},
				parts: []string{"SYN-HP-01", "SYN-HP-02", "SYN-HP-A", "SYN-HP-B"}},
			recipeLines: []string{
				"\"Two spot press index\": PLN_04←PLN_05, PLN_01←PLN_02 (Index Swap, the decks feed the back-line spots)",
				"\"Two spot swap\": PLN_06 staging at PLN_05, PLN_03 staging at PLN_02 (2‑Robot Swap); the running style is this one",
			},
			notes: []string{"PLN_02 and PLN_05 do two jobs: on deck under the index recipe, the staging lane under the swap — the same cell of the picture under both"},
			shots: hkPressShots,
		},
		{
			key: "weld", title: "Weld line (one row of three, drifting 0.3 m, lanes in the band)",
			cell: fxCell("WL", weld, []domain.CellStaging{fxLane("SLN_01", 0, -1.2), fxLane("SLN_02", 3.75, -1.2)}, nil),
			opts: seedOpts{name: fxNames("Weld line shape"), offers: []string{"SLN_03"},
				recipes: []recipeSeed{{name: "Three spot weld", fromStyle: true}},
				parts:   []string{"SYN-WL-01", "SYN-WL-02", "SYN-WL-03", "SYN-WL-A", "SYN-WL-B", "SYN-WL-C"}},
			recipeLines: []string{"\"Three spot weld\", saved from the running style (2‑Robot Swap, ALN_02 and ALN_03 share SLN_02)"},
			notes:       []string{"SLN_03 is in the routing set and no claim uses it: offered, so the composer's picture draws it and the board's does not"},
			shots:       weldShots,
		},
		{
			key: "fallback", title: "Fallback (the Press 6 shape with PLN_008 off the plant map)",
			cell: fxCell("FB", offMap, nil, press6DockGroups),
			opts: seedOpts{name: fxNames("Press 6 shape, PLN_008 off the map", "Unloader shape"), extra: unloader,
				recipes: []recipeSeed{grouped}, parts: []string{"SYN-FB-01", "SYN-FB-02", "SYN-FB-A", "SYN-FB-B"}},
			recipeLines: []string{press6RecipeLine},
			notes:       []string{"expected: today's picture in sequence order, with the line \"Shown in order: PLN_008 is not on the plant map\""},
			shots:       fallbackShots,
		},
	}
}

// ── the states ─────────────────────────────────────────────────────────────

func stationPath(sc seededCell, hash string) string {
	return fmt.Sprintf("/operator/station/%d%s", sc.stationID, hash)
}

// whichShot is the HMI's Which recipe screen for the parts: every recipe that
// fits them, each card with its picture.
func whichShot(sc seededCell, parts []string, mock string) shotSpec {
	return pageShot(frame{src: stationPath(sc, "#compose=which;parts="+strings.Join(parts, ",")), w: 1280, h: 800,
		svg: ".os-comp-which svg.os-flow-picture", want: "Which recipe?"},
		"which-1280", "Which recipe? for "+strings.Join(parts, " + "), mock, "")
}

const noMock = "the mock has no such screen"

func press6Shots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	card := composerCardOf(t, sc, sc.recipes[press6RecipeName])
	parts := slotParts(c, card)
	hash, mv := spotsHash(card, parts)
	mock := func(state, drawn string) string { return mockFor(true, state, drawn) }
	specs := []shotSpec{
		relationShot(sc, "Press 6 shape", "relation-1280", "relation", 1280,
			"relation picture, nothing selected, the HMI's frame (1280)", mock("relation-1280", "")),
		relationShot(sc, "Press 6 shape", "relation-1084", "relation", 1084,
			"relation picture, nothing selected, the desktop's frame (1084)", mock("relation-1084", "")),
	}
	specs = append(specs, spotsShots(sc, card, hash, "", mock, "PLN_006", "PLN_005")...)
	specs = append(specs, whichShot(sc, parts, noMock+" (nearest: tab 2's picture)"))
	goHash := fmt.Sprintf("#compose=go;parts=%s;recipe=%s", strings.Join(parts, ","), card.ID)
	if len(mv) > 0 {
		goHash += ";moves=" + strings.Join(mv, ",")
	}
	specs = append(specs,
		pageShot(frame{src: stationPath(sc, goHash), w: 1280, h: 800, svg: ".os-comp-go svg.os-flow-picture",
			want: "Start changeover"}, "go-1280", "Go: the changeover to the pre-filled spots, before Start",
			noMock+" (nearest: tab 2's picture)", ""),
		flowShot(sc, noMock+" (the flow panel; nearest: tab 2's picture)"))
	const desk = "lane DESK"
	specs = append(specs,
		draftShot(sc, press6RecipeName, "draft-1440", "", draftCardsMarker,
			"desktop recipe draft, no focus: the picture and the group cards", "mock tab 1, no focus",
			desk+": `;recipe=` opens the draft, and a grouped recipe opens with its cards"),
		draftShot(sc, press6RecipeName, "draft-focus-left-hand-1440", ";focus=Left%20Hand", draftCardsMarker,
			"desktop recipe draft, Left Hand hovered (the hover is judged by eye)", "mock tab 1, Left Hand hovered",
			desk+": `;focus=<group>`"),
		draftShot(sc, press6RecipeName, "draft-row-PLN_010-1440", ";row=PLN_010", draftCardsMarker,
			"desktop recipe draft, the PLN_010 row clicked (judged by eye)", "mock tab 1, the PLN_010 row clicked",
			desk+": `;row=<node>`"))
	// The Advanced sheet in a group's scope (;gadv=) went in slice 3: a
	// group's settings are a list on its card, in draft-1440 itself.
	floor := draftFrame(sc, press6RecipeName, "", draftFloorMarker)
	floor.scroll = draftFloorMarker
	specs = append(specs, pageShot(floor, "draft-floor-1440", "desktop recipe draft, scrolled to \"On the floor\" ("+floor.src+")",
		"mock tab 1, \"What the floor can pick with this recipe\"", desk+": the \"On the floor\" block"))
	return specs
}

func hkPressShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	index := composerCardOf(t, sc, sc.recipes["Two spot press index"])
	swap := composerCardOf(t, sc, sc.recipes["Two spot swap"])
	parts := slotParts(c, index)
	none := func(string, string) string { return "" }
	specs := []shotSpec{
		relationShot(sc, "Hopkinsville press shape", "relation-1280", "relation", 1280,
			"relation picture (the running 2‑Robot Swap), the HMI's frame (1280)", ""),
		whichShot(sc, parts, ""),
	}
	hash, _ := spotsHash(index, parts)
	specs = append(specs, spotsShots(sc, index, hash, "-index", none, "PLN_02")...)
	hash, _ = spotsHash(swap, parts)
	specs = append(specs, spotsShots(sc, swap, hash, "-swap", none, "PLN_02")...)
	return append(specs, flowShot(sc, ""))
}

func weldShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	card := composerCardOf(t, sc, sc.recipes["Three spot weld"])
	hash, _ := spotsHash(card, slotParts(c, card))
	return append([]shotSpec{
		relationShot(sc, "Weld line shape", "relation-1280", "relation", 1280,
			"relation picture: one row, the lanes in the band under the spots they serve (1280)", ""),
		relationShot(sc, "Weld line shape", "relation-1084", "relation", 1084,
			"relation picture at the desktop's frame (1084)", ""),
		flowShot(sc, ""),
	}, spotsShots(sc, card, hash, "", func(string, string) string { return "" }, "SLN_02")...)
}

func fallbackShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	card := composerCardOf(t, sc, sc.recipes[press6RecipeName])
	hash, _ := spotsHash(card, slotParts(c, card))
	return append([]shotSpec{
		relationShot(sc, "Press 6 shape, PLN_008 off the map", "relation-1280", "relation", 1280,
			"relation picture asked for, one position off the map (1280)", ""),
		flowShot(sc, ""),
	}, spotsShots(sc, card, hash, "", func(string, string) string { return "" }, "PLN_008")...)
}

// consumeLineShots are the screens a one-node Sequential A/B position changes
// (final brief 2d): the desktop Styles tab, its partner pick, its swap menu
// and its row's robot work list, then the station's flow panel and relation
// picture. Each click state's `want` is text only the clicked control shows,
// so the frame driver makes the click (it clicks only when the URL alone does
// not reach the state): the free back SYN-CL-05 is folded off the tab and
// listed in the partner pick only; no row runs a 1‑Robot Swap.
func consumeLineShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: final brief 2d"
	desk := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want, clicks: clicks}, state, what, mock, "")
	}
	chip := func(node, kind string) string {
		return fmt.Sprintf(`.pd-postbl [data-act="pick"][data-node="%s"][data-kind="%s"]`, node, kind)
	}
	return []shotSpec{
		desk("styles-1440", "the Styles tab: SYN-CL-01 Sequential A/B with no partner, an A/B pair, a 2‑Robot Swap",
			"SYN-CL-04"),
		desk("partner-pick-1440", "SYN-CL-01's partner pick open", "SYN-CL-05", chip("SYN-CL-01", "col:partner:paired")),
		// The partner pick's note line (brief J J1): No partner, and a partner.
		desk("j1-no-partner-pick-1440", "SYN-CL-01's partner pick open: its note line, No partner",
			"the line stands empty", chip("SYN-CL-01", "col:partner:paired")),
		desk("j1-partner-pick-1440", "SYN-CL-02's partner pick open: its note line, Partner SYN-CL-03",
			"Partner SYN-CL-03:", chip("SYN-CL-02", "col:partner:paired")),
		desk("mode-menu-1440", "SYN-CL-01's swap menu open", "1‑Robot Swap", chip("SYN-CL-01", "mode")),
		pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 900, svg: "#pd-svg",
			want: "Robot work lists", clicks: []string{`.pd-postbl [data-row="SYN-CL-01"] td:not(.pos)`},
			scroll: "Robot work lists"}, "work-list-1440", "SYN-CL-01's row clicked: its robot work lists", mock, ""),
		flowShot(sc, mock),
		relationShot(sc, "Consume line shape", "relation-1280", "relation", 1280,
			"the station's picture by relation (1280)", mock),
	}
}

// freshLineShots is Setup's First style on a line with no flow yet, its first
// position set to Sequential A/B: the partner pick as it starts (final brief
// 2d).
func freshLineShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const todo = "First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured"
	first := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want,
			clicks: append([]string{`[data-act="setup-style"]`, `[data-act="fs-mode"][data-mode="sequential"]`}, clicks...)},
			state, what, "no mock: final brief 2d", todo)
	}
	return []shotSpec{
		first("first-style-1440", "Setup › First style: SYN-FS-01 set to Sequential A/B", "Paired core node"),
		// The line under the partner pick (brief J J1).
		first("j1-first-style-partner-1440", "the same, SYN-FS-02 picked as its partner: the line under the pick",
			"Partner SYN-FS-02:", `[data-act="fs-pick"][data-pick="paired"]`, `#pd-pop .picker-row[data-value="SYN-FS-02"]`),
	}
}

// homeLineShots is the Styles tab of the line through its home, and each
// 2‑Robot Swap row's inbound staging pick open (brief G C); then the tab
// after SYN-HL-01's source is changed to one node and to a group (brief H H2).
func homeLineShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: brief G C"
	desk := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want, clicks: clicks}, state, what, mock, "")
	}
	chip := func(node string) string {
		return fmt.Sprintf(`.pd-postbl [data-act="pick"][data-node="%s"][data-kind="col:staging:staging"]`, node)
	}
	// SYN-HL-01's source picked again (brief H H2): its picker's rows are the
	// Inbound box's, in order (SYN-HOME-01, SYN-HOME-02, SYN-HL-MKT).
	const source = `.pd-postbl [data-act="pick"][data-node="SYN-HL-01"][data-kind="source"]`
	row := func(i int) string { return fmt.Sprintf(`#pd-pop .picker-row[data-value="%d"]`, i) }
	return []shotSpec{
		desk("styles-1440", "the Styles tab: SYN-HL-01 from its home with no staging hop, SYN-HL-02 from one node "+
			"through a lane, SYN-HL-03 from a group", "SYN-HL-03"),
		desk("staging-pick-1440", "SYN-HL-01's inbound staging pick open", "used by", chip("SYN-HL-01")),
		desk("staging-pick-one-1440", "SYN-HL-02's inbound staging pick open: its source is one node",
			"used by", chip("SYN-HL-02")),
		desk("staging-pick-group-1440", "SYN-HL-03's inbound staging pick open: its source is a group",
			"used by", chip("SYN-HL-03")),
		desk("styles-source-one-1440", "the Styles tab after SYN-HL-01's source is changed to SYN-HOME-02, one node",
			"Unsaved changes", source, row(1)),
		desk("styles-source-group-1440", "the Styles tab after SYN-HL-01's source is changed to the group SYN-HL-MKT",
			"Unsaved changes", source, row(2)),
		// No staging from a group (brief J J1). The save refused it, with "is a
		// group" on the bar, until the owner's answer 1a of brief M (019e6729,
		// CoreNodeKinds.NoStagingRefusal): a group is a place to wait, so the
		// bar names no reason and the draft is simply unsaved. Row 0 of the
		// pick is No staging, the first choice (optionsFor's none).
		desk("j1-styles-group-source-1440", "SYN-HL-03, from the group SYN-HL-MKT, set to No staging: "+
			"the save takes it (a group is a place to wait, brief M answer 1a)",
			"Unsaved changes", chip("SYN-HL-03"), row(0)),
	}
}

// homeFirstShots is Setup's First style on a fresh line whose Inbound box
// holds a home and a group and whose Staging box a lane: SYN-HF-01 set to
// 2‑Robot Swap with No staging from its home, with the lane, and with No
// staging from the group (brief J J1), which the save takes since brief M's
// answer 1a: its note says where the robot waits.
func homeFirstShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const todo = "First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured"
	first := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want,
			clicks: append([]string{`[data-act="setup-style"]`, `[data-act="fs-mode"][data-mode="two_robot"]`}, clicks...)},
			state, what, "no mock: brief J J1", todo)
	}
	const staging, source = `[data-act="fs-pick"][data-pick="staging"]`, `[data-act="fs-pick"][data-pick="source"]`
	row := func(v string) string { return fmt.Sprintf(`#pd-pop .picker-row[data-value="%s"]`, v) }
	return []shotSpec{
		first("j1-first-style-no-staging-1440", "Setup › First style: SYN-HF-01 a 2‑Robot Swap from its home SYN-HOME-01, No staging",
			"No staging:", staging, row("-")),
		first("j1-first-style-staging-1440", "the same, SYN-SLN-HF picked as its staging", "Staging SYN-SLN-HF:",
			staging, row("SYN-SLN-HF")),
		first("j1-first-style-group-source-1440", "the same, No staging from the group SYN-HL-MKT: the note says "+
			"the robot waits at the group (brief M answer 1a)",
			"the new bin at SYN-HL-MKT", staging, row("-"), source, row("SYN-HL-MKT")),
	}
}

// oneRobotShots are the Styles tab's states of a 1‑Robot Swap with No staging
// (brief M answer 2), for the owner: (a) the line as seeded, SYN-1R-01 with
// both stagings; (b) SYN-1R-02's staging pick open, its line saying the
// direct trip, above the bar's note with the save's warning (a taller window,
// so the pick clears the bar); (c) a staging picked beside a blank, the save's
// refusal; (d) SYN-1R-01 set to No staging and saved, the bar's note after
// Save; (e) SYN-1R-02's robot work lists, the preview's one order. Each `want`
// is text only that state shows, so the frame driver makes the clicks; (d)'s
// Save is clicked once it is enabled, and shot last: it writes the seed.
func oneRobotShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: brief M answer 2"
	desk := func(state, what, want, scroll string, h int, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: h,
			svg: "#pd-svg", want: want, clicks: clicks, scroll: scroll}, state, what, mock, "")
	}
	chip := func(node, kind string) string {
		return fmt.Sprintf(`.pd-postbl [data-act="pick"][data-node="%s"][data-kind="col:staging:%s"]`, node, kind)
	}
	row := func(i int) string { return fmt.Sprintf(`#pd-pop .picker-row[data-value="%d"]`, i) }
	line := func(node string) string { return fmt.Sprintf(`.pd-postbl [data-row="%s"] td:not(.pos)`, node) }
	return []shotSpec{
		desk("a-both-stagings-1440", "the Styles tab: SYN-1R-01 a 1‑Robot Swap with both stagings, SYN-1R-02 with No staging",
			"SYN-1R-02", "", 900),
		desk("b-no-staging-pick-1440", "SYN-1R-02's inbound staging pick open: its line, the direct trip; the bar's note, the save's warning",
			"stands empty longer", "", 1150, chip("SYN-1R-02", "staging")),
		desk("c-one-blank-1440", "SYN-1R-02 given an inbound staging and no outbound one: the save's refusal",
			"requires outbound staging", "", 900, chip("SYN-1R-02", "staging"), row(1)),
		desk("e-preview-direct-trip-1440", "SYN-1R-02's row clicked: the preview's robot work list, the direct trip",
			"out, then in", "Robot work lists", 900, line("SYN-1R-02")),
		desk("d-saved-warning-1440", "SYN-1R-01 set to No staging and saved: the bar's note after Save", "Saved ", "", 900,
			chip("SYN-1R-01", "staging"), row(0), `[data-act="save"]:not([disabled])`),
		// A DISABLED CHOICE (the owner's eighth answers): Out and back on a
		// 1‑Robot Swap with no outbound staging is refused in its segment.
		desk("f-advanced-SYN-1R-02-1440", "SYN-1R-02's Advanced sheet: its carry-over, Out and back off (no outbound staging)",
			"Advanced · SYN-1R-02", "", 1150, `[data-act="adv-open"][data-node="SYN-1R-02"]`),
	}
}

// oneRobotFreshShots is Setup's First style on a fresh line, its position a
// 1‑Robot Swap as First style opens it: both stagings, the Staging box's
// first and next; then No staging picked, the line under the picks (brief M
// answer 2).
func oneRobotFreshShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const todo = "First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured"
	first := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want, clicks: append([]string{`[data-act="setup-style"]`}, clicks...)},
			state, what, "no mock: brief M answer 2", todo)
	}
	return []shotSpec{
		first("f-first-style-both-1440", "Setup › First style: SYN-OF-01 a 1‑Robot Swap as it opens, both stagings", "Picked for you"),
		first("g-first-style-no-staging-1440", "the same, No staging picked: the line under the picks", "stands empty longer",
			`[data-act="fs-pick"][data-pick="staging"]`, `#pd-pop .picker-row[data-value="-"]`),
	}
}

// pickerRecipe is the recipe saved from the picker line's running style: the
// HMI composer's card, and the style its Go changes over to.
const pickerRecipe = "Picker line recipe"

// pickerLine is the four swap types on one line (fixtureCells' picker
// cells): every claim from SYN-PK-IN to SYN-PK-OUT.
func pickerLine() []domain.CellPosition {
	const in, out = "SYN-PK-IN", "SYN-PK-OUT"
	claim := func(mode protocol.SwapMode, paired, staging, park string) *domain.CellClaim {
		return &domain.CellClaim{SwapMode: string(mode), PairedCoreNode: paired, InboundStaging: staging,
			OutboundStaging: park, InboundSource: in, OutboundDestination: out}
	}
	return []domain.CellPosition{
		fxAt("SYN-PK-1R", 1, 0, 0, 1, claim(protocol.SwapModeSingleRobot, "", "SYN-SLN-P1", "SYN-SLN-P2")),
		fxAt("SYN-PK-2R", 2, 2.5, 0, 1, claim(protocol.SwapModeTwoRobot, "", "SYN-SLN-P3", "")),
		fxAt("SYN-PK-IX", 3, 5.0, 0, 1, claim(protocol.SwapModeTwoRobotPressIndex, "SYN-PK-IXB", "", "")),
		fxBack(fxAt("SYN-PK-IXB", 4, 5.0, 0.6, 0, nil)),
		fxAt("SYN-PK-SA", 5, 7.5, 0, 1, claim(protocol.SwapModeSequential, "SYN-PK-SB", "", "")),
		fxAt("SYN-PK-SB", 6, 9.0, 0, 1, claim(protocol.SwapModeSequential, "SYN-PK-SA", "", "")),
	}
}

// pickerMarks marks every claim's tool-change positions: SYN-PK-IX holds its
// own node at SYN-SLN-P4 and walks a carried-over part out to SYN-SLN-P5 and
// back; SYN-PK-SA holds at SYN-SLN-P6; SYN-PK-SB names no staging.
func pickerMarks(node string, in *processes.NodeClaimInput) {
	marks := []string{node}
	switch node {
	case "SYN-PK-IX":
		marks = append(marks, "SYN-PK-IXB")
		in.InboundStaging, in.OutboundStaging = "SYN-SLN-P4", "SYN-SLN-P5"
		in.ChangeoverCarryoverDisposition = domain.Ptr(domain.CarryoverOutboundStaging)
	case "SYN-PK-SA":
		in.InboundStaging = "SYN-SLN-P6"
	}
	in.ChangeoverEvacNodes = &marks
}

// pickerKeep keeps a staged spare at each claim's inbound staging, the one
// node keep-staged may name (claimrules.KeptSpotRefused); SYN-PK-SB keeps none.
func pickerKeep(node string, in *processes.NodeClaimInput) {
	switch node {
	case "SYN-PK-IX":
		in.InboundStaging = "SYN-SLN-P4"
	case "SYN-PK-SA":
		in.InboundStaging = "SYN-SLN-P6"
	case "SYN-PK-SB":
		return
	}
	in.KeepStagedNode = domain.Ptr(in.InboundStaging)
}

// pickerHolds picks, on no marks, where a tool change into the style holds
// the new bins: SYN-PK-IX at SYN-SLN-P4 and its back at SYN-SLN-P5,
// SYN-PK-SA at SYN-SLN-P6 (the owner's sixth answers, item 1).
func pickerHolds(node string, in *processes.NodeClaimInput) {
	switch node {
	case "SYN-PK-IX":
		in.InboundStaging = "SYN-SLN-P4"
		in.ChangeoverPairedStaging = domain.Ptr("SYN-SLN-P5")
	case "SYN-PK-SA":
		in.InboundStaging = "SYN-SLN-P6"
	}
}

// pickerAlt is an incoming style that picks spots of its own: SYN-PK-IX at
// SYN-SLN-P5 (the marked style picks SYN-SLN-P4), SYN-PK-2R at SYN-SLN-P1
// (it picks SYN-SLN-P3); nothing else.
func pickerAlt(node string, in *processes.NodeClaimInput) {
	switch node {
	case "SYN-PK-IX":
		in.InboundStaging = "SYN-SLN-P5"
	case "SYN-PK-2R":
		in.InboundStaging = "SYN-SLN-P1"
	}
}

// pickerSame is an incoming style that picks the marked style's spots
// (pickerMarks): SYN-PK-IX at SYN-SLN-P4, SYN-PK-SA at SYN-SLN-P6.
func pickerSame(node string, in *processes.NodeClaimInput) {
	switch node {
	case "SYN-PK-IX":
		in.InboundStaging = "SYN-SLN-P4"
	case "SYN-PK-SA":
		in.InboundStaging = "SYN-SLN-P6"
	}
}

// pickerOutBack marks each claim's own node with its carry-over Out and back
// (the owner's seventh answers, A2): SYN-PK-1R steps out to its own outbound
// staging, SYN-PK-2R to SYN-SLN-P4, SYN-PK-IX to SYN-SLN-P5, SYN-PK-SA to
// SYN-SLN-P6. SYN-PK-SB picks none, a blank "Out and back to", which every
// save door refuses (the owner's eighth answers): it is written Fresh bin and
// made Out and back by the fixture's sql, as a claim stored before the store
// refused it.
func pickerOutBack(node string, in *processes.NodeClaimInput) {
	in.ChangeoverEvacNodes = &[]string{node}
	in.ChangeoverCarryoverDisposition = domain.Ptr(domain.CarryoverOutboundStaging)
	if node == "SYN-PK-SB" {
		in.ChangeoverCarryoverDisposition = domain.Ptr(domain.CarryoverReplace)
	}
	switch node {
	case "SYN-PK-2R":
		in.OutboundStaging = "SYN-SLN-P4"
	case "SYN-PK-IX":
		in.OutboundStaging = "SYN-SLN-P5"
	case "SYN-PK-SA":
		in.OutboundStaging = "SYN-SLN-P6"
	}
}

// pickerOutBackShots are pickerShots' setup screens and, in the 2‑Robot
// Swap's and the Sequential A/B's Advanced sheet, the "Out and back to" pick
// open. Before A2 the sheet has no such pick: the shot shows it as drawn.
func pickerOutBackShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	specs := pickerShots(false)(t, sc, c)
	for _, n := range []string{"SYN-PK-2R", "SYN-PK-SA"} {
		specs = append(specs, pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 1500,
			svg: "#pd-svg", want: "All 6", clicks: []string{fmt.Sprintf(`[data-act="adv-open"][data-node="%s"]`, n),
				`#pd-advsheet [data-act="set-pick"][data-key="tc_out"]`}},
			"tc-carry-pick-"+n+"-1440", n+"'s carry-over Out and back: its outbound staging pick open",
			"no mock: owner's seventh answers", "the Tool change setting draws no such pick: the shot shows the sheet as drawn"))
	}
	return specs
}

// pickerHidden stores an Index Swap's outbound staging with no carry-over
// (SYN-PK-IX: SYN-SLN-P5, its hold pick SYN-SLN-P4) and marks SYN-PK-2R for a
// tool change, whose stored outbound staging the fixture's sql writes.
func pickerHidden(node string, in *processes.NodeClaimInput) {
	switch node {
	case "SYN-PK-IX":
		in.InboundStaging, in.OutboundStaging = "SYN-SLN-P4", "SYN-SLN-P5"
	case "SYN-PK-2R":
		in.ChangeoverEvacNodes = &[]string{node}
	}
}

// pickerHiddenShots are pickerShots' setup screens and the HMI composer's
// Spots step on the recipe saved from the style: each lane the card offers.
func pickerHiddenShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	specs := pickerShots(false)(t, sc, c)
	card := composerCardOf(t, sc, sc.recipes[pickerRecipe])
	hash, _ := spotsHash(card, slotParts(c, card))
	mock := func(string, string) string { return "no mock: owner's fifth answers" }
	return append(specs, spotsShots(sc, card, hash, "", mock, "SYN-SLN-P2", "SYN-SLN-P3", "SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6")...)
}

// pickerShots are the setup screens of the four swap types (the owner's fifth
// answers, rule 4: every screen rule 3 touches): the Styles tab with its
// picture, each staging pick the table draws open, each position's Advanced
// sheet (its keep-staged and Tool change settings), and the HMI composer's
// Spots step and Go (the changeover preview, which says START's refusal) on
// the recipe saved from the style. Each click state's `want` is text only
// the clicked control shows, so the frame driver makes the click.
func pickerShots(marks bool) func(t *testing.T, sc seededCell, c realCell) []shotSpec {
	return func(t *testing.T, sc seededCell, c realCell) []shotSpec {
		const mock = "no mock: owner's fifth answers"
		desk := func(state, what, want, todo string, clicks ...string) shotSpec {
			return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 1500,
				svg: "#pd-svg", want: want, clicks: clicks}, state, what, mock, todo)
		}
		// A staging pick is drawn only where the table draws its chip: two
		// blank stagings are one dash, which opens the inbound pick.
		const noChip = "the table draws no such chip on this row: the shot shows the row as drawn"
		chip := func(node, kind string) string {
			return fmt.Sprintf(`.pd-postbl [data-act="pick"][data-node="%s"][data-kind="col:staging:%s"]`, node, kind)
		}
		specs := []shotSpec{desk("styles-1440", "the Styles tab: the picture, the table's Staging column and the bar", "SYN-PK-SB", "")}
		for _, p := range []struct{ node, kind, word string }{
			{"SYN-PK-1R", "staging", "inbound"}, {"SYN-PK-1R", "parkOld", "outbound"}, {"SYN-PK-2R", "staging", "inbound"},
			{"SYN-PK-IX", "staging", "inbound"}, {"SYN-PK-IX", "parkOld", "outbound"}, {"SYN-PK-IX", "pairedStaging", "paired"},
			{"SYN-PK-SA", "staging", "inbound"}, {"SYN-PK-SB", "staging", "inbound"},
		} {
			specs = append(specs, desk("pick-"+p.node+"-"+p.word+"-1440", p.node+"'s "+p.word+" staging pick open (the table's Staging column)",
				"used by", noChip, chip(p.node, p.kind)))
		}
		for _, n := range []string{"SYN-PK-1R", "SYN-PK-2R", "SYN-PK-IX", "SYN-PK-SA", "SYN-PK-SB"} {
			specs = append(specs, desk("advanced-"+n+"-1440", n+"'s Advanced sheet: its keep-staged and Tool change settings",
				"Advanced · "+n, "", fmt.Sprintf(`[data-act="adv-open"][data-node="%s"]`, n)))
		}
		specs = append(specs, relationShot(sc, "Picker line", "relation-1280", "relation", 1280,
			"the station's picture by relation (1280)", mock))
		if !marks {
			return specs
		}
		// THE TOOL CHANGE SETTING'S PICKS (rule 2), in SYN-PK-IX's Advanced
		// sheet: the paired position's pick open and picked, the own node's
		// picked back to its source, and the carry-over's outbound pick open.
		// Each click's want is text only that state shows.
		adv := `[data-act="adv-open"][data-node="SYN-PK-IX"]`
		pick := func(key, m string) string {
			sel := `#pd-advsheet [data-act="set-pick"][data-key="` + key + `"]`
			if m != "" {
				sel += `[data-m="` + m + `"]`
			}
			return sel
		}
		row := func(v string) string { return `#pd-advpop .picker-row[data-value="` + v + `"]` }
		// Before rule 2 the sheet has no such pick: a run there shoots the
		// sheet as drawn, named -TODO.
		const noPick = "the Tool change setting draws no such pick: the shot shows the sheet as drawn"
		specs = append(specs,
			desk("tc-paired-pick-1440", "SYN-PK-IX's Tool change: SYN-PK-IXB's pick open, nothing picked (waits at source)",
				"none: waits at source", noPick, adv, pick("tc_hold", "SYN-PK-IXB")),
			desk("tc-paired-picked-1440", "the same, SYN-SLN-P6 picked for SYN-PK-IXB: the paired position's pick",
				"Unsaved changes", noPick, adv, pick("tc_hold", "SYN-PK-IXB"), row("SYN-SLN-P6")),
			desk("tc-own-picked-source-1440", "the same, SYN-PK-IX's own node set back to its source (none), and SYN-PK-IXB at SYN-SLN-P6",
				"Unsaved changes", noPick, adv, pick("tc_hold", "SYN-PK-IXB"), row("SYN-SLN-P6"), pick("tc_hold", "SYN-PK-IX"), row("-")),
			desk("tc-carry-pick-1440", "SYN-PK-IX's carry-over Out and back: its outbound staging pick open",
				"All 6", noPick, adv, pick("tc_out", "")))
		card := composerCardOf(t, sc, sc.recipes[pickerRecipe])
		parts := slotParts(c, card)
		hash, _ := spotsHash(card, parts)
		lanes := []string{"SYN-SLN-P1", "SYN-SLN-P2", "SYN-SLN-P3", "SYN-SLN-P4", "SYN-SLN-P5", "SYN-SLN-P6"}
		specs = append(specs, spotsShots(sc, card, hash, "", func(string, string) string { return mock }, lanes...)...)
		goHash := fmt.Sprintf("#compose=go;parts=%s;recipe=%s", strings.Join(parts, ","), card.ID)
		// START, LAST: it writes the changeover. What START answers is shown as
		// drawn (a started tool change, or its refusal by name), shot once.
		start := pageShot(frame{src: stationPath(sc, goHash), w: 1280, h: 800, svg: "svg.os-flow-picture", want: goStarted,
			clicks: []string{`[data-act="start"]`}}, "go-start-1280", "Go, Start pressed: what START answers for the tool change",
			mock, "what START answers is shown as drawn")
		start.once = true
		return append(specs, pageShot(frame{src: stationPath(sc, goHash), w: 1280, h: 800, svg: ".os-comp-go svg.os-flow-picture",
			want: "Start changeover", whole: true}, "go-1280", "Go: the tool change to the recipe's style, before Start: the changeover "+
			"preview, which carries START's refusal", mock, "the picture is drawn when the preview plans; a refusal is drawn alone"),
			start)
	}
}

// pickerFreshShots is Setup's First style on a line with no flow yet, its
// position in each of the four swap types: the staging picks it draws
// (owner's fifth answers, rule 3). First style has no tool change and no
// keep-staged setting.
func pickerFreshShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const todo = "First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured"
	first := func(state, what, want string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID), w: 1440, h: 900,
			svg: "#pd-svg", want: want, clicks: append([]string{`[data-act="setup-style"]`}, clicks...)},
			state, what, "no mock: owner's fifth answers", todo)
	}
	mode := func(m string) string { return fmt.Sprintf(`[data-act="fs-mode"][data-mode="%s"]`, m) }
	return []shotSpec{
		first("first-1r-1440", "Setup › First style: SYN-PF-01 a 1‑Robot Swap as it opens", "Picked for you"),
		first("first-2r-1440", "the same, set to 2‑Robot Swap", "Inbound staging", mode("two_robot")),
		first("first-ix-1440", "the same, set to Index Swap", "Paired core node", mode("two_robot_press_index")),
		first("first-seq-1440", "the same, set to Sequential A/B", "Paired core node", mode("sequential")),
	}
}

// goRecipe is the recipe saved from a Go line's running style: the HMI's Go
// changes over to it.
const goRecipe = "Go line recipe"

// goStarted is what the screen shows once START has started a changeover. A
// START shot waits for text Go itself never shows: the frame driver presses
// Start only when the page does not show its want yet, and Go says "until
// Tooling done" of a tool change's held bins (sixth answers, item 7), so
// "Tooling done" no longer marks the state after START.
const goStarted = "Changeover started"

// goFixture is a two-position 2‑Robot Swap line, each position staging at a
// lane of its own, running a style the HMI's Go changes over from: claim sets
// its marks (nil: a plain changeover), want is what the screen shows once
// START has answered, never text Go shows before it (goStarted).
func goFixture(key, code, what string, claim func(string, *processes.NodeClaimInput), want string) fixtureCell {
	in, out := "SYN-"+code+"-IN", "SYN-"+code+"-OUT"
	l1, l2 := "SYN-SLN-"+code+"1", "SYN-SLN-"+code+"2"
	return fixtureCell{
		key: key, title: "Go line: " + what,
		cell: fxCell(code, []domain.CellPosition{
			fxAt("SYN-"+code+"-L1", 1, 0, 0, 1, fxSwap(l1, in, out)),
			fxAt("SYN-"+code+"-L2", 2, 2.5, 0, 1, fxSwap(l2, in, out)),
		}, []domain.CellStaging{fxLane(l1, 0, -1.2), fxLane(l2, 2.5, -1.2)}, nil),
		opts: seedOpts{name: fxNames("Go line " + code),
			role:    func(string, string) protocol.ClaimRole { return protocol.ClaimRoleConsume },
			recipes: []recipeSeed{{name: goRecipe, fromStyle: true}}, parts: []string{"SYN-" + code + "-P1", "SYN-" + code + "-P2"},
			claim: claim},
		shots: goShots(want),
	}
}

// markOwn marks a claim's own node for a tool change, and an Index Swap's
// back position with it.
func markOwn(node string, in *processes.NodeClaimInput) {
	marks := []string{node}
	if in.SwapMode == protocol.SwapModeTwoRobotPressIndex && in.PairedCoreNode != "" {
		marks = append(marks, in.PairedCoreNode)
	}
	in.ChangeoverEvacNodes = &marks
}

// markFirst marks only a Go line's first position for a tool change: the
// other changes over as usual, on its own Release.
func markFirst(node string, in *processes.NodeClaimInput) {
	if strings.HasSuffix(node, "-L1") {
		markOwn(node, in)
	}
}

// goShots is the HMI's Go screen for the changeover to the recipe saved from
// the running style (the preview's sentences, its picture and its robot
// list), then Start pressed, shot once: the board START leaves, or its
// refusal on Go.
func goShots(want string) func(t *testing.T, sc seededCell, c realCell) []shotSpec {
	return func(t *testing.T, sc seededCell, c realCell) []shotSpec {
		const mock = "no mock: owner's fifth answers, rule 4"
		card := composerCardOf(t, sc, sc.recipes[goRecipe])
		goHash := fmt.Sprintf("#compose=go;parts=%s;recipe=%s", strings.Join(slotParts(c, card), ","), card.ID)
		start := pageShot(frame{src: stationPath(sc, goHash), w: 1280, h: 800, svg: "svg.os-flow-picture", want: want,
			clicks: []string{`[data-act="start"]`}}, "go-start-1280", "Go, Start pressed: what START answers (the board after it, or its refusal on Go)",
			mock, "what START answers is shown as drawn")
		start.once = true
		return []shotSpec{
			pageShot(frame{src: stationPath(sc, goHash), w: 1280, h: 800, svg: ".os-comp-go svg.os-flow-picture",
				want: "Start changeover", whole: true}, "go-1280", "Go: the changeover preview before Start (its sentences, picture and robot list)",
				mock, "the picture is drawn when the preview plans; a refusal is drawn alone"),
			start,
		}
	}
}

// oneRobotEqualShots is the 1‑Robot line with SYN-1R-01's outbound staging
// picked as its inbound staging, SYN-SLN-1A: the bar's answer (brief M, M6.3).
// The pick (rows No staging, SYN-SLN-1A, SYN-SLN-1B) shows no text of its own
// to wait for, so only the state after it is shot. SYN-SLN-1A is taken as the
// row two before the list's count: a row's value is its index, and a tree
// whose pick has no No staging row (before brief M answer 2) numbers it 0.
func oneRobotEqualShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: brief M, M6.3"
	chip := `.pd-postbl [data-act="pick"][data-node="SYN-1R-01"][data-kind="col:staging:parkOld"]`
	return []shotSpec{
		pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 900, svg: "#pd-svg",
			want: "Unsaved changes", clicks: []string{chip, `#pd-pop .picker-row:nth-last-child(3)`}}, "equal-picked-1440",
			"SYN-1R-01's outbound staging set to SYN-SLN-1A, its inbound staging: the bar", mock, ""),
	}
}

// keepMovedShots is SYN-PK-2R's Advanced sheet keeping its spare at its
// inbound staging, then the spot moved to SYN-SLN-P4: the bar's answer (the
// second answers, 1b; claimrules.KeptSpotRefused). The pick open shows no
// text of its own to wait for, so it is not shot.
func keepMovedShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: owner's second answers, 1b"
	adv := `[data-act="adv-open"][data-node="SYN-PK-2R"]`
	pick := `#pd-advsheet [data-act="set-pick"][data-key="keep_staged_node"]`
	const noPick = "the sheet draws no keep-staged pick there: the shot shows the sheet as drawn"
	desk := func(state, what, want, todo string, clicks ...string) shotSpec {
		return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 1500,
			svg: "#pd-svg", want: want, clicks: clicks}, state, what, mock, todo)
	}
	return []shotSpec{
		desk("advanced-SYN-PK-2R-1440", "SYN-PK-2R's Advanced sheet: keep-staged at SYN-SLN-P3, its inbound staging",
			"Advanced · SYN-PK-2R", "", adv),
		desk("keep-moved-1440", "SYN-PK-2R's keep-staged spot moved to SYN-SLN-P4, not its inbound staging: the sheet and the bar",
			"Unsaved changes", noPick, adv, pick, `#pd-advpop .picker-row[data-value="SYN-SLN-P4"]`),
	}
}

// noArmShots is the line with a stored simple claim: the Styles tab, and
// SYN-NA-L2's row clicked, its robot work lists (the preview's steady
// orders, or the refusal by name: brief M answer 3).
func noArmShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	const mock = "no mock: brief M answer 3"
	src := fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID)
	return []shotSpec{
		pageShot(frame{src: src, w: 1440, h: 900, svg: "#pd-svg", want: "SYN-NA-L2"}, "styles-1440",
			"the Styles tab: SYN-NA-L1 a 2‑Robot Swap, SYN-NA-L2 stored as simple", mock, ""),
		pageShot(frame{src: src, w: 1440, h: 900, svg: "#pd-svg", want: "Robot work lists",
			clicks: []string{`.pd-postbl [data-row="SYN-NA-L2"] td:not(.pos)`}, scroll: "Robot work lists"},
			"work-list-1440", "SYN-NA-L2's row clicked: its robot work lists", mock, ""),
	}
}

// homeFreshShots is Setup's First style on a fresh line through its home,
// its one position set to 2‑Robot Swap, and its inbound staging pick open
// (brief G C).
func homeFreshShots(t *testing.T, sc seededCell, c realCell) []shotSpec {
	return []shotSpec{
		homeFreshFirst(sc, "first-style-1440", "Setup › First style: SYN-HF-01 set to 2‑Robot Swap"),
		homeFreshFirst(sc, "staging-pick-1440", "the same, its Inbound staging pick open", `[data-act="fs-pick"][data-pick="staging"]`),
	}
}

// homeFreshFirst is one First style state: SYN-HF-01 set to 2‑Robot Swap,
// then the clicks.
func homeFreshFirst(sc seededCell, state, what string, clicks ...string) shotSpec {
	const todo = "First style draws no cell picture, so the frame driver cannot measure it: shot unmeasured"
	return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=setup", sc.processID), w: 1440, h: 900,
		svg: "#pd-svg", want: "Inbound staging",
		clicks: append([]string{`[data-act="setup-style"]`, `[data-act="fs-mode"][data-mode="two_robot"]`}, clicks...)},
		state, what, "no mock: brief G C", todo)
}

// stylesShot is the desktop Styles tab of the cell's process, reached once the
// page shows want (brief J J4).
func stylesShot(sc seededCell, want, what string) shotSpec {
	return pageShot(frame{src: fmt.Sprintf("/processes?process=%d#tab=flows", sc.processID), w: 1440, h: 900,
		svg: "#pd-svg", want: want}, "styles-1440", what, "no mock: brief J J4", "")
}

// ── plant A, before and after ──────────────────────────────────────────────

// u4Row is one of TestComposerShots' board pictures, at the base and here.
type u4Row struct {
	shot, style string
	base, tip   string // the copies' names in the output folder
	modes       []string
	gateOff     bool
	same        string // "identical", how they differ, or why not compared
	tipResult   shotResult
	measured    bool
}

// The board flow panels TestComposerShots photographs, and the plant A style
// each runs (u4-schematic is S003 with no scene cached).
var u4Shots = []struct{ shot, style string }{
	{"u4-press-index", "PART SYN-A-S003"},
	{"u4-two-robot-swap", "PART SYN-A-S007"},
	{"u4-schematic", "PART SYN-A-S003"},
}

func plantAU4(t *testing.T, out string) []u4Row {
	t.Helper()
	baseDir, tipDir := os.Getenv("SPOTS_U4_BASE"), os.Getenv("SPOTS_U4_TIP")
	if baseDir == "" || tipDir == "" {
		return nil
	}
	baseTree := os.Getenv("SPOTS_U4_BASE_TREE")
	if baseTree == "" {
		baseTree = "base"
	}
	fx := scenefixtures.A()
	modesOf := func(style string) []string {
		var id int64
		for _, s := range fx.Styles {
			if s.Name == style {
				id = s.ID
			}
		}
		var modes []string
		for _, c := range fx.StyleNodeClaims {
			if c.StyleID == id && !slices.Contains(modes, c.SwapMode) {
				modes = append(modes, c.SwapMode)
			}
		}
		return modes
	}
	var rows []u4Row
	for _, u := range u4Shots {
		r := u4Row{shot: u.shot, style: u.style, base: "plantA-" + u.shot + "-" + baseTree + ".png",
			tip: "plantA-" + u.shot + "-tip.png", modes: modesOf(u.style), gateOff: true}
		for _, m := range r.modes {
			r.gateOff = r.gateOff && !changeoverMode(m)
		}
		a, errA := os.ReadFile(filepath.Join(baseDir, u.shot+".png"))
		b, errB := os.ReadFile(filepath.Join(tipDir, u.shot+".png"))
		switch {
		case errA != nil || errB != nil:
			r.same = fmt.Sprintf("not compared: base %v, tip %v", errA, errB)
			t.Errorf("%s: %s", u.shot, r.same)
		default:
			must(t, os.WriteFile(filepath.Join(out, r.base), a, 0o644), "copy "+r.base)
			must(t, os.WriteFile(filepath.Join(out, r.tip), b, 0o644), "copy "+r.tip)
			r.same = pixelDiff(a, b)
			if r.gateOff && r.same != "identical" {
				t.Errorf("%s: plant A's cell under %s is one the scope gate leaves alone, and its picture changed: %s",
					u.shot, u.style, r.same)
			}
		}
		if raw, err := os.ReadFile(filepath.Join(tipDir, u.shot+".png.measure.json")); err == nil {
			if json.Unmarshal(raw, &r.tipResult) == nil {
				r.measured = true
			}
		}
		rows = append(rows, r)
	}
	return rows
}

// pixelDiff says whether two PNGs draw the same pixels, and if not how many
// differ and where.
func pixelDiff(a, b []byte) string {
	ia, errA := png.Decode(bytes.NewReader(a))
	ib, errB := png.Decode(bytes.NewReader(b))
	if errA != nil || errB != nil {
		return fmt.Sprintf("not decoded: %v / %v", errA, errB)
	}
	ra, rb := ia.Bounds(), ib.Bounds()
	if ra != rb {
		return fmt.Sprintf("different sizes: %dx%d before, %dx%d after", ra.Dx(), ra.Dy(), rb.Dx(), rb.Dy())
	}
	n := 0
	box := image.Rectangle{}
	for y := ra.Min.Y; y < ra.Max.Y; y++ {
		for x := ra.Min.X; x < ra.Max.X; x++ {
			r1, g1, b1, a1 := ia.At(x, y).RGBA()
			r2, g2, b2, a2 := ib.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
				n++
				box = box.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if n == 0 {
		return "identical"
	}
	return fmt.Sprintf("%d pixels differ, within x %d–%d, y %d–%d", n, box.Min.X, box.Max.X, box.Min.Y, box.Max.Y)
}

// ── INDEX.md ───────────────────────────────────────────────────────────────

func fixtureIndex(rows []cellRow, u4 []u4Row, stale []string) string {
	var b strings.Builder
	pngs, ok, todo := 0, 0, 0
	for _, r := range rows {
		for _, s := range r.shots {
			pngs++
			switch {
			case s.TODO != "":
				todo++
			case s.Result.ok():
				ok++
			}
		}
	}
	tree := os.Getenv("SPOTS_SHOTS_TREE")
	if tree == "" {
		tree = "(tree not given)"
	}
	fmt.Fprintf(&b, "# Fixture shots at %s\n\n", tree)
	fmt.Fprintf(&b, "Written by `TestFixtureShots` (`scripts/real-cell-shots.sh --fixtures`) on %s. %d PNGs of the "+
		"fixtures: the overlap check is ok on %d and has findings on %d; %d wait on another lane (`-TODO`, the shot "+
		"shows what this tree draws there). Plant A before and after: %d pairs.\n\n",
		time.Now().Format("2006-01-02 15:04"), pngs, ok, pngs-ok-todo, todo, len(u4))
	b.WriteString("The cells are synthetic and committed in `shingo-edge/www/fixture_shots_test.go`: invented round " +
		"coordinates in the real cells' shapes, node names only, SYN- parts. Each is a fresh Edge seeded through the " +
		"store's own writes and served whole; the HMI states are the real station page at 1280x800, the drafts the real " +
		"desktop at 1440x900, `relation-*` the product's renderer through the relation driver. The overlap check is " +
		"measured in the browser on every PNG (cards overlapping, a card's text or mark outside its card, text over " +
		"text, anything past the picture's edge, the width against the frame). The mock is " +
		"`MOCK-recipe-groups-2026-10-22.html` (tab 1 the engineer, tab 2 the operator), which draws Press 6 only.\n\n")
	if len(stale) > 0 {
		fmt.Fprintf(&b, "Not from this run (an earlier run's, left in the folder): %s.\n\n", strings.Join(stale, ", "))
	}
	for _, r := range rows {
		r.markdown(&b)
	}
	b.WriteString("### Plant A's board flow panel, before and after\n\n")
	if len(u4) == 0 {
		b.WriteString("Not run in this pass (SPOTS_U4_BASE and SPOTS_U4_TIP unset).\n\n")
		return b.String()
	}
	b.WriteString("TestComposerShots' u4- shots (synthetic plant A, station screen-a4, the board's flow panel), " +
		"from a run at the base and a run at this tree, compared pixel for pixel. A cell the scope gate leaves on " +
		"today's picture must be identical; a changeover cell is drawn by relation now and is expected to change. " +
		"The overlap check is this tree's (TestComposerShots writes it beside each u4 PNG).\n\n")
	b.WriteString("| Before | After | Style (modes) | Scope gate | Before → after | Overlap check, after |\n|---|---|---|---|---|---|\n")
	for _, r := range u4 {
		var words []string
		for _, m := range r.modes {
			words = append(words, domain.SwapModeWord(protocol.SwapMode(m)))
		}
		gate := "relation picture"
		if r.gateOff {
			gate = "today's picture: must be identical"
		}
		check := "not measured (no measurement beside the tip's PNG)"
		if r.measured {
			check = r.tipResult.line()
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s (%s) | %s | %s | %s |\n", r.base, r.tip, r.style,
			strings.Join(words, ", "), gate, mdCell(r.same), mdCell(check))
	}
	b.WriteString("\n")
	return b.String()
}
