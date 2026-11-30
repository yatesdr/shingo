package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/clock"
	dplan "shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// reshuffleFailDetail IS GONE, AND SO IS THE TRANSITION IT NAMED. Its text:
// "reshuffle failed: child order failed", and its header: "Used in
// AdvanceCompoundOrder's hasFailed branch when one or more child orders failed
// and the parent must be marked failed."
//
// Gate 1 (§R.91) removed the branch. A dig failing is congestion, so the demand
// re-plans instead of dying with its excavation; there is no longer any path
// from a leg's failure to the parent's. The constant is deleted rather than left
// unused, because a fail-detail string sitting in a file is an invitation to
// find something to fail with it. See ReshuffleLegFailedDetail for what replaced
// it and for the 2026-07-09 decision it supersedes.

// ReshuffleDissolveDetail marks a child cancelled because its DIG was abandoned,
// not because anything went wrong with it.
//
// It is read in two places and must be one string in both: the terminal arm below
// tells a dissolve from a failure by it, and the engine's cancel wiring keys the
// dissolve re-drive on it. A dissolved compound reaching the failure cascade
// would terminate the demand the dissolve exists to keep alive, and a re-drive
// that fired on every cancel would advance compounds in the middle of an operator
// teardown — both are one string apart from correct, which is why there is one
// constant and no second spelling.
const ReshuffleDissolveDetail = "reshuffle dissolved: the dig's plan went stale; re-planning"

// reshuffleDissolveDetail is the in-package spelling of the same constant.
const reshuffleDissolveDetail = ReshuffleDissolveDetail

// ── GATE 1: A DIG FAILURE IS CONGESTION, NOT THE DEMAND'S FAULT (§R.91) ────
//
// ReshuffleLegFailedDetail marks a chapter closed because one of its LEGS
// failed or was swept, and the demand goes back to be re-planned rather than
// down with it.
//
// THIS SUPERSEDES A WRITTEN DECISION, quoted here rather than deleted. The
// 2026-07-09 disposition read, at the arm below: "a cancelled reshuffle leg
// fails the compound. Rationale: a coordinated parent that resumed would re-run
// its original pickup against a still-buried bin (re-reshuffle / livelock
// risk); a plain-retrieve parent that 'completed' would be wrongly marked
// Confirmed though its retrieve never ran."
//
// Both halves of that rationale are about the wrong two options. It compared
// FAIL against RESUME and against COMPLETE, and both alternatives were indeed
// worse — a resume re-runs a pickup against a lane still walled, and a complete
// claims a retrieve that never happened. The option it did not have was the one
// the dissolve path later built for staleness: RE-QUEUE. The demand goes back to
// the acquiring set, the scanner re-plans against the lane as it now stands, and
// the still-buried bin the rationale was worried about is exactly what the new
// plan digs out.
//
// The rule: a dig failing is the plant being congested, and the demand still
// exists. Only the demand's OWN work failing fails the demand.
//
// AND IT IS THE SAME ENDING AS A DISSOLVE, deliberately, with a different
// STRING. The machinery is one path — close the chapter, dispose of the parent —
// because a chapter that ended because its plan went stale and a chapter that
// ended because a leg died leave the demand in identical shape. The strings stay
// apart because the two are different facts and a reader counting them needs to
// tell them apart.
const ReshuffleLegFailedDetail = "reshuffle dissolved: a dig leg failed; the demand re-plans"

// reshuffleLegFailedDetail is the in-package spelling of the same constant.
const reshuffleLegFailedDetail = ReshuffleLegFailedDetail

// IsChapterEndCancel reports whether a child's cancel reason means "this
// chapter is over", as opposed to any of the teardowns that mean "this compound
// is over".
//
// It exists so the engine's cancelled-child arm and the generation split read
// ONE list. Both were keyed on the dissolve string alone; a second ending
// spelled at two sites is how the first one nearly got a third spelling. The
// distinction is load-bearing in both directions: re-driving on every child
// cancel put an advance in the middle of every operator teardown, and re-driving
// on none of them leaves the disposition to the 30-second sweep.
func IsChapterEndCancel(reason string) bool {
	for _, d := range ChapterEndCancelDetails() {
		if reason == d {
			return true
		}
	}
	return false
}

// ChapterEndCancelDetails is the same list for readers that need it as DATA
// rather than as a predicate — a SQL `= ANY(...)`, in practice.
//
// It exists because soakstat's dissolve metric counted `ReshuffleDissolveDetail`
// alone and so under-reported every chapter that ended by a leg failing: a third
// spelling of the list this function was extracted to prevent (§R.98 stage D).
// The predicate is now defined over this, so the two cannot drift.
func ChapterEndCancelDetails() []string {
	return []string{ReshuffleDissolveDetail, ReshuffleLegFailedDetail}
}

// compoundGenerations splits a compound's children into the CHAPTER STILL OPEN
// and the closed ones behind it, and reports whether anything was superseded.
//
// ── WHY THIS EXISTS ────────────────────────────────────────────────────────
//
// A parent that dissolves and re-plans accumulates children across generations,
// and ListChildOrders returns all of them at once. Every current-state question
// asked of that list then answers about two digs simultaneously. Concretely: the
// SECOND dig finishes clean, the first dig's marker-cancelled legs are still in
// the set, "was this dissolved" says yes again, and the parent is returned to the
// queue — where the scanner retries a retrieve for a bin that already left. The
// work happened, the demand never closes and never fails. Found on the rig's
// row-5.6 work; silent, permanent, and it sits on the branch's headline feature.
//
// ── THE RULE ───────────────────────────────────────────────────────────────
//
// A SUPERSEDED GENERATION IS A CLOSED CHAPTER. The parent's completion
// arithmetic reads only the open one; the demand's ledger keeps everything. Two
// questions, two scopes: "is the work done" reads the current chapter, "what did
// this demand cost the cell" reads the whole book — and the second is untouched
// here, because origin inheritance stamps every dig child with the demand's
// origin and that is the cost-of-demand record.
//
// ── THE BOUNDARY IS THE MARKER, AND IT NEEDS NO COLUMN ─────────────────────
//
// A child belongs to a closed chapter iff it is TERMINAL and its id is at or
// below the newest marker-cancelled child's. The re-plan opening a new
// generation is itself the proof the old one ended — the same grain
// CloseReasonSuperseded already uses for demand episodes.
//
// Both halves of that predicate are load-bearing:
//
//   - TERMINAL, because a dissolve cancels every leg it can and a cancel CAN be
//     refused. A leg still executing under an old plan has no marker and must
//     stay visible, or the parent re-plans a lane a live robot is still
//     changing. It joins the closed chapter when it lands, not before.
//   - AT OR BELOW THE NEWEST MARKER, rather than "carries the marker". A
//     generation that got one leg confirmed before it went stale has that
//     confirmed leg closed with the rest of its chapter. Its work stands — the
//     blockers it moved stay where they landed and the re-plan simply sees fewer
//     of them — but it is not evidence about the dig now running.
//
// Order ids, not wall-clock: they come from a monotonic sequence, which the
// order map's eviction already depends on. Sequence numbers cannot serve — they
// restart per plan, so generations interleave in a list ordered by them.
//
// ── GATE 3 WAS BUILT HERE AND REVERTED, AND WHY IS WORTH THE PARAGRAPH ────
//
// §R.96 asks for "a resume marks a generation boundary so re-digs cannot poison
// completion arithmetic", and the hole it names is real on paper: a chapter that
// STOPS leaves a row to point at (a marker-cancelled leg, or since gate 1 a
// failed one) and a chapter that SUCCEEDS leaves nothing but CONFIRMED legs, so
// the derived boundary below cannot see it. A durable floor was built for that —
// orders.chapter_boundary, a migration, a monotonic CloseChapter writer, and
// this function taking it as a second input.
//
// IT WAS REVERTED BECAUSE NO READER CAN BE MADE TO CARE. Every consumer of the
// open set either skips terminal children outright
// (maybeReleaseDigOnLastBlockerOut, RedriveHeldCompoundLegs) or asks a question
// a confirmed leg answers benignly: hasFailedOrCancelled counts only failed and
// cancelled, allTerminal is unchanged by a leg that was already terminal, and
// configFailedLeg wants a failure. A previous generation's CONFIRMED legs
// sitting in the open set change no outcome anywhere. The write-side mutation
// (never record the boundary) was run against the whole dispatch suite and
// fired nothing — not because the suite is thin here, but because there is
// nothing to fire.
//
// WHAT WOULD MAKE IT REACHABLE, named so the next person does not have to
// re-derive it: THE FOLD. Under an open compound a reshuffle commits one move at
// a time, and "every child terminal" stops meaning FINISHED and starts meaning
// BETWEEN MOVES — see the sealedness note in AdvanceCompoundOrder. At that point
// a closed generation's confirmed legs are no longer benign, because
// all-terminal is exactly the reading the completion arm keys on, and the floor
// has to become durable. Build it then, with a test that fails without it.
//
// Law 13: the cheap fix has to be measured insufficient before the expensive one
// is earned. It has not been.
// NO MARKER MEANS NOTHING IS CLOSED, and that is checked separately from the
// boundary VALUE rather than folded into it. Treating "boundary == 0" as "no
// generation closed" reads fine and is wrong twice over: it makes the predicate
// depend on ids being positive, and it silently changes meaning for a caller
// holding un-persisted orders. `superseded` carries the fact; `boundary` only
// carries where.
func compoundGenerations(children []*orders.Order) (open []*orders.Order, superseded bool) {
	var boundary int64
	for _, c := range children {
		if !endsItsChapter(c) {
			continue
		}
		if !superseded || c.ID > boundary {
			boundary = c.ID
		}
		superseded = true
	}
	for _, c := range children {
		if superseded && protocol.IsTerminal(c.Status) && c.ID <= boundary {
			continue // a closed chapter
		}
		open = append(open, c)
	}
	return open, superseded
}

// endsItsChapter reports whether this child is where a generation stopped: it
// reached a terminal status OTHER than confirmed, so the plan it belonged to is
// not going to finish.
//
// ── IT USED TO BE THE MARKER, AND THE MARKER WAS TOO NARROW ───────────────
//
// The boundary was "cancelled AND carrying reshuffleDissolveDetail", because a
// dissolve was the only way a chapter could end without ending the compound
// with it: a FAILED leg killed the demand (2026-07-09), and a leg cancelled by
// the abandon sweep or by a teardown was on its way out too. There was no next
// generation to protect.
//
// Gate 1 makes the demand survive all of those, so each of them is now the last
// child of a chapter that ENDED and must stop being counted against the chapter
// that follows it. The owner's wording is "a failed OR SWEPT dig child", and a
// swept leg carries the sweep's own cancel reason, not a dissolve marker.
//
// Without this width, the failure that ends a chapter with nothing left to
// cancel writes no marker at all, no boundary exists, and the dead leg is read
// as part of every future generation — the parent re-queues, re-plans, and is
// dissolved again on the strength of a failure two digs old, forever.
//
// AN ARBITRARY CANCEL IS STILL NOT A CHAPTER END, and that is load-bearing in
// the other direction. An operator cancelling a compound cancels its legs, and
// reading those as a chapter ending would return the parent to the acquiring
// set — resurrecting work a human stopped. So the cancel arm reads the marker,
// not the status. (Core's stuck-order sweep, which was given the marker rather
// than a wider test, is gone; nothing cancels a leg on a timer now.)
//
// AND A CONFIG FAULT IS NOT CONGESTION. A leg that failed because somebody
// configured a node that is not there does not end a chapter, because there is
// no next chapter to have: no amount of re-planning invents the node, and §R.45
// is explicit that a config error fails loudly so an engineer can fix it. It
// falls through to the disposition arm, which still fails the demand. Gate 1 is
// about a dig that could not get through, not about a dig that was never
// buildable.
func endsItsChapter(c *orders.Order) bool {
	if c.Status == StatusFailed {
		return !dplan.IsConfigFailure(c.ErrorDetail)
	}
	return c.Status == StatusCancelled && IsChapterEndCancel(c.ErrorDetail)
}

// digWasDissolved reports that the open chapter has closed and no new one has
// been opened yet — so the parent belongs back in the acquiring set for the
// scanner to re-plan.
//
// IT IS NO LONGER ARCHAEOLOGY OVER THE WHOLE FAMILY. It used to scan every child
// the parent ever had for cancels-carrying-the-marker, which is what made a
// completed second dig read as a second dissolve. It now asks one question of the
// generation split: something was superseded, and nothing is left open.
//
// THE FAILURE VETO IS GONE, AND ITS OLD TEXT IS THIS: "THE FAILURE VETO IS
// DELIBERATELY STILL WHOLE-SET. A single FAILED child anywhere in the family
// vetoes the reading, exactly as before. A dissolve and a real fault cannot both
// be the honest account of the same compound, and the failure cascade is the
// honest one."
//
// Gate 1 removes the thing it was protecting. There is no failure cascade for a
// dig leg any more: a leg that dies closes its chapter and the demand re-plans,
// which is the SAME ending a stale plan gets. So "a dissolve and a real fault
// cannot both be the honest account" stops being true — for a dig chapter they
// are now the same account, told with different words, and the words are kept
// apart in the detail strings rather than in this predicate.
//
// The veto also has to go for the reading to terminate at all: it scanned the
// whole family, so one failed leg in a superseded generation vetoed every
// dissolve the parent would ever have. That was invisible while a failure ended
// the parent too.
//
// The dissolve itself still cannot route the parent at dissolve time, and that is
// a constraint rather than a preference: dissolveCompound is reachable from
// inside the fulfillment scanner under a non-reentrant scanMu, so transitioning
// there would self-deadlock on the first leg of a freshly planned dig. The
// cancels land and their events fire SYNCHRONOUSLY, on this goroutine and under
// that lock (eventbus.Bus.Emit calls every subscriber in line); the
// EventOrderCancelled handler (engine/wiring.go) is what hops — it spawns the
// advance that reaches this arm on a new goroutine, and that is where the
// routing happens.
func digWasDissolved(children []*orders.Order) bool {
	open, superseded := compoundGenerations(children)
	return superseded && len(open) == 0
}

// configFailedLeg returns the first leg of chapter that failed on
// CONFIGURATION, or nil. It is the one carve-out from gate 1: everything else a
// leg can die of is congestion and the demand re-plans, but a node nobody
// configured is a person's to fix and the demand has to say so and stop. The
// disposition hands it the chapter that closed (closingChapter).
func configFailedLeg(chapter []*orders.Order) *orders.Order {
	for _, c := range chapter {
		if c.Status == StatusFailed && dplan.IsConfigFailure(c.ErrorDetail) {
			return c
		}
	}
	return nil
}

// closingChapter is the chapter a disposition closes: the legs of the dig's
// newest plan. The config carve-out reads it rather than the open set, because
// a sibling cancelled behind a config-failed leg under a chapter-end marker puts
// that leg in the closed half of the split (compoundGenerations), and the
// demand then re-planned a dig no re-plan can build (study round 5, section 2).
//
// A plan's legs are numbered from 1 (planUnbury) and issued together in that
// order (issueLegsTx), and a re-plan is issued after the chapter it replaces has
// closed, so by id the newest plan starts at the newest leg numbered 1.
// Children with no leg numbered 1 are no planner's: they are read as the open
// set, as before.
func closingChapter(children, open []*orders.Order) []*orders.Order {
	var start *orders.Order
	for _, c := range children {
		if c.Sequence == 1 && (start == nil || c.ID > start.ID) {
			start = c
		}
	}
	if start == nil {
		return open
	}
	var chapter []*orders.Order
	for _, c := range children {
		if c.ID >= start.ID {
			chapter = append(chapter, c)
		}
	}
	return chapter
}

// chapterEndedInFailure reports whether the chapter that just closed closed
// because a LEG ended it (it failed, or it was cancelled without the chapter-end
// marker) rather than because its plan went stale.
//
// It picks the words the demand is re-queued with, and nothing else. Both
// endings leave the demand in identical shape — that is why they share one path
// — so this must not be allowed to become a second decision point. It reads the
// boundary child itself: the newest child that ended a chapter is the one that
// ended THIS chapter. With no such child the chapter end was reached by a leg
// cancelled without the marker (a person ending one leg, a fleet stop) and had
// nothing left to cancel under it, a leg that kept its bin among the rest; that
// is a leg's ending too (TestRestartRow_NamesTheLegThatEndedTheChapter).
func chapterEndedInFailure(children []*orders.Order) bool {
	var newest *orders.Order
	for _, c := range children {
		if !endsItsChapter(c) {
			continue
		}
		if newest == nil || c.ID > newest.ID {
			newest = c
		}
	}
	if newest == nil {
		return true
	}
	// ONLY THE STALE-PLAN MARKER GETS THE STALE-PLAN WORDS. Everything else that
	// ends a chapter — a failed leg, a swept one, a leg cancelled under gate 1's
	// own marker — is a leg that stopped, and the demand should be told that
	// rather than told its plan aged out.
	return !(newest.Status == StatusCancelled && newest.ErrorDetail == reshuffleDissolveDetail)
}

// legFailedDemandDetail is the demand's restart row when a leg ended its chapter:
// the leg-failed sentence, naming the leg whose own failure did it and that
// leg's reason — "reshuffle dissolved: dig leg 3201 failed (RDS error 60009: …);
// the demand re-plans". Before 2026-11-05 it was the bare sentence and the cause
// sat one order over on a leg the station never sees (the swap partner's
// problem, deadLegWhy, one family up).
//
// THE PARENT'S ROW ONLY. The siblings cancelled with it keep the bare marker:
// IsChapterEndCancel matches it exactly, and so does soakstat's count. This row
// is a history line read by people, not matched by anything.
//
// The leg named is the newest child whose own end closed a chapter: one that
// FAILED (not on configuration), or one CANCELLED without a chapter-end marker
// (a person ending one leg, a fleet stop: the chapter end's way in), named
// "was cancelled". A chapter's legs are issued after the chapter before it
// closed, so the newest such child is this chapter's. A sibling cancelled by
// the chapter's close carries the marker and says nothing new; a swept leg's
// reason went to the recovery ledger (reconciliation_service.go). None → the
// bare sentence (TestLegFailedDemandDetail,
// TestRestartRow_NamesTheLegThatEndedTheChapter).
func legFailedDemandDetail(children []*orders.Order) string {
	var dead *orders.Order
	for _, c := range children {
		ended := (c.Status == StatusFailed && !dplan.IsConfigFailure(c.ErrorDetail)) ||
			(c.Status == StatusCancelled && !IsChapterEndCancel(c.ErrorDetail))
		if ended && (dead == nil || c.ID > dead.ID) {
			dead = c
		}
	}
	if dead == nil {
		return reshuffleLegFailedDetail
	}
	verb := "failed"
	if dead.Status == StatusCancelled {
		verb = "was cancelled"
	}
	return fmt.Sprintf("reshuffle dissolved: dig leg %d %s%s; the demand re-plans", dead.ID, verb, deadLegWhy(dead))
}

