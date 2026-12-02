package engine

import "sort"

// staleEpisodeKeys is the set difference behind every "close what the
// configuration no longer calls for" path: the threshold reconciling sweep
// (reconcileThresholdBindings) and the keeper's config-withdrawn pass
// (closeWithdrawn) ask the same question and must not answer it differently.
// It compares live keys, not "this payload has no bindings left": a payload
// bound at two stations that loses one still has bindings, and the removed
// station's episode would be stranded. The callers differ only in where the
// candidates come from. A read failure must not reach here as an empty live
// set, or every open episode would close; every caller returns early on one.
// Sorted, so a pass that closes several logs them in a stable order.
// PIN: TestThresholdEpisode_WithdrawingOneStationLeavesAnotherStationsBindingAlone
func staleEpisodeKeys[T any](candidates map[string]T, live map[string]bool) []string {
	var stale []string
	for key := range candidates {
		if !live[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	return stale
}
