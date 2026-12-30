# Queue releasers

Verified against: 06dfde0c

Why an order is waiting, and what will end it. A queued order is one instance
of a **machine-owned wait**, and every such wait has to declare how it ends.
This page is that declaration: the doctrine, then the two tables Core keeps it
in, generated from `shingo-core/dispatch/queue_releasers.go`. The order statuses
around the wait are in [order-lifecycle.md](order-lifecycle.md); the floor's
place among Core's loops is in [sweeps-and-monitors.md](sweeps-and-monitors.md).

## The doctrine

Every machine-owned wait has:

1. a named **event releaser** — the thing that, when it happens, ends this wait;
2. a periodic **floor** that re-evaluates it, for when that event does not fire;
3. a **record** when the floor is what freed it, rather than the event.

It is a table rather than prose because prose cannot be asserted. A comment can
say "a dropped event costs only latency until the next firing", and every such
comment can be defensible on its own; only a table can be checked for whether a
next firing exists at all.

## Where it lives

`shingo-core/dispatch/queue_cause.go` holds the `QueueCause` constants — the
named reason an order is waiting, written on its row (`orders.queue_cause`). This
is **Core vocabulary and never crosses the wire** (the station hears the
`protocol.QueueCode` and the sentence), which is what makes the values safe to
rename in bulk but not safe to re-spell casually: they are written on rows in a
plant's orders table and are grouped by in forensic queries.

`shingo-core/dispatch/queue_releasers.go` holds two tables:

- `causeReleasers` — for each cause, the populations an order carrying it can be
  sitting in, and `what` should end the wait.
- `waitPopulations` — for each population, its owner, its re-driver, the events
  it is released by, and its floor.

Three totality tests keep them honest:

| Test | Asserts |
|---|---|
| `TestEveryQueueCauseHasAReleaser` | `causeReleasers` is total over the `QueueCause` constants |
| `TestEveryWaitPopulationHasBothPaths` | every population carries both an event set and a floor |
| `TestDeclaredReleaserEventsAreSubscribed` | the declared events are really subscribed to that population's re-driver |

## The floor-release histogram is a worklist

The floor records the cause an order was carrying when the **floor** — rather
than an event — freed it (the lane liveness floor writes a `lane_floor_release`
recovery action, `FloorReleaseAction`). `what` is the sentence that record prints: it says what
*should* have ended the wait, so the record reads as "this event did not fire"
rather than "something was slow."

So the histogram of floor releases grouped by cause is a **ranked worklist of
missing emitters**. That is the artifact an emitter hunt runs on, and it is the
main reason to look at this data at all.

## Honest entries only

A cause whose row cannot be written truthfully carries a `finding` instead of a
plausible sentence. They are the Finding column of the cause table below, and
they are not all defects.

Read the findings before trusting a histogram. Two of them say "this wait has no
event and that is fine"; a reader who assumes every cause has an event releaser
would draw the wrong conclusion from either.

## Wait populations

Each population, who owns it, the re-driver its events and its floor both call,
and the floor itself — or, for a station-owned population, why it has none.

<!-- generated: shingo-core/dispatch/queue_releasers.go waitPopulations -->

