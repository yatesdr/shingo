package domain

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"shingo/protocol"
	"shingo/shared/swapwords"
	"shingoedge/domain/flowspec"
)

// flow_preset_shape.go — what a preset's shape is, how two shapes are
// compared, and the key that groups equal ones. A preset is a shape, never a
// part: a flow's cells less payload_code and Advanced (StripFlowPayload),
// decided here once, so the create endpoint strips before it writes, the
// drift compare ignores the part, and the candidate grouping keys on the
// stripped form. Drift compares two live flows, the preset's stored cells and
// the member style's collapsed claims, never the stored version: a claim's
// source_preset_id/version says where a flow came from, not that it still
// looks like it.

// shapeFields are the cell fields a shape is made of. Their words are the
// claim's own field names, from the one table (flowspec.Label), which the
// model's SHAPE_FIELDS reads too, so a screen and a refusal name a field
// alike. payload_code is absent, and so is Advanced: a reorder point is a
// policy on a position, not a shape, and a preset that carried one would
// apply a policy without saying so (a recipe's groups may carry one,
// RecipeAdvanced, never a cell).
var shapeFields = []struct {
	field flowspec.Field
	of    func(FlowCell) string
}{
	{flowspec.SwapMode, func(c FlowCell) string { return string(c.SwapMode) }},
	{flowspec.Role, func(c FlowCell) string { return string(c.Role) }},
	{flowspec.PairedCoreNode, func(c FlowCell) string { return c.PairedCoreNode }},
	{flowspec.InboundStaging, func(c FlowCell) string { return c.InboundStaging }},
	{flowspec.OutboundStaging, func(c FlowCell) string { return c.OutboundStaging }},
	{flowspec.InboundSource, func(c FlowCell) string { return c.InboundSource }},
	{flowspec.OutboundDestination, func(c FlowCell) string { return c.OutboundDestination }},
	{flowspec.PartialDestination, func(c FlowCell) string { return c.PartialDestination }},
	{flowspec.ChangeoverEvacNodes, func(c FlowCell) string { return strings.Join(c.ChangeoverEvacNodes, ",") }},
	{flowspec.ChangeoverPairedStaging, func(c FlowCell) string { return c.ChangeoverPairedStaging }},
	{flowspec.KeyRoute, func(c FlowCell) string { return strings.Join(c.KeyRoute, " › ") }},
}

// StripFlowPayload is the shape of a flow: a copy with the part removed from
// every cell, and the Advanced policy block dropped. A copy: the desktop hands
// it the live draft.
func StripFlowPayload(cells []FlowCell) []FlowCell {
	out := make([]FlowCell, 0, len(cells))
	for _, c := range cells {
		c.PayloadCode = ""
		c.Advanced = nil
		c.ChangeoverEvacNodes = cloneStrings(c.ChangeoverEvacNodes)
		c.KeyRoute = cloneStrings(c.KeyRoute)
		out = append(out, c)
	}
	return out
}

// FlowShapeKey is a stable string that is equal for two flows of the same
// shape and different otherwise. Cells are sorted by position, so the order
// the store happened to return them in is not part of the answer — two
// orderings of one flow would otherwise be two candidate shapes.
func FlowShapeKey(cells []FlowCell) string {
	stripped := StripFlowPayload(cells)
	sort.Slice(stripped, func(i, j int) bool { return stripped[i].CoreNodeName < stripped[j].CoreNodeName })
	var b strings.Builder
	for _, c := range stripped {
		b.WriteString(c.CoreNodeName)
		for _, f := range shapeFields {
			b.WriteByte('\x1f')
			b.WriteString(f.of(c))
		}
		b.WriteByte('\x1e')
	}
	return b.String()
}

// RecipeStructureKey is what a recipe is for its name: per cell its swap mode, its role and which shape fields are
// filled, and the recipe's slot count. Never a node name, never a routing
// value. Two versions of one recipe may sit on other nodes and route
// elsewhere; a different structure under the same name is a second lineage,
// and refuseNameOfAnotherShape refuses it.
//
// FlowShapeKey keys on every node: the candidate grouping and drift compare
// need them.
func RecipeStructureKey(cells []FlowCell) string {
	sigs := make([]string, 0, len(cells))
	for _, c := range StripFlowPayload(cells) {
		var b strings.Builder
		for _, f := range shapeFields {
			v := f.of(c)
			switch {
			case f.field == flowspec.SwapMode || f.field == flowspec.Role:
				b.WriteString(v)
			case v != "":
				b.WriteByte('1')
			default:
				b.WriteByte('0')
			}
			b.WriteByte('\x1f')
		}
		sigs = append(sigs, b.String())
	}
	sort.Strings(sigs)
	return fmt.Sprintf("%d slots\x1e%s", len(PayloadSlots(cells)), strings.Join(sigs, "\x1e"))
}

