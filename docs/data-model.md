# Data Model

Verified against: 06dfde0c

This document describes the core data entities in Shingo, their relationships, and the key concepts that drive dispatch and storage logic.

---

## Entity Overview

```
Payload (template)
    |
    v
Bin (physical container)  -->  BinType (container class)
    |
    v
Node (floor location)     -->  NodeType (location class)
    |
    v
Order (transport request)
```

A **Payload** defines what a container should hold. A **Bin** is the physical container; it carries its payload assignment, manifest, and UOP remaining directly. An **Order** moves bins between **Nodes**: its carts, one `order_bins` row per lift.

---

## Entities

### Payload

A template defining a container's expected contents and capacity. Analogous to a product SKU for containers.

Columns: [`payloads`](#schema-reference). `uop_capacity` is the standard pack, in the bin's count: the parts a full
bin of a part alone holds, or the kits a full cart of a kit holds. The template manifest is its rows in
[`payload_manifest`](#schema-reference): one per part, each with `parts_per_cycle`, the pieces of the part one
cycle of an assembly that consumes it uses (the payload's ratio; an assembly consume setting; a press never reads
it). No column stores UOP: it is the count divided by the ratio, worked out where it is shown
([uop-architecture.md](uop-architecture.md#process-semantics)).

**Relationships:**
- Has many compatible **bin_types** (via `payload_bin_types` junction)
- Can be assigned to **nodes** (via `node_payloads` junction) — controls which payloads are accepted at delivery nodes

### Bin

A physical container that can be tracked, moved, and stored. The bin is the primary physical entity. It carries its payload assignment, manifest, and consumption state directly.

Columns: [`bins`](#schema-reference). Notes the schema does not say:

- `label` is not scanned — see [terminology.md](terminology.md#label).
- `node_id` is where the bin stands. A lifted bin stands on `_TRANSIT` or on a robot's carrier node; a retired
  bin stands nowhere (NULL).
- `status` is the lifecycle state ([Bin Statuses](#bin-statuses)).
- `claimed_by` is the order that has claimed the bin for transport, set with a `confirmed` **reservation** (see
  [Reservations](#reservations)). They can drift briefly: `ReleaseOrphanedClaims` clears the claim and leaves the
  reservation row for `ReapOrphanedReservations`.
- `manifest` is the actual contents (which parts, no counts); `uop_remaining` the count left, in the unit of the
  payload's `uop_capacity` (parts for a part alone, kits for a kit), not UOP despite its name.
- `loaded_at` is when the manifest was confirmed, and drives FIFO ordering.
- `staged_expires_at` is written NULL by every staging writer (`helpers.StagedSetSQL`): staging does not expire
  (`resolveNodeStaging` stamps no expiry). A non-NULL value is an old stamp, which reconciliation reports and
  never acts on.

**Relationships:**
- Belongs to one **BinType**
- Sits at one **Node** (nullable)
- Can be claimed by one **Order**

**The UOP ledger and its permanent exceptions.** `bin_uop_ledger` holds a
bin's count changes other than a station's strokes (bindings, cycle counts,
overrides, lifts), each with its before and after totals, and the count each
bin starts from, declared at its creation (op `created`, before NULL). A stroke's row is on
the station's log, Core's copy in `station_log`, which `stationlog.CartRowsSQL`
reads beside the ledger. The ledger's raw delta rows (`op = 'bin_uop_delta'`),
which the old stream's delta applier wrote, are kept 90 days
(`binUOPDeltaRetentionDays`) and deleted by the daily Core sweep
(`audit.PurgeOldBinUOPDelta`); every other op is kept. One permanent table
carries what outlives the raw rows:

- `bin_uop_exception` — one row per exception-worthy event, never deleted:
  `negative_crossing` (a bin taken below zero; `deepest_uop`/`recovered_at` carry the
  excursion's shape), `stale_epoch` and `payload_mismatch` (deltas the deleted
  applier dropped; no longer written), and `boundary` (one row per epoch bump — the
  per-bin binding ordinal, `epoch_seq`). This is the durable answer to "where are
  the negatives".

### BinType

Classification for physical containers. Controls compatibility with nodes and payloads.

Columns: [`bin_types`](#schema-reference). Notes the schema does not say:

- `width_in`, `length_in`, `height_in` are inches; width and length are the footprint.
- `family_id` is the carrier family ([`carrier_families`](#schema-reference)): the physical cart this type is
  one setting of. Every type has one, by default its own. A family goes with its last type, deleted or moved out.
- A family's `lift_bintask` and `wait_bintask` are the RDS binTask keys a lift of a cart of the family sends, and a
  wait directly in front of that lift at the same node; blank sends the default (`JackLoad`, `Wait`). Every type of
  the family sends them; the family's tab of the Bins page's Bin Types section picks them
  ([order-builder-dispatch.md](order-builder-dispatch.md#the-blocks-an-order-sends)).
- `required_robot_group` is the robot group an empty of this type needs; empty is any.
- `bare_of`, on a bare marker, is the carrier it stands for.
- `totes_per_layer` is how many totes one layer holds; null is not a tote carrier, or not said.

**Relationships:**
- Has many **Bins**
- Compatible with many **Payloads** (via `payload_bin_types`)
- Accepted at many **Nodes** (via `node_bin_types`) — used for lane bin type restrictions

### Node

A physical floor location where bins can sit.

Columns: [`nodes`](#schema-reference). `is_synthetic` marks a virtual grouping node (not a physical slot); `enabled` is
whether the node accepts orders; `depth` is a lane slot's position in its lane.

**Relationships:**
- Belongs to one **NodeType** (optional)
- Has one parent **Node** (optional, for hierarchy)
- Has many child **Nodes**
- Has many **Bins** at this location
- Has many **node_properties** (key-value pairs)
- Accepts specific **BinTypes** (via `node_bin_types`)
- Accepts specific **Payloads** (via `node_payloads`)
- Associated with **Stations** (via `node_stations`)

### NodeType

Classification for nodes. Controls dispatch behavior. The codes dispatch branches on are the `NodeClass*` constants
in `protocol/constants.go`:

| Code | Name | Synthetic | Purpose |
|------|------|-----------|---------|
| `NGRP` | Node Group | Yes | Groups lanes and/or direct children for dispatch resolution |
| `LANE` | Lane | Yes | Linear sequence of slots in a supermarket |
| `STOR` | Storage Slot | No | A standalone storage node: a storage dropoff by its type alone (`storageDropoffOf`) |

The migrations seed `NGRP` and `LANE`. The plant seeder (`shingo-core/cmd/seeddev`) also creates `STOR` and
`STATION`, the one type every station node carries; no rule reads `STATION`. A physical node may have no type.

### Order

A transport request to move a bin between nodes.

Columns: [`orders`](#schema-reference). Notes the schema does not say:

- `edge_uuid` is the UUID the requesting edge station assigned; `station_id` is that station.
- `order_type` is an [Order Type](#order-types); `status` a [status](#order-statuses).
- `delivery_node` — see the caveat below. `source_node` and `delivery_node` are node names, not keys: the table
  has no reference to `nodes`.
- `source_node` is the source the order asked for (blank, a node or a group) until its robot is sent, and then the
  node the robot lifts at. A plain order that has picked its bin and waits lifts from where that bin stands, unless it
  is a move of what stands on one node: `SourceNodeSQL` answers it, and every order read goes through it.
- `vendor_order_id` and `vendor_state` are the fleet backend's order id and current state string. A `dispatched`
  order names its job (`orders_dispatched_names_its_job`, v183): `dispatched` is written once, by the fleet's
  yes, with the vendor id. The rule is NOT VALID, so rows written before v183 that break it are kept (v183 counts
  and logs them) and every new write is held to it.
- `block_actions` is what each block sent to the fleet for the order is, by block id: `pickup`, `dropoff`, `wait`,
  or `''` for a block of no step's kind. Written by the fleet's yes, with the vendor id, and by each append's
  compare-and-set; read when a block finishes; never on the wire. `NULL` on an order sent before the column existed, which is read by
  its block names for its whole life ([What a block was](bin-transit-state.md#what-a-block-was)).
- `named_bin_id` is the one bin the asker named the order for, if any — a constraint, not a record.
- `parent_order_id` is the parent compound order (for reshuffle child orders); `sequence` the step sequence within
  it.
- `version` is one counter for everything the order's station is told: it is bumped in the same statement as a
  status write, a robot write that changes the robot to a named one, and a change of wait the station is told
  (`orders.WaitTells`). It rides `order.update`, the reconcile snapshot and the projection, and the station applies
  only a newer one. Every row starts at 1 (v181), so a 0 on the wire is an older Core.
- `asked_vendor_order_id` is the vendor order id Core is asking the fleet to create (v182). The order's hand writes
  it in the transaction that takes its holds; the fleet's yes moves it to `vendor_order_id`, and a no clears it.
  Blank is no ask. While it is set the order is spoken for whatever its status says, and no other status move
  lands on it except an ending. Core-only: never on the wire.

The bins an order carries are not a column of the order: they are its rows in
`order_bins` ([Order carts](#order-carts-order_bins)).

#### `delivery_node`

For a plain order it is the destination: one bin, one place it rests. For a complex order (anything with a
`steps_json`) it is a display value: where its bins rest is read off the steps (`protocol.OrderPlacesBinAt`), by the
Edge's line REQUEST guard (`guardLineRequest`) too. Two facts follow:

- **Edge and Core hold different values under one name.** `ComplexOrderRequest` carries no delivery node; Core
  derives its own at intake from the steps (`extractEndpoints`: the last pickup-or-dropoff). When Core changes an
  order's route, its word carries the new plan and the Edge rewrites its column to the plan's last set-down
  (`PlanRow.DeliveryNode`). Never reason from one side's column about the other's.
- **Neither names where a leg's bin rests.** A complex leg has several dropoffs, a steady swap's auto-confirmed legs
  store `''`, and a leg names where the robot finished — a flipped press-index R2 sets the fresh bin on the press and ends at the
  back position, where its refill lands.

So "does this order leave a bin at node N" has one rule, `protocol.OrderPlacesBinAt`: a complex order by
`protocol.PlacesBinAt` over its steps, any other type by its delivery node. A leg's role is read the same way, off
its steps (`legTakesLineBin` on Core for the evac shape; `ReleaseStagedOrders` on the Edge through
`classifyLegs`). The Edge's column comment on `orders.delivery_node` ([Edge: `orders`](#schema-reference)) says
the same since Edge v77, which rebuilt the table to change it (SQLite keeps the comment in the stored DDL); an Edge
file older than the baseline carries no comment there.

Core's column is load-bearing for routing: `patchRedirectSegments` makes every release's final dropoff the order's
`delivery_node` wherever they differ, which holds because every writer of the column writes where the plan ends and
every leg the Edge builds ends on a dropoff (`TestSwapBuilders_EveryLegEndsOnADropoff`).

### Order carts (`order_bins`)

An order's carts: one row per **lift** — the cart, the plan step that picks it
up and the plan step that sets it down. Every order that carries a cart has its
rows, written where the order comes to hold the cart and in the same statement
(the plain hold, a named issue, a dig leg's issue, the complex allocation, a
recovery, a re-point, the claim exchange). The rows are **never deleted when the
order ends**: "the carts of this order" and "the last order of this cart" read
the same table, live or ended.

Columns: [`order_bins`](#schema-reference). `pick_step` is the plan position that lifts the cart; `-1` when it is
already in the robot's hands as the plan starts (a recovery's unload-only plan). `drop_step` is the plan position
that sets it down; NULL on an open lift (a dwelling dig leg, whose set-down its release binds).

The rows hold **plan positions, never nodes**. Where a step happens is the
plan's: `domain.StepNode` in Go, `StepNodeSQL` in SQL, pinned to each other. A
plain order has no stored plan; its plan is the two steps its endpoints imply
(the lift where it lifts from, `SourceNodeSQL`, the set-down at `delivery_node`),
and its rows point into that. A relayed cart (set down at staging and lifted again) has a row per
lift. Which cart is in the robot's forks is a fact about the plant, never a
column: the order's rows whose cart the order has claimed and that stands on
`_TRANSIT` or a robot's carrier node.

Unique on `(order_id, pick_step)` and on `(order_id, drop_step)`; checked
`(pick_step IS NOT NULL OR drop_step IS NULL) AND (drop_step IS NULL OR pick_step < drop_step)`;
indexed on `(bin_id, order_id DESC)` for the cart → order direction (the
stranded sweep, the orphan guard, cancel-return, the pages).

Who may delete a row: only a release of a cart not yet lifted, before the order
ends — a new allocation replacing the set (`ReplaceOrderBins`), a taker, the
pair release, the scanner's forget. Who may change one: a transform that moves
plan positions moves the rows with it (`ShiftOrderBinSteps`); the claim
exchange rewrites a row whose cart is not lifted yet.

A row with both steps NULL is a link whose steps are not known: the backfill
for orders that ended before the table existed. The link is true.

### Reservations

A soft, revocable hold recording that an order intends to use a resource, set *before* any hard column
(`claimed_by`) is written. The mechanism is [reservations.md](reservations.md)'s; the lane kinds are
[lanes.md](lanes.md)'s.

Columns: [`reservations`](#schema-reference). Notes the schema does not say:

- `resource_kind` is `bin` (a source bin), `slot` (a destination node), `mouth` (the right to work a lane), or
  `occupancy` (a robot is inside the lane now). `bin_id` is set for `bin` alone; `node_id`, the target node, for
  every other kind, enforced by a `CHECK`.
- `mode` is `inbound` \| `outbound` \| `dig` — the work direction, on **`mouth` rows only**; NULL on every other kind.
- `state` is `pending` (held, not yet shipped) or `confirmed` (shipped — the claim moved with it).
- `reserved_by` is an actor tag for forensics — also what identifies a `dig` row raised by an excavation from one
  raised by ordinary sourcing.

The partial unique indexes `uq_reservations_bin_active` (on `bin_id`) and `uq_reservations_slot_active` (on
`node_id`) make an acquire exactly-one-winner for `bin` and `slot` rows; `mouth` and `occupancy` rows have no such
index. A release is a hard `DELETE`, and rows are reaped when their owning order is terminal or gone, never by age.

---

## Statuses

### Bin Statuses

The five values of `domain.BinStatus` (`domain.AllBinStatuses`). The column carries no CHECK, so sourcing reads an
allow-list: only `available` and `staged` may be picked (`BinStatus.Sourceable`, twinned in SQL by
`SourceableStatusSQL`), and a value outside the enum is refused.

| Status | Description |
|--------|-------------|
| `available` | Normal operating state — sourceable |
| `staged` | At a non-storage node, where an operator is working at it (every arrival there stages, `resolveNodeStaging`); sourceable as a pickup, never counted as stock |
| `flagged` | Marked for attention — stays where it is, not sourceable |
| `maintenance` | Out for repair — not sourceable |
| `retired` | Out of operations for good; retiring also clears its node (`BinService.Retire`). The record is kept |

### Order Statuses

<!-- generated: protocol/status.go AllStatuses -->

| Status | Constant | Terminal | Moves to |
|---|---|---|---|
| `pending` | `StatusPending` | no | `submitted`, `queued`, `dispatched`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `sourcing` | `StatusSourcing` | no | `acknowledged`, `dispatched`, `in_transit`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `queued` | `StatusQueued` | no | `acknowledged`, `dispatched`, `in_transit`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `submitted` | `StatusSubmitted` | no | `acknowledged`, `queued`, `cancelled`, `failed`, `skipped` |
| `dispatched` | `StatusDispatched` | no | `in_transit`, `staged`, `delivered`, `cancelled`, `faulted`, `failed` |
| `acknowledged` | `StatusAcknowledged` | no | `dispatched`, `in_transit`, `staged`, `cancelled`, `faulted`, `failed` |
| `in_transit` | `StatusInTransit` | no | `delivered`, `staged`, `cancelled`, `faulted`, `failed` |
| `staged` | `StatusStaged` | no | `in_transit`, `delivered`, `cancelled`, `faulted`, `failed` |
| `delivered` | `StatusDelivered` | no | `confirmed`, `cancelled`, `failed` |
| `confirmed` | `StatusConfirmed` | **yes** |  |
| `faulted` | `StatusFaulted` | no | `in_transit`, `delivered`, `failed`, `cancelled` |
| `failed` | `StatusFailed` | **yes** |  |
| `cancelled` | `StatusCancelled` | **yes** |  |
| `reshuffling` | `StatusReshuffling` | no | `confirmed`, `pending`, `cancelled`, `failed` |
| `skipped` | `StatusSkipped` | **yes** |  |

<!-- /generated -->

Core and Edge share the one vocabulary; what each status means, who writes it and how it crosses the wire is
[order-lifecycle.md](order-lifecycle.md)'s table. `queued` always carries its cause on the row (`queue_code`,
`queue_reason`), holds its sources as soft **reservations**, and is asked again each scanner tick.

`pending` and `queued` together form the **acquiring** set — the orders the
fulfillment scanner may ask (`IsAcquiring` in `protocol/status.go`). Acquiring
is the act between `pending` and `dispatched`, not a stored status.

### Order Types

`orders.order_type` on both sides holds an `OrderType`:

<!-- generated: protocol/types.go OrderType -->

| Order type | Constant | Meaning |
|---|---|---|
| `retrieve` | `OrderTypeRetrieve` | pull a loaded bin matching a payload to a destination |
| `retrieve_empty` | `OrderTypeRetrieveEmpty` | pull an empty bin compatible with a payload to a destination |
| `store` | `OrderTypeStore` | never a kind of order (the bin resolver's put mode); nothing mints it, kept unread |
| `move` | `OrderTypeMove` | generic move; no manifest semantics |
| `complex` | `OrderTypeComplex` | multi-step order composed of sub-steps |
| `ingest` | `OrderTypeIngest` | edge-legacy: no longer minted (manifest-only ingest write); kept for historical order rows |
| `reshuffle_restore` | `OrderTypeReshuffleRestore` | OrderTypeReshuffleRestore is the retired restore-blockers housekeeping type: nothing creates one (blockers lie where a dig leaves them), and the constant stays so historical rows and Core's retirement sweep (store/orders.go) match a name rather than a raw string. |

<!-- /generated -->

### Swap Modes

A style node claim's `swap_mode` (Core `style_claims`, Edge `style_node_claims`) holds one of the configurable
swap modes; what each mode does is [order-lifecycle.md](order-lifecycle.md)'s.

<!-- generated: protocol/swap_mode.go ConfigurableSwapModes -->

| Swap mode | Constant | Two robots |
|---|---|---|
| `single_robot` | `SwapModeSingleRobot` | no |
| `two_robot` | `SwapModeTwoRobot` | yes |
| `two_robot_press_index` | `SwapModeTwoRobotPressIndex` | yes |
| `sequential` | `SwapModeSequential` | no |

In `AllSwapModes` but not configurable (never stored on a claim): `simple` (`SwapModeSimple`), `manual_swap` (`SwapModeManualSwap`).

<!-- /generated -->

#### Swap leg roles

A swap leg's role is read off its steps at the line node (its `ProcessNode`) by Core's `legTakesLineBin` and
`legPlacesLineBin` (`shingo-core/dispatch/swap_leg_role.go`). The legs come from the Edge's one swap door
(`swapAt`, `shingo-edge/engine/material_orders.go`), keep-staged variants included, and each has one of three
shapes:

| Shape | At the line | `legTakesLineBin` | `legPlacesLineBin` | Legs |
|---|---|---|---|---|
| evac | a pickup, no dropoff | true | false | two_robot's evac; press-index R1; a sequential take-away (steady state) |
| filler | a dropoff, no pickup | false | true | two_robot's supply; press-index R2; a sequential bring (steady state, made at the take-away's release) |
| self-contained | a pickup and a dropoff | false | false | single_robot; a direct trip (a swap with no staging or nowhere to wait); a changeover's sequential or press-position trip (`assignSwap` chains take-away and bring); a tool change's legs (their `ProcessNode` is the position) |

`simple` and `manual_swap` claims build no swap (`noSwapOfItsOwn`). The readers: the death rule reads
`legTakesLineBin` to tell an evac from a supply (`HandleSwapPeerTerminal`), and so do the vacate hold's lifter
check and the reserve's evac-is-moot arm. The reserve's other moot arm, a leg that found nothing at any of its
pickups, spares a leg that brings the line a bin (`Allocator.bringsLineBin`): a filler, or a leg whose missing bin was
to go to another of the line's positions. Its source not stocked yet is demand, so it waits.

The roles are read off the plan as fitted to the floor ([order-builder-dispatch.md](order-builder-dispatch.md), "A
swap is fitted to the floor"), so a self-contained leg whose line is empty reaches the reserve as a filler: the lift of
the old bin is out of its plan, and it waits for its new bin like any other bring. An index line's Robot 1 whose front
is empty has neither a pickup nor a dropoff there: what is left of its trip is the refill of the back. With a bin on
the line, a self-contained leg reserves that bin and holds (`TestReserve_SelfContainedLegWithALineBinAlreadyParks`); its
line pickup precedes its line dropoff, so `complexPickups` never marks it a relay.

### Manifest Confirmation

Bins track whether their contents have been verified via `manifest_confirmed`:

| State | Meaning |
|-------|---------|
| `false` | Contents not verified — not sourceable as stock. Nor is it an empty: an empty carrier is a bin with no `payload_code` (`EmptyCarrierWhere`) |
| `true` | Operator has confirmed the manifest — bin is eligible for retrieval |

When `manifest_confirmed` is set to `true`, `loaded_at` is also set — this timestamp drives FIFO ordering.

---

## Key Concepts

### Bin-Centric Model

The system is bin-centric: the **bin** is the primary physical entity. Bins carry their payload assignment, manifest, and consumption state directly. Users think in bins and payloads. Dispatch checks `manifest_confirmed` and `status` on the bin itself.

### One Payload Per Bin

A bin has at most one payload assignment at a time (determined by `payload_code`). To change what a bin contains:
1. Clear the current payload (reset `payload_code`, `manifest`, `uop_remaining`)
2. Assign the new payload code
3. Confirm the manifest

### FIFO Ordering

When multiple bins match a retrieve request, the system picks the one with the oldest `loaded_at` timestamp. This ensures first-in-first-out material rotation.

### Dispatch Eligibility

The rule has one definition, `BinSourceableSQL` in
`shingo-core/store/internal/helpers/bin_sourceable.go`, and every sourcing reader
composes it. A bin is eligible for retrieval when:
1. it carries sourceable stock (`BinCarriesSourceableStockSQL`): the manifest is
   confirmed, the count is above zero (`StockSQL`), it is not on quality hold, and
   its status is `available` — `staged` passes the status allow-list but is
   excluded as stock, because an operator is working at it
2. it stands at an enabled, non-synthetic node (not a robot deck or `_TRANSIT`)
3. nobody holds it: no `claimed_by`, not `locked`, and no pending **reservation**
   (see [reservations.md](reservations.md))
4. where `payload_bin_types` declares carriers for the payload, the bin's type is
   one of them (`PayloadBinTypeRuleArm`)

### Node Hierarchy

Nodes can form hierarchies using `parent_id`:

```
NGRP (Node Group)
  |-- LANE-1
  |     |-- SLOT-1 (depth=1, front)
  |     |-- SLOT-2 (depth=2)
  |     +-- SLOT-3 (depth=3, back)
  |-- LANE-2
  |     |-- SLOT-1 (depth=1, front)
  |     +-- SLOT-2 (depth=2, back)
  +-- DIRECT-CHILD (non-lane physical node)
```

When an order targets a synthetic node (NGRP), the group resolver (`binresolver.GroupResolver`) walks the hierarchy
to a physical slot, by the group's `retrieve_algorithm` and `store_algorithm` properties; the codes are in
[node-naming-standards.md](node-naming-standards.md).

### Lane Storage

Lanes are linear sequences of slots where only the front slot (depth 1) is physically accessible. Storage is packed from the back (deepest first). See [lanes.md](lanes.md) for storage and reshuffle logic.

### Bin Type Restrictions

Lanes can restrict which bin types they accept (via `node_bin_types`). During store resolution, lanes that do not accept the incoming bin's type are skipped.

### Bin Loader Aggregate

Core owns bin loaders as an aggregate (`bin_loaders` + `bin_loader_homes` + `bin_loader_payloads`), synced to the
Edge cache (`core_loaders` + `core_loader_positions` + `core_loader_payloads`) and consumed by the Edge runtime as a
`domain.Loader`. The model is [bin-loader-unloader-architecture.md](bin-loader-unloader-architecture.md)'s; the
column facts that live here:

- A loader's `layout` (`shared_window` | `dedicated_positions`) is the one discriminator for how its homes behave,
  never inferred from "does it have positions" or "is the payload empty". A window of a shared loader carries no
  payload of its own (the set is `bin_loader_payloads`); a dedicated position carries one, blank until assigned.
- `home_kind` (`home` | `buffer`) says what a dedicated home with a blank `payload_code` is: a **home** not yet
  assigned a part, or a kept-partial **buffer** slot. It is `bin_loader_homes.home_kind` on Core,
  `LoaderPosition.HomeKind` on the wire and `core_loader_positions.home_kind` in the Edge cache, where blank is a
  Core that predates the field.
- `min_stock` on `bin_loader_homes` and `bin_loader_payloads` is dormant (Core only: Edge v60 dropped it): written 0, read by
  nothing.
- `no_clear_partials` is a dedicated loader's Clear partials switch stated as its restriction, so false (the
  default, and what a Core that predates it leaves off `LoaderInfo`) is the clear every loader has. It is
  `bin_loaders.no_clear_partials` on Core (v176) and `core_loaders.no_clear_partials` in the Edge cache (v46); what
  it turns off is [bin-loader-unloader-architecture.md](bin-loader-unloader-architecture.md#clear-partials)'s.

### Typed Domain Identifiers (Edge runtime)

The Edge `domain.Loader` and the surfaces built on it use newtypes — `LoaderID`, `NodeID`, `PayloadCode` — instead of bare strings, so the compiler rejects the bug class where an in-flight empty count is keyed by the wrong node string (process_node vs core_node). These are adopted on new surfaces only; legacy string call sites convert at the boundary (this is not a repo-wide rename).

### Saving the running style's flow

A flow may be saved to the style a process is running (`Engine.SaveFlow`): it writes the claims and starts nothing,
and the next trip reads them. Sources, destinations and key routes take effect on the next trip, because every
runtime reader resolves its claim when it needs one, by active style and node name: the level sweep, the order
manager's payload and routing, the PLC tick, the delivery and completion handlers, and the next changeover's
evacuation steps. A position is different, because those readers are keyed by node name: moving the running style
off a node that holds a bin leaves that node with no claim, so the sweep never refills it, the tick stops counting
it and the next changeover never evacuates it, while the new node is swept and supplied. So a save may stop naming
a node (its head, paired position or a staging, `claimPlaces`) only while that node holds no bin, and may name a
node holding a bin only when the bin is the position's own part (`refuseRunningPositionMove`). The safe order is
Core first: Core's bin move by hand (`BinService.MoveByHand`) releases the old node on the Edge and writes a landing
for the new one, which reaches the Edge even with no claim there, so the save then finds the leaving position bare.

### Deleting on the Edge

The Edge opens SQLite with foreign keys off (`store.Open`), so no `ON DELETE CASCADE` or `SET NULL` in its baseline
fires: every row a delete must reach, it reaches with a statement of its own. A row that history still names is
retired, not deleted, and `processes.Delete` retires each child of a process the way deleting that child alone
would:

- **Styles** are soft-deleted, as `processes.DeleteStyle` does: `hourly_counts`
  keys on the style id, so a hard delete would strand the production record the style counted.
- **Claims** are retired, not deleted: changeover history names them by id (`processes.GetClaim` reads a retired
  row), and a retired claim reads as absent to every live reader. A deleted process has no restore, so a live claim
  of one would still answer "where does this bin belong".
- **Process nodes** are retired with their runtime rows, keeper rows and lineside piles deleted (`processes.DeleteNode`,
  retiring one node, keeps the runtime row of a bound cart): a changeover node task's process node is NOT NULL with
  `ON DELETE CASCADE`, so a hard delete would destroy the per-node changeover detail, and the list paths leave a
  retired node out, so it is not adopted by name onto a live station.
- **Stations** are tombstoned (changeover station tasks name them), and every node of the process loses its pointer
  to one.
- **The routing set and the payload list** are deleted: they are configuration of this process alone.
- **The sourcing state and the open demand episodes** key on the process name, so the name is read before the row
  goes. An open episode has a half on Core: a person's delete goes through `Engine.DeleteProcess`, which closes
  each episode through the ordinary close writer first, and the store's delete of those rows is a backstop that
  should find nothing.
- **Not touched:** `hourly_counts` (the permanent production record, and its only copy), the changeovers and the
  orders (history that stays readable).
- **Counters**, the production counter and the station counters, are deleted (`line_counters`): the log names a
  counter's readings by number, and a number is never given twice (`AUTOINCREMENT`).
- **The process row** is tombstoned, its name, identity tag, group and style pointers freed for a live row.

Pinned by `TestDeleteProcess_RetiresItsChildren`, `TestDeleteProcess_LeavesTheProductionRecord`,
`TestDeleteProcess_RetiresItsClaims`, `TestDeleteProcess_ClosesEveryOpenEpisode` (the close),
`TestDeleteProcess_DropsOpenEpisodesAndTellsCoreNothing` (the store's backstop) and
`TestRetireNode_DeletesThePileRowsAndKeepsTheNode`.

---

## Schema Reference

The schema has one home in each module, its generated baseline: Core's
[`shingo-core/store/schema/baseline.sql`](../shingo-core/store/schema/baseline.sql), with the column comments, and the
Edge's [`shingo-edge/store/schema/baseline.sql`](../shingo-edge/store/schema/baseline.sql).
