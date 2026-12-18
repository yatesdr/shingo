package comingvectors

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed rest.json
var restRaw []byte

// RestCase is one leg the Edge's builders write, cut at every point it can
// rest: its steps as built, the node sets a process is known by (process: the
// claim's own node, Core's process_node; positions: the claim's positions;
// cell: the positions and both staging nodes, the Edge's departure set) and,
// for every done count from none to all, what protocol.Arriving and
// protocol.Departed say of the steps still to run over each set. Both
// modules read the rest at a cut the same way: Core over steps_json and
// steps_done, the Edge over the steps it built or a plan Core sent.
//
// PIN: TestRestVectors_AreTheBuildersCuts, TestRestVectors_TheEdgesReadersAgree
type RestCase struct {
	Name     string              `json:"name"`
	Steps    json.RawMessage     `json:"steps"`
	NodeSets map[string][]string `json:"node_sets"`
	Cuts     []Cut               `json:"cuts"`
}

// Cut is one rest: Done steps have run, and the answers over steps[Done:],
// keyed by the node set's name.
type Cut struct {
	Done     int             `json:"done"`
	Arriving map[string]bool `json:"arriving"`
	Departed map[string]bool `json:"departed"`
}

// RestCases is the checked-in rest file, decoded.
func RestCases() ([]RestCase, error) {
	var out []RestCase
	if err := json.Unmarshal(restRaw, &out); err != nil {
		return nil, fmt.Errorf("comingvectors rest: %w", err)
	}
	return out, nil
}

// RestRaw is the checked-in rest file as bytes, for the Edge's staleness check.
func RestRaw() []byte { return restRaw }
