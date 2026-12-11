// Package parkvectors holds every leg the Edge's step builders write for a
// line whose routing runs through a dedicated loader's home, so Core reads the
// legs themselves rather than hand copies. The Edge writes the file from its
// builders; it is not edited by hand. Core's dispatch tests run each case
// through the loader park and the plant-check probe, and Core's /test-orders
// page (www buildPageSwap, in the production binary) sends one routing's steady
// legs per role, as they were when Core was built. Node names are roles Core
// maps onto its fixture: LINE, PAIR (a press's back position), HOME and HOME-B
// (the two parts' homes on the loader), STAGE, OSTAGE, OUT, MARKET, MARKET-B.
//
// PIN: TestParkVectors_AreTheBuildersShapes, TestLoaderPark_EveryBuilderLeg, TestTestOrdersSwapsAreTheEdgesShapes
package parkvectors

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed vectors.json
var raw []byte

// Case is one leg as the Edge sends it: the routing it was built from (Config),
// the line's role on it (consume or produce: Core's walk stands fulls or
// empties on the homes and markets by it), its mode and phase, which leg it
// is, the order's payload, the process node, its partner's case name when the
// Edge sends it as one of a pair, and its steps.
type Case struct {
	Name        string          `json:"name"`
	Config      string          `json:"config"`
	Role        string          `json:"role"`
	Mode        string          `json:"mode"`
	Phase       string          `json:"phase"`
	Leg         string          `json:"leg"`
	PayloadCode string          `json:"payload_code"`
	ProcessNode string          `json:"process_node"`
	Sibling     string          `json:"sibling,omitempty"`
	Steps       json.RawMessage `json:"steps"`
}

// Cases is the checked-in file, decoded.
func Cases() ([]Case, error) {
	var out []Case
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parkvectors: %w", err)
	}
	return out, nil
}

// Raw is the checked-in file as bytes, for the Edge's staleness check.
func Raw() []byte { return raw }
