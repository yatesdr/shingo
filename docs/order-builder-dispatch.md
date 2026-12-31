# Order-Building & Source Dispatch

Verified against: 7b0260a1

**Source of truth:** `shingo-core/dispatch/builder.go`, `shingo-core/dispatch/source_finder.go`,
`shingo-core/dispatch/allocator.go`, `protocol/status.go`. This document is the
human-readable rendering; if the two diverge, the source wins.

Related: [reservations.md](reservations.md), [storage-protections.md](storage-protections.md),
[order-state-machine/transitions.md](order-state-machine/transitions.md).

---

## One SourceFinder behind both paths

Order intake (the planner) and the fulfillment scanner (the retry path) resolve
"which bin fulfills this order" through one engine, so a queued order's retry
cannot source differently from its intake (a loader-pool or group-scoped source
widening to a plant-wide scan on replay).

`shingo-core/dispatch/source_finder.go` — `type SourceFinder` — is that engine.
Both intake planning and scanner replay call it. It runs a fixed **tier
cascade** for one order + one intent and returns a closed outcome — it never
claims, transitions, or writes. The cascade, as `FindSource` documents it:

```
1. NGRP/LANE source        → resolver.Resolve, classified   (full intent)
2. dedicated-loader pool  → sourceFromDedicatedLoader        (Drain/Fill)
3. group/lane-scoped empty → FindEmptyCompatibleBinInGroup   (empty intent)
4. concrete-node candidate → ListBinsByNode    (move-shaped; a full naming a node)
5. plant-wide fallback    → FindSourceBinFIFO / FindEmptyCompatibleBin
6. post-find buried check → IsSlotAccessible                 (empty intent)
```

The **"no fall-through" edges are the load-bearing part**:

- A **move** sources node-locally (tiers 1, 2, 4) and **never** falls through to
  the plant-wide scan.
- A **scoped empty retrieve** with no scoped empty **queues** rather than
  widening plant-wide.
- An **NGRP** capacity/buried error **queues (or reshuffles) scoped** rather than
  widening.

A drift in any of those edges sends an order to the wrong source, silently (a
wrong source is not an error), so they are kept exact and the finder is shared
rather than copied. The `forbidigo` rules on the plant-wide finders
(`.golangci.yml`) keep every other caller out of tier 5.

### What a group holds

"What is in this group" has two answers, split by what is sourced. The retrieve
resolver (`binresolver.GroupResolver.scanForBestBin`) walks one level: a LANE
child through its mouth, a flat child directly, and a nested group (a synthetic
child that is not a LANE) is skipped, so a loaded carrier in a group inside the
group is not seen. The group-scoped empty finders (`bins.FindEmptyOfTypeInGroup`,
`bins.FindEmptyCompatibleInGroup`) compose `nodetree.DescendantsOf` and recurse
the whole subtree, so an empty in a nested group is a candidate. A kanban
sidesteps the question: its group is refused a level while it holds lanes or
nested groups (`shingo-core/service/node_service_kanban_validate.go`). Which reading sourcing
should follow for every other group is not decided; a change that needs one
answer settles that first rather than changing one side.

## Branch on data, not on order type

The dispatch control flow does **not** switch on `protocol.OrderType`
(`retrieve` / `retrieve_empty` / `store` / `move` / `complex`) to decide how to
source. It keys on the **sourcing intent** — a small data field stamped once at
intake (`shingo-core/dispatch/order_provenance.go`):

| `SourceIntent` | Means | Set by |
|----------------|-------|--------|
| `""` (Full) | a payload-matched full bin | `retrieve` |
| `"empty"` | an empty compatible carrier | `retrieve_empty` |
| `"local"` | the bin *at* a concrete source node (node-local) | `move` |
| `"on_deck"` | the bin is already on the pinned robot's deck: nothing to source, and the plan is a single unload | the carried-bin recovery (`Need.SourceIntent`; no type maps to it) |

`SourceIntentForType` maps the three plain types; `on_deck` is the one intent
that changes the plan rather than the search, and the one that pins a vehicle.
The finder reads `order.SourceIntent` to pick its tier path. A height an empty
is wanted at is not an intent: it is the order's want (`orders.want`, ground
rule 4 in [ground-rules.md](ground-rules.md)).

