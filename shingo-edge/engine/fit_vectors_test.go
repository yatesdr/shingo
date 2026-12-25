package engine

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

var updateFitVectors = flag.Bool("update-fit-vectors", false,
	"rewrite the sent plans of shared/fitvectors/fit.json from the step builders")

var fitVectorsPath = filepath.Join("..", "..", "shared", "fitvectors", "fit.json")

// fitShape is one shape of swap the table asks of: a swap type, and what tells
// its shapes apart.
type fitShape struct {
	name string
	mode protocol.SwapMode
	edit func(*processes.NodeClaim)
	// back: the swap lifts from a second position of the line.
	back bool
	// bring: Sequential's second order, which its first one's release makes.
	bring bool
}

func fitShapes() []fitShape {
	noStaging := func(c *processes.NodeClaim) { c.InboundStaging, c.OutboundStaging = "", "" }
	refill := func(by protocol.RefillBy) func(*processes.NodeClaim) {
		return func(c *processes.NodeClaim) { c.RefillBy = by }
	}
	index := protocol.SwapModeTwoRobotPressIndex
	return []fitShape{
		{name: "single_robot", mode: protocol.SwapModeSingleRobot},
		{name: "single_robot/no staging", mode: protocol.SwapModeSingleRobot, edit: noStaging},
		{name: "two_robot", mode: protocol.SwapModeTwoRobot},
		{name: "two_robot/no staging", mode: protocol.SwapModeTwoRobot, edit: noStaging},
		{name: "sequential", mode: protocol.SwapModeSequential},
		{name: "sequential/second order", mode: protocol.SwapModeSequential, bring: true},
		{name: "index/robot 1 refills", mode: index, back: true},
		{name: "index/robot 2 refills", mode: index, edit: refill(protocol.RefillByIndexRobot), back: true},
		{name: "index/robot 3 refills", mode: index, edit: refill(protocol.RefillByOwnRobot), back: true},
		{name: "index/one position", mode: pressPositionSwapMode},
	}
}

// fitClaim is the shape's claim: LINE fed from IN through IN-STG, out through
// OUT-STG to OUT, the back at B. A kept spot is the claim's inbound staging.
func fitClaim(s fitShape, role protocol.ClaimRole, part string, keep bool) *processes.NodeClaim {
	c := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: s.mode, Role: role, PayloadCode: part,
		InboundSource: "IN", InboundStaging: "IN-STG", OutboundStaging: "OUT-STG", OutboundDestination: "OUT"}
	if s.back {
		c.PairedCoreNode = "B"
	}
	if s.edit != nil {
		s.edit(c)
	}
	if keep {
		c.InboundStaging, c.KeepStagedNode = "SPOT", "SPOT"
	}
	return c
}

func fitLeg(t *testing.T, payload string, steps []protocol.ComplexOrderStep) fitvectors.Leg {
	t.Helper()
	b, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "encode a leg")
	return fitvectors.Leg{Payload: payload, Steps: b}
}

// fitSent is the whole swap a case's line sends, whatever its floor: a REQUEST's
// legs (Sequential's second order for the shape that is that order), or START's
// for a changeover to the next part. The two doors that take a floor are handed
// the one where nothing is missing.
func fitSent(t *testing.T, s fitShape, c fitvectors.Case) []fitvectors.Leg {
	t.Helper()
	role, keep := protocol.ClaimRole(c.Role), c.Floor.Spot != "none"
	node := processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
	if c.Moment == "steady" {
		claim := fitClaim(s, role, "PART", keep)
		if s.bring {
			return []fitvectors.Leg{fitLeg(t, claim.PayloadCode, BuildSequentialBackfillSteps(claim))}
		}
		d, err := BuildSwapDispatch(&node, claim)
		testutil.MustNoErr(t, err, "the swap")
		var out []fitvectors.Leg
		for _, o := range d.Orders {
			out = append(out, fitLeg(t, claim.PayloadCode, o.Steps))
		}
		return out
	}
	plan := BuildChangeoverPlan([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap,
		FromClaim: fitClaim(s, role, "PART", false), ToClaim: fitClaim(s, role, "NEXT", keep)}},
		[]processes.Node{node}, true, map[string]bool{"LINE": true}, toolingChangeover{}, changeoverPlaces{})
	var out []fitvectors.Leg
	for _, a := range plan.Actions {
		out = append(out, fitActionLegs(t, a)...)
	}
	return out
}

