package dispatch

import (
	"log"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"shingocore/store/orders"
)

// The ungated-dig tripwire. The service-dig proposer's one-episode,
// one-excavation-at-a-time arm is keyed on the demand's origin (a dig serves a
// lane, and the episode is the tie it has), so for a requester with no episode
// the gate cannot run, and the store declines to guess. This counts those
// proposals and names each requester. It labels and counts only and must not
// decide whether the dig proceeds, or it could not measure whether gating them
// is warranted; the fix, every create site carrying an episode, is a
// dispatch-shaping change of its own. The tally line does not contain the
// per-event marker, so a grep for the marker counts events.
// PIN: TestServiceDig_UngatedProposalIsCounted

// UngatedDigMarker is the per-event line's search string, named once so the
// emitter and any guard test share one definition.
const UngatedDigMarker = "dig proposal not gated by episode"

// ungatedDigTally counts service-dig proposals that reached the planner without
// the one-dig-per-episode gate having been able to run.
//
// In-process and reset-on-restart, like the arrival-refusal and bin-state-drift
// tallies: a tripwire reading, not a fact anything recovers from. The durable
// evidence is the per-requester line.
var ungatedDigTally struct {
	mu lockcheck.Mutex[lockorder.UngatedDigTally]
	n  int
}

// UngatedDigTally returns how many dig proposals have skipped the episode gate
// so far. It should fall to zero once every create site carries an origin;
// until then it is the size of the population with no admission control.
func UngatedDigTally() int {
	ungatedDigTally.mu.Lock()
	defer ungatedDigTally.mu.Unlock()
	return ungatedDigTally.n
}

// ResetUngatedDigTally exists for tests, which must not inherit a count from
// whichever test ran before them.
func ResetUngatedDigTally() {
	ungatedDigTally.mu.Lock()
	defer ungatedDigTally.mu.Unlock()
	ungatedDigTally.n = 0
}

// noteUngatedDigProposal records one proposal the episode gate could not
// judge. It returns nothing, because nothing may branch on it.
func (d *Dispatcher) noteUngatedDigProposal(requester *orders.Order) {
	if requester == nil {
		return
	}
	ungatedDigTally.mu.Lock()
	ungatedDigTally.n++
	n := ungatedDigTally.n
	ungatedDigTally.mu.Unlock()

	log.Printf("WARN: "+UngatedDigMarker+" — order %d carries no episode, so the one-dig-per-episode "+
		"admission gate could not be keyed and DID NOT RUN for this proposal (%d so far). The dig is "+
		"proceeding, unchanged and deliberately: an originless order gets no limit, because the "+
		"alternative is serialising every unattributed dig in the plant against every other. What is "+
		"missing is the ORIGIN on order %d, not the gate. Closing that leak switches this gate on for "+
		"this order's whole population, which is a dispatch-shaping change and is why it is a separate "+
		"step from this counting.",
		requester.ID, n, requester.ID)
}
