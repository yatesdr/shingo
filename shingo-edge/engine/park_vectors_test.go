package engine

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"shingo/protocol"
	"shingo/shared/parkvectors"
	"shingoedge/store/processes"
)

var updateParkVectors = flag.Bool("update-park-vectors", false,
	"rewrite shared/parkvectors/vectors.json from the step builders")

// parkVectorsPath is the shared file, from this package's directory.
var parkVectorsPath = filepath.Join("..", "..", "shared", "parkvectors", "vectors.json")

// parkRouting is one way a line's claim can route through a dedicated loader:
// the line's role, where the outgoing part comes from, is staged, and goes;
// and where the incoming part of a part change comes from, is staged, and
// goes. The node names are parkvectors' roles.
type parkRouting struct {
	name                    string
	role                    protocol.ClaimRole
	source, staging, dest   string
	toSource, toStaging, to string
}

// parkRoutings are the routings whose legs reach the loader park. A consume
// line's source hands it fulls and its destination takes the spent cart:
//   - staged: the sim's WELD-5 rig (plants/master.yaml ALN_008), source and
//     destination the part's home, staging between;
//   - home-staging: the home is the source, the staging and the destination
//     (the line brief G's part A runs);
//   - home-return: a market feeds the line and the spent cart goes home;
//   - home-fed: the home feeds the line and the spent cart goes elsewhere;
//   - home-nostage: the home is the source and the destination, and inbound
//     staging is blank (No staging: a 2-Robot Swap's Robot 1 waits under the
//     new bin on its home, design round 8's same-place return; a 1-Robot
//     Swap's is rule 8's direct trip, so its outbound staging is blank too);
//   - group-home-staging: source and destination the loader's group, inbound
//     staging the exact home (rule 1's shape). GROUP stands for a node group
//     holding the loader's homes and buffers; Core's walk builds it
//     (TestLoaderPark_EveryBuilderLeg).
//
// A produce line's source hands it empties (its fetches are Empty) and its
// destination takes the full it made; through a loader's homes that is an
// unloader whose home holds the empty its last full left. The same shapes,
// prefixed produce-.
var parkRoutings = []parkRouting{
	{name: "staged", role: protocol.ClaimRoleConsume, source: "HOME", staging: "STAGE", dest: "HOME",
		toSource: "HOME-B", toStaging: "STAGE", to: "HOME-B"},
	{name: "home-staging", role: protocol.ClaimRoleConsume, source: "HOME", staging: "HOME", dest: "HOME",
		toSource: "HOME-B", toStaging: "HOME-B", to: "HOME-B"},
	{name: "home-return", role: protocol.ClaimRoleConsume, source: "MARKET", staging: "STAGE", dest: "HOME",
		toSource: "MARKET-B", toStaging: "STAGE", to: "HOME-B"},
	{name: "home-fed", role: protocol.ClaimRoleConsume, source: "HOME", staging: "STAGE", dest: "OUT",
		toSource: "HOME-B", toStaging: "STAGE", to: "OUT"},
	{name: "produce-staged", role: protocol.ClaimRoleProduce, source: "HOME", staging: "STAGE", dest: "HOME",
		toSource: "HOME-B", toStaging: "STAGE", to: "HOME-B"},
	{name: "produce-home-staging", role: protocol.ClaimRoleProduce, source: "HOME", staging: "HOME", dest: "HOME",
		toSource: "HOME-B", toStaging: "HOME-B", to: "HOME-B"},
	{name: "produce-home-return", role: protocol.ClaimRoleProduce, source: "MARKET", staging: "STAGE", dest: "HOME",
		toSource: "MARKET-B", toStaging: "STAGE", to: "HOME-B"},
	{name: "produce-home-fed", role: protocol.ClaimRoleProduce, source: "HOME", staging: "STAGE", dest: "OUT",
		toSource: "HOME-B", toStaging: "STAGE", to: "OUT"},
	{name: "home-nostage", role: protocol.ClaimRoleConsume, source: "HOME", dest: "HOME",
		toSource: "HOME-B", to: "HOME-B"},
	{name: "produce-home-nostage", role: protocol.ClaimRoleProduce, source: "HOME", dest: "HOME",
		toSource: "HOME-B", to: "HOME-B"},
	{name: "group-home-staging", role: protocol.ClaimRoleConsume, source: "GROUP", staging: "HOME", dest: "GROUP",
		toSource: "GROUP", toStaging: "HOME-B", to: "GROUP"},
	{name: "produce-group-home-staging", role: protocol.ClaimRoleProduce, source: "GROUP", staging: "HOME", dest: "GROUP",
		toSource: "GROUP", toStaging: "HOME-B", to: "GROUP"},
}