// CreateCompoundOrder creates a parent order with child orders for a reshuffle plan.
// The children are written in one transaction (writeCompoundChildren), each
// holding no bin claim: a leg's bin is held by the parent's lane, and the leg
// claims it in its hand at dispatch (legNeed). The parent then moves into
// StatusReshuffling via lifecycle.BeginReshuffle, but for a gate-staged parent,
// which keeps `staged`, and a live parent the transition refuses (already
// reshuffling, or a requester in transit), which keeps its status and its dig
// (createCompoundOrder). It is the one creation path for a dig's compound; a
// home clear issues its parent and legs through doors of its own (clear_home.go:
// IssueClearTx, then issueClearSpot or issueClearTrade).
//
// THE CHILDREN ARE WRITTEN BEFORE THE PARENT MOVES, and the order is
// load-bearing. BeginReshuffle used to run first, so a refused claim left the
// parent sitting in `reshuffling` with no compound under it — a status outside
// the acquiring set (IsAcquiring = pending|queued), which means the fulfillment
// scanner never looks at that order again. That was survivable only while every
// creation failure was terminal anyway. It stops being survivable the moment one
// of them becomes a WAIT (a blocker bin claimed by another order — see
// store.BlockerClaimedError): a wait that leaves the order un-scannable is a
// permanent stall, which is worse than the terminal fail it replaced.
//
// Putting the transition after the write also makes the crash window the benign
// one. Interrupted here, the parent is still queued and re-plannable; the old
// order left it reshuffling and childless, which nothing recovers.
//
// The parent should not be moved back out of reshuffling as a repair instead.
// The reason this gave was a deadlock: {Reshuffling → Pending} fires
// fireResumed, whose acquire ran in line, and the scanner, where this refusal
// is discovered on the replay path, holds a non-reentrant scanMu. The engine
// now runs that acquire on its after queue (engine/wiring.go, the
// EventOrderResumed subscriber; engine/after.go), so that reason is gone; the
// rule was not re-argued when this was corrected.
//
// A PARENT THAT HAS ENDED GETS NO DIG. The caller planned from a row it read
// earlier, and a cancel can land in between. The write reads the parent under a
// row lock before anything else (store.OpenCompoundTx), so it serialises
// with the cancel's status write: a terminal parent gets nothing written and
// store.ErrParentGone, and a cancel that comes after the commit finds the
// children in its cascade. A parent that cannot begin reshuffling after the
// write and has ended in that window is no longer logged and advanced: its legs
// are withdrawn and the error is ErrParentGone (withdrawIfParentEnded). A live
// parent the transition refuses (already reshuffling, or a requester already in
// transit) keeps its dig and advances, as a gate-staged one does. Callers stop on ErrParentGone and release the lane they took in
// the parent's name: the plain dig in planning_service planBuriedReshuffle,
// which drops it on any error, and the requester's dig in proposeLaneClearDig,
// which drops it even for a gate-staged requester. AdvanceCompoundOrder sends no
// leg of a terminal parent. "Live" is non-terminal, so a gate-staged parent
// still takes its dig as it stands.
func (d *Dispatcher) CreateCompoundOrder(parentOrder *orders.Order, plan *ReshufflePlan) error {
	return d.createCompoundOrder(parentOrder, plan, nil, nil)
}

// createDigCompound is the planning service's door onto createCompoundOrder: a
// dig planned for a buried bin, its lane taken with its legs.
func (d *Dispatcher) createDigCompound(parentOrder *orders.Order, plan *ReshufflePlan, dig *digLaneTake) error {
	return d.createCompoundOrder(parentOrder, plan, nil, dig)
}

// createCompoundOrder is CreateCompoundOrder with two more inputs. legsWritten,
// when not nil, runs once the legs exist and before the parent's status moves.
// A demand that records why it waits for its own dig records it there, so the
// wait is on the row while the order is still acquiring, and only once the dig
// is real: a refusal of the legs writes nothing.
//
// dig, when not nil, is the dig's lane, taken in the transaction that writes the
// legs (digLaneTake): every production dig passes one. A lane another holder
// owns refuses the whole dig — nothing is written and nothing is held — and the
// error carries reservations.ErrReservationConflict (digLaneRefused).
func (d *Dispatcher) createCompoundOrder(parentOrder *orders.Order, plan *ReshufflePlan, legsWritten func(), dig *digLaneTake) error {
	if err := d.writeCompoundChildren(parentOrder, plan, dig.inTx(parentOrder.ID, plan.Fit)); err != nil {
		return err
	}
	if d.compoundWrittenHook != nil {
		d.compoundWrittenHook(parentOrder.ID)
	}
	if legsWritten != nil {
		legsWritten()
	}
	// ── A GATE-STAGED PARENT KEEPS ITS STATUS (§R.104) ────────────────────
	//
	// `staged` is TRUE of it: there is a robot standing at a lane's mark holding a
	// bin. Moving it to `reshuffling` would be a lie about the floor, and
	// {staged → reshuffling} is not a legal transition anyway — which is the fact
	// two review rounds read as "therefore this shape needs a folder forever".
	//
	// The reversal is §R.104's, argued in writing: those rounds conflated
	// RE-PLANNING with RESUMING. A committed robot cannot be re-planned, and does
	// not need to be — its plan is intact, only PRECEDED by a dig chapter, and its
	// resume is the splice-append rather than the queue round-trip. No transition
	// is needed at either end, so none is taken, and the order is recognised as a
	// parent by the only thing that ever mattered: it has children.
	//
	// ONE CREATION DOOR STILL. CreateCompoundChildrenOnly was deleted for being a
	// second one, and its tombstone is right above this — "a second door is a
	// second place for the two halves to get out of order". So the question is
	// asked HERE, inside the one door, rather than by giving the new shape a door
	// of its own.
	if IsGateStaged(parentOrder) {
		d.setQueueReason(parentOrder, protocol.QueueStorageRearranging, CauseStagedOwnDig,
			QueueParams{DigOrderID: parentOrder.ID})
		log.Printf("dispatch: order %d is standing at its mark and digging its own lane open "+
			"(%d steps) — it keeps `staged` and its lane lock; its tail is appended where it stands "+
			"when the chapter closes", parentOrder.ID, len(plan.Steps))
	} else if err := d.lifecycle.BeginReshuffle(parentOrder, reshuffleBeginDetail(plan)); err != nil {
		if gone := d.withdrawIfParentEnded(parentOrder); gone != nil {
			// The lane was committed with the legs; an ended parent holds nothing.
			if dig != nil {
				d.laneLock.Unlock(dig.laneID, parentOrder.ID)
			}
			return gone
		}
		// A LIVE PARENT THE TRANSITION REFUSES KEEPS ITS DIG, as a gate-staged one
		// does. Two shapes reach here and both are lawful: a parent already in
		// `reshuffling` taking a re-planned chapter (reshuffling → reshuffling is not
		// an edge), and a requester already `in_transit` whose own dig rescues it
		// (TestServiceDig_StaleDigDissolves_DemandUntouched and
		// TestWindow3_TheRequestersOwnMouthHoldDoesNotRefuseItsOwnRescue). Its
		// status is already what the floor says; the legs advance under it.
		log.Printf("dispatch: compound %d keeps %s under its dig: %v", parentOrder.ID, parentOrder.Status, err)
	}
	return d.AdvanceCompoundOrder(parentOrder.ID)
}

// withdrawIfParentEnded is CreateCompoundOrder when the parent cannot be moved
// into `reshuffling` after the legs are written: if the parent has ended, the
// legs are withdrawn and the result is ErrParentGone; if it is live, nil.
//
// The parent ended in that window means a cancel landed between the commit and
// the transition. The write took the parent's row first, so a cancel's cascade
// lists these legs after they exist and cancels them too; the second cancel of
// a leg is a no-op. Withdrawing here as well covers an end that does not
// cascade. Nothing is advanced, and the caller stops.
func (d *Dispatcher) withdrawIfParentEnded(parent *orders.Order) error {
	fresh, err := d.db.GetOrder(parent.ID)
	if err != nil || !protocol.IsTerminal(fresh.Status) {
		return nil
	}
	children, lerr := d.db.ListChildOrders(parent.ID)
	if lerr != nil {
		log.Printf("dispatch: compound %d: list the legs to withdraw: %v", parent.ID, lerr)
	}
	for _, c := range children {
		d.lifecycle.CancelOrder(c, parent.Requester(), reshuffleWithdrawnDetail, CancelCause{})
	}
	log.Printf("dispatch: compound %d ended (%s) as its dig was written: legs withdrawn", parent.ID, fresh.Status)
	return &store.ParentGoneError{ParentID: parent.ID, Status: fresh.Status}
}

// reshuffleWithdrawnDetail is the cancel prose on a leg whose parent ended as
// the legs were written.
const reshuffleWithdrawnDetail = "reshuffle withdrawn: the parent ended as its dig was written"

// firstLaneName resolves a readable name for the first of a compound's held
// lanes, for a queue sentence. Empty when there are none or the read fails — a
// sentence with no lane is less specific, and inventing one is worse.
func (d *Dispatcher) firstLaneName(laneIDs []int64) string {
	for _, id := range laneIDs {
		if lane, err := d.db.GetNode(id); err == nil && lane != nil {
			return lane.Name
		}
	}
	return ""
}

// hasOpenDigChapter reports whether an order has a dig chapter still running —
// any non-terminal child. It is the recognition predicate §R.104 leans on ("a
// parent is anything with children"), asked about the LIVE half.
//
// FAIL CLOSED: an unreadable child set answers YES. Every caller uses it to
// decide whether to hold off doing something to a parent mid-excavation, and
// doing that thing on a read that did not answer is the direction that breaks.
func (d *Dispatcher) hasOpenDigChapter(orderID int64) bool {
	children, err := d.db.ListChildOrders(orderID)
	if err != nil {
		log.Printf("dispatch: could not read order %d's children while asking whether its chapter is "+
			"open: %v (assuming it is)", orderID, err)
		return true
	}
	for _, c := range children {
		if !protocol.IsTerminal(c.Status) {
			return true
		}
	}
	return false
}

// reshuffleBeginDetail is the history line a compound parent carries into
// `reshuffling`. Two shapes, because there are now two kinds of dig: one that
// exists to reach a BIN, and one that exists to reach a SLOT (window 3's mouth
// clear, whose plan carries no target bin — see ReshufflePlan.TargetBin).
//
// It is a function rather than an inline Sprintf because the inline form
// dereferenced plan.TargetBin unconditionally, which is a nil panic the moment a
// second kind of plan exists. The nil arm is the reason this is here.
func reshuffleBeginDetail(plan *ReshufflePlan) string {
	if plan.TargetBin == nil {
		return fmt.Sprintf("reshuffling: %d steps to clear the path to %s",
			len(plan.Steps), nodeName(plan.TargetSlot))
	}
	return fmt.Sprintf("reshuffling: %d steps to unbury bin %d", len(plan.Steps), plan.TargetBin.ID)
}

// CreateCompoundChildrenOnly WAS HERE AND IS DELETED. It was
// CreateCompoundOrder minus the BeginReshuffle transition, for a parent already
// sitting at StatusReshuffling where that transition would log a spurious
// "illegal transition: reshuffling → reshuffling".
//
// Its one production caller was the synthetic restore-blockers parent, and that
// subsystem went with the restore deletion. What kept it alive afterwards was
// three TEST fixtures that placed a parent at Reshuffling themselves — so an
// exported second creation door survived, in the busiest lifecycle in the
// package, to serve callers that do not ship.
//
// The fixtures drive CreateCompoundOrder from a live status now, which is what
// production does. ONE DOOR FOR A DIG'S COMPOUND: every dig writes its children
// and then moves its parent through BeginReshuffle, but a gate-staged parent,
// which keeps its status (createCompoundOrder). A home clear is the other
// compound, issued through doors of its own (clear_home.go: IssueClearTx
// writes the parent, moved by transitionTx, and the partial's move on the
// caller's transaction; issueClearSpot or issueClearTrade the empty's moves on
// theirs). Uniformity
// applied to creation — a second door is a second place for the two halves to
// get out of order, which is exactly the ordering this function's neighbour
// spends fifteen lines explaining.

// writeCompoundChildren issues the compound's legs from the plan on one
// transaction, with the dig's lane when lanes is set (store.OpenCompoundTx).
// Each leg is issued holding no bin row, its bin held by the parent's lane, and
// its ranked steal and parking pencil follow its row (store.HoldLegTx). It
// touches the parent's STATUS not at all — that is the caller's (see
// CreateCompoundOrder).
func (d *Dispatcher) writeCompoundChildren(parentOrder *orders.Order, plan *ReshufflePlan, lanes *store.CompoundLanes) error {
	tx, err := d.db.Begin()
	if err != nil {
		return fmt.Errorf("begin the dig's issue: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	displaced, stolen, err := d.issueLegsTx(tx, parentOrder, plan, lanes)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		// A PENCIL REFUSED IS A SHORT WALK. The slot the walk found for a blocker
		// was taken between the walk and the issue (a store, another dig), so the
		// dig does not start and nothing was written: the same no-shuffle-slot
		// wait both doors already answer.
		var taken *store.ParkingTakenError
		if errors.As(err, &taken) {
			blockers := 0
			for _, s := range plan.Steps {
				if s.Park != nil {
					blockers++
				}
			}
			return &dplan.DigShortError{Blockers: blockers, Walk: fmt.Errorf("%w: %v", ErrNoShuffleSlot, err)}
		}
		// %w, not %v: store.BlockerClaimedError has to survive this wrap for the
		// planners to tell a congestion refusal from a fault.
		return fmt.Errorf("create compound children: %w", err)
	}
	// AFTER THE COMMIT, and only after it: a displaced order is a consequence of
	// a steal that happened, and the log of a steal that rolled back would count
	// a theft that never was.
	store.LogSteals(stolen)
	d.failDisplacedForCart(displaced)
	d.markLegsWaitingTheirTurn(parentOrder, plan)
	return nil
}

// issueLegsTx is writeCompoundChildren's transaction: the compound opened, then
// each leg issued and its own acts after its row.
func (d *Dispatcher) issueLegsTx(tx *sql.Tx, parentOrder *orders.Order, plan *ReshufflePlan, lanes *store.CompoundLanes) ([]store.DisplacedForCart, store.Steals, error) {
	if err := store.OpenCompoundTx(tx, parentOrder.ID, lanes); err != nil {
		return nil, nil, err
	}
	var displaced []store.DisplacedForCart
	var stolen store.Steals
	for _, step := range plan.Steps {
		leg, _, err := issue(tx, d.legNeed(parentOrder, step), dplan.Plan{})
		if err != nil {
			return nil, nil, fmt.Errorf("issue the leg at sequence %d: %w", step.Sequence, err)
		}
		cc := store.CompoundChild{Order: leg}
		if step.Park != nil {
			cc.Park, cc.ParkByRank, cc.ParkNamed = step.Park.ID, step.ParkByRank, parentOrder.ID
			cc.ParkNote = store.HolderNote{
				Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: parentOrder.ID}),
				Code:   protocol.QueueWaitingForSlot,
				Cause:  string(CauseSlotTaken),
				Actor:  "dispatcher",
			}
		}
		byHand, took, err := store.HoldLegTx(tx, cc)
		if err != nil {
			return nil, nil, err
		}
		displaced, stolen = append(displaced, byHand...), append(stolen, took...)
	}
	return displaced, stolen, nil
}

