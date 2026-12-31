# The Kanban rig

Verified against: 7b0260a1

A permanent certification fixture for the Kanban feature: the `[kanban]`, `[kanban5]` and `[lane-kanban]` sections of `plants/master.yaml`, six runs, a walk and a lane, one driver. The other sections of the master run beside the loop, and every count a run checks is the loop's own (`kanban-rig.sh` `orders_count`). The runs go on the visible dev stack (compose project `shingo-dev`, Core `:8083`, Edge `:8081`), one at a time, so every run can be watched on the pages while it goes.

Two tiers:

- **On every gate:** R1 and R5's loop and the five presses steady, in the docker shards. `shingo-core/cmd/seeddev/kanban_rig_docker_test.go` (`TestKanbanRig_R1_SteadyLoop`, `TestKanbanRig_R5_Repayment`, `TestKanbanRig_R5_SMIsNotRepaid`, `TestKanbanRig_FivePressSteady`) seeds the master whole, applies the slots' allowed types and drives the real keeper, doors and walk with no compose stack, in seconds. R1's test also asserts the statement counts: keeper tick 3 with nothing short, snapshot build 9, intake door 8, parked arm 8. They hold on the master because every kanban in it is born at its pools. `TestKanbanRig_FivePressSteady` holds `[kanban5]` steady on its one kanban, every family at its pool, no order asked and the keeper tick at the one-press count whatever the presses. `TestKanbanRig_WalkCounts` holds the tick, the build and the door to their budgets (4, 10, 8) in the walk's four states. They run plain moves in place of the press-index legs.
- **Before a merge to `main`:** `scripts/kanban-rig.sh R1` to `R6` on the stack is the certification pair, as line 2's (`[window]`) runs are.

## The plant

```
PRESS-KANBAN ──empties──→ KP-PRESS (4 positions) ──fulls──→ PRESS-UNLOAD (4 windows)
     ↑                                                           │
     └──────────── the unloader's CLEAR: PUSH AS the lit type ───┘

WELD-KANBAN  ──empties──→ KW-WELD (two-robot)    ──fulls──→ WELD-UNLOAD (2 windows)
     ↑                                                           │
     └────────────────────────── CLEAR ──────────────────────────┘

KP-SM              a plain supermarket: no level, stocked with 45x48 empties, nobody counts it
```

| Name | In the plant | What it is |
|---|---|---|
| K | `PRESS-KANBAN` | 16 flat children: `PKB_001..010` admit the 45x48 family, `PKB_011..016` admit `CART-32`; mix 2/2/2/2; pools 10 and 6; supports the press's 4 positions; no sources |
| K2 | `WELD-KANBAN` | 4 flat children; small 2; pool 3; supports the weld; no sources; of the same family as K and on no support of K's |
| SM | `KP-SM` | Lanes, no level, stocked with 4 of 45x48. The raid's target: a keeper asking per type would empty it through a changeover. A keeper asks only for its family's deficit, so it stands untouched while a family is whole |

**A slot says what it admits in the plant file:** `admits: [45x48]` takes a type code or a family code, and the seeder writes per-type rows.

**The pool.** 10 of 45x48: the 4 positions on small, and K's 2, 2 and 2 on `PKB_001..006`. 6 of 32x30, all on `PKB_011..016`. The weld's 3. A running type's want is its level plus its cover, the positions the style puts on the line: under `KP-SMALL` K wants small 6, and the 4 on the line are held, so small reads short 0.

The press runs five styles on the same positions: `KP-SMALL` (two parts, left and right), `KP-BIG`, `KP-TOTES`, `KP-32`, and `KP-UNTYPED`, whose part has no carrier row and is named on the kanban's card. The unloaders are the consumers: a full goes straight to a window, the parts come off, the empty goes back. The file's head has the pool arithmetic. `simcalc -carriers` prints the wants, what starves first and what each changeover leaves.

## The operator

The sim operator works an unloader's panel the way a person does when the sim config names its station: `sim.operators.unloader_taps` in `shingo-edge/shingoedge.dev.yaml`, by operator station code. It reads the same assignment the board lights (`service.AssignmentAt`) and posts to the panel's doors.

| Setting | A full at the window | An empty at the window |
|---|---|---|
| `lit`, something lit | CLEAR as the lit type | PUSH AS the lit type |
| `lit`, nothing lit | plain CLEAR | PUSH EMPTY |
| `empty` | plain CLEAR | PUSH EMPTY |
| station not listed | plain CLEAR | left standing |

