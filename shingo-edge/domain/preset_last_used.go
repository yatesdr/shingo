package domain

import "time"

// RecipeLastUsedMoves is the pick step's pre-fill for a recipe on a cell: the
// moves (recipe node → node) that put the recipe's spots where the last style
// that used it on this cell has them, so a press that has moved is not
// offered the recipe's old nodes; nil when none did or the two do not lay
// onto each other cleanly. "Used" is provenance (a live claim whose
// source_preset_id is in ids); "last" is the style whose newest such claim
// was written last, read whole, since a hand edit may drop provenance. Each
// recipe cell lays onto the unused claim of its choreography sharing the most
// nodes; a move that would put two recipe nodes on one node drops the whole
// pre-fill. The composer keeps what the Spots step accepts (LegalSpotMoves).
func RecipeLastUsedMoves(recipe []FlowCell, ids map[int64]bool, claims map[int64][]NodeClaim) map[string]string {
	style, ok := lastStyleUsing(ids, claims)
	if !ok {
		return nil
	}
	used := claims[style]
	matched := make([]bool, len(used))
	moves := map[string]string{}
	for _, cell := range recipe {
		// A claim must share a node with the cell to lay on it: one that
		// shares none is a different spot's, and laying on it would move
		// every node of the cell at once.
		best, bestScore := -1, 0
		for j, c := range used {
			if matched[j] || c.SwapMode != cell.SwapMode {
				continue
			}
			if cell.Role != "" && c.Role != "" && cell.Role != c.Role {
				continue
			}
			if s := sharedNodes(cellNodes(cell), claimNodes(c)); s > bestScore {
				best, bestScore = j, s
			}
		}
		if best < 0 {
			continue
		}
		matched[best] = true
		from, to := cellNodes(cell), claimNodes(used[best])
		for i := range from {
			if from[i] != "" && to[i] != "" && from[i] != to[i] {
				moves[from[i]] = to[i]
			}
		}
	}
	if len(moves) == 0 || Collides(recipe, moves) {
		return nil
	}
	return moves
}

// lastStyleUsing is the style whose newest claim from one of ids is newest.
func lastStyleUsing(ids map[int64]bool, claims map[int64][]NodeClaim) (int64, bool) {
	var style int64
	var at time.Time
	found := false
	for id, rows := range claims {
		for _, c := range rows {
			if c.SourcePresetID == nil || !ids[*c.SourcePresetID] {
				continue
			}
			var t time.Time
			if c.UpdatedAt != nil {
				t = *c.UpdatedAt
			}
			if !found || t.After(at) || (t.Equal(at) && id > style) {
				style, at, found = id, t, true
			}
		}
	}
	return style, found
}

func cellNodes(c FlowCell) [4]string {
	return [4]string{c.CoreNodeName, c.PairedCoreNode, c.InboundStaging, c.OutboundStaging}
}

func claimNodes(c NodeClaim) [4]string {
	return [4]string{c.CoreNodeName, c.PairedCoreNode, c.InboundStaging, c.OutboundStaging}
}

func sharedNodes(a, b [4]string) int {
	n := 0
	for _, x := range a {
		if x == "" {
			continue
		}
		for _, y := range b {
			if x == y {
				n++
				break
			}
		}
	}
	return n
}