// fitActionLegs is one position's planned legs.
func fitActionLegs(t *testing.T, a changeover.NodeAction) []fitvectors.Leg {
	t.Helper()
	testutil.MustNoErr(t, a.Err, "the changeover plan")
	var out []fitvectors.Leg
	for _, o := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if o != nil {
			out = append(out, fitLeg(t, o.Complex.PayloadCode, o.Complex.Steps))
		}
	}
	return out
}

// toolPlace is a place a tool change may mark in a swap type: LINE is a line's
// one node, the side of a Sequential pair that does not pull (PAIR does), or an
// index press's front (BACK behind it) or back (FRONT before it).
type toolPlace struct {
	name         string
	mode         protocol.SwapMode
	parked, back bool
}

func toolPlaces() []toolPlace {
	index := protocol.SwapModeTwoRobotPressIndex
	return []toolPlace{
		{name: "single_robot", mode: protocol.SwapModeSingleRobot},
		{name: "two_robot", mode: protocol.SwapModeTwoRobot},
		{name: "sequential", mode: protocol.SwapModeSequential},
		{name: "sequential parked side", mode: protocol.SwapModeSequential, parked: true},
		{name: "index front", mode: index},
		{name: "index back", mode: index, back: true},
	}
}

const (
	toolPartChanges = "part changes"
	toolNewBin      = "same part, new bin"
	toolOutAndBack  = "same part, out and back"
	toolNewPosition = "new position"
	toolDropped     = "position dropped"
)

// toolSetups is the tool changes the table asks of, each at every place that can
// be saved so. A bin kept lineside sends nothing, so it has no row; one part
// whose entering style alone keeps the spot sends what it does kept by both.
func toolSetups() []fitvectors.Tool {
	keeps := map[string][]string{toolPartChanges: {"both", "leaving", "entering"}, toolNewBin: {"both", "leaving"},
		toolOutAndBack: {"both"}, toolNewPosition: {"entering"}}
	var out []fitvectors.Tool
	for _, markets := range []string{"one", "two"} {
		for _, kind := range []string{toolPartChanges, toolNewBin, toolOutAndBack, toolNewPosition} {
			out = append(out, fitvectors.Tool{Kind: kind, Held: "staging", Markets: markets},
				fitvectors.Tool{Kind: kind, Held: "source", Markets: markets})
			for _, k := range keeps[kind] {
				out = append(out, fitvectors.Tool{Kind: kind, Held: "spot", Keeps: k, Markets: markets})
			}
		}
		out = append(out, fitvectors.Tool{Kind: toolDropped, Markets: markets})
	}
	return out
}

// toolFloors is the floors a setup is asked of.
func toolFloors(tool fitvectors.Tool) []fitvectors.Floor {
	spots := map[string][]string{"": {"none"}, "both": {"leaving", "right", "wrong", "bare", "coming"},
		"leaving": {"leaving", "wrong", "bare"}, "entering": {"right", "wrong", "bare", "coming"}}[tool.Keeps]
	if tool.Keeps == "both" && tool.Kind != toolPartChanges {
		spots = spots[1:] // one part: the leaving style's spare is the right one
	}
	var out []fitvectors.Floor
	for _, line := range []string{"full", "empty"} {
		for _, spot := range spots {
			out = append(out, fitvectors.Floor{Line: line, Spot: spot})
		}
	}
	return out
}

