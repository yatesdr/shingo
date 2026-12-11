package dispatch

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/rds"
	"shingocore/store/orders"
)

// The stalled-chapter floor covers a compound parent in `reshuffling` (or
// gate-staged) with an open leg whose whole family has gone quiet: the half
// AdvanceStuckReshuffleParents (every child terminal) does not reach. Unlike
// the lane floor, which decides nothing, it resolves. It asks whether the
// chapter can be safely re-planned now, and the answer is a fact about the
// fleet, not a timer (mid-order fleet waits run to minutes):
//
//	no open leg handed to the fleet     dissolve (dissolveCompound); the demand re-queues
//	an open leg's mission is live       a wait: a cause and a releaser on the parent
//	a mission finished, its leg open    a dropped status event: an alarm for a human
//
// No arm terminates the demand. PIN: TestChapterFloor_NoVehicleCommitted_DissolvesAndRequeues

// stalledChapterAction is the recovery-action name the residue is filed under.
const stalledChapterAction = "chapter_stalled_unresolvable"

// chapterStallWindow is how long a whole family may go without a write before
// this pass asks whether its chapter stopped: three floor ticks, as
// claimantStallWindow, since one tick cannot tell "between passes" from
// "stopped". It is not a deadline: the answer comes from the fleet's facts, and
// a chapter with a live mission stays waiting however long it is quiet.
const chapterStallWindow = claimantStallWindow

// chapterVerdict is what one stalled chapter turned out to be.
type chapterVerdict int

const (
	chapterReplannable chapterVerdict = iota // no vehicle committed — dissolve
	chapterWaiting                           // a mission is live — visible wait
	chapterResidue                           // the fleet finished and Core never heard
	chapterVacateHeld                        // a home clear's move Core holds on the vacate fact
)

// ChapterSweepResult counts one pass. Every field is zero on a healthy plant.
type ChapterSweepResult struct {
	Dissolved int
	Waiting   int
	Residue   int
}

// SweepStalledChapters is one watchdog pass over the reshuffling-with-an-open-leg
// population. Returns what it did, which is nothing at all on a healthy plant.
func (d *Dispatcher) SweepStalledChapters() ChapterSweepResult {
	var out ChapterSweepResult
	cutoff := clock.Now().UTC().Add(-chapterStallWindow)
	parents, err := d.db.ListStalledChapters(cutoff, 100)
	if err != nil {
		log.Printf("chapter floor: could not read the stalled set: %v (skipping this pass; the next one retries)", err)
		return out
	}
	for _, parentID := range parents {
		// `staged` is two populations. A gate-staged parent digging its own lane
		// open is this pass's (the evaluator skips an open chapter); an
		// operator-staged row waits on a person's release, so a staged parent that is
		// not IsGateStaged falls through untouched.
		// PIN: TestStagedParent_StaleChapter_WatchdogSeesIt
		parent, pErr := d.db.GetOrder(parentID)
		if pErr != nil || parent == nil {
			log.Printf("chapter floor: could not reload parent %d: %v (holding)", parentID, pErr)
			continue
		}
		if parent.Status == protocol.StatusStaged && !IsGateStaged(parent) {
			continue // an operator-staged row: a person owns it
		}
		legs, lErr := d.db.ListChildOrders(parentID)
		if lErr != nil {
			log.Printf("chapter floor: could not read the legs of compound %d: %v (holding)", parentID, lErr)
			continue
		}
		switch verdict, leg := classifyStalledChapter(legs); verdict {
		case chapterReplannable:
			d.replanStalledChapter(parentID)
			out.Dissolved++
		case chapterWaiting:
			d.markChapterWaiting(parentID, leg)
			out.Waiting++
		case chapterResidue:
			d.recordChapterResidue(parentID, leg)
			out.Residue++
		case chapterVacateHeld:
			// A WAIT WITH ITS OWN OWNER: PopVacateHeld re-drives and floors it, and the
			// clear's re-run is keyed on its state. Nothing is written here; dissolving
			// would cancel the partial's move the clear is waiting to send.
			out.Waiting++
		}
	}
	return out
}