Keying on data keeps the simple and complex dispatch paths **shape-compatible**:
a complex order is a multi-need case over the same finder, not a parallel
machine, and dispatch branches on intent, `len(distinct needs)`, `hasWait` and
`SiblingOrderUUID` rather than on `OrderType`. `OrderType` is still carried on
the order and emitted to the fleet; the `\.OrderType\b` forbidigo rule keeps
dispatch and fulfillment from routing on it.

## The acquiring set — `{pending, queued}`

Every order is issued `pending`. **Acquiring** is the act between `pending` and
`dispatched` — asking for the order's whole hand and taking it in one
transaction — never a stored status. An order whose hand is not whole parks in
`queued` with its cause on the row. The fulfillment scanner asks orders whose
status is in the **acquiring** set: `pending` and `queued`, exactly.
`protocol/status.go`:

- `IsAcquiring(s)` — true for `pending`, `queued`.
- `IsWaiting(s)` — true for `queued` alone: a cause on the order describes a
  wait going on now. Readers that tell, keep or show a wait ask this, never
  `IsAcquiring`.
- `AcquiringStatusSQLList()` — the SQL literal `('pending','queued')`, built by
  the same `buildStatusSQLList` factory that produces the terminal and
  pre-dispatch lists. One source of truth for "may still be asked."
  `ListAcquiring` also requires `parent_order_id IS NULL`: a compound child is
  dispatched by the compound machinery, never the scanner.

This set is **exactly** those two, not a loose "non-terminal":

- `tryFulfill`'s re-check and the complex dispatch entry guard use this set for
  *other* load-bearing reasons (catch a cancelled-mid-process order; block
  re-dispatching a reshuffling parent). Widening past the two would break those.
- A `queued` order holds its sources as **reservations**
  ([reservations.md](reservations.md)) and retries by **reconciling** those
  holds, not by re-shopping from scratch.

So an incomplete complex order makes progress tick-by-tick: it sits in
`queued` holding revocable reservations, the Allocator reconciles on each tick,
and it is dispatched the moment the missing source appears.

`sourcing` is not in the set: no edge enters it, and it survives only on old
history rows ([order-lifecycle.md](order-lifecycle.md)).

## The scanner's plain path

A plain order's acquire (`Scanner.fulfill` in `shingo-core/fulfillment`) runs the capacity gate, then asks the
SourceFinder. When the source resolves buried, the scanner plans the dig there
(`Dispatcher.PlanBuriedReshuffle`): it is where a plain order's dig is planned, whether a door's acquire finds the
burial or a later store buries a waiting order's lane.

- **The gate is the precondition.** The reshuffle compound's retrieve child is the delivery, so the dig is planned
  only against a destination the gate cleared on the same pass, under the scan lock. The parent holds no claim; the
  child takes the parent's delivery node and counts as inbound there (`orders.InFlightForDropoffSQL`) from its
  creation, as a dig leg awaiting the fleet until its handover and by its hand's claim after.
- **Planned once.** Planning dispatches the first child and moves the parent to `reshuffling`, out of the acquiring
  set, so no later pass plans it again and the scanner advances nothing.
- **Two orders buried in one lane** in one pass meet the planner's lane lock: the second gets
  `dispatch.ErrReshuffleWait` and waits under `storage_rearranging`, as does an order with no free shuffle slot.

## The one issue

This section is the canonical statement of how an order comes to exist and what
it holds from birth; [reservations.md](reservations.md) and
[ground-rules.md](ground-rules.md) link here.

An order comes to exist one way: **issued**, through `shingo-core/dispatch/builder.go`
(`IssueOrder` in a transaction of its own; `issue` on the caller's, for a compound's
legs). A door states a `Need` — the row's facts no plan decides, and what the order
holds from its issue — and the planner's `plan.Plan` rides beside it; the issue writes
the row through the single INSERT (`orders.Create`) and takes the holds in the same
transaction, or nothing is written:

| `Need` field | What the issue does with it |
|--------------|-----------------------------|
| `Cart` | the one carrier the order is for: the order's cart (its `order_bins` row, `Order.HoldFromBirth`) and `named_bin_id` are written with the INSERT, and its pending bin reservation is taken in the same transaction |
| `Window` | the drop when it is one carrier's at a time (a loader window, a storage slot), which **is** the delivery: a pending slot reservation, taken before the cart. See *An order bound to a window* below |
| `Hold` | a station's order into containment or out of it: the quality hold of its bin, set or taken off, while the bin stands where the station read it with the load it read there, and for one out of it the hold |
| `Robot` | a carried-bin recovery's pin, in the INSERT |
| `SourceIntent` | the intent when the type does not decide it: the carried-bin recovery's `on_deck` |
| `Leg` | a compound's child: parent and turn. A dig leg's bin is written as its cart with the INSERT and held by its parent's lane, with no bin reservation of its own |
| `Steps`, `Complex`, `Sibling` | a multi-leg order's resolved steps, its coordinated facts, its paired order |
| `By` | who asked: `Person(name)` takes a stranger's pending hold on the cart out loud; the zero value (Core's own errand) is refused by it; nobody takes a confirmed hold |

