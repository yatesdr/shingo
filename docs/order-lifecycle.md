# Order Status Lifecycle

Verified against: b3dfbae2

**What this is:** the order lifecycle status vocabulary — every status × who
writes it × who reads it × what the operator sees — then the swap modes that
shape a swap's legs, the departed-leg rule that says when a leg stops being its
cell's business, and the wire crossing between the two machines. Grounded in
`protocol/status.go` (the enum), `protocol/types.go` (`validTransitions` — the
canonical state machine), the Core lifecycle (`shingo-core/dispatch/lifecycle.go`),
the Edge lifecycle (`shingo-edge/orders/lifecycle_service.go`, `manager.go`),
the swap builders (`shingo-edge/engine/material_orders.go`) and the operator
HMI (`shingo-edge/www/static/operator-station/`). The code wins over this doc;
if they disagree, fix the doc.

---

## Two machines, one enum

The order-status enum is a superposition of **two state machines** that share
one string:

- **Core's planning machine** — the truth of *what Core is doing with the
  order*: is it hunting bins, queued behind a capacity gate, handed to the
  fleet, or done? Core's statuses are **planning truth**.
- **Edge's submission machine** — the truth of *what the operator at the line
  sees*: the order envelope was created and submitted, Core acknowledged it,
  a robot is moving, a bin has arrived. Edge's statuses are **submission /
  display truth**.

Most statuses mean the same thing on both sides (a `delivered` order has a bin
at the destination, period). Two are Edge-lifecycle words in practice:

- **`submitted`** — Edge's word for "the order envelope is in my outbox." Core
  has a lifecycle method that *could* write it, but Core's dispatcher never
  produces a `submitted` row; it is Edge-only in practice.
- **`acknowledged`** — on Edge, it means *Core acknowledged Edge's submission*
  (the intake ACK Core sends on accepting the submission). On Core it would mean
  *the fleet acknowledged Core's vendor order* — but the fleet adapter's
  `MapState` (`shingo-core/fleet/seerrds/mappers.go`) maps RDS states to
  `dispatched` / `in_transit` / `staged` / `delivered` / `faulted` / `cancelled`
  and never returns `acknowledged`. Core's `Acknowledge` call site is a
  defensive, never-fires arm (documented as such in
  `shingo-core/engine/wiring_vendor_status.go`). So `acknowledged`, like
  `submitted`, is an Edge-lifecycle word in practice.

Edge mirrors Core's **full** status vocabulary: every status Core pushes,
`dispatched` and `faulted` included, is stored on the Edge row by a single
mapping function (`orders.ApplyCoreStatus`), so the operator is shown the truth
of whichever machine owns the order at that moment.

---

## The ladder

```
pending -> (acquiring) -> [whole hand] -> dispatched -> in_transit -> delivered -> confirmed
                       -> [not whole]  -> QUEUED (with a cause) -> [hand whole] -> dispatched -> ...
                                                                -> [cancelled by operator] -> cancelled
dispatched -> [fleet refused the create] -> QUEUED (fleet_unavailable) -> ...
```

Every order is issued `pending`. Its first hand takes it `pending → dispatched`
in one transaction when the whole hand is had; otherwise it parks
`pending → queued`, with the cause written on the row first. `queued` is the
one place an order rests short of the fleet, and it always carries a cause
(`transition` refuses `→ queued` with an empty `queue_code`:
`WaitWithoutCause`).

What ends each wait, cause by cause, is in [queue-releasers.md](queue-releasers.md).

**Acquiring** is the act between `pending` and `dispatched` — asking for the
whole hand — never a stored status. `protocol.IsAcquiring` = {`pending`,
`queued`} is the scanner's population; `IsWaiting` = {`queued`}.
`IsAcquiring(s)` / `AcquiringStatusSQLList()` in `protocol/status.go` define
it; the scanner's re-check and the complex dispatch entry guard both gate on
it. See [order-builder-dispatch.md](order-builder-dispatch.md).

**`sourcing` is not a status an order can be in.** `protocol.StatusSourcing`
stays as a constant so old `order_history` rows still render; no edge enters
it, and its row in `validTransitions` is `queued`'s outgoing edges, so a row
that still says it is not terminal. Migration v148 moved every `sourcing` order
to `queued`, keeping its own cause or else `waiting_for_material`;
`order_history` is not rewritten. No Core at or above `protocol.FloorCore` sends
the word, so the Edge maps it nowhere (it translated an older Core's push and
snapshot to `queued` until this build); the `.badge-sourcing` class is an alias
of `.badge-queued` so an old row renders.

---

## The lifecycle table

**Status roster** (`protocol/status.go`): `pending`, `queued`,
`submitted`, `dispatched`, `acknowledged`, `in_transit`, `delivered`,
`confirmed`, `staged`, `faulted`, `failed`, `cancelled`, `reshuffling`,
`skipped` — 14 live values, plus `sourcing`, which `AllStatuses()` still lists
for history rows only (see the ladder above).

**Terminal** = no outgoing edge in `validTransitions` (`protocol.IsTerminal`,
derived, not hand-maintained): **confirmed, failed, cancelled, skipped**.

