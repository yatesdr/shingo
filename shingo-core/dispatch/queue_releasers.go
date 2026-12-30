package dispatch

// The releaser inventory: for every wait Core can record, what ends it. Every
// machine-owned wait has an event releaser, a periodic floor that re-asks it,
// and a record when the floor is what freed it, and the table is data so that
// is checked rather than claimed: causeReleasers is total over the QueueCause
// constants (TestEveryQueueCauseHasAReleaser), each population has an event set
// and a floor (TestEveryWaitPopulationHasBothPaths), and the events are
// subscribed to the population's re-driver (engine's
// TestDeclaredReleaserEventsAreSubscribed). `what` is what the floor's record
// prints, what should have ended the wait, so floor releases grouped by cause
// rank the missing emitters. A row that cannot name an event has a `finding`.

// WaitPopulation names a set of orders that wait together because one mechanism
// re-drives all of them. It is the unit the wiring and the floors are built on —
// causes are what a wait MEANS, populations are how it ends.
type WaitPopulation string

const (
	// PopAcquiring is the waiting orders (`queued`): pre-dispatch, no robot
	// committed. The fulfillment scanner is both its event consumer and its
	// floor.
	PopAcquiring WaitPopulation = "acquiring"
	// PopGateStaged is an order waiting at a lane wait (waitingAtLane): a robot
	// committed to it, holding an unsealed waybill only Core can append to. A
	// dig leg joins when it lifts its blocker. The lane-gate evaluator releases
	// it.
	PopGateStaged WaitPopulation = "gate-staged"
	// PopCompoundLeg is a dig leg Core has not yet handed to the fleet
	// (orders.AwaitingFleetSQL). It writes no status while it waits, so the lane
	// re-drive is the only thing that can find it.
	PopCompoundLeg WaitPopulation = "compound-leg"
	// PopCompoundParent is a compound parent sitting in `reshuffling` while its
	// children run. The ordinary case carries no cause: legs are running and
	// nothing is wrong. A chapter that has stopped with a leg open carries
	// CauseChapterLegInFlight while a vehicle is committed; with none committed it
	// is not a wait, and the chapter floor dissolves it (SweepStalledChapters).
	PopCompoundParent WaitPopulation = "compound-parent"
	// PopStationWait is an order `staged` at a wait the STATION owns — the swap
	// choreography's own gates, WaitKindStation. It is unfloored on purpose: its
	// precondition is a fact only the station can observe (the line has cleared,
	// the tooling is done, the operator is ready), so a periodic pass that freed
	// one would drive a robot into a cell somebody is still working in. Its
	// backstop should be telling a person a station wait has stood a long time.
	// Core's engineer release refuses it: the station's press or a cancel ends it.
	PopStationWait WaitPopulation = "station-wait"
	// PopVacateHeld is an order parked at a wait Core releases on the vacate
	// fact (coreOwnsWait): a station wait whose release Core took and holds on a
	// stamp until a named bin leaves a named node, or a stored vacate wait on a
	// plan Core authors (a robot is committed), or a home clear's partial move
	// Core holds before dispatch on the same fact (clear_home.go, clearDropHeld:
	// no robot is sent until the home's carrier is lifted). Core observes the
	// fact (the lift), so it re-drives it and floors it (vacate_hold.go).
	PopVacateHeld WaitPopulation = "vacate-held"
	// PopTurnHeld is an order parked at a wait the table turn releases
	// (table_turn_hold.go): a turn wait Core inserted in front of a lift or a
	// set-down, or a station wait whose release Core took before the robot's
	// jack table was turned. Core observes the fact (the table angle on the
	// robot poll), so it re-drives it and floors it.
	PopTurnHeld WaitPopulation = "turn-held"
	// PopReleaseUnsettled is an order parked at a station wait whose release
	// Core took and sent, where the fleet did not answer whether it took the
	// segment: the wait carries the settle mark (settle_hold.go). Core reads
	// the fleet, so it re-drives it and floors it, for five minutes from the
	// press; then the wait is handed back to the station (PopStationWait).
	PopReleaseUnsettled WaitPopulation = "release-unsettled"
	// PopRedirectHeld is an order whose robot Core is sending home from a
	// station wait (redirect_home.go): the wait carries the redirect mark and Core
	// holds the send of the new rest as it holds a station's release, for
	// five minutes from the act; then the order is cancelled and the recovery
	// takes its bins.
	PopRedirectHeld WaitPopulation = "redirect-held"
	// PopNone is the honest answer for a declared cause nothing produces. It is
	// not a population; it is the absence of one, named so the totality test can
	// tell "no orders wait under this" from "nobody wrote the row".
	PopNone WaitPopulation = "none"
)

// WaitOwner is who may advance the waits in a population, which decides
// whether the population may have a floor at all.
type WaitOwner string

const (
	// OwnerCore — the precondition is a fact Core observes, so Core may re-drive
	// it and must have a floor for it.
	OwnerCore WaitOwner = "core"
	// OwnerStation — the precondition is a fact only the station observes. Core
	// must NOT auto-release these; the correct backstop is telling a human, not
	// moving a robot.
	OwnerStation WaitOwner = "station"
)

// populationReleaser is the mechanism half: which events re-ask the question for
// this population, which periodic pass backstops them, and the function both go
// through. The event names are STRINGS because this package cannot import
// engine (engine imports dispatch); engine's subscription test resolves them.
type populationReleaser struct {
	population WaitPopulation
	// owner decides whether this population may be re-driven at all. OwnerCore
	// means Core observes the precondition and therefore owes it a floor;
	// OwnerStation means Core must not, and `floor` states the refusal instead of
	// naming a pass.
	owner WaitOwner
	// redriver is the function an event handler and the floor BOTH call. One
	// name here is the claim that the floor is a trigger for existing
	// level-triggered machinery rather than a second decision-maker.
	redriver string
	events   []string
	floor    string
	// noFloorBecause is required when owner is OwnerStation and forbidden
	// otherwise: an unfloored population says why the absence is a decision, and
	// a floored one has nothing to excuse.
	noFloorBecause string
}

