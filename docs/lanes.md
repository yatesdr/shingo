# Lanes — mouths, digs, admission and liveness

Verified against: 413f11ba

> As of 2026-11 no deployed plant configures LANE nodes; the mechanism is exercised by the sim plants.

**Source of truth:** `shingo-core/dispatch/` (`admission.go`, `lane_gate*.go`,
`lane_entry.go`, `lane_gate_release.go`, `lane_floor.go`, `chapter_floor.go`,
`dig_*.go`, `queue_cause.go`, `queue_releasers.go`, and `lane_lock.go`:
`LaneLock`, `TryLockFor`, `DigOwner`), `shingo-core/store/reservations/`
(`mouth.go`: `DigAdmissible`; `dig_exclusion.go`), and
`shingo-core/store/internal/helpers/lane_reachability.go`. This document is the
human-readable rendering; if they diverge, the code wins.

Related: [reservations.md](reservations.md), [storage-protections.md](storage-protections.md),
[queue-releasers.md](queue-releasers.md), [order-lifecycle.md](order-lifecycle.md),
[terminology.md](terminology.md).

---

## What a lane is, and why it needs any of this

A lane is a linear run of storage slots. Only the mouth is reachable — a bin at
depth 3 cannot be picked until the bins at depths 1 and 2 are moved. That single
physical fact generates every mechanism on this page:

- Two orders wanting the same lane at the same time can physically collide, so
  something must **arbitrate** the lane (the mouth reservation).
- Getting at a buried bin means moving other bins first, so there must be a way
  to **excavate** (the dig).
- An excavation is several orders that only make sense together, so there must be
  a way to **group and supersede** them (the chapter).
- Any of those can wait on something that never arrives, so every wait must
  **declare what ends it** (the releaser inventory and the floors).

## Reachability — one definition

> A slot is REACHABLE iff no occupied slot sits strictly shallower in the same
> lane.

Everything that asks it routes through `LaneBlockerPredicate`:

| Use | Call |
|---|---|
| SQL where the `ORDER BY` is part of the semantics | `ReachableSQL` / `BuriedSQL` |
| Go call sites | `nodes.BlockersInFrontOf` |

If you need to ask this question, use one of those. Another spelling is a bug
whether or not it happens to agree today.

### In turn — the finders' question beside it

> A cart is IN TURN iff every cart in front of it is being collected: hard-claimed
> by a live order sent to the fleet whose pickup of that cart is with the fleet,
> or whose only wait not passed before that pickup is its own lane wait on this
> lane.

A reachable cart is in turn. A claimant held at a station, behind another lane's
wait or behind two waits is not collecting its cart, so the cart behind it is not
in turn. The one spelling is `helpers.InTurnSQL` (`PickupWithFleetSQL` or
`WaitsOnlyAtLaneSQL` over each cart in front), and every reader that took "buried"
for "not mine to take" reads it: `FindSourceBinInLane` claims an in-turn cart,
`FindBuriedBin` and `FindOldestBuriedBin` dig only an out-of-turn one
(`OutOfTurnSQL`), and the empty finder's tier 6 asks `IsSlotInTurn`. Pinned by
`TestInTurn_ACartBehindCartsBeingCollectedIsInTurn`.

In turn decides who may be sent, never who may enter. Reachability is still the
only question admission asks before a robot is let into the lane: a pull sent for
an in-turn cart waits at the lane's waiting spot until the carts in front have
left.

## Storage Logic

### Contiguous Packing

Bins in a lane are packed from the back. Occupied slots form a continuous block from the deepest position forward. No empty gaps exist between bins. New bins are placed in the deepest available empty slot.

```
Empty lane:    [ ][ ][ ][ ][ ]    Store first bin ->  [ ][ ][ ][ ][A]
                                  Store second bin -> [ ][ ][ ][B][A]
                                  Store third bin ->  [ ][ ][C][B][A]
```

Bin A is the oldest (first in, deepest position). In a group of two or more lanes, FIFO retrieval takes A first,
digging past C and B; a group whose only storage is this lane takes C, the cart in front (Retrieve — Direct Access).

### Store Order Resolution

When a store order targets a node group, the group's `store_algorithm` chooses the lane or flat child
(`binresolver.GroupResolver.ResolveStore`; the codes are in [node-naming-standards.md](node-naming-standards.md)):

- **LKND** (the default) prefers a candidate already holding the same payload (consolidation), then the deeper
  candidate, then — only where the group enables resolve-around — a lane whose mouth is compatible now, then the
  emptiest.
- **DPTH** packs back to front regardless of payload, lanes before direct children.

Either way a lane or slot is skipped when its payload or bin type restrictions (`node_payloads`, `node_bin_types`)
refuse the incoming bin, and inside the chosen lane the slot is the deepest empty one.

Depth answers two questions in turn. Which lane or flat child takes the store is the ranker's depth arm
(`bestStorageCandidate`) over each candidate's own depth. A LANE node has no depth of its own, so lanes tie for a
put-away and go emptiest first, after a group's separate spots, which all stand at depth 1
(`nodes.flattenOffLaneSQL`). Which slot inside the chosen lane is the slot query's own
`ORDER BY COALESCE(n.depth, 0) DESC` (`nodes.FindStoreSlotInLaneExcluding`). A store that packed to the wrong place
went wrong at one of the two.