// toolClaims is the leaving and the entering style's claims for one tool change
// at LINE. A style that does not use LINE has a line of its own, OTHER.
func toolClaims(p toolPlace, role protocol.ClaimRole, tool fitvectors.Tool) (from, to []processes.NodeClaim) {
	leavingMarket, entering := "OUT", "NEXT"
	if tool.Markets == "one" {
		leavingMarket = "IN"
	}
	if tool.Kind == toolNewBin || tool.Kind == toolOutAndBack {
		entering = "PART"
	}
	claim := func(style int64, part, source, staging string, keeps bool) processes.NodeClaim {
		c := processes.NodeClaim{StyleID: style, CoreNodeName: "LINE", SwapMode: p.mode, Role: role, PayloadCode: part,
			InboundSource: source, InboundStaging: staging, OutboundDestination: leavingMarket}
		if keeps {
			c.KeepStagedNode = staging
		}
		if tool.Kind == toolOutAndBack || (p.mode == protocol.SwapModeSingleRobot && staging != "") {
			c.OutboundStaging = "OUT-STG"
		}
		switch {
		case p.back:
			c.CoreNodeName, c.PairedCoreNode, c.ChangeoverPairedStaging = "FRONT", "LINE", staging
		case p.mode == protocol.SwapModeTwoRobotPressIndex:
			c.PairedCoreNode = "BACK"
		case p.parked:
			c.PairedCoreNode = "PAIR"
		}
		return c
	}
	at := map[string]string{"staging": "IN-STG", "spot": "SPOT"}[tool.Held]
	leavingAt := at
	if tool.Keeps == "entering" {
		leavingAt = "IN-STG"
	}
	leaves := claim(1, "PART", leavingMarket, leavingAt, tool.Keeps == "both" || tool.Keeps == "leaving")
	enters := claim(2, entering, "IN", at, tool.Keeps == "both" || tool.Keeps == "entering")
	leaves.ChangeoverEvacNodes = []string{"LINE"}
	if tool.Kind == toolOutAndBack {
		leaves.ChangeoverCarryoverDisposition = domain.CarryoverOutboundStaging
	}
	other := processes.NodeClaim{StyleID: 1, CoreNodeName: "OTHER", SwapMode: protocol.SwapModeTwoRobot, Role: role,
		PayloadCode: "PART", InboundSource: "IN", OutboundDestination: "OUT"}
	switch {
	case tool.Kind == toolNewPosition:
		if p.back {
			other.CoreNodeName = "FRONT"
		}
		other.ChangeoverEvacNodes = []string{other.CoreNodeName}
		return []processes.NodeClaim{other}, []processes.NodeClaim{enters}
	case tool.Kind == toolDropped:
		other.StyleID = 2
		return []processes.NodeClaim{leaves}, []processes.NodeClaim{other}
	case p.parked:
		pulls := func(c processes.NodeClaim) processes.NodeClaim {
			c.CoreNodeName, c.PairedCoreNode, c.ChangeoverEvacNodes, c.ChangeoverCarryoverDisposition = "PAIR", "LINE", nil, ""
			return c
		}
		return []processes.NodeClaim{leaves, pulls(leaves)}, []processes.NodeClaim{enters, pulls(enters)}
	}
	return []processes.NodeClaim{leaves}, []processes.NodeClaim{enters}
}

// toolRig is an Edge that plans tool changes from claims handed to it, as the
// composer's preview of a draft does (planChangeoverFrom).
type toolRig struct {
	eng               *Engine
	process, entering int64
}

