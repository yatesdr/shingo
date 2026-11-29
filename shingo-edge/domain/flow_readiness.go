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
	// (composer-model.js setupNotes; brief J decision 5); FindingStartCheck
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

// ValidateFlowPartsPlaced answers a question the per-cell validator cannot:
// does every part this style runs have a position to run on? (Owner ruling
// R8, 2026-09-12.)
//
// WHY IT IS A FINDING AND NOT A REFUSAL. An apply that leaves parts unplaced
// SAVES (ruling R8; TestSaveFlow_APartLeftWithNoPositionIsAFindingAndStillSaves):
// the engineer is mid-way through moving a part's flow onto a new shape, and a
// half-finished flow on a screen is not a reason to lose the work. The finding
// is there because a style that lost a part without anyone saying so should
// not be run as it stands: after a changeover to it, no position is fed that
// part. It reports as an error finding, which the bar and the set-up card
// show; nothing refuses it. Nothing at START reads it: once saved, the flow
// no longer names the part, so only the screens hold it.
// SaveFlow takes such a flow; the desktop's Styles Save waits until the part
// is placed or taken off (processes-desktop.popover-acts.test.js, "a part
// taken off a saved flow"), so it is not marked FindingStartCheck.
//
// stored is the style's flow as the database holds it; draft is the flow the
// request would leave behind. A payload code that stored names and draft does
// not is a part the flow no longer carries. Read that way round on purpose:
// the style's parts are its claims — there is no other record of what a style
// runs — so the only honest "this part lost its position" is the comparison
// with what the style had a moment ago.
//
// TAKEN OFF IS NOT LOST (owner ruling, 2026-10-06). takenOff is the payload
// codes the engineer took off this flow in the draft — the composer's "take
// it off this flow" — named by the request, never stored. A part the
// engineer took off did not lose its position; the finding exists for the
// one that went missing without anyone saying so. So lost = stored - placed
// - takenOff, and a code in takenOff the stored flow never ran changes
// nothing.
//
// __empty__ is not a part. It is how a flow says a position is deliberately
// clear, and a finding about it would be a finding about nothing.
//
// One finding for all of them, with no node: the answer to "which position?"
// is the whole point of the finding, so naming one would be inventing it.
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