Both rig stations ship as `lit`. To see the `empty` case (a cart parks against K until something is short), change the setting and rebuild the Edge image: the config is baked in.

## The runs

```sh
bash scripts/kanban-rig.sh R1      # R1..R6, W, W5, W6, P1..P6, L1, L2
```

It refuses while `shingo-dev` is running, because it starts with `down -v`. `KANBAN_RIG_REPLACE=1` says that stack is yours to drop. `KANBAN_RIG_NO_BUILD=1` reuses the images. With `GATE_LOCK=1` it takes the gate lock, so it and a gate that takes the lock too never overlap; without it (the default since 2026-11-29) it takes none. It seeds with Core stopped, applies the slots' types, runs the injections, collects, prints the verdict and leaves the stack up. The exit code is the verdict's. To make the simulated fleet answer some appends with a timeout, export `SHINGO_SIM_APPEND_TIMEOUT_RATE` (a probability, say `0.02`) before the run: the compose file passes it to Core, which logs `[sim] INJECT append-timeout rate=` at start and one `INJECT append-timeout` line per firing (`simulator.SetAppendTimeoutRate`). To make it take a segment that repeats a block id the order already holds (a fleet that does not compare an add against the order), export `SHINGO_SIM_ACCEPT_HELD_BLOCKS=true`: Core logs `[sim] INJECT accept-held=true` at start and one `INJECT accept-held order=` line per segment it takes that way (`simulator.SetAcceptHeldBlocks`). Unset, the fleet refuses it, as the vendor documents.

Each run writes under `../kanban-rig-runs/<run>-<stamp>/` (or `KANBAN_RIG_OUT`): the verdict, one PASS or FAIL per criterion; every order over 10 sim-min by id, payload and cause; `cmd/soakstat`'s stranded table and full read; the carts on a window with no door; samples every 30 s of the kanban cards, the windows and the unloader's board; found by place and every cart every 3 s; and the orders and their history, kept past the next run. The header of `scripts/kanban-rig.sh` names each file and what it holds. Sim-minutes here are at the rig's 10x, so one is 6 wall-seconds.


| Run | Length | Injection | Passes when | What it catches |
|---|---|---|---|---|
| **R1** steady on small | 20 wall-min | None | K wants small 6; K2 wants 3; every unloader cart lit small; no park at a level; small reads short 0 with its 4 held on the line; found equals pool at every sample; `KP-SM` unchanged | Cover not read from the claims; the keeper raiding a whole family; a loop that drifts; the statement counts belong here too, and they come from the cost tests, not this script |
| **R2** small → totes | To cutover + 10 sim-min | START `KP-TOTES` at 20 sim-min, CUTOVER at the gate | Cover moved at START (totes 6, small 2); K holds 2/2/2 and the 4 positions totes; K2 took nothing from K; nothing delivered to SM | Cover following the active style instead of the target; carts off the process not re-typed |
| **R3** totes → 32x30 → totes | Each to cutover + 10 sim-min | START and CUTOVER, three times | Under `KP-32`: K wants 32x30 6; the 4 positions hold 32x30; the 4 of 45x48 land and none stands on a window past its unload. Back on `KP-TOTES`: K holds its mix, the positions totes, its 32x30 back at 6 and none parked | Crossing a family: what comes off the process when K is at its level, and whether the fulls keep a window |
| **R4** flip-flop | To cutover + 10 sim-min | START totes, CANCEL once two positions hold totes, START big, CUTOVER | Cover reverts within a tick; no leg left live; the next START lifts the totes | Cancel leaving orders or cover behind; a stranded order; a cart on a window with no door |
| **R5** what K does whole, and SM | About 10 wall-min | 4 carts registered on K's free slots until it is whole (a register Core refuses because a delivery is heading to the slot is tried on the next free one, up to 5 tries, each logged), one more stood on a window. Then one of K's small carried to SM with K short by 2 or more | The card says no group is short and the cart lands while a slot admits it; with none it parks named at K as full, naming the family, and leaves when a slot frees. K takes SM's cart for its family's deficit only, nothing delivers to SM, and no ask of K stands queued on an empty that does not exist | A loop cart refused at its level; what a plain group gets back; asks minted past the carts that exist |
| **R6** raiding | About 5 wall-min | K2's two carried into K by hand | K stands above its pool and K2 below; K2's keeper takes K's carts above its pool before any other and none K owns; K ends at 10 of 10 and SM gives none; the weld's orders move | A kanban giving a cart it owns; a stranger with no way home; K read at its pool while its carts are on robots |

