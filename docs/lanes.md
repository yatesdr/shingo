# Lanes — mouths, digs, admission and liveness

Verified against: c5e85be2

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

## Storage Logic

### Contiguous Packing

Bins in a lane are packed from the back. Occupied slots form a continuous block from the deepest position forward. No empty gaps exist between bins. New bins are placed in the deepest available empty slot.

```
Empty lane:    [ ][ ][ ][ ][ ]    Store first bin ->  [ ][ ][ ][ ][A]
                                  Store second bin -> [ ][ ][ ][B][A]
                                  Store third bin ->  [ ][ ][C][B][A]
```

Bin A is the oldest (first in, deepest position). FIFO retrieval takes A first.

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
(`bestStorageCandidate`) over each candidate's own depth: a lane node with no depth configured ranks at 0 against its
siblings, and a flat child directly under a group keeps depth 1 (`nodes.flattenOffLaneSQL`), so the arm usually ties.
Which slot inside the chosen lane is the slot query's own `ORDER BY COALESCE(n.depth, 0) DESC`
(`nodes.FindStoreSlotInLaneExcluding`). A store that packed to the wrong place went wrong at one of the two.

### Retrieve — Direct Access

When a station requests a bin of a specific payload, the group's `retrieve_algorithm` picks it:

- **FIFO** (the default) takes the globally oldest bin by `loaded_at`; if that bin is buried, it reshuffles to reach
  it.
- **COST** takes the oldest *accessible* bin, and reshuffles only when none is accessible.
- **FAVL** takes the first available unclaimed bin at an accessible depth and never reshuffles.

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

## The mouth — who may work this lane

A **mouth reservation** is the right to work a lane. One row per (lane, order),
`resource_kind='mouth'`, `node_id` = the lane, carrying a `mode` — the only kind
that uses the `mode` column:

| Mode | Meaning |
|---|---|
| `inbound` | the owner drops into the lane (its in-lane blocks are dropoffs) |
| `outbound` | the owner picks from the lane (its in-lane blocks are pickups) |
| `dig` | exclusive — the owner does both directions at once |

**The admission rule** (`admitMouth`): a `dig` excludes every other owner and is
excluded by every other owner. Any other pair is admitted only on an **exact
same-mode share**. So two inbound orders can work a lane together; an inbound and
an outbound cannot; a dig shares with nobody.

Two exemptions cut into that rule, both narrow:

- **The dig's beneficiary.** A hold taken on behalf of another order
  (`AcquireLanesFor`) ignores the beneficiary's own rows — a dig raised to rescue a
  gate-staged dweller is not refused by the dweller's own hold.
- **The mark.** An ordinary (non-dig) holder standing at one of its node group's
  wait points does not refuse an incoming dig. The row stays and keeps its other
  job ("still coming"); it stops turning away the robot that needs to work the
  corridor. Membership is group-scoped (`StagedOutside`, `dig_exclusion.go`): the
  wait points are a shared staging area in front of all the group's lanes, so
  staged at any of them is standing outside every lane in that group. The arm keys
  on where the robot is standing, never on whether the dig row is an excavation or
  a source lock.

An order holds **one mode per lane** (one row). Holding the lane in a different
mode is a refusal — except the sanctioned upgrade: an order digging the lane for
itself while holding it in a weaker mode has its row upgraded in place, because a
second row would put one owner on one lane twice. A foreign conflict is the
stronger refusal and wins regardless of which row is read first, which is why the
verdict is decided after the scan rather than inside it: deciding inside would make
the answer depend on the id ordering of unrelated orders.

The rows own the hold. It is durable state in Postgres, so it survives a Core
restart, and it is visible to every goroutine — it is not a lock in process
memory.

### `mode='dig'` does not mean "an excavation is running"

Every demand's source hold is a `dig`: a demand owns the lane it resolved onto
until the bin leaves by its mover. So a `dig` row says the lane is held
exclusively, not that an excavation is under way.

This is a **reporting** trap, not a mechanism one. A wait that says an excavation
is running when a plain retrieve is sourcing sends the next engineer looking for
a dig nobody planned. The readers that name an excavation (the lane-hold cause
classifier, and admission's refusal) read the kind off `reserved_by`, which every
writer stamps (`reservations.IsExcavation`).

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
| `gateEntryVerdict` (`lane_gate_release.go`) | a gate-staged store, at the valve and on every evaluator pass | nothing |
| `laneGateRetrieveCause` (`lane_gate_release.go`) | a gate-staged retrieve | nothing |
| `advanceCompound` (`compound.go`) | a reshuffle leg, against its source and destination | nothing |
| `dwellDestination` (`dig_dwell.go`) | a dig's dwell leg, against its destination | nothing |
| `tradeLegSendable` (`clear_home.go`) | an unsent clear-home trade leg, asked what its turn will ask | nothing |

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
| Not in a lane another dig or demand holds (right of way: `ListChildNodesUnlocked`) | a dig that cannot count dig-free parking never starts, so it holds nothing another dig waits on | `TestDig_NeverParksIntoALaneAnotherDigIsHolding`, `TestCrossFlow_TwoDigsOneLane_ANeverStarts` |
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

**Not** when the compound terminates. It drops when the **last blocker leaves the
lane**, and the corridor is then handed to the order collecting the uncovered bin
(tagged `ByDigHandoff`) rather than released into open contention.

The two obvious alternatives are both wrong:

- **Release at completion** re-buries the target. The slots the dig has just
  emptied are the cheapest parking candidates in the group, so the traffic the
  excavation was run to get ahead of fills them straight back in.
- **Hold until the target is collected** makes a finished order that never
  terminates — a third non-terminal state, invisible to every stall checker,
  holding a corridor on behalf of a demand it has no way to ask about.

Two nuances in the handoff: the last blocker leaving can trigger a
*self-handoff* — the lane handed to the dig's own order, no change of hands
(`handOffDugLane` gate 2) — and a holder that already collected releases
outright (gate 3). The holder counts as part of the population it would
otherwise be blocked by (`dig_lock_release.go`), so a lone dig never deadlocks
on its own shadow.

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
**mark**. `laneWaitPoints` resolves it: the lane's own `lane_gate_point`
(`PropLaneGatePoint`), a legacy key that wins when set, else the group's
`group_wait_points` (`PropGroupWaitPoints`). The store refuses a lane whose group
has no waiting spot (`ErrLaneUnmarked`, `shingo-core/store/nodes/marks.go`), and
`gateTargetForLane` reports one it finds as a breach. One fact, set by the person
who knows the aisle, and the thing they set *is* the thing that makes it true.

The mark buys two things:

- **The wait** — where a robot stands while Core decides whether it may enter.
- **The oracle** — the dropoff slot is chosen at release (`releaseStoreCandidate`,
  through `plan.Planner.ChooseDrop`: across the whole group for a group-stamped
  drop, in its own lane otherwise), so it fits the lane as it is when the robot
  arrives. When a gated dropoff is refused or stale, release re-resolves it — to
  the lane's mark first, then to a sibling lane in the same group. A slot bound at
  dispatch instead goes stale on the drive: the robot arrives at a lane that has
  changed, and the outcomes are `dropoff-occupied` and the air bubble.

Collision safety does not live on the mark. The physical questions (is a foreign
dig holding this lane, is a robot inside it, is the target reachable) are asked on
every lane-entry path unconditionally, and occupancy rows are written
unconditionally. Enablement is per lane and incremental: placing a mark gates a
lane, clearing it is the rollback, and robots already dwelling complete under the
old rules. There is no global switch, and gate release has no timer.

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
