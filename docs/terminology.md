# Terminology Reference

Verified against: 06dfde0c

The canonical glossary: one statement per term, in Shingo's vendor-neutral words, mapped to the equivalent in common
fleet management systems where one exists. Other docs link here for a definition; where a term has a mechanism,
the entry links the doc that owns it.

## Core Concepts

### Node

A physical location in the facility where bins can be stored, picked up, or delivered, or a synthetic grouping of
such locations. A node has a name (the one the fleet backend knows it by), an optional type, a zone, an optional
parent and, for a lane slot, a depth (`nodes`; [data-model.md](data-model.md#node)). It has no capacity column:
what a node may hold is decided by its type and parent (a storage slot holds one bin).

| System | Term |
|---|---|
| Shingo | **Node** |
| Seer RDS | Bin Location (`GeneralLocation` class in scene data) |
| MiR | Position / Station |
| Locus Robotics | Location |
| 6 River Systems | Destination |
| VDA 5050 | Node (same) |

Node types are `NGRP` (node group), `LANE` (lane) and `STOR` (standalone storage slot); other physical nodes may
carry no type. Naming conventions are [node-naming-standards.md](node-naming-standards.md)'s.

**Core Node** — a node as Core owns it: a physical, robot-addressable location (lane slot, station, staging spot),
identified by its name string. It exists whether any Edge process uses it or not; the Edge receives the list from
Core and refers to one by `CoreNodeName`.

### Bin

A physical container that holds materials and is tracked as it moves between nodes. The bin is the primary physical
entity: it carries its type, status, and payload assignment (payload code, manifest, UOP remaining) directly. Its
columns are [data-model.md](data-model.md#bin)'s.

| System | Term |
|---|---|
| Shingo | **Bin** |
| Seer RDS | Goods / Container (`goodsId`, `containerName`) |
| MiR | Payload |
| Locus Robotics | Tote / Cart |
| VDA 5050 | Load |

A bin with no payload code is an **empty**. A bin with a payload code is stock only once its manifest is confirmed;
until then it is neither stock nor an empty.

### Label

A bin's identifier: free text, unique when not blank. The convention is `SHG:NNNN` (e.g. `SHG:0042`): the `SHG:`
prefix tells a Shingo label from other identifiers a plant already puts on a container. Creating bins in a batch
increments a label's trailing number.

The label is an **identifier**, not a verification gate. Nothing in the running system reads it off the physical
bin.

### Bin status

A bin's lifecycle state: `available`, `staged`, `flagged`, `maintenance` or `retired`
([data-model.md](data-model.md#bin-statuses)). Only `available` and `staged` are sourceable. Flag, Maintenance and
Activate on the bin's Actions panel set the status where the bin stands and move nothing; Retire takes the bin out of
operations for good and clears its node, and the record is kept.

### Needs a count

The Bins page's chip on a bin that stands on a node and whose count may be wrong (`bins.anomaly_at`). Two things put a
count in doubt: a line makes a part into a bin that still holds parts of another, and a station's move to the station
log leaves parts it had counted that Core could not add to the bin. A count at the bin clears it. It stops nothing:
the bin is sourced and moved as any other. The same stamp on a bin that is lost or on a robot says that the bin went
missing, which its row's location says ([bin-transit-state.md](bin-transit-state.md#anomaly)); it goes when the bin
stands on a node again.

### Quality hold

The mark on a bin that nothing may take for a line or ship (`bins.quality_hold`), with who put it on and when.
SEND TO QUALITY HOLD puts it on with the order that takes the bin to its hold spot, and VERIFY GOOD takes it off with
the order that takes the bin out. A robot has to lift the bin for that to stand: an order out of quality hold that ends
before its lift puts the hold back, by whom and since when as it was, so the bin is on the Containment page again. A
second order for the same bin carries the first one's release on, and its own end decides. UNHOLD, on that page, takes
the hold off where the bin stands.

### Payload

A template defining what a bin should contain: its parts, each with its [pieces per cycle](#pieces-per-cycle), and
its UOP capacity, the standard pack: what a full bin holds, in parts for a part alone and in kits for a kit (800
parts at 8 a cycle is a pack that reads 100 UOP). Assigning a payload to a bin gives the bin the payload code,
populates its manifest from the template, and sets UOP remaining to capacity.

| System | Term |
|---|---|
| Shingo | **Payload** |
| Warehouse systems | SKU / Item master |

Fields: a **code** (e.g. `SYN-PARTA`), a description, the UOP capacity, the template manifest, and the compatible
bin types (`payload_bin_types`). If the same physical bin frame carries different parts for different processes,
define separate payloads: a payload is the combination of container configuration and contents. When a bin may be
dispatched is [data-model.md](data-model.md#dispatch-eligibility)'s.

UI text calls a payload a **part** (see [Words on the setup screens](#words-on-the-setup-screens)).

### Manifest

The list of items (parts, materials) inside a bin: part number, quantity, optional notes. A **payload manifest** is
the template; the bin's **manifest** is the actual contents as confirmed by the operator.

| System | Term |
|---|---|
| Shingo | **Manifest** |
| Seer RDS | No direct equivalent (goods are tracked by ID only) |
| Warehouse systems | Pick list / Packing list |

### Order

A transport request to move bins between nodes: the canonical noun across the system. Edge orders come from demand
wiring and operator actions; Core receives and dispatches them to the fleet backend. The Edge's list is `/orders`.

| System | Term |
|---|---|
| Shingo | **Order** |
| Seer RDS | Order (block-based or join order) |
| MiR | Mission |
| Locus Robotics | Job |
| 6 River Systems | Task |
| VDA 5050 | Order (same) |

Every order is issued `pending`, goes to `dispatched` when its whole hand is had, or rests in `queued` with a cause
until it is. There is no `completed` status: terminal completion is `confirmed`. The statuses and their transitions
are generated in [data-model.md](data-model.md#order-statuses); what each means is
[order-lifecycle.md](order-lifecycle.md)'s.

### Manual Order

An admin-created one-off order, on both sides. On the Edge, the `/manual-order` page (Move, Retrieve, Complex). On
Core, the **Manual Order** modal on `/orders` (`apiManualOrderSubmit`), whose tabs are Transport (move, retrieve,
retrieve empty, retrieve a specific bin), Staged and Move Robot. The two vocabularies differ because the operations
do.

### Test Order

A developer/QA tool on Core's `/test-orders` page (`shingo-core/www/handlers_test_orders.go`) for exercising order
paths. Not an operator-facing concept; don't use the term in operator UI.

### Cart (of an order)

A bin an order carries, recorded as one `order_bins` row per **lift**: the plan step that picks it up and the plan
step that sets it down. Every order that carries a bin has its rows, kept after the order ends; an order has no
single "bin" column. Where a lift happens is read from the order's plan, never stored on the row. See
[data-model.md](data-model.md#order-carts-order_bins).

### Cart (two-stage unloader)

The operator-facing word for the carrier of a two-stage unloader. HMI copy on the two-stage panels says cart, and so
do the Core station box slots about it (*Carts with an empty bin go to*, *Carts wait at*); code and other admin
surfaces say carrier. Code reference: `operator-render.js` `confirmFullOff`, `confirmSendOn`; `loaders.js`
`stationSlots`.

### Reservation

A soft, revocable hold recording that an order intends to use a resource — a source **bin** or a destination
**slot** — set *before* the bin is claimed. Reservations are what let Core hold an unfulfillable order (`queued`)
and retry as inventory appears, rather than failing the order. Reclaimed when the owning order ends; never
time-based. See [reservations.md](reservations.md).

### Slot

A node a single bin occupies: a storage position (in a lane, a slot with a **depth**, 1 = front and accessible,
higher = deeper and blocked: `nodes.depth`), a staging location, or a line-side position. A **slot reservation** is
the destination-side mirror of a bin reservation: a soft hold on a node, confirmed atomically with the slot claim.

### Acquiring

The act between `pending` and `dispatched`: asking for an order's whole hand (source bins, destination slot, lanes)
and taking it in one transaction, or parking the order in `queued` with the cause on its row. It is never a stored
status. The **acquiring set** — the orders the fulfillment scanner may ask — is `pending` and `queued` with no
[ask](#ask) open (`Order.Acquiring`, `orders.AcquiringSQL`); a `queued` order holds its sources as reservations and
is asked again each scanner tick, and is not "stuck" — demand is operator-driven.

### Ask

The vendor order id Core is asking the fleet to create for an order, from the hand that takes the order's holds
until the fleet answers: `orders.asked_vendor_order_id`, Core-only and never on the wire. The fleet's yes names the
job in `vendor_order_id` and closes the ask; a no closes it with no job named. While an ask is open the order is
spoken for whatever its status says: it is not acquiring, not at rest, and no status move lands on it except an
ending. Each question has one spelling that reads the ask beside the status (`domain/order_ask.go`,
`store/internal/helpers/order_ask.go`); the raw status lists are banned elsewhere in Core by lint.

An ask open at boot was left by a Core that died inside the create. Boot names it: on a live order it is the
anomaly `ask_open_at_boot`, naming the asked id, while the order keeps its holds and is not asked again; on an
ended order the job goes to the terminate chase, so no ended order carries an ask (`engine/reconciliation_boot_asks.go`).

### Press (of a button)

What a person's button at a station does to a bin, or orders to a loader: a LOAD, a CLEAR, a PUSH, a COUNT, a home's
clear (BRING PARTIAL HOME), an UNHOLD on the containment page, a REQUEST EMPTY, a REQUEST FULL, or a manual order to a
loader's window. The station keeps it until Core takes it or refuses it, across a restart and however long Core is
silent. Where it was pressed the screen says "LOAD sent, waiting for Core since 10:42", then what a person has to know
of it, until the next press there.

For a Core that takes a press so, the press is a row of the station's log (`act`), in its place among the line's
strokes, and nothing else leaves the station for it. Several can wait at one place: each names the one before it there,
Core does them in that order, and the same button pressed again with the same content is the same press. A COUNT is so
only while the bin's count at the station has not changed: 33, two strokes, and 33 again is a second count, and the
line shows 33. The tile says each that waits, in that order. One that was not done is said with its time and its bin:
"LOAD at 10:42 on bin B-17 refused: ...", or, where Core could not do it, "LOAD at 10:42 on bin B-17: Core could not do
this. Press again." So is why the bin stays, of one Core did after the tap had stopped waiting: "PUSH at 10:42 on bin
B-17: the bin at W1 is empty: LOAD it and it goes". Behind a CLEAR that waits the bin is drawn empty, so it can be
filled and LOADed again before Core has done the CLEAR. A line's tile counts its bin as the presses that wait there
left it, less what was drawn since, and a RELEASE lets the bin go with that count, whether or not Core has heard of
them. Where Core is put back to a version that takes no press so, the station ends those that wait: "Not done, press
again." for one that Core had not come to, and "Core may have done this: look at the bin." for the others.

A window is a place for its bin, a held bin's row is one, and so is a window for each thing requested there: a REQUEST
FULL of one part pressed again is the same press, and one of another part, or at another window, is another. Each names
what the page had drawn when the person opened the button: the bin and its load, the hold, or, for a request, the orders
on their way and the bin at each window. (The manual order's form draws no window, so its order says them as the station
has them.) The station refuses a page that does not say. Core refuses one that lands after the bin or the hold has
changed, and orders nothing for a request that a carrier ordered since already answers. A station that has started and
not yet heard from Core goes by what Core said in the run before. One with no word of Core at all refuses a press, saying
so, unless its stored list of held bins names a bin's load, which an older Core's does not.

For any other Core a press is a question, as is what a screen or a person only asks and what the station asks by itself:
it is given up after `AskTTL`, and the tile says nothing of it (`shingo-edge/engine/press.go`; [what is a question to
every Core](wire-protocol.md#edgeask)).

Four buttons send an order for the bin instead, and read alike: SEND TO QUALITY HOLD, VERIFY GOOD, SEND BACK, and each
bin of a recall. The order names the bin's load, and a VERIFY GOOD its hold, as the page had drawn them (a recall's as
the station had them: its page shows the part and no bin), and Core refuses it if either has changed. It waits as any
order does, and cancelling the order calls it off. A station that has started and not yet heard from Core takes a
VERIFY GOOD, whose bin's load only such a Core sends, and refuses the others. A recall is one press for many bins,
each its own order: the part's row on the Containment page has a line for each that waits or was refused, and the rest
go (`shingo-edge/engine/order_buttons.go`).

A line's own buttons read alike on its tile. A REQUEST that Core refuses says "Request refused: ..." until the next
request or the next bin there. A RELEASE that waits says "RELEASE held: ..." with what it waits for and goes by itself;
one that Core refuses says "RELEASE refused: ...", the line counts its bin as before, and RELEASE is pressed again
(`service.releasePress`). A CANCEL SEND BACK waits and is refused as the presses above.

### Sourcing

Two meanings, only one live. As an **order status**, `sourcing` is never entered: no transition leads to it, and the
constant stays so old `order_history` rows render. As the **forecast's** word — the Sourcing page, `sourcing_state`,
`StrictSourcing`, the sourcing verdicts and feed — it is current: whether a (process, style) can be supplied.

### Zone

A logical grouping of nodes, typically a physical area of the facility (a floor, a warehouse section, a production
line area).

| System | Term |
|---|---|
| Shingo | **Zone** |
| Seer RDS | Area (scene area) |
| MiR | Zone / Map group |
| VDA 5050 | Zone (same) |

### Station

A Shingo Edge instance's identity, held as three things:

| | What it is | Owner | Mutable? |
|---|---|---|---|
| `station_uid` | the identity Core correlates all history to | minted once, by the edge or by Core | **never** |
| `display_name` | e.g. `SPRINGFIELD / EDGE-2` | operator, edited on Core; the Edge shows it as the heartbeat ack carries it and cannot change it | freely |
| `Address.Station` | the transport routing selector | derived — its value *is* the `station_uid` | never |

An edge with no uid mints its own on first boot and writes it to its config (`main.ensureIdentity`); Core records a
uid it has never seen as an **unclaimed** station (`registry.Introduce`, `edge_registry.claimed_at` NULL) until a
person names it. A station created on Core first is enrolled there (`POST /api/edges/enroll`, `apiEdgeEnroll`),
which mints its uid. Replacement hardware for an existing station takes that station's uid, so its history stays
attached. The registration message is `EdgeRegister` ([wire-protocol.md](wire-protocol.md)).

"Station" also names two other things: the HMI inside an Edge ([Operator Station](#operator-station)) and, on Core's
Nodes page only, a loader or unloader ([Loader station](#bin-loader--unloader)). Qualify the word wherever two
meanings could meet.

### Operator Station

One operator screen inside an Edge (`domain.Station`, table `operator_stations`, API `/api/operator-stations`, page
`/operator/station/{id}`): it belongs to one process, claims a subset of that process's nodes, and renders the
operator UI for them. Code says **operator station**; UI text says **screen** (each is a row under the Processes
page's *Settings › Screens and positions*), which keeps "station" for the Edge and the loader station.

### Process

One production process at an Edge, typically a line or cell that runs styles in sequence (`domain.Process`, table
`processes`). It holds the style pointers (`active_style_id`, and `target_style_id` during a changeover) and the
optional production counter binding. An Edge runs one or more processes; each runs one style at a time.

### Style

A build configuration a process can run — typically a part variant — that decides which NodeClaims are in effect
(`domain.Style`, table `styles`). It belongs to one process. Switching a process's active style is the changeover
workflow.

### NodeClaim

A per-style binding to a Core node (`domain.NodeClaim`, table `style_node_claims`): it declares the payload,
capacity, reorder behaviour, swap mode and staging. The active style's NodeClaims drive material orders. It is the
one claim data type; see [Claim disambiguation](#claim-disambiguation).

### Claim disambiguation

The word "claim" appears in three places. Only one of them is a data type:

1. **NodeClaim** (data type) — per-style binding to a Core node: "style X wants payload Y at node Z."
2. **An operator station claims nodes** (an assignment) — operator station → its nodes
   (`apiSetStationClaimedNodes`): "this HMI is responsible for these physical nodes." No claim table.
3. **An order claims a bin** (`bins.claimed_by`) — the hard hold an order takes for transport, after its
   reservation.

When writing about "claims," qualify which one: "NodeClaim" for the noun; "station node assignment" or "bin claim"
for the others.

### Role (Claim Role)

The direction of material flow at a node under a NodeClaim, `protocol.ClaimRole`: `consume` (full in, empty out) or
`produce` (empty in, full out). There are no other values; a changeover is a change of active style, and each
claim's swap mode decides what happens at its node.

### Swap Mode

The step-list shape of a material handling cycle at a node, a claim's `swap_mode`. Four are configurable —
`sequential`, `single_robot`, `two_robot`, `two_robot_press_index` (`protocol.ConfigurableSwapModes`, generated in
[data-model.md](data-model.md#swap-modes)) — and a claim must carry one. Two more values exist and are never stored
on a claim: `manual_swap`, which marks a forklift-worked loader or unloader node rather than a choreography (ask
`NodeClaim.IsLoaderNode` instead), and `simple`, a runtime descriptor for a delivery move. What each mode does is
[order-lifecycle.md](order-lifecycle.md)'s. UI text names the modes by their chip words (see
[Words on the setup screens](#words-on-the-setup-screens)).

### Swap

The work at one line position that takes the old bin away and brings the new one. A normal swap is a claim swapped
with itself while the line runs; a changeover swaps the leaving style's claim for the entering style's at a position
both styles use ([changeover-rules.md](changeover-rules.md), rules 7 and 14). The Edge builds both from one shape,
`swap` in `shingo-edge/engine/material_orders.go`. "Trade" is not a word for it. The one trade in the repo is a loader
home's clear with no pull and no open spot (`protocol.ClearArmTrade`, `engine.HomeClearTrade` in
`shingo-edge/engine/operator_home_clear.go`, Core's `dispatch/clear_home.go`): two robots exchange the empty and the
partial at the home. That is a different thing and keeps its name.

### Process Node

An Edge-side record that says "process X uses Core node Y" (`domain.Node`, table `process_nodes`): its own ID, the
Core node by name (`CoreNodeName`), process-scoped config (owning operator station, sequence, display name), and a
separate runtime row (`domain.RuntimeState`, table `process_node_runtime_states`: the bound bin, its count, the
node's live orders). Many process nodes can reference one Core node (different processes sharing the same physical
slot).

Person/Employee analogy: the Core node is the human (one per body), the process node is the employment record
(many possible per person, each carrying per-employer context).

### Bin Loader / Unloader

A staging point where an operator fills empty bins (a **loader**, role `produce`) or empties full ones (an
**unloader**, role `consume`) to feed or drain the material loop. Core owns it as an aggregate (`bin_loaders`); the
Edge runtime consumes it as a `domain.Loader`. A loader's **layout** is either a **shared window** loader (several
windows presenting one shared payload set and drawing on one budget) or a **dedicated positions** loader (each
position its own node, one payload, one bin). The model, the loader decision and the Edge's askers are
[bin-loader-unloader-architecture.md](bin-loader-unloader-architecture.md)'s.

**Loader station** — the Core Nodes page's word for a bin loader or unloader (one `bin_loaders` row; a two-stage
unloader is one station made of two loaders). UI text says **station** only on that page's box and card
(**+ Station**, **Delete station**); code says loader. Keep it to that page, and qualify it (**loader station**)
anywhere it could meet the other meanings of [Station](#station). Code reference: `shingo-core/store/loaders`
`Loader`; `shingo-core/www/static/pages/loaders.js`.

### Bare bin type

A bin type with `bare_of` set: the marker Core stamps on a CLEAR at a stage-1 window of a two-stage unloader,
derived from the cart's own type (one marker per cart type, created the first time that type comes through,
`EnsureBareMarker`). It means "this cart holds no bin yet". A bare cart is never handed out as an empty
(`EmptyCarrierWhere`), and a bare type is never in a payload's carrier rules or offered in any picker. At stage 2
the one-tap **Send on** posts a blank code and Core stamps the cart back to its `bare_of` type. No operator surface
shows a marker code; the Edge carries only `leaves_bare` (stage 1) and `takes_bare` (stage 2, a produce loader
whose windows the Edge draws as an unloader's; its bare-cart card offers EMPTY ON or PARTIAL ON). UI: a **bare**
badge on the bin types table, read-only. Code reference: `shingo-core/domain/bin_type.go` `BinType.Bare`.

## Robot and Fleet Concepts

### Available

Whether a robot is accepting new orders from the dispatch system. A robot that is not available finishes its current
task but is not assigned new work.

| System | Term | Values |
|---|---|---|
| Shingo | **Available** (bool) | `true` / `false` |
| Seer RDS | Dispatchable | `dispatchable`, `undispatchable_unignore`, `undispatchable_ignore` |
| MiR | State (Ready) | Ready / Paused |
| VDA 5050 | Operating mode | Automatic / Semi-automatic / Manual |

### Connected

Whether the fleet backend can communicate with the robot.

| System | Term |
|---|---|
| Shingo | **Connected** (bool) |
| Seer RDS | `connection_status` (int, 1 = connected) |
| MiR | Status (online/offline) |

### Busy

In use and unable to take other work. The word has two readings, kept apart:

- **The robot's state** — `fleet.RobotStatus.Busy`, the fleet backend's live flag that the robot is executing an
  order or task.

  | System | Term |
  |---|---|
  | Shingo | **Busy** (bool) |
  | Seer RDS | `procBusiness` (bool) |
  | MiR | Mission status (executing) |

- **The busy interval** every fleet figure reads — per-robot busy and utilization, fleet utilization and average
  load, the daily average, the hourly curve and the peak. A robot is busy from the order's first acknowledged or
  in-transit row until it puts the load down (delivered, or the order's failure), and on an open order until now:
  moving, held or faulted, since a faulted robot is still on its order. The wait before a robot takes the order is
  not busy, nor is the wait for the station's confirmation after delivery. A robot on two orders at once is busy
  once, for the union of the two. `TestOverviewPin_OverlapIsCountedOnce` pins it, including that a day's average
  load equals that day's daily average. Run time
  ([Mission detail — stages](ui-style-guide/31-mission-detail-stages.md)) is not busy time: it measures the work, so
  it leaves fault time out.

### Fleet Backend

The vendor-specific robot fleet management system that Shingo communicates with. Shingo's `fleet.Backend`
interface abstracts over vendor differences.

| System | Term |
|---|---|
| Shingo | **Fleet Backend** |
| Seer RDS | RDS (Robot Dispatch System) |
| MiR | MiR Fleet |
| Locus Robotics | LocusServer |
| VDA 5050 | Master control |

## Operations

### Retry Failed

Re-attempt the current failed operation on a robot (`RetryFailed`). Used after the physical issue causing the
failure has been resolved.

### Force Complete

Manually mark the robot's current task as finished, skipping whatever operation was in progress (`ForceComplete`).
Used when material has been moved by hand or the task is stuck.

### Set Availability

Control whether a robot accepts new dispatch orders (`SetAvailability`).

## Material Concepts

### UOP (Unit of Production)

One assembly cycle's worth of a part: what one cycle of the assembly that consumes it takes (owner, 2026-11-19).
**It is never stored.** A bin, a lineside pile, a pack, a reorder point and a threshold store what is physically
there: parts for a payload of one manifest line, kits for a kit. UOP is worked out where it is shown, the count
divided by the payload's ratio ([pieces per cycle](#pieces-per-cycle); 1 for a kit), the whole part, with the parts
beside it: 800 parts at 8 a cycle read 100 UOP, 404 read 50 UOP and 404 parts. At a ratio of 1 the count is the UOP.
How it is counted is [uop-architecture.md](uop-architecture.md#process-semantics)'s; the arithmetic is
`protocol/count.go`. UI text writes it **UoP** (see [Units and casing](#units-and-casing)); code identifiers keep
`UOP`.

#### Names that say UOP and hold the count

These names are older than the rule above, and each holds the count in the carrier's unit, not UOP: parts for a
part alone, kits for a kit. They keep their names (renaming the columns and Go fields is a later, signed-off step;
the JSON keys and subjects are never renamed, because a renamed key decodes as a silent zero on a peer of the other
version, `TestCountMessages_Golden`). Read each as "count".

| Where | Names |
|---|---|
| Core columns | `bins.uop_remaining`, `orders.remaining_uop`, `tte_samples.uop_remaining`, `payloads.uop_capacity` (the pack), `payloads.uop_per_tote`, `style_claims.uop_capacity`, `bin_loader_homes.uop_threshold`, `bin_loader_payloads.uop_threshold`, `demand_registry.replenish_uop_threshold`, `bin_uop_ledger.before_uop`/`after_uop`, `bin_uop_exception.*_uop` |
| Edge columns | `process_node_runtime_states.remaining_uop_cached`, `pending_uop_delta`, `payload_catalog.uop_capacity` |
| Wire keys and subjects | `remaining_uop`, `uop_remaining`, `uop_count`, `actual_uop`, `cleared_uop`, `held_uop`, `display_uop`, `uop_capacity`, `bin_uop`, `uop`, `uop_per_tote`; `inventory.bin_uop_delta`, `inventory.uop_adjustment` |
| Go fields | `RemainingUOPCached`, `UOPRemaining`, `RemainingUOP`, `UOPCapacity`, `UOPCount`, `ActualUOP`, `ClearedUOP`, `HeldUOP`, `DisplayUOP`, `BinUOP`; type `UOPAdjustment` |

### Pieces per Cycle

How many pieces of a part one cycle of an assembly that consumes it uses: `payload_manifest.parts_per_cycle`, set by
an engineer on the part's manifest line in Core, usually 1. It is the payload's **ratio**: a bin of the part alone
reads its parts divided by it in [UOP](#uop-unit-of-production) (`protocol.UOPRatio`; a kit's ratio is 1). It is an
assembly consume setting: an assembly's consume spot draws its counter step times it, and a press never reads it.
It never changes a stored count: changing it changes only the UOP shown. UI text calls it **Pieces per assembly
cycle**.

### Totes on Cart

How many totes stand on a tote cart, filled or empty: `bins.totes_on_cart`. **NULL is unknown** (a cart nobody has
declared, or one emptied since); **0 is tops & bottoms** (below), a cart with no totes on it. It is a count, not a
bin type: there is no tops & bottoms type. Every statement that empties a carrier writes it NULL; a person declares
a height with the CLEAR (layers × the cart's own type's totes per layer, 0 declaring tops & bottoms); the admin bin
edit sets it; an admin re-type blanks it; Core derives it at a tote press when the cart outside the press is lifted
(what the press's build drew from it): an outside known at 0 stays 0, and one the count overdrew is written unknown,
never 0. "Bare" is the marker only (a carrier type's bare marker: a cart with no bin on it) and never means tops &
bottoms or a vacant position.

### Totes per Layer

How many totes make one layer on a cart of a bin type: `bin_types.totes_per_layer`, NULL when the type is not a
tote cart. A count of totes is a height only on an exact multiple of it.

### Tote Layers

How many layers of totes a payload's full stack stands: `payloads.tote_layers`, NULL when the part states none. It
is the height an empty is wanted at when it is set down anywhere but the press of a cell fed from behind (there, 0:
tops & bottoms first, else the shortest stack). An empty is ranked by it and never refused for it, but for tops &
bottoms, which a stack is never offered.

### Tops & Bottoms

A tote cart at a known 0 totes with no part on it: the cart's frame alone (`protocol.CarrierTopsAndBottoms`). It is
nobody's ordinary empty: a want of no height, or of a stack, never takes it; a want of 0 (the press of a cell fed
from behind) takes it first; a want of it alone (a kanban's tops & bottoms row) takes nothing else. A kanban keeps it
on a row of its own (`kanban_layer_levels` at 0 layers), a cap beside the type's level that neither takes the
other's room; the keeper never fetches it (it is made at the unloader, and the card asks the crew for it), and a
group that keeps the type with no such row refuses one. On a cell's own position it belongs to that cell, so a
press's index leg lifts it whatever height the press would ask for. An unknown count is not tops & bottoms: it is
unverified.

### Vacant

A position with nothing standing on it. A press's on-deck (its outside, the back
position) that is vacant when a steady pair reserves has its carrier fetched from the claim's inbound source,
unless another live order is already bringing one there, when the pair waits ("Waiting for outside material"). A
changeover's legs are never fetched for (the changeover brings a vacant position its own carrier), nor is a leg
whose demand episode Core cannot name; they wait. Never "bare", which is the marker: older Edge code and comments
say "bare position" for a vacant one, and the two must not be confused.

### UOP per Tote

What fills one tote of a payload, in its capacity's unit (parts for a part alone, kits for a kit):
`payloads.uop_per_tote`, NULL when the part states none. With it, Core turns a press's count into the totes it
filled. Without it, no tote count is derived.

### Supermarket

An automated storage area, represented as a node group (`NGRP`) whose children are lanes and flat storage slots.

### Lane

A linear sequence of storage slots within a supermarket, a synthetic node of type `LANE`. The front slot (depth 1)
is robot-accessible; deeper slots are blocked by those in front. Lane depth varies. Because only the mouth is
reachable, a lane needs arbitration between orders that want it at the same time — see [lanes.md](lanes.md).

### Reshuffle

Moving the bins in front of a buried target out of the way so it can be retrieved: the blockers are parked in free
slots anywhere among the group's children (`findShuffleSlots`) and are never moved back. See
[lanes.md](lanes.md#retrieve--reshuffle).

### Reachable / Buried

A slot is **reachable** iff no occupied slot sits strictly shallower in the same lane; otherwise the bin in it is
**buried**. One definition, `LaneBlockerPredicate`.

### Mouth

The right to work a lane, held as a reservation row (`resource_kind='mouth'`) keyed on the lane. Carries a
**mode**.

### Mode (of a mouth hold)

The work direction: `inbound` (the owner drops into the lane), `outbound` (the owner picks from it), or `dig`
(exclusive — both directions at once). A dig excludes every other owner; anything else shares only on an exact
same-mode match. An order holds one mode per lane.

### Dig

An excavation: moving blockers out of a lane so a buried bin can be reached. The `mode='dig'` mouth row is the
admission claim (one dig per lane); the occupancy row is the corridor mutex. A dig dwells in the lane it is digging
and yields to the dig already there. Only an excavation writes a `dig` row: an order's source hold, a pull's or an
in-lane move's, is the `outbound` row the lane's other orders sourcing from it share.

### Occupancy

A robot is physically inside a lane right now (`resource_kind='occupancy'`). A different fact from holding the claim
on the work.

### Admission

The decision "may this move happen at all", asked in one place (`dispatch/admission.go`). Distinct from **ordering**
— admission says the lane cannot take the move; ordering says it could, but somebody else should go first.
`lane-target-buried` is admission; `lane-deeper-pending` is ordering.

### Gate / Mark

A lane is **gated** iff its node group carries a dwell point (`PropGroupWaitPoints` on the NGRP) — the **mark**, the only
waiting spots there are. The mark chooses where an order waits: parked pre-dispatch, or
dwelling at a point. It is not a safety setting. See [lanes.md](lanes.md).

**Waiting spot** — a map point beside a group of lanes where a robot stands while Core decides whether it may enter
a lane. A group's waiting spots are its `group_wait_points`. Every lane has one: a lane cannot be created, or moved,
into a group without a waiting spot (`ErrLaneUnmarked`), and a group with lanes cannot lose its last one. UI: the
node modal's *Waiting spots* section is the one editor; a group without any shows *Give this group its waiting spots
to add a lane* in place of *+ Add lane*. Code reference: `shingo-core/store/nodes/marks.go`;
`dispatch.PropGroupWaitPoints`.

### Chapter

One generation of a compound. A superseded generation is a **closed chapter**; `orders.open_for_children` records
sealedness explicitly.

### Headroom

Free slots a group keeps so a dig has somewhere to put blockers. A group filled to the brim cannot excavate at all.
Distinct from the slots one dig needs (a bin at depth *d* has up to *d* − 1 blockers to park), which sizes the
deepest single dig, not the group.

### Queue Cause

The named reason an order is waiting, recorded on its row. Core vocabulary that never crosses the wire. Every cause
declares what releases it (the releaser inventory) and is backed by a periodic floor. See
[queue-releasers.md](queue-releasers.md).

### Floor

A periodic pass that re-evaluates a wait an event should have released. A floor is a **backstop**, not a poll — the
interval is a maximum wait. See [sweeps-and-monitors.md](sweeps-and-monitors.md).

### Staging (declared)

A **staging node** is a spot a robot sets a bin down on its way to or from a line: a station with no parent. Core
cannot recognise one by structure — every station carries the one `STATION` node type, the plant spec's `Kind` is
advisory and never persisted, and the designation lives in the Edge's cell config — so a staging node is never a
storage dropoff to Core's role test (`storageDropoffOf`). The Edge therefore declares every staging dropoff it
builds exclusive (`stagingDropoff`, `ComplexOrderStep.ExclusiveSlot`), and Core reserves a declared dropoff like a
storage slot (`slotNeedsOver`), so two orders cannot both take one. `TestEveryStagingDropoffIsDeclared` and
`TestDeclaredStagingDropoffIsReserved` hold the two halves. Do not trust a node's name for this: `SLN` (Staging Lane
Node) is a naming convention, and a node can be named `SLN` without being a declared staging node, and vice versa.

### Inbound Staging

The node named by a claim's `inbound_staging`: where a single-robot or two-robot swap parks the incoming bin on its
way to the line, and where a press's tooling changeover holds the incoming style's bins until tooling is done. Its
mirror, `outbound_staging`, is where a single-robot swap parks the departing bin. It means only that. A spare kept
for the line stands at the **keep-staged node**, which is this same spot. A two-robot swap may leave it blank, **No staging**: the
robot waits under the incoming bin at the inbound source, which must then be one node.

### Keep-Staged Node (the spot)

The node named by a claim's `keep_staged_node`: a spot with one spare kept standing for the line. The line's swap
names it (`SpareNode`), and Core takes the spare as it sends the robots, or fetches from the inbound source when no
right one stands there or is on its way. The station asks Core to keep it (`spare.keep`,
`shingo-edge/engine/keep_staged_keeper.go`) while its switches allow: a person's stop, the line's switch, an idle line,
a changeover. Core decides what the spot needs on its own rows and makes one order at most (`plan.KeepSpot`,
`Dispatcher.KeepSpare`): a retrieve to a bare spot, or the take-home of a bin that is not the spare. Naming one turns
keep-staged on, in every swap mode; blank is off. A spot that a save, a START or a CANCEL leaves with no line to keep
it is on record (`keeper_states.left_spots`, `processes.LeaveSpot`) and asked clear each minute, through a restart,
until Core has nothing to do there, a line keeps it again, or a person has stopped keep-staged at the line that left it.

### Changeover

The workflow for switching a process from one style to another (`process_changeovers`). The changeover **row** has
four states — `active`, `cancelling`, `completed`, `cancelled` (`domain.ChangeoverState`). A CANCEL moves it from
`active` to `cancelling`, which is still open; it ends `cancelled` once none of its own orders works the cell, or goes
back to `active` if Core refuses the CANCEL. It ends once, in one of the two terminal states. The sequencing is per
**node task** (`domain.NodeTaskState`), not per changeover:
a planned task starts at `swap_required`, `staging_requested` or `empty_requested` (or `waiting`, while Core clears
the robots in process) and moves through `line_cleared` and `released` to `switched`, plus `unchanged` and the
dispositions `error` / `capacity_blocked` / `abandoned` / `cancelled`. Cutover is gated on every task being terminal
for its situation (`NodeTaskState.IsTerminal`).

### Paired Position

The node named by a claim's `paired_core_node`. The field means two different things depending on the swap mode: at
a **sequential** (A/B) cell it is the partner position the line draws from while this one is swapped; at a
**press-index** cell it is the back press position in a queue. One field, two meanings — read the mode before
reading the field. On a sequential claim it may be blank: the position is a **one-node line**, its two orders at
its own node, and the setup screens offer and show that choice as **No partner (one node)**. The stored value is the
blank, never a mode of its own (no `simple`), and the save warns in one line ("PLN_01 has no partner: one node,
empty from each lift until the next bin is set down") without refusing it.

### Arriving, the process's, and departed

How a live order stands to a **process**, read from the steps it still has to run (`protocol.Arriving`,
`protocol.Departed`, beside `protocol.PlacesBinAt`). Core reads Departed over the order's process node and its
paired positions (the swap partner rule, a changeover's act); the Edge reads Departed over the claim's cell set (its
positions and both stagings, `shingo-edge/engine/leg_departure.go`), and Arriving over a whole plan (the cutover
gate, a leg Core sent home).

- **Arriving:** a step still to run sets a bin on the process that no later step takes off again. It is the
  order-level word for `protocol.PlacesBinAt` over the process's nodes.
- **The process's:** a step still to run sets a bin on the process or lifts one from it. An evac waiting to lift
  the line's bin is the process's and is not arriving.
- **Departed:** no step still to run does either. A departed order is still live: Core, telemetry, the orders page
  and swap-peer handling still own it. What it stops being is the process's: the two admission guards, the station
  card's action button and the auto-relief tick treat the position as free. Rendered on the card as **TO MARKET**,
  the opposite number of ROBOT IN TRANSIT (a position *waiting on* a delivery). Derived from the steps, never from
  the swap mode. See [order-lifecycle.md](order-lifecycle.md).

### Other material-flow terms

| Term | Definition |
|------|-----------|
| **Bin Type** | Physical container classification (size, form factor) |
| **Manifest Confirmed** | Whether an operator has verified the bin's contents match the payload template |
| **Depth** | Slot position in its lane (1 = front/accessible, higher = deeper/blocked) |
| **FIFO** | First In, First Out — oldest material is retrieved first |
| **Contiguous Packing** | Occupied slots form an unbroken block from the back of a lane |
| **Reorder Point** | A claim's level on the Edge (`style_node_claims.reorder_point`): at or below it, with AutoReorder on, the level sweep asks for material. Core's loader threshold is a different number ([uop-threshold-replenishment.md](uop-threshold-replenishment.md)) |
| **AutoReorder** | A claim's setting (`auto_reorder`) for whether a breached level orders by itself or waits for the operator's REQUEST |
| **Outbound Destination** | Node where spent or finished bins are sent after removal from the station |
| **Inbound Source** | Node or node group where replacement bins are retrieved from |
| **Payload Catalog** | The payloads available to an Edge, synced from Core (`payload_catalog`) |

## Kanban

A kanban is the card loop of empty carriers around a process: the card is a cart, the pool is the number of cards in
the loop, the level is the mix held ready, the empty is the signal, the sources are where the loop borrows from. It
holds EMPTY carriers; a part's stock at a line is threshold replenishment. Core's keeper is
`shingo-core/engine/kanban_keeper.go`; [dev-env/kanban-rig.md](dev-env/kanban-rig.md) is a worked plant.

### Kanban
A node group that declares a **level** per bin type and a **pool** per **carrier family** (`kanbans`). Core counts
its **loop**, admits every cart of the loop, fetches only what the loop has lost, and caps stores from outside the
loop at the level.

### Carrier Family
The physical cart a bin type is one setting of (`carrier_families`, `bin_types.family_id`). Every type is of one
family, by default its own; a bare marker is of its carrier's. A CLEAR may re-stamp a bin within its family, never
across. **Footprint** is the label and the check, never the key.

### Loop
Where a kanban's carts may be: its slots, its supports' positions, the windows of every unloader whose outbound it
is, and the flights between them.

### Pool
How many carts of a family a kanban's loop is meant to hold (`kanban_families.pool`). Declared; **found** is counted
against it.

### Found
The loop's carts of a family by place: slot, line, window, flight. Below the pool a cart has left the loop; above it
a stranger is in it.

### Coming
The empty carts of one type on their way into a kanban that its keeper did not ask for: an unloader's drained
empty, a changeover's evac, a person's move (`orders.ListTypedInboundToGroup`, counted by `orders.LevelComing`). A
cart is coming when a live order's row sets it down in the group or a node below it (the row's drop step), or, with no
row, it is the cart the order names and the order delivers to the group or a node below it; a cart an order lifts out
is not coming, and a relayed cart counts once. An order with no cart chosen is not counted: crediting it could
subtract a cart that never arrives, and an over-ask is bounded by the family's deficit. An order still naming the
group counts, since one admitted while the group was full keeps the group's name until the scanner's settle resolves
it to a child before dispatch (dispatch's `resolveSyntheticDropoff`). An order of an open kanban episode is an ask,
counted as asked (`orders.CountLiveRootsByOrigin`), not here. Tops & bottoms are counted apart, and a parked push
counts only the carts coming ahead of it (`orders.KanbanComingOfTypeSQL`).

### Room
The kanban's slots whose bin types admit the family. Below the pool a return cannot always land.

### Level
The ready mix of one bin type a kanban holds at all times (`kanban_levels.want`); not the pool. Want is level +
**cover**, with no clamp.

### Cover
The positions the running style's claims put on the line, per bin type. Counted from the claims, never declared. A
process runs its target style while a changeover is open, otherwise its active style.

### Minimum Pool
The sum of a family's levels plus, summed over the supported processes, the most positions any of that process's
styles puts on the line in the family. Below it the line eats the mix.

### Floaters
Pool less mix less the line: the family's carts standing in the kanban as whatever they came off as, re-stamped only
when a type is short.

### Footprint
A bin type's width by length, either way round (`domain.BinType.Footprint`). Members of a family must agree. Not the
backstop **Floor**.

### Supports
The process nodes a kanban serves (`kanban_supports`). A kanban with supports needs a station, the board its
keeper's orders show on.

### Sources
The ordered groups a kanban's keeper may pull from (`kanban_sources`, in rank order); an empty list searches the
plant. A lineside kanban's keeper never pulls from another kanban that has supports, and an unloader repays the
kanban, then the first source short of the cart.

### Strict
Nobody else may pull this kanban's owned carts (`kanbans.strict`). A cart above a kanban's pool (found, flights
included) is owned by nobody: any keeper's deficit ask takes it first, whatever its own sources, and a kanban never
gives a cart it owns.

## UI words

The naming rules the UI follows. Code and wire names keep their own spelling; these govern rendered text.

### Units and casing

UI text writes **UoP** — labels, headers, table columns, prose, toasts, tooltips — never "UOP" or "uop". The rule is
for display text only: code identifiers, JSON keys, struct fields and `data-*` attributes keep their casing
(`UOPRemaining`, `uop_remaining`, `data-uop`), because renaming a serialized field breaks the protocol.

A raw count of `UOP` in the tree means nothing, since most occurrences are identifiers. The question is which
**rendered** text says `UOP`, and a guard must tell a label from a field ref. The discriminator is a word-boundary
match:

```
(?<![A-Za-z0-9_])UOP(?![A-Za-z0-9_])
```

It fires on `>UOP Remaining<` and `' UOP)'`, and stays silent on `{{.UOPRemaining}}`, `data-uop-capacity`,
`remainingUOP` and `MinHysteresisUOP`. The end state is that pattern returning nothing in any `.js` / `.css` /
`.html` under `shingo-core/www`, `shingo-edge/www` or `shared/`. No test enforces it.

### Words on the setup screens

One word per thing on the Edge Processes page and the station composer. A field keeps the name its claim gives it
([Desktop composer patterns](ui-style-guide/16-desktop-composer-patterns-u9.md) › "A field is called what the claim
calls it"); these are the nouns around the fields.

| Say | Never | Why |
|---|---|---|
| **part** | payload (in UI text) | the plant's word on every surface, from the picker to the finding pill. `payload_code` stays the field name in code and on the wire; field labels and refusals say *part* (*Allowed parts*; a claim with none is asked for a part) |
| **flow** | — | what one part does on this process: which positions it works, how each swaps, where its bins come from and go |
| **recipe** | preset (in UI text) | a named **shape** of flow, listed under the Processes page's *Settings › Operator setup* and drawn from the Styles tab's rail; there is no Recipes tab. The code calls it a preset (`flow_presets`). A recipe is never a part and never names one; parts are applied to it |
| **recipe group** | — | one side of a recipe (Left Hand, Right Hand on a two-off): its spots, and its own list on its card, **Set for this group**, which every style the floor makes from the recipe takes there. A group carries no carry-over: it marks nothing for a Tool change |
| **screen** | station, for an HMI | see [Operator Station](#operator-station) |
| **1‑Robot Swap**, **2‑Robot Swap**, **Index Swap**, **Sequential A/B** | Single-robot swap, Two-robot swap, 2-Robot Press Index, 2‑Robot Index | the chip's word, everywhere, server refusals included. `shared/swapwords` is the one table (the Edge's `SwapModeWord` and Core's Test Orders page read it) and `composer-model.js`'s `MODES` its JavaScript copy (pinned, see [Drift detection](ui-style-guide/24-drift-detection.md)) and keep its non-breaking hyphen |
| **Add a position** | — | one phrase on every door that turns a position on in a flow (the table's *+ Add a position*, the free-position menu, the empty bar's *Add a position below*), and on an exception list's add |
| **Setup** | — | the tab a new process opens on: three steps, *Nodes and part* (the *Add process* sheet, parts first; *Change…* opens it again), *First style* (one position at a time: a checklist of the positions, and the open one's part, consume or produce, swap and its picks — paired core node (Index Swap, Sequential A/B), comes from, inbound staging, outbound staging, goes to; *Done · next position* or *Not in this style*; saved by the Styles tab's save once every position is one or the other) and *Run it* (the operator screen, opened). It is finished when the line can run and its screen has been opened (the screen's `last_seen_at`), not at a first changeover. *Skip setup, use Settings* hides it in this browser; *Show setup* brings it back while the process cannot run. A loader's or unloader's process has no Setup |
| **set pick** | buckets | the one list in four boxes — **Positions**, **Inbound**, **Staging**, **Outbound** — each marked by its role's dot (the `--role-*` tokens) with its picks as chips, over one node list, a row a line, with **All · Groups only · Free only** and the name prefixes beside its filter (`shared/set-pick.js`). On *Add process*, its *Change…*, and *Settings › Positions and routing*. Ticking a node into Positions takes it out of the roles |
| **positions on no screen** | On no screen | a process's positions no screen holds. *Settings › Positions and routing* names them, with *Put them on <screen>* for each screen the line has; on a line with none, *+ Add a screen* takes them. A line has one screen, made with the process |
| **exception list** | — | a setting said as its rule once (`2 of 23 positions`) and a row only where a place differs, × to take it off, *+ Add …* after (`exceptionList`, `shared/exceptions.js`). Two uses: *Settings › Light curtain* and *Settings › Counted somewhere else* (each a card's whole subject, drawn bare: no name column), and a recipe group's *Set for this group*. A style's position sets its own in its row's **Advanced** sheet |
| **robot work list** | steps | a position's orders, one robot each, and the steps each is sent (pick up, drop, wait, and the node), as the Edge's request-time builders make them for the draft: the preview's `?steps=1` (`engine/flow_steady.go`). Robot 1, 2, 3 are the orders in the order the Edge makes them; on Sequential A/B, Order A and Order B. Beside First style's open position, and under a clicked row on the Styles tab |
| **Advanced** (a position's) | Set for this style | what a position sets for one style: every row of the Styles tab's positions table ends with **Advanced**, or **Advanced · N set** where it sets something, opening that position's sheet with every setting its swap takes and its value control; edits are the style's draft, saved with Save style. It never asks for the position, and a setting that takes a part starts from the row's. No gear, no list under the table |
| **Tool change** | — | `changeover_evac_nodes`: the positions of this cell cleared for a setup; the changeover waits for *Tooling done*. In a position's **Advanced** sheet |
| **carry-over** | part-full bin | a Tool change's second value, drawn only beside its marks: what happens to a marked position's bin when the next style runs the same part there — *if the part stays*: **Fresh bin**, **Keep it** or **Out and back** (`changeover_carryover_disposition`; Fresh bin is the default). A part that changes is always cleared |
| **Next carrier** | the same for every part on this press | `refill_by`: which robot brings an Index Swap position its next carrier (Robot 1, the default, Robot 2 or Robot 3). It is per style, since it can differ by part; a recipe group carries one value for every part made from it |
| a node name, in full | `PLN_01` → `P01` | the plant named its nodes; a shortened name is a second name nobody can search for. Too long for its box, it is cut in the middle with the full name in the tooltip |

The changeover picker's red pill says what Core answered — **No bin at Core** (at least one part has no available
bin), with Core's own note (`missing PANEL-A`) on the row and as the pill's title — and never "No parts". A style
Core has not checked reads **Not checked at Core**. A pill that says more than its source said is a pill that sends
someone looking for the wrong problem.

### Cancel (an order)

The operator's one word for ending an order before it is done, for Abort and Terminate alike (the owner,
2026-11-25: "abort = cancel too", "one word cancel replaces terminate and abort"), in rendered text: the Edge
Orders page's **Cancel**, its dialog (**Cancel order** / **Keep order**) and its toast; Core's order pop-up's
**Cancel Order** and the list row's **Cancel**, with the same dialog; and the reason a person's cancel carries,
`cancelled by operator`. A cancel button takes the casing of the confirm beside it: **CANCEL** beside
**CONFIRM** on a station screen, **Cancel** beside **Confirm**. Never *Abort* or *Terminate*, except where the
word is the fleet's own command: the RDS explorer, the Test Orders page's terminate command, and Core's **Re-send
Terminate** with its note **Terminate re-sent**, which re-send the fleet's terminate for an order Core has
already ended. A delivered order is not cancelled, its cart being set down: it is confirmed, and the Edge refuses
a cancel of it (`orders.ErrDelivered`). The code says cancel too: Core's (`Engine.CancelOrder`, the route
`/api/orders/cancel`, the data-action `cancelOrder`) and the Edge's (`CancelOrder*`, the route
`/api/orders/{id}/cancel`, the data-action `cancelOrder`); the Edge's old route `/api/orders/{id}/abort` answers
for one release. An older Edge sends `aborted by operator`, which Core classifies as a person's cancel, as it
does the new text.

### State words

What a process or a station is doing is **three words, derived, never stored**:

| Words | When |
|---|---|
| **Changing over** | the process's `target_style_id` is set and differs from its `active_style_id` |
| **Running `<style>`** | otherwise, when a style is running (the station view's `current_style`; the process list's running style) |
| **No part running** | neither |

Changing over is tested first: during a changeover the old style is still the running one, and "Running Style A"
would hide the changeover. Both readers — the station's `stationState` (`operator-render.js`: header, style chip,
footer badge, empty grid) and the Processes list's State column (`processes-desktop.js`) — derive from fields their
payloads already carry, and each surface reads its one derivation so its places cannot disagree.

**Never store a state you can derive.** A stored copy of a fact two other fields already hold can only fall out of
step with them. Before adding a state column or payload field, check whether the words can be computed from what is
already sent; if they can, compute them, in one function per surface.

## Naming Conventions

- **Go structs** use Shingo terms: `domain.Bin`, `domain.Payload`, `domain.Node` (Core), `domain.NodeClaim` (Edge)
- **JSON API fields** use `snake_case`: `bin_type_id`, `payload_code`, `manifest_confirmed`
- **HTML/CSS classes** use `kebab-case`: `tile-loc`, `manual-order-tab-content`
- **Vendor-specific code** (the RDS client `shingo-core/rds` and its fleet adapter `shingo-core/fleet/seerrds`) uses
  the vendor's own terminology