// legNeed is one dig leg as its issue writes it: a move of the step's bin, for
// its parent, at its turn (Leg), holding no bin row.
func (d *Dispatcher) legNeed(parentOrder *orders.Order, step ReshuffleStep) Need {
	// The payload the leg is moving, read off the bin it names. The column was
	// blank on every child ever written, which made "how much does payload X move
	// in reshuffling" unanswerable from the orders table, and gave every
	// reshuffle move the default load sequence — the dispatcher picks the
	// robot's bin-task sequence from PayloadCode.
	//
	// A missing bin is not fatal here. The leg still names the bin id and the
	// steal still runs; only the payload label is lost, and failing the whole
	// compound over a label would trade a reporting gap for a stopped reshuffle.
	var payloadCode string
	if bin, err := d.db.GetBin(step.BinID); err != nil {
		log.Printf("dispatch: compound child for bin %d: cannot read payload code: %v", step.BinID, err)
	} else if bin != nil {
		payloadCode = bin.PayloadCode
	}
	need := Need{
		Type: OrderTypeMove,
		// A minted identity, like every other order. It used to be BUILT from the
		// parent's — "<parent-uuid>-step-<sequence>" — which is a structural name,
		// not an identity, and re-planning a parent's steps produced the same
		// string again: a duplicate in the column migration v71 makes unique.
		// Nothing read the name: children are found by parent_order_id and
		// ordered by sequence (ListChildOrders / GetNextChildOrder). The fleet
		// still gets it as ExternalID, an opaque correlation token.
		Ref:         uuid.New().String(),
		Station:     parentOrder.StationUID,
		RequestedBy: parentOrder.RequestedBy,
		// THE STATION HAS NO ROW FOR A LEG: it made the parent, and the leg's UUID
		// is the one minted above. So the leg is station-unaware (StationKnows
		// false): no ack, no waybill, no status tell, no staged, error, cancel
		// or skip goes under it. Each went, and each was "not found" at the
		// Edge (the M8 sim, 2026-11-28: nine messages a leg). The station hears
		// the dig from its own order's writes (reshuffling while it digs).
		//
		// ITS MATERIAL NOTICES SPLIT BY WHAT IT CARRIES (owner, 2026-11-29,
		// seventh answers A4). The retrieve, the leg that brings the station's
		// own bin to the parent's delivery, projects to the parent's requester
		// and speaks as the station's order: its lift, its landing and its
		// delivered name the parent's UUID (engine materialNotice,
		// plantclaims.ResolveLandingAddress), so the Edge finds its row and a
		// seat's standing hold survives the landing (D4). A leg that only moves
		// a blocker projects to nobody and tells no station anything. Pinned by
		// TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder (engine) and
		// TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsCoreNamesNoLegToTheStation.
		StationKnows: false,
		Projects:     legProjects(parentOrder, step),
		Desc:         fmt.Sprintf("reshuffle %s: bin %d", step.StepType, step.BinID),
		PayloadCode:  payloadCode,
		// The source intent is the move's, local by name (SourceIntentForType):
		// the leg names its exact bin and there is nothing to find. Children never
		// reach the finder (the scanner skips any order with a parent;
		// TestCompoundChild_StaysOutOfTheSourceFinder).
		//
		// The derivative site: an order created in service of another order
		// inherits its origin AND ITS CLASS. A dig move exists only because the
		// parent needed a buried bin, so it is part of the cost of the parent's
		// demand and belongs in that episode's count. STAMPED FORWARD, NOT WALKED:
		// a read-time walk up parent_order_id is one level deep, so it cannot
		// reach an episode from a grandchild, and it would re-derive at read time
		// a value this order was handed at its issue. Copying the class too is
		// what stops a no_demand parent's digs arriving as fresh orphans.
		OriginID:    parentOrder.OriginID,
		OriginClass: parentOrder.OriginClass,
		Leg:         &Leg{Parent: parentOrder.ID, Sequence: step.Sequence, Bin: step.BinID},
	}
	if step.FromNode != nil {
		need.Source = step.FromNode.Name
	}
	if step.ToNode != nil {
		need.Delivery = step.ToNode.Name
	}
	// Simple-retrieve reshuffles emit a "retrieve" step with no ToNode and rely
	// on this fallback to land the bin at the parent retrieve's lineside
	// DeliveryNode.
	//
	// Complex-order reshuffles do NOT go through this branch:
	// PlanReshuffleUnburyOnly emits no retrieve step at all — the complex parent
	// resumes and runs its own pickup against the now-accessible original slot.
	//
	// Adding a "retrieve" step to PlanReshuffleUnburyOnly without a ToNode would
	// silently inherit parentOrder.DeliveryNode, which for a complex parent is
	// the *last* step's node (extractEndpoints in complex_steps.go) — wrong
	// destination for the unbury step's deliverable. Don't.
	if step.StepType == protocol.StepRetrieve && need.Delivery == "" {
		need.Delivery = parentOrder.DeliveryNode
	}
	return need
}

// legProjects is the station a dig leg's material notices go to: its parent's
// requester for the retrieve, the leg that brings the station's own bin (the
// plan's target, to the parent's delivery: PlanReshuffle), and nobody for an
// unbury, which only moves a blocker out of the way (planUnbury). The step type
// is the plan's own fact about the leg, read where the leg is born.
func legProjects(parentOrder *orders.Order, step ReshuffleStep) string {
	if step.StepType != protocol.StepRetrieve {
		return ""
	}
	return parentOrder.Requester()
}

// markLegsWaitingTheirTurn writes the turn wait on every leg after the first:
// pending behind an earlier sibling, which the chapter's advance releases.
// Leg 968 of the 10-09 demo waited that way with nothing on its row, and the
// cause sweep, reading queued orders only, did not see it. One UPDATE per dig
// birth. The first leg is advanced at once and writes its own wait if held.
func (d *Dispatcher) markLegsWaitingTheirTurn(parent *orders.Order, plan *ReshufflePlan) {
	if len(plan.Steps) < 2 {
		return
	}
	first := plan.Steps[0].Sequence
	for _, s := range plan.Steps {
		if s.Sequence < first {
			first = s.Sequence
		}
	}
	lane := ""
	if plan.Fit != nil {
		lane = plan.Fit.Lane
	}
	reason := FormatQueueSentence(protocol.QueueStorageRearranging, QueueParams{Lane: lane, DigOrderID: parent.ID})
	if err := d.db.MarkCompoundLegsWaiting(parent.ID, first, reason, string(protocol.QueueStorageRearranging),
		string(CauseDigLegTurn)); err != nil {
		log.Printf("dispatch: dig %d: write the turn wait on its later legs: %v", parent.ID, err)
	}
}

// failDisplacedForCart ends the orders for one cart whose cart this dig took.
//
// ── WHY THIS IS A FAILURE AND NOT A WAIT ─────────────────────────
//
// Congestion waits, and this is not congestion. The steal has committed: the
// bin's whole reservation book was swept and re-written to the dig's leg, and
// the order still points at that bin with nothing behind the pointer. Nothing in
// the tree re-acquires a bin for an order that already names one — dispatchHeldBin
// confirms by id and the confirm CAS requires the row — so leaving it live is not
// a wait, it is a queued order with claim-failed on it and no releaser, forever.
//
// The two alternatives were both worse and both were ruled out. Un-pointing it
// re-sources it, and for a node-local move that is Core substituting a different
// bin for the one a person named. Re-pointing it at the bin's new home keeps the
// substitution honest but not the hold: it would still have no reservation and
// would wedge on the same claim, so it needs a re-acquire path that does not
// exist yet. When one does, this becomes a wait with a named releaser and the
// terminal goes away.
//
// Best-effort per order: one that cannot be read or has already gone terminal is
// logged and skipped, and the dig is never failed for it — the excavation is a
// fact by the time this runs.
func (d *Dispatcher) failDisplacedForCart(displaced []store.DisplacedForCart) {
	for _, v := range displaced {
		ord, err := d.db.GetOrder(v.OrderID)
		if err != nil || ord == nil {
			log.Printf("dispatch: dig %d took bin %d from order %d, an order for it, and that order "+
				"could not be read back to end it (%v) — it is pointing at a bin it does not hold",
				v.DigID, v.BinID, v.OrderID, err)
			continue
		}
		if protocol.IsTerminal(ord.Status) {
			continue
		}
		where := v.ParkedAt
		if where == "" {
			where = "a shuffle slot in the same group"
		}
		detail := fmt.Sprintf("a dig (order %d) had to move bin %d out of its way and parked it at %s. "+
			"This order is for that bin, so it is not re-aimed at a different "+
			"one — re-issue it against the bin's new position", v.DigID, v.BinID, where)
		if fErr := d.lifecycle.FailWithRef(ord, ord.Requester(),
			string(protocol.TermBinDugAway), detail, protocol.TermRef{Node: where}); fErr != nil {
			log.Printf("dispatch: could not fail order %d, an order for its bin, after dig %d took bin %d (%v)",
				v.OrderID, v.DigID, v.BinID, fErr)
		}
	}
}

// AdvanceCompoundOrder dispatches the next child of a compound not yet handed to
// the fleet (GetNextChildOrder: orders.AwaitingFleetSQL, not `pending`).
func (d *Dispatcher) AdvanceCompoundOrder(parentOrderID int64) error {
	return d.advanceCompound(parentOrderID, nil)
}

// advanceCompound is AdvanceCompoundOrder reporting, through dispatched (nil
// for a caller that does not ask), whether THIS call handed a leg to the
// fleet. A lost status CAS, a refusal, a hold and a chapter end all leave it
// false. The floor asks (redriveHeldCompoundLegs): it records a held leg as
// its own release only when its own call dispatched one, and order 263 lost
// the CAS and was recorded anyway (DECISIONS D27 F2).
func (d *Dispatcher) advanceCompound(parentOrderID int64, dispatched *bool) error {
	// THE SIBLING-IN-FLIGHT GUARD IS GONE. It used to refuse to advance while any
	// sibling was non-pending and non-terminal, and it was carrying two
	// properties fused into one condition:
	//
	//   1. exactly-once dispatch per child — load-bearing, and accidental
	//   2. one child at a time — the serialization being retired here
	//
	// (1) now stands on its own, below: a child that already carries a
	// VendorOrderID is never dispatched again, keyed on a durable witness rather
	// than on what its siblings happen to be doing. That separation landed
	// first, deliberately, because removing this loop with the two still fused
	// would dispatch every child twice — fireCompleted fires on BOTH
	// (*, Delivered) and (Delivered, Confirmed), so this function re-enters
	// across one sibling's lifecycle. The 2026-05-27 incident was one robot's
	// worth of work dispatched three times, not three legitimate legs.
	//
	// (2) is replaced by the LANE gate below, which is a different and narrower
	// rule: a child waits for the lane it needs to be empty, not for its
	// siblings to be finished. THAT IS THE WHOLE GAIN. An unbury leg releases its
	// occupancy when it PLACES its blocker, while it is still driving back and
	// still non-terminal — so the next leg enters the lane during that return
	// trip instead of after it. Several children in flight, one inside.
	next, err := d.db.GetNextChildOrder(parentOrderID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		// A real DB error (connection drop, query/scan failure) is NOT the same
		// as "no more pending children". Bail without transitioning the parent or
		// releasing the lane so the next completion/failure event retries —
		// instead of prematurely completing/failing/resuming the parent (and
		// unlocking the lane) while child reshuffle steps are still queued, the
		// 2026-05-27 three-robots-in-one-corridor failure class.
		log.Printf("dispatch: get next child for compound %d: %v", parentOrderID, err)
		return err
	}
	if err != nil {
		// sql.ErrNoRows — no child still awaits the fleet. Everything from here is the
		// chapter-close half of this function and lives in
		// advanceCompoundChapterEnd: it shares no local with the dispatch half
		// below and reads only parentOrderID.
		return d.advanceCompoundChapterEnd(parentOrderID)
	}

	// A TERMINAL PARENT'S LEG IS NEVER SENT. Its cascade cancels the legs it
	// lists, and the compound write serialises with the cancel on the parent's
	// row, so a leg found pending here under an ended parent is one that cascade
	// is about to cancel or did not see (an end that does not cascade). Either
	// way no robot drives it: the cascade's own tail runs here, cancelling every
	// live leg, releasing their claims and the lanes the parent holds.
	if parent, perr := d.db.GetOrder(parentOrderID); perr == nil && protocol.IsTerminal(parent.Status) {
		log.Printf("dispatch: compound %d is %s: leg %d is not dispatched, its legs are cancelled",
			parentOrderID, parent.Status, next.ID)
		d.cancelCompoundChildren(parent, parent.Requester(), fmt.Sprintf("parent order %s", parent.Status),
			CancelCause{}, d.digLanesHeld(parent.ID))
		return nil
	}

	// Dispatch the child to fleet
	//
	// A MISSING DELIVERY NODE IS NOW A SHAPE, NOT A FAULT — for a compound child.
	//
	// An unbury leg carries no destination on purpose: planUnbury stopped binding
	// shuffle slots at plan time, so the leg ships unsealed, dwells in the lane it
	// is digging, and Core chooses where the blocker goes at release
	// (awaitsReleaseTimeDestination, dig_dwell.go). Failing it here would fail
	// every dig in the plant.
	//
	// The loud arm does not disappear, it MOVES to a question with an answer: a
	// destination-deferred leg must have somewhere to stand, and the dwell plan
	// fails with ErrNoDwellSlot when its pickup is not in a lane or the lane has no
	// usable slot. That is the same geometry fault this arm was catching, named
	// properly — see the dispatch call at the end of this function.
	//
	// A MISSING PICKUP is still a fault, and which kind is read off the leg's
	// slot (emptyPickupDetail). Like the three arms below, it ends the leg
	// through the failure door and sends nothing after it.
	if next.SourceNode == "" {
		detail, err := d.emptyPickupDetail(next)
		if err != nil {
			log.Printf("dispatch: compound %d child %d — has no pickup, and its bin's slot could not be read: "+
				"%v (holding the child)", parentOrderID, next.ID, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
			return nil
		}
		return d.failLegThatCannotBeBuilt(parentOrderID, next, detail)
	}

	// THE SAME THREE-WAY SPLIT the reshuffle planners make (read_vs_missing.go),
	// applied to the two node reads a leg cannot proceed without. Both used to
	// fail the leg on any error, so a database that did not answer killed a leg —
	// and a failed leg fails the whole dig and the demand behind it, which makes
	// this the most expensive place in the family to get wrong.
	//
	// Releaser for the hold: the leg stays unsent, which is what
	// GetNextChildOrder selects (orders.AwaitingFleetSQL), so the next
	// lane-clearing redrive or completion event brings it straight back.
	sourceNode, err := d.db.GetNodeByDotName(next.SourceNode)
	if readFailed(err) {
		log.Printf("dispatch: compound %d child %d — could not read source node %q: %v (holding the child)",
			parentOrderID, next.ID, next.SourceNode, err)
		d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
		return nil
	}
	if err != nil || sourceNode == nil {
		return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("source node", next.SourceNode))
	}

	// THE DESTINATION READ IS SKIPPED WHEN THERE IS NO DESTINATION YET. A
	// destination-deferred leg has nothing to resolve here — asking for node ""
	// would come back empty and land in the config-fault arm below, failing every
	// dig. destNode stays nil and every reader beneath is written for that: the
	// admission call treats a nil node as "this move does not touch a lane here",
	// the leg's hand enters nothing for it, and destName carries the empty string into the
	// operator sentences, which is honest — the destination is not chosen.
	var destNode *nodes.Node
	if next.DeliveryNode != "" {
		destNode, err = d.db.GetNodeByDotName(next.DeliveryNode)
		if readFailed(err) {
			log.Printf("dispatch: compound %d child %d — could not read delivery node %q: %v (holding the child)",
				parentOrderID, next.ID, next.DeliveryNode, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
			return nil
		}
		if err != nil || destNode == nil {
			return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("delivery node", next.DeliveryNode))
		}
	}
	destName := ""
	if destNode != nil {
		destName = destNode.Name
	}

	// A HOME CLEAR'S PARTIAL MOVE WAITS FOR THE HOME TO EMPTY (clear_home.go).
	// Its drop carries the vacate stamp (the home's carrier, the home); until
	// that carrier has been lifted off the home the move is held here, before
	// any robot is sent, with the cause on its row. PopVacateHeld re-drives it
	// (RedriveVacateOnLift) on the lift and on its floor. A child with no stamp
	// (every dig leg) decodes nothing and asks nothing.
	if d.clearDropHeld(next) {
		return nil
	}

	// MAY THIS MOVE HAPPEN NOW. One decision, asked in one place — this used to
	// ask only "is anyone inside the lane" (laneOccupiedForChild, now deleted),
	// which is a strict subset of the question and was never the whole of it.
	//
	// A subset was safe while a dig excluded everyone else from the lane by
	// construction, so the answers it did not ask for could not come back no.
	// Under the fold that stops holding: this runs per move rather than once per
	// compound, against a lane that other work has had time to change.
	//
	// What delegating ADDS here, all three of them behaviour:
	//
	//   - a lane that cannot be RESOLVED now holds the child. lanesFor logged the
	//     failure and continued, so an unresolvable lane contributed no checks and
	//     the leg went out against a lane nothing had looked at.
	//   - a foreign dig on the DESTINATION lane now holds it. Occupancy alone
	//     misses this: a dig claims a lane for a whole reshuffle without anyone
	//     being inside it at that instant, so a leg could place its blocker into a
	//     lane another reshuffle owns. Plan-time destination filtering
	//     (ListChildNodesUnlocked) excluded dig-held lanes when the plan was
	//     built, which is exactly the guarantee the fold removes.
	//   - a bin that has become unreachable now holds the leg instead of sending
	//     a robot to a slot behind another bin.
	//
	// The dig on the leg's OWN parent still admits -- ownsDig (lane_gate.go)
	// routes the leg's question to its parent, brief 3's defect 1. Without that
	// exemption a leg parks behind the lock that only its own completion clears.
	//
	// Staying pending is not a failure and not a retry: the sibling's dropoff
	// completion releases its occupancy and re-enters this function, so the wait
	// is exactly as long as the lane is busy.
	// No skip set: a compound leg asks every physical question, which is the
	// zero value. Declaring it would be noise; forgetting it is safe by design
	// (admissionSkips).
	v, err := d.admit(admissionSituation{order: next, sourceNode: sourceNode, destNode: destNode})
	if err != nil {
		// FAIL CLOSED. An unreadable lane is a busy lane: refusing costs a retry
		// on the next event, and dispatching into a lane whose state could not be
		// read costs a collision.
		//
		// AND THE CAUSE GOES ON THE ROW, exactly as the refusal arm below does it.
		// This arm held the child and wrote nothing, so a leg stalled on a lane
		// Core could not READ looked identical to a leg nobody had reached yet —
		// and the two are investigated differently. The distinct cause is the
		// point: an undetermined answer is Core declining, not a busy lane.
		log.Printf("dispatch: admission for compound %d child %d: %v (holding the child)",
			parentOrderID, next.ID, err)
		d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseAdmissionError,
			QueueParams{Destination: destName})
		return nil
	}
	if !v.Admitted() {
		// A REACHABILITY REFUSAL IS NOT A WAIT — it is a plan that went stale.
		//
		// Occupancy and a foreign dig both self-clear: somebody is inside, or
		// somebody owns the lane, and when they leave the lane-clearing redrive
		// re-admits this leg. Reachability is different in kind. It means a bin
		// landed in front of this leg's pickup AFTER the dig was planned, and the
		// dig's blocker list was written once, at planning. Nothing in this
		// compound will ever move that bin, because it is not in the plan — and the
		// demand that would plan a dig for it is the parent, imprisoned in
		// `reshuffling` inside this very compound. The leg holds forever.
		//
		// So the disposition keys on whether anyone is coming for the obstruction.
		if v.Cause() == CauseLaneTargetBuried {
			return d.handleStaleDigLeg(parentOrderID, next, sourceNode, v.Lane())
		}
		// NAME THE OCCUPANT. This line printed the CAUSE and nothing else, and the
		// cause is the one thing a reader already knows — they are reading a
		// refusal. What they need is WHO, and on 2026-08-14 its absence cost the
		// whole diagnosis: "compound 51 child 52 held at its lane (lane-occupied)"
		// could not distinguish a sibling leg of the same dig dwelling inside the
		// corridor (self-clearing, benign) from a complex order that entered before
		// the dig took the lane and is invisible to CanTake, which reads mouth rows
		// only and a complex order takes none. Those are opposite diagnoses and the
		// log could not tell them apart.
		//
		// One read, on a path that has ALREADY refused, so it is off the hot path by
		// construction. A read failure prints nothing extra rather than failing the
		// refusal — the disposition is unchanged either way, and a diagnostic must
		// never be the thing that breaks a wait.
		occupantNote := ""
		if v.Cause() == CauseLaneOccupied {
			if sourceNode != nil && sourceNode.ParentID != nil {
				if occ, oerr := reservations.OccupantsOf(d.db.DB, *sourceNode.ParentID); oerr == nil {
					occupantNote = fmt.Sprintf(" occupants=%v", occ)
				}
			}
		}
		d.dbg("dispatch: compound %d child %d held at its lane (%s)%s",
			parentOrderID, next.ID, v.Cause(), occupantNote)
		// THE WAIT GOES ON THE ROW. Every other wait in the system records why it
		// is waiting; this one wrote nothing at all — no status (the leg stays
		// `pending`), no queue_code, no queue_cause — so its only trace was a debug
		// log that is nil unless DebugLog is wired. A held leg was therefore
		// indistinguishable from a leg nobody had looked at yet, on the row an
		// operator and every diagnostic query actually read.
		//
		// The status deliberately does NOT move, so the cause is written ALONGSIDE
		// the status rather than instead of it. Advisory metadata, never a gate.
		//
		// What makes the leg re-drivable is having no vendor order, not the word
		// `pending` — GetNextChildOrder selects orders.AwaitingFleetSQL. The status
		// stays put because this leg got nowhere and the row should say so.
		//
		// FILED AS A LANE WAIT, like the same verdict at the two complex doors: every
		// cause this arm can carry is a fact about a corridor, and QueueWaitingForSlot
		// rendered "Waiting for a slot" for a leg waiting on a lane. Lane and Payload
		// because rearrangingSentence reads those; Destination was slotSentence's.
		//
		// THE LANE IS THE ONE THAT REFUSED (v.Lane()), not the leg's destination.
		// It used to be destName, so a leg held out of a busy market lane was
		// described as rearranging wherever it was delivering to — the B5 board read
		// "Rearranging lane HLU_S1" for an unloader window
		// (TestCompound_HeldLegSentence_NamesTheRefusingLane). A verdict with no lane
		// renders "Rearranging storage…".
		d.setQueueReason(next, protocol.QueueStorageRearranging, v.Cause(),
			QueueParams{Lane: v.Lane(), Payload: next.PayloadCode})
		return nil
	}

	// A HOME CLEAR'S TRADE LEG GOES WITH ITS PARTNER OR NOT AT ALL
	// (clear_home.go, tradePartnerReady): a partner that cannot be sent holds
	// this leg too, unlifted, with the partner's cause on its row.
	if !d.tradePartnerReady(next) {
		return nil
	}

	// Admitted — clear any cause a previous pass left, so the row does not keep
	// claiming a wait that has ended.
	d.setQueueReason(next, "", "", QueueParams{})

	// EXACTLY-ONCE, per child, independent of any serialization.
	//
	// This is the property the sibling-in-flight guard (gone: this function's
	// head) carried as a side effect, and it was the load-bearing half of it.
	// fireCompleted fires on BOTH (*, Delivered) and (Delivered, Confirmed), so
	// AdvanceCompoundOrder re-enters across one sibling's lifecycle; the
	// createCompound→advanceCompound path used to add a second entry within
	// milliseconds of creation. Those are re-entries, not parallelism — the
	// 2026-05-27 incident was ONE robot's worth of work dispatched three times.
	//
	// VendorOrderID is the durable witness: it is non-empty once and only once a
	// child has been handed to the fleet, it survives a crash, and it does not
	// depend on what any sibling is doing. Re-reading it here rather than
	// trusting `next` closes the window between GetNextChildOrder and this line.
	//
	// The sibling loop that serialized children is gone (this function's head),
	// so this re-read is what exactly-once stands on: a re-entry that finds the
	// child already handed to the fleet returns
	// (TestAdvanceCompound_RefusesASecondDispatchOfOneChild).
	if fresh, rErr := d.db.GetOrder(next.ID); rErr != nil {
		log.Printf("dispatch: re-read child %d before dispatch: %v", next.ID, rErr)
		return rErr // fail closed: an unverifiable child is not dispatched
	} else if fresh.VendorOrderID != "" {
		log.Printf("dispatch: child order %d already dispatched as %s — refusing a second dispatch",
			next.ID, fresh.VendorOrderID)
		return nil
	}

	// Hold B, the leg's presence in the lanes it enters, is taken IN ITS HAND
	// with its bin claim and its status (acquireHand's occupancy step, on the
	// lanes the create enters: the segment before a mark on a gated lane, both
	// ends on an ungated one). It used to be its own autocommit here, before the
	// hand; a leg whose hand then refused would have rested `pending` holding a
	// lane's occupancy. Taken together, a refusal holds nothing.

	// THE CLAIM ON THIS CHILD IS THE HAND'S STATUS CAS. GetNextChildOrder takes
	// the FIRST leg by sequence still awaiting the fleet (orders.AwaitingFleetSQL
	// … LIMIT 1), so two concurrent callers resolve to the SAME child, and the
	// hand's `→ dispatched` compare-and-swap (acquireHand, before the fleet call)
	// lets exactly one of them through. The loser gets ConcurrentTransition and
	// leaves quietly (parkLegOnFleetRefusal's first arm), holding nothing: its
	// hand rolled back, and the occupancy row is the winner's (commitToFleet
	// releases it only on a non-CAS failure, so a lost CAS cannot let the next
	// leg read the winner's lane as empty).
	log.Printf("dispatch: advancing compound order %d, step %d (seq %d)", parentOrderID, next.ID, next.Sequence)

	// Build a synthetic envelope for the child dispatch
	env := d.syntheticEnvelope(next.Requester())
	hand, herr := legHand(next)
	if herr != nil {
		return fmt.Errorf("compound %d: leg %d: %w", parentOrderID, next.ID, herr)
	}
	if err := d.dispatchToFleet(next, env, sourceNode, destNode, hand); err != nil {
		// NOWHERE TO STAND IS GEOMETRY, AND IT FAILS LOUD.
		//
		// This is where the old "missing source or delivery node" arm went. A
		// destination-deferred leg builds its plan at the create seam, and that plan
		// needs a lane and a slot in it to wait at; when either is absent the leg can
		// never be dispatched, however long it waits. Parking it as congestion would
		// hold it under a cause nothing can clear — the same trap the read-vs-missing
		// split exists to avoid — so it takes the config-fault disposition every
		// other unresolvable node on this path takes, naming the lane.
		if errors.Is(err, ErrNoDwellSlot) {
			return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("dwell slot", next.SourceNode))
		}
		var swf *StatusWriteFailed
		if errors.As(err, &swf) {
			// THE CLAIM COULD NOT BE WRITTEN, which is not the fleet saying no: the
			// fleet was never asked, and the hand rolled back whole, so nothing is
			// held. The leg rests `pending` under a read-failed cause for the
			// re-drive.
			log.Printf("dispatch: child order %d → dispatched could not be written: %v — NOT dispatching",
				next.ID, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{Destination: destName})
			return nil
		}
		if ref, ok := AsHandRefusal(err); ok {
			// THE LEG'S BIN IS HELD OUTSIDE THE COMPOUND. Its hand rolled back, so it
			// rests `pending` holding nothing, under the blocker cause the birth would
			// have parked its parent under; the bin's own events re-drive it (the
			// holder's lift and arrival, or its end), as they re-drive the parent's
			// re-plan on the same refusal at birth.
			log.Printf("dispatch: compound %d child %d — its hand was refused: %v (holding the leg)",
				parentOrderID, next.ID, err)
			d.setQueueReason(next, ref.Code, ref.Cause, QueueParams{Payload: next.PayloadCode,
				HolderOrderID: promisedHolder(err)})
			return nil
		}
		d.parkLegOnFleetRefusal(parentOrderID, next, destNode, err)
		return nil
	}
	if dispatched != nil {
		*dispatched = true
	}
	// A HOME CLEAR'S TRADE LEG IS SENT WITH ITS PARTNER, in this same call: the
	// advance goes on once, and the partner — the next child awaiting the fleet —
	// is sent (tradePartnerReady asked for it before this leg went). The
	// recursion ends at the chapter-end half when no child is left unsent. No
	// other child holds after its lift, so every other advance still sends one
	// leg per call (TestCompoundPin_AdvanceSendsOneLegPerCall).
	if holdsAfterLift(next) {
		return d.advanceCompound(parentOrderID, dispatched)
	}
	return nil
}