func newToolRig(t *testing.T) toolRig {
	t.Helper()
	db := testEngineDB(t)
	r := toolRig{eng: testEngine(t, db)}
	var err error
	r.process, err = db.CreateProcess("TOOL-CHANGE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	r.entering, err = db.CreateStyle("ENTERING", "", r.process)
	testutil.MustNoErr(t, err, "style")
	known := []protocol.NodeInfo{{Name: "SPOT"}, {Name: "IN"}, {Name: "OUT"}, {Name: "IN-STG"}, {Name: "OUT-STG"}}
	for i, n := range []string{"LINE", "FRONT", "BACK", "PAIR", "OTHER"} {
		_, err = db.CreateProcessNode(processes.NodeInput{ProcessID: r.process, CoreNodeName: n, Code: n, Name: n, Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(t, err, "node "+n)
		known = append(known, protocol.NodeInfo{Name: n})
	}
	r.eng.SetCoreNodes(known, true)
	r.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART": ksTypeA, "NEXT": ksTypeB}))
	return r
}

// sent is what START sends for LINE with its copy of Core's bins showing seen:
// PreviewChangeoverPlan's calls with the two styles' claims handed in.
func (r toolRig) sent(t *testing.T, from, to []processes.NodeClaim, seen fitvectors.Floor) []fitvectors.Leg {
	t.Helper()
	holds := func(node, carries, carrier string) protocol.NodeBinsRow {
		return protocol.NodeBinsRow{Node: node, Occupied: true, BinID: 1, PayloadCode: carries, BinTypeCode: carrier}
	}
	line, spot := protocol.NodeBinsRow{Node: "LINE"}, protocol.NodeBinsRow{Node: "SPOT"}
	if seen.Line == "full" {
		line = holds("LINE", "PART", ksTypeA)
	}
	switch seen.Spot {
	case "leaving":
		spot = holds("SPOT", spareCarries(&from[0]), ksTypeA)
	case "right":
		spot = holds("SPOT", spareCarries(&to[0]), map[string]string{"PART": ksTypeA, "NEXT": ksTypeB}[to[0].PayloadCode])
	case "wrong":
		spot = holds("SPOT", "OTHER", ksTypeA)
	}
	holdActableBins(t, r.eng, line, spot, holds("FRONT", "PART", ksTypeA), holds("BACK", "PART", ksTypeA),
		holds("PAIR", "PART", ksTypeA), holds("OTHER", "PART", ksTypeA))
	p, err := r.eng.planChangeoverFrom(r.process, r.entering, from, to)
	testutil.MustNoErr(t, err, "plan the tool change")
	tooling := r.eng.toolingWithCarryOuts(p.tooling, p.fromClaims, p.toClaims, p.nodes)
	var out []fitvectors.Leg
	for _, a := range BuildChangeoverPlan(p.diffs, p.nodes, true, map[string]bool{"PAIR": true}, tooling, p.places).Actions {
		if a.CoreNodeName == "LINE" {
			out = append(out, fitActionLegs(t, a)...)
		}
	}
	return out
}

// toolCases is every tool change of toolSetups on every floor, planned through
// the Edge's own doors. Places that send one plan share a case. A setup the save
// refuses is none.
func toolCases(t *testing.T) []fitvectors.Case {
	t.Helper()
	r := newToolRig(t)
	var out []fitvectors.Case
	for _, tool := range toolSetups() {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			for _, f := range toolFloors(tool) {
				first := len(out)
				for _, p := range toolPlaces() {
					if tool.Keeps != "" && (p.parked || p.back) {
						continue // the spot is not the back's, and is the same to either side of a pair
					}
					if tool.Kind == toolNewPosition && f.Line == "full" && p.mode != protocol.SwapModeTwoRobotPressIndex {
						continue // nothing stood there, and its order lifts nothing there
					}
					from, to := toolClaims(p, role, tool)
					if refused := saveRefusal(append(slices.Clone(from), to...)); refused != "" {
						t.Logf("no saved setup: %s, %s, held at %s: %s", p.name, tool.Kind, tool.Held, refused)
						continue
					}
					setup := tool
					c := fitvectors.Case{Shape: p.name, Role: string(role), Moment: "tool change", Tool: &setup, Floor: f,
						Sent: r.sent(t, from, to, f)}
					if i := slices.IndexFunc(out[first:], func(o fitvectors.Case) bool { return reflect.DeepEqual(o.Sent, c.Sent) }); i >= 0 {
						out[first+i].Shape += ", " + p.name
						continue
					}
					out = append(out, c)
				}
			}
		}
	}
	for i, c := range out {
		out[i].Name = toolCaseName(c)
	}
	return out
}

// saveRefusal is why the save refuses one of claims, "" when it takes them all.
func saveRefusal(claims []processes.NodeClaim) string {
	for _, c := range claims {
		for _, f := range domain.ValidateNodeClaim(domain.InputFromClaim(c), domain.ClaimNodeContext{}) {
			if f.Severity == domain.SeverityError {
				return f.Message
			}
		}
	}
	return ""
}

func toolCaseName(c fitvectors.Case) string {
	words := []string{c.Shape, c.Role, "tool change", c.Tool.Kind, "line " + c.Floor.Line, "spot " + c.Floor.Spot}
	if c.Tool.Keeps != "" {
		words = append(words, "kept by "+c.Tool.Keeps)
	}
	if c.Tool.Held != "" {
		words = append(words, "held at "+c.Tool.Held)
	}
	words = append(words, "markets "+c.Tool.Markets)
	return strings.Join(words, ", ")
}

// TestToolChange_OnePlanWhateverTheBinsCopyShows: START's plan for a tool change
// is the same under every floor its copy of Core's bins may show, for every
// setup of the table: what stands on the line and on the spot is Core's to read.
func TestToolChange_OnePlanWhateverTheBinsCopyShows(t *testing.T) {
	t.Parallel()
	sent := map[string]fitvectors.Case{}
	for _, c := range toolCases(t) {
		setup := c
		setup.Floor = fitvectors.Floor{}
		key := toolCaseName(setup)
		if was, ok := sent[key]; ok && !reflect.DeepEqual(was.Sent, c.Sent) {
			t.Errorf("%s\n sends %s\n where %s\n sent  %s", c.Name, c.Sent[0].Steps, was.Name, was.Sent[0].Steps)
		}
		sent[key] = c
	}
	if len(sent) < 50 {
		t.Fatalf("%d setups: the table is not asked", len(sent))
	}
}

// TestToolChange_AHeldPositionsFetchNamesItsSpot: wherever a tool change's leg
// holds, and whichever builder wrote it, the lift of the bin it sets on the line
// names the entering style's kept spot, and none where that style keeps none.
func TestToolChange_AHeldPositionsFetchNamesItsSpot(t *testing.T) {
	t.Parallel()
	named := 0
	for _, c := range toolCases(t) {
		if c.Tool.Held == "" {
			continue // the position is dropped: nothing comes
		}
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Sent[0].Steps, &steps), c.Name)
		want := ""
		if c.Tool.Keeps == "both" || c.Tool.Keeps == "entering" {
			want = "SPOT"
			named++
		}
		if fetch := steps[liftBefore(steps, lastSetDown(steps, "LINE"))]; fetch.SpareNode != want {
			t.Errorf("%s: the fetch %+v names %q, want %q", c.Name, fetch, fetch.SpareNode, want)
		}
	}
	if named == 0 {
		t.Fatal("no case keeps a spot: nothing was asked")
	}
}

