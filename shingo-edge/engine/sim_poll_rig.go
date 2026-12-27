//go:build sim

package engine

import (
	"fmt"

	"shingoedge/plc"
	"shingoedge/simrig"
)

// pollBegun tells the sim's mid-poll kill rig (simrig.Default.PollBegun) that
// a counted poll's transaction has begun: the counter, what each of its moved
// tags read and the strokes. A production build's is empty
// (sim_poll_rig_off.go).
// PIN: TestProductionBuild_TheCountedPollCarriesNoKillRig
func pollBegun(r plc.CountedRead) {
	what := fmt.Sprintf("point %d", r.PointID)
	if r.CounterID != 0 {
		what = fmt.Sprintf("counter %d", r.CounterID)
	}
	for _, t := range r.Tags {
		what += fmt.Sprintf(" read %d", t.Value)
	}
	simrig.Default.PollBegun(fmt.Sprintf("%s (delta %d)", what, r.Delta))
}

// pollEnded tells the rig the counted poll's count returned
// (simrig.Default.PollEnded).
func pollEnded() { simrig.Default.PollEnded() }