| Status | Scope | Terminal | Core writes | Edge writes | Crosses wire? | What the operator sees |
|---|---|---|---|---|---|---|
| `pending` | shared | no | every door — the INSERT (`orders.Create`) sets it; `ResumeCompound` / `Restart` (reshuffling → pending) | local create | no (each side's own zero value) | Submit button on Edge list; Core UI badge |
| `sourcing` | history only | no (its row is `queued`'s) | nothing (v148 moved live rows to `queued`) | nothing (a word Core sends is not mapped) | no: no Core at or above `protocol.FloorCore` sends it | old history rows render as the `queued` badge (`.badge-sourcing` alias) |
| `queued` | shared | no | `Park` (cause first; via `ParkAndTell` at a door, the scanner's park, `DemoteAfterFleetRefusal`) | `ApplyCoreStatus` (Core's `order.update`) | yes (`order.update`, once per park, with the reason) | "IN QUEUE: \<queue_reason\>"; badge on both lists |
| `submitted` | Edge-only (in practice) | no | not produced by the dispatcher | local create auto-submit, `SubmitOrder` | no (Edge-local) | Edge UI badge; absent from window cards |
| `dispatched` | shared | no | `Dispatch` (the CAS claim, taken before the fleet create) | **`ApplyCoreStatus`** (live push + snapshot) | yes (`order.update` + snapshot) | Core filter chip; Edge mirrors when Core pushes it |
| `acknowledged` | Edge-only (in practice) | no | defensive `Acknowledge` arm — never fires (`MapState` doesn't return it) | `ReplyAck` (Core's intake ACK, before the acquire) | yes (`order.ack`) | HMI: **"ACKNOWLEDGED"** — its own step, NOT "IN TRANSIT" |
| `in_transit` | shared | no | `MarkInTransit`, `Release`, `MarkFaultedRecovered` | `ReplyWaybill` (waybill + ETA) + `ApplyCoreStatus` | yes (waybill + `order.update`) | "IN TRANSIT" + ETA pill |
| `staged` | shared | no | `MarkStaged` | `ReplyStaged` (`order.staged` envelope) | yes (`order.staged`) | Release button + expiry countdown |
| `delivered` | shared | no | `MarkDelivered` | Core's word (`order.update`); `HandleDeliveredNotice` keeps the bin id and where it rests (`order.delivered`) | yes (`order.delivered`) | Confirm button; HMI "DELIVERED" |
| `confirmed` | shared | **yes** | `ConfirmReceipt`, `CompleteCompound` | operator confirm (`ConfirmDelivery`), or `ApplyCoreStatus` force (Core-side confirm) | yes (receipt Edge→Core) | disappears (done) |
| `faulted` | shared | no | `MarkFaulted` (RDS FAILED, grace period) | **`ApplyCoreStatus`** (live push + snapshot) | yes (`order.update` + snapshot) | amber left-edge border on the orders list |
| `failed` | shared | **yes** | `Fail` | `ReplyError` (`order.error`) | yes (`order.error`) | stays visible (retry/ack) |
| `cancelled` | shared | **yes** | `CancelOrder` | Core's word (`order.update` cancelled) for an order Core has told; the cancel door (`AskCancel`) asks and ends nothing itself, except an order no word of Core's has reached, which it ends at the tap | yes (both directions) | disappears |
| `reshuffling` | shared | no | `BeginReshuffle` | snapshot arm only | snapshot at reconnect | Core filter chip; HMI mostly n/a |
| `skipped` | shared | **yes** | `Skip` (no source bins) | `HandleSkipped` (`order.skipped`) | yes (`order.skipped`) | "Auto-skipped" chip, not an alarm |

**Scope key:** *shared* = the string is shared vocabulary; both sides validate
against `validTransitions`. *Edge-only (in practice)* = Core has the constant
and the edges in the table (Edge validates against them) but never produces a
row in that status.

---

## Core's planning machine

Core owns the order from intake through fleet handoff and terminal resolution.
Pre-fleet it acquires: `pending` → `dispatched` when the whole hand is had, or
`pending` → `queued` to wait with a cause; at dispatch it hands off to the
fleet (`dispatched` → `in_transit` → `staged` / `delivered`); faulted is a
grace-period branch; reshuffling is the compound-parent loop. Every edge below
is a row in `protocol.validTransitions` (the full table, under a drift test, is
in [order-state-machine/transitions.md](order-state-machine/transitions.md)).
The diagram draws the statuses a `LifecycleService` method writes; an edge's
label is the actions `actionMap` fires on it, and an unlabelled edge is a pure
transition (status write and audit only).

<!-- generated: shingo-core/dispatch/lifecycle.go actionMap -->

```mermaid
stateDiagram-v2
    [*] --> pending

    pending --> queued
    pending --> dispatched
    pending --> reshuffling
    pending --> cancelled: fireCancelled
    pending --> failed: fireFailed
    pending --> skipped: fireSkipped

    queued --> acknowledged
    queued --> dispatched
    queued --> in_transit
    queued --> reshuffling
    queued --> cancelled: fireCancelled
    queued --> failed: fireFailed
    queued --> skipped: fireSkipped

    acknowledged --> dispatched
    acknowledged --> in_transit
    acknowledged --> staged
    acknowledged --> cancelled: fireCancelled
    acknowledged --> faulted: fireFaulted
    acknowledged --> failed: fireFailed

    dispatched --> in_transit
    dispatched --> staged
    dispatched --> delivered: fireCompleted
    dispatched --> cancelled: fireCancelled
    dispatched --> faulted: fireFaulted
    dispatched --> failed: fireFailed

    in_transit --> delivered: fireCompleted
    in_transit --> staged
    in_transit --> cancelled: fireCancelled
    in_transit --> faulted: fireFaulted
    in_transit --> failed: fireFailed

    staged --> in_transit
    staged --> delivered: fireCompleted
    staged --> cancelled: fireCancelled
    staged --> faulted: fireFaulted
    staged --> failed: fireFailed

    faulted --> in_transit: fireFaultedRecovered
    faulted --> delivered: fireCompleted
    faulted --> failed: fireFailed
    faulted --> cancelled: fireCancelled

    delivered --> confirmed: fireCompleted
    delivered --> cancelled: fireCancelled
    delivered --> failed: fireFailed

    reshuffling --> confirmed: fireCompleted
    reshuffling --> pending: fireResumed
    reshuffling --> cancelled: fireCancelled
    reshuffling --> failed: fireFailed

    cancelled --> [*]
    failed --> [*]
    skipped --> [*]
    confirmed --> [*]
```

<!-- /generated -->

Notes on the Core machine:

- **`acknowledged` is drawn because `Acknowledge` can write it, and it never
  does** — `MapState` never produces it; Core's vendor ladder starts at
  `dispatched`. The `acknowledged → {...}` edges exist in the shared table
  (Edge uses them) but Core never enters the state.
- **`submitted` is not drawn** — Edge's word; Core never writes it.
- **Reshuffle loop:** `reshuffling → pending` (`ResumeCompound`, `Restart`) is a
  complex parent going back to the ladder's start when its dig finished or was
  dissolved. It is not waiting on anything, so it does not say `queued`:
  `Restart` clears the old cause, and `fireResumed` hands the parent to engine
  wiring, which runs its one acquire and tells the station where it landed
  (`queued` through its park, or `dispatched`). Simple-retrieve compounds
  terminate at `confirmed`. `reshuffling → queued` is not an edge.
- **`dispatched` is the fleet's yes, written once** (`LifecycleService.Dispatch`,
  with the vendor id). While Core asks the fleet the order keeps its status and
  holds an ask (`orders.asked_vendor_order_id`, [Ask](terminology.md#ask)), and
  no status move but an ending lands on it. A refusal closes the ask and demotes
  the hand in one transaction, then `DemoteAfterFleetRefusal` ("armor off, paper
  kept") writes the caller's cause and parks a `pending` order `queued`; a
  `queued` one stays, told only if its cause changed. The caller names the cause
  (`fleet_unavailable`, or the scanner's ngrp-resolve carve-out); an empty code
  is refused and nothing is undone. `dispatched → queued` is not an edge. A
  redirect writes no status: `HandleOrderRedirect` refuses anything not at rest
  before the fleet, an order being asked for included.
- **Doors.** The wire door (`HandleOrderRequest`) and complex intake write
  plan facts on the row after its INSERT, so each holds the scanner's lock
  across its issue, its apply and its one acquire (`dispatch/door.go`), and a
  periodic pass never acquires a half-applied row; the home clear's re-run
  takes the same lock (`RerunClearsFor`). A door whose row is whole at its
  INSERT holds no lock to issue it: a Core ask takes the lock for its one
  acquire (`AcquireStanding`, a resumed parent's too), a bin move acquires through the scanner's
  `AcquireOne`, and a carried-bin recovery, its robot pinned in the row,
  dispatches in its own call. A door whose decision is
  already a wait (dropoff gate, finder wait, unresolved group) parks the order
  itself (`ParkAndTell`). The station is not told `queued` for an order that
  never waited; a park sends one `order.update` `queued` with the reason, and a
  door asks for no scan pass of its own.
- **Coming back.** From its start Core sends no robot until it has read what
  waited on `shingo.orders` while it was away: a request's cancel may be behind
  it. An order born then, or whose dig ends then, stays `pending`
  (`messaging.Client.CatchingUp`, `Scanner.HoldWhile`). A home's clear read then
  is recorded and chooses no arm. Then each press that waited gets one try
  (`acts.Runner.CaughtUp`), so a LOAD made meanwhile is done before a pull can
  take its bin as an empty; and then the pass Core asks for sends the orders, and
  the clears' re-run chooses for the homes (`Engine.caughtUp`).
  - A message Core had to hold, its database away (`Client.Hold`), starts the
    same wait again, for what came meanwhile.
  - It ends without the rest 90 s after the start with no message, 30 s after the
    last with no other, and 30 s into the presses' tries, each said in the
    journal. A first message alone ends it at once. Past two minutes the freeze
    alarm says how long robots have waited.
  - A cancel still in its station's own outbox is not on the topic: Core cannot
    wait for it.

---

## Edge's submission machine

Edge owns the order envelope from local creation through operator confirmation.
It mirrors Core's planning status when Core pushes it (via `ApplyCoreStatus`),
and independently tracks its own submission lifecycle
(`pending` → `submitted` → `acknowledged`). `dispatched` and `faulted` appear
here because Core pushes them over `order.update` and the mapping stores them. Edge never stores `sourcing`: no Core
at or above `protocol.FloorCore` sends it, and the mapping does not map it. The diagram is
every edge of `validTransitions` between the statuses an order born `pending`
can reach; who writes each status on Edge is the lifecycle table's Edge column.

<!-- generated: protocol/types.go validTransitions -->

```mermaid
stateDiagram-v2
    [*] --> pending

    pending --> submitted
    pending --> queued
    pending --> dispatched
    pending --> reshuffling
    pending --> cancelled
    pending --> failed
    pending --> skipped

    submitted --> acknowledged
    submitted --> queued
    submitted --> cancelled
    submitted --> failed
    submitted --> skipped

    queued --> acknowledged
    queued --> dispatched
    queued --> in_transit
    queued --> reshuffling
    queued --> cancelled
    queued --> failed
    queued --> skipped

    acknowledged --> dispatched
    acknowledged --> in_transit
    acknowledged --> staged
    acknowledged --> cancelled
    acknowledged --> faulted
    acknowledged --> failed

    dispatched --> in_transit
    dispatched --> staged
    dispatched --> delivered
    dispatched --> cancelled
    dispatched --> faulted
    dispatched --> failed

    in_transit --> delivered
    in_transit --> staged
    in_transit --> cancelled
    in_transit --> faulted
    in_transit --> failed

    staged --> in_transit
    staged --> delivered
    staged --> cancelled
    staged --> faulted
    staged --> failed

    faulted --> in_transit
    faulted --> delivered
    faulted --> failed
    faulted --> cancelled

    delivered --> confirmed
    delivered --> cancelled
    delivered --> failed

    reshuffling --> confirmed
    reshuffling --> pending
    reshuffling --> cancelled
    reshuffling --> failed

    cancelled --> [*]
    failed --> [*]
    skipped --> [*]
    confirmed --> [*]
```

<!-- /generated -->

Notes on the Edge machine:

- **`ApplyCoreStatus`** (`shingo-edge/orders/lifecycle_service.go`) maps Core's
  pushed status onto the Edge row. It is a MIRROR, not a gate: its arms are
  `queued` / `dispatched` / `in_transit` / `faulted` →
  `ForceTransition` — Core owns the status, Edge adopts it, including backward
  moves like `in_transit → queued`. The one guard: a stale fleet push onto an
  already-terminal Edge row is ignored, never resurrects a finished order.
  `confirmed` also force-adopts here — the one terminal fact the fleet never
  reports (Core's stuck-delivered sweep, compound-child auto-confirm, operator
  force-confirm). `staged` / `delivered` / `failed` / `cancelled` / `skipped`
  are **no-ops here** — they are owned by dedicated envelopes (`order.staged`,
  `order.delivered`, `order.error`, `order.skipped`, `order.cancelled`) that
  carry the extra fields (the bin id, reason) this generic mapping
  does not have. `sourcing` is not mapped (neither `ApplyCoreStatus` nor
  `ApplyCoreStatusSnapshot` writes it): no Core at or above `protocol.FloorCore`
  sends it.
- **A resumed parent** leaves `reshuffling` on Core for `pending`, and Core
  never pushes `pending`. The Edge hears where its acquire landed instead:
  `queued` through the park's one update, or `dispatched` (pushed for a
  coordinated parent through the forced `ApplyCoreStatus` arm; for a plain one
  the acquire's own ack and waybill walk the mirror forward on the reply path).
- **Validation lives on the reply path, not the push.** The dedicated-reply
  path (`HandleDispatchReply` → `mirrorTransition`) validates against
  `validTransitions`; when the mirror has skipped steps it catches up in one
  forced move, ticketed as a `MIRROR JUMP` history row unless the jump is on
  the expected-silence list. The generic push validates nothing and forces:
  a validating push would let one dropped intermediate push (a `dispatched`
  that never arrived) freeze the mirror behind a robot that is already staged.

---

## Swap modes

A bin sits at a station and is consumed (parts removed) or filled (parts
added). When it is spent, the outgoing bin leaves and a replacement arrives:
one cycle, whichever way the station works. The claim's **role** decides which
way bins flow — full in / empty out (`consume`), empty in / full out
(`produce`). The claim's **swap mode** decides the robot choreography.

### Triggering

A cycle starts when an operator presses the station card's request, or, with
the claim's `auto_reorder` on, when the Edge's level sweep (`sweepNodeLevel`)
finds the cell's level breached and nothing already on its way to it. The
level sweep is in [uop-threshold-replenishment.md](uop-threshold-replenishment.md).

### The modes

A swap mode names a **step-list shape and nothing else** (the `SwapMode` type
comment, `protocol/swap_mode.go`). Gates read the steps, or a property declared
on the claim — never the mode name.

Four modes may be configured on a style node claim —
`protocol.ConfigurableSwapModes()`. A fifth, `manual_swap`, exists on the wire
and in memory but is never stored. The mode applies equally to both roles.

**Sequential** (`sequential`) — One robot handles the swap in two phases. Order
A drives to lineside empty, holds, waits for operator release, picks up the
outgoing bin, and delivers it to the outbound destination — three steps
(`BuildSequentialRemovalSteps`). Order B is created when the station's release
of Order A at the line goes out (`ensureSequentialBackfill`), not before, and
delivers the replacement from the inbound source in two steps
(`BuildSequentialBackfillSteps`).

A Sequential position with no partner (`paired_core_node` blank) is a **one-node
line**: the same two orders at its own node, which stands empty from Order A's
lift until Order B sets the next bin down. Nothing on it flips or parks; every
count tick is charged to its bin. Its changeover is one order at the node, as
a pair's active side: wait for the release, lift, drop at the outbound
destination, fetch the incoming style's carrier, set it down
(`buildSequentialPerPositionSwap`); a drop or an add is the plain one. The
save takes the blank with a one-line warning, the guard against a partner
forgotten on a real A/B line.

**Two Robot** (`two_robot`) — Two robots work concurrently. Robot A (resupply)
picks the replacement from the inbound source, drops it at inbound staging, and
holds *there*; Robot B (removal) drives to lineside and holds. Edge releases B
first, then A (`BuildTwoRobotSwapSteps`). With **No staging** (inbound staging
blank) Robot A drives to the inbound source and holds under the replacement,
lifting it there at the release (rule 6, `normalWaitsAt`); a source that is a
node group is waited at the member Core resolves for the pickup after the wait.
The save refuses it where the source is a lane or a keep-staged spot is set
(`CoreNodeKinds.NoStagingRefusal`), and stores a staging equal to the source as
blank. Core can hold that wait at a node group: a station wait followed by a
pickup at the same group takes the slot the pickup resolves to, one lookup by
the pickup's rules (an empty on a produce line, stock of the part on a consume
line), so the robot waits at the member it lifts at (`waitHeldAtPickup`,
`shingo-core/dispatch/plan/complex_steps.go`). When that slot is in a lane, the
wait is the lane entry: the robot stands at the group's waiting spot until the
lane is clear, then goes in to wait under the bin (`spliceLaneWait`); a bin
behind a blocker is dug out first, the order waiting in `reshuffling` with
nothing sent. A pickup or a wait naming a lane itself is refused at Core's door,
in the save's words (`MsgLaneIsNotASource`). `BuildSwapDispatch` refuses
the pair without an outbound destination: the evac leg's dropoff is
unrecoverable once the supply leg has shipped.

**Two Robot Press Index** (`two_robot_press_index`) — A press with two
positions, where bins index forward through the press rather than swapping in
place. Requires `paired_core_node` (the back position) and an outbound
destination. R1 `wait(A) → pickup(A) → dropoff(outbound) → pickup(source) →
dropoff(B)`, R2 `wait(B) → pickup(B) → dropoff(A)`
(`BuildTwoRobotPressIndexSwapSteps`). The operator releases the pair once; a leg
that sets a bin down where its partner has still to lift is held until that
lift, unless Core says the two may go together (G7 of `release.PlanAct`). The
`refill_by` flip (Robot 2, `index_robot`) moves the supermarket trip from R1 to
R2 without moving the press pickup or dropoff.

**Single Robot** (`single_robot`) — One robot executes a **nine**-step sequence
using both staging nodes: pickup from inbound source → drop at inbound staging →
drive to lineside and hold → pickup outgoing → park it at outbound staging →
pickup replacement from inbound staging → deliver to lineside → pickup outgoing
from outbound staging → deliver to outbound destination (`BuildSingleSwapSteps`).

**Manual Swap** (`manual_swap`) — not a choreography. It names a place a
forklift driver works: a loader or unloader window. Core owns the topology and
`domain.Loader.SynthClaim` stamps this mode onto an in-memory claim purely so
the loader branches engage; nothing persists it, and `ConfigurableSwapModes`
excludes it. Ask the loader question of the claim
(`domain.NodeClaim.IsLoaderNode` on Edge, `plantspec.Claim.IsLoader` on Core),
not of the mode field; `TestLoaderQuestionHasOneDerivationPoint` holds those
two as the only readers.

A sixth constant, `simple`, is retired: `UpsertClaim` and `plantspec.Validate`
reject it, and a legacy row that carries it is read as a type with no swap of
its own (`protocol.SwapModeSimple`, `noSwapOfItsOwn`). A **seventh** value,
`press_position`, is the in-memory per-position fan-out marker and must never
persist.

There is no default. `swap_mode` is `TEXT NOT NULL` with no DDL default
(`shingo-edge/store/schema/baseline.sql`), and `UpsertClaim` rejects both a
blank value and anything outside `ConfigurableSwapModes()` with
`protocol.ErrInvalidSwapMode` — a 400, not a silent normalization.

The **wire and runtime** field that carries a swap mode on a dispatched order is
spelled `cycle_mode` (`SwapDispatch.CycleMode`, `shingo-edge/engine/swap_dispatch.go`).
It holds a `protocol.SwapMode` value. The configured field on a claim is
`swap_mode`; "cycle mode" is not a separate vocabulary.

### Roles

| | Consume | Produce |
|---|---|---|
| **Incoming bins** | Full (parts to use) | Empty (capacity to fill) |
| **Outgoing bins** | Empty (spent) | Full (finished goods) |
| **Inbound pickup** | a full bin of the claim's part | an empty carrier: the step is flagged `Empty` (`refillPickup`) |

The role is the claim's (`consume` or `produce`). Operators do not configure
retrieval direction directly.

### Operator interactions

The station card (`cellCardAction`) offers one action at a time: a request when
the cell is idle (REQUEST MATERIAL, REQUEST EMPTY or REQUEST SWAP), RELEASE
while a leg is staged at the line, and CONFIRM when the replacement is delivered
by a leg that does not auto-confirm (the confirm rule is under
[Departed legs and cell-done](#departed-legs-and-cell-done)). A request is
offered whether or not `auto_reorder` is on. What the cell's count reads once
the replacement lands is the UOP model's: [uop-architecture.md](uop-architecture.md).

### Releasing a swap pair

A two-robot pair (`two_robot` or `two_robot_press_index`, `store.ReleasesAsPair`) is released as one: the board shows
its RELEASE from `store.ComputeSwapReady`, and the click runs `Engine.ReleaseStagedOrders` (`/release-staged`). Both
resolve the pair through `store.ResolveSwapPair`, so the button and the click name the same two legs: the runtime
row's `StagedOrderID` and `ActiveOrderID`; else the node's two staged legs, linked to each other by
`sibling_order_id`; else the changeover task's `OldMaterialReleaseOrderID`, with the missing half read off the found
leg's sibling pointer. A node with no linked pair (a drop, a single leg) reads not ready, and the click is refused.
So is a pair with a leg that is being ended: its cancel is sent, or a changeover waits on Core to clear it
(`release.endingGate`).

The resolver's names are positional: the staged slot is the evac and the active slot the supply. That is
`two_robot`'s shape, and it is inverted for `two_robot_press_index`, where R1 (the first leg) clears the press and R2
indexes the fresh bin on; a `refill_by` flip moves the supermarket trip between the legs, not the press pickup and
dropoff. `ComputeSwapReady` does not care which is which: for press-index, either staged leg shows the button. The
release does care, because the evac carries the operator's disposition: `Engine.loadPairLegs` relabels the legs from
their steps (`Engine.classifyLegs`: the leg that places a bin on the process node is the supply) and keeps the
positional names only when the steps cannot tell.

Guards: `TestResolveSwapPair_FindsThePairFromTheDurableRecord`, `TestComputeSwapReady_AnswersFromTheClicksResolver`,
`TestComputeSwapReady_PressIndex_EitherLegStaged`, `TestClassifySwapLegsBySteps_ClassifiesAWellFormedPair`,
`TestReleaseStagedOrders_FullDispositionGoesToTheEvacLeg`.

### Node configuration

Each swap mode reads a set of node assignments off the claim. Nodes can be
configured as a specific node or a node group (Core resolves to a physical node).
What each mode makes of each field is
`claimrules.Steady` (`shared/claimrules`, which the Edge reads as `flowspec.Steady`
in `shingo-edge/domain/flowspec`): a **required** field left
blank is refused at save, on the field (`BlankRouting`: "*mode*
requires *field*"), and by the copy and the restore of a style; a **forbidden**
one is cleared by the editor, and refused at save where the server has a rule
for the field (`StrictModes`); a **used** one is saved as entered. A row stored
blank before the save asked still loads and starts: `BuildSwapDispatch` refuses
the staging, paired, destination and source blanks again at dispatch
(`requireOutboundDestination`, `requireInboundSource`, `normalSwapNeeds`), so its
next swap waits at the station, which names the blank field.

| Claim field | Sequential | Two Robot | 2-Robot Press Index | Single Robot |
|---|---|---|---|---|
| `inbound_source` | **required** | **required** | **required** | **required** |
| `inbound_staging` | used (a tool change) | used (blank: No staging, waits at the source) | used | used (both or neither: No staging, the direct trip) |
| `outbound_staging` | used (a tool change's Out and back) | used (a tool change's Out and back) | used (a tool change's Out and back) | used (both or neither) |
| `outbound_destination` | **required** | **required** | **required** | **required** |
| `paired_core_node` | used (blank: one node) | forbidden | **required** (back position) | forbidden |
| `payload_code` | **required** | **required** | **required** | **required** |

- **Inbound source**: where replacement bins come from (e.g. a supermarket node
  group). For a produce claim the inbound pickup is flagged Empty, so it pulls a
  fresh carrier rather than a full payload bin. A claim's `keep_staged_node`
  (used in every swap mode) keeps a spare standing: Core takes that one, or
  waits for one on its way there, and fetches from the source otherwise.
- **Inbound staging**: new material stages here before delivery.
- **Outbound staging**: old material parks here after removal (the single-robot
  shuffle's second hand).
- **Outbound destination**: where outgoing bins are sent (e.g. empty bin
  storage, wash area, or shipping). Every leg is aimed at its claim's value; a
  carrier of another part is sent to its own claim's outbound by Core, which
  holds the bin, when it is lifted (`otherPartHome`,
  `shingo-core/dispatch/place_by_contents.go`).

### A drop onto the slot a committed lift vacates

A swap leg's drop may land on a node a lift committed to happen first empties: its own earlier pickup there, or
its sibling's. Every site that asks "will this node be clear when this set-down reaches it" asks
`plan.Planner.ClearAtStep`: the loader park's spot (`placeSetDown`), its vacated arm (`placeVacated`), the
final-drop gate, the exclusive-dropoff gate and the group arm (`plan.VacatedGroupChild`). It answers with a
`plan.Credit` naming why (`plan.CreditBy`):

| Credit | The node is clear because |
|---|---|
| Empty | nothing stands on it at the step |
| Own | the leg's own earlier pickups there take every bin (`plan.BinsAtStep`) |
| Sent | the one bin left is lifted by the sibling's pickup there, sent to the fleet at dispatch |
| Standing | the one bin left is lifted by the sibling after it waits standing on that node |

For Sent and Standing the sibling is live, the bin is held by it or by nobody, and the sibling's last pickup or
drop at the node is the lift of that bin: a sibling that lifts, sets back down and lifts again vacates nothing
until then. A lift after a wait at another node is no credit. A synthetic node, a lane or a lane slot is not
credited: lane holds are per order, and two orders on one mouth deadlock.

- **What each asker takes.** The park's spot takes any clear credit. An asker that re-points a drop or passes a
  gate takes what grants: an own lift of the one bin, or a Sent lift by a sibling in this pass that holds it. Every
  Sent credit the sibling holds and Core can hold is stamped (`plan.StampOf`), so Core holds the set-down's
  release until the fleet reports the lift; an own lift is stamped only on a fungible drop. Both gates, the group
  arm and the group pick's swap rung also take a Standing credit, unstamped: it rides the step in memory
  (`Step.Credit`) and the hand's slot claim credits the sibling's bin.
- **Asked only where the answer would be a wait**, but for the swap rung: every other asker keeps its answer and
  asks this only in the branch that would park, so a free slot wins. The swap rung is asked first, of a member
  pinned to the cart's part.
- **Mutual stamps do not wedge:** a Sent lift is sent at dispatch, before either leg's first wait. Mutual Standing
  waits are possible (two legs each standing on the node the other sets down on); at a storage node the hand
  cannot take them, so they wait.
- **The stamp validates itself.** A Sent grant is a promise about order that the fleet does not keep, so Core keeps
  it: a station release whose segment drops on a stamped node whose bin has not left is held
  (`dispatch.CoreOwnsWaitAt`), and Core appends the segment once the bin is lifted off
  (`shingo-core/dispatch/vacate_hold.go`). A stamp is honoured only while its step still drops on its node
  (`plan.StampHonoured`), so a writer that re-points a drop and forgets to clear the stamp leaves one that no
  longer counts. The sibling stamp (`plan.VacateKindSibling`) and a home clear's stamp (Partner 0) are not grants.
- The planner decides and writes nothing: the dispatcher stamps the persisted plan, logs the grant and asks its
  own in-flight question.

---

## Departed legs and cell-done

A swap leg goes terminal when its *robot* finishes, often at a supermarket
minutes after the cell it served was already balanced. So a leg carries a
second, earlier fact: **DEPARTED**, meaning it has stopped being the cell's
business while still being a live order.

Departure is a **conjunction of two facts**, and the second one is the part a
positional rule cannot see:

1. **The robot has left the cell's NODES.** The fleet has confirmed the last
   pickup or dropoff of the leg's `steps_json` at a node of the claim's cell
   set (`protocol.Departed` over the steps after it; a wait is neither) —
   `CoreNodeName`, both paired index positions, and both staging nodes (a leg
   still holding a staging slot has not left, however far its robot has driven).
   `orders.cell_left_at` records it.
2. **The leg's own PLACEMENT at the line position is recorded.** A leg that
   leaves a bin on `claim.CoreNodeName` (`protocol.PlacesBinAt` over its steps —
   the same predicate that decides the confirm receipt) owes the cell a carrier,
   and it owes it until the Edge has a bin bound at that cell. `active_bin_id` is
   the record.

`orders.departed_at` is stamped only when both hold. `engine/leg_departure.go`
derives all of it from the steps and **never from `claim.SwapMode`**: a rule
keyed on the mode is a claim about every future mode that nothing checks.

**Why the second fact is not redundant.** For most legs the two land together
and (2) is already true when (1) fires. They separate for `single_robot`: step 7
places the fresh carrier on the line, step 8 lifts the spent one off
OutboundStaging, and step 8 is the *last cell step*. So the leg leaves the
cell's nodes one step AFTER it has placed and BEFORE that placement is on the
books. A leg stamped departed in that window disappears from every admission
reader while the position it just filled still reads empty to Core telemetry —
the level sweep asks again, and the second swap lifts the bin the first has just
set down. That is the double-supply race, re-entered from the other side, and
closing it is what the conjunction is for.

**The placement witness is node-scoped**: the cell's runtime shows a bin at
`claim.CoreNodeName` (`cellPlacementOutstanding`). That is unambiguous because
exactly one leg per cycle places at the line, which
`TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement` fails the build over. An
order-scoped witness would need `OrderUUID` on `protocol.UOPAdjustment`, a wire
change no call site needs yet.

**Four proof events**, not two:

| Fact | Event | Where |
|---|---|---|
| left the cell's nodes | `BinPickedUp` at the departure node | `stampDepartureIfLeftCell` |
| left the cell's nodes | `IsTerminal` | a leg whose last cell step is its own final step never stamps; terminal covers it |
| placement recorded | `transit.bin_landed` from Core's intermediate dropoff | `settleCellPlacement`, wired in the landing verb (`landCarrier`) |
| both, for a plan that places nothing on the line | an `order.update` carrying new steps whose rest (`steps[done:]`) neither lifts nor sets down at a cell node | `planRowOf`, written in Core's word's one statement (`orders.ApplyCoreWord`) |

The fourth is Core changing the plan (a supply redirected home): the new
steps, their facts, the delivery node and the receipt rule replace the
create's, and a rest that has left the cell departs the leg at once
(`protocol.Departed`). A new plan that still sets a bin on the line departs
by the first three, which wait for the placement's record. An order update
with no steps changes none of it, so an older Core changes nothing.

Whichever of the two facts arrives second completes the departure, so **arrival
order does not matter**. In the ordinary case the bind lands first (the outbox
drains `ORDER BY id` onto one partition) and the stamp is immediate; the second
trigger is the safety net, not the path.

A leg's last cell step is either a pickup with steps after it (stamped) or its
own final step (terminal covers it; `departed_at` stays NULL for life). Any
other shape is unprovable — not stamped, blocks until terminal, logged as
`departure unprovable`. A pickup Core cannot attribute to one of the order's
carts (`resolvePickupBinRow`) lifts nothing and sends no `BinPickedUp`, so it
stamps nothing; fail-closed, the leg waits for terminal. A leg that left the cell's nodes with
its placement unrecorded gets its own sentence — *"left the cell at X but its
own placement at Y is not recorded — the cell stays shut until it lands"* — so a
cell held by this rule always says what it is waiting for.

Neither stamp is ever cleared. That is safe for `cell_left_at` because a
replayed `BinPickedUp` is a no-op in the WHERE clause, and for `departed_at`
because a stamped leg has no cell step left to replay — the standard's
pickup-or-final assertion keeps that true.

**Every reader of "is this cell busy"** asks `orderWorksTheCell` (non-terminal
AND not departed). They must never disagree:

| Reader | Asks about |
|---|---|
| `CanAcceptOrders` | the runtime slots |
| `hasActiveSwap` | the runtime slots |
| `binComing` (REQUEST: an order still to set a bin down here) | the live rows that name the line, from any process node |
| `sweepNodeLevel` (auto-reorder) | the durable rows at the node |
| Station card (`cellCardAction`) | the orders it lists, as `!o.departed && !o.elsewhere` |
| `clearTasks` (a changeover's waiting position, `planClearPositions`) | the process's live rows at the position's positions, the changeover's own left out |
| `oldOrdersOf` (what a changeover still clears: no RELEASE, and the act asked again) | the process's live rows at the positions it changes, its own left out |
| `finishCancelIfClear` (a cancelling changeover) | the process's live rows of the changeover's own origin, at the positions it changes |

Auto-reorder and the card excuse an order for another of the line's positions
(`worksTheCell`), and REQUEST passes it over, as it brings the line none: a bin coming to its keep-staged spot or to a position
behind an index line's front, or a wrong bin going home off that spot. None
touches the line or departs, and any may wait at Core for hours. The server marks
them for the card (`Order.Elsewhere`).

`cell_left_at` is NOT one of these. It is not an admission answer on its own —
its only reader is `settleCellPlacement` — and a reader that asked it instead of
`departed` would be re-opening the window this closes.

The card still *lists* a departed leg as `TO MARKET` — control goes, information
stays. Its one exception is `delivered`, which falls back to a departed
non-auto-confirm leg: single_robot places on the press at step 7, departs at
step 8 once that placement is recorded, is `delivered` at step 9, and that
CONFIRM is the cycle's only receipt.

**CONFIRM belongs to the leg that placed on the press**: a leg auto-confirms iff
it leaves no bin on `claim.CoreNodeName`. Exactly one receipt per cycle, every
mode, both flip states. `confirmPolicy` derives each order's
`AutoConfirm` (`SwapOrder`) from that order's steps, never from which robot it
is: the `refill_by` flip moves the supermarket trip between R1 and R2,
so a flag set by position would ask the operator to sign for a tote standing at
the supermarket.

A changeover's legs all auto-confirm (`assignSwap`), whatever `confirmPolicy` would say of a supply that ends on
the line. Its receipt is the cutover, and `openPostCutoverVerify` after it, which watches the press's live CATID
against the entering style and puts a mismatch in front of the operator. The shared Ready wait is a release: it
holds the robots until the operator starts them and signs for nothing.

A new swap mode is a new step builder and inherits all of it for free, or it
fails one of three walkers in `shingo-edge/engine/swap_leg_standard_test.go`:
`TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement` (departure provable +
exactly one receipt) and `TestEveryChangeoverLegDepartsProvably` walk
`ConfigurableSwapModes` x both flip states, and
`TestOnlySingleRobotDepartsWhileItStillOwesAPlacement` pins WHICH legs both
place at the line and depart by pickup — the shape the conjunction exists for.
That set is `{single_robot leg A}` in steady state and
a `single_robot` line's one changeover order (`swap.singleRobot`, in the evac
slot, B); a type with no changeover trip of its own is refused by name. A builder that joins the set has
to come to that test and say so.

The honest fixes for a red build on the departure half: end the leg at the cell,
make its last cell step a pickup, or teach `legDepartsAt` a new proof event
**and add it here**.

---

## The wire crossing

Core and Edge are two processes (one Core for the plant, an Edge at each
line). They communicate over Kafka order-channel envelopes. The two machines
agree on the enum but each owns different transitions; the wire is where they
reconcile.

**Core → Edge:**

- `order.ack` — Core's intake ACK. Sent at complex intake before the scanner
  runs; on the plain retrieve path it rides `notifyEdgeDispatched` alongside
  the waybill after a successful create. Edge writes `acknowledged`.
- `order.update` — carries `status` + `detail` + `queue_reason` (+ ETA into
  `in_transit`). Edge routes the status through `ApplyCoreStatus`
  (`HandleOrderUpdate` → `HandleCoreStatusPush`); `queued` /
  `dispatched` / `in_transit` / `faulted` update the Edge row, while ETA
  and `queue_reason` are side-written regardless. A park sends one `queued`
  update with the reason; an order that never waited is not told `queued`.
- Dedicated envelopes for the statuses the generic mapping does NOT own:
  `order.waybill` (waybill id + ETA → `in_transit`), `order.staged` (→
  `staged`), `order.delivered` (→ `delivered`, with the bin id),
  `order.error` (→ `failed`), `order.skipped` (→ `skipped`, also advances a
  linked changeover node task), `order.cancelled` (→ `cancelled`).
- `OrderStatusSnapshot` — at startup reconciliation, Edge asks Core for the
  authoritative status of its active orders and force-reconciles each row
  (`ApplyCoreStatusSnapshot`).

**Edge → Core:**

- Order submission (the envelope in Edge's outbox).
- `order.cancel` (a cancel; it asks, `OrderCancel.Intent`, for an order Core has told, and it takes the order's
  submission back off the outbox if that has not been sent), `order.redirect` (delivery-node change),
  `order.release` (release-from-staging), and the delivery receipt
  (`order.receipt`, confirmed with final count).

```mermaid
flowchart LR
    subgraph Core[Core - planning machine]
        CPlan[pending / queued]
        CFleet[dispatched -> in_transit -> staged / delivered]
    end
    subgraph Edge[Edge - submission machine]
        ESub[submitted -> acknowledged]
        EMirror[mirrors queued / dispatched / faulted / in_transit]
        ETerm[staged / delivered / confirmed]
    end

    CPlan -- "order.update (status+reason)" --> EMirror
    CPlan -- "order.ack" --> ESub
    CFleet -- "order.waybill / staged / delivered" --> ETerm
    CFleet -- "order.update (faulted)" --> EMirror
    EMirror -- "snapshot reconcile at boot" -.-> Core

    ESub -- "submission" --> Core
    ETerm -- "release / receipt / cancel" --> Core
```
