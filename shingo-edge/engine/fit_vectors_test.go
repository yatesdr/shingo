package engine

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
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
		testutil.MustNoErr(t, a.Err, "the changeover plan")
		for _, o := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			if o != nil {
				out = append(out, fitLeg(t, o.Complex.PayloadCode, o.Complex.Steps))
			}
		}
	}
	return out
}

// TestFitVectors_SentIsTheEdgesPlan: the shared file's sent plans are what the
// Edge's builders send today, one for all floors, each fetch of a kept line
// naming its spot. Core's fit is judged from them. The edge plans beside them
// are kept as written: what the Edge made of each floor when it chose from its
// own copy, which no builder makes any more.
func TestFitVectors_SentIsTheEdgesPlan(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "read the fit vectors")
	shapes, asked := map[string]fitShape{}, map[string]bool{}
	for _, s := range fitShapes() {
		shapes[s.name] = s
	}
	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, c := range cases {
		s, ok := shapes[c.Shape]
		if !ok {
			t.Fatalf("%s: no shape of that name", c.Name)
		}
		asked[c.Shape] = true
		c.Sent = fitSent(t, s, c)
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