// waitPopulations is the mechanism table: every population has an event set
// and a floor. PIN: TestEveryWaitPopulationHasBothPaths
var waitPopulations = []populationReleaser{
	{
		population: PopAcquiring,
		owner:      OwnerCore,
		redriver:   "fulfillment.Scanner.Trigger",
		// EventBinEnteredTransit: a lift frees the slot a queued order waits on.
		events: []string{
			"EventBinUpdated", "EventOrderCompleted", "EventOrderCancelled",
			"EventOrderFailed", "EventOrderSkipped", "EventBlockCompleted",
			"EventBinEnteredTransit",
		},
		floor: "fulfillment.Scanner.StartPeriodicSweep (60s)",
	},
	{
		population: PopGateStaged,
		owner:      OwnerCore,
		// The GROUP pass: a waiter is keyed by its group, not its lane.
		redriver: "Dispatcher.EvaluateGroupReleases",
		events: []string{
			"EventBlockCompleted", "EventBinEnteredTransit", "EventBinUpdated",
			"EventOrderCompleted", "EventOrderCancelled", "EventOrderFailed",
			"EventOrderSkipped",
		},
		floor: "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		population: PopCompoundLeg,
		owner:      OwnerCore,
		redriver:   "Dispatcher.RedriveHeldCompoundLegs",
		events: []string{
			"EventBlockCompleted", "EventBinEnteredTransit", "EventBinUpdated",
			"EventOrderCompleted", "EventOrderCancelled", "EventOrderFailed",
			"EventOrderSkipped",
		},
		floor: "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		// AdvanceStuckReshuffleParents floors the half where every child is
		// terminal; SweepStalledChapters floors the half with a leg still open, and
		// unlike every other floor here it may act on what it finds (it dissolves).
		population: PopCompoundParent,
		owner:      OwnerCore,
		redriver:   "Dispatcher.AdvanceCompoundOrder",
		events: []string{
			"EventOrderCompleted", "EventOrderCancelled", "EventOrderFailed",
			"EventOrderSkipped",
		},
		floor: "ReconciliationService.AdvanceStuckReshuffleParents (all children terminal, reconcile " +
			"interval) + Dispatcher.SweepStalledChapters (a leg still open, 60s)",
	},
	{
		// The lift is the event (Core's one emitter of EventBinEnteredTransit,
		// engine/wiring_block_completed.go), narrowed to the holds that name the
		// bin and to the lifting order itself when it holds after its lift (a
		// home clear's trade leg); the order-terminal events re-ask every hold,
		// because a lifter's
		// moot end releases one and its cancel or failure is written on the row.
		// The floor re-reads the lift itself (bins.last_lift_at), which an event
		// missed during a Core restart cannot take away.
		population: PopVacateHeld,
		owner:      OwnerCore,
		redriver:   "Dispatcher.RedriveVacateOnLift",
		events: []string{
			"EventBinEnteredTransit", "EventOrderCompleted", "EventOrderCancelled",
			"EventOrderFailed", "EventOrderSkipped",
		},
		floor: "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		// The robot's arrival at the wait is the first event: the staged hook
		// sends the turn (wiring_vendor_status.go, on StatusStaged). A robot
		// status change re-asks the held set, behind the poll's unchanged-hash
		// short-circuit and only while a turn is pending
		// (engine_background.go, after EventRobotsUpdated's hash test). The
		// floor re-reads the population from the plans, which a restart cannot
		// take away. An order's end needs no event: the population drops it.
		population: PopTurnHeld,
		owner:      OwnerCore,
		redriver:   "Dispatcher.RedriveTableTurns",
		events:     []string{"StatusStaged", "EventRobotsUpdated"},
		floor:      "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		// The robot reporting parked is the event: the staged hook asks the
		// held order before the station is told where the robot is
		// (wiring_vendor_status.go). A robot standing at the wait reports
		// nothing new, so the floor carries the asks again: it re-reads the
		// population from the plans, which a restart cannot take away, and
		// sends the segment again no sooner than settleResendAfter after the
		// call that failed. An order's end needs no event: the population drops
		// it.
		population: PopReleaseUnsettled,
		owner:      OwnerCore,
		redriver:   "Dispatcher.RedriveUnsettledReleases",
		events:     []string{"StatusStaged"},
		floor:      "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		// The same machinery for a redirect's send: the staged hook asks it,
		// the floor re-reads the population from the plans, and a resend waits
		// settleResendAfter. A redirect not yet written (the fleet had not said
		// whether it held the old rest) is the act again.
		population: PopRedirectHeld,
		owner:      OwnerCore,
		redriver:   "Dispatcher.RedriveRedirects",
		events:     []string{"StatusStaged"},
		floor:      "Dispatcher.SweepLaneWaiters (60s)",
	},
	{
		// The station's own population: an order `staged` at a WaitKindStation wait
		// is in no machine-owned set (IsGateStaged is false, it is no pending leg and
		// not acquiring), so it is named here to be classified, and it is not floored:
		// "nobody has pressed Release" is not a condition Core may resolve by pressing
		// it. PIN: TestEveryNonTerminalStatusIsClassifiedOnce
		population: PopStationWait,
		owner:      OwnerStation,
		redriver:   "Dispatcher.HandleOrderRelease (station-initiated)",
		events:     []string{"protocol.TypeOrderRelease (from the station)"},
		floor:      "",
		noFloorBecause: "the precondition is a fact only the station can observe — the line has " +
			"cleared, the tooling is done, the operator is ready. A periodic pass that released one " +
			"would drive a robot into a cell somebody is still working in, which is the exact " +
			"collision the wait exists to prevent. The right backstop is DWELL MONITORING (item 7): " +
			"tell a human that a station wait has been standing, because the usual cause is that " +
			"nobody knows it is their turn. Meanwhile only the station's press or a cancel ends it: " +
			"Core's engineer release refuses a station wait (HardReleaseStagedOrder).",
	},
}

// causeReleaser is the meaning half: which populations can carry this cause, the
// sentence describing what ends it, and the two flags that make the table
// answerable rather than merely descriptive.
type causeReleaser struct {
	cause QueueCause
	// populations is every set an order carrying this cause can be sitting in.
	// More than one is normal and not a smell: the same physical refusal reads
	// the same whether the order is parked pre-dispatch or dwelling at a mark,
	// which is the point of sharing the vocabulary across both.
	populations []WaitPopulation
	// what the floor's recovery record prints — what SHOULD have ended this wait.
	what string
	// bridgeNote, when non-empty, says the row's releaser chain needs a lane lock
	// to outlive its compound (the deleted expose bridge). No row carries one.
	// PIN: TestNoCauseDependsOnTheExposeBridge
	bridgeNote string
	// finding, when non-empty, is why this row could not be written honestly. It
	// is data, not a TODO: the entry still exists so totality holds, and the text
	// is the defect.
	finding string
}

