package domain

import (
	"fmt"
	"sort"
	"strings"

	"shingoedge/domain/flowspec"
)

// NodeFinding is one thing a flow's save preview reports at one node: a field
// the validator refuses, a position the changeover planner cannot plan (the
// field and the side it names; engine planFindings), or a warning.
type NodeFinding struct {
	CoreNodeName string         `json:"core_node_name"`
	Side         flowspec.Side  `json:"side"`
	Field        flowspec.Field `json:"field"`
	Severity     string         `json:"severity"`
	Message      string         `json:"message"`
	// Check names the check that raised a finding a screen draws apart from
	// the rest: FindingSetupCheck on the setup check's note (engine
	// noSpotFindings), which the composer bar draws in its warning style
	// (composer-model.js setupNotes); FindingStartCheck
	// on an error START refuses and the save does not. Blank on every other
	// finding.
	Check string `json:"check,omitempty"`
}

// FindingSetupCheck is NodeFinding.Check on the setup check's note; the
// composer reads the same word (composer-model.js SETUP_CHECK).
const FindingSetupCheck = "setup_check"

// FindingStartCheck is NodeFinding.Check on a position the planner cannot plan
// from the running style (engine planFindings): an error the save preview
// reports and SaveFlow does not check. START refuses on it; the desktop's Save
// does not (composer-model.js START_CHECK, saveRefusals).
const FindingStartCheck = "start"

// ValidateFlowPartsPlaced answers what the per-cell validator cannot: does
// every part this style runs have a position? It is an error finding, not a
// refusal: SaveFlow takes such a flow (an engineer mid-way through a reshape
// keeps the work), the desktop's Styles Save waits for the part to be placed
// or taken off, and nothing at START reads it, so it is not
// FindingStartCheck. stored is the style's flow as stored, draft what the
// request leaves; lost is stored's payload codes less draft's less takenOff
// (the codes the engineer took off this flow in the request), since a part
// taken off did not lose its position. __empty__ (a position kept clear) is
// not a part. One finding for all of them, with no node.
// PIN: TestSaveFlow_APartLeftWithNoPositionIsAFindingAndStillSaves.
func ValidateFlowPartsPlaced(stored, draft []NodeClaim, takenOff []string) []NodeFinding {
	const empty = "__empty__"
	// A FLOW WITH NO CELLS LEAVES NOTHING UNPLACED. An empty draft is a flow
	// being torn down or not yet built, and the preview already answers that
	// with "this flow fires no orders" — the same rule the model follows, so
	// the two surfaces raise this on the same drafts.
	if len(draft) == 0 {
		return nil
	}
	placed := map[string]bool{}
	for _, c := range draft {
		if c.PayloadCode != "" {
			placed[c.PayloadCode] = true
		}
	}
	off := make(map[string]bool, len(takenOff))
	for _, code := range takenOff {
		off[code] = true
	}
	var lost []string
	seen := map[string]bool{}
	for _, c := range stored {
		code := c.PayloadCode
		if code == "" || code == empty || placed[code] || off[code] || seen[code] {
			continue
		}
		seen[code] = true
		lost = append(lost, code)
	}
	if len(lost) == 0 {
		return nil
	}
	sort.Strings(lost)
	msg := fmt.Sprintf("%d parts need a position", len(lost))
	if len(lost) == 1 {
		msg = "1 part needs a position"
	}
	return []NodeFinding{{
		Side:     flowspec.SideTo,
		Field:    flowspec.PayloadCode,
		Severity: SeverityError,
		Message:  msg + ": " + strings.Join(lost, ", "),
	}}
}