Every run also fails on a stranded order with no releaser (`soakstat -stranded`), on a goroutine nothing can wake (`sim-rig.sh leaks`, [rigs.md](rigs.md)), on an empty standing on a window with no live order for 20 sim-min, and, but for L1 and L2, whose presses have no windows of that name, on all four press windows (`ULN_02*`) held across two samples. That check reads NO INPUT, neither a pass nor a failure, when no sampled window matches `ULN_02*`, as on P1 to P6, whose presses unload at `P5-UNLOAD`.

## The walk

`scripts/kanban-rig.sh W`, `W5` and `W6` follow the carts one by one and hold the acceptance states: a step that cannot proceed fails, marks why, and the walk goes on to collect. Each adds samples every 3 wall-seconds (the script's header names the files):

- every carrier but the weld's own 3: label, type, node, its group, claimed order, beside the wall time and the sim clock (Core `/api/sim/status`);
- each order touching K, the 4 positions or the 4 windows, live or moved in the last sim-minute: id, type, payload, source, delivery, status, queue cause, age in seconds on the orders' clock;
- K's card (`/api/nodes/kanban/levels`) and the unloader's board view, whose tiles carry each window's `assignment`;
- the steps' marker lines.

| Run | Steps |
|---|---|
| **W** | Settle on small 20 sim-min, `STEP1`. START `KP-32`, `STEP2-START`; gate open (15 wall-min at most, else `GATE NEVER OPENED`), `GATE-OPEN`; CUTOVER; 20 sim-min, `STEP3`. START `KP-BIG`, `STEP4-START`; gate open; CUTOVER; 20 sim-min, `END` |
| **W5** | Settle on small 20 sim-min. START `KP-32`; when two positions hold 32x30, CANCEL; 10 sim-min. START `KP-BIG`; gate open; CUTOVER; 10 sim-min, `END` |
| **W6** | START `KP-BIG`, CUTOVER, 10 sim-min. Every cart of the family in K set big on the bin page: K B6, C6. START `KP-SMALL`; gate open; CUTOVER; 20 sim-min. K ends S2 B2 T2 C6: 8 re-types, the line's 4 at the windows on their way back, K's 4 through the arm |
| **P1** | Five presses steady on small, 20 wall-min, on the master's `[kanban5]` |
| **P2** | Press 3 onto 32x30; then presses 1 and 2 onto 32x30 in one cycle as press 3 returns to small |
| **P3** | Press 1 onto big, every standing cart set big, back to small |
| **P4** | A cart carried out by hand: the family one short, one ask brings it home |
| **P5** | Presses 1 and 2 onto 32x30, press 2 cancels with two positions held. `KANBAN_RIG_P5_CANCEL_ON_ROBOT=1` holds the CANCEL for a 32x30 on a robot bound for press 2 |
| **P6** | Presses 1 and 2 onto big in one cycle |

## Leaving the family

A return always lands: the level governs the keeper's asks, never a cart of the loop. `simcalc -carriers` prints each family's pool, minimum, room and carts, and fails a file that does not hold its pool or whose pool will not fit.

| Step | What moves | K ends |
|---|---|---|
| Steady on small | Line S4 | S2 B2 T2 C6, short 0 everywhere |
| START small → 32x30 | The 4 smalls land; 4 32x30 out in parallel | S6 B2 T2 C2 |
| Steady on 32x30 | Nothing lights, nothing moves; floaters 4 small | S6 B2 T2 C2 |
| START 32x30 → big | The 4 32x30 land; 2 bigs straight; the 4 floaters cycle through the windows lit BIG | S2 B2 T2 C6, floaters 0 |
| START big → small, all ten set big | 8 re-types: the line's 4 at the windows on the way back, K's 4 extras through the arm | S2 B2 T2 C6 |
| CANCEL mid-way | Cover reverts, placed carts stay, nothing parks, the next START proceeds | |

## The five presses

The master's `[kanban5]`: five presses of this shape, one shared unloader `P5-UNLOAD` of 10 windows, one kanban `P5-KANBAN` over all 20 positions, mix 2/2/2/2, pools 36 and 22 (45x48's minimum of 26 and ten spares for the carts at the windows), 58 slots admitting by family. Its plain supermarket is `[kanban]`'s `KP-SM` (one raid target serves both loops). One name in `bin_loaders.outbound_dest` is why sharing the unloader means one kanban.

