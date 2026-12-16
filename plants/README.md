# plants/ — the one plant

Verified against: bebf14bf

`plants/master.yaml` is the plant spec the dev stack seeds (`docker-compose.dev.yml`
mounts this directory at `/plants`), the rig scripts drive, the planner golden is cut
on and the scenario families seed. **LOCAL DEV / SIMULATION ONLY**: no name, part or
number in it is a real plant's, and the live plants are configured through the Nodes
page, not from a spec. The eight specs it replaced (`demo`, `demo-sim`, `edge2`,
`lane-stress`, `lane-stress-packed`, `kanban-press`, `kanban-press5`, `order-carts`)
are in git history.

## The sections

A YAML key appears once, so each list in the file is composed of the sections' runs,
each opened by a banner `# ══ [tag] ...`; search for the tag to read a section whole.
The file's header is the full map. Every section is a closed loop on its own carrier
types, so no section's keeper or loader draws another's carts.

| Tag | What it is | Edge | Carriers |
|---|---|---|---|
| `[demo]` | The demo loop: PRESS-1/2 into `SYN_MARKET`, WELD-1..5, the BRKT/CLIP/STUD/SHIM loaders (multi-window, single-window, dedicated positions), UNLOADER-A back into `SYN_MARKET`, the keeper-fed `SYN_PRESS_EMPTIES` kanban, all four swap modes, the PRESS-1 tooling and carry-over changeovers | EDGE 1 | STANDARD, STANDARD-SM |
| `[multi-cart]` | `[demo]`'s PRESS-1 (press-index: R2 carries two carts) and WELD-2 (the single-robot relay: two carts, four lifts) | EDGE 1 | (demo's) |
| `[4x2]` | WELD-6: a two-robot weld, five consume positions fed by five loaders; RUN and ALT share COMMON-1..3 and run MIRROR-L / MIRROR-R at the two mirror positions; CATID pins 1001 / 1002; production counter `MES_WELD_6.Prod_Counter_01` (identity `CATID_01` beside it); load-station counter `STA_W6_LOAD.Load_Count` over all five positions; `line_depth` 16 in `shingoedge.dev.yaml` | EDGE 1 | CORRIDOR |
| `[corridor]` | The lane-stress storage, slot for slot: `SYN_STAMP` and `SYN_COMP`, single-file lanes of depth 1-5 behind their zones' wait points, the oldest carts buried at depth 5 and 4; two lanes' worth of headroom per group (`headroom: free_lanes: 2`). It is `[4x2]`'s market | (Core) | CORRIDOR |
| `[kanban]` | KP-PRESS (two-off, four positions) on `PRESS-KANBAN` (the 45x48 family and CART-32, pools 10 and 6), KW-WELD on `WELD-KANBAN`, their unloaders pushing back, and `KP-SM`, the plain supermarket a family deficit raids | EDGE 1 | SMALL-45, BIG-45, TOTES-45, CART-32 |
| `[kanban5]` | Five presses of KP-PRESS's shape on one `P5-KANBAN` (pools 36 and 22) through one unloader of ten windows; its raid supermarket is `KP-SM` | EDGE 1 | (kanban's) |
| `[window]` | Line 2, the observable-window line: LINE-2 (A/B direct and staged consume, a weld producing), its two loaders and its drain. Its processes name `edge: edge2.line1`: EDGE 2's operator pacing (60 s release, 30 s loads, `shingoedge.edge2.yaml`) is the window under test, and that pacing is per Edge | EDGE 2 | STANDARD-L2 |
| `[one-node]` | LINE-1N: a Sequential A/B consume line on one node with no partner (ALN_1N_01), two styles on two parts for a part change, one flat market (`SYN_1N_MARKET`) as both its inbound source and its outbound destination, and a loader per part. Nothing in it counts, reorders or asks a loader: it moves only when a person presses REQUEST or starts the part change | EDGE 1 | STANDARD-1N |
| `[two-robot-home]` | LINE-2H: a two-robot consume line on one node (ALN_2H_01) whose inbound source, inbound staging and outbound destination are all its part's pinned home on one dedicated-positions loader, `PLK_2H` (a home per part, `PLK_2H_HA` and `PLK_2H_HB`, and one free buffer); two styles on two parts for a part change. No staging node: the supply robot waits at the home. Nothing in it counts, reorders or asks the loader: it moves only when a person presses REQUEST or starts the part change | EDGE 1 | STANDARD-2H |
| `[lane-kanban]` | Two kanbans each held in one lane of six slots behind its waiting spots, one carrier type at a level of 4: `LK1-KANBAN` with one waiting spot, `LK2-KANBAN` with two. Each supports a two-off line (LK1-PRESS, LK2-PRESS: a left and a right position, Sequential with no partner, both drawing an empty from the lane) and its keeper tops the lane up from its own flat supermarket (`LK1-SM`, `LK2-SM`). Nothing counts or reorders: `scripts/kanban-rig.sh` L1 and L2 press both REQUESTs at once and carry the delivered empties by hand through a hold (`LK1-HOLD`, `LK2-HOLD`: nobody's source) to the supermarket | EDGE 1 | LK1-CART, LK2-CART |

Core is seeded from the whole file and every Edge it names is enrolled; each Edge is
seeded with its own processes (`seeddev --edge`, `plantspec.Plant.ForEdge`).
`make dev-seed` runs `seed` (Core, EDGE 1) and `seed-edge2` (EDGE 2).

## Which scenario family proves what

| Property | Family | Section |
|---|---|---|
| Changeover and counting: every reduction on the right cart, the draws no cart took, the production record, the deliveries | `integration/scenarios/catid_4x2_*_test.go` (S1-S9); `scripts/sim-4x2.sh` on the stack; the section's shape: plantspec `TestMaster4x2_*` | `[4x2]` |
| Lanes: the mouth gate, the dig walk, no air bubbles, two digs in one group | `shingo-core/cmd/seeddev` `TestLanesFamily_*` (docker); plantspec `TestCensus_*` (the frozen baseline's two bubbles replayed on the corridor), `TestMasterCorridor_*` | `[corridor]` |
| Kanban: the loop, the families, the pools, a family never loses a cart while whole, the costs | `cmd/seeddev` `TestKanbanRig_*`, `TestKanbanPin_*`, `TestSeedKanbanPress_*`, `TestKanbanPressFixture_*`; plantspec `TestKanbanPress*Plant_*`; simcalc `TestKanbanPress_*`; `scripts/kanban-rig.sh` R1-R6, W, P1-P6 on the stack (`docs/dev-env/kanban-rig.md`) | `[kanban]`, `[kanban5]` |
| Multi-cart: several carts on one order, the invariant after every injected state | `cmd/seeddev` `TestOrderCartsFixture_*` (docker) | `[multi-cart]` |
| The observable window: a changeover whose material lands minutes before it completes | EDGE 2 on the stack (its scheduled changeovers); the line's sizing: `cmd/seeddev` `TestEdge2Fixture_*` | `[window]` |
| A one-node Sequential A/B line: a steady-state swap and a part change with one bin on the node at every step | EDGE 1 on the stack, pressed by a person (or a run kit) at its doors; the steady state without the stack: `integration/scenarios` `TestScenario_SequentialLine_*` | `[one-node]` |
| A two-robot swap and a part change through the line's loader home, with no staging node: both legs staged (one robot at the line, one at the home), one release, where the old cart is set down | EDGE 1 on the stack, pressed by a person (or a run kit) at its doors | `[two-robot-home]` |
| A kanban in one lane pulled two at once: both pulls of a call sent together, entry in cart order, a cancelled front pull's cart taken by the pull behind it, no dig, top-ups only once the claimed carts are lifted | `scripts/kanban-rig.sh` L1 (one waiting spot) and L2 (two) on the stack (`docs/dev-env/kanban-rig.md`); the lane machinery without the stack: `engine` `TestEmptyBurst_*`, `store` `TestKanbanLane_*` | `[lane-kanban]` |
| The deciders on the demo loop | `cmd/seeddev` `TestPlannerGolden_*` (the golden), `TestSeedDemo_*`; plantspec `TestShippedDemoPlant*` | `[demo]` |
| The file as a whole: valid, clean at birth, every section marked, each on its own carriers | plantspec `TestMasterPlant_*`, `TestCommittedSpecsValidate` | all |

## Sized for the run

A sim run measures the code only while the plant is healthy, so `make dev-rates` and
`make dev-carriers` (simcalc, both Edge configs, `-run 400m`: a 40-minute run at 10x)
must show the plant lasting the run before a number taken on it counts.

- Every part is balanced, drained, loader-fed or IDLE (a loader whose part only a style
  not running consumes) but `[demo]`'s PANEL-A and PANEL-B; every pool holds its floor
  by carrier type (`SYN_STAMP` 9 empties against 5, `SYN_COMP` 16 against 7, `SMN_L2` 7
  against 6, `SYN_MARKET` STANDARD 16 against 16, with no margin, and 5 STANDARD-SM that
  no draw there needs). Summed, `SYN_MARKET` stood 17 against 16 while its STANDARD was
  4 short; Lane_21-22 hold the four (2026-11-22). Every kanban stands at its
  want and every family at its pool.
- simcalc `-carriers` fails a kanban that takes back more than it spends, and a kanban
  that names no source and stands under demand × transit (10 minutes unless `-transit`)
  of a type it spends. `PRESS-KANBAN` (2 of 2) and `WELD-KANBAN` (2 of 2) stand exactly
  on that floor. The pull of a keeper with no source is in both pools' rates and in
  no floor of the pool it leaves.
- `[demo]`'s press-empties kanban is seeded to its family pools: the level is 4 STANDARD
  and 2 STANDARD-SM, and each pool adds the most positions each supported press runs
  in the family (8 and 6). Ten carts stand in its twelve positions and four on the
  presses, so the keeper is born quiet with two positions spare. Seeded at its level, as
  before, both families were born two short and the first tick borrowed.
- One `[demo]` line stays red, demo-sim's and nameplate: the rate check's PANEL-A/B
  STARVE. It costs WELD-1/2 at their 6/min nameplate where their swap cadence draws
  about a third of it (the PRESS-1 block of `shingoedge.dev.yaml`). The measured tick
  rates are not retuned to the model. Re-measure before retuning.
- `P5-KANBAN`'s 45x48 pool is 36, ten over its minimum of 26 (2026-11-22): 12 small
  stand against a floor of 10 (1.00 a minute, 10 minutes). At 26, two carts went round
  for five presses and they starved for an empty.
- UNLOADER-A returns ASSY's drained carriers to `SYN_MARKET`, where ASSY drew them
  (2026-11-22). Into the press empties they were three STANDARD in for one drawn: the
  kanban filled, and the carrier check's `SYN_MARKET RATE DEFICIT` was the other end
  of the same edge.
- `[one-node]`'s PART-1N-A reads NO-DRAIN on the rate check, by design: LINE-1N has no
  counter (a person calls), so nothing draws what its loader could make.
- `[two-robot-home]`'s PART-2H-A reads NO-DRAIN on the rate check for the same reason
  (LINE-2H has no counter), and PART-2H-B IDLE (only the style not running takes it).
- `[lane-kanban]`'s four parts read NO-SOURCE on the rate check for the same reason (its
  presses have no counter: the rig calls). Its kanbans are one lane each, so the
  headroom check holds them to no dig (a one-lane group has nowhere to park one).

## The seed checks itself

`plantspec.Validate` runs the census at birth (`census.go`): partially filled lanes
packed from the back (no air bubble) and two lanes' worth of free slots per group,
and the A/B two-container rule. A spec that fails does not seed. Read what it says
before trusting a number taken on a new section.

## Figures that moved with the master

- The planner golden was re-cut once on the master. Its moves are `[demo]`'s seed: the
  +5 PANEL-B stock (demo-sim's, which the golden's old plant lacked) and the
  press-empties kanban born at its pools.
- The kanban family's statement counts are the rig's own plant's (keeper tick 3), the
  master's kanbans being born at their pools.
- `[kanban5]` shares `[kanban]`'s raid supermarket: the five-press rig plant had its own,
  the same four carts.

## Tooling

| Tool | What it does |
|---|---|
| `shingo-core/cmd/simcalc` | Plant-spec arithmetic: rates, carrier pools, kanbans, the fleet. |
| `shingo-core/cmd/soakstat` | Reads a soak run and reports on it. |
| `scripts/soak-watch.sh` | Watches a running soak. |

A rig measurement taken before 2026-08-16 (`169e37c5`) ran on a clock with two speeds;
check when an old figure was taken before comparing against it. Core's loader switches
(an unloader's `auto_push`) live in the file's `loader_settings`, never on a claim: a
loader claim seeds no Edge claim row.
