// Package parkvectors holds every leg the Edge's step builders write for a line
// (consume or produce) whose routing runs through a dedicated loader's home, so
// Core can read the legs themselves rather than hand copies of them.
//
// The Edge writes the file from its own builders (shingo-edge/engine
// TestParkVectors_AreTheBuildersShapes, which fails when the file is stale and
// says how to regenerate it). Never edit it by hand. Two Core readers:
//   - the loader park's pins: each case through intake and a scan pass, pinned
//     where the park lands it (shingo-core/dispatch
//     TestLoaderPark_EveryBuilderLeg, docker);
//   - Core's /test-orders page, in the production binary: its swap forms send
//     the steady legs of one routing per role (home-fed, produce-home-fed),
//     their node names put onto the form's fields (shingo-core/www
//     buildPageSwap, pinned by TestTestOrdersSwapsAreTheEdgesShapes). The page
//     sends the shapes as they were when Core was built, so a Core built
//     before an Edge builder change sends the old ones until it is rebuilt.
//
// Node names are roles, not plant nodes: LINE (the claim's own node, the
// process node every leg names), PAIR (an index press's back position), HOME
// (the line's part's pinned home on the loader), HOME-B (the incoming part's
// home on the same loader), STAGE and OSTAGE (inbound and outbound staging,
// not loader members), OUT (an outbound that is not a loader member), MARKET
// and MARKET-B (markets for the two parts, not loader members). Core maps each
// role onto its fixture's node.
//
// It lives in shared/ for the reason comingvectors does: the one module both
// shingo-core and shingo-edge import, embedded so a missing file is a compile
// error. A leg's steps are kept as the JSON the builders wrote, so this package
// needs no protocol import.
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