**An order for one carrier holds it from its issue.** A person's bin move from
Core's pages, a station's move naming its bin, a window pull (the drain's, stage
2's), a carried-bin recovery and a home clear's leg each declare their cart
(`Need.Cart`). Its pending reservation is taken in the issue's own transaction,
and the hard claim follows at the hand, as for every order — no hard claim
before the dispatch step on any path. Who asked decides a stranger's pending
hold on the cart: a person's issue takes it out loud (`store.TakeSoftHolds`: the
holder's reservation and cart row go, and it is told; one that is itself an
order for that cart is ended by name), Core's own errand is refused by it, and
nobody takes a confirmed hold. A dig's leg is the one order for a carrier that
holds it by its parent's lane instead of a reservation (the exception is
described in [reservations.md](reservations.md)).

**An order bound to a window holds it from its issue** (`Need.Window`, a pending
slot reservation taken in the issue's transaction before the cart): a window
pull's move (`windowMove`); a Core ask, the loader loop's at the window it chose
and the level keeper's at the slot it pre-resolved (`AdmitCoreAsk`); a
station's move whose settled drop is one carrier's at a time
(`CreateInboundOrder`, the acquire's own rule); and the carried-bin recovery's
drop when it is one (`dispatch.OneCarrierAt`). A window another order holds
refuses Core's own errand with nothing written (`ErrWindowTaken`): the loader
loop names the window `window-reserved` and asks at its next one, the keeper
asks for its next slot, and the recovery is refused
(`CarriedBinNotRecoverable`). A station's move takes another order's pending
hold on its window out loud (the holder's row deleted and the holder told
`slot-taken`, naming the move); a confirmed hold, a robot's, refuses it
`claim_failed` naming the holder. A dig that outranks the holder takes the
window out loud too (the holder told `slot-taken`), and one that does not, does
not (`TestDig_TakesAnAsksWindowOnlyByRank`). The acquire's hold
(`holdPosition`) is owner-idempotent on a window the order already holds. Not
declared at the issue: a person's bin move's drop (held at its acquire, by the
acquire's rule), a home clear's (its parent delivers to the home and holds
nothing there) and every complex order's (the reserve pass holds storage
dropoffs and declared-exclusive ones, never a loader window).

The census of doors is `shingo-core/internal/testdb/issue_census.go` (`IssueDoors`):
what each door's order holds at the commit that issues it, held to the tree by
`TestCensus_Issuers` (every caller of the INSERT, every site on the walk up from it)
and to the database by each package's `TestIssueCensus_AtCommit`. A door that changes
what it holds flips its row there first.

## Plan-shape intake

Orders are built **plan-shaped** at intake: the order's steps are resolved into
a concrete plan (sources, destinations, waits, siblings) *before* dispatch, and
the reserve/confirm legs in [reservations.md](reservations.md) key on that
plan's distinct needs rather than re-deriving them at dispatch time. A simple
order is the one-need case of the same machinery a multi-step complex order
uses, which is what lets the reservation substrate serve both families without
forking. The simple and complex dispatch paths are still two paths over the
shared finder, intent-keyed sourcing and plan-shape primitives.

## A swap is fitted to the floor

A station sends every swap whole, whatever it thinks stands on its line, and names its kept spot on the fetch
(`ComplexOrderStep.SpareNode`). Core leaves out what the floor has already done, on each pass, before the slot and bin
reserves (`fitToFloor`, `shingo-core/dispatch/complex_fit.go`; the rule is `plan.Fit`, a pure function;
`TestFit_IsTheEdgesPlanOrADifferenceWrittenDown`):

- **The kept spot.** A right bin standing there is the bin taken. One on its way there is waited for. Otherwise the
  fetch goes to the source. Right is the reserve's own answer, the bin `findAvailableForNeed` would bind.
- **The line.** With no bin on it and none coming, the lift of the old bin goes, with every later step that carries it,
  and so do the waits for the other leg where the two legs no longer meet. A leg left with nothing to lift is skipped.
  Where a person set the old bin down on a spot the plan was to set it down on, only the steps up to there go: the
  order goes on with that bin, lifted there by name (`plan.Floor.Aside`), and if the order ends short the bin goes home
  from there as one its robot had set down
  (`TestHandMove_ABinSetDownOnItsOrdersSpotGoesHomeWhenTheOrderEnds`).
- **An old request.** One sent more than ten minutes before Core first reads it keeps its waits: a person may have fed
  the line by hand meanwhile (`TestFitToFloor_AnOldRequestKeepsItsWaitAtTheLine`).

**The position behind an index line** is Core's too; the station orders nothing for it. Bare, with nothing coming, the
index leg's lift is fetched from where the leg says instead, the entering claim's inbound source
(`ComplexOrderStep.ElseFrom`, `Allocator.reanchorVacantPickup`), at a steady swap and at a changeover alike. A wrong bin
there is taken home by one order of Core's own, asked as a kept spot is (`Dispatcher.askFedPosition`), and the pair
waits for it; a bin with nowhere to go is the pair's own wait, in the operator's words
(`TestFedPosition_AWrongBinGoesHomeAndThePairGoes`, `TestFedPosition_WhatCoreCannotDoIsSaidOnThePair`).

It never asks the swap type. An order that waits is stored as it was sent, and a create the fleet refuses goes back to
that (`TestFitToFloor_ARefusedCreateGoesBackToThePlanAsSent`), so every pass starts from what the station asked for.

"Is a bin coming to this node" is two questions, each with one spelling in `shingo-core/store/orders`:
`ListSettingDownAt` is the orders that hold a bin and will still set it down there (the drop gate, the fit, a person's
doors, the station's bins row); `CarrierComingTo` is any live order that ends by leaving one there, whether it has a bin
yet or not, so that a bare position is not fetched for twice.

## The blocks an order sends

One builder makes every block an order sends the fleet: `orderBlocks`
(`shingo-core/dispatch/carrier_keys_blocks.go`), the only caller of
`stepsToBlocks`. The four sites that send an order's blocks call it: the sealed
create (`dispatchToFleetCore`), the unsealed create (`buildUnsealedCreate`), the
ungated complex create (`buildComplexCommit`) and the append (`appendSegmentAndAdvance`).
`TestCensus_OneBlockBuilder` holds that, and names the orderless doors that build
blocks of their own (the cleaning mission, the Robots page's send-to, the RDS
adapter's command order).

**The binTask each block carries.** By default the step's: `JackLoad` for a lift,
`JackUnload` for a set-down, `Wait` for a wait with a node
(`seerrds.BinTaskForAction`); a lift a payload's load sequence expands sends the
sequence's names. A carrier family can name its own lift key and wait key
(`carrier_families.lift_bintask`, `wait_bintask`, picked on the Bins page), and
then, by one rule (`carrierKeyNames`):

- a lift at plan step p sends the lift key of the family of the cart whose
  `order_bins` row picks at p;
- a wait with a node at step p, when step p+1 is a lift at the same node, sends
  that lift's cart's family's wait key: the robot stands at a cart it is about to
  recognize;
- everything else sends the default: a set-down, a wait made while carrying (a
  lane gate point, a dig dwell, a turn wait in front of a set-down), a step no row
  lifts at, a blank key.

The rule keys on the pick step, never on the bin: one cart can be lifted twice in
one order. An append places its segment by `segmentStart` in the stored plan; its
block number is `blockOffset`, and the two differ when a bare wait stands before
the segment. A sized key is sent only where Core's copy of the RDS scene lists it
at the block's location, in every row the copy holds for it (`namesTheSceneLists`,
`ScenePoint.ListsBinTask`), so engineers add a size's keys location by location
and a location without them gets today's block, not an order RDS refuses. A key
removed in RDS but still in the copy is sent and refused until the next scene
sync; the Bins page shows the sync time.

**What it costs.** The dispatcher holds the families that name a key in memory
(`ReloadCarrierKeys`: at start, on the save `SaveCarrierFamilyKeys`, and on the
lane floor's 60 s tick). With none, the builder reads nothing and sends today's
bytes. With keys: a create reads the scene copy once (its carts come from the read
the robot group already makes), and an append reads the order's carts once and the
scene copy once, each only when a step needs it. No fleet call is added.
`TestCarrierKeysPin_EveryPinShapeKeyed` runs every shape of the block-record pin
with every family keyed and holds that only lifts and the waits in front of them
change, and that no finished block does anything else.

**The table turn.** A turn node's door reads the live fleet's keys at the node:
`Wait` must be listed, and `Wait` and every family wait key the location lists
must recognize on the lift side and must not on the set-down side
(`turnWaitKeysRefusal`). Saving a family's wait key re-runs that check at every
turn node and writes nothing if one fails (`turnsAdmitWaitKey`).

## A coordinated pair is one job

Both legs of a coordinated pair are admitted in the same scanner pass, or neither is
(`shingo-core/dispatch/complex_pair.go`, `dispatchPairInOnePass`; `TestPairRule_BothLegsSourceDispatchInOnePass`).
The first refusal (no source, no destination slot, no lane, no partner row yet) parks the whole pair under one
cause, holding nothing (`parkPair`; `TestPairRule_BlockedEvacParksThePairHoldingNothing`): an incomplete pair's
partials are what another pair needs to complete, so keeping them can wedge the market it queues behind. The rule
reads the pair structure (the order names a sibling), never `SwapMode`.

- **The exception is not a refusal.** A leg whose bin is buried can take its own excavation inside its phases: it
  takes the lane in its own name, goes `reshuffling`, and the dig's first robot is sent. That leg keeps what it took
  (parking it would drop the dig's lane row under a working robot) and only its partner parks, on the partner wait,
  until the dig is done (`TestPairRule_ASupplyDiggingForItsBinHoldsItsEvac`).
- **What counts as the pair** is the legs still acquiring (`coordinatedPairLegs`). A partner committed to the fleet
  or terminal leaves a one-leg slice (the completion path, or the death rule's). A partner that is neither, digging
  its own bin out or not through intake yet, is an incomplete pair and nothing goes. A partner Core refused at intake
  is impossible: its row will never exist, so the leg that names it fails with the partner's refusal
  (`failForRefusedPartner`).
- **Why at dispatch.** Dispatch sends a two_robot evac one instruction, `wait(LINE)`; its pickup is appended at
  release, so no bin moves at dispatch. What dispatch decides is whether the pair is committed: a supply slightly
  behind its evac is the intended flow, and committing both in one pass makes a supply that was never coming
  unconstructible. Release is unchanged by the rule.
- **Which leg is created first is not a role.** two_robot and a press-index changeover create the supply first; a
  steady-state press-index swap creates R1, the evac, first (`TestPairRule_PressIndexBothOrNeitherInEitherCreationOrder`).
  The pair asks only whether both rows exist.
- **The leader.** The scanner visits both legs in one pass; the leg with the lowest id among those still acquiring
  drives and the other returns the pass's verdict having touched nothing. It is derived every pass, so if the leader
  dispatches and its partner's create is refused, the partner leads next.
- **One job at the fleet.** `commitPairToFleet` takes both legs' hands and asks in one transaction (`acquireHands`),
  then sends the creates lifter first; each leg's `dispatched` is written by its own yes. A hand refused on either
  leg holds nothing for either; a lifter's create refused demotes both; a lifter accepted and the return refused
  leaves the lifter with the fleet and demotes the return alone, to re-acquire through its own hand
  (`TestVacatedSlot_P12_LifterCreateFailsDropperNotCreated`).
- **A leg with nothing to take away** (the line is bare, so the fit leaves it no lift) is set aside, not a refusal: it
  is skipped once its partner is sent, and until then waits with it, since a person may feed the line meanwhile. A
  leg with no partner is skipped at once (`TestPair_TheTakeAwayIsSkippedOnlyWhenItsPartnerGoes`).
- **What it costs at full capacity.** When the supply's own pickup frees the slot the evac needs, the evac's drop may
  be the slot the supply vacates (`vacated_slot.go`), and a partner's lift behind its own wait at that node goes too
  (`TestLoaderPark_AGroupedHomeTradeLeaves`). Still queued at full capacity: a drop into a lane slot (two orders on
  one mouth deadlock), a lift that comes after the drop, a partner lift behind the partner's own wait at another node,
  two legs each standing on a storage node the other sets down on, and a partner not in this pass (a one-leg slice,
  sequential's B, a relay).