var causeReleasers = []causeReleaser{
	// ── Ordering: the move is safe, it is not this order's turn ───────────
	{
		cause:       CauseLaneDeeperPending,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		what:        "the deeper cross-origin store PLACES its bin, or (never dispatched) gives up its slot row there: a re-made choice that moved, or a park (wakeLanesOfSlots)",
	},
	{
		cause:       CauseLaneGroupActive,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		what:        "the active cross-origin group finishes with the lane",
	},

	// ── Admission: the lane cannot take this move now ─────────────────────
	{
		cause:       CauseLaneDigActive,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged, PopCompoundLeg},
		// The dig row is the order's from the dig's first move until that order's
		// bin has left the lane: maybeReleaseDigOnLastBlockerOut drops it when
		// nothing of the dig's own work and no bin the order is coming for is in the
		// lane, on the exit event or the floor's sweep over dig rows (sweepDigRows,
		// which catches an order that resolved onto a bin elsewhere); the order
		// ending drops it at its teardown. Each re-evaluates the lane it frees. The
		// row names the holder ("waiting behind order #N"). A dweller here, a robot in
		// the lane holding a blocker whose resolver a foreign dig's claim refused,
		// has nowhere it may legally set the blocker down; a full group is
		// CauseNoShuffleSlot instead.
		what: "the dig holding this lane has nothing left in it: its blockers are out and its order " +
			"(named on the row) has collected its bin, ended, or resolved onto a bin elsewhere; the row " +
			"is dropped at that exit or the floor's next sweep, and the lane re-evaluated",
	},
	{
		cause:       CauseLaneTargetBuried,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged, PopCompoundLeg},
		what:        "the bin in front is moved — by a dig, or by whoever claimed it carrying it out",
	},
	{
		cause:       CauseLaneHeldDig,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the dig holding the mouth releases it",
	},
	{
		cause:       CauseDugLaneHeld,
		populations: []WaitPopulation{PopAcquiring},
		// The holder's own row, not a refusal: the order is a plan holding the lane
		// its dig opened. Its acquire sending it clears the wait; a park for
		// another reason writes the truer sentence over it.
		what: "this order is sent (its acquire dispatches it), ends, or resolves onto a bin " +
			"elsewhere, which drops the dig row at the next sweep",
	},
	{
		cause:       CauseLaneHeldSource,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged, PopCompoundLeg},
		// Shorter than a dig's wait: the holders are the orders sourcing from this
		// lane (admitLane's sourceHolder arm), and each one's robot lifting its bin
		// ends its part (HandleTransitForLaneGate drops the owner's row; an in-lane
		// move's goes at its set-down; a holder going terminal releases through
		// TerminalizeOrder). A row long under this cause is a stalled demand, not a
		// stalled dig: look at the robot carrying its bin.
		what: "each holding order's robot lifts its bin and leaves the lane (an in-lane move's sets " +
			"its bin down), or that order ends; each drop re-evaluates the lane, and the last one " +
			"lets this order in",
	},
	{
		cause:       CauseLaneHeldTraffic,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the different-mode holder releases its mouth row (placement, pickout, or terminal)",
	},
	{
		cause:       CauseLaneHeldUnreadable,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the lane becomes readable — this is an absence of an answer, not a busy lane",
	},
	{
		cause:       CauseLaneOccupied,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged, PopCompoundLeg},
		what:        "the robot inside the lane places or picks, releasing its occupancy row",
	},
	{
		cause:       CauseLaneLocked,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the excavation holding the lane finishes and drops its dig row",
		finding: "Only an excavation writes a dig row: an order's source hold, a pull's or an " +
			"in-lane move's, is the shared outbound row, which this park does not read. " +
			"Empty selection skips lanes a foreign dig holds, so an order reaches this park " +
			"only when every compatible empty is inside one, and the row's DigOrderID says " +
			"which excavation to look at (zero when none could be named).",
	},
	{
		// One row, one constant: "lock-race" is CauseBinLockRace's value alone (the
		// table is keyed by the value a row carries, and totality refuses a second
		// row for one key). See the queue_cause.go type doc.
		cause:       CauseBinLockRace,
		populations: []WaitPopulation{PopAcquiring},
		what:        "immediate — the winner of the bin race proceeds and this order re-plans on the next scan",
	},
	{
		cause:       CauseIntakeBuried,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the dig planned for this burial completes and the parent re-resolves",
	},
	{
		cause:       CauseReshuffleCongestion,
		populations: []WaitPopulation{PopAcquiring},
		what:        "whatever the more specific arms would have named — this is the unmapped fallback",
	},
	{
		cause:       CauseDigLegTurn,
		populations: []WaitPopulation{PopCompoundLeg},
		what:        "the dig's earlier leg ends and the chapter advances to this one",
	},
	{
		cause: CauseNoShuffleSlot,
		// Two populations, one releaser. PopAcquiring is a dig that cannot be planned
		// because the group has no room, parked with nothing committed; PopGateStaged
		// is a dig leg that has lifted a blocker and stands in the lane it is digging
		// while Core looks for somewhere to put it. The dweller's WaitLane is the dug
		// lane, so gateStagedForGroup sees it and SweepLaneWaiters floors it, and it is
		// woken by a slot freeing anywhere in its group (the group pass,
		// EvaluateGroupReleases, releases it through releaseDweller), not by its
		// own lane clearing, which it is itself blocking.
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		// The shuffle pool's burial exclusion reads claims (SlotsBlockedByHardClaims),
		// so a soak's count here moves with which bins are protected. The plan-time
		// verdict (plan.DigFits) also parks here a dig short because running digs owe
		// their blockers slots, or because the room is in a lane a robot is inside:
		// a slot freeing, a running dig's legs ending or the robot leaving each fires
		// a scan trigger, and PopAcquiring is re-asked on every pass.
		what: "any order anywhere in the group releases a slot; in a group whose only storage is one lane " +
			"no slot can take a blocker, so the bins in front of the wanted one leaving ends it",
	},
	{
		cause:       CauseDigBlockerClaimed,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		// The live-holder half: a dispatched retrieve whose robot is driving that bin
		// out of this lane; a holder that stopped without ending is
		// CauseDigBlockerStopped, below. PopGateStaged joins because the acceptance
		// arm parks a dweller here too. A holder that has already ended releases its
		// claims in TerminalizeOrder's transaction, and one leaked past it (a crash
		// mid-transaction) is cleared by ReleaseOrphanedClaims on the background
		// sweep: both are machine releasers, so `what` names both.
		what: "the order holding the blocker finishes carrying it out of the lane — or, if that order " +
			"has already ended, the reconciliation sweep releases the claim it left behind",
	},
	{
		cause: CauseDigBlockerPromised,
		// BOTH, because the ranked gate is in the one compound-creation door and
		// every dig goes through it. A dig planned from scratch is acquiring; a
		// summoner standing at a lane's mark digging its own corridor open is a
		// DWELLER, and the acceptance arm parks it under this cause too. The
		// lane-gate evaluator releases the second, the scanner the first.
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		// The holder has no robot, which is why this is not dig-blocker-claimed: it
		// holds a promise, so the wait ends when that demand takes its bin (pickup to
		// _TRANSIT, arrival clears the hold) or ends (TerminalizeOrder). A holder that
		// re-sources away from the bin emits nothing anyone keys on, so the 60s floor
		// covers it: a count of those in the floor's record is a missing event. The
		// sentence names the holder (QueueParams.HolderOrderID).
		what: "the demand holding the promise takes its bin (pickup → _TRANSIT, arrival clears the " +
			"hold) or ends — and, when it instead re-sources away from the bin, the periodic floor, " +
			"because a holder abandoning a promise emits nothing anyone listens for",
	},
	{
		cause: CauseDigBlockerHeldAtStation,
		// The complex-burial door alone writes it (claim_exchange.go): the one
		// place the holder's plan is read against the fleet.
		populations: []WaitPopulation{PopAcquiring},
		// The station's release sends the holder's segment; its pickup moves the
		// bin to _TRANSIT, which the scanner listens on, and the dig then plans.
		what: "the holder's station releases it, and its robot lifts the bin (pickup → _TRANSIT, a bin event " +
			"the scanner listens on); or the holder ends and its claim is released",
	},
	{
		cause:       CauseSlotTaken,
		populations: []WaitPopulation{PopAcquiring},
		// The take writes the holder's wait and tells its station (store.HolderNote),
		// and the holder's next scanner pass re-resolves its destination: its own row
		// on the slot is gone, so the reconcile reserves another child or waits under
		// the group's own capacity cause.
		what: "the holder's next scanner pass, on which it re-resolves its destination elsewhere in the " +
			"group; the periodic floor if that pass is missed",
	},
	{
		cause:       CauseCartLocked,
		populations: []WaitPopulation{PopAcquiring},
		what: "the lock comes off the order's cart: the window's PUSH or its dwell for a hold, a person's " +
			"unlock for any other; each emits the bin update the scanner wakes on",
	},
	{
		cause:       CausePressWaits,
		populations: []WaitPopulation{PopAcquiring},
		// No press that ends unbooked wakes the scanner: a refusal changes no bin.
		what: "Core closes the press: its door's write to the cart wakes the scanner, and a press refused, given " +
			"up or named no longer lets the trip go on the next periodic sweep; for a LOAD Core gave up, the " +
			"next press on the cart or another load of it; for any other kind, three heartbeats of the " +
			"station's silence, or its removal",
	},
	{
		cause:       CauseBinTaken,
		populations: []WaitPopulation{PopAcquiring},
		// The take is the releaser's own trigger: the bin-move door runs one scan
		// pass after the taking move's acquire (engine/bin_move.go), and on it the
		// un-pointed holder re-finds through the finder.
		what: "the scan pass the bin-move door runs after the taking move's acquire, on which the " +
			"un-pointed holder re-finds through the finder; the periodic floor if that pass is missed",
	},
	{
		cause: CauseDigBlockerStopped,
		// PopGateStaged only, and by construction rather than by policy: the
		// acceptance arm is the one caller that asks the liveness question before
		// it summons, so it is the one place that can know the holder has stopped.
		// The two complex doors and the plain path do not ask, so they cannot write
		// this cause and their waits stay under the congestion tag above.
		populations: []WaitPopulation{PopGateStaged},
		// The releaser is a named person: an order that stopped without ending is a
		// fault a person has to resolve, and the cost (a dweller can wait on a human)
		// is accepted. The floor still re-asks every 60s, so a fix lands without
		// anybody pressing anything: once that order moves, ends or has its claim
		// released, the next pass plans the dig and the robot goes.
		what: "an engineer resolves the stopped order named in the wait — it moves, it is cancelled, " +
			"or its claim is released — and the next lane pass plans the dig it was blocking. Core " +
			"does NOT resolve it automatically: an order stopped without terminating is a config " +
			"fault or a breakdown, and dissolving it would be the machine guessing at something it " +
			"cannot classify",
	},
	{
		cause: CauseDigBlockerWaitsOnThisDig,
		// Same door as CauseDigBlockerStopped, and for the same structural reason:
		// the acceptance arm is the only caller that asks the liveness question
		// before it summons, so it is the only one that can tell this shape from a
		// genuinely stalled holder.
		populations: []WaitPopulation{PopGateStaged},
		// A person again, with a different instruction, which is why this is not
		// dig-blocker-order-stopped: the holder is working correctly and the deadlock
		// is the dig's, so telling someone to fix the holder sends them to a row with
		// nothing wrong in it. It is not resolved automatically: releasing the dig's
		// lane (dissolveCompound drops the lock and keeps the demand) is refused for
		// this family. The floor re-asks every 60s, so the moment the lane frees, by
		// hand or because the holder's claim goes away, the next pass plans the dig.
		what: "the deadlock is broken by hand: this dig's lane is released so the order holding the " +
			"blocker can reach it, after which the blocker leaves and the dig re-plans. Do NOT go " +
			"looking for a fault in the holding order — it is refused on THIS dig's own lane lock " +
			"and is behaving correctly. Core does not break the cycle itself: automatic " +
			"dissolve is refused for this family",
	},
	{
		// The robot is at the mark and the digging is its own. PopGateStaged only: the
		// waiter is a dweller for the whole excavation and no status moves. What ends
		// the wait is its dig children's work, not the waiter's: the chapter closing
		// runs the group's pass, the lane's one releaser (advanceCompoundChapterEnd).
		cause:       CauseStagedOwnDig,
		populations: []WaitPopulation{PopGateStaged},
		what: "the order's OWN dig children finish — the chapter closes and runs the group's pass, which " +
			"releases the robot standing at the mark as it releases any waiter (a store's drop re-chosen " +
			"as the group stands, a retrieve's pickup re-bound; no queue round-trip)",
	},
	{
		// The same robot one chapter later: the excavation stopped short (a leg
		// failed, or the plan went stale and was dissolved) and the demand, which owns
		// its own digs, waits for Core to re-ask the lane. No transition is the
		// disposition: a parent's successors from `staged` do not include `queued`
		// (protocol/types.go), and its own work is not what failed. The lane floor
		// (SweepLaneWaiters) and every lane event re-ask it; the chapter floor
		// (SweepStalledChapters) admits staged parents too.
		cause:       CauseStagedDigFailed,
		populations: []WaitPopulation{PopGateStaged},
		what: "Core re-asks the lane — on the next lane event or the 60s lane floor — and either " +
			"raises a replacement dig chapter (the lane is still walled) or appends the tail " +
			"where the robot stands (the lane is clear and the resume is the splice-append)",
	},
	{
		// The one cause whose waiter is a parent: a demand whose own excavation has
		// gone quiet with a robot still out on it. The releaser is a mission ending,
		// so the chapter floor writes this and does not act on it: the fleet ends a
		// mission at its own pace (mid-order waits run to minutes), and the chapter's
		// terminal arm then returns the demand on the ordinary path.
		cause: CauseChapterLegInFlight,
		// Two populations: markChapterWaiting stamps the parent whichever status it
		// wears, so a staged dweller whose dig legs are missions the fleet holds sits
		// in PopGateStaged, floored by the lane floor as the other staged causes are.
		populations: []WaitPopulation{PopCompoundParent, PopGateStaged},
		what: "the open leg's mission terminates — the fleet reports it delivered, failed or " +
			"cancelled — and the chapter's terminal arm returns the demand",
	},
	{
		cause: CauseEpisodeAlreadyDigging,
		// PopAcquiring only. Nothing is committed when this fires: the guard is
		// asked before the plan and before the parent order, so the demand is a
		// parked row and no lane, leg or bin is held on its behalf.
		populations: []WaitPopulation{PopAcquiring},
		// The releaser is this demand's own dig: the wait exists because the plant
		// is already digging for it, and the alternative was a second excavation
		// racing the first for the same parking. The dig's terminal event re-drives
		// every waiter, and if the bin is reachable by then no second dig is raised.
		// PIN: TestServiceDig_OneEpisodeGetsOneExcavationAtATime
		what: "the excavation already running for this demand finishes — its terminal " +
			"event re-drives the scanner, which re-resolves this demand against a lane " +
			"that is now open, or raises the next dig if one is still needed",
	},
	{
		cause: CauseDigHoldsParking,
		// Two populations, on opposite sides of the commit. PopAcquiring is right of
		// way: a dig that could not count a dig-free pool did not start, a row parked
		// with nothing committed. PopGateStaged is a leg already holding a blocker,
		// re-asking for a destination against a pool that narrowed since its dig
		// planned: a robot standing still, kept apart so a soak can tell the two.
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		// The parked proposer is re-asked by the planning scan that raised it; the
		// dweller's WaitLane is the dug lane, so gateStagedForGroup sees it and
		// SweepLaneWaiters (60s) floors it.
		what: "the dig holding the parking lane releases it — at its last blocker's exit (flip 2, or " +
			"for a service dig when the bin it uncovered is collected) or at " +
			"its teardown; both re-evaluate the lane they free, and dwellers whose parking pool that " +
			"lane is in are woken",
	},
	{
		cause:       CauseDemandHoldsParking,
		populations: []WaitPopulation{PopAcquiring, PopGateStaged},
		// THE SHORTER HALF OF RIGHT OF WAY. Same refusal as the row above — the
		// group had room and the room was in a lane this dig may not plan into —
		// and a different holder, so a different thing to wait for and a different
		// place to go and look. The lane frees when that holder's order lets it go
		// (CauseDemandHoldsParking says which rows these are), not when a
		// reshuffle finishes.
		//
		// Floor coverage is the row above's, unchanged: the parked proposer is
		// re-asked by the planning scan, and a dweller's WaitLane is the DUG lane,
		// so SweepLaneWaiters (60s) reaches it.
		what: "the demand holding the parking lane finishes sourcing from it — its robot carries the " +
			"bin out, or the demand ends; either way its hold is dropped, the lane it frees is " +
			"re-evaluated, and dwellers whose parking pool that lane is in are woken",
	},

	// ── The gate's own failures ───────────────────────────────────────────
	{
		cause:       CauseGateRebindUnavailable,
		populations: []WaitPopulation{PopGateStaged},
		what:        "a slot in the lane frees, so the dweller's bin has somewhere to re-bind to",
	},
	{
		cause:       CauseGatePickupElsewhere,
		populations: []WaitPopulation{PopGateStaged},
		what: "the bin returns to this lane, or the release re-binds the pickup against where it " +
			"actually sits — the wait is about the PLANT, not about a failed read",
	},
	{
		cause:       CauseVacateWaitingLift,
		populations: []WaitPopulation{PopVacateHeld},
		what: "the stamped bin is lifted off the node — the lifter's pickup block (EventBinEnteredTransit), " +
			"read back from bins.last_lift_at — or the lifter ends moot (skipped, the death rule's moot), " +
			"or a cancel. Core's engineer release asks the vacate re-driver and forces nothing",
	},
	{
		cause:       CauseTableTurning,
		populations: []WaitPopulation{PopTurnHeld},
		what: "the robot's table reads the node's angle (the robot poll, after Core's turn) and Core appends " +
			"the lift, or the node's angle is cleared (the turn is moot and Core appends), or a cancel",
	},
	{
		cause:       CauseTableTurnBlocked,
		populations: []WaitPopulation{PopTurnHeld},
		what: "the robot's next status change shows it free to turn — e-stop released, control back with the " +
			"fleet manager, the jack as the turn needs it — and Core sends the turn; or the node's angle is " +
			"cleared, or a cancel",
	},
	{
		cause:       CauseTableTurnFailed,
		populations: []WaitPopulation{PopTurnHeld},
		what: "a person: a cancel, or clearing the node's angle (which appends). Core stopped sending after " +
			"three turns and raised an alarm naming the node; it still appends if the table comes to read " +
			"the angle. Nothing forces the lift past the table: Core's engineer release asks the turn's " +
			"re-driver, which appends only on that reading",
	},
	{
		cause:       CauseTurnLoadSequence,
		populations: []WaitPopulation{PopAcquiring},
		what: "a person: the payload's advanced load sequence is removed, or the node's turn angle is cleared — " +
			"then the scanner's next pass dispatches it. Nothing arriving clears it",
	},
	{
		cause:       CauseVacateLifterGone,
		populations: []WaitPopulation{PopVacateHeld},
		what: "for a swap pair, the death rule cancels this leg (HandleSwapPeerTerminal), or a cancel; " +
			"for a home clear's partial move, the clear's re-run (Dispatcher.RerunClears: on an " +
			"order's end and on the vacate floor's tick, keyed on the empty standing on the home held by " +
			"nobody) chooses again — a pull takes the empty or a buffer spot does, and the move waits on " +
			"that lift — or ends the job",
	},
	{
		cause:       CauseStationWait,
		populations: []WaitPopulation{PopStationWait},
		what: "the STATION releases it — the line clears, the tooling finishes, an operator presses " +
			"Release. Core does not advance this one and must not: the precondition is a fact only " +
			"the station can observe, so a floor here would send a robot into a working cell. A row " +
			"standing under this cause for a long time is a DWELL to surface to a human, " +
			"not a wait to re-drive; Core's engineer release refuses it, so a cancel is the way out " +
			"without the station",
	},
	{
		cause:       CauseSwapPartnerFinished,
		populations: []WaitPopulation{PopStationWait},
		what: "the STATION releases it, exactly as for station-wait — but unlike an ordinary station " +
			"wait, nothing further is COMING: this leg's swap partner already ran its half and " +
			"confirmed, so no second robot will arrive and no line will clear. A pair RELEASE the " +
			"operator pressed before this leg got here is kept on the row as the Edge's release intent " +
			"and goes once the leg is moving: Core posts the blocks past the wait to the order, and the " +
			"robot goes to its wait and drives in. A row standing under this cause with an intent was " +
			"held by the Edge when it fired (the position's panel says why); with none, a " +
			"person presses the leg's own RELEASE, or cancels it (Core's engineer " +
			"release refuses a station wait). Core does not advance it and must not — a station wait is never " +
			"floored, and a partner that finished does not change whose fact the precondition is. A " +
			"row standing under THIS cause is a dwell to surface immediately rather than a wait to " +
			"wonder about",
	},
	{
		cause:       CauseGateReleaseFailed,
		populations: []WaitPopulation{PopGateStaged},
		what: "whatever the release tripped on clears — most often a slot in the lane frees so the " +
			"re-bind has somewhere to land; the order stayed a candidate and the next pass retries",
	},
	{
		cause:       CauseGateAppendFailed,
		populations: []WaitPopulation{PopGateStaged},
		what:        "the fleet accepts the tail append on a later pass — a robot-system condition, not a lane one",
	},
	{
		cause:       CauseSegmentUnsettled,
		populations: []WaitPopulation{PopGateStaged, PopReleaseUnsettled, PopRedirectHeld},
		what: "a later ask's read of the fleet: the next append's own compare, the robot reporting at a wait, " +
			"a held station release's or a redirect's re-driver, or boot — held as sent, the row advances; " +
			"held none, the order is released again (a held station release or a redirect once its failed " +
			"call is 70 s old; when nothing settled five minutes from the press a station release is handed " +
			"back to the station, release-handed-back, and a redirected order is cancelled for the " +
			"recovery); held in part, segment-disagrees",
	},
	{
		cause:       CauseSegmentDisagrees,
		populations: []WaitPopulation{PopGateStaged, PopStationWait},
		what: "a person: the fleet holds the order's block ids at other locations than Core's plan, or part " +
			"of the segment at an ask after the failed one, so Core neither advances nor re-sends; cancel the " +
			"order or put the plan back. At a station wait the station was refused and told, and its next " +
			"release is settled the same way before anything is sent",
	},
	{
		cause:       CauseReleaseHandedBack,
		populations: []WaitPopulation{PopStationWait},
		what: "a person: the station's release went to the robot system, which did not say within five " +
			"minutes of the press whether it took it, so Core stopped asking, sent nothing twice, and handed " +
			"the release back with a sentence. The station releases again, which settles against the fleet " +
			"before it sends anything, or cancels; Core does not advance a station wait",
	},

	// ── Undetermined: a read failed, so the answer is not known ───────────
	{
		cause:       CauseLaneAcquireError,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the mouth read succeeds — Core declining to answer, not a busy lane",
	},
	{
		cause:       CauseAdmissionError,
		populations: []WaitPopulation{PopGateStaged, PopCompoundLeg},
		what:        "the read Core needed succeeds — an undetermined answer, not a busy lane",
	},
	{
		cause:       CauseReadFailed,
		populations: []WaitPopulation{PopAcquiring, PopCompoundLeg},
		what:        "the database answers again",
	},
	{
		cause:       CauseHeldBinMissing,
		populations: []WaitPopulation{PopAcquiring},
		finding: "NO EVENT RELEASES THIS, and that is correct rather than a gap: the order reached " +
			"the held-bin path naming no bin, which the routing into that path makes impossible, so " +
			"it is a construction bug and not a wait. Nothing in the plant will change it. A floor " +
			"release under this cause means the order moved for some other reason; a row SITTING " +
			"under it means somebody needs to look at how that order was built. It carries a cause " +
			"at all only because the scanner re-enters this arm every tick, and a blank row that " +
			"repeats forever is the one thing the cause vocabulary exists to prevent.",
	},
	{
		cause:       CauseLoaderSourceUnreadable,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the loader pool becomes readable — says nothing about whether material is there",
	},
	{
		cause:       CauseNGRPAtLevel,
		populations: []WaitPopulation{PopAcquiring, PopCompoundLeg},
		what: "a carrier LEAVES the group — or somebody raises the level — or, with an overflow " +
			"named, a slot frees there and the next pass sends the order to it (at admission " +
			"or once parked). The second is the one an operator can act on",
		finding: "IT CLEARS ON TWO DIFFERENT THINGS, which is why it is not CauseNGRPFull. " +
			"A physically full group clears when a carrier leaves and on nothing else. This " +
			"group has EMPTY POSITIONS — they are spoken for by a number somebody " +
			"configured — so it also clears the moment that number changes, and an operator " +
			"reading \"full\" would go and look at a group with space in it and conclude the " +
			"board was wrong. " +
			"NO OVERFLOW CONFIGURED IS THE UNCOMFORTABLE CASE, and it is stated rather than " +
			"solved: the push parks holding its bin, which is backpressure into whatever was " +
			"pushing, and nothing removes it.",
	},
	{
		cause:       CauseGroupHoldsEmptiesOnly,
		populations: []WaitPopulation{PopAcquiring, PopCompoundLeg},
		what: "somebody names an overflow destination for the group, or the carrier is aimed " +
			"at a group that takes payloads. NOT a carrier leaving — the group emptying " +
			"changes nothing here",
		finding: "THE GROUP FREEING UP IS NOT THE RELEASER, which is what separates this from " +
			"ngrp-at-level and ngrp-full. Those two are about how much room there is and " +
			"clear when a carrier leaves. This is about what the arriving carrier IS: a " +
			"payload-bearing bin aimed at a kanban whose declared level counts empties, so an " +
			"empty group refuses it exactly as a full one does. " +
			"MOST ROWS SHOULD NEVER REACH THE PARK. Admission tries the group's configured " +
			"overflow first, so a group with an overflow diverts and never queues; only a " +
			"group without one parks. A run of these is therefore two findings at once — an " +
			"unconfigured overflow, and a path still aiming labelled carriers at an empties " +
			"kanban after the operator-CLEAR ordering race was closed.",
	},
	{
		cause:       CauseFinderGroupFenced,
		populations: []WaitPopulation{PopAcquiring},
		what: "NOTHING IN THE MATERIAL — the group is not this asker's. Somebody adds the " +
			"process to the group's supports, or turns strict sourcing off, or the claim " +
			"stops naming that group",
		finding: "A CONFIGURATION WAIT, NOT A MATERIAL ONE, and the only one in this family. " +
			"Every other finder cause clears when material arrives; this one clears when a " +
			"person changes config, and an order carrying it will wait forever otherwise. " +
			"That is why it is worth its own cause rather than folding into " +
			"finder-group-empty: the two look identical on the board and one of them is a " +
			"standing misconfiguration.",
	},
	{
		cause:       CauseFinderSourceMissing,
		populations: []WaitPopulation{PopAcquiring},
		what: "NOTHING IN THE MATERIAL — the named source node does not exist. Somebody " +
			"re-creates it, or changes the loader's or claim's inbound source, or the order is " +
			"cancelled",
		finding: "A CONFIGURATION WAIT, beside finder-group-fenced. It used to be filed as " +
			"loader-source-unreadable, which is in the undetermined family and reads as a " +
			"retry that will clear; this one never clears on its own, and a run of them names " +
			"a deleted or renamed node that config still points at.",
	},
	{
		cause:       CauseFinderSourceUnreadable,
		populations: []WaitPopulation{PopAcquiring},
		what: "the source search becomes readable — says nothing about whether material is " +
			"there, because the search never ran",
	},

	// ── The fleet refused the create ──────────────────────────────────────
	{
		cause:       CauseFleetRefusedCreate,
		populations: []WaitPopulation{PopAcquiring, PopCompoundLeg},
		what:        "NOTHING — no event exists; the floor is the only thing that re-asks",
		finding: "ABSENCE-CLASS, AND THE FLOOR IS THE ANSWER. \"The fleet became willing\" is not an " +
			"event: nothing in Core is notified when a saturated or disconnected fleet starts accepting " +
			"creates again, and inventing one would mean polling the vendor to manufacture a signal " +
			"whose only consumer is this wait. So this row's honest releaser is the periodic pass, and " +
			"the doctrine's (a) is genuinely unsatisfiable here rather than merely unbuilt. " +
			"CONSEQUENCE FOR THE TRIPWIRE: floor releases under this cause are EXPECTED and are not " +
			"emitter gaps. They are the one cause that must be read as a fleet-health signal rather " +
			"than as a missing subscription, which is why the histogram is grouped by cause.",
	},

	// ── Sourcing and reservation contention (fulfillment/) ────────────────
	{
		cause:       CauseDestNodeUnresolved,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the delivery node resolves — a node-graph fact, not an inventory one",
	},
	{
		cause:       CauseStoreSlotContended,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the contended destination slot frees, or a sibling slot opens",
	},
	{
		cause:       CauseClaimFailed,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the bin frees, or the finder picks a different one on the next scan",
	},

	// ── Complex-order preflight ───────────────────────────────────────────
	{
		cause:       CauseLoaderParkNoSlot,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the loader's home or one of its buffer slots frees",
	},
	{
		cause:       CauseNGRPResolve,
		populations: []WaitPopulation{PopAcquiring},
		what:        "a child of the node group frees",
	},
	{
		cause:       CauseReserveHolding,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the rest of the reserve set becomes available",
	},
	{
		cause:       CauseHoldingForOutside,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the carrier coming to the position lands, the move naming the carrier there lifts it, or a person moves the carrier Core has said it cannot",
	},
	{
		cause:       CauseComplexSlotReserve,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the remaining destination slots free",
	},
	{
		cause:       CauseContainmentCapacity,
		populations: []WaitPopulation{PopAcquiring},
		// Quality containment parked the order because its containment node is
		// full, and the order REFUSES to continue to FG while containment has
		// no room — fail-closed is the divert's whole point. So the wait ends
		// only when a position at the containment node frees, which happens
		// exactly two ways: the containment move of an earlier bin completes
		// (its robot places and departs), or a verified bin's release walks one
		// out to the FG drop. Nothing else may end it — a timer, a retry or a
		// fallback-to-FG would each be a quality escape.
		what: "a bin leaves the containment node — an earlier containment move completes, or a verified bin's release walks one out",
	},
	{
		cause:       CauseContainmentMember,
		populations: []WaitPopulation{PopAcquiring},
		// The claim's containment destination is a member of a group. Only a
		// person ends this wait: the claim corrected to name the group or a node
		// in no group (the mirror's next sync), or containment lifted. A timer
		// or a fallback to FG would be a quality escape.
		what: "the claim's containment destination is corrected to the group or a node in no group, or containment is lifted",
	},
	{
		cause:       CauseDropoffCapacity,
		populations: []WaitPopulation{PopAcquiring},
		// LEGACY VALUE, NO LIVE WRITER. The two complex arms that wrote it now
		// write the fine cause CheckDropoffCapacity actually computed
		// (dropoff-occupied / dropoff-inflight / ngrp-full / capacity-check-failed),
		// each of which has its own row below with its own releaser. This row
		// stays because plant rows carrying "dropoff-capacity" exist and still
		// mean what they meant — see the constant's own note for why it was kept
		// rather than deleted. The sentence is the disjunction of the two
		// releasers it used to cover, which is the honest reading of an old row.
		what: "the storage dropoff frees, or its committed inbound traffic lands — a pre-split " +
			"row, so which of the two it was waiting for is not recoverable from the cause alone",
	},
	{
		cause:       CauseSwapHold,
		populations: []WaitPopulation{PopAcquiring},
		// One producer: the pair rule's partner wait (parkPairAwaitingPartner), a
		// partner Core has not received or one digging its own bin out. A blocked
		// pair does not land here: it parks under the cause of the slot, bin or lane
		// it is short of, on both rows.
		what: "the partner's order reaches Core — its intake's acquire asks this pair's leader and the two " +
			"legs go together — or a partner digging its own bin out finishes and resumes through pending. If Core " +
			"refuses the partner at intake instead, nothing can arrive and the wait ends in failure: this " +
			"leg fails carrying the partner's reason, at the refusal or on its own first pass after it",
	},

	// ── The finder's tiers ────────────────────────────────────────────────
	//
	// They reach the row through SourceResult.QueueCause and CapacityBlock.Cause.
	// They share a releaser and differ only in the scope that came up empty,
	// which is why they are separate tags and one sentence.
	{
		cause:       CauseFinderNodeEmpty,
		populations: []WaitPopulation{PopAcquiring},
		what:        "material of the wanted shape arrives at the named source node",
	},
	{
		cause:       CauseFinderGroupEmpty,
		populations: []WaitPopulation{PopAcquiring},
		what:        "material arrives at any child of the source group",
	},
	{
		cause:       CauseFinderPoolEmpty,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the dedicated loader's pool is replenished",
	},
	{
		cause:       CauseFinderPlantEmpty,
		populations: []WaitPopulation{PopAcquiring},
		what:        "material of this payload appears anywhere in the plant",
	},
	{
		cause:       CauseFinderNoFullCarrier,
		populations: []WaitPopulation{PopAcquiring},
		what:        "a carrier is filled — carriers exist, none of them is full",
	},
	{
		cause:       CauseFinderNoEmptyOfType,
		populations: []WaitPopulation{PopAcquiring},
		what:        "an empty of the DECLARED TYPE appears; it waits rather than taking another",
	},
	{
		cause:       CauseFinderCarrierRefused,
		populations: []WaitPopulation{PopAcquiring},
		what: "a person acts on the carrier standing at the named node: moves it off, relabels or " +
			"clears it, or adds its type to the part's carriers; or a carrier the part may ride " +
			"is set down there beside it",
		finding: "A PERSON WAIT, NOT A MATERIAL ONE. The part is on the node; its carrier is " +
			"one the part may not ride, so every finder passes it by and nothing arriving " +
			"elsewhere ends the wait. It used to be filed as finder-node-empty, which reads " +
			"as a shortage at a node holding the part (D33).",
	},
	{
		cause:       CauseFinderNoToteCarrier,
		populations: []WaitPopulation{PopAcquiring},
		what: "NOTHING IN THE MATERIAL — the part's carrier rule names no tote carrier. Somebody " +
			"adds a tote carrier to the part's carriers, or the pull is cancelled",
		finding: "A CONFIGURATION WAIT, beside finder-source-missing. A tops & bottoms pull for a " +
			"part on no tote carrier can never be served, and it used to be filed as the " +
			"shortage it is not (finder-group-empty and its siblings): \"waiting for tops & " +
			"bottoms\" at a source that may hold some.",
	},
	{
		cause:       CauseFinderAccessibilityUnreadable,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the reachability read succeeds — the finder declining to answer, not an empty plant",
	},

	// ── Dropoff capacity ──────────────────────────────────────────────────
	{
		cause:       CauseDropoffOccupied,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the bin at the destination leaves",
	},
	{
		cause:       CauseDropoffInflight,
		populations: []WaitPopulation{PopAcquiring},
		what: "the order already inbound to that destination places its bin, or the robot that " +
			"holds one there is released",
	},
	{
		cause:       CauseNGRPFull,
		populations: []WaitPopulation{PopAcquiring},
		what:        "a child of the destination group frees, or a slot frees in the overflow it names",
	},
	{
		cause:       CauseCapacityCheckFailed,
		populations: []WaitPopulation{PopAcquiring},
		what:        "the capacity read succeeds — undetermined, not full",
	},
}