Depth is written by the layout save alone (`store.DB.WriteGroupLayout`, the group pop-up and the Nodes page's drag):
one transaction makes or removes a lane, its slots front to back at depths 1..n, and the group's waiting spots. A
node put in a group takes depth 1; put in a lane, its place. The database refuses a physical node with a parent and
no depth, and two slots of one lane at one depth, checked at commit so a reorder inside one transaction passes
(v215; `TestV215_TheDepthRulesHoldAndDownDropsThem`). The save is refused while a live order is bound to a slot it
moves (its source or delivery names the slot, or it holds a slot or a cart there), naming the orders; an order that
names only the group passes, and there is no force. A group whose only storage is one lane holds one bin type,
refused at the layout save and the bin-types save, naming the lane.

### Retrieve — Direct Access

When a station requests a bin of a specific payload, the group's `retrieve_algorithm` picks it
(`GroupResolver.retrieveRule`):

- **FIFO** (the default) takes the globally oldest bin by `loaded_at`; if that bin is buried, it reshuffles to reach
  it.
- **COST** takes the oldest *accessible* bin, and reshuffles only when none is accessible.
- **FAVL** takes the first available unclaimed bin at an accessible depth and never reshuffles.

A group whose only storage is one lane (one lane and no direct slot: the group pop-up's `oneLane`,
`scenerow.OneLane`) runs COST in FIFO's place, FIFO stored or the default. A dig never parks in the lane it digs, so
such a group has nowhere to park one; it takes the cart of the part nearest the front
(`TestOneLaneGroup_AFullPullTakesTheFrontCart`). COST and FAVL stand as stored, so a FAVL group whose part stands
behind another part's cart waits for material, and a FIFO or COST group plans a dig and waits under
`no-shuffle-slot` until the carts in front leave. The stored value is kept, and a group with two or more lanes runs
it. The group pop-up shows a one-lane group's cart order as fixed lines, under "front first": "Full carts out: From
the front of the lane.", "Putting away: To the back of the lane." and "Empty carts out: Right height, then easiest
to reach." An empty pull ranks the height it wants ahead of reach (`bins.rankedEmptyOrder`), so an empty of the
height wanted can stand behind another and wait the same way.

A pull waiting on a cart buried in a one-lane group's lane says so: "Waiting for the carts in front of P in lane X to
leave", and "this material" for P when the order names no part (`TestOneLaneGroup_ABuriedPullWaitsForTheCartsInFront`).
So does a pull in a group of any size whose dig was refused because the carts in front are other orders' to collect
(`dig-blocker-claimed`, `dig-blocker-promised`): no dig is planned for it
(`TestWriteQueueDetail_ABinBehindOthersCartsWaitsForThemWhereNoDigIsPlanned`). Both set `QueueParams.CartsInFront`,
the first in `buriedIn`, the second in `withCartsInFront`. A wait a dig is planned for or working, in a group with two
or more lanes or a direct slot, says "Rearranging lane X to reach P". Only the words differ: the cause and the park
are the same. A hand refused at its lane leg because another order holds the lane reads "Waiting for lane X —
another order is using it", in a group of any size (`HandRefusal.ParkParams`, `QueueParams.LaneInUse`;
`TestHandRefusal_ALaneConflictSaysTheLaneIsInUse`).

A bin at the front of its lane (no blocking bins) is retrieved directly and delivered to the requesting station.

### Retrieve — Reshuffle

If the chosen bin is blocked:

1. **Unbury**: park each blocking bin in another slot in the group, shallowest first
2. **Retrieve**: pick up the target bin and deliver it

There is no third step. **Blockers are never restocked** — they lie where the
unbury parked them, and a parked blocker is ordinary findable inventory where it
sits. Parking searches every child slot of the group (`findShuffleSlots`) and is
deepest-first, which is what keeps the lane packed without a restock.

```
Before:   [C][B][A]    Target: A (oldest)

Unbury:   Park C, then B, into the group's free slots
Pick:     Retrieve A -> deliver to station

After:    [ ][ ][ ]    B and C stay where they were parked
```

### Reshuffle Failure

If a leg fails mid-reshuffle the compound stalls with a leg still open. The
stalled-chapter watchdog (`Dispatcher.SweepStalledChapters`, 60s) is what notices
and acts — it classifies the stall and either re-plans the chapter or records the
residue. Recovery is not a manual lane-unlock: the hold is a reservation row keyed
to the dig, and it clears on the same rule as any other dig.

### Flagged Bins in Lanes

Flagged bins occupy slots and block like any other bin, and stores can occur in
front of them. They are never sourced: sourcing reads the status allow-list
(`SourceableStatusSQL`: `available` and `staged` only), so `flagged`,
`maintenance` and `retired` are refused. A dig that has to move one parks it like
any other blocker.

### Sizing a group for headroom

**Size it for headroom, not just for capacity.** A group needs at least one full
lane's worth of slots free, because that is where a dig puts its blockers. A group
filled to the brim cannot conduct an excavation at all — the blockers have nowhere
to stand — and every dig admitted against it is a dig that will park.