// classifyStalledChapter answers the one question, and returns the leg the answer
// is about so the record can name it.
//
// A VEHICLE OUTRANKS EVERYTHING. The scan does not stop at the first open leg: a
// chapter with one pre-fleet leg and one live mission is WAITING, and reading them
// in the other order would dissolve a chapter with a robot inside it. So a live
// mission wins outright, the residue is second, and re-plannable is what is left
// when no open leg was ever handed to the fleet at all.
func classifyStalledChapter(legs []*orders.Order) (chapterVerdict, *orders.Order) {
	var residue *orders.Order
	for _, leg := range legs {
		if protocol.IsTerminal(leg.Status) {
			continue
		}
		if leg.VendorOrderID == "" {
			// A HOME CLEAR'S PARTIAL MOVE held on the vacate fact is not a stale
			// plan: it waits for the home's carrier to be lifted, which can take as
			// long as the pull that took it (clear_home.go, clearDropHeld).
			if c := QueueCause(leg.QueueCause); c == CauseVacateWaitingLift || c == CauseVacateLifterGone {
				return chapterVacateHeld, leg
			}
			continue // never handed to the fleet: no robot to disturb
		}
		if leg.VendorState != "" && isTerminalVendorState(leg.VendorState) {
			if residue == nil {
				residue = leg
			}
			continue
		}
		return chapterWaiting, leg
	}
	if residue != nil {
		return chapterResidue, residue
	}
	return chapterReplannable, nil
}

// isTerminalVendorState reads the vendor's own vocabulary. It is deliberately the
// SEER spelling rather than a mapped status: MapState turns FAILED into `faulted`,
// which is a Core status with a grace period and its own meaning, and the question
// here is only whether the fleet still has work outstanding on this mission.
//
// So it is rds's terminal set plus FAILED, spelled with rds's constants.
func isTerminalVendorState(vendorState string) bool {
	st := rds.OrderState(vendorState)
	return st.IsTerminal() || st == rds.StateFailed
}

// replanStalledChapter is the resolve arm: the plan is stale and nothing is
// moving, so it goes, and the demand behind it re-queues. It calls the
// dissolveCompound handleStaleDigLeg calls, so which legs cancel, whether the
// lane lock drops and whether the parent transitions are one policy with two
// triggers.
func (d *Dispatcher) replanStalledChapter(parentID int64) {
	log.Printf("chapter floor: compound %d has an open leg and nothing has moved in the whole family "+
		"for %s, and no leg was ever handed to the fleet — the plan is what went stale, so it is "+
		"dissolved and the demand re-queues to be re-resolved against the world as it now is",
		parentID, chapterStallWindow)
	if err := d.dissolveCompound(parentID, fmt.Sprintf(
		"the chapter stopped with an open leg and no vehicle committed to any of it (quiet for %s)",
		chapterStallWindow)); err != nil {
		log.Printf("chapter floor: dissolve of compound %d failed: %v (the next pass retries)", parentID, err)
	}
}

// markChapterWaiting is the visible-wait arm: a robot is out there, so the
// chapter waits and says so, with a cause and a releaser, on the parent the
// board renders. The leg is doing what it should; the row that looks stuck to
// an operator is the demand.
func (d *Dispatcher) markChapterWaiting(parentID int64, leg *orders.Order) {
	parent, err := d.db.GetOrder(parentID)
	if err != nil || parent == nil {
		log.Printf("chapter floor: could not reload compound %d to stamp its wait: %v", parentID, err)
		return
	}
	d.setQueueReason(parent, protocol.QueueStorageRearranging, CauseChapterLegInFlight,
		QueueParams{DigOrderID: leg.ID})
	d.dbg("chapter floor: compound %d waits on leg %d (%s, vendor %s/%s) — a vehicle is committed, "+
		"so this is a wait and not a stale plan", parentID, leg.ID, leg.Status, leg.VendorOrderID, leg.VendorState)
}

// recordChapterResidue is the alarm arm — the one case that neither moves nor
// waits, because both would be a guess.
//
// LOUD, AND RARE BY CONSTRUCTION. The fleet has finished with a mission and
// Core's leg never left its non-terminal status, which means a status event was
// produced and lost. Nobody is coming, so this is not congestion; but the robot
// has already acted, and dissolving would cancel a leg whose bin may sit
// somewhere Core has not written down. A human rules it.
func (d *Dispatcher) recordChapterResidue(parentID int64, leg *orders.Order) {
	detail := fmt.Sprintf("STALLED CHAPTER, UNRESOLVABLE: compound %d has been quiet for %s and its "+
		"open leg %d is %s while the fleet reports its mission %s as %s — the fleet is DONE and Core "+
		"never heard. This is a dropped status event, not congestion: nothing is coming, so waiting "+
		"cannot end it, and the robot has already acted, so dissolving could cancel a leg whose bin is "+
		"somewhere Core has not written down. A human rules this one. Start at the vendor mission and "+
		"work back to which status event was produced and lost.",
		parentID, chapterStallWindow, leg.ID, leg.Status, leg.VendorOrderID, leg.VendorState)
	log.Printf("chapter floor: !! %s", detail)
	if err := d.db.RecordRecoveryAction(stalledChapterAction, "order", parentID, detail, "system"); err != nil {
		log.Printf("chapter floor: could not record the stalled chapter for compound %d: %v", parentID, err)
	}
}