// buildParkVectors is every complex leg the Edge builds for a line on each
// routing: the steady state as REQUEST makes it (steadyCell, the
// preview's walk of the request-time builders, Order B and the sequential
// backfill included), the part change (BuildSwapChangeoverSteps, the planner's
// one switch), and the changeover's single legs (the drop's staged release, a
// tool change's leg). The stage and the staged delivery the hand-walked buttons
// made went with them (brief J J2). Pairs name each other, as the doors that
// mint both uuids send them. Every leg names LINE as its process node, as
// every builder's caller does (claim.CoreNodeName, diff.CoreNodeName).
//
// The modes are the mode table's (protocol.ConfigurableSwapModes), so a mode
// added there enters the vectors, and Core's TestLoaderPark_EveryBuilderLeg
// stays red until each of its legs is pinned. A mode that builds no leg on a
// routing fails by name: a builder that refuses the routing would otherwise
// drop its rows without a word.
func buildParkVectors(t *testing.T) []parkvectors.Case {
	t.Helper()
	var out []parkvectors.Case
	built := map[string]int{} // routing/mode -> legs built
	add := func(r parkRouting, mode, phase, leg, payload, sibling string, steps []protocol.ComplexOrderStep) {
		if len(steps) == 0 {
			return
		}
		built[r.name+"/"+mode]++
		raw, err := json.Marshal(steps)
		if err != nil {
			t.Fatalf("%s/%s/%s/%s: %v", r.name, mode, phase, leg, err)
		}
		out = append(out, parkvectors.Case{Name: parkCaseName(r.name, mode, phase, leg), Config: r.name,
			Role: string(r.role), Mode: mode, Phase: phase, Leg: leg, PayloadCode: payload, ProcessNode: "LINE",
			Sibling: sibling, Steps: raw})
	}
	pair := func(r parkRouting, mode, phase, a, b string, stepsA, stepsB []protocol.ComplexOrderStep) (string, string) {
		if len(stepsA) == 0 || len(stepsB) == 0 {
			return "", ""
		}
		return parkCaseName(r.name, mode, phase, b), parkCaseName(r.name, mode, phase, a)
	}
	for _, r := range parkRoutings {
		for _, mode := range protocol.ConfigurableSwapModes() {
			from := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: r.role,
				InboundSource: r.source, InboundStaging: r.staging, OutboundDestination: r.dest, PayloadCode: "PART-X"}
			if mode == protocol.SwapModeSingleRobot && r.staging != "" {
				from.OutboundStaging = "OSTAGE" // both stagings or neither
			}
			if mode == protocol.SwapModeTwoRobotPressIndex {
				from.PairedCoreNode = "PAIR"
			}
			to := *from
			to.InboundSource, to.InboundStaging, to.OutboundDestination, to.PayloadCode = r.toSource, r.toStaging, r.to, "PART-Y"
			m := string(mode)

			cell := steadyCell(from)
			var stepsA, stepsB []protocol.ComplexOrderStep
			for _, l := range cell.Legs {
				switch {
				case l.Kind != SteadyKindComplex:
				case l.Leg == SteadyLegA:
					stepsA = l.Steps
				case l.Leg == SteadyLegB:
					stepsB = l.Steps
				default:
					add(r, m, "steady", "backfill", "PART-X", "", l.Steps)
				}
			}
			sibA, sibB := pair(r, m, "steady", "A", "B", stepsA, stepsB)
			add(r, m, "steady", "A", "PART-X", sibA, stepsA)
			add(r, m, "steady", "B", "PART-X", sibB, stepsB)

			c := BuildSwapChangeoverSteps(from, &to, "", "LINE")
			if c.supply != nil && c.evac != nil {
				supplyPayload := "PART-Y"
				if c.supply.Complex.PayloadCode != "" {
					supplyPayload = "PART-X"
				}
				sibS, sibE := pair(r, m, "changeover", "supply", "evac", c.SupplySteps(), c.EvacSteps())
				add(r, m, "changeover", "supply", supplyPayload, sibS, c.SupplySteps())
				add(r, m, "changeover", "evac", "PART-X", sibE, c.EvacSteps())
			} else {
				payloadA := "PART-Y"
				if c.supply != nil && c.supply.Complex.PayloadCode != "" {
					payloadA = "PART-X"
				}
				sibA, sibB := pair(r, m, "changeover", "A", "B", c.SupplySteps(), c.EvacSteps())
				add(r, m, "changeover", "A", payloadA, sibA, c.SupplySteps())
				add(r, m, "changeover", "B", "PART-X", sibB, c.EvacSteps())
			}
		}
		// The changeover's single legs read no mode.
		from := &processes.NodeClaim{CoreNodeName: "LINE", Role: r.role, InboundSource: r.source,
			InboundStaging: r.staging, OutboundDestination: r.dest, PayloadCode: "PART-X"}
		to := *from
		to.InboundSource, to.InboundStaging, to.OutboundDestination, to.PayloadCode = r.toSource, r.toStaging, r.to, "PART-Y"
		add(r, "any", "changeover", "drop-release", "PART-X", "", BuildStagedReleaseSteps(from))
		add(r, "any", "changeover", "tooling", "PART-X", "",
			buildToolingEvacSteps("LINE", from.OutboundDestination, from, &to, from.InboundStaging))
	}
	for _, r := range parkRoutings {
		for _, mode := range protocol.ConfigurableSwapModes() {
			if built[r.name+"/"+string(mode)] == 0 {
				t.Errorf("mode %s builds no leg on routing %s: its steady swap and its part change both came "+
					"back empty, so the park vectors would leave it out. Give the routing what the mode's "+
					"builders need, or say here why the mode has no leg through a loader", mode, r.name)
			}
		}
	}
	if t.Failed() {
		t.FailNow() // never write a file that lost a mode
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func parkCaseName(routing, mode, phase, leg string) string {
	return routing + "/" + mode + "/" + phase + "/" + leg
}

// TestParkVectors_AreTheBuildersShapes is the Edge half of the park's pins:
// the shared file is exactly what the builders write today. Core's docker test
// runs every case through its loader park (TestLoaderPark_EveryBuilderLeg).
func TestParkVectors_AreTheBuildersShapes(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildParkVectors(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateParkVectors {
		if err := os.WriteFile(parkVectorsPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !bytes.Equal(got, parkvectors.Raw()) {
		t.Fatalf("shared/parkvectors/vectors.json is stale against the step builders. Regenerate it:\n" +
			"  cd shingo-edge && go test ./engine/ -run TestParkVectors_AreTheBuildersShapes -update-park-vectors\n" +
			"and run Core's TestLoaderPark_EveryBuilderLeg (docker) on the new file: a new or changed leg needs " +
			"its placement pinned there.")
	}
}
