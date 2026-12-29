package dispatch

import "shingocore/dispatch/plan"

// QueueCause is the engineer-facing tag that lands on orders.queue_cause:
// where in the pipeline a wait arose, beside protocol.QueueCode, which says
// why in words an operator reads. Every cause a Core wait can carry is a
// constant below, so causeReleasers (queue_releasers.go) can pair each with
// what ends the wait.
// PIN: TestNoLiteralQueueCauseConversions
// PIN: TestEveryQueueCauseHasAReleaser
// It does not cross the wire: protocol carries no queue cause, and the Edge
// renders Core's sentence. A value is still a durable row an engineer groups
// by: a value should change only when its ambiguity costs more than the break
// in the series, and a retired value should not be reused for another fact.
type QueueCause string

// The lane/gate family.
const (
	// ── Ordering: the move is safe, it is not this order's turn ───────────
	// Set by the tiered-entry classifier (lane_entry.go). These two answer
	// "which of the waiting ones goes first", NOT "may this move happen" —
	// the distinction admission is built around, kept visible here because
	// the two families otherwise look alike in a queue_cause histogram.

	// CauseLaneDeeperPending — Tier 2: a deeper cross-origin store has not placed yet.
	CauseLaneDeeperPending QueueCause = "lane-deeper-pending"
	// CauseLaneGroupActive — Tier 3: an active cross-origin group holds the lane.
	CauseLaneGroupActive QueueCause = "lane-group-active"

	// ── Admission: the lane cannot take this move now ─────────────────────

	// CauseLaneDigActive — a foreign excavation holds the lane (admitLane).
	CauseLaneDigActive QueueCause = "lane-dig-active"
	// CauseLaneTargetBuried — a shallower bin still sits in front of the wanted slot.
	CauseLaneTargetBuried QueueCause = "lane-target-buried"
	// CauseLaneHeldDig — the mouth acquire lost to a dig holder.
	CauseLaneHeldDig QueueCause = "lane-held-dig"
	// CauseLaneHeldSource — a store waits at the gate behind the orders
	// sourcing from the lane (their shared outbound rows; admitLane's
	// sourceHolder arm), not behind an excavation. Apart from CauseLaneDigActive
	// on the releaser: a source hold clears when its robot lifts its bin and
	// leaves the lane (an in-lane move's, when it sets the bin down), a dig when
	// the whole reshuffle ends.
	// PIN: TestAdmit_AStoreWaitsBehindAPullsSourceHold
	CauseLaneHeldSource QueueCause = "lane-held-source"
	// CauseLaneHeldTraffic — the mouth acquire lost to a different-mode holder.
	// DEFINITE: every one of the order's lanes was read and none held a dig.
	CauseLaneHeldTraffic QueueCause = "lane-held-traffic"
	// CauseLaneHeldUnreadable — the mouth acquire was refused and at least one of
	// the order's lanes could not be read, so a dig cannot be ruled out. It is
	// NOT a third kind of contention; it is the absence of an answer, and it
	// exists so that absence stops being reported as lane-held-traffic.
	CauseLaneHeldUnreadable QueueCause = "lane-held-unreadable"
	// CauseLaneOccupied — a robot from another order is inside the lane (Hold B).
	// Distinct from CauseLaneHeldDig: a dig CLAIMS a lane for a whole reshuffle,
	// occupancy says somebody is physically in it right now, and the two clear on
	// different signals.
	CauseLaneOccupied QueueCause = "lane-occupied"
	// CauseLaneLocked — the reshuffle planner found the lane already dug by another.
	CauseLaneLocked QueueCause = "lane-locked"
	// CauseIntakeBuried — a complex order's target is buried; the arms after it
	// narrow to a more specific cause when they can.
	CauseIntakeBuried QueueCause = "intake-buried"
	// CauseDugLaneHeld — the order's dig is done and the lane it opened is still
	// its own (its dig row), until its bin leaves the lane; the order has not
	// been sent. Written on the holder's own row by the dig lock's release walk
	// (showDugLaneHeld), so a lane shut for a plan says which plan holds it.
	CauseDugLaneHeld QueueCause = "dug-lane-held"
	// CauseReshuffleCongestion — the blanket tag the two scanner arms wrote for
	// every transient reshuffle refusal. Kept as the fallback for a wait whose
	// specific cause is not mapped, never as a first choice.
	CauseReshuffleCongestion QueueCause = "reshuffle-congestion"
	// CauseNoShuffleSlot — the dig had nowhere to park its blockers (findShuffleSlots
	// came up short). Clears when any order releases a slot anywhere in the group.
	CauseNoShuffleSlot QueueCause = "no-shuffle-slot"
	// CauseDigLegTurn — a dig leg born `pending` behind an earlier leg of its
	// own dig, waiting its turn. Written at the dig's birth on every leg after the
	// first (markLegsWaitingTheirTurn); the chapter's advance hands it over when
	// the leg ahead ends, and its own wait replaces this one if it is then held.
	CauseDigLegTurn QueueCause = "dig-leg-turn"
	// CauseDigHoldsParking — right of way: the group has room, and the room is
	// inside a lane another dig holds, so this dig may not plan into it. Split
	// from CauseNoShuffleSlot on the releaser: that one clears when any order
	// anywhere places or picks, this one when one named dig releases one lane.
	// Unlike CauseLaneDigActive (admission refusing entry), this is the planner
	// refusing to write a plan that would need the lane.
	CauseDigHoldsParking QueueCause = "dig-holds-parking"
	// CauseDemandHoldsParking — right of way refused this dig, and the lane it
	// was refused by is held by a dig row that is not an excavation's: an
	// in-lane move's from before moves held the shared outbound row, which can
	// stand across an upgrade at most until that move ends, or one whose holder
	// could not be read back (digHeldParking). Its releaser is not a reshuffle
	// ending. Without it DigParkingHeldError names a dig that does not exist.
	// Scar: dispatch-demand-holds-parking
	CauseDemandHoldsParking QueueCause = "demand-holds-parking"
	// CauseEpisodeAlreadyDigging — this demand already has an excavation
	// running, so a second one is not raised for it. Read on the floor as
	// "already digging for this": work is happening for this part on another
	// lane. Unlike CauseLaneLocked (somebody else holds the corridor), the wait
	// is on this demand's own excavation.
	CauseEpisodeAlreadyDigging QueueCause = "episode-already-digging"
	// CauseDigBlockerClaimed — a bin the dig must move is hard-claimed by an order
	// outside the compound, most often a dispatched retrieve whose robot is already
	// carrying it out of the lane. Distinct from CauseLaneLocked (a whole lane
	// reserved for someone else's dig) and from CauseNoShuffleSlot (nowhere to put
	// the blockers): here the lane is diggable and the parking is there, one
	// specific bin is spoken for. It clears when that order finishes, which is why
	// it must not be filed under lock-race — the wait is a robot's drive time, not
	// a lost microsecond.
	CauseDigBlockerClaimed QueueCause = "dig-blocker-claimed"
	// CauseDigBlockerStopped — the order hard-claiming the bin the dig must move
	// has stopped without terminating, so nothing in the plant will move that
	// bin. Its releaser is a person (a configuration fault or a breakdown to
	// resolve), not a robot's drive, so the stopped order's id is in the
	// operator sentence and in the alarm row. Core does not dissolve the stopped
	// order: it cannot classify why it stopped.
	CauseDigBlockerStopped QueueCause = "dig-blocker-order-stopped"
	// CauseDigBlockerPromised — a bin the dig must move is promised to a demand
	// that outranks it, so the dig yielded. The holder has no robot, only a
	// promise, so the wait ends when that demand takes its bin or ends; under
	// dig-blocker-claimed an operator would wait for a drive that has not
	// started.
	CauseDigBlockerPromised QueueCause = "dig-blocker-promised"
	// CauseDigBlockerHeldAtStation — the bin the dig must move is hard-claimed
	// by an order whose robot has not reached that pickup: an unreleased station
	// wait stands before it, so nothing is carrying the bin. Its releaser is the
	// holder's station releasing it; the sentence names the holder. A digger
	// waits under it when the claim exchange (claim_exchange.go) is refused.
	CauseDigBlockerHeldAtStation QueueCause = "dig-blocker-held-at-station"
	// CauseBinTaken — a person's move took the bin this order had only promised
	// itself: a person is authoritative over soft holds. The take un-points the
	// order, so it re-finds rather than waiting on a bin that is leaving; the
	// sentence names the taking order (TakenByOrderID) and the order's history
	// keeps the take after the cause is overwritten.
	CauseBinTaken QueueCause = "bin-taken"
	// CauseCartLocked — the order's own cart is locked where it stands: by its
	// window's hold until the PUSH or the dwell, or by a person. The order takes
	// nothing at its drop while it waits.
	CauseCartLocked QueueCause = "cart-locked"
	// CausePressWaits — a cart's trip out of a loader's window, while a person's
	// press that names the cart waits in its station's log, or is a LOAD Core gave
	// up: the robot would take the cart away before Core knows what is in it.
	CausePressWaits QueueCause = "press-waits"
	// CauseSlotTaken — a dig whose demand outranks this order took the slot this
	// order had only promised itself (the older demand wins; a reshuffle carries
	// its demand's rank; the loser drops the hold and records who took it). The
	// slot mirror of bin-taken: the sentence names the demand that took it
	// (TakenByOrderID) and the order's history keeps the take.
	CauseSlotTaken QueueCause = "slot-taken"
	// CauseDigBlockerWaitsOnThisDig — the bin the dig must move is held by an
	// order this dig is itself refusing: a circular wait, not a stalled holder.
	// The holder has a robot and is refused lane-dig-active on the lane this dig
	// holds, so the thing that has to move is the dig, not the holder.
	// reservations.acquire refuses a bin claim inside a foreign dug lane, so
	// only the window where two transactions miss each other's rows should
	// produce it.
	// PIN: TestSummonOwnDigs_AWalledBlockerIsNotAccused
	CauseDigBlockerWaitsOnThisDig QueueCause = "dig-blocker-waits-on-this-dig"
	// CauseStagedOwnDig — a robot stands at a lane's mark while the order it
	// belongs to digs that lane open with its own children (the acceptance
	// arm's wait, on a `staged` order that bears children). Nobody is refusing
	// it: when the chapter closes Core appends its tail where it stands. Unlike
	// CauseLaneTargetBuried ("somebody should move the bin in front"), the
	// somebody is this order, and it has started.
	CauseStagedOwnDig QueueCause = "staged-own-dig"
	// CauseChapterLegInFlight — the demand is `reshuffling`, its family has
	// been quiet past the stalled-chapter watchdog's window (chapter_floor.go),
	// and one of its dig legs is a mission the fleet still holds. A running leg
	// on its own carries no cause; a quiet family with no vehicle committed is
	// dissolved instead.
	// PIN: TestChapterFloor_VehicleCommitted_WaitsVisibly
	CauseChapterLegInFlight QueueCause = "chapter-leg-in-flight"
	// CauseStagedDigFailed — the order stands at its mark in `staged` and its
	// own dig chapter stopped short (a leg failed, or the plan went stale and
	// was dissolved). Its robot and plan are intact, so it leaves `staged` by
	// no transition and is not cancelled; it waits for the machinery that
	// re-asks the lane. Unlike CauseStagedOwnDig (its dig is running) this dig
	// stopped; unlike CauseChapterLegInFlight (a `reshuffling` parent with a
	// live leg) its legs have already ended.
	CauseStagedDigFailed QueueCause = "staged-dig-failed"

	// ── The gate's own failures ───────────────────────────────────────────

	// CauseGateRebindUnavailable — a gate-staged order's bin has no slot to rebind to.
	CauseGateRebindUnavailable QueueCause = "gate-rebind-unavailable"
	// CauseGateAppendFailed — the fleet refused the tail append past the retry threshold.
	CauseGateAppendFailed QueueCause = "gate-append-failed"

	// ── Settling against the fleet (settle.go) ────────────────────────────

	// CauseSegmentUnsettled — a fleet append failed with no clear refusal and
	// the read of what the fleet holds did not answer, or found none or part
	// of the segment held yet: the robot may be driving it. The books are kept
	// and the row stays owed until a later ask settles it.
	CauseSegmentUnsettled QueueCause = "segment-unsettled"
	// CauseSegmentDisagrees — the fleet holds this order's block ids, but not
	// as Core cut them (at other locations, or some and not others at an ask
	// after the failed one). Nothing was sent and nothing advanced: a person
	// decides which is right.
	CauseSegmentDisagrees QueueCause = "segment-disagrees"
	// CauseReleaseHandedBack — a station release Core held while it settled
	// (dispatch/settle_hold.go) was handed back: nothing settled in five
	// minutes from the press. The wait is the station's again and the station
	// was told why; a person releases it again or cancels it.
	CauseReleaseHandedBack QueueCause = "release-handed-back"
	// CauseStationWait — the robot is parked at a wait the station owns, and
	// Core will not advance it: the line has to clear, the tooling finish, or
	// somebody press Release. A wait with no Core releaser: every other cause
	// names something Core waits to observe, this one something Core waits to
	// be told. Without it the row is blank, which reads as an order nobody
	// evaluated.
	// Scar: dispatch-station-wait-blank-row
	CauseStationWait QueueCause = "station-wait"
	// CauseSwapPartnerFinished — a station wait held by the survivor of a swap
	// whose other half has already completed. A narrowing of CauseStationWait:
	// the other robot has been and gone, nothing further is coming, and the
	// wait will not end on its own, so it is a dwell to surface. Core does not
	// release it either (PopStationWait has no floor, waitPopulations): the
	// station does, by a release already pressed and re-planned on the
	// partner's end, or a person.
	// Scar: dispatch-swap-partner-finished
	CauseSwapPartnerFinished QueueCause = "swap-partner-finished"
	// CauseVacateWaitingLift — the station released this leg, and Core holds it
	// because a drop in the segment needs a bin gone from its node first: the
	// leg's own vacate stamp (a grant (b) promise, or the sibling stamp). Core
	// appends the segment when that bin is lifted off the node
	// (dispatch/vacate_hold.go). "Waiting for <bin> to leave <node>".
	CauseVacateWaitingLift QueueCause = "vacate-waiting-lift"
	// CauseVacateLifterGone — a vacate hold whose lifter has ended without
	// lifting the bin (cancelled or failed; a skipped/moot end releases the
	// hold instead). State-keyed: the bin still stands on the node and the order
	// that was to lift it is terminal.
	CauseVacateLifterGone QueueCause = "vacate-lifter-gone"
	// CauseTableTurning — the robot stands at a node that turns its jack table
	// before the lift (or the set-down), and Core is turning it: the station's
	// release is held, or the wait is a turn wait Core inserted. Core appends
	// the lift when the table reads the node's angle
	// (dispatch/table_turn_hold.go). "Turning the table at <node>".
	CauseTableTurning QueueCause = "table-turning"
	// CauseTableTurnBlocked — the table cannot be turned now: the robot is
	// e-stopped, someone else holds its control, or its jack is not as the turn
	// needs it (down for a lift, up and loaded for a set-down). Core sends
	// nothing and re-asks on the robot's next status change.
	CauseTableTurnBlocked QueueCause = "table-turn-blocked"
	// CauseTableTurnFailed — three turns were sent and the table never read the
	// angle. Core stops sending and raises an alarm naming the node. State-keyed:
	// the order is still held, and a person ends it (a cancel, or clearing the
	// node's angle); it still goes if the table comes to read the angle.
	CauseTableTurnFailed QueueCause = "table-turn-failed"
	// CauseTurnLoadSequence — the order's payload carries an advanced load
	// sequence and its lift is at a node that turns the table. The lift goes
	// out in an append there, which is never expanded, so the sequence would be
	// dropped without a word; the order waits instead. A person ends it: the
	// payload's sequence or the node's angle is removed.
	CauseTurnLoadSequence QueueCause = "turn-load-sequence"
	// CauseGateReleaseFailed — the classifier admitted this dweller and the
	// release itself then failed: the re-bind found no slot, the segment could
	// not be built, or the append errored below the retry threshold. The order
	// stays a candidate and the next pass retries. Without it the row is blank:
	// the cause is cleared on entry, and this arm runs after admission.
	// Scar: dispatch-gate-release-failed-blank-row
	CauseGateReleaseFailed QueueCause = "gate-release-failed"
	// CauseGatePickupElsewhere — the bin this entry's pickup is for is not in
	// this lane. A definite answer, not a failed read, so a refusal: it clears
	// when the bin comes back, when the plan re-binds against where it sits, or
	// when the demand is re-planned.
	// PIN: TestAdmit_PickupElsewhereIsARefusalNotAnError
	CauseGatePickupElsewhere QueueCause = "gate-pickup-elsewhere"

	// ── The fleet refused the CREATE ──────────────────────────────────────

	// CauseFleetRefusedCreate — the fleet would not take the order: congestion
	// in the robot system, not a fault in the plan
	// (protocol.QueueFleetUnavailable, "Robot system not responding —
	// retrying"). The value is the plain path's "fleet-error", so the series is
	// one across both paths.
	CauseFleetRefusedCreate QueueCause = "fleet-error"

	// ── Undetermined: a read failed, so the answer is not known ───────────
	// These are the fail-closed arms, and they are their own group on purpose.
	// A wait tagged with one of these is NOT a routine wait — it is Core
	// declining to answer, and an engineer reading a histogram needs to be able
	// to tell those apart from a lane that was honestly busy.

	// CauseLaneAcquireError — the mouth acquire could not be read.
	CauseLaneAcquireError QueueCause = "lane-acquire-error"
	// CauseAdmissionError — a physical question could not be read, so
	// admission declined to answer and the caller held the move. Without it a
	// compound leg held on an unreadable lane carries a blank row.
	CauseAdmissionError QueueCause = "admission-error"
	// CauseReadFailed — a read or a write of Core's own did not go through, so the
	// order holds until the database answers (ParkUnread). It is no lane-busy: in a
	// database outage dozens of orders park at once, and a wait that read as
	// congestion would send someone to look at lanes. The row's sentence is
	// databaseSilent's, as for every cause of a failed read (Unread).
	CauseReadFailed QueueCause = "read-failed"
	// CauseLoaderSourceUnreadable — the dedicated-loader pool could not be read
	// (the source node, the loader home, the loader, its members, or the bins on
	// them). Kept out of finder-pool-empty on purpose: an empty pool is a fact
	// about the plant that an operator can act on, this is a failed read that
	// says nothing about whether material is there.
	CauseLoaderSourceUnreadable QueueCause = "loader-source-unreadable"
	// CauseLoaderParkNoSlot — a leg returning a bin to a dedicated loader found its
	// home unable to take it and every buffer slot full, so its only destination was
	// an occupied home. It waits for either to free instead of driving there
	// (placeForLoader). A drop into a loader's group (a group with a member pinned
	// to a part) that finds no member free for its cart waits under it too, at the
	// group, naming the members that would take the cart (causeForCapacity,
	// binresolver.NoRoomError).
	CauseLoaderParkNoSlot QueueCause = "loader-park-no-slot"

	// ── Sourcing and reservation contention (fulfillment/) ────────────────
	// The pre-dispatch family. Every one of these parks an order in the
	// acquiring set, whose floor is the fulfillment scanner's own periodic
	// sweep.

	// CauseDestNodeUnresolved — the delivery node could not be resolved right
	// now. A destination failure, so it parks under waiting_for_slot, not
	// waiting_for_material: it is a node lookup, not inventory.
	CauseDestNodeUnresolved QueueCause = "dest-node-unresolved"
	// CauseStoreSlotContended — ReserveStorageDropoff lost its destination
	// slot: a plain store's single slot. The multi-slot complex reserve is
	// CauseComplexSlotReserve.
	CauseStoreSlotContended QueueCause = "slot-reserved"
	// CauseBinLockRace — the bin was reserved by a concurrent order in the
	// Find→Reserve window. A lane dig-lock race, if it is ever recorded, should
	// take its own value ("lane-lock-race"), not this one.
	CauseBinLockRace QueueCause = "lock-race"
	// CauseClaimFailed — a pending hold was reaped, or a bin was claimed by
	// another order between reserve and confirm. Set on both the plain and the
	// complex path, which is why it is one constant rather than two.
	CauseClaimFailed QueueCause = "claim-failed"
	// CauseHeldBinMissing — the order reached the held-bin dispatch path with no
	// one held cart (its row, Order.OnlyBin). A construction bug rather than a
	// wait: it is a cause only so the row is not blank while the scanner
	// re-enters it every tick. Its releaser is a person.
	CauseHeldBinMissing QueueCause = "held-bin-missing"

	// ── Complex-order preflight (complex_dispatch.go) ─────────────────────
	// Also pre-dispatch, and also floored by the fulfillment scanner's sweep.

	// CauseNGRPResolve — a step still names a node GROUP that has no free child.
	CauseNGRPResolve QueueCause = "ngrp-resolve"
	// CauseReserveHolding — the complex reserve is incomplete. QueueParams.Partial
	// tells "holding part of the set" from "holding nothing and blocked on every
	// need"; the sentence must not render the second as the first.
	// Scar: dispatch-reserve-holding-partial
	CauseReserveHolding QueueCause = "reserve-holding"
	// CauseHoldingForOutside — the complex reserve holds a pickup at a position
	// its cell depends on, for the carrier there: one is coming to the vacant
	// position, the one standing there is named by a live move taking it away,
	// or the leg cannot take it and Core has said why it stays
	// (reserveHoldingForOutside). Rendered as waiting_for_outside.
	CauseHoldingForOutside QueueCause = "holding-for-outside"
	// CauseComplexSlotReserve — the multi-slot reserve did not complete. Its
	// value moved from "slot-reserve", one character from
	// CauseStoreSlotContended's "slot-reserved"; an old "slot-reserve" row is
	// this cause.
	CauseComplexSlotReserve QueueCause = "complex-slot-reserve"
	// CauseDropoffCapacity — a concrete storage dropoff is full or has inbound
	// traffic committed to it. A legacy value with no writer: the complex
	// capacity arms now write the fine cause CheckDropoffCapacity computes
	// (dropoff-occupied, dropoff-inflight, ngrp-full, capacity-check-failed),
	// each with its own releaser. It stays declared, with its releaser row,
	// because rows written before the split carry it; new code does not write
	// it.
	CauseDropoffCapacity QueueCause = "dropoff-capacity"
	// CauseSwapHold — a coordinated leg is waiting on the other half of its
	// pair: Core has not received the partner's order yet, or the partner is
	// digging its own bin out (partnerSentence says which). A pair blocked on a
	// missing slot, bin or lane parks both rows under that thing's cause
	// instead (parkPair). A partner Core refused is not a wait: its row will
	// never exist, so the leg fails (failForRefusedPartner).
	CauseSwapHold QueueCause = "swap-hold"

	// CauseContainmentCapacity — quality containment wants this order diverted
	// to its claim's containment destination, and that node is full (occupied,
	// or has inbound already committed). The order parks rather than delivering
	// to FG: a contained payload must not reach the FG drop zone because its
	// containment area ran out of room — fail-closed is the whole point of the
	// divert. Releaser: a containment move completing or a release clearing a
	// position at the containment node.
	CauseContainmentCapacity QueueCause = "containment-capacity"

	// CauseContainmentMember — quality containment wants this order diverted,
	// and the claim's containment destination is a member of a node group (a
	// lane slot, or another child of a group). The group picks the spot, so a
	// carrier sent to the member may land at another one, outside the arrival
	// hold. The order parks: it is not sent to the member, and a contained part
	// does not go on to FG. Releaser: the claim naming the group or a node in no
	// group, or containment being lifted.
	CauseContainmentMember QueueCause = "containment-member"

	// ── The finder's tiers (source_finder.go) ─────────────────────────────
	//
	// Each is the same wait, no material of the wanted shape in the scope the
	// tier searched; the tier is the whole distinction, so the tags stay apart
	// rather than collapse to "no material". SourceResult.QueueCause is
	// QueueCause-typed, which is what makes them enumerable.

	// CauseFinderNodeEmpty — the named source node holds nothing usable.
	CauseFinderNodeEmpty QueueCause = "finder-node-empty"
	// CauseFinderGroupEmpty — no child of the source node group holds one.
	CauseFinderGroupEmpty QueueCause = "finder-group-empty"
	// CauseFinderPoolEmpty — a dedicated loader's pool is dry.
	CauseFinderPoolEmpty QueueCause = "finder-pool-empty"
	// CauseFinderPlantEmpty — the widest search found nothing anywhere.
	CauseFinderPlantEmpty QueueCause = "finder-plant-empty"
	// CauseFinderNoFullCarrier — carriers exist but none is full.
	CauseFinderNoFullCarrier QueueCause = "finder-no-full-carrier"
	// CauseFinderAccessibilityUnreadable — a candidate's reachability could not be
	// read, so the finder declined to answer rather than guessing. The finder's
	// member of the undetermined family.
	CauseFinderAccessibilityUnreadable QueueCause = "finder-accessibility-unreadable"
	// CauseNGRPAtLevel — a kanban is holding what it was told to hold,
	// so it will not take another carrier of this type.
	//
	// NOT CauseNGRPFull, which says every position is physically occupied. This
	// group has empty positions and they are spoken for by a number somebody
	// configured — an operator who read "full" would go and look at a group with
	// space in it. The two clear on different things too: full clears when a
	// carrier leaves, this clears when a carrier leaves OR when somebody raises
	// the level.
	CauseNGRPAtLevel QueueCause = "ngrp-at-level"
	// CauseGroupHoldsEmptiesOnly — a store carrying a payload named a group
	// that declares a level, which makes it a kanban. Unlike CauseNGRPAtLevel
	// and CauseNGRPFull, nothing the group does clears it: the refusal is about
	// what this carrier is. Somebody names an overflow destination, or the
	// carrier is aimed elsewhere. The operator's CLEAR should close the race
	// that aims labelled carriers into a lineside kanban, so a row carrying it
	// is a lead, not routine backpressure.
	CauseGroupHoldsEmptiesOnly QueueCause = "group-holds-empties-only"
	// CauseFinderGroupFenced — the need named a strict kanban it is not
	// supported at: the group holds carriers, and they are not this asker's.
	// A disposition, not a filter: a plant-wide scan says nothing about a
	// fenced group's carriers, but a need that named the group is told "not
	// yours" rather than "empty", which would send an operator looking for
	// material standing right there. It does not widen to the plant-wide scan.
	// Scar: dispatch-fenced-need-does-not-widen
	CauseFinderGroupFenced QueueCause = "finder-group-fenced"
	// CauseFinderSourceUnreadable — an empty or full search did not run: the
	// query errored, and Core does not know whether material is there. The
	// store answers sql.ErrNoRows for none found and a wrapped error otherwise;
	// a call site that reads `err != nil || bin == nil` as one condition turns
	// an outage into a shortage. It sits in the undetermined family with
	// CauseLoaderSourceUnreadable and CauseFinderAccessibilityUnreadable.
	// PIN: TestUnreadableSearch_ParksRatherThanAnswering
	CauseFinderSourceUnreadable QueueCause = "finder-source-unreadable"
	// CauseFinderSourceMissing — the need named a source node that does not
	// exist: deleted or renamed since a loader's or claim's inbound source was
	// saved, or typed wrong on an order door that does not check it. A
	// configuration wait, not a failed read: a person re-creates the node or
	// changes the source. It does not widen to the plant-wide scan, for the
	// reason CauseFinderGroupFenced gives.
	CauseFinderSourceMissing QueueCause = "finder-source-missing"
	// CauseFinderNoEmptyOfType — the group has empties, none of the TYPE a loader
	// declared. It waits rather than taking another: "a declared mix that is
	// abandoned when inconvenient is not a mix".
	CauseFinderNoEmptyOfType QueueCause = "finder-no-empty-of-type"
	// CauseFinderCarrierRefused — the named source node holds the part, but only
	// on carriers the part may not ride (payload_bin_types), so the carrier rule
	// passes every one of them by. A person wait: somebody moves the carrier
	// off the node, relabels or clears it, or adds its type to the part's
	// carriers. Under finder-node-empty a reader would look for material at a
	// node that holds it.
	// Scar: dispatch-finder-carrier-refused
	CauseFinderCarrierRefused QueueCause = "finder-carrier-refused"
	// CauseFinderNoToteCarrier — tops & bottoms is wanted (SEND BACK's pull) for
	// a part whose carrier rule (payload_bin_types) names no tote carrier. A
	// configuration wait: a person adds a tote carrier to the part's carriers,
	// or the pull is cancelled.
	CauseFinderNoToteCarrier QueueCause = "finder-no-tote-carrier"

	// ── Dropoff capacity (capacity.go) ────────────────────────────────────
	// CapacityBlock.Cause carries one of these.

	// CauseDropoffOccupied — the destination already holds a bin.
	CauseDropoffOccupied QueueCause = "dropoff-occupied"
	// CauseDropoffInflight — another order is already inbound to it.
	CauseDropoffInflight QueueCause = "dropoff-inflight"
	// CauseNGRPFull — every child of the destination group is spoken for.
	CauseNGRPFull QueueCause = "ngrp-full"
	// CauseCapacityCheckFailed — the capacity read failed; undetermined, not full.
	CauseCapacityCheckFailed QueueCause = "capacity-check-failed"
)

// Unread reports whether c says no fact about the plant: a read or a write of
// Core's own failed, and the wait ends when the database answers. One sentence
// says it for all of them (waitSentence); the cause still names what was not read.
func (c QueueCause) Unread() bool {
	switch c {
	case CauseLaneHeldUnreadable, CauseLaneAcquireError, CauseAdmissionError:
		return true
	}
	return plan.Cause(c).Unread()
}

// waitsOnOthersCarts reports whether c is a dig refused because the carts in
// front of its target are other orders' to collect: hard-claimed by an order
// carrying them out, or promised to a demand that outranks the dig. No dig is
// planned for such a wait (withCartsInFront). It groups the two and chooses
// between them nowhere; digBlockerCause does that.
func (c QueueCause) waitsOnOthersCarts() bool {
	return c == CauseDigBlockerClaimed || c == CauseDigBlockerPromised
}