| Population | What waits there | Owner | Re-driver | Released by | Floor |
|---|---|---|---|---|---|
| `PopAcquiring` (`acquiring`) | PopAcquiring is the waiting orders (`queued`): pre-dispatch, no robot committed. | core | `fulfillment.Scanner.Trigger` — Trigger asks the worker for a pass that starts after this call. | `EventBinUpdated`, `EventOrderCompleted`, `EventOrderCancelled`, `EventOrderFailed`, `EventOrderSkipped`, `EventBlockCompleted`, `EventBinEnteredTransit` | `fulfillment.Scanner.StartPeriodicSweep` (60s) |
| `PopGateStaged` (`gate-staged`) | PopGateStaged is an order waiting at a lane wait (waitingAtLane): a robot committed to it, holding an unsealed waybill only Core can append to. | core | `Dispatcher.EvaluateGroupReleases` — EvaluateGroupReleases runs one release pass over a node group's waiters: every gate-staged order waiting at one of the group's lanes (a waiter is keyed by its group, not its lane). | `EventBlockCompleted`, `EventBinEnteredTransit`, `EventBinUpdated`, `EventOrderCompleted`, `EventOrderCancelled`, `EventOrderFailed`, `EventOrderSkipped` | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopCompoundLeg` (`compound-leg`) | PopCompoundLeg is a dig leg Core has not yet handed to the fleet (orders.AwaitingFleetSQL). | core | `Dispatcher.RedriveHeldCompoundLegs` — RedriveHeldCompoundLegs re-drives every compound parent holding a pending leg in this lane, on the same lane-clearing events as EvaluateLaneReleases. | `EventBlockCompleted`, `EventBinEnteredTransit`, `EventBinUpdated`, `EventOrderCompleted`, `EventOrderCancelled`, `EventOrderFailed`, `EventOrderSkipped` | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopCompoundParent` (`compound-parent`) | PopCompoundParent is a compound parent sitting in `reshuffling` while its children run. | core | `Dispatcher.AdvanceCompoundOrder` — AdvanceCompoundOrder dispatches the next child of a compound not yet handed to the fleet (GetNextChildOrder: orders.AwaitingFleetSQL, not `pending`). | `EventOrderCompleted`, `EventOrderCancelled`, `EventOrderFailed`, `EventOrderSkipped` | `ReconciliationService.AdvanceStuckReshuffleParents` (all children terminal, reconcile interval) + `Dispatcher.SweepStalledChapters` (a leg still open, 60s) |
| `PopVacateHeld` (`vacate-held`) | PopVacateHeld is an order parked at a wait Core releases on the vacate fact (coreOwnsWait): a station wait whose release Core took and holds on a stamp until a named bin leaves a named node, or a stored vacate wait on a plan Core authors (a robot is committed), or a home clear's partial move Core holds before dispatch on the same fact (clear_home.go, clearDropHeld: no robot is sent until the home's carrier is lifted). | core | `Dispatcher.RedriveVacateOnLift` — RedriveVacateOnLift is EventBinEnteredTransit's re-drive: binID was lifted by orderID's pickup. | `EventBinEnteredTransit`, `EventOrderCompleted`, `EventOrderCancelled`, `EventOrderFailed`, `EventOrderSkipped` | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopTurnHeld` (`turn-held`) | PopTurnHeld is an order parked at a wait the table turn releases (table_turn_hold.go): a turn wait Core inserted in front of a lift or a set-down, or a station wait whose release Core took before the robot's jack table was turned. | core | `Dispatcher.RedriveTableTurns` — RedriveTableTurns is the table turn's re-driver (PopTurnHeld). | StatusStaged, `EventRobotsUpdated` | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopReleaseUnsettled` (`release-unsettled`) | PopReleaseUnsettled is an order parked at a station wait whose release Core took and sent, where the fleet did not answer whether it took the segment: the wait carries the settle mark (settle_hold.go). | core | `Dispatcher.RedriveUnsettledReleases` — RedriveUnsettledReleases is PopReleaseUnsettled's re-driver, for one order (the staged hook, when the robot reports parked) or for every order whose plan carries a settle mark (0, the floor). | StatusStaged | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopRedirectHeld` (`redirect-held`) | PopRedirectHeld is an order whose robot Core is sending home from a station wait (redirect_home.go): the wait carries the redirect mark and Core holds the send of the new rest as it holds a station's release, for five minutes from the act; then the order is cancelled and the recovery takes its bins. | core | `Dispatcher.RedriveRedirects` — RedriveRedirects is PopRedirectHeld's re-driver, for one order (the staged hook) or for every order whose plan carries a redirect mark (0, the floor). | StatusStaged | `Dispatcher.SweepLaneWaiters` (60s) |
| `PopStationWait` (`station-wait`) | PopStationWait is an order `staged` at a wait the STATION owns — the swap choreography's own gates, WaitKindStation. | station | `Dispatcher.HandleOrderRelease` (station-initiated) — HandleOrderRelease processes a release request for a staged (dwelling) order. | `protocol.TypeOrderRelease` (from the station) | none: the precondition is a fact only the station can observe — the line has cleared, the tooling is done, the operator is ready. |