// TestToolChange_ThePreviewSaysWhereTheNewBinComesFrom: over every setup of the
// table, START's preview names where the leg starts, where the held bin comes from
// and where the old one goes, and never the bin the leg may clear off its spot.
func TestToolChange_ThePreviewSaysWhereTheNewBinComesFrom(t *testing.T) {
	t.Parallel()
	clears := 0
	for _, c := range toolCases(t) {
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Sent[0].Steps, &steps), c.Name)
		if slices.ContainsFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.Takes == protocol.TakesClear }) {
			clears++
		}
		got := changeover.ToPreviewSpec(&changeover.OrderSpec{Complex: &changeover.ComplexOrderSpec{DeliveryNode: "LINE", Steps: steps}})
		want := changeover.PreviewHold{From: "IN"}
		starts := "IN"
		if slices.ContainsFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.Action == protocol.ActionPickup && s.Node == "LINE" }) {
			starts, want.ClearedTo = "LINE", map[string]string{"one": "IN", "two": "OUT"}[c.Tool.Markets]
		}
		if c.Tool.Kind == toolOutAndBack {
			want = changeover.PreviewHold{From: "LINE"}
		}
		if got.From != starts {
			t.Errorf("%s: the leg starts at %s, want %s", c.Name, got.From, starts)
		}
		if h := got.Hold; h != nil && (h.From != want.From || h.ClearedTo != want.ClearedTo) {
			t.Errorf("%s: the held bin comes from %s and the old one goes to %q, want %s and %q", c.Name, h.From, h.ClearedTo, want.From, want.ClearedTo)
		} else if h == nil && c.Tool.Held != "" {
			t.Errorf("%s: no hold is shown", c.Name)
		}
	}
	if clears == 0 {
		t.Fatal("no case clears a spot: nothing was asked")
	}
}

// TestFitVectors_SentIsTheEdgesPlan: the shared file's sent plans are what the
// Edge's builders send today, one for all floors, each fetch of a kept line
// naming its spot. Core's fit is judged from them. The edge plans beside them
// are kept as written: what the Edge made of each floor when it chose from its
// own copy, which no builder makes any more. The tool change's cases are made
// here whole (toolCases), and stand last.
func TestFitVectors_SentIsTheEdgesPlan(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "read the fit vectors")
	cases = append(slices.DeleteFunc(cases, func(c fitvectors.Case) bool { return c.Tool != nil }), toolCases(t)...)
	shapes, asked := map[string]fitShape{}, map[string]bool{}
	for _, s := range fitShapes() {
		shapes[s.name] = s
	}
	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, c := range cases {
		if c.Tool == nil {
			s, ok := shapes[c.Shape]
			if !ok {
				t.Fatalf("%s: no shape of that name", c.Name)
			}
			asked[c.Shape] = true
			c.Sent = fitSent(t, s, c)
		}
		b, err := json.Marshal(c)
		testutil.MustNoErr(t, err, c.Name)
		fmt.Fprintf(&buf, "%s%s\n", b, map[bool]string{true: ",", false: ""}[i < len(cases)-1])
	}
	buf.WriteString("]\n")
	if len(asked) != len(shapes) {
		t.Errorf("the file holds %d of the %d swap shapes", len(asked), len(shapes))
	}
	if *updateFitVectors {
		testutil.MustNoErr(t, os.WriteFile(fitVectorsPath, buf.Bytes(), 0o644), "write the fit vectors")
		return
	}
	if !bytes.Equal(buf.Bytes(), fitvectors.Raw()) {
		t.Fatal("shared/fitvectors/fit.json is stale against the step builders. Regenerate it:\n" +
			"  cd shingo-edge && go test ./engine/ -run TestFitVectors_SentIsTheEdgesPlan -update-fit-vectors\n" +
			"and run Core's TestFit_ on the new file.")
	}
}