// failLegThatCannotBeBuilt ends a leg the advance cannot build, through the
// lifecycle's failure door, and sends nothing after it (study round 5, section 2,
// points 1 and 2). The door's event reaches the engine's failure subscriber,
// which closes the rest of the chapter (HandleChildOrderFailure) and re-drives
// the parent off this goroutine; the chapter's end then fails the demand on a
// config failure (chapterStoppedShort) or returns it to be re-planned (gate 1).
//
// It was a bare store write followed by an advance to the next leg: no event,
// so no audit row, no station notice and no sibling closed, and the leg behind
// it was handed to the fleet (docket B1, TestCompound_DigThroughANamelessSlotInALane).
func (d *Dispatcher) failLegThatCannotBeBuilt(parentOrderID int64, leg *orders.Order, detail string) error {
	code := protocol.TermInvalidNode
	if !dplan.IsConfigFailure(detail) {
		code = protocol.TermMissingSource
	}
	if err := d.lifecycle.Fail(leg, leg.Requester(), string(code), detail); err != nil {
		log.Printf("dispatch: compound %d: fail leg %d (%s): %v", parentOrderID, leg.ID, detail, err)
	}
	return nil
}

// emptyPickupDetail is the sentence a leg with no pickup ends with, and the
// question is whether a re-plan could build it.
//
// A dig leg copies its pickup from its slot's name (legNeed), so a leg with
// none was written from a slot with no name, and every re-plan copies the same
// blank: that is a configuration fault, named by the slot's id because a blank
// is not findable (dplan.ConfigFailureID). A leg row that lost its pickup while
// its slot has a name is a damaged row a re-plan writes afresh, so it keeps the
// congestion reading, "missing source node", and gate 1
// (TestCompound_AdvanceSkipsFailedChild_PrematureCompletion). An error is a read
// that did not answer; the caller holds the leg.
func (d *Dispatcher) emptyPickupDetail(leg *orders.Order) (string, error) {
	const damaged = "missing source node"
	binID, err := leg.OnlyBin()
	if err != nil || binID == nil {
		return damaged, nil
	}
	bin, err := d.db.GetBin(*binID)
	if readFailed(err) {
		return "", err
	}
	if err != nil || bin == nil || bin.NodeID == nil {
		return damaged, nil
	}
	slot, err := d.db.GetNode(*bin.NodeID)
	if readFailed(err) {
		return "", err
	}
	if err != nil || slot == nil || slot.Name != "" {
		return damaged, nil
	}
	return (&NamelessSlotError{SlotID: slot.ID}).Error(), nil
}

// legHand is what a dig leg takes at its handover: the bin it moves, claimed
// through the compound's own claim (HandBin.DigLeg). A leg carrying no cart
// takes only its occupancy and status; a leg with several is refused
// (Order.OnlyBin): a dig leg moves one.
func legHand(leg *orders.Order) (Hand, error) {
	bin, err := leg.OnlyBin()
	if err != nil || bin == nil {
		return Hand{}, err
	}
	return Hand{Bins: []HandBin{{BinID: *bin, DigLeg: true}}}, nil
}