The deepest single dig needs one free slot per blocker in front of its target (up
to the deepest lane's depth less one). That sizes one dig; it does not give the
group headroom, and the two are different numbers. A group sized only to it can
still be packed tight enough that digs contend with each other for somewhere to
put blockers.

The related rule for the bins themselves: a partially filled lane should be packed
from the back, empties contiguous at the mouth. A hole behind a bin is a slot no
robot can reach and no dig can create room in.

### A kanban in a lane

A kanban holds its level in its positions, its lanes' slots, or both. A slot of a
kanban is every physical node below it (`nodetree.SlotsBelow`): the door, the
picture, the above-pool exception, the card's room, the holds-bins guards and the
level check all read that one spelling.

- The level counts every empty in the lane, the buried ones included
  (`TestKanbanLane_TheLevelCountsEveryEmptyInTheLane`).
- The surplus arm sends a cart a robot can lift now before an older one behind it
  (`TestKanbanLane_TheSurplusOrder`).
- A one-lane group never digs: the lane being dug is never the parking, and with one
  type nothing of the type stands behind another (`TestPin_OneLaneGroup_NoDigIsProposed`).
- A group whose only storage is one lane holds one bin type (the layout save and the
  bin-types save refuse a second, naming the lane).

## The mouth — who may work this lane

A **mouth reservation** is the right to work a lane. One row per (lane, order),
`resource_kind='mouth'`, `node_id` = the lane, carrying a `mode` — the only kind
that uses the `mode` column:

| Mode | Meaning |
|---|---|
| `inbound` | the owner drops into the lane (its in-lane blocks are dropoffs) |
| `outbound` | the owner picks from the lane (its in-lane blocks are pickups) |
| `dig` | exclusive — an excavation working the lane, the only order that writes one |

**The admission rule** (`admitMouth`): a `dig` excludes every other owner and is
excluded by every other owner. Any other pair is admitted only on an **exact
same-mode share**. So two inbound orders can work a lane together; an inbound and
an outbound cannot; a dig shares with nobody.

Two exemptions cut into that rule, both narrow:

- **The dig's beneficiary.** A hold taken on behalf of another order
  (`AcquireLanesFor`) ignores the beneficiary's own rows — a dig raised to rescue a
  gate-staged dweller is not refused by the dweller's own hold.
- **The mark.** An ordinary (non-dig) holder standing at one of its node group's
  wait points does not refuse an incoming excavation. The row stays and keeps its
  other job ("still coming"); it stops turning away the robot that needs to work
  the corridor. Membership is group-scoped (`StagedOutside`, `dig_exclusion.go`):
  the wait points are a shared staging area in front of all the group's lanes, so
  staged at any of them is standing outside every lane in that group
  (`TestDigMarkExemption_StagedDwellerDoesNotRefuseAForeignDig`). Only an
  excavation asks it (`digLaneTake`). An in-lane move needs none: it takes the
  shared hold a pull takes, so with a pull waiting at the spot it is sent and
  waits there too, the pull goes in and lifts, and the move goes after
  (`TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd`).

An order holds **one mode per lane** (one row). Holding the lane in a different
mode is a refusal — except two sanctioned cases. An order digging the lane for
itself while holding it in a weaker mode has its row upgraded in place, because a
second row would put one owner on one lane twice; and an order that already holds
the lane as `dig` and asks a weaker mode is answered by the row it has
(`TestAcquireLanesForOrder_OwnDigAdmitsTheDigOwner`). A foreign conflict is the
stronger refusal and wins regardless of which row is read first, which is why the
verdict is decided after the scan rather than inside it: deciding inside would make
the answer depend on the id ordering of unrelated orders.

The rows own the hold. It is durable state in Postgres, so it survives a Core
restart, and it is visible to every goroutine — it is not a lock in process
memory.

### A pull shares its lane; a dig does not

Every plain order's source hold is `outbound` (`resolveOrderLaneHolds`), a pull's
and an in-lane move's alike: the orders sourcing from one lane share it. It
refuses an excavation unless its holder waits at the mark. A pull's is held
until its bin leaves by its mover: the lift drops it (`ReleaseLaneHandoff`,
reached through `HandleTransitForLaneGate`) and nothing earlier does
(`TestResolveLock_ThePullsSharedHoldClearsOnThePickupAndNotBefore`). The lane
floor drops the row of a pull whose bin left with no exit event at the lane, or
that resolved onto a bin elsewhere (`sweepSourceRows`, beside `sweepDigRows`;
`TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor`).

A put-away is kept out twice, and it takes no mouth row of its own. At resolve the
burial guard counts each pull's hard claim on its cart (`storeBurialSQL`, through
`ComingForBinSQL`), so no slot in front of a cart being pulled is offered to a
store (`TestResolveLock_APutAwayIsKeptOutOfAPulledLaneByTheBurialGuard`). At entry
admission reads every other order's `outbound` source hold on the lane as keeping
a store out (`sourceHolder`), and names the lowest-numbered holder:
`lane-held-source`, "Waiting for a slot — waiting behind order #N", the words a
store read when one pull held the lane whole
(`TestAdmit_AStoreWaitsBehindAPullsSourceHold`). A pull from the lane is not kept
out by another pull's hold. So a kanban's top-up waits until every sent pull has
lifted (`TestKanbanKeeper_OneLaneKanbanTopsUpOnceEverySentPullHasLifted`).

An in-lane move (its source and its destination in one lane) is sent like any
pull: it takes the shared hold, waits at the spot, and goes in when the group's
pass lets it, in cart order (`TestInLaneMove_TheWedgeInATwoLaneGroupFinishesBoth`,
`TestInLaneMove_TheWedgeInAOneLaneGroupLetsTheMoveIn`,
`TestInLaneMove_BehindACoordinatedOrderAtTheSpotGoesAfterIt`). Its lift is not an
exit: its robot carries the cart inside the lane, so its source row and its
occupancy row both stay until it sets the cart down (`HandleTransitForLaneGate`
asks `liftStaysInLane`; the set-down releases them, and so does every end of the
order through `TerminalizeOrder`). Until then no other robot is let in and no
dig takes the lane (`TestInLaneMove_TheRobotIsInsideFromItsLiftToItsSetDown`,
`TestInLaneMove_ACancelOrAFailureInsideTheLaneLetsItGo`).