Runs: R1 on all five, steady, 20 wall-min; two presses leaving 45x48 in one cycle while a third returns; the all-bigs case on one press; a hand move between positions and the kanban; CANCEL on one press while another changes over; two presses STARTing onto big in one cycle.

P3 and P6 end on totes 2, 32x30 22, and 14 small and big together with at least 2 of each: a spare stands as whatever it was last set, so the two are exact only together.

Both rigs, every run: found equals pool per family at every sample; the supermarket unchanged; no loop cart parked at a level; no window held past its unload and a tick; every START's gate opens. The keeper tick's statement count does not grow with the press count (`TestKanbanRig_FivePressSteady`).

## One lane, pulled two at once

The master's `[lane-kanban]`: two lines, each a kanban in one lane of six slots (`LK1-KANBAN` over `LK1_L1`, `LK2-KANBAN` over `LK2_L1`), one bin type, level 4 and the line's cover of 2, so the lane is born full. The keeper's source is a flat supermarket (`LK1-SM`); beside it stands a hold (`LK1-HOLD`) that is nobody's source. LK1's lane stands behind one waiting spot, LK2's behind two. Each line is a press of two positions on sequential swap that counts nothing: the rig presses both REQUESTs at once, which is two-off demand, and carries the delivered empties by hand.

```sh
bash scripts/kanban-rig.sh L1      # one waiting spot; L2: two
KANBAN_RIG_L_CALLS=20              # the sustained calls (the default)
```

The run: the opening call on the lane full and at rest; a call whose front order (the one holding the lane's front cart) is cancelled the moment it is sent, once the other is sent too or one wall-second later; then the sustained calls. Each sustained call is pressed as soon as the last call's empties are off the positions. Those empties go to the hold, and the hold's carts go to the supermarket the moment the next call's first pull is sent, so the keeper finds a source while that call's carts are claimed and unlifted: the case ruling 6 rules on.

The length is 20 sustained calls. Each call is one trial of the keeper's guard, which ticks every 3 wall-seconds inside a claim window of several; a guard that fails one call in ten shows in 20 with probability 1 − 0.9^20 ≈ 0.88. A call takes about 20 wall-seconds.

| Verdict | Passes when | What it catches |
|---|---|---|
| Sent at once | In each call pressed once a side (`calls.tsv` staggered 0), the second pull is sent before the first has lifted | A two-off call served one pull at a time |
| Cart order, one at a time | In each call, the pull that entered the lane first lifts the shallower cart, and the second enters only after the first has lifted; no sample shows two pulls holding the lane's occupancy | The back cart pulled before the front; two robots let in. A back-first call names any top-up that landed in front of its claim |
| Cancel re-aims | The waiting pull was sent before the front order was cancelled, and lifts from the front slot | A waiting pull left aimed past an empty front, or one that only starts after the cancel |
| No dig | No loop order with a parent, reshuffling or a dig cause, no `storage_rearranging` history, none sampled and none logged | A dig proposed in a lane with nowhere to park one |
| Ruling 6 | No top-up asked, or entering the lane, while a sent pull's cart is unlifted; and some keeper tick wanted one in such a window, or the verdict is "not exercised" | A top-up landing in front of a claimed cart |

An INFO line gives the longest pull wait by order id, created to sent and created to lift. Another times the keeper's ticks from Core's one line per tick (`KanbanKeeper.Run`): each tick's wall time, the longest a fire waited behind a running tick, and the fires the ticker dropped, counted from fired stamps more than one 30 sim-s interval apart (`keeper-ticks.tsv`). `pulls.tsv` names each pull's order type: a REQUEST at an empty position is a plain retrieve. A NOTE line says what the run cannot show: the fleet simulator lets two robots stand in one lane, so nothing here proves a robot can leave it, and the run claims nothing about the exit.

Times are sim-seconds from the first call's press, on Core's sim clock: the orders' stamps as they are, and the samples' and Core's log lines' through the anchor (`scripts/sim-anchor.sh`). A pull's entry is Core's log line `lane gate: retrieve N released into lane`, because a release while the robot is already in transit writes no history row.

The Edge answers a REQUEST 200 and makes no order while its copy of Core's bins is not actable: it reads the line occupied. A position with no pull at Core 20 wall-seconds after its press is pressed again, and the call is marked staggered and left out of "sent at once".