// CompareFlowShape reports whether `got` has the preset's shape, and when it
// does not, WHICH fields differ — one entry per difference, in position order,
// worded as the table words them.
//
// The caller shows the first and puts the rest in a title, so the
// order matters: a member that drifted on one field should say which one, not
// "3 differences".
func CompareFlowShape(preset, got []FlowCell) (same bool, fields []string) {
	byNode := func(cells []FlowCell) map[string]FlowCell {
		m := make(map[string]FlowCell, len(cells))
		for _, c := range StripFlowPayload(cells) {
			m[c.CoreNodeName] = c
		}
		return m
	}
	want, have := byNode(preset), byNode(got)

	// Every position either flow names, once, in one order, so the list reads
	// down the press rather than down whichever map Go walked first.
	names := make([]string, 0, len(want)+len(have))
	seen := map[string]bool{}
	for n := range want {
		if !seen[n] {
			seen[n], names = true, append(names, n)
		}
	}
	for n := range have {
		if !seen[n] {
			seen[n], names = true, append(names, n)
		}
	}
	sort.Strings(names)

	for _, n := range names {
		w, inPreset := want[n]
		g, inFlow := have[n]
		switch {
		case inPreset && !inFlow:
			fields = append(fields, n+" · missing")
		case !inPreset && inFlow:
			fields = append(fields, n+" · not in the preset")
		default:
			for _, f := range shapeFields {
				if f.of(w) != f.of(g) {
					fields = append(fields, n+" · "+flowspec.Label(f.field))
				}
			}
		}
	}
	return len(fields) == 0, fields
}

// PresetShapeJSON is a preset's flow_json: the shape, in the one envelope the
// store validates (`{"cells":[…]}` — ValidateFlowPreset reads that object, and
// a bare array is not it). RecipeShapeJSON with no groups.
func PresetShapeJSON(cells []FlowCell) (string, error) { return RecipeShapeJSON(cells, nil) }

// ParsePresetShape reads a preset's flow_json back into cells. It accepts only
// the envelope the store validates (`{"cells":[…]}`), so every reader parses
// what CreateFlowPreset wrote. PIN: TestComposerPresets_AStoredPresetRendersACard.
func ParsePresetShape(flowJSON string) ([]FlowCell, error) {
	var env struct {
		Cells []FlowCell `json:"cells"`
	}
	if err := json.Unmarshal([]byte(flowJSON), &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFlowPresetMalformed, err)
	}
	if len(env.Cells) == 0 {
		return nil, ErrFlowPresetMalformed
	}
	return env.Cells, nil
}

// SuggestPresetName is the migration offer's suggested name: the mode word
// alone, `Index Swap`. The positions are not in the name: every card and row
// draws the shape's positions beside it, and a name carrying them would say
// them twice, and wrongly once an engineer renamed it. A suggestion only:
// the engineer types over it and nothing reads it back. A shape whose cells
// disagree on a mode has no mode word and gets no suggestion.
func SuggestPresetName(cells []FlowCell, modeWord func(protocol.SwapMode) string) string {
	var mode protocol.SwapMode
	for _, c := range cells {
		switch {
		case mode == "":
			mode = c.SwapMode
		case c.SwapMode != mode:
			return ""
		}
	}
	if modeWord == nil {
		return ""
	}
	return modeWord(mode)
}

// PresetShapeNodes is the positions a shape names, in press order: what every
// card and row draws beside the name, here so the desktop's Shape column, the
// strip card's second line and the apply modal's title are one list.
// pressOrder is the process's position names in sequence; a node not on it
// sorts after, by name, so a shape naming a node the press no longer has is
// still printed.
func PresetShapeNodes(cells []FlowCell, pressOrder []string) []string {
	at := map[string]int{}
	for i, n := range pressOrder {
		at[n] = i
	}
	nodes := make([]string, 0, len(cells))
	for _, c := range cells {
		if c.CoreNodeName != "" {
			nodes = append(nodes, c.CoreNodeName)
		}
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		ai, aok := at[nodes[i]]
		bi, bok := at[nodes[j]]
		if aok != bok {
			return aok // a position the press has comes before one it does not
		}
		if aok && ai != bi {
			return ai < bi
		}
		return nodes[i] < nodes[j]
	})
	return nodes
}

// PresetShapeNodeWord joins them the way every surface prints them.
func PresetShapeNodeWord(cells []FlowCell, pressOrder []string) string {
	return strings.Join(PresetShapeNodes(cells, pressOrder), " / ")
}

// withArticle is a mode word after its indefinite article, for a sentence
// that says "which a ... does not use": "an Index Swap", "a 2‑Robot Swap".
func withArticle(word string) string {
	if word != "" && strings.ContainsRune("AEIOU", rune(word[0])) {
		return "an " + word
	}
	return "a " + word
}

// SwapModeWord is the choreography's name AS THE SCREENS SAY IT — the words a
// preset's suggested name is built from, and the ones on the positions table's
// Swaps chip and the strip card. The validator's refusals say the same words:
// swapModeLabel (claim_validation.go) returns these, so a refusal and a
// control never name one mode two ways.
//
// The words are the one table's (shared/swapwords), which Core's Test Orders
// page reads too. The screens render from
// composer-model.js's MODES, the JavaScript copy.
// PIN: TestSwapModeWordsMatchTheModel.
func SwapModeWord(mode protocol.SwapMode) string {
	return swapwords.Word(mode)
}
