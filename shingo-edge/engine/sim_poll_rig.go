//go:build sim

package engine

import (
	"fmt"

	"shingoedge/simrig"
)

// pollBegun tells the sim's mid-poll kill rig (simrig.Default.PollBegun) that
// a counted poll's transaction has begun: the point or the station counter
// kind names, id, the value a point read (none for a counter's several tags)
// and the strokes. A production build's is empty (sim_poll_rig_off.go).
// PIN: TestProductionBuild_TheCountedPollCarriesNoKillRig
func pollBegun(kind string, id, read, delta int64) {
	if kind == "point" {
		simrig.Default.PollBegun(fmt.Sprintf("point %d read %d (delta %d)", id, read, delta))
		return
	}
	simrig.Default.PollBegun(fmt.Sprintf("%s %d (delta %d)", kind, id, delta))
}

// pollEnded tells the rig the counted poll's count returned
// (simrig.Default.PollEnded).
func pollEnded() { simrig.Default.PollEnded() }