// advanceCompoundChapterEnd is the sql.ErrNoRows half of AdvanceCompoundOrder:
// no child is still AWAITING THE FLEET, so the question is no longer "dispatch
// what next" but "is this chapter over, and what does that mean for the
// parent, the lane and the dig".
//
// It said "no PENDING children left", which names a predicate the baton stopped
// using: GetNextChildOrder selects orders.AwaitingFleetSQL — pre-dispatch AND no
// vendor id — so a leg resting pre-dispatch and unsent is still a child this
// half must NOT be reached for.
//
// Moved out verbatim, not rewritten. It never touched the dispatch half's
// locals — its only free variable is parentOrderID — so the split is the
// compiler-checked one, and every comment, banner and ordering inside is
// exactly as it was. The dispatch half and its four recursion sites stay in
// AdvanceCompoundOrder pending the north-star unification.
func (d *Dispatcher) advanceCompoundChapterEnd(parentOrderID int64) error {
	// sql.ErrNoRows — no child is still awaiting the fleet. But "not awaiting the
	// fleet" doesn't mean "done".
	// Children that are dispatched / in_transit / staged / delivered are
	// in flight. We only confirm or fail the compound parent when every
	// child has reached a terminal status (confirmed / failed / cancelled).
	// Without this check, redundant child-completion events (sim FINISHED
	// + HandleOrderReceipt firing back-to-back) can advance through the
	// pending children fast enough that this branch runs before any
	// child has actually confirmed — and CompleteCompound then races
	// ahead of the still-in-flight legs, leaving the lifecycle gate to
	// reject a later child failure with `confirmed -> failed`.
	// FAIL CLOSED, for the same reason GetNextChildOrder does one read earlier.
	// An unreadable child list is not an empty one, and every gate below reads
	// as "nothing left to do" when `children` is nil: digWasDissolved(nil) is
	// false, hasFailedOrCancelled stays false over an empty set, and allTerminal
	// keeps its `true` initialiser because the loop never runs. Execution then
	// falls past the stopped-short arm and the in-flight guard straight to the
	// completion fork, which confirms or resumes the parent and releases its
	// held lanes — with legs potentially still flying. That is the
	// 2026-05-27 three-robots-in-one-corridor failure class, which the sibling
	// read at the top of AdvanceCompoundOrder already refuses to allow.
	//
	// Returning the error re-drives this parent on the next completion or
	// failure event rather than deciding its fate from a read that did not
	// happen.
	children, listErr := d.db.ListChildOrders(parentOrderID)
	if listErr != nil {
		log.Printf("dispatch: list children for compound %d: %v", parentOrderID, listErr)
		return listErr
	}
	// A child that FAILED or was CANCELLED means the reshuffle's housekeeping did
	// NOT complete, so the parent must fail — NOT take the success branch below.
	// Owner-visible decision (2026-07-09): a cancelled reshuffle leg fails the
	// compound. Rationale: a coordinated parent that resumed would re-run its
	// original pickup against a still-buried bin (re-reshuffle / livelock risk);
	// a plain-retrieve parent that "completed" would be wrongly marked Confirmed
	// though its retrieve never ran. A cancelled leg reaches here from the
	// fleet-fault sibling teardown, a person's cancel, or (with the liveness
	// backstop) a lone cancelled last child. SKIPPED stays success — a skipped
	// leg is a moot no-op, not an incomplete one. Revisit if a legitimately
	// skippable-but-cancelled leg is ever introduced.
	//
	// SCOPED TO THE OPEN CHAPTER. All three current-state questions below —
	// did anything go wrong, is everything finished, and which mode was
	// planned — read the generation still in play, not every child the parent
	// has ever had. A superseded generation's legs are cancelled ON PURPOSE;
	// counting them here is what let a re-planned dig read as a failed one.
	// One split, four readers, so the four cannot drift apart again.
	openChildren, _ := compoundGenerations(children)
	hasFailedOrCancelled := false
	allTerminal := true
	for _, c := range openChildren {
		if c.Status == StatusFailed || c.Status == StatusCancelled {
			hasFailedOrCancelled = true
		}
		if !protocol.IsTerminal(c.Status) {
			allTerminal = false
		}
	}

	// Load parent for both branches.
	//
	// A REAL DB ERROR AND A MISSING ROW ARE DIFFERENT ANSWERS, exactly as they
	// are for GetNextChildOrder at the top of AdvanceCompoundOrder.
	//
	// Unreadable: bail. A nil parent does not stop this function — the
	// "parent has already left" guard below requires `parent != nil` to fire,
	// so execution falls THROUGH it, skips every disposition (each is nil-
	// guarded), and still reaches the lane release at the tail. That frees a
	// compound's lanes on the strength of a read that did not happen, which is
	// the same class as the child-list swallow above.
	//
	// sql.ErrNoRows: proceed. The parent row is genuinely gone, and returning
	// an error for that would wedge the compound forever — every later event
	// re-reads the same absent row, so the lanes it held would never be
	// released by anyone. A nil parent IS the right reading here, and the
	// nil-guarded dispositions plus the lane release are the right response.
	parent, pErr := d.db.GetOrder(parentOrderID)
	if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
		log.Printf("dispatch: load parent compound order %d: %v", parentOrderID, pErr)
		return pErr
	}

	// SNAPSHOT THE LANES BEFORE ANY DISPOSITION RUNS. Two of the three below
	// terminalize the parent, and terminalizing deletes its reservations in the
	// same transaction — so a lane read after the disposition is a lane already
	// gone, and the dwellers behind it are never woken. One read here covers all
	// three arms; see unlockLaneForCompound.
	heldLanes := d.digLanesHeld(parentOrderID)

	// A HOME CLEAR'S PARENT DECIDES ITS OWN END (clear_home.go): it has no lane,
	// and a lost leg must never Restart it into the scanner's population.
	if parent != nil && IsClearParent(parent) {
		return d.clearChapterEnd(parent, children)
	}

	// THE PARENT HAS ALREADY LEFT. Every disposition below writes a transition
	// out of `reshuffling` — Fail, CompleteCompound, ResumeCompound all assume
	// the parent is still in it — so a parent that has moved on is one this
	// compound no longer speaks for.
	//
	// Two ways that happens, and neither is an error: an operator cancelled the
	// parent (cancelCompoundChildren cancelled the legs; a late child completion
	// arrives here afterwards), or a dissolve already returned it to the
	// acquiring set and it is re-planning. Without this guard the first case
	// tried to Fail a cancelled order — rejected by the state machine, logged as
	// an error, harmless but wrong — and the second would FAIL A LIVE
	// RE-PLANNING ORDER, which is the demand the dissolve just saved.
	//
	// ── A GATE-STAGED PARENT HAS NOT LEFT: IT NEVER ENTERED (§R.104) ──
	//
	// This guard reads "not `reshuffling`" as "moved on", which was true while
	// every compound parent passed through that status. A parent that dug its
	// own lane open from the mark never took the transition at all — `staged`
	// is the truth about it, and the transition it skipped is the illegal one.
	// Falling through here would return before its disposition and leave the
	// robot at the mark forever, which is the same wedge the completion fork
	// below was taught to avoid, one guard earlier in the same function.
	//
	// It is not covered by the three dispositions this guard protects, either:
	// Fail, CompleteCompound and ResumeCompound all write a transition OUT of
	// `reshuffling`, and the staged arm writes no transition at all.
	//
	// THE AUDIT MISSED THIS ONE AND THE SUITE FOUND IT. §R.104's consumer audit
	// enumerated readers of staged orders and of child-bearing orders and
	// caught the completion fork; this is the same class — a status guard
	// assuming every compound parent is `reshuffling` — twenty lines earlier,
	// and it took the two window-3 fixtures to surface it.
	if parent != nil && parent.Status != StatusReshuffling && !IsGateStaged(parent) {
		d.dbg("dispatch: compound %d is finished with, its parent is %s — nothing to dispose of",
			parentOrderID, parent.Status)
		return nil
	}

	// DISSOLVED, NOT FAILED. Checked before the cascade because a dissolve
	// cancels legs on purpose and would otherwise read as a leg going wrong —
	// one string apart, opposite outcomes for the demand.
	//
	// The parent goes back to the acquiring set and the scanner re-plans from
	// live lane state: a plain parent through the finder's buried outcome, a
	// coordinated one through its own replay. Either way the new plan contains
	// the blocker that made the old one stale, which is the whole point.
	//
	// Reshuffling → Pending (lifecycle.Restart) for BOTH kinds here, unlike the
	// success arm below that splits them. A dissolved dig is not a completed one:
	// a plain parent has NOT been retrieved, so Confirmed would be a lie.
	// ── ONE ARM FOR EVERY WAY A CHAPTER STOPS SHORT (GATE 1, §R.91) ──────
	//
	// There were two arms here and they had opposite outcomes: a DISSOLVED
	// chapter returned its parent to the acquiring set, and a chapter with a
	// failed or cancelled leg FAILED it. Gate 1 makes those the same fact — a
	// dig that could not get through, whatever stopped it — so they are one
	// arm, and the only thing that still differs is the words the demand is
	// re-queued with (chapterEndedInFailure picks them).
	//
	// The config carve-out below is the one exception and it is inside the arm
	// rather than beside it, so a reader cannot find the failure path without
	// also finding why it is the only one left.
	if digWasDissolved(children) || hasFailedOrCancelled {
		d.chapterStoppedShort(parentOrderID, parent, children, openChildren, hasFailedOrCancelled, allTerminal, heldLanes)
		return nil
	}

	// In-flight children remain. Wait for the next real completion or
	// failure event to call us back. CompleteCompound below would
	// otherwise transition the parent to Confirmed prematurely.
	if !allTerminal {
		return nil
	}

	// SEALEDNESS. Everything above asked "is anything running right now" and
	// "did anything go wrong"; from here down the question is "is this
	// reshuffle FINISHED", and that is the only one of the three that a
	// terminal child set cannot answer on its own.
	//
	// It answers it today because every compound writes all of its children in
	// one transaction, so no-pending-children means no-more-children. Under the
	// fold that stops being true — a reshuffle commits one move at a time, and
	// all-terminal becomes the ordinary state BETWEEN moves. Completing here
	// would finish a half-dug lane and release its dig lock with blockers still
	// standing in it.
	//
	// PLACED HERE AND NOT AT THE TOP OF THIS BLOCK, which is the part worth
	// reading twice. The two arms above are asking the other question and must
	// keep running for an open compound: a failed leg still fails the whole
	// reshuffle, and in-flight legs are still worth waiting for. A guard at the
	// top would be wrong in both directions at once.
	//
	// RETURNS BEFORE THE LANE HANDLING BELOW, deliberately. An open compound is
	// mid-dig and still needs its lane; releasing it between moves is the
	// re-burial window Hold A exists to close.
	//
	// Narrow on purpose: only a parent we actually READ and that actually says
	// open. A nil parent (load error) stays on the pre-existing path rather
	// than acquiring a new fail-closed arm here — that path already handles an
	// unreadable parent, badly but consistently, and widening it is a separate
	// decision from this one.
	//
	// No-op today: nothing opens a compound yet, so every parent reaching this
	// line is sealed. That is what makes it safe to land before the fold rather
	// than during it.
	if parent != nil && parent.OpenForChildren {
		d.dbg("dispatch: compound %d has no children running but is still OPEN — not finishing it "+
			"(the dig continues; its lane stays held)", parentOrderID)
		return nil
	}

	// A SERVICE DIG THAT UNCOVERED A BIN USED TO BE HELD HERE, and is not any
	// more. The reasoning was that its legs carry blockers out and nothing else,
	// so when the last one confirms the bin the excavation was raised to expose
	// is standing at an open mouth with only its claim over it — and completing
	// drops the lane, whereupon the next shuffle search finds the very slots
	// this dig emptied.
	//
	// The exposure is real and the hold was the wrong instrument for it: it made
	// a finished order into a permanent non-terminal row, holding a corridor on
	// behalf of a demand it could not ask about, and demands re-resolve while a
	// dig runs. So the corridor CHANGES HANDS instead — to the live demand in
	// the episode this dig was raised for, as that demand's own outbound hold —
	// and the dig terminates on the ordinary path like every other compound.
	//
	// IT HAPPENS HERE AS WELL AS AT THE LAST BLOCKER'S EXIT, and that is not a
	// second spelling: it is the same call, at the second of the two events that
	// can arrive first. The exit fires when a bin enters transit and this fires
	// when the last leg terminalizes, and which one wins depends on the leg. A
	// handoff on the losing path is a no-op — the dig row it moves is already
	// gone — so asking twice costs a read and asking once loses the corridor
	// whenever the other event got there first.
	//
	// BEFORE THE TERMINALIZATION BELOW, necessarily: TerminalizeOrder deletes
	// the parent's reservations in the same transaction as its status write, so
	// a handoff attempted after it finds nothing to hand over.
	//
	// THE UNLOCK IS FORKED ON WHAT THE HANDOFF ACTUALLY DID, and it has to be.
	// The handoff used to move the row to a DIFFERENT owner — the order coming
	// to collect the bin — so the parent's own owner-scoped unlock below could
	// not reach it. Gate 2's SELF-handoff leaves the row with the parent, and
	// UnlockByOwner has no mode predicate: it would delete the outbound hold the
	// handoff just created, one line after creating it, and the naked-target
	// window would be exactly as open as before with more code in front of it.
	//
	// So a lane that was handed over is dropped from the release set. It is also
	// dropped from the WAKE set, which is the same decision read the other way:
	// that corridor is not free, and telling the dwellers behind it that it is
	// would send them at a lane whose new holder excludes them.
	// ── THE CHAPTER'S CLOSE DOES NOT DECIDE THE LANE (§R.101a/§R.104) ─
	//
	// One lock lifecycle, one owner, ONE DECIDER. The demand owns the corridor
	// from resolve to collection, and the chapter closing is not the end of
	// that: it still has to collect the bin its excavation uncovered, and if it
	// is dwelling it still has a tail to be appended into this very corridor.
	//
	// So this path releases nothing itself. maybeReleaseDigOnLastBlockerOut is
	// the one predicate that knows when a lane is finished with — it walks the
	// holder and its legs and asks whether any of them still has business
	// inside — and it is called here, AFTER the disposition above, as the
	// second of the two events that can arrive first. The handoff is already
	// inside it; so is the wake.
	//
	// Releasing on chapter close instead is the re-burial window the lock
	// exists to shut: a dig used to hand its uncovered bin straight back to the
	// traffic it had just dug through.
	//
	// AFTER the append, necessarily. For a staged parent the disposition above
	// is the tail append, and asking whether the lane is finished with before
	// the robot has been sent into it answers about a plan that has not
	// happened yet.

	//
	// All children reached a terminal status with none failed -> compound
	// order is complete. Route on whether the parent has its OWN work to
	// resume after the reshuffle — Stage 4 keys this on the coordinated-plan
	// signal (IsCoordinated == parent carries a step plan), not OrderType:
	//   - coordinated parent (a complex order carries StepsJSON): a buried-bin
	//     reshuffle whose parent still owes its original pickup. ResumeCompound
	//     moves it Reshuffling → Pending, and its one acquire re-resolves that
	//     pickup against the now-accessible slot. Do NOT call CompleteOrder —
	//     the parent hasn't finished, it's resuming.
	//   - plain parent (simple-retrieve compounds, restock compounds for the
	//     dual-mode reshuffle — no step plan): CompleteCompound transitions
	//     Reshuffling → Confirmed and fires fireCompleted.
	//
	// That acquire is the engine's, on its after queue (engine/wiring.go, the
	// EventOrderResumed subscriber), not this goroutine's; lifecycle.go's
	// actionMap has no {Reshuffling, Queued} entry.
	//
	// Lane-lock handling (v7 Step 4.5), now a two-way split:
	//   - COORDINATED parent (a complex order's dig — always expose mode):
	//     TRANSFER the lock from the compound parent to the complex parent
	//     and register a listener that releases on EventBinEnteredTransit
	//     for the target bin, or on parent cancel/fail. Closes the
	//     post-compound / pre-pickup re-burial window.
	//   - non-complex parents (simple-retrieve, restore): unlock
	//     immediately — the bin leaves the lane inside the compound.
	//
	// It used to be a three-way split, and the third arm was decided by
	// planUsedExposeMode, which recovered the plan's mode by string-matching
	// each child's PayloadDesc against "reshuffle retrieve". A human-readable
	// description field was load-bearing for a lock decision. Target-node
	// mode is gone, so expose is the only shape a complex dig takes and the
	// question the sniff answered no longer has two answers.
	if parent != nil {
		if IsGateStaged(parent) {
			// ── THE SECOND RESUME DOOR (§R.104) ───────────────────────────
			//
			// THIS IS THE AUDIT'S CATCH, and it is worth reading as the near-miss
			// it was. A gate-staged parent IS coordinated, so without this arm it
			// took ResumeCompound — {staged → queued}, an ILLEGAL transition,
			// logged and dropped by design. The first staged robot ever to finish
			// its digs would have stood at its mark forever, under a wait whose
			// releaser had already fired. The ghost this whole campaign has been
			// exorcising, reborn through a new door on day one.
			//
			// The resume is the SPLICE-APPEND: the plan was never re-planned, only
			// PRECEDED, so there is nothing to re-resolve and no round trip to
			// take. The lane lock is already held — it was the chapter's first act
			// and it outlives the chapter — so this is the last step of
			// lock → dig → append, and the append happens where the robot stands.
			//
			// The cause is cleared FIRST: it describes a wait that is over, and the
			// append below can fail, in which case the release arm writes its own.
			d.setQueueReason(parent, "", "", QueueParams{})
			log.Printf("dispatch: order %d's own dig chapter is closed — releasing the robot standing at "+
				"its mark through the gate's release", parentOrderID)
			// THROUGH THE GATE'S RELEASE, NOT A BARE APPEND (§R.101, demo r2). The
			// tail this order holds was chosen before the dig, and the lane has
			// changed under it since; another order may have claimed a bin behind
			// its slot. releaseAfterOwnDig re-asks the step against the lane as it
			// stands, exactly as a release does, and only then appends.
			if err := d.releaseAfterOwnDig(parent); err == nil {
				// The resume may leave it at a later lane's wait: that lane's
				// event (F1).
				if fresh, gErr := d.db.GetOrder(parent.ID); gErr == nil && fresh != nil {
					d.evaluateLaneWaitAfterAppend(fresh)
				}
			} else if errors.Is(err, errOwnDigNotACandidate) {
				log.Printf("dispatch: order %d could not be released after its own dig: %v "+
					"(it stays at the mark; the evaluator re-asks)", parentOrderID, err)
				d.setQueueReason(parent, protocol.QueueWaitingForSlot, CauseGateAppendFailed,
					QueueParams{Lane: d.firstLaneName(heldLanes)})
			}
		} else if IsCoordinated(parent) {
			if err := d.lifecycle.ResumeCompound(parent); err != nil {
				log.Printf("dispatch: resume compound order %d: %v", parentOrderID, err)
			}
		} else {
			if err := d.lifecycle.CompleteCompound(parent); err != nil {
				log.Printf("dispatch: confirm compound order %d: %v", parentOrderID, err)
			}
			if err := d.db.CompleteOrder(parentOrderID); err != nil {
				log.Printf("dispatch: complete compound order %d: %v", parentOrderID, err)
			}
		}
	}

	// ── THE LOCK IS RELEASED HERE, AND A COORDINATED PARENT IS ORDINARY ──
	//
	// THIS BLOCK USED TO END WITH AN ALARM, and its text was: "LOUD, NOT
	// SILENT, if that ever stops being true. A coordinated parent arriving here
	// would previously have kept its lane; unlocking it instead is the safe
	// direction (a released lane is recoverable, a stuck one is not), but it is
	// a changed answer and it says so rather than passing quietly", printing
	// "Nothing should create a coordinated compound any more; find what did."
	//
	// §R.91 is what did. Both complex paths now re-parent their demand onto its
	// own excavation, so a coordinated compound is the ordinary case again and
	// an alarm on every one of them would be noise on the batch's headline
	// feature. The claim it guarded — "every compound creator's parent is now
	// Coordinated=false" — is simply no longer true, and it is quoted rather
	// than deleted because a reader finding the unlock below needs to know it
	// was once conditional.
	//
	// THE EXPOSE BRIDGE IS NOT BACK WITH IT, and that is the gap gate 2 closes
	// (§R.96 1d). The old bridge TRANSFERRED the dig's lane lock to the complex
	// parent and released it later, when the parent came back for the bin the
	// dig had exposed. Today the handoff above (handOffDugLane) only fires for a
	// parent that records a dig target, which a re-parented demand does not — so
	// a coordinated parent resumes with the corridor already open and its target
	// standing in it unprotected for one scanner pass. That window is REAL, it
	// is not new (it is the same window the two complex paths had while they
	// were not re-parenting at all), and closing it is the self-handoff at
	// resume rather than anything here.
	// ── AND NOW THE ONE DECIDER, after the disposition ────────────────
	//
	// maybeReleaseDigOnLastBlockerOut walks the holder and its legs and asks
	// whether any of them still has business inside the lane. It is called here
	// as the second of the two events that can arrive first (the other is a bin
	// entering transit), and it owns the handoff and the wake as well.
	//
	// AFTER the disposition, necessarily: for a staged parent the disposition
	// IS the tail append, and asking whether the lane is finished with before
	// the robot has been sent into it answers about a plan that has not
	// happened yet.
	for _, laneID := range heldLanes {
		d.maybeReleaseDigOnLastBlockerOut(laneID)
	}
	return nil
}

// parkLegOnFleetRefusal is a dig leg's disposition when the fleet will not take
// it: WAIT, with a cause, exactly as every other congestion in this system does.
//
// ── WHY THIS IS NOT A FAILURE ─────────────────────────────────────────────
//
// The leg used to be failed here, and a failed leg fails its parent through the
// sibling cascade (HandleChildOrderFailure) — and the parent is the DEMAND. So a
// fleet that was busy for a second terminated a line's request for material,
// which is the wait-not-fail rule broken on the path that can least afford it:
// `51a97a56` drew this exact distinction for the plain path ("a fleet that will
// not take an order right now is congestion") and the compound caller was the
// arm it did not reach.
//
// ── IT UNDOES THE CLAIM, BECAUSE NOTHING ELSE WILL ────────────────────────
//
// handoverToFleet CASes the leg to `dispatched` BEFORE it calls the fleet and
// deliberately does not roll that back, leaving the order "claimed for its
// caller to dispose of". This is that caller. A leg left at `dispatched` with no
// vendor order is worse than a failed one: nothing tracks it (loadActiveOrders
// selects on a non-empty vendor_order_id), no re-drive selects it, and the
// nothing ends a `dispatched` order on a timer — so the quiet ending is a child
// dispatched until a person finds it, which fails the parent no sooner and with
// no trace of why.
//
// `queued` under fleet_unavailable is the rollback: the fleet-refusal edge
// (dispatched → queued, C1.1.3) and the same door the plain path uses
// (DemoteAfterFleetRefusal). It is NOT `pending`: {dispatched → pending} is not
// in the transition table. The re-drive sees the queued, unsent leg through
// orders.AwaitingFleetSQL (pre-dispatch AND no vendor id), which is where the
// question belongs, since vendor_order_id is the authority on it.
//
// ── THE RELEASERS ARE THE ONES THAT ALREADY EXIST ─────────────────────────
//
// GetNextChildOrder selects it again on the next advance, and
// RedriveHeldCompoundLegs finds it on any lane-clearing event — both through
// AwaitingFleetSQL. Occupancy is already released by commitToFleet's non-CAS
// failure arm, so the leg holds nothing while it waits.
//
// What this does NOT give it is a floor: with no sibling in flight and a quiet
// lane, nothing re-asks. That is the same edge-triggered gap F-22 names for the
// gate evaluator, it is not this fix's to close, and it is strictly better than
// what it replaces — a wait with a readable cause instead of a dead demand.
func (d *Dispatcher) parkLegOnFleetRefusal(parentOrderID int64, leg *orders.Order, destNode *nodes.Node, cause error) {
	// A LOST CAS OWNS NOTHING. Another caller won this leg and is dispatching it;
	// rolling its status back or writing a cause on it would describe the loser's
	// failure on the winner's live row. Same rule, same reason, as the occupancy
	// release in commitToFleet.
	if IsConcurrentTransition(cause) {
		log.Printf("dispatch: compound %d child %d — fleet handover lost the CAS: %v (another caller "+
			"owns this leg; leaving it alone)", parentOrderID, leg.ID, cause)
		return
	}

	// A HOME CLEAR'S TRADE LEG REFUSED AFTER ITS PARTNER WAS SENT IS A DEATH
	// (clear_home.go, tradeSecondLegRefused): the partner's robot would stand
	// under its lifted bin for a lift nobody is coming to make. Every other leg,
	// and the first trade leg sent, takes the demote below.
	if d.tradeSecondLegRefused(parentOrderID, leg, cause) {
		return
	}

	log.Printf("dispatch: compound %d child %d — the fleet refused the create: %v (parking the leg; "+
		"the dig waits and the demand survives)", parentOrderID, leg.ID, cause)

	dest := ""
	if destNode != nil {
		dest = destNode.Name
	}
	// THROUGH THE ONE DOOR. This arm used to roll the status back and write the
	// cause and release nothing at all, which left the leg holding a hard claim
	// for a robot that never came — armor outliving its robot, on the arm that
	// runs during an excavation.
	//
	// The door's LANE clause is the one that matters here and it is why the
	// release could not simply be added: a leg's mouth rows belong to its PARENT
	// (laneOwnerFor), because one dig chapter holds one corridor for the whole
	// excavation. A blind release-my-lanes on a leg's refusal tears that corridor
	// out from under the dig — its other legs lose their admission and anybody may
	// walk into the lane being worked. The door asks laneOwnerFor and releases
	// nothing here.
	d.DemoteAfterFleetRefusal(leg, cause, protocol.QueueFleetUnavailable, CauseFleetRefusedCreate,
		QueueParams{Destination: dest})
}

