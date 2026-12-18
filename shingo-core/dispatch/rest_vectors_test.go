package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/shared/comingvectors"
)

// TestRestVectors_CoreReadsTheRestAsTheEdgeDoes: Core reads an order's rest
// from its stored plan and steps_done (restOf), as the pair rule does
// (stillTheProcesss), and the answers over the shared rest cuts are the ones
// the Edge's builders' legs were cut with: arriving and departed over the
// process node, and departed over the positions a claim pairs.
func TestRestVectors_CoreReadsTheRestAsTheEdgeDoes(t *testing.T) {
	t.Parallel()
	cases, err := comingvectors.RestCases()
	if err != nil {
		t.Fatalf("read the rest cuts: %v", err)
	}
	if len(cases) == 0 {
		t.Fatal("the rest cuts are empty: regenerate them from shingo-edge (go test ./engine/ -run TestRestVectors_AreTheBuildersCuts -update-rest-vectors)")
	}
	cuts := 0
	for _, c := range cases {
		var steps []resolvedStep
		if err := json.Unmarshal(c.Steps, &steps); err != nil {
			t.Fatalf("%s: decode its steps: %v", c.Name, err)
		}
		process, positions := c.NodeSets["process"], c.NodeSets["positions"]
		if len(process) == 0 || len(positions) == 0 {
			t.Fatalf("%s: no process or positions node set in %v", c.Name, c.NodeSets)
		}
		for _, cut := range c.Cuts {
			cuts++
			rest := restOf(steps, cut.Done)
			if got := protocol.Arriving(rest, process...); got != cut.Arriving["process"] {
				t.Errorf("%s at %d done: Core reads arriving %v over %v, the cut says %v", c.Name, cut.Done, got, process, cut.Arriving["process"])
			}
			if got := protocol.Departed(rest, process...); got != cut.Departed["process"] {
				t.Errorf("%s at %d done: Core reads departed %v over %v, the cut says %v", c.Name, cut.Done, got, process, cut.Departed["process"])
			}
			if got := protocol.Departed(rest, positions...); got != cut.Departed["positions"] {
				t.Errorf("%s at %d done: Core reads departed %v over %v, the cut says %v", c.Name, cut.Done, got, positions, cut.Departed["positions"])
			}
		}
	}
	t.Logf("%d legs, %d cuts", len(cases), cuts)
}