// DeclaredWaitPopulation is the exported view of one mechanism row, for the
// cross-package subscription check.
//
// It exists because the claim and its proof cannot live in the same package:
// dispatch declares which events release which population and cannot verify one
// of them, since engine owns the subscriptions and the import only runs one way.
// So the table is exported READ-ONLY — a shape engine's test can walk, with no
// setter and no way to reach the slice itself.
type DeclaredWaitPopulation struct {
	Population string
	Redriver   string
	Events     []string
	// Owner lets the subscription cross-check skip the station-owned population
	// honestly rather than by name. Its releaser is a WIRE message the station
	// sends, handled in the messaging layer — there is no eventbus subscription
	// to find, and looking for one would fail forever.
	Owner string
}

// DeclaredWaitPopulations returns the mechanism table for engine's
// TestDeclaredReleaserEventsAreSubscribed. Copies, so a caller cannot edit the
// declaration it is checking.
func DeclaredWaitPopulations() []DeclaredWaitPopulation {
	out := make([]DeclaredWaitPopulation, 0, len(waitPopulations))
	for _, p := range waitPopulations {
		out = append(out, DeclaredWaitPopulation{
			Population: string(p.population),
			Redriver:   p.redriver,
			Events:     append([]string(nil), p.events...),
			Owner:      string(p.owner),
		})
	}
	return out
}