// handleStaleDigLeg disposes of a dig leg refused on REACHABILITY, and the
// disposition turns on one question: is anyone coming for the bin in the way?
//
//   - SOMEONE IS. The obstruction carries a hard claim, so a robot is en route to
//     it and the lane frees itself. Hold the leg exactly as any other lane wait is
//     held; the lane-clearing redrive re-admits it when the bin leaves. Dissolving
//     here would thrash — re-planning a dig for a bin that is seconds from gone.
//   - NOBODY IS. Nothing in flight will move it, and this compound's plan does not
//     contain it, because the plan was written before it landed. The leg cannot
//     clear. DISSOLVE: abandon the dig, keep the demand, and let the scanner plan
//     the dig the lane now actually needs.
//
// Dissolve is never triggered BY a claim — only by the absence of anyone coming.
//
// UNREADABLE COUNTS AS "someone is coming". A dissolve throws away a plan and
// re-plans; doing that on a read that failed would turn a database hiccup into
// churn across every held leg at once. Holding costs one redrive.
func (d *Dispatcher) handleStaleDigLeg(parentOrderID int64, leg *orders.Order, sourceNode *nodes.Node, lane string) error {
	// ── THE SENTENCE NAMES THE REFUSAL, WHICH IS ON THE SOURCE SIDE ───────
	//
	// This arm is reached on a SOURCE-side reachability refusal: the leg's PICKUP
	// is behind something. It used to render as "Waiting for a slot at X", which
	// points an operator at the wrong end of the plan — and for a dwelling leg,
	// whose destination is legitimately nil until its release, `nodeName` turned
	// that nil into the literal string "(unbound)", so the board named a slot
	// that does not exist and never did (§R.98 stage D; the builder's FINDING 2).
	//
	// The lane named is the one admission refused on — the pickup's lane, the
	// corridor actually in the way (GateVerdict.Lane). It used to be the leg's
	// DESTINATION, which is not the lane being dug and, for a reshuffle's last
	// leg, is the station it delivers to (the B5 "Rearranging lane HLU_S1"). A
	// verdict with no lane contributes nothing and the sentence says "storage".
	claimed, err := d.obstructionIsSpokenFor(leg, sourceNode)
	if err != nil {
		log.Printf("dispatch: compound %d child %d is walled and its obstruction could not be read: %v "+
			"(holding the leg; a dissolve on an unreadable lane would re-plan on a hiccup)",
			parentOrderID, leg.ID, err)
		d.setQueueReason(leg, protocol.QueueStorageRearranging, CauseAdmissionError,
			QueueParams{Lane: lane})
		return nil
	}
	if claimed {
		d.dbg("dispatch: compound %d child %d is walled by a bin another order has claimed — holding "+
			"(the robot carrying it out is what clears this)", parentOrderID, leg.ID)
		d.setQueueReason(leg, protocol.QueueStorageRearranging, CauseLaneTargetBuried,
			QueueParams{Lane: lane})
		return nil
	}
	return d.dissolveCompound(parentOrderID, fmt.Sprintf(
		"child %d is walled by a bin no order is coming for", leg.ID))
}

// obstructionIsSpokenFor reports whether ANY bin standing in front of this leg's
// pickup is hard-claimed — whether a robot is on its way to at least one of them,
// which is enough for the lane to change on its own.
//
// IT IS NOT THE ADMISSION QUESTION and must not be folded into it. Admission
// answers "may this move happen now" and has already said no; this asks "is what
// said no going to go away", which is a disposition, not a verdict. It reads the
// same two primitives admission's reachability arm does (pickupSlotNow,
// findBuriedBlockers) so the set it judges is the set that refused.
//
// Hard claims only, and that is the same line the burial guard draws: claimed_by
// is written at ConfirmForDispatch immediately before the fleet call, so it means
// a robot is in motion. A soft reservation is a plan, and a plan does not move a
// bin — the dig outranks it and the holder recalculates.
//
// ── AND THE CLAIMANT HAS TO BE ALIVE (§R.98 stage C) ──────────────────────
//
// `claimed_by != nil` was the whole test, and it reads identically for a robot
// driving the bin out and for an order that stopped moving an hour ago. Measured
// on the stage-1 window: 63 refusals, 0 dissolves. The named wait's releaser was
// leg 2, and leg 2 was dead — `queue_releasers` declares this cause's releaser as
// "the bin in front is moved — by a dig, or by whoever claimed it carrying it
// out", and when the claimant is dead that releaser cannot exist. §R.93.2's bar
// violated in the tree's own words.
//
// NOT OWNER-SCOPED, and this is the trap worth naming. A dig's legs claim the
// bins in front of each other BY CONSTRUCTION, so "the claim belongs to my own
// compound" is the common and HEALTHY case — a live sibling carrying the blocker
// out genuinely is the releaser. Scoping by owner would dissolve every ordinary
// multi-leg dig. The discriminator is LIVENESS.
func (d *Dispatcher) obstructionIsSpokenFor(leg *orders.Order, sourceNode *nodes.Node) (bool, error) {
	if sourceNode == nil {
		return false, fmt.Errorf("stale-dig disposition: leg %d has no source node", leg.ID)
	}
	lane, err := d.db.LaneOf(sourceNode)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: resolve lane for node %d: %w", sourceNode.ID, err)
	}
	if lane == nil {
		// The refusal named reachability, so the pickup was in a lane a moment ago.
		// It is not now, which is a state nothing here can judge — hold.
		return false, fmt.Errorf("stale-dig disposition: node %s is no longer in a lane", sourceNode.Name)
	}
	target, _, err := d.pickupSlotNow(leg, lane)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: pickup slot for leg %d: %w", leg.ID, err)
	}
	blockers, err := findBuriedBlockers(d.db, target.ID)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: blockers in front of slot %d: %w", target.ID, err)
	}
	spoken, err := d.blockersSpokenFor(blockers)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: %w", err)
	}
	return spoken, nil
}

// blockersSpokenFor is the ONE spelling of "is somebody coming for these bins".
//
// It is §R.98 stage C's ruling (54c60fee), lifted out of obstructionIsSpokenFor
// when the acceptance arm's fact 3 turned out to need the identical question
// over a blocker set it had already read. Two callers, one semantics — the
// stale-dig disposition and the gate's dig summons — where there used to be one
// ruled predicate here and a bare `ClaimedBy == nil` one file over that read a
// dead holder as a releaser.
//
// HARD CLAIMS ONLY, and that is the same line the burial guard draws: claimed_by
// is written at ConfirmForDispatch immediately before the fleet call, so it means
// a robot is in motion. A soft reservation is a plan, and a plan does not move a
// bin.
//
// AND THE CLAIMANT HAS TO BE ALIVE, which is the whole of the ruling: a claim is
// "somebody coming" only while its holder is non-terminal and advancing inside
// the stall window. NOT OWNER-SCOPED, for the reason obstructionIsSpokenFor's own
// header names: a dig's legs claim the bins in front of each other by
// construction, so a live sibling carrying a blocker out is a releaser whatever
// arm is asking.
//
// A DEFINITE YES OUTRANKS AN UNREADABLE ROW. The scan runs to the end rather
// than returning on the first error, because one live claimant is enough for
// the lane to clear itself no matter how many of its neighbours were
// unreadable. Only when nothing live was found does the unreadable row decide,
// and then it decides HOLD — the caller's error arm says why, and it is the
// same reason an unreadable lane holds one level up: dissolving a plan, or
// digging a corridor, on a database hiccup is churn across every held leg at
// once.
func (d *Dispatcher) blockersSpokenFor(blockers []reshuffleBlocker) (bool, error) {
	var readErr error
	for _, b := range blockers {
		if b.bin.ClaimedBy == nil {
			continue
		}
		live, err := d.claimantIsMoving(*b.bin.ClaimedBy)
		if err != nil {
			readErr = fmt.Errorf("liveness of claimant %d on bin %d: %w",
				*b.bin.ClaimedBy, b.bin.ID, err)
			continue
		}
		if live {
			d.dbg("dig liveness: bin %d is claimed by order %d, which is moving — somebody IS coming",
				b.bin.ID, *b.bin.ClaimedBy)
			return true, nil
		}
		d.dbg("dig liveness: bin %d is claimed by order %d, which is not moving — that claim is not "+
			"a releaser", b.bin.ID, *b.bin.ClaimedBy)
	}
	if readErr != nil {
		return false, readErr
	}
	return false, nil
}

// claimantStallWindow is how long an order may hold a hard claim without moving
// before the claim stops counting as "a robot is on its way".
//
// IT IS UP AGAINST A MEASURED PLANT NUMBER AND THE READER SHOULD KNOW IT. R.30's
// fact-find at a plant measured mid-order JackUnload waits at p50 91s and max
// 959s, so a robot genuinely on the job can legitimately sit here longer than
// this window. That is the accepted cost, and it is bounded on purpose: the only
// thing this decides is WAIT versus RE-PLAN. Judging a live claimant stalled
// dissolves OUR dig and re-queues OUR demand — the claimant is untouched, and the
// re-plan may well find the blocker already gone, which is the oracle adapting
// (law 7). Judging a dead claimant live is the failure this exists to end, and it
// is unbounded.
//
// Three floor ticks. The floor is the thing that would notice, and one tick is
// too tight to distinguish "between passes" from "stopped".
const claimantStallWindow = 3 * 60 * time.Second

// claimantIsMoving reports whether the order holding a hard claim is still a
// releaser: non-terminal, and having advanced inside the stall window.
//
// A missing order is NOT moving. A claim whose owner no longer exists is a row
// nothing will ever clear, which is the strongest form of the thing this looks
// for rather than an unreadable state — so it takes the definite answer, not the
// error arm.
func (d *Dispatcher) claimantIsMoving(claimantID int64) (bool, error) {
	claimant, err := d.db.GetOrder(claimantID)
	if err != nil {
		return false, err
	}
	if claimant == nil {
		return false, nil
	}
	if protocol.IsTerminal(claimant.Status) {
		return false, nil
	}
	return clock.Now().UTC().Sub(claimant.UpdatedAt.UTC()) < claimantStallWindow, nil
}

// claimantStopped reports the population §R.115 ruled is A PERSON'S JOB: the
// order holding a hard claim has STOPPED WITHOUT TERMINATING. It returns how
// long that order has been standing still, because the alarm this feeds is
// judged on exactly that number.
//
// IT IS NOT claimantIsMoving INVERTED, AND LAW 3'S RIDER IS WHY. That predicate
// answers "is this claim a releaser", and it answers NO for three different
// worlds: an order that stalled, an order that reached a terminal status and has
// not been swept yet, and a claim whose order row cannot be read. Only the first
// is anybody's job. A TERMINAL claimant already has a machine releaser —
// ReleaseOrphanedClaims sweeps exactly `claimed_by IN (SELECT id FROM orders
// WHERE status IN (terminal))` on the background pass (reconciliation.go) — so
// naming an engineer for it would be calling a human out to watch a sweep run.
// Two questions; a shared spelling would be a shared spelling of the wrong one.
//
// THE SAME WINDOW, NOT A SECOND ONE (§R.115a). The orchestrator proposed a
// longer threshold here on the argument that a false positive costs an
// engineer's trip rather than our own re-plan; the owner declined on law 13 — a
// second threshold is earned by measurement, not by anticipation. So the
// accepted risk is stated rather than discovered: R.30 measured mid-order
// JackUnload waits at p50 91s and MAX 959s, and 959s is longer than this window,
// so this WILL occasionally name a healthy order. That is why the alarm carries
// the order id and the elapsed time — one row to check — and why "how often did
// it accuse an order that turned out to be fine" is a named watch item. ONE
// confirmed false alarm re-opens the split.
//
// NAMED BLIND SPOT: a claim whose order row is MISSING answers false here. Such
// a claim is unreleasable — the orphan sweep's subquery matches no row for it
// either — so it would be a person's job if it happened, and it is left out
// because nothing in this tree deletes orders and the branch could not be
// demonstrated. It renders under the ordinary congestion cause if it ever does.
func (d *Dispatcher) claimantStopped(claimantID int64) (bool, time.Duration, error) {
	claimant, err := d.db.GetOrder(claimantID)
	if err != nil {
		return false, 0, err
	}
	if claimant == nil || protocol.IsTerminal(claimant.Status) {
		return false, 0, nil
	}
	still := clock.Now().UTC().Sub(claimant.UpdatedAt.UTC())
	return still >= claimantStallWindow, still, nil
}

// beginDissolve claims the right to decide parentID's dissolve, or reports that
// another pass holds it. endDissolve gives it back. See dissolveCompound.
func (d *Dispatcher) beginDissolve(parentID int64) bool {
	d.dissolveMu.Lock()
	defer d.dissolveMu.Unlock()
	if d.dissolving[parentID] {
		return false
	}
	if d.dissolving == nil {
		d.dissolving = map[int64]bool{}
	}
	d.dissolving[parentID] = true
	return true
}

func (d *Dispatcher) endDissolve(parentID int64) {
	d.dissolveMu.Lock()
	defer d.dissolveMu.Unlock()
	delete(d.dissolving, parentID)
}

// splitLiftedLegs sorts a chapter's live legs into the ones a door may cancel and
// the ones whose bin has left its pickup (domain.Trip.Left), which no door
// cancels:
//
//   - CARRIED: a robot is holding the leg's claimed bin, and cancelling the only
//     order that owns it leaves the bin on the robot with nowhere to go
//     (lane-stress 2026-09-25, leg 212 and bin 59). Dispatched is never
//     preempted (v4 §2.6); the kept leg sets its bin down and its chapter closes
//     when it lands.
//   - SET DOWN: the leg's work is done, and Core confirms a dig leg in line
//     after its delivered write (engine handleOrderDelivered). Cancelling it in
//     that window stopped a finished job at the fleet and told the station the
//     leg was cancelled, with its bin already where the plan put it (owner,
//     2026-11-25: "a leg is finished when it puts its bin down";
//     TestDeliveredLeg_FourLegDigClosedAsLeg2SetsDown). The landing sets the bin
//     down and releases its claim before the delivered write, so the leg can
//     still read in_transit: the bins are asked, not the status.
//
// Every door that closes a dig's chapter by cancelling its legs asks here: the
// five whose cancel loop is cancelLiveLegs (EndClear, the dissolve, a leg
// failing, the chapter-end arm, the parent's cancel) and finishCutCascade, which
// only probes. trips is every live leg's answer.
// Statements: store.DB.OrderTrips's one, and none when no leg is live or every
// live leg's row answers. An error means the answer is unknown; what a door does
// then is its own rule (unreadableSplit).
func (d *Dispatcher) splitLiftedLegs(live []*orders.Order) (cancel, kept []*orders.Order, trips map[int64]domain.Trip, err error) {
	if len(live) == 0 {
		return nil, nil, nil, nil
	}
	trips, err = d.db.OrderTrips(live)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, leg := range live {
		if trips[leg.ID].Left() {
			kept = append(kept, leg)
		} else {
			cancel = append(cancel, leg)
		}
	}
	return cancel, kept, trips, nil
}

// unreadableSplit is a door's rule for live legs whose split cannot be read
// (cancelLiveLegs). The doors differ on purpose, and each passes its own.
type unreadableSplit int

const (
	// unreadableCancelsNone: a chapter closes and the demand goes on (the
	// dissolve, which then holds the dig; the failure door; the chapter end).
	// The next event asks again.
	unreadableCancelsNone unreadableSplit = iota
	// unreadableCancelsAll: the job is ending (the parent's cascade, a clear's
	// end), and holding the cancel on a read would leave legs running under an
	// ended parent. A lifted leg among them is then a cancelled carrier, which
	// the cancel-return watch returns to a declared source.
	unreadableCancelsAll
)

// cancelLiveLegs is the cancel loop of the five doors that close a dig's
// chapter by cancelling its live legs: EndClear, the dissolve, the failure door,
// the parent's cascade and the chapter end. It splits live (splitLiftedLegs),
// applies the door's rule when the split cannot be read, says once per kept leg
// why it is kept, and cancels the rest with CancelOrder's station, reason and
// cause. finishCutCascade asks the splitter alone: it only probes.
//
// cancelled is every leg it asked CancelOrder to end (a refused transition is
// CancelOrder's to log); err is the unreadable split, after the rule has run.
// Statements: the splitter's.
func (d *Dispatcher) cancelLiveLegs(parentOrderID int64, live []*orders.Order, stationID, reason string,
	cause CancelCause, unreadable unreadableSplit) (cancelled, kept []*orders.Order, err error) {
	cancelled, kept, trips, err := d.splitLiftedLegs(live)
	if err != nil {
		cancelled, kept = nil, nil
		what := "cancelling no leg"
		if unreadable == unreadableCancelsAll {
			cancelled, what = live, "cancelling every live leg"
		}
		log.Printf("dispatch: compound %d: %v — %s (%s)", parentOrderID, err, what, reason)
	}
	for _, leg := range kept {
		log.Printf("dispatch: compound %d keeps leg %d — its bin is %s, so the leg finishes its trip (%s)",
			parentOrderID, leg.ID, trips[leg.ID], reason)
	}
	for _, leg := range cancelled {
		d.lifecycle.CancelOrder(leg, stationID, reason, cause)
	}
	return cancelled, kept, err
}