So only an excavation writes a `dig` row. One an in-lane move took before moves
held the shared row can stand across an upgrade, at most until that move ends
(see When the dig's lane claim drops): it refuses as a dig, and the wait that
names the lane's dig to a person (`digWaitFor`) asks `ExcavationOwner`, which
passes it by. Every writer still stamps `reserved_by`
(`reservations.IsExcavation`), the record of which kind of order wrote the row.
A store kept out by a source hold reads `lane-held-source`
(`sourceHolder`, above); an order refused by a foreign dig row reads
`lane-dig-active` at admission and `lane-held-dig` at a hand's lane leg
(`TestAdmit_AForeignDigRowRefusesAsADigWhateverItsTag`,
`TestClassifyLaneHoldCause_AForeignDigRowIsADig`).

### Concurrency: an advisory lock

Bins and slots get exactly-one-winner from a partial unique index. The mouth has
no such index. Its correctness comes from a **transaction-scoped advisory lock on
the lane id** (`pg_advisory_xact_lock`), taken before the lane's rows are read and
held for the acquire transaction. The durable state is the rows; the lock is only
the serializer and never outlives the transaction.

A multi-lane acquire takes its lanes in **ascending lane-id order**
(`sortedUniqueLanes`). That ordering is the deadlock-free lock order — the
mouth's equivalent of [reservations.md](reservations.md)'s slots-before-bins rule,
not a variant of it.

### Occupancy is a separate fact

An `occupancy` row says a robot is physically inside the lane right now, which is
not the same as holding the claim on the work. It is an idempotent insert keyed
on `(order_id, node_id)`: it de-dupes one order's repeat takes and says nothing
about a different order on the same node. **This row is the corridor mutex — it
arbitrates, it does not advise.** `dispatch.admit` reads `OccupantsOf` and
refuses a leg while a different order is recorded inside (`CauseLaneOccupied`),
and `TakeLaneOccupancy` returns the write's error rather than logging it — a take
that failed silently would declare an occupied corridor empty to the next entrant.

The SQL itself is permissive (no unique index on occupancy rows): at most one
inside rests on the caller's read plus the write succeeding.

**A lane is given back once the cart set down in it is recorded.** Until then the
slot reads empty, and a pull for a cart behind it would be sent in past a cart
standing in its way. So a finished dropoff block records the cart first
(`handleStoreBlockCompleted`), then calls `ReleaseLaneOccupancy`, and that release
keeps the row of a lane where the order still has a cart to record
(`store.ReleaseOccupancySetDown`;
`TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded`). Every way the order can go
from there gives the lane back:

| After the last block | What gives the lane back |
|---|---|
| the cart was recorded | the block's own release, whatever happens to the order next: finished, cancelled, failed, its robot swapped (`TestStoreBlock_TheLaneIsFreedOnceItsCartIsRecorded`) |
| Core restarted before the release | the poller reports the finished block again |
| the record could not be written, and the fleet finishes the order | the settle places the cart and releases (`releaseSettledLanes`) |
| the record could not be written, and the order is cancelled or fails | the status write, with the order's other holds (`TerminalizeOrder`) |
| the settle could not write it either | the completion net, else the order's confirm (`TestStoreBlock_ACartItCouldNotRecordKeepsTheLaneUntilTheSettle`) |

A hand the fleet refuses takes back the rows it took (`undoLaneOccupancy`): its
robot never went.

## Admission vs. ordering — the distinction to get right

These look alike in a `queue_cause` histogram and are not alike at all.

| | Question | Answered by |
|---|---|---|
| **Admission** | *May this move happen at all?* | `admission.go` |
| **Ordering** | *It could — but should somebody else go first?* | `classifyLaneEntry` (`lane_entry.go`) |

The line: **admission says the lane cannot take this move; ordering says it
could, but somebody else should go first.**

- `lane-target-buried` is **admission** — the bin physically cannot be reached.
- `lane-deeper-pending` is **ordering** — the move is perfectly safe, and doing
  it now would wall a deeper target.

The `QueueCause` constants are grouped by that split in `queue_cause.go` for
exactly this reason. If you are reading a histogram, this is the distinction that
tells you whether you have a physical problem or a scheduling one.

Admission answers lane safety only: is the lane claimable by this order, is a
robot already inside it, is the slot this order wants actually reachable. It
deliberately does **not** own the mouth acquire — `admitMouth` stays in
`store/reservations`, because its correctness is a property of running inside the
acquire transaction under the advisory lock, not a property of the function.

### Who asks admission, and who must not

`dispatch.admit` is the one place the physical questions are asked: a foreign dig
holding the lane, another order inside it, a pickup slot with bins in front of
it. Every path that can put a robot in a lane either asks it or cannot reach a
lane. Each asker declares the questions it does not ask (`admissionSkips`), and a
skip names where its path answers that question.

| Asker | The move | Skips |
|---|---|---|
| `AdmitLanesForOrder` (`lane_gate.go`) | a plain order: the scanner's fresh-bin arm (`Scanner.admitLanes`) and the held-bin hand (`HandHeld`), which the scanner's held-bin arm, carried-bin recovery and the operator bin move reach; `AcquireLanesForOrder` asks it before the mouth, and `HandleOrderRedirect` asks that for the new destination | `skipsForEntry` |
| `admitComplexLanesVerdict` (`complex_dispatch.go`) | a coordinated order's plan, step by step (`admitPlan`) | `skipsForComplexEntry` |
| `gateEntryVerdict` (`lane_gate_release.go`) | a gate-staged store, on every pass of its group, the valve's at create included | nothing |
| `laneGateRetrieveCause` (`lane_gate_release.go`) | a gate-staged retrieve | nothing |
| `advanceCompound` (`compound.go`) | a reshuffle leg, against its source and destination | nothing |
| `dwellDestination` (`dig_dwell.go`) | a dig's dwell leg, against its destination | nothing |
| `tradeLegSendable` (`clear_home.go`) | an unsent clear-home trade leg, asked what its turn will ask | nothing |
**The engineer's release asks nothing of its own.** At a lane wait, Core's
engineer release (`HardReleaseStagedOrder`, `complex_release.go`) runs the
group's pass (`runGroupPass`) and reports what it answered: the order
went, or it is still held with the pass's cause and the holder's name. It
decides nothing and books nothing, so a robot the lane's turn would hold stays
held. Pinned by `TestHardRelease_AtALaneWaitRunsTheGroupsPass` and
`TestCensus_TheLaneHasOneReleaser`.

The plain and coordinated askers declare `entryWhenGated`: their create stops at
the lane's wait point, outside the corridor, so admission admits them on every
lane and `gateEntryVerdict` or `laneGateRetrieveCause` asks every question at the
tail append.

**Cannot reach a lane.** The manual robot move (`apiRobotMoveTo`,
`www/handlers_robots.go`) refuses a lane destination, and the maintenance
call-over refuses a point that is a lane slot when the pick list is saved and
before the send (`MaintenancePointProblems`, `engine/maintenance.go`). Neither
creates an order, so neither has a refusal to park. Pinned by
`TestManualRobotMove_RefusesLaneDestinations` and
`TestFleetCreate_HasExactlyThreeDoors`.

**Must not ask, because they ask a different question:**

- The reshuffle planners (`planBuriedReshuffle` in `planning_service.go`;
  `handleComplexBurial` and `handleComplexBuriedOnReplay` in
  `complex_reshuffle.go`) ask whether they may claim the lane for a dig.
  Admission would refuse every plan: a buried retrieve is buried by
  construction, and the reachability question refuses exactly what a reshuffle
  exists to fix.
- `laneEntryCause` and `classifyLaneEntry` ask ordering: whose turn, not whether.
- The finder's post-find burial check asks find-time reachability, with its own
  `finder-*` causes and retry.
- `ListChildNodesUnlocked` drops dig-held lanes from a plan-time candidate query.
- `LaneAcceptsInbound` is a ranking hint read without the lane's lock; the mouth
  still arbitrates.

**Not decisions.** `admitMouth` is the acquisition itself; `causeForLaneHolds`
names a refusal already made; `IsSlotAccessible` and `BlockersInFrontOf` are
primitives (admission reads `BlockersInFrontOf` through `findBuriedBlockers`).

### The entry tiers

`classifyLaneEntry` walks the other orders on the lane:

| Tier | Condition | Result |
|---|---|---|
| 1 | same-origin partner | co-dispatch, never gate |
| 2 | a deeper cross-origin store is still pending | `CauseLaneDeeperPending` |
| 3 | an active cross-origin group holds the lane | `CauseLaneGroupActive` |

An order whose origin cannot be classified is treated as its own origin — so it
gets depth-gated rather than wrongly co-dispatched. Conservative on purpose.

The tiers count no order the lane's dig row keeps out: it cannot enter while the
row stands, so a store the row lets in never waits on it, and the two never wait
on each other. The stores the row lets in, the holder's own, are still ordered
deepest first among themselves. Pinned by
`TestOwnDig_TheDiggerIsNotHeldBehindAStoreItsRowExcludes`,
`TestOwnDig_TheHoldersOwnStoresGoDeeperFirst` and, through the group's pass,
`TestOwnDig_ThePassReleasesTheDiggerIntoTheChoosersSlot`.

## Digs

A **dig** is an excavation: move the blockers out of the way so a buried bin can
be reached.

- **The dig row is the admission claim; the occupancy row is the corridor
  mutex.** There is no separate lock table — the `mode='dig'` mouth row is the
  exclusive admission claim (one dig per lane, one mode per lane). But what
  serialises the lane physically — at most one bin inside — is the occupancy
  row, taken at the append. The mouth row says who may enter; the occupancy
  row is the mutex.
- **A dig dwells in the lane it is digging**, and **yields to the dig already
  there**. Two digs do not fight over one lane.
- **Every lane takes a dig row**, a depth-1 lane included.
- **A capacity group refuses what it cannot feed — at plan time, not at
  admission.** There is no admission ledger counting digs per group. When a group
  has nowhere to put blockers, planning refuses the reshuffle as transient
  congestion (`ErrNoShuffleSlot`) and retries later.
- **Blockers are never restocked.** They lie where the unbury parked them and
  become ordinary findable inventory. See [Retrieve — Reshuffle](#retrieve--reshuffle) above.

### Where a dig parks its blockers

The parking walk is `findShuffleSlots` (`reshuffle.go`). At plan time it counts:
a dig whose group cannot park every blocker, plus what running digs still owe in
legs (`plan.DigFits`), takes no lane and waits under `no-shuffle-slot`. Each
blocker's leg pencils its walk slot at the dig's birth, so no store and no later
dig spends it. At release the dwell (`dig_dwell.go`) chooses the slot the robot
actually drives to, through the same walk, passing an `exclude` set of slots
admission has already refused.

A slot is parking only when every rule below holds.

| Rule | Why | Pinned by |
|---|---|---|
| Not in a lane another dig holds (right of way: `ListChildNodesUnlocked`) | a dig that cannot count dig-free parking never starts, so it holds nothing another dig waits on | `TestDig_NeverParksIntoALaneAnotherDigIsHolding`, `TestCrossFlow_TwoDigsOneLane_ANeverStarts` |
| Not in the lane being dug | a blocker moved shallower in its own lane still walls the target | `TestNoReturnToADugLane_TheAssertionFires` |
| Not in a lane a robot is inside, nor one whose mouth another order holds (`DigAdmissible`) | refused at release, the dwell would walk to the next, shallower slot of that same lane | |
| Not in front of a hard-claimed bin (`SlotsBlockedByHardClaims`), whoever claimed it | a robot is coming to collect that bin | `TestFindShuffleSlots_WillNotWallInABinAnOrderHasResolvedOnto` |
| Not in front of an empty slot an order is driving to (`SlotsThatWouldEntombASpokenForSlot`) | a sealed empty slot stands in nobody's way, so no dig is ever raised for it | `TestFindShuffleSlots_WillNotSealAnEmptySlotSomebodyIsDrivingTo` |
| Takeable by the claim door's own test (`nodes.SlotTakeableSQL`) | a slot the walk offers and the claim refuses is offered again on every ask | |
| Not the requesting order's own destination | the retrieve the dig serves delivers there | `TestHeldBinDig_NeverParksOnTheOrdersOwnDestination` |
| A stranger's pending slot only to a dig whose demand outranks it, and only when free slots fall short | a take is explicit, never an accident | `TestC2bPin_AYoungerDigNeverTakesAnOlderWaitersSlot` |

A gated lane is parking like any other (`TestGatedDig_BlockerMayGoToAnotherGatedLane`):
with every lane marked, excluding gated lanes leaves no parking at all. Lane
slots fill deepest first.

**Each shortfall names its own releaser.** A full group (`no-shuffle-slot`), room
only inside a lane right of way removed (`dig-holds-parking` or
`demand-holds-parking`, found by re-running the walk without the filter,
`digHeldParking`), a robot inside, a held mouth and a mouth that could not be read
are different waits, and every one is transient. Only geometry is terminal: a
slot in no lane (`ErrSlotNotInLane`), a blocker on a disabled node
(`ErrBlockerAtDisabledNode`) and a slot with no name (`NamelessSlotError`).

**Right of way orders the waits, and one residual is left.** A dig planning now
excludes every lane held now, so at plan time a dig waits only on older digs.
The outbound dwell re-asks at release against a pool that has moved, so two digs
whose pools ordinary traffic eats down to each other's lanes can still wait on
each other; the standoff tripwire below reports that shape.

### The outbound dwell

A dig leg ships with no destination (`dig_dwell.go`). Its waybill is "drive to
the blocker, lift, drive to the lane's shallowest slot, wait", and Core appends
the tail when it has chosen where the blocker goes: the same unsealed create and
append the inbound gate uses, at the other end of the order. The shallowest slot
costs no motion (the robot drives through it to leave the lane) and is empty by
construction: excavation runs shallowest first, blockers are never restocked,
and the dug lane's slots are offered to nobody while the dig holds it.

What it buys is when the destination is chosen. A destination chosen at plan
time is spoken for by `delivery_node` through the whole drive into the dug lane,
and can be buried by an ordinary store before the robot arrives; choosing at
release removes that interval.

The wait is an ordinary lane wait (`WaitKindLane`) naming the dug lane, so the
dweller is a gate-staged order like any other, with the lane's evaluator, the
floor and the cause vocabulary. The release (`releaseDwellingDigLeg`) asks the
parking walk for candidates, walks them until admission admits one, claims the
slot at the moment of choice (`claimStoreSlot`, so two dwellers released under
different mutexes cannot take one slot), and chooses once: a leg that already has
a destination goes straight to the append. A refusal is a wait with a cause, and
the dweller stays where it stands. Because the dweller waits for a slot anywhere
in its group, a slot freeing in a sibling lane wakes it
(`EvaluateDwellersSharingGroupWith`).
### Does this dig fit

The verdict is asked before a dig takes a lane, lifts a bin or writes a leg (`plan.DigFits`):
`len(blockers) + own <= reachable`. `blockers` is what the dig must park; `own` is the demand's own drops into the
dug group that hold no slot there yet (`domain.OwnDrop`), counted like a blocker so the shuffles cannot spend the slot
the demand needs once the dig is done; `reachable` is the shuffle pool as dispatch's walk reads it, which passes by
every slot already on paper.

- **Room is held, not counted.** The blockers' slots are pencilled at the dig's issue, one pending slot reservation
  per blocker's leg (dispatch's `planUnbury`, `store.HoldLegTx`), so a running dig's parking is on paper and the
  walk passes it by. A dig that cannot hold a slot per blocker does not start, and the dig's hand reads the facts
  again (`plan.DigStillFits`).
- **Short is short, whatever made it short.** A pool short because its room is in a lane a robot is inside answers
  `ErrNoShuffleSlot` as a pool with no room does: the robot's exit fires the scan that asks again. The dwell, a lifted
  blocker looking for a slot, keeps the distinction, because there the robot is loaded and waiting on that exit.
- **A granted mouth is not diggable.** A lane whose mouth slot the gate has granted to another order's released
  placer, not yet landed, has a bin about to stand in front of every leg the dig would lift; the dig waits for the
  placer to land or leave. Only a slot in front of the deepest blocker counts, and only a released placer.
- **Short is a wait, not a failure.** A dig that cannot be satisfied is a capacity and configuration problem, not a
  dispatch one.

### When the dig's lane claim drops

**Not** when the dig's compound terminates, and **not** when its last blocker
leaves. The dig row is its order's from the dig's first move until that order's
bin has left the lane: the pickup's exit event drops it
(`maybeReleaseDigOnLastBlockerOut`). It also drops when the order ends (its
teardown), or when the order re-resolves onto a bin in another lane, which no
exit event reports: the lane floor's sweep over dig rows (`sweepDigRows`) asks
the same question every pass, and its sweep over a pull's `outbound` rows
(`sweepSourceRows`) asks it of those. The row stays a dig row, exclusive, and it
is what admission reads; nothing converts it to another mode. An in-lane move's
bin never leaves its lane: its lift is not an exit (`liftStaysInLane`), so a dig
row it holds on that lane goes by its end at the latest (`TerminalizeOrder`).

Releasing at the last blocker's exit re-buries the target. The slots the dig
has just emptied are the cheapest parking candidates in the group, and a robot
already sent may ignore the order's soft hold on its bin (a plan never blocks a
committed robot), so the traffic the excavation was run to get ahead of fills
them straight back in. Holding to the pickup is not a finished order that never
terminates: the row is the order's, the order is live, and its own events end
the hold.

