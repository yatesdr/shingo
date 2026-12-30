package engine

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingoedge/store/processes"
)

var updateRestVectors = flag.Bool("update-rest-vectors", false,
	"rewrite shared/comingvectors/rest.json from the step builders")

// restVectorsPath is the shared rest file, from this package's directory.
var restVectorsPath = filepath.Join("..", "..", "shared", "comingvectors", "rest.json")

// restClaim is the claim buildComingVectors builds a mode's legs for, as far
// as its node sets go: the line, the paired back for every mode but
// single_robot, and both staging nodes. Role and refill move no node.
func restClaim(mode protocol.SwapMode) *processes.NodeClaim {
	claim := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, InboundStaging: "IN-STG",
		OutboundStaging: "OUT-STG"}
	if mode != protocol.SwapModeSingleRobot {
		claim.PairedCoreNode = "B"
	}
	return claim
}

// buildRestVectors cuts every complex leg buildComingVectors builds at every
// done count, and answers protocol.Arriving and protocol.Departed over the
// rest for each node set a process is known by: its own node (Core's
// process_node), its positions, and the Edge's cell (cellSetFor). One leg
// list for both files: a leg's mode is the first part of its name.
func buildRestVectors(t *testing.T) []comingvectors.RestCase {
	t.Helper()
	var out []comingvectors.RestCase
	for _, c := range buildComingVectors(t) {
		if c.OrderType != string(protocol.OrderTypeComplex) || len(c.Steps) == 0 {
			continue
		}
		mode := protocol.SwapMode(strings.SplitN(c.Name, "/", 2)[0])
		if !slices.Contains(protocol.ConfigurableSwapModes(), mode) {
			t.Fatalf("%s: the name does not start with a swap mode, so restClaim cannot build its claim", c.Name)
		}
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		claim := restClaim(mode)
		sets := map[string][]string{
			"process":   {claim.CoreNodeName},
			"positions": claim.Positions(),
			"cell":      cellNodes(cellSetFor(claim)),
		}
		rc := comingvectors.RestCase{Name: c.Name, Steps: c.Steps, NodeSets: sets}
		for done := 0; done <= len(steps); done++ {
			cut := comingvectors.Cut{Done: done, Arriving: map[string]bool{}, Departed: map[string]bool{}}
			for name, nodes := range sets {
				cut.Arriving[name] = protocol.Arriving(steps[done:], nodes...)
				cut.Departed[name] = protocol.Departed(steps[done:], nodes...)
			}
			rc.Cuts = append(rc.Cuts, cut)
		}
		out = append(out, rc)
	}
	return out
}

// TestRestVectors_AreTheBuildersCuts is the Edge half of the rest agreement:
// the shared rest file is exactly the builders' legs cut today. Core's
// docker test reads the same file over stored steps_json and steps_done.
func TestRestVectors_AreTheBuildersCuts(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildRestVectors(t), "", "  ")
	testutil.MustNoErr(t, err, "")
	got = append(got, '\n')
	if *updateRestVectors {
		testutil.MustNoErr(t, os.WriteFile(restVectorsPath, got, 0o644), "")
		return
	}
	if !bytes.Equal(got, comingvectors.RestRaw()) {
		t.Fatalf("shared/comingvectors/rest.json is stale against the step builders. Regenerate it:\n" +
			"  cd shingo-edge && go test ./engine/ -run TestRestVectors_AreTheBuildersCuts -update-rest-vectors\n" +
			"and run Core's rest-vector test (docker) on the new file.")
	}
}

// TestRestVectors_TheEdgesReadersAgree is the Edge's readers over the shared
// rest file, for every leg and every cut:
//
//   - the departure proof (legDepartsAt over lastCellStep) departs the leg at
//     the file's first departed cut over the cell: a pickup proof one cut
//     after its step, a final one at the end;
//   - a plan word's stamp (restDeparted) says departed exactly where the file
//     does over the cell;
//   - the receipt rule (confirmPolicy) asks one exactly when the whole leg
//     arrives at the process node (the file's first cut).
func TestRestVectors_TheEdgesReadersAgree(t *testing.T) {
	t.Parallel()
	cases, err := comingvectors.RestCases()
	testutil.MustNoErr(t, err, "the rest vectors")
	if len(cases) == 0 {
		t.Fatal("shared/comingvectors/rest.json holds no legs: nothing was compared")
	}
	for _, c := range cases {
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		claim := restClaim(protocol.SwapMode(strings.SplitN(c.Name, "/", 2)[0]))
		if len(c.Cuts) != len(steps)+1 {
			t.Fatalf("%s: %d cuts for %d steps, want one per done count", c.Name, len(c.Cuts), len(steps))
		}
		first := len(c.Cuts)
		for i, cut := range c.Cuts {
			if cut.Departed["cell"] && first == len(c.Cuts) {
				first = i
			}
			if got := restDeparted(steps, cut.Done, claim); got != cut.Departed["cell"] {
				t.Errorf("%s at done %d: restDeparted = %v, the file says %v", c.Name, cut.Done, got, cut.Departed["cell"])
			}
		}
		proof := len(steps)
		switch kind, _, ok := legDepartsAt(steps, cellSetFor(claim)); {
		case !ok:
			if idx, touches := lastCellStep(steps, cellSetFor(claim)); !touches {
				proof = 0
			} else {
				t.Errorf("%s: the departure proof cannot say when it leaves the cell (last cell step %d)", c.Name, idx)
			}
		case kind == departureKindPickup:
			idx, _ := lastCellStep(steps, cellSetFor(claim))
			proof = idx + 1
		}
		if proof != first {
			t.Errorf("%s: the departure proof departs at done %d, the file at done %d", c.Name, proof, first)
		}
		if got, want := confirmPolicy(claim, steps), !c.Cuts[0].Arriving["process"]; got != want {
			t.Errorf("%s: confirmPolicy (no receipt) = %v, the file's whole leg arriving at the line says %v",
				c.Name, got, want)
		}
	}
}