// dissolveCompound abandons a dig without terminating the demand behind it.
//
// THIS IS THE EXIT THE COMPOUND LIFECYCLE DID NOT HAVE. A compound could finish
// (CompleteCompound / ResumeCompound) or fail (the sibling cascade), and a plan
// that has gone stale is neither: nothing went wrong, the lane simply changed
// under it. Failing was the only reachable exit, and failing kills the demand the
// dig exists to serve.
//
// IT ADDS NO STATUS, deliberately. The child set already carries the fact —
// cancelled legs marked reshuffleDissolveDetail — and the parent's own status is
// unchanged here. Everything a new "abandoned" status would encode is derivable
// from rows that exist.
//
// IT DOES NOT TRANSITION THE PARENT. The parent's way back into the acquiring
// set is {Reshuffling → Pending}, which fires fireResumed, and this function is
// reachable from inside the fulfillment scanner: tryFulfill →
// PlanBuriedReshuffle → CreateCompoundOrder → AdvanceCompoundOrder, all under a
// non-reentrant scanMu. The reason this gave was a self-deadlock: the parent's
// acquire ran in line, under that scanMu. The engine now runs it on its after
// queue (engine/wiring.go, the EventOrderResumed subscriber; engine/after.go),
// so that reason is gone; the constraint was not re-argued when this was
// corrected. The cancels land and their events fire SYNCHRONOUSLY, still under scanMu
// (eventbus.Bus.Emit calls every subscriber in line). Everything a cancel
// handler does inline therefore runs under the scanner's lock; the parent's
// routing is the handler's one hop off it — it spawns the advance, and the
// terminal arm, on that new goroutine, reads digWasDissolved and returns the
// parent. It is also why the cancel-return policy is not attempted from the
// handler (engine/cancel_return.go).
//
// THE LANE LOCK IS RELEASED, and this is required, not tidy. IsLocked is
// owner-blind: planBuriedReshuffle refuses to plan into a locked lane whoever
// holds it, including the very parent about to re-plan. Keeping the lock would
// park the re-plan on lane_locked with nothing left alive to release it — the
// wedge this whole disposition exists to remove, rebuilt one layer up.
//
// EXCEPT A LEG WHOSE BIN HAS LEFT ITS PICKUP (splitLiftedLegs). A leg whose
// claimed bin is at _TRANSIT has a robot holding that bin, and cancelling the leg
// leaves the bin on the robot with no order behind it (lane-stress 2026-09-25:
// leg 212 and bin 59, declined by the stranded sweep for its whole two-hour
// window). Dispatched is never preempted (v4 §2.6), so the dissolve keeps that
// leg: the dwell places it, the chapter stays open until it lands, and the lane
// stays held because the robot is still in it. A leg that has set its bin down is
// kept the same way: its work is done, and its confirm closes the chapter, given
// by Core right after the leg's delivered write (engine handleOrderDelivered), or
// by the reconciliation sweep 5 to 10 min later when Core stopped between the
// two. The lane and the parent are held until it ends
// (TestDeliveredLeg_FourLegDigClosedAsLeg2SetsDown, TestDeliveredLeg_Dissolve).
// When the kept leg ends, the chapter end (advanceCompoundChapterEnd →
// chapterStoppedShort) should return the parent and release the lane, as for any
// chapter that stopped short. It does when this dissolve cancelled a leg issued
// after the kept one, so the chapter's boundary (compoundGenerations) sits above
// it; a kept leg issued after every leg the dissolve ended stays in the open set
// when it ends, and the chapter end takes the completion fork instead (study
// round 5, cinder-oriole's section 2).
//
// ONE DISSOLVE IS ONE DECISION. The first cancel's event starts
// `go AdvanceCompoundOrder(parent)` in the engine, which can reach this function
// again while the first pass is still between its cancels. The second pass then
// read the same pending legs and decided the same dissolve (dig 211, twice in one
// second), stopped only by each child's CAS. A per-parent in-process guard makes
// the second pass return without deciding. It is a try, not a lock: a synchronous
// path back in from a cancel must not wait on itself. A pass that finds nothing
// left to cancel has been beaten to it and decides nothing either.
//
// Blockers already moved STAY WHERE THEY LANDED. There is no restore; deepest-
// first parking keeps the lane packed without one, and the re-plan simply sees
// fewer blockers than the first plan did.
func (d *Dispatcher) dissolveCompound(parentOrderID int64, why string) error {
	if !d.beginDissolve(parentOrderID) {
		d.dbg("dispatch: dig %d is already being dissolved by another pass — not deciding it twice", parentOrderID)
		return nil
	}
	defer d.endDissolve(parentOrderID)

	heldLanes := d.digLanesHeld(parentOrderID)
	children, err := d.db.ListChildOrders(parentOrderID)
	if err != nil {
		// Without the child list nothing can be cancelled, so a dissolve cannot be
		// completed — and a HALF-dissolved compound is worse than a held one. Leave
		// it; the next redrive tries again.
		log.Printf("dispatch: dissolve compound %d: list children: %v (leaving the dig held)", parentOrderID, err)
		return err
	}
	parent, err := d.db.GetOrder(parentOrderID)
	if err != nil || parent == nil {
		log.Printf("dispatch: dissolve compound %d: load parent: %v (leaving the dig held)", parentOrderID, err)
		return err
	}

	// A DIG BEING TORN DOWN IS NOT A DIG TO RE-PLAN. If the parent has left
	// `reshuffling` — an operator cancelled it, something failed it — then this
	// compound is ending, and dissolving would cancel its legs under a marker that
	// tells the terminal arm to resurrect the parent. The teardown paths cancel
	// children BEFORE the parent, so this window is real rather than theoretical.
	//
	// ── A STAGED PARENT HAS NOT LEFT EITHER: IT NEVER ENTERED (§R.104) ──
	//
	// The same reading as the guard in AdvanceCompoundOrder twenty lines into its
	// disposition fork: this reads "not `reshuffling`" as "moved on", which was
	// true while every compound parent passed through that status. A parent that
	// dug its own lane open from the mark never took the transition — `staged` is
	// the truth about it, and refusing the dissolve here leaves hasOpenDigChapter
	// true forever, which is the wedge: the evaluator will not append while a
	// chapter is open, and nothing can close a chapter the dissolver refuses to
	// touch.
	//
	// The dissolve is SAFE for this shape precisely because it never transitions
	// the parent — no Queue, no Cancel, no resurrection: the legs are cancelled
	// under the dissolve marker and the terminal arm's `!IsGateStaged(parent)`
	// fork (added with this same reading, above) parks the parent with a cause
	// instead of moving it.
	if parent.Status != StatusReshuffling && !IsGateStaged(parent) {
		d.dbg("dispatch: not dissolving compound %d — its parent is %s, so the dig is being torn down, "+
			"not re-planned", parentOrderID, parent.Status)
		return nil
	}

	// WHICH LEGS HAVE LIFTED THEIR BIN (splitLiftedLegs: carried or set down).
	// Unreadable is not "none", so the dig stays held and the next redrive asks
	// again, as it does when the child list cannot be read.
	var live []*orders.Order
	for _, child := range children {
		if !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	// UNCODED DELIBERATELY. The honest code for a dissolve is
	// TermReshuffleError, which ClassifyTermCode buckets as FAILED — and these
	// rows read as cancelled today, because the demand survives and re-plans.
	// Stamping it would move a dashboard number as a side effect of an
	// attribution change. That is its own decision, with its own before/after
	// count. Same at every teardown below.
	cancelled, kept, err := d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleDissolveDetail,
		CancelCause{}, unreadableCancelsNone)
	if err != nil {
		return err
	}
	if len(cancelled) == 0 {
		d.dbg("dispatch: not dissolving compound %d — no leg is left to cancel (%d kept, their bins lifted), "+
			"so another pass already has", parentOrderID, len(kept))
		return nil
	}

	log.Printf("dispatch: DISSOLVED dig %d — %s. Its remaining legs are cancelled and it re-plans against "+
		"the lane as it now stands; the demand survives.", parentOrderID, why)

	// A KEPT LEG KEEPS THE LANE AND THE PARENT: a carrier's robot is still in
	// the lane, and a set-down leg's confirm is what closes the chapter. The
	// chapter-end arm releases the lane when the kept leg ends (see the header).
	if len(kept) > 0 {
		return nil
	}

	// Before the parent can re-plan, and unconditionally: see above. The parent
	// stays `reshuffling` through a dissolve, so nothing has terminalized it and
	// the snapshot could equally be taken here — it is taken above the cancels for
	// uniformity with the other teardowns, where the ordering IS load-bearing.
	//
	// A STAGED PARENT SPLITS THE SAME WAY THE FORK DOES (§R.105 item 7): it is not
	// re-planning, so the order-wide release is not its path — the decider keeps
	// the lane for exactly as long as the parent still owes it something, and
	// hands off the rest. See the fork in AdvanceCompoundOrder for the reasoning;
	// both sites are the same rule at two doors.
	if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
		for _, laneID := range heldLanes {
			d.maybeReleaseDigOnLastBlockerOut(laneID)
		}
		return nil
	}
	d.unlockLaneForCompound(parentOrderID, heldLanes)
	return nil
}

// HandleChildOrderComplete is called when a child order completes.
func (d *Dispatcher) HandleChildOrderComplete(childOrder *orders.Order) {
	if childOrder.ParentOrderID == nil {
		return
	}
	d.AdvanceCompoundOrder(*childOrder.ParentOrderID)
}

// HandleChildOrderFailure closes the chapter a failed leg belonged to. It
// cancels the remaining live children but a leg whose bin has left its pickup,
// carried or set down (splitLiftedLegs, below), and leaves a home clear's legs
// to clearLegFailed; the parent's disposition is
// AdvanceCompoundOrder's. Uses lifecycle.CancelOrder so fleet orders are
// cancelled and bins unclaimed — same approach as cancelCompoundChildren.
//
// redrive reports that it cancelled nothing, so nothing else will re-drive the
// parent and the caller must, off this goroutine (see the tail below). Its one
// caller is the engine's failure subscriber, which spawns the advance on the
// engine's tracked group (docket B4).
//
// ── GATE 1: IT NO LONGER FAILS THE PARENT (§R.91) ─────────────────────────
//
// Its old last act was `lifecycle.Fail(parent, "reshuffle_failed", "child order
// N failed during reshuffle")`, and its old header said so: "Cancels ALL
// remaining non-terminal children (including in-flight ones) and fails the
// parent."
//
// A dig failing is congestion. The demand goes back to the acquiring set and
// re-plans against the lane as it now stands — the same ending a stale plan
// gets, because it leaves the demand in the same shape. Only the demand's own
// work failing fails the demand.
//
// AND THE DISPOSITION MOVED RATHER THAN CHANGING PLACES. This function cancels;
// AdvanceCompoundOrder's chapter-closed arm decides. The reason this gave for
// the split was a deadlock: the parent's way back, {Reshuffling → Pending},
// fires fireResumed, whose acquire ran in line, and dissolveCompound is
// reachable from inside the scanner under a non-reentrant scanMu (its own
// header). The engine now runs that acquire on its after queue
// (engine/wiring.go, the EventOrderResumed subscriber), so the split is no
// longer forced by it; it was not re-argued when this was corrected. The
// cancels land here, their events fire, and a later goroutine
// disposes of the parent. It is also why the cancels carry
// reshuffleLegFailedDetail rather than a per-sibling sentence: the engine's
// cancelled-child arm keys the re-drive on that marker, so a bespoke string
// would leave the disposition waiting for the 30-second reconciliation sweep.
//
// THE LANE IS NOT RELEASED HERE ANY MORE. It used to be, on every path,
// because this function terminalized the parent and the lane would otherwise
// outlive it. It does not terminalize anything now, and the parent still needs
// its corridor until the chapter is actually disposed of — releasing it while a
// cancelled-but-still-moving leg is inside is the re-burial window Hold A
// exists to close. The disposition arm releases it, and the reconciliation
// sweep is the backstop it always was.
func (d *Dispatcher) HandleChildOrderFailure(parentOrderID, childOrderID int64) (redrive bool) {
	log.Printf("dispatch: child order %d failed in compound %d — closing the chapter, the demand re-plans",
		childOrderID, parentOrderID)

	children, err := d.db.ListChildOrders(parentOrderID)
	if err != nil {
		log.Printf("dispatch: list children for failed compound %d: %v", parentOrderID, err)
		return false
	}

	parent, err := d.db.GetOrder(parentOrderID)
	if err != nil {
		log.Printf("dispatch: load parent for failed compound %d: %v", parentOrderID, err)
		return false
	}

	// A HOME CLEAR IS NOT A DIG: a lost empty's move is its re-run's, a lost
	// partial's move ends the job (clearLegFailed). The sibling cancel below
	// would take the partial's move down with a failed empty's move.
	if IsClearParent(parent) {
		d.clearLegFailed(parent, childOrderID)
		return false
	}

	// A SIBLING CARRYING ITS BIN IS NOT CANCELLED (splitLiftedLegs): it sets the
	// bin down and the chapter closes when it lands. The failed leg itself is not
	// among these even when it was the carrier: it is already terminal, and a
	// robot that faulted mid-carry cannot set anything down, so its bin takes the
	// stranded-transit path it always has. Unreadable cancels nothing, like the
	// reads above; the reconciliation sweep re-drives the chapter.
	//
	// NOR ONE THAT HAS SET ITS BIN DOWN, the splitter's other half: it is
	// finishing, and its confirm re-drives the chapter. The advance a delivery
	// fires can reach a leg the failure door ends (failLegThatCannotBeBuilt), and
	// the landing's re-drive does so before the delivered write, while the
	// sibling still reads in_transit; this door's own delivered filter missed
	// that half (TestDeliveredLeg_FailureDoor).
	var live []*orders.Order
	for _, child := range children {
		if child.ID != childOrderID && !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	cancelled, _, err := d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleLegFailedDetail,
		CancelCause{}, unreadableCancelsNone)
	if err != nil {
		return false
	}

	// NOTHING LEFT TO CANCEL MEANS NOTHING LEFT TO WAKE US. The cancels are what
	// re-drive the compound (engine wiring, on the chapter-end marker), so a
	// chapter whose last leg was the one that failed would otherwise sit until
	// the reconciliation sweep noticed. The caller re-drives it, off this
	// goroutine for the scanMu reason in this function's header. It used to be
	// a bare `go` here, which Engine.Stop could not wait for (docket B4,
	// TestEngineStop_WaitsForTheAdvanceAfterALastLegFails).
	return len(cancelled) == 0
}

// CancelOrderWithCascade is THE cancel door. Both entry points that cancel an
// order on somebody's instruction go through it: the Edge/wire cancel
// (HandleOrderCancel) and the web-UI cancel (engine.CancelOrder).
//
// ── WHY IT IS ONE DOOR AND NOT TWO CALLS ──────────────────────────────────
//
// The web-UI door (then engine.TerminateOrder) called lifecycle.CancelOrder and
// stopped. No cascade, no lane release, no wake. Cancelling a dig parent from
// the operations page therefore left its legs RUNNING — with live vendor
// orders, claimed bins, and a lane still held by a parent that no longer
// exists. The wire door had gotten
// the cascade (deliberately unconditional, see HandleOrderCancel); the UI door
// was never given it, and the two doors are indistinguishable from the operator's
// side.
//
// Three things have to happen in one order and it is not the obvious one, which
// is exactly why they belong in a function rather than in a convention:
//
//  1. SNAPSHOT THE LANES FIRST, while the parent still holds them. The rows ARE
//     the lock, and TerminalizeOrder deletes an order's reservations in the same
//     transaction as its status write — so a snapshot taken after step 2 is
//     EMPTY, and an empty snapshot is indistinguishable from "held nothing".
//     That is the whole defect: the wake loop ran over an empty set and every
//     dweller behind the lane waited out the 60-second floor.
//  2. CANCEL THE PARENT, before the children. The reverse order raced: the
//     redrive that a child's cancellation triggers admitted the next leg, hit a
//     reachability refusal, DISSOLVED the dig, and the terminal arm raced the
//     parent's own cancel to a `failed` finish — an operator asked for cancelled
//     and got failed. Cancelling the parent first makes the teardown atomic from
//     every observer's point of view.
//  3. CASCADE, then release the lanes from the snapshot taken in step 1.
//
// Steps 1 and 2 are in tension — the snapshot must precede the very write that
// makes step 2 atomic — and reading the lanes inside the cascade got that
// tension backwards.
func (d *Dispatcher) CancelOrderWithCascade(order *orders.Order, stationID, reason string, cause CancelCause) {
	heldLanes := d.digLanesHeld(order.ID)
	d.lifecycle.CancelOrder(order, stationID, reason, cause)
	d.cancelCompoundChildren(order, stationID, reason, cause, heldLanes)
}