While the lane is held for an order not yet sent:

- an order refused the lane is told who holds it (`lane-dig-active`, "waiting
  behind order #N");
- the holder says so on its own row (`dug-lane-held`) when no other wait is on
  it;
- a robot already sent that is refused the lane takes another lane of its group,
  or waits at its mark under that cause.

The holder counts as part of the population it would otherwise be blocked by
(`dig_lock_release.go`), so a lone dig never deadlocks on its own shadow.

### Where a dig may park: the burial set

`store.SlotsBlockedByHardClaims` is the set of slots in a group that a dig may not
park a blocker in, because each sits strictly in front of a bin somebody is
coming for. It shares its geometry with the store selector's burial clause
(`nodes.findStoreSlot`) through `helpers.ShallowerInSameLane`, so "in front of"
means one thing (`TestBurialExclusionOneSpelling`). The predicate on top differs,
on purpose:

- **"Coming for it" has three spellings, all in `helpers.ComingForBinSQL`:** the
  bin's hard claim; the aim (the holder's `order_bins` row whose pick step is at
  the bin's slot), which covers a demand that has resolved onto a bin and holds no
  claim yet (`TestBurialGuard_RefusesInFrontOfABinAnOrderHasResolvedOnto`); and a
  pending bin reservation held by a not-yet-sent demand that dug for it. The holder
  must be non-terminal: its rows outlive it.
- **A collector's bin is protected, a mover's is not.** A top-level order claims a
  bin to collect it where it stands; a compound leg claims one to carry it out, and
  parking in front of a bin on its way out buries nothing
  (`TestCrossFlow_TwoDigsOneLane_ANeverStarts`).
- **Only a reachable bin is protected** (`helpers.ReachableSQL`). A claimed bin that
  is itself still buried is already behind something, and protecting it would take a
  running dig's own lane out of the shuffle pool for the whole excavation.
- **The asker is not exempt.** A dig must not bury a bin its own compound claimed a
  moment ago. The store side is the other way round: it exempts the asker and
  protects any claim, since a store has no business parking in front of anything
  spoken for.
- **A plan does not block a committed robot.** For a claimant the fleet already has,
  only parties already moving count (`helpers.ComingForBinCommittedSQL`), as the
  store selector reads it (`TestBurialGuard_APlanNeverBlocksACommittedRobot`).

The dig's other refusal is `store.SlotsThatWouldEntombASpokenForSlot`: a slot whose
filling would seal an empty slot deeper in the lane that a live order is coming to
fill (`helpers.EntombsASpokenForSlotSQL`). It is owner-blind, and the store selector
has no entombment term: one there refuses the five-store burst that packs a lane
back to front.

### Who asks the dig-lock question

"Does the dig holding this lane exclude the order asking?" has one Go answer,
`domain.DigAsker.ExcludedBy`, and one SQL spelling, `reservations.DigExclusionSQL`,
rendered into every query that asks rather than written out. The asker and the
order that owns lane locks on its behalf (its compound parent) are both exempt:
in expose mode a dig's lane claim passes to the complex parent, whose own pickup
ends it, so refusing that owner would be a wedge, not a wait. Its readers:

- **admission** — `dispatch.Dispatcher.ownsDig`;
- **sourcing** — `store.DB.ListChildNodesUnlocked` (and the pass-scoped
  `store.GroupPassReads.ListChildNodesUnlocked`), which drop a lane a foreign
  dig holds;
- **dig planning** — `findShuffleSlots` in dispatch, which takes the asker;
- **empty selection** — the empty finders in `store/bins`, through
  `bins.NotForeignDugArm`;
- **the bin claim** — `reservations.Acquire`'s dig arm, the one reader that is
  not a filter. A find-time answer cannot hold: a dig can take the lane between
  the find and the claim, leaving the claimant owning the one bin the dig must
  move, in a corridor it can never enter. The acquire is the serialization
  point, so it asks against the insert's own snapshot
  (`TestAcquire_RefusesABinInsideAForeignDugLane`). A dig lock and a foreign
  claim committing at once can still miss each other; reconciliation counts
  that state (`claim_inside_foreign_dug_lane`).

Guards: `TestDigExclusionHasExactlyOneSQLSpelling` and
`TestDigOwnerComparisonHasExactlyOneSpelling` keep the spelling single;
`TestDigExclusion_GoAndSQLAgree` holds the Go answer and the SQL to one verdict
for admission and sourcing (not for planning, the finders or the claim).

### The standoff tripwire

Dig admission is supposed to make a mutual hold unreachable. `SweepMutualDigHolds`
looks for digs waiting on each other in a closed loop that cannot self-clear, and
**reports** rather than acts — a human rules the incident. It is silent at zero,
which is its normal state, so any output means a set of loaded robots is holding
itself still, and each occurrence is a defect in the usable-capacity claim rather
than a routine event.

## The gate — where an order waits

A lane is **gated** if and only if it has a point for its robots to dwell at — its
**mark**. `laneWaitPoints` resolves it from the group's `group_wait_points`
(`PropGroupWaitPoints`), the only waiting spots there are. The store refuses a lane
whose group has no waiting spot (`ErrLaneUnmarked`, `shingo-core/store/nodes/marks.go`);
a lane that reaches `gateTargetForLane` without one is answered as not gated
(`ok=false`) and reported nowhere. One fact, set by the person who knows the aisle,
and the thing they set *is* the thing that makes it true.

With a map synced, a waiting spot is refused where it is a lane's way in, on the
lane's path, closes the lane's last way out with the other spots, or names a point
the map does not hold (`scenerow` `Scene.Check`, asked by the node-setting save and the
layout save). The group pop-up's picker greys the same points with the same reasons,
each with a kind the screen sorts on (`scenerow.Candidate`: way-in, on-path,
closes-exits, or pickable where there is no reason)
(`POST /api/nodegroup/wait-spots`). With no scene synced, nothing is checked.

Which spot a lane-bound order is sent to (`waitSpotFor`, `pointFor`): the spot the
fewest other live orders are bound for, and of those the nearest the lane's way in.
An order is bound for a spot while its plan holds a lane wait there and its robot is
not yet known to be in the lane: the step after the wait is not done
(`orders.WaitSpotsBound`). A robot let in at its create still drives through its
spot, so the next order is sent to another while there is one. Nearest is the drive
from the spot to the lane's way in over the synced scene, along the rows in their
direction and never through the lane's own path (`scenerow` `Scene.DriveToWayIn`),
worked out on each create and stored nowhere. Ties, and every choice with no scene synced, go by the
group's order. No order is held back for want of a spot: with one spot, every robot
is sent to it. Pinned by `TestWaitSpot_TheFirstOrderGetsTheSpotNearestTheWayIn`.
The scene read for a tie is the whole scene, every area: `ListSceneEdges` has no
by-area form, and the group's area is not known before the read.
The group pop-up's picker ranks spots with its own route model
(`shared/scene-net.js` `sceneRoute`), which can rank a different spot first: it
does not take the lane's path out, it breaks ties by name, and in a group of
several lanes it measures to the nearest way in.

Pulls from one lane are sent together and enter one at a time, in cart order.
Each pull is sent for a cart in turn, so pull i takes the i-th cart from the mouth
and its robot waits at the spot. Entry is admission's: one robot inside at a time
(the occupancy row), and only a pull whose cart is reachable, so the pull for the
front cart goes in first and each lift lets in the next
(`TestEmptyBurst_FourPullsOneLane_AllSentInCartOrder`). A line's brings are
complex orders in every swap type (the Edge's `refillPickup`), and go the same
way: their carts are chosen in turn by the same finders, and a held cart in turn
is kept (`heldNeedUnreachable`;
`TestComplexBurst_TwoOffBringsFromOneLane_BothSentInCartOrder`). The release stays
at the lift (`HandleTransitForLaneGate`), except an in-lane move's, which stays
until its set-down: its robot is still inside.

When the order in front is cancelled or refused, nobody collects its cart, and the
waiting pull's own cart is no longer in turn. On the pass's `lane-target-buried`
refusal a pull of an empty (`liftsAnEmpty`: an empty pull, or a complex order's
Empty pickup, a produce line's bring) is re-aimed at the shallowest unclaimed cart
in front of the same kind (`reaimAtFront`, written in one transaction by
`store.ReaimHeldPickup`), and `rebindGatedPickup` points its pickup there
(`TestReaim_CancellingTheFrontOrderReaimsTheWaitingPullAtTheFrontCart`,
`TestComplexReaim_CancellingTheLeftBringReaimsTheRightAtTheFrontCart`). A full
pull (`fullPullTakes`) in a group whose only storage is that lane takes the front
cart when the cart carries its part and a fresh pull of its demand would get it
(`freshPullGets`: the finder's own answer and filter, so a partial is taken, but
not for a window that takes only fulls), however the cart came there: a cart a
later order carried in is taken too. In any other group a full pull is re-aimed
only when the front cart's newest order ended without it (cancelled or failed:
`order_bins` and the order's status, no stored value), the cart is the same kind
(`sameKindOfCart`), and the group's retrieve rule would take it over its own
(`GroupResolver.DigsForBuried`: under FIFO the front cart is no newer; COST takes
it). Either way the claims move in `store.ReaimHeldPickup`'s one transaction.
Otherwise it digs, as for carts no order ever held
(`TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup`).

The mark buys two things:

- **The wait** — where a robot stands while Core decides whether it may enter.
- **The oracle** — the dropoff slot is chosen at release (`releaseStoreCandidate`,
  through `plan.Planner.ChooseDrop`: across the whole group for a group-stamped
  drop, in its own lane otherwise), so it fits the lane as it is when the robot
  arrives. When the chosen lane's admission refuses, the release sets that lane
  aside and asks the chooser again, which offers the group's next answer; a store
  the group runs out of waits at its mark under the first refusal's cause. A slot
  bound at dispatch instead goes stale on the drive: the robot arrives at a lane that has
  changed, and the outcomes are `dropoff-occupied` and the air bubble.

Collision safety does not live on the mark. The physical questions (is a foreign
dig holding this lane, is a robot inside it, is the target reachable) are asked on
every lane-entry path unconditionally, and occupancy rows are written
unconditionally. Enablement is per group and incremental: a group's lanes are gated
once it has a waiting spot, and robots already dwelling complete under the old rules.
Clearing the spots of a group that has lanes is refused (`refuseUnmarkingAGroupWithLanes`),
so the rollback is to remove the group's lanes first (the layout save), then its spots.
There is no global switch, and gate release has no timer.

A schema rollback runs `migrate down 215` (drops the two depth rules), then
`migrate down 214`, which puts back every row v214 changed (each is in `audit_log`
as "migration v214"), both with the new binary, then installs the previous binary.

## Chapters

A **chapter** is a generation of a compound. When a plan is superseded, the old
generation is a **closed chapter** — one seam creates, and `orders.open_for_children`
makes sealedness explicit rather than inferred.

A dig's parent is the demand that caused it, an order that existed before the
excavation was thought of; there is no synthetic parent order minted to own an
excavation (a "folder"). `TestFence_NoFolderCanEverBeMinted` holds that, checked
against live source with no exceptions clause, because a rule with a carve-out is
a rule whose carve-out grows.

### The stalled-chapter watchdog

A demand wearing `reshuffling` has two ways to stall, and each has its floor:
`AdvanceStuckReshuffleParents` sweeps the half where every child is terminal, and
`SweepStalledChapters` (60s, on `laneLivenessFloorInterval`) the half where a
**leg is still open**. Unlike the lane floor, it **resolves rather than points** —
dissolve-and-re-plan is the default disposition wherever re-planning is safe. It
asks one question of a chapter that has stopped — can it be safely re-planned now?
— with three answers: dissolved and re-queued, waiting on a committed vehicle, or
unresolvable residue. Only the last owes a human anything.

## Liveness — every wait declares what ends it

The doctrine: **every machine-owned wait has (a) a named event releaser, (b) a
periodic floor that re-evaluates it, and (c) a record when the floor is what
freed it.**

It is a table rather than prose because prose cannot be asserted: a comment can
say "a dropped event costs only latency until the next firing" while nothing
checks that a next firing can exist. So the connection is data, in
`queue_releasers.go`, enforced by three totality tests:

| Test | Asserts |
|---|---|
| `TestEveryQueueCauseHasAReleaser` | `causeReleasers` is total over the `QueueCause` constants |
| `TestEveryWaitPopulationHasBothPaths` | every population carries both an event set and a floor |
| `TestDeclaredReleaserEventsAreSubscribed` | the named events are really subscribed to that population's re-driver |

**A cause whose row cannot be written truthfully carries a `finding` instead of a
plausible sentence.** Those findings are the honest record of what is broken or
deliberately absent, and they are worth reading before trusting a histogram. The
generated tables are [queue-releasers.md](queue-releasers.md)'s.

The floor records the cause an order was carrying when the floor — rather than an
event — freed it. So the histogram of floor releases grouped by cause is a
**ranked worklist of missing emitters**, which is the artifact an emitter hunt
runs on. See [sweeps-and-monitors.md](sweeps-and-monitors.md) for the passes and
their order.

---

## Where the mechanism is exercised

The lane storage of the sim plants is the `[corridor]` section of
`plants/master.yaml`, and the properties this page states (the mouth gate, the dig
walk, no air bubbles, two digs in one group) are asserted on it by
`shingo-core/cmd/seeddev` `TestLanesFamily_*`. On a running stack, `soakstat`
(`shingo-core/cmd/soakstat`) reads the lane measures and exits non-zero on a broken
invariant, and `scripts/soak-watch.sh` samples it into a journal. See
[dev-env/sim.md](dev-env/sim.md).

The scene harness (`shingo-core/fleet/simulator/scenesim`) plays a lane on its node
list alone, with no map. Its wide lane also carries the map it stands on (scene points
and edges), and the group map's reading of it (row, way in, front-to-back order, path
and the waiting-spot refusals) is asserted to agree with the lane the harness plays
(`TestScene_TheMapReadsTheLaneTheSimPlays`).

A kanban in one lane, pulled two at once, runs on the dev stack as the Kanban rig's L1
(one waiting spot) and L2 (two), on the master's `[lane-kanban]`: whether both pulls
are sent at once, enter in cart order one at a time, re-aim on a cancel, propose no dig,
and leave the keeper's top-ups until the claimed carts have lifted. See
[dev-env/kanban-rig.md](dev-env/kanban-rig.md).