// DeclaredQueueCauses returns every cause the inventory covers.
//
// Exported for the soak's OBSERVED-VS-DECLARED cross-check: group the plant's
// own rows by queue_cause and subtract this set, and what is left is a hold
// class nobody designed a way out of. TestEveryQueueCauseHasAReleaser is what
// makes the subtraction meaningful — it guarantees these keys are exactly the
// declared constants, so "observed but not here" cannot mean "we forgot to add
// it to a second list".
func DeclaredQueueCauses() []string {
	out := make([]string, 0, len(causeReleasers))
	for _, r := range causeReleasers {
		out = append(out, string(r.cause))
	}
	return out
}

// ReleaserOf is the inventory's answer for one cause: the sentence naming what
// ends the wait, and whether that is an event (a row with no finding). Exported
// for the soak's stranded-orders table, which asks whether a waiter nobody holds
// has a releaser that can still fire.
func ReleaserOf(cause string) (what string, evented bool) {
	r, ok := releaserFor(QueueCause(cause))
	if !ok {
		return "", false
	}
	return r.what, r.finding == ""
}

// FloorReleaseAction is the recovery_actions verb the liveness floor writes,
// exported so the soak can group by it.
const FloorReleaseAction = floorReleaseAction

// releaserFor returns the row for a cause, and whether one exists. The floor
// uses it to print `what` on its recovery record; a cause with no row prints a
// blunt fallback rather than a wrong sentence, and the totality test is what
// keeps that fallback unreachable.
func releaserFor(c QueueCause) (causeReleaser, bool) {
	for _, r := range causeReleasers {
		if r.cause == c {
			return r, true
		}
	}
	return causeReleaser{}, false
}