// cancelCompoundChildren cancels the non-terminal children of a compound order
// whose parent has ended, in flight or not, with their fleet orders, keeping
// only a leg whose bin has left its pickup, carried or set down
// (splitLiftedLegs). Called when an operator cancels a compound parent directly.
//
// heldLanes IS TAKEN BY THE CALLER, and that is not a style choice. This used to
// read it here — `heldLanes := d.digLanesHeld(parent.ID)` as its first line —
// which is before the CHILDREN are cancelled but AFTER the parent already was,
// on the only path that calls it. The parent's cancel deletes its reservations
// in the same transaction as its status write, and the reservations are the
// lane lock, so the snapshot read an already-emptied set every time. The wake
// loop then iterated nothing and every dweller behind that lane waited out the
// 60-second floor.
//
// unlockLaneForCompound's own header predicted this failure in general terms
// ("two of the three dispositions above terminalize the parent BEFORE releasing
// its lane — so reading the rows here returns nothing on exactly the paths that
// matter") and the fix it describes is passing the snapshot in. This is the
// caller that had not been converted.
//
// THE CAUSE IS THE PARENT'S, unchanged. These legs end because somebody ended
// the parent, so the person who did that is the person who ended these — that
// is precisely the question a post-mortem asks of an orphaned leg. The prose
// still says which is which ("parent order cancelled: ...").
func (d *Dispatcher) cancelCompoundChildren(parent *orders.Order, stationID, reason string, cause CancelCause, heldLanes []int64) {
	children, err := d.db.ListChildOrders(parent.ID)
	if err != nil {
		log.Printf("dispatch: cancel compound children for order %d: %v", parent.ID, err)
		return
	}

	// A LEG CARRYING ITS BIN IS NOT CANCELLED, by the parent's cancel either
	// (splitLiftedLegs; owner, 2026-10-03: "the robot still continues storing the
	// blocker and that's it"). It finishes its store, the cascade ends the rest,
	// and nothing is minted to return its bin: the cancel-return watch serves a
	// cancelled carrier, and this one is not cancelled. NOR ONE THAT HAS SET ITS
	// BIN DOWN: its job is done, and it confirms; the fleet is not asked to stop
	// it. The changeover-start cancel of a digging order arrives here too
	// (HandleOrderCancel).
	//
	// UNREADABLE CANCELS EVERY LIVE LEG, unlike the dissolve, which holds. A
	// person asked for this cancel, and holding it on a read would leave the legs
	// running under an ended parent; a lifted leg among them is then a cancelled
	// carrier, which the cancel-return watch returns to a declared source.
	var live []*orders.Order
	for _, child := range children {
		if !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	// The unreadable split is logged by the loop, which then cancels every live leg.
	_, _, _ = d.cancelLiveLegs(parent.ID, live, stationID, fmt.Sprintf("parent order cancelled: %s", reason), cause,
		unreadableCancelsAll)

	d.unlockLaneForCompound(parent.ID, heldLanes)
}

// The expose-bridge lock transfer used to live here
// (extendLaneLockForExposeMode). It kept a dig's lane held past the compound's
// completion so the complex parent could still get in when ResumeCompound brought
// it back for the exposed bin, and it read the target bin out of a
// pending_lane_extensions row written at intake.
//
// THE FIRST OF THOSE THREE IS BACK AND THE OTHER TWO ARE NOT, which is the whole
// of what §R.91 changed here. The paragraph read: "All three of those things are
// gone together: the demand is no longer re-parented into its own dig, so
// nothing is resumed, so nothing needs the lane held, so the row has no reader."
//
// A demand IS re-parented again and it IS resumed. What did not come back is the
// mechanism: the bridge held the dig's lane past the compound's completion and
// looked the target up in a side table when the parent returned. The window is
// now closed at the moment it opens — the terminal arm converts the dig's own
// mouth row into the parent's OUTBOUND hold before releasing anything (gate 2,
// dig_lock_release.go's self-handoff), so the corridor never becomes free and
// there is nothing to park or look up.
//
// So unlockLaneForCompound is NOT called unconditionally any more either: the
// terminal arm releases only the lanes the handoff did not take. A reader
// wondering whether the post-compound re-burial window was considered — it was,
// twice, and this is the second answer.

// unlockLaneForCompound ends a compound's claim on every lane it holds, and
// re-evaluates each one it freed.
//
// ── A DIG LOCK DROPPING IS A LANE-CLEARING EVENT ──────────────────────────
//
// It is the one such event the gate's trigger set cannot produce for itself.
// Every other trigger fires from a BIN or an ORDER changing, and a dig's last
// leg emits all of them — the pickout, the placement, the child completions, the
// parent's own terminal — strictly BEFORE this runs, because this is what the
// completion arm does last. Each of those passes therefore ran while the lock
// was still held, refused every dweller with lane-dig-active, and left nothing
// to re-ask afterwards. A robot dwelling at the mark then waits for unrelated
// traffic to wake the gate, which on a quiet lane never comes.
//
// Not window 3's bug, and older than it: any gate-staged order refused behind
// ANY dig has had this gap since the evaluator landed. Window 3 makes it
// load-bearing, because a heal dig's whole purpose is to release the dweller
// that asked for it.
//
// ── IT ASKS THE LOCK, NOT THE CHILDREN ────────────────────────────────────
//
// This used to resolve the lane by walking the children and taking the first
// one's source node, with a release-by-owner fallback underneath for when that
// walk failed. The walk was archaeology — re-deriving at teardown a fact the
// reservation row already IS — and it was wrong three ways at once:
//
//   - IT STOPPED AT THE FIRST LANE. `return` inside the loop, so a parent
//     holding dig locks on more than one lane released one and leaked the rest.
//     That is not hypothetical: F-19 measured order 1 holding three at once.
//   - AFTER A RE-PLAN IT NAMED THE WRONG LANE. ListChildOrders returns every
//     generation ordered by sequence, so the first child can belong to a
//     superseded one and point at a lane this dig no longer holds — releasing
//     nothing and evaluating a lane that did not change.
//   - THE FALLBACK WOKE NOBODY. UnlockByOwner released the lock and returned;
//     every dweller behind it lost its only releaser. The path that exists
//     precisely for when things have gone wrong was the path with no wake-up.
//
// ── WHY THE LANES ARE PASSED IN RATHER THAN READ HERE ─────────────────────
//
// Because by the time this runs they can already be gone, and an empty answer
// is indistinguishable from "held nothing". TerminalizeOrder deletes an order's
// reservations in the same transaction as its status write
// (TestMouth_TerminalizeOrderDeletesRow), and two of the three dispositions
// above terminalize the parent BEFORE releasing its lane — so reading the rows
// here returns nothing on exactly the paths that matter, and every dweller stays
// parked. Found by TestWindow3_UnclaimedMouthBinIsDugOutWithNobodyAsking, which
// is the test that exists for this failure.
//
// The disposition could have been reordered instead, and deliberately was not:
// evaluating a lane can create a dig and dispatch its first leg synchronously,
// and running that re-entrant machinery while the parent is still mid-teardown
// trades a liveness bug for a concurrency one. The snapshot is taken first, the
// parent reaches its final state, and the wake-up happens last.
//
// held may be empty — a compound that never took a lane, or a second call after
// the first already released everything. Both are no-ops.
//
// Safe to evaluate from here: the evaluator's per-lane mutex is not held on any
// path that reaches this function, and the pass is idempotent and
// level-triggered, so a lane with nobody dwelling pays one query. It cannot
// recur — the pass it drives can only propose another dig if bins still wall the
// lane, and if any do the newly created dig takes the lock again and the next
// pass stops at IsLocked.
func (d *Dispatcher) unlockLaneForCompound(parentOrderID int64, held []int64) {
	if d.laneLock == nil {
		return
	}
	// ── IT RELEASES PER LANE, AND IT USED TO RELEASE PER OWNER ────────────
	//
	// The old body was `d.laneLock.UnlockByOwner(parentOrderID)`, under: "Release
	// whatever is still there. The snapshot is what gets evaluated: it was taken
	// while the rows existed and is therefore the complete set, and the release
	// can only ever return a subset of it."
	//
	// That was true while every lane a parent held was a lane it was giving up.
	// Gate 2's self-handoff makes it false: the handoff leaves an OUTBOUND row on
	// the parent's own id, and UnlockByOwner has no mode predicate and no lane
	// predicate, so it deleted the hold one line after the handoff created it.
	// The caller's fork — release only what was NOT handed over — cannot survive
	// a release that ignores the list it is given.
	//
	// So `held` is now the set to release rather than only the set to wake, and
	// ReleaseLane is owner-AND-lane scoped. The completeness argument the old text
	// makes is unaffected: the snapshot comes from LanesHeldByOwner, so it already
	// names every lane the parent held.
	for _, laneID := range held {
		d.laneLock.Unlock(laneID, parentOrderID)
	}
	for _, laneID := range held {
		d.EvaluateLaneReleases(laneID)
		// THE GROUP, NOT JUST THE LANE. A dweller waiting under
		// `dig-holds-parking` names this lane from inside a different one, and the
		// terminal event that would otherwise reach it through the engine's
		// fan-out has already fired — TerminalizeOrder writes the status before
		// this runs, so that firing saw the lock still held and refused. Without
		// this the wake is the 60-second floor.
		d.EvaluateDwellersSharingGroupWith(laneID)
	}
}

// digLanesHeld snapshots the lanes a compound parent holds, for the teardown that
// is about to release them. CALL IT BEFORE THE DISPOSITION — see
// unlockLaneForCompound for why reading it afterwards answers nothing.
func (d *Dispatcher) digLanesHeld(parentOrderID int64) []int64 {
	if d.laneLock == nil {
		return nil
	}
	return d.laneLock.LanesHeldBy(parentOrderID)
}

// chapterStoppedShort disposes of a dig chapter that did not get through --
// dissolved, or a leg failed or was cancelled. One arm for every way a chapter
// stops short, and every one of them is terminal for this compound, which is
// why the caller returns unconditionally after it.
//
// openChildren and allTerminal are passed rather than recomputed: the caller
// splits the generation exactly once and four readers share it, which is what
// stops a re-planned dig reading as a failed one.
func (d *Dispatcher) chapterStoppedShort(
	parentOrderID int64,
	parent *orders.Order,
	children, openChildren []*orders.Order,
	hasFailedOrCancelled, allTerminal bool,
	heldLanes []int64,
) {
	// A CONFIG FAULT STILL FAILS THE DEMAND (§R.45): there is no next chapter
	// to open, because nothing a re-plan can do invents a node somebody did not
	// configure. The message is already an instruction — "config failure:
	// source node X does not exist" — and it travels up so the demand's own
	// detail says what to go and add. The failure itself is below the wait.
	//
	// IT READS THE CHAPTER THAT CLOSED, NOT THE OPEN SET. A sibling cancelled
	// behind the broken leg under a chapter-end marker closes that leg in the
	// split, and reading the open set re-planned a dig no re-plan can build
	// (TestCompoundGenerations_ALaterMarkerHidesAConfigFailedLeg).
	broken := configFailedLeg(closingChapter(children, openChildren))

	// CLOSE THE REST OF THE CHAPTER. A dissolve has already cancelled its
	// legs and this loop finds nothing. A FAILED leg does not reach it either:
	// endsItsChapter makes it a chapter boundary, so it is not in openChildren,
	// hasFailedOrCancelled stays false, and its siblings were
	// HandleChildOrderFailure's to close. What reaches it is a leg cancelled
	// WITHOUT the chapter-end marker (an operator or the fleet ending one leg),
	// and its live siblings are what this cancels. The marker is what re-drives
	// us when they land (IsChapterEndCancel). A leg failed on configuration
	// ends no chapter, so it is in openChildren, and it does not reach the loop
	// either: it never did, and the wait below is all its siblings get here.
	//
	// EXCEPT A LEG WHOSE BIN HAS LEFT ITS PICKUP (splitLiftedLegs): carried, it
	// sets the bin down; set down, it confirms; and the !allTerminal wait below
	// holds the chapter open until it ends. Unreadable cancels nothing; the same
	// wait returns, and the next terminal event asks again.
	//
	// THE PARTNER IS NOT TOUCHED, and that is a consequence rather than a
	// clause. A two-robot swap leg unwinds its sibling when it goes
	// TERMINAL; the demand no longer does, so nothing reaches across. The
	// old arm failed the parent and the unwind went with it — one dig leg
	// breaking down took the other robot's order out too.
	if parent != nil && hasFailedOrCancelled && broken == nil {
		log.Printf("dispatch: compound order %d lost a leg — closing the rest of the chapter; "+
			"the demand re-plans (gate 1: a dig failure is congestion)", parentOrderID)
		var live []*orders.Order
		for _, c := range openChildren {
			if !protocol.IsTerminal(c.Status) {
				live = append(live, c)
			}
		}
		// The unreadable split is logged by the loop, which then cancels no leg.
		_, _, _ = d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleLegFailedDetail,
			CancelCause{}, unreadableCancelsNone)
	}

	// WAIT FOR THE LEGS THAT ARE STILL MOVING. A dissolve cancels every
	// non-terminal leg, so all-terminal is the ordinary case here — but a
	// cancel can be refused (an illegal transition from some state), and
	// returning the parent while a robot is still executing an old leg would
	// have it re-plan a lane a stale leg is still changing. The next
	// terminal event brings us back. Nothing is unlocked on this path: a
	// corridor with a cancelled-but-still-moving leg inside it is not free.
	if !allTerminal {
		d.dbg("dispatch: compound %d has stopped short but still has a leg in flight — "+
			"waiting for it to land", parentOrderID)
		return
	}
	// THE CONFIG FAULT FAILS THE DEMAND HERE, BELOW THE WAIT: failing the
	// demand releases its lane, and a leg still carrying its bin is inside it
	// (TestCompound_UnknownNodeOnTheLastLeg_FailsTheOrderWithTheLegsSentence).
	if broken != nil {
		log.Printf("dispatch: compound order %d has a leg that cannot be built (%s) — failing "+
			"the demand; this is a person's to fix, not congestion", parentOrderID, broken.ErrorDetail)
		if parent != nil {
			if err := d.lifecycle.Fail(parent, parent.Requester(), "reshuffle_error", broken.ErrorDetail); err != nil {
				log.Printf("dispatch: fail compound order %d: %v", parentOrderID, err)
			}
		}
		d.unlockLaneForCompound(parentOrderID, heldLanes)
		return
	}
	// SEALEDNESS IS NOT CONSULTED, and that is a statement rather than an
	// omission: OpenForChildren asks "are more legs coming", and for a
	// dissolved dig the answer is no by construction — the dissolve cancelled
	// the set and no writer adds to it. (Nothing opens a compound today; when
	// the fold makes that real, a dissolve must also seal the parent, or the
	// re-plan inherits an open marker and this arm stops being reachable.)
	if parent != nil {
		// THE WORDS COME FROM HOW THE CHAPTER ENDED, not from which arm
		// reached this line. Under gate 1 a failed leg lands here too, and
		// telling a demand its "plan went stale" when a robot broke down
		// would put the wrong sentence in front of the operator reading the
		// board. One path, one disposition, two vocabularies.
		demandDetail := reshuffleDissolveDetail
		if chapterEndedInFailure(children) {
			demandDetail = legFailedDemandDetail(children)
		}
		// ── A STAGED PARENT HAS NO DISPOSITION TO TAKE (§R.104/§R.104a) ──
		//
		// The arms above write transitions OUT of `reshuffling`, and the
		// old code below offered this parent two: a requeue and a Cancel.
		// BOTH ARE ILLEGAL HERE, and for different reasons.
		//
		// The requeue is refused by the state machine: `{staged → pending}`
		// (once `{staged → queued}`) is not among staged's successors (protocol/types.go), so the old
		// arm's every run on this shape logged "could not return its
		// parent to the acquiring set" and stranded the demand at the
		// mark. Cancel is worse than illegal — it is wrong: the demand's
		// own work did not fail, its dig did (§R.91), and the robot is
		// standing at the mark with a plan that is still the plan (the
		// splice-append resume, §R.104a).
		//
		// SO THE DISPOSITION IS NO TRANSITION, AND THE PARENT PARKS WITH
		// A CAUSE. Its successors are all transitions, so `staged` is the
		// truth about it; it keeps the status it never left and waits for
		// the machinery that re-asks the lane. That machinery is live on
		// both halves: the evaluator re-asks on every lane event and the
		// 60s lane floor (PopGateStaged's floor), and the all-terminal
		// half is additionally covered by the widened chapter watchdog.
		//
		// TERMINAL STAGED PARENTS EXCLUDED, and that exclusion is
		// load-bearing: IsGateStaged does not test status, so an
		// operator-cancelled staged dweller reaches this fork through
		// advanceCompoundChapterEnd's finished-with guard (its
		// `!IsGateStaged(parent)`), and parking it would immortalize a wait
		// whose row a human already ended. Those fall through to the
		// existing arms, whose guards (the state machine) already refuse
		// them harmlessly.
		if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
			// Lane only, deliberately: the sentence's dig clause reads
			// "dig N is WORKING this lane", which is what this cause
			// exists to say is no longer true. The cause column carries
			// the exact fact; the sentence stays at the lane.
			d.setQueueReason(parent, protocol.QueueStorageRearranging, CauseStagedDigFailed,
				QueueParams{Lane: d.firstLaneName(heldLanes)})
			log.Printf("dispatch: compound %d lost a dig leg while staged at its mark — "+
				"no transition (staged has no path to queued; the demand is not what failed, "+
				"§R.91); the lane is re-asked on the next pass and the resume stays the "+
				"splice-append", parentOrderID)
		} else if err := d.lifecycle.Restart(parent, demandDetail); err != nil {
			log.Printf("dispatch: dissolved compound %d could not return its parent to "+
				"pending: %v (the demand is stranded in reshuffling; the reconciliation "+
				"sweep is the backstop)", parentOrderID, err)
		}
	}
	// Idempotent — the dissolve released it already. Repeated because this
	// arm is also reachable when a leg that was already in flight terminates
	// after the dissolve, and a lane held past a re-plan is a wedge.
	//
	// ── EXCEPT A STAGED PARENT, WHICH KEEPS ITS LANE WHEN IT STILL OWES IT
	// ONE (§R.105 item 7) ──
	//
	// The order-wide release below is the re-plan path's, and it is
	// owner-blind: the planner whose next question is "may I take this
	// lane" must not find it locked by a demand that just re-queued. A
	// staged parent is not re-queueing — the robot is at the mark and the
	// resume is the splice-append — so dropping its corridor here would
	// readmit traffic into the lane mid-story, the exact window §R.104a's
	// ordering (lock → dig → append) exists to close.
	//
	// The per-lane decider is already the right answer and needs no new
	// predicate: holderStillOwesTheLane keeps the lane for a store whose
	// destination sits in it ("still owes this lane a drop"), and
	// legStillNeedsLane keeps it for a retrieve whose bin has not left.
	// When the parent no longer owes the lane anything, the decider
	// releases and wakes it — same call, same fork as the success path
	// a hundred lines below ("AFTER the disposition, necessarily").
	if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
		for _, laneID := range heldLanes {
			d.maybeReleaseDigOnLastBlockerOut(laneID)
		}
		return
	}
	d.unlockLaneForCompound(parentOrderID, heldLanes)
}