<!-- /generated -->

## Causes

Each cause, the value written on the order row (`queue_cause`), the populations
an order carrying it can sit in, what ends the wait (`what`, the sentence the
floor's record prints), and the finding's first sentence where the row has one.

<!-- generated: shingo-core/dispatch/queue_releasers.go causeReleasers -->

| Cause | Value | Waits in | What ends it | Finding |
|---|---|---|---|---|
| `CauseLaneDeeperPending` | `lane-deeper-pending` | `acquiring`, `gate-staged` | the deeper cross-origin store PLACES its bin, or (never dispatched) gives up its slot row there: a re-made choice that moved, or a park (wakeLanesOfSlots) |  |
| `CauseLaneGroupActive` | `lane-group-active` | `acquiring`, `gate-staged` | the active cross-origin group finishes with the lane |  |
| `CauseLaneDigActive` | `lane-dig-active` | `acquiring`, `gate-staged`, `compound-leg` | the dig holding this lane has nothing left in it: its blockers are out and its order (named on the row) has collected its bin, ended, or resolved onto a bin elsewhere; the row is dropped at that exit or the floor's next sweep, and the lane re-evaluated |  |
| `CauseLaneTargetBuried` | `lane-target-buried` | `acquiring`, `gate-staged`, `compound-leg` | the bin in front is moved — by a dig, or by whoever claimed it carrying it out |  |
| `CauseLaneHeldDig` | `lane-held-dig` | `acquiring` | the dig holding the mouth releases it |  |
| `CauseDugLaneHeld` | `dug-lane-held` | `acquiring` | this order is sent (its acquire dispatches it), ends, or resolves onto a bin elsewhere, which drops the dig row at the next sweep |  |
| `CauseLaneHeldSource` | `lane-held-source` | `acquiring`, `gate-staged`, `compound-leg` | each holding order's robot lifts its bin and leaves the lane (an in-lane move's sets its bin down), or that order ends; each drop re-evaluates the lane, and the last one lets this order in |  |
| `CauseLaneHeldTraffic` | `lane-held-traffic` | `acquiring` | the different-mode holder releases its mouth row (placement, pickout, or terminal) |  |
| `CauseLaneHeldUnreadable` | `lane-held-unreadable` | `acquiring` | the lane becomes readable — this is an absence of an answer, not a busy lane |  |
| `CauseLaneOccupied` | `lane-occupied` | `acquiring`, `gate-staged`, `compound-leg` | the robot inside the lane places or picks, releasing its occupancy row |  |
| `CauseLaneLocked` | `lane-locked` | `acquiring` | the excavation holding the lane finishes and drops its dig row | Only an excavation writes a dig row: an order's source hold, a pull's or an in-lane move's, is the shared outbound row, which this park does not read. |
| `CauseBinLockRace` | `lock-race` | `acquiring` | immediate — the winner of the bin race proceeds and this order re-plans on the next scan |  |
| `CauseIntakeBuried` | `intake-buried` | `acquiring` | the dig planned for this burial completes and the parent re-resolves |  |
| `CauseReshuffleCongestion` | `reshuffle-congestion` | `acquiring` | whatever the more specific arms would have named — this is the unmapped fallback |  |
| `CauseDigLegTurn` | `dig-leg-turn` | `compound-leg` | the dig's earlier leg ends and the chapter advances to this one |  |
| `CauseNoShuffleSlot` | `no-shuffle-slot` | `acquiring`, `gate-staged` | any order anywhere in the group releases a slot; in a group whose only storage is one lane no slot can take a blocker, so the bins in front of the wanted one leaving ends it |  |
| `CauseDigBlockerClaimed` | `dig-blocker-claimed` | `acquiring`, `gate-staged` | the order holding the blocker finishes carrying it out of the lane — or, if that order has already ended, the reconciliation sweep releases the claim it left behind |  |
| `CauseDigBlockerPromised` | `dig-blocker-promised` | `acquiring`, `gate-staged` | the demand holding the promise takes its bin (pickup → \_TRANSIT, arrival clears the hold) or ends — and, when it instead re-sources away from the bin, the periodic floor, because a holder abandoning a promise emits nothing anyone listens for |  |
| `CauseDigBlockerHeldAtStation` | `dig-blocker-held-at-station` | `acquiring` | the holder's station releases it, and its robot lifts the bin (pickup → \_TRANSIT, a bin event the scanner listens on); or the holder ends and its claim is released |  |
| `CauseSlotTaken` | `slot-taken` | `acquiring` | the holder's next scanner pass, on which it re-resolves its destination elsewhere in the group; the periodic floor if that pass is missed |  |
| `CauseCartLocked` | `cart-locked` | `acquiring` | the lock comes off the order's cart: the window's PUSH or its dwell for a hold, a person's unlock for any other; each emits the bin update the scanner wakes on |  |
| `CausePressWaits` | `press-waits` | `acquiring` | Core closes the press: its door's write to the cart wakes the scanner, and a press refused, given up or named no longer lets the trip go on the next periodic sweep; for a LOAD Core gave up, the next press on the cart or another load of it; for any other kind, three heartbeats of the station's silence, or its removal |  |
| `CauseBinTaken` | `bin-taken` | `acquiring` | the scan pass the bin-move door runs after the taking move's acquire, on which the un-pointed holder re-finds through the finder; the periodic floor if that pass is missed |  |
| `CauseDigBlockerStopped` | `dig-blocker-order-stopped` | `gate-staged` | an engineer resolves the stopped order named in the wait — it moves, it is cancelled, or its claim is released — and the next lane pass plans the dig it was blocking. Core does NOT resolve it automatically: an order stopped without terminating is a config fault or a breakdown, and dissolving it would be the machine guessing at something it cannot classify |  |
| `CauseDigBlockerWaitsOnThisDig` | `dig-blocker-waits-on-this-dig` | `gate-staged` | the deadlock is broken by hand: this dig's lane is released so the order holding the blocker can reach it, after which the blocker leaves and the dig re-plans. Do NOT go looking for a fault in the holding order — it is refused on THIS dig's own lane lock and is behaving correctly. Core does not break the cycle itself: automatic dissolve is refused for this family |  |
| `CauseStagedOwnDig` | `staged-own-dig` | `gate-staged` | the order's OWN dig children finish — the chapter closes and runs the group's pass, which releases the robot standing at the mark as it releases any waiter (a store's drop re-chosen as the group stands, a retrieve's pickup re-bound; no queue round-trip) |  |
| `CauseStagedDigFailed` | `staged-dig-failed` | `gate-staged` | Core re-asks the lane — on the next lane event or the 60s lane floor — and either raises a replacement dig chapter (the lane is still walled) or appends the tail where the robot stands (the lane is clear and the resume is the splice-append) |  |
| `CauseChapterLegInFlight` | `chapter-leg-in-flight` | `compound-parent`, `gate-staged` | the open leg's mission terminates — the fleet reports it delivered, failed or cancelled — and the chapter's terminal arm returns the demand |  |
| `CauseEpisodeAlreadyDigging` | `episode-already-digging` | `acquiring` | the excavation already running for this demand finishes — its terminal event re-drives the scanner, which re-resolves this demand against a lane that is now open, or raises the next dig if one is still needed |  |
| `CauseDigHoldsParking` | `dig-holds-parking` | `acquiring`, `gate-staged` | the dig holding the parking lane releases it — at its last blocker's exit (flip 2, or for a service dig when the bin it uncovered is collected) or at its teardown; both re-evaluate the lane they free, and dwellers whose parking pool that lane is in are woken |  |
| `CauseDemandHoldsParking` | `demand-holds-parking` | `acquiring`, `gate-staged` | the demand holding the parking lane finishes sourcing from it — its robot carries the bin out, or the demand ends; either way its hold is dropped, the lane it frees is re-evaluated, and dwellers whose parking pool that lane is in are woken |  |
| `CauseGateRebindUnavailable` | `gate-rebind-unavailable` | `gate-staged` | a slot in the lane frees, so the dweller's bin has somewhere to re-bind to |  |
| `CauseGatePickupElsewhere` | `gate-pickup-elsewhere` | `gate-staged` | the bin returns to this lane, or the release re-binds the pickup against where it actually sits — the wait is about the PLANT, not about a failed read |  |
| `CauseVacateWaitingLift` | `vacate-waiting-lift` | `vacate-held` | the stamped bin is lifted off the node — the lifter's pickup block (EventBinEnteredTransit), read back from bins.last_lift_at — or the lifter ends moot (skipped, the death rule's moot), or a cancel. Core's engineer release asks the vacate re-driver and forces nothing |  |
| `CauseTableTurning` | `table-turning` | `turn-held` | the robot's table reads the node's angle (the robot poll, after Core's turn) and Core appends the lift, or the node's angle is cleared (the turn is moot and Core appends), or a cancel |  |
| `CauseTableTurnBlocked` | `table-turn-blocked` | `turn-held` | the robot's next status change shows it free to turn — e-stop released, control back with the fleet manager, the jack as the turn needs it — and Core sends the turn; or the node's angle is cleared, or a cancel |  |
| `CauseTableTurnFailed` | `table-turn-failed` | `turn-held` | a person: a cancel, or clearing the node's angle (which appends). Core stopped sending after three turns and raised an alarm naming the node; it still appends if the table comes to read the angle. Nothing forces the lift past the table: Core's engineer release asks the turn's re-driver, which appends only on that reading |  |
| `CauseTurnLoadSequence` | `turn-load-sequence` | `acquiring` | a person: the payload's advanced load sequence is removed, or the node's turn angle is cleared — then the scanner's next pass dispatches it. Nothing arriving clears it |  |
| `CauseVacateLifterGone` | `vacate-lifter-gone` | `vacate-held` | for a swap pair, the death rule cancels this leg (HandleSwapPeerTerminal), or a cancel; for a home clear's partial move, the clear's re-run (Dispatcher.RerunClears: on an order's end and on the vacate floor's tick, keyed on the empty standing on the home held by nobody) chooses again — a pull takes the empty or a buffer spot does, and the move waits on that lift — or ends the job |  |
| `CauseStationWait` | `station-wait` | `station-wait` | the STATION releases it — the line clears, the tooling finishes, an operator presses Release. Core does not advance this one and must not: the precondition is a fact only the station can observe, so a floor here would send a robot into a working cell. A row standing under this cause for a long time is a DWELL to surface to a human, not a wait to re-drive; Core's engineer release refuses it, so a cancel is the way out without the station |  |
| `CauseSwapPartnerFinished` | `swap-partner-finished` | `station-wait` | the STATION releases it, exactly as for station-wait — but unlike an ordinary station wait, nothing further is COMING: this leg's swap partner already ran its half and confirmed, so no second robot will arrive and no line will clear. A pair RELEASE the operator pressed before this leg got here is kept on the row as the Edge's release intent and goes once the leg is moving: Core posts the blocks past the wait to the order, and the robot goes to its wait and drives in. A row standing under this cause with an intent was held by the Edge when it fired (the position's panel says why); with none, a person presses the leg's own RELEASE, or cancels it (Core's engineer release refuses a station wait). Core does not advance it and must not — a station wait is never floored, and a partner that finished does not change whose fact the precondition is. A row standing under THIS cause is a dwell to surface immediately rather than a wait to wonder about |  |
| `CauseGateReleaseFailed` | `gate-release-failed` | `gate-staged` | whatever the release tripped on clears — most often a slot in the lane frees so the re-bind has somewhere to land; the order stayed a candidate and the next pass retries |  |
| `CauseGateAppendFailed` | `gate-append-failed` | `gate-staged` | the fleet accepts the tail append on a later pass — a robot-system condition, not a lane one |  |
| `CauseSegmentUnsettled` | `segment-unsettled` | `gate-staged`, `release-unsettled`, `redirect-held` | a later ask's read of the fleet: the next append's own compare, the robot reporting at a wait, a held station release's or a redirect's re-driver, or boot — held as sent, the row advances; held none, the order is released again (a held station release or a redirect once its failed call is 70 s old; when nothing settled five minutes from the press a station release is handed back to the station, release-handed-back, and a redirected order is cancelled for the recovery); held in part, segment-disagrees |  |
| `CauseSegmentDisagrees` | `segment-disagrees` | `gate-staged`, `station-wait` | a person: the fleet holds the order's block ids at other locations than Core's plan, or part of the segment at an ask after the failed one, so Core neither advances nor re-sends; cancel the order or put the plan back. At a station wait the station was refused and told, and its next release is settled the same way before anything is sent |  |
| `CauseReleaseHandedBack` | `release-handed-back` | `station-wait` | a person: the station's release went to the robot system, which did not say within five minutes of the press whether it took it, so Core stopped asking, sent nothing twice, and handed the release back with a sentence. The station releases again, which settles against the fleet before it sends anything, or cancels; Core does not advance a station wait |  |
| `CauseLaneAcquireError` | `lane-acquire-error` | `acquiring` | the mouth read succeeds — Core declining to answer, not a busy lane |  |
| `CauseAdmissionError` | `admission-error` | `gate-staged`, `compound-leg` | the read Core needed succeeds — an undetermined answer, not a busy lane |  |
| `CauseReadFailed` | `read-failed` | `acquiring`, `compound-leg` | the database answers again |  |
| `CauseHeldBinMissing` | `held-bin-missing` | `acquiring` | — | NO EVENT RELEASES THIS, and that is correct rather than a gap: the order reached the held-bin path naming no bin, which the routing into that path makes impossible, so it is a construction bug and not a wait. |
| `CauseLoaderSourceUnreadable` | `loader-source-unreadable` | `acquiring` | the loader pool becomes readable — says nothing about whether material is there |  |
| `CauseNGRPAtLevel` | `ngrp-at-level` | `acquiring`, `compound-leg` | a carrier LEAVES the group — or somebody raises the level — or, with an overflow named, a slot frees there and the next pass sends the order to it (at admission or once parked). The second is the one an operator can act on | IT CLEARS ON TWO DIFFERENT THINGS, which is why it is not CauseNGRPFull. |
| `CauseGroupHoldsEmptiesOnly` | `group-holds-empties-only` | `acquiring`, `compound-leg` | somebody names an overflow destination for the group, or the carrier is aimed at a group that takes payloads. NOT a carrier leaving — the group emptying changes nothing here | THE GROUP FREEING UP IS NOT THE RELEASER, which is what separates this from ngrp-at-level and ngrp-full. |
| `CauseFinderGroupFenced` | `finder-group-fenced` | `acquiring` | NOTHING IN THE MATERIAL — the group is not this asker's. Somebody adds the process to the group's supports, or turns strict sourcing off, or the claim stops naming that group | A CONFIGURATION WAIT, NOT A MATERIAL ONE, and the only one in this family. |
| `CauseFinderSourceMissing` | `finder-source-missing` | `acquiring` | NOTHING IN THE MATERIAL — the named source node does not exist. Somebody re-creates it, or changes the loader's or claim's inbound source, or the order is cancelled | A CONFIGURATION WAIT, beside finder-group-fenced. |
| `CauseFinderSourceUnreadable` | `finder-source-unreadable` | `acquiring` | the source search becomes readable — says nothing about whether material is there, because the search never ran |  |
| `CauseFleetRefusedCreate` | `fleet-error` | `acquiring`, `compound-leg` | NOTHING — no event exists; the floor is the only thing that re-asks | ABSENCE-CLASS, AND THE FLOOR IS THE ANSWER. |
| `CauseDestNodeUnresolved` | `dest-node-unresolved` | `acquiring` | the delivery node resolves — a node-graph fact, not an inventory one |  |
| `CauseStoreSlotContended` | `slot-reserved` | `acquiring` | the contended destination slot frees, or a sibling slot opens |  |
| `CauseClaimFailed` | `claim-failed` | `acquiring` | the bin frees, or the finder picks a different one on the next scan |  |
| `CauseLoaderParkNoSlot` | `loader-park-no-slot` | `acquiring` | the loader's home or one of its buffer slots frees |  |
| `CauseNGRPResolve` | `ngrp-resolve` | `acquiring` | a child of the node group frees |  |
| `CauseReserveHolding` | `reserve-holding` | `acquiring` | the rest of the reserve set becomes available |  |
| `CauseHoldingForOutside` | `holding-for-outside` | `acquiring` | the carrier coming to the position lands, the move naming the carrier there lifts it, or a person moves the carrier Core has said it cannot |  |
| `CauseComplexSlotReserve` | `complex-slot-reserve` | `acquiring` | the remaining destination slots free |  |
| `CauseContainmentCapacity` | `containment-capacity` | `acquiring` | a bin leaves the containment node — an earlier containment move completes, or a verified bin's release walks one out |  |
| `CauseContainmentMember` | `containment-member` | `acquiring` | the claim's containment destination is corrected to the group or a node in no group, or containment is lifted |  |
| `CauseDropoffCapacity` | `dropoff-capacity` | `acquiring` | the storage dropoff frees, or its committed inbound traffic lands — a pre-split row, so which of the two it was waiting for is not recoverable from the cause alone |  |
| `CauseSwapHold` | `swap-hold` | `acquiring` | the partner's order reaches Core — its intake's acquire asks this pair's leader and the two legs go together — or a partner digging its own bin out finishes and resumes through pending. If Core refuses the partner at intake instead, nothing can arrive and the wait ends in failure: this leg fails carrying the partner's reason, at the refusal or on its own first pass after it |  |
| `CauseFinderNodeEmpty` | `finder-node-empty` | `acquiring` | material of the wanted shape arrives at the named source node |  |
| `CauseFinderGroupEmpty` | `finder-group-empty` | `acquiring` | material arrives at any child of the source group |  |
| `CauseFinderPoolEmpty` | `finder-pool-empty` | `acquiring` | the dedicated loader's pool is replenished |  |
| `CauseFinderPlantEmpty` | `finder-plant-empty` | `acquiring` | material of this payload appears anywhere in the plant |  |
| `CauseFinderNoFullCarrier` | `finder-no-full-carrier` | `acquiring` | a carrier is filled — carriers exist, none of them is full |  |
| `CauseFinderNoEmptyOfType` | `finder-no-empty-of-type` | `acquiring` | an empty of the DECLARED TYPE appears; it waits rather than taking another |  |
| `CauseFinderCarrierRefused` | `finder-carrier-refused` | `acquiring` | a person acts on the carrier standing at the named node: moves it off, relabels or clears it, or adds its type to the part's carriers; or a carrier the part may ride is set down there beside it | A PERSON WAIT, NOT A MATERIAL ONE. |
| `CauseFinderNoToteCarrier` | `finder-no-tote-carrier` | `acquiring` | NOTHING IN THE MATERIAL — the part's carrier rule names no tote carrier. Somebody adds a tote carrier to the part's carriers, or the pull is cancelled | A CONFIGURATION WAIT, beside finder-source-missing. |
| `CauseFinderAccessibilityUnreadable` | `finder-accessibility-unreadable` | `acquiring` | the reachability read succeeds — the finder declining to answer, not an empty plant |  |
| `CauseDropoffOccupied` | `dropoff-occupied` | `acquiring` | the bin at the destination leaves |  |
| `CauseDropoffInflight` | `dropoff-inflight` | `acquiring` | the order already inbound to that destination places its bin, or the robot that holds one there is released |  |
| `CauseNGRPFull` | `ngrp-full` | `acquiring` | a child of the destination group frees, or a slot frees in the overflow it names |  |
| `CauseCapacityCheckFailed` | `capacity-check-failed` | `acquiring` | the capacity read succeeds — undetermined, not full |  |

<!-- /generated -->
