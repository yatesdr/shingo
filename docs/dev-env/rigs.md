# The sim's fault rigs

Verified against: 3aa05909

Each rig forces one case on the dev stack ([sim.md](sim.md)) every time it is armed, is driven by one switch, and
leaves a line that says it fired. One script drives them: `bash scripts/sim-rig.sh <verb>` (its header lists the
verbs; `scripts/check-sim-rig.sh` holds every verb's dry run). The verbs that act on an Edge aim at EDGE 1;
`SIM_RIG_EDGE=edge2` aims them at EDGE 2. Every line the script prints for the record, and every line an Edge
or Core rig logs, starts `sim rig:`, so `docker compose -p shingo-dev -f docker-compose.dev.yml logs edge core | grep
"sim rig:"` is a run's record of what was forced.

## The Edge's receive-side rigs

`shingo-edge/simrig` sits between the Edge's ingestor and its router (`simInboundHook` in
`shingo-edge/cmd/shingoedge/sim_enabled.go`). A rig acts on the next words from Core that match it, after the
Edge read them off the topic and committed their offset (`messaging.Client.readLoop`) and before any handler runs,
so Core's outbox and the wire stay real. Every file of the package is `//go:build sim`, and a production build's
hook is the router itself: `TestProductionBuild_NoRigIsCompiledIn`, `TestProductionBuild_TheInboundHookIsTheRouter`.

A rig names a **kind**: the envelope's type (`order.delivered`) or a data word's subject (`transit.bin_landed`,
`transit.bin_picked_up`, `inventory.uop_adjustment`). It may narrow it: `node=` reads the body's `core_node_name`,
`location`, `node` or `delivery_node` (a landing names `core_node_name`, a pickup `location`, an `order.delivered`
`delivery_node`; `TestRig_NarrowsADeliveryOnItsDeliveryNode`), `bin=` its `bin_id`, `order=` its `order_uuid`,
`ask=` an `edge.answer`'s body `kind`, the ask it answers (`changeover.act`; an Edge hears several answers a second;
`TestRig_NarrowsAnAnswerOnItsAsk`);
`count=` is how many matching words it acts on (default 1). Rigs live in the Edge's memory: a restart disarms them all.

A dropped landing whose `order.delivered` still arrives should be healed at once: the delivery's check finds the
seat empty and asks the seat repair (`delivered but NOT bound: …`, `seat repair: NODE holds no cart and Core's copy
has bin N there — asking Core`), and the repair's landing binds the cart (within the second on the run that checked
it). Dropping the `order.delivered` at the same node too should leave the cart to the floor pass, which asks once
two heartbeat acks have confirmed the difference (`seatRepairConfirms`).

| Rig | Switch | What it forces | The line it leaves | Pin |
|---|---|---|---|---|
| Drop one Core-to-Edge word | `sim-rig.sh drop KIND [node= bin= order= ask= count=]` | The word is read and never handled | `sim rig: drop #N fired (i of n): kind=… id=… node=… bin=… was not handled` | `TestRig_DropActsOnTheNextMatchingWordOnce` |
| Apply a word N seconds late | `sim-rig.sh delay KIND DUR [...]` (`DUR` a Go duration on the sim clock) | The word is handled `DUR` late; the Edge reads one word at a time, so every word behind it waits too and Core's order holds | `sim rig: delay #N fired … held DUR on the sim clock`, then `sim rig: delay #N applied …` | `TestRig_DelayHandsTheWordOnLateAndInOrder` |
| Kill the Edge between reading a word and handling it | `sim-rig.sh kill-before-handle KIND [...]` | The process exits 3 before the handler, with no deferred call, flush or commit; the offset is committed, so the restarted Edge does not hear the word again | `sim rig: kill #N fired: … read and not handled; the Edge exits 3`; the container's exit code is 3 and it stays down (`docker compose -p shingo-dev -f docker-compose.dev.yml start edge`) | `TestRig_KillExitsBeforeTheHandler` |

`sim-rig.sh rigs` (`GET /api/sim/rig`) lists every rig with how many words it has acted on and whether it is done.
`sim-rig.sh disarm` (`DELETE /api/sim/rig`) disarms them, the Edge logging `sim rig: disarmed #N … having fired 0 of
1: it did not meet the words it was armed for` for each that is not done, and exits 1 when one was not: a rig armed
and never fired is a run that did not have its input. A delay holds the word inside the engine's stop wait
(`Engine.Inbound`), so a Stop begun during it waits for it. `TestRig_ArmRefusesWhatCannotFireAsNamed` holds the
refusals (no kind, a delay of nothing, a kill of two words).

## The Edge's mid-poll kill

A counted poll is one transaction (`Engine.countRead`, `Engine.countLineRead`): the point's rows, the reading, every
seat write, the piles and the draws commit together. The mid-poll kill exits the Edge inside it. The engine tells
`shingo-edge/simrig` when a counted poll's transaction begins and when its count returns (`pollBegun`, `pollEnded`
in `shingo-edge/engine/sim_poll_rig.go`), and the sim build opens the store through the statement counter whose
fault is the rig's (`simrig.Rig.Statement`, installed by `openDatabase` in
`shingo-edge/cmd/shingoedge/sim_statements.go`), asked before every statement and every commit. The store holds one
connection, so while the poll's transaction is open every statement the counter sees is the poll's. A production
build's `pollBegun` and `pollEnded` are empty and the store has no counter: `TestProductionBuild_TheCountedPollCarriesNoKillRig`.

| Rig | Switch | What it forces | The line it leaves | Pin |
|---|---|---|---|---|
| Kill the Edge mid-poll | `sim-rig.sh kill-mid-poll N` (`POST /api/sim/rig` `{"action":"kill-mid-poll","statement":N}`) | The next counted poll that reaches its statement N+1 sends statements 1 to N, its first the reading's row in the station log, and the process exits 3 before the next, its COMMIT included, with no deferred call: nothing of the poll is kept, the point's last count with it, so the restarted Edge reads the strokes again and counts them once. A poll under way at arming is not counted; one that commits first is counted `short` in the rig's status, the first logged | `sim rig: kill-mid-poll #N fired: the counted poll of point P read V (delta D) sent N statements and none committed; killed before SQL; the Edge exits 3`; a short poll: `sim rig: kill-mid-poll #N: the counted poll of point P read V (delta D) committed after K statements, before statement N+1; it waits for a poll that reaches it`. The container exits 3 and stays down (`docker compose -p shingo-dev -f docker-compose.dev.yml start edge`) | `TestRig_KillMidPollExitsBeforeTheStatementAfterN`, `TestPollRig_KillsTheCountedPollAfterItsStatementN` |

How many statements a poll sends depends on the seats it walks and what each stroke does there. `sim-rig.sh rigs`
shows a rig's `short` polls: a rig whose polls are all short is armed past them. `sim-rig.sh disarm` names one that
never fired, as it does a word rig.

## The script's rigs

| Rig | Switch | What it forces | The line it leaves |
|---|---|---|---|
| Cut the link for N minutes | `sim-rig.sh link-cut DUR` (`Ns` or `Nm`) | The Edge's container off the stack's network (`docker network disconnect shingo-dev_default`) for `DUR`, then back: no Kafka and no Core, while its PLC counts and its outbox fills. Restored on `^C` too. Its page is unreachable while cut | `sim rig: … link cut: edge off shingo-dev_default for DUR`, `sim rig: … link restored` |
| Spoil two rows of the Edge's log | `sim-rig.sh bad-rows DUR` (20 s or more) | The link cut as `link-cut` does; midway, through the sqlite3 CLI in the tools image on the Edge's volume, the first `reading` row written in the cut gets the body `[1]` and the first `draw` row written in it that counted a part gets a `"rig_note":"\u0000"` member; then the link back. The Edge's own append refuses a body that is not a JSON object (`stationlog.Append`), so the array stands for a file damaged on disk; the `\u0000` is valid JSON that Postgres's `jsonb` refuses (SQLSTATE 22P05). Core should set both aside into `station_log_exceptions` and store the rest of the page: on one run the reading went aside as not a JSON object, the draw as a body Postgres refused, and the rest of Core's copy matched the Edge's row for row. The draw's part is then counted at no cart at Core | `sim rig: … bad rows: era E row R1 (reading) is now a JSON array; row R2 (draw) carries a \u0000 string`; Core: `core_handler: log row set aside station=S era=E id=R1 kind="reading": the body is not a JSON object` and `… id=R2 kind="draw": Postgres refused the body: …` |
| Restore an Edge database from a backup | `sim-rig.sh edge-backup NAME`, later `sim-rig.sh edge-restore NAME` | The Edge's own backup and restore (`backup.Service.SimBackupNow` on `createSnapshotArchive`, then `backup.Service.StageRestore` and, at the restart the verb makes, `backup.ApplyPendingRestore`). The Edge's database comes back as the backup's consistent copy took it (every table: seats, holds, the outbox's rows, the counters) with its config file; Core is untouched. A sim build keeps backups in `sim-backups` beside the database (`backup.Service.UseDirStorage`), with no prune | Edge: `sim rig: edge backup "NAME" taken: KEY`, `sim rig: edge restore "NAME" staged`, and at the boot `backup: applying staged restore from KEY`, `backup: staged restore applied successfully` (the verb stops when that last line is missing) |
| Restore Core | `sim-rig.sh core-backup NAME`, later `sim-rig.sh core-restore NAME` | `pg_dump -Fc` of Core's whole database into `$SIM_RIG_DIR/core/NAME.dump`; the restore stops Core, drops and recreates the database, `pg_restore`s it and starts Core. Every Core table comes back as dumped (orders, bins, placements, the outbox, the placement sequence). Kafka is not restored: Core's consumer offsets stand, so what the Edges sent after the dump is not read again. An Edge's heartbeat should carry its highest placement stamp (`Engine.PlacedSeqHigh`) for Core to move its sequence past | `sim rig: … core backup NAME taken`, `sim rig: … core restore NAME applied` |
| Move a cart by hand at Core while the Edge is down | `sim-rig.sh hand-move LABEL NODE [LABEL NODE ...]` | Stops the Edge, moves each bin through Core's bin move (`POST /api/bins/action`, `move`, as `scripts/kanban-rig.sh` carries a cart), starts the Edge: Core's word for the move waits for it in Kafka | `sim rig: … hand move at Core: bin LABEL (ID) to NODE with edge down`; for a cart moved off a seat, the Edge on its word: `uop_adjustment: released bin ID from node NODE (moved in Core), tile blanked` |
| Lift a seat's cart while the link is down (sim 5's row 7) | `sim-rig.sh move-in-cut DUR LABEL NODE` (20 s or more) | Cuts the link as `link-cut` does and, a third of the way in, moves bin LABEL to NODE through Core's bin move: the end of the cart's stay at Core while the Edge, cut off, keeps counting its seat's strokes on it. A full cut holds every RELEASE (releases wait on Core's release points) and stops new orders reaching Core, so no swap lifts a cart at a drawing seat inside it; this move does, and the Edge stays up, so the strokes are counted live, not as a catch-up. LABEL is the cart at a seat whose line is counting and that no order holds (Core refuses to move a cart an order counts on): a press seat filling well under its pack is a sure pick, while a drawing seat near its reorder point is swapped before the move comes. NODE is a free node off the line, such as an empty `LSC_` storage slot. Once the link is back the move's word clears the seat, and Core judges the draws counted on the cart after the move by M6 row 7 (`station_log_verdicts.m6_row`; they stand on the leaving cart, "its cart's own lift word followed") | `sim rig: … link cut …`, `sim rig: … moved at Core: bin LABEL (ID) to NODE with edge cut off`, `sim rig: … link restored …`; the Edge: `uop_adjustment: released bin ID from node NODE (moved in Core), tile blanked`. Core refuses a committed cart (`cannot move: bin is committed to order …`): pick another seat |
| A line with no claims | `SHINGO_SEED_NO_CLAIMS=PROCESS bash scripts/sim-rig.sh up` | The Edge seed gives the process no claims (`applyNoClaims` in `shingo-core/cmd/seeddev`): no seat, process node or runtime row, while the process, its styles and its reporting point are seeded, so its line counts with no seat. Core is seeded whole, carts included. A seat made later at one of its nodes is a seat at a node with history | seed log: `process PROCESS: the Edge seed leaves out its N claims (SHINGO_SEED_NO_CLAIMS)`; pins `TestSeedEdge_NoClaimsLeavesTheProcessCountingWithNoSeat`, `TestSeedEdge_NoClaimsEnvRefusesAProcessWithNothingToLeaveOut` |
| Run the wrong style | `sim-rig.sh wrong-style [CATID]` | The `[4x2]` cell's PLC (WELD-6, `scripts/sim-4x2.sh`) forced onto CATID 1002, ALT's part, while RUN stays the active style: no changeover. When the line has counted no load under RUN's 1001 (a fresh stack's fake boots at 0, and only `sim-4x2.sh` sets it), the verb first forces 1001 and waits for a load counted under it: until RUN is proven, the Edge counts every other CATID as RUN's part (`attributeCATID`) and logs no wrong part. Confirming the changeover is the run's own step (the catid-health strip's item, as `sim-4x2.sh S4 tap` presses it) | `sim rig: … proving RUN: WELD-6 on CATID 1001 …` when it had to; `sim rig: … wrong style: WELD-6 counts CATID 1002 …`; the Edge: `CATID mismatch: process WELD-6 (…) live CATID "1002" not among active style "WELD-6-RUN" parts {1001}` |
| A counter that cannot be read | `sim-rig.sh unreadable PLC TAG on`, later `off` (`POST /api/sim/unreadable` `{"plc_name","tag_name","on"}`) | The fake PLC's tag carries an error on every poll, and a direct read of it fails, while its line counts on. The error is not a connection error, so the Edge stays connected to the PLC: its reporting point stops counting with the reason `read_failed`, and its first good read after is a catch-up of every stroke made meanwhile. Pins: `TestFakeUnreadable_ATagErrorsWhileItsLineCounts`, `TestFakeUnreadable_TheManagerReadsAnErrorAndStaysConnected`, `TestSimUnreadable_RouteMakesATagUnreadableAndReadable` | `sim rig: … PLC TAG unreadable: on`; the station's health strip names the counter unreadable; the catch-up draw's `catch_up` is `read_failed` |
| A person's RELEASE at a count | `sim-rig.sh release-at STATION SEAT N PLC TAG [DISPOSITION]` | The line counting on PLC TAG is paused short of N (as the seat's cart count plus the loads still in flight reaches N-2: the seat's count lags the PLC by the Edge's read), drained, and let go a load at a time until the cart counts N, so the cart stands at N however late the act comes. The hold lasts until the seat's swap is staged; then RELEASE (`release-staged`, with DISPOSITION) is pressed, and pressed again while the Edge holds it. Loading resumes once the cart has left, or on ^C. A cart already past N is let go, and the hold waits for the next. This is tolerance at RELEASE's input: an N inside the strict pack's tolerance | `sim rig: … seat S: cart B held at M (asked N), its swap staged; the tile reads RELEASE` (or `RELEASE SHORT`); `… RELEASE taken (press K)`; `… cart B released; PLC TAG loading again` |
| Upgrade a pair in place, the stopped-Edge deploy | `sim-rig.sh upgrade TAG MODE` (`idle` or `running`), later `sim-rig.sh rollback [WORK]`; `SIM_RIG_PLANT_EDGE_DB` and `SIM_RIG_PLANT_CORE_DUMP` name copies of one plant's databases (paths only, never committed) | Builds TAG's image from `git archive` (`shingo-rig:TAG`), seeds that pair (Core and EDGE 1) from copies of the inputs, lets the line count `SIM_RIG_UPGRADE_WARM` s, then runs the deploy's ten steps (0 to 9) to this tree's Core and Edge on the same database and volume: `running` keeps the line stroking through the Edge's stop, with Core stopped `SIM_RIG_UPGRADE_LAG` s before it; `idle` pauses loading first. Among the checks after the start, `sim 11 retired seat` takes each seat the seed binds to a cart Core retired, waits on the Edge's heartbeat (until Core has read five of the station's since the start: the seat repair's floor pass, two confirming acks and the floor pass that asks, about 3 minutes), and wants the seat holding no cart, the Edge's repair leave row for its cart, and no draw there flagged row 4. Step 4 is a check (`4 stop`): an Edge killed at the 90 s stop timeout, as an old Edge cut off the broker is (`SIM_RIG_UPGRADE_CUT=100`), is `RED`, and the run goes on through the upgrade so the checks after the start show what the killed stop lost. Step 5's third read is every bin scope at its bin's latest epoch, what R1 carries. The last checks are the flip's, read once the run settles and judged from the run folder's files: `flip counts line` (Core's `counts from its log above row` line for the station's cutover row, with its carries and its listed lines), `flip listed` (the carts Core listed are the ones step 7's reads forecast, each flagged `anomaly_at`), `flip carry once` (each cart added to is declared at the cutover once, at its count at step 7 plus its scope's net less Core's applied net), `flip era -2` (no draws-history row of the station after the cutover), `flip corrections` (none due after `SIM_RIG_UPGRADE_SETTLE` s) and `flip hold-dropped` (one row per seat of step 5's open catid holds, with its parts and a reason other than `cutover`, held in Core's copy). Each says `NO INPUT` while there is no cutover row (at Core; for the holds, in the upgraded Edge's file), as on every build before the flip. `sim-rig.sh judge-flip [WORK]` judges a kept run folder again, with no stack | `sim rig: … step N …` for each step, timed, and each check named `HELD`, `RED`, `NO INPUT` or `NOT EXERCISED` (the run folder's `checks.tsv`; `checks-judge-flip.tsv` for `judge-flip`); the verb exits 1 on any `RED` or `NO INPUT` |

The fake PLC is kept across an Edge stop. It writes its lines to `/data/sim-plc.json`, beside the Edge's database on
the Edge's volume, after every tick and every write (`simwarlink.NewKeptFakeClient`). A boot reads the file back and
counts the strokes the line made while the Edge was down, at the pace of its last two ticks, for a line that was
cycling when it stopped. So a `hand-move` or any long stop has a swap inside a stop the PLC kept counting through. A
missing file starts fresh; a `down -v` deletes it. The Edge's own backup holds its database, not this file, so an
`edge-restore` puts back the file the Edge counts on but not the PLC: each counter's first read on the restored file is
a catch-up past it, the input of sim 8's M6 row 9. Pin: `TestFakeKept_ACounterCountsOnAcrossAnEdgeStop`.

A long sim's markets. The `[4x2]` cell's five parts are fed by their loaders (`PLK_61` to `PLK_65`, worked by the sim
operator), not by the seed. WELD-6 strokes every 12 sim-s (`shingo-edge/shingoedge.dev.yaml`), 300 an hour, and a
stroke draws one part at each position; the seed holds nine COMMON-2 carts of 40, so the seed alone feeds its position
1.2 sim-hours, about 7 wall-minutes at 10x. A run that stalls the loaders' orders (a restore that strands swaps holding
robots, a Core restore) should empty a market within about a sim-hour, and WELD-6's readiness gate then stops the whole
cell, so a seat moved by hand there draws nothing. Run a sim that needs the cell's draws (sim 9) on a fresh stack
(`down -v`), or first read that WELD-6 is counting (`curl $EDGE/api/sim/line`, its loads moving) and that each part
has full carts at Core: `SELECT payload_code, count(*) FROM bins WHERE payload_code IN ('COMMON-1', 'COMMON-2',
'COMMON-3', 'MIRROR-L', 'MIRROR-R') AND uop_remaining >= 40 GROUP BY 1`.

`SIM_RIG_DRY_RUN=1` prints each command a verb would send the stack and sends none. While the Edge is off the broker
(`link-cut`, the upgrade's `SIM_RIG_UPGRADE_CUT`) an outbox row that is not must-arrive spends at most one of its ten
tries (`outbox.MaxRetries`) per drain tick, every 5 s by default (`config.DefaultOutboxDrainInterval`), so a cut of
about 50 s or more can dead-letter it; the upgrade reads `dead_letters` beside the depth for that reason. The TAG
pair logs `version=dev`: `git archive` carries no `.git` for `Dockerfile.dev`'s `git describe`, so the image name
(`shingo-rig:TAG`) is what says the release.

## Core's page rig

`shingo-core/simrig` fails one station's log page inside the page's own transaction, through the data service's
fault seam (`CoreDataService.SetLogPageFault`, run last before the commit), so the page rolls back as it would on a
database fault and nothing of it is stored. A sim build running the sim installs `simrig.Pages.Fault` there
(`simLogPageFault` in `shingo-core/cmd/shingocore/sim_enabled.go`); a production build installs nothing and has no
rig compiled in: `TestProductionBuild_NoPageFaultIsInstalled`, `TestProductionBuild_NoPageRigIsCompiledIn`.

| Rig | Switch | What it forces | The line it leaves | Pin |
|---|---|---|---|---|
| Fail Core's handler on one page | `sim-rig.sh page-fault STATION [nth=N or first=ID] [count=N]` (`POST /api/sim/rig/log-page`) | The station's Nth page to reach its commit from arming (default the next), or its page whose first row is ID, rolls back; `count=` pages in all. A repeat or a refused page returns before the commit (`stationlog.ApplyPage`), so it is not counted; a page sent again after the failure is | `sim rig: page fault #N fired (i of n): station=S era=E first=F; the page rolls back`, then Core's `core_handler: log page station=S era=E first=F rows=R not applied: …` | `TestPageRig_FailsTheNthPageOnceAndLogsIt`, `TestPageRig_FailsThePageAtAFirstIdCountTimes`, `TestSimBuild_ThePageFaultIsThePageRig`; the rollback itself: `TestHandleLogPage_TheStationIsTheEnvelopes` |

`sim-rig.sh page-rigs` lists the page rigs with the pages each has seen and failed; `sim-rig.sh page-disarm` disarms
them, Core logging `sim rig: disarmed page fault #N … having fired 0 of 1: it did not meet the pages it was armed
for` for each that is not done, and exits 1 when one was not.

Each Edge sends its log from the row Core's last heartbeat ack says it holds (`logship.Shipper`), so after a failed
page Core refuses the Edge's next pages (`core_handler: log page … refused: Core has applied era E to row F-1`) until
the first ack to a heartbeat sent after the failed page names a row below the rows sent before that heartbeat; the Edge
then sends from that row again, in pages of up to 500 rows, and Core stores them (`… first=F rows=500 stored`), within
about one heartbeat of the failure. `count=2` fails that resend too, and the next is one ack later again. The Edge's
`/status` says where the log stands (`station_log`: Core's row, and the rows behind it). On a run of both
(`page-fault edge1.line1`, then with `count=2`), EDGE 1's log and Core's copy agreed row for row, with nothing set
aside and no era closed. The pins below the seam:
`TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow`,
`TestScenario_StationLog_AFailedPageIsSentAgainOnTheFirstAnswerAfterIt`,
`TestScenario_StationLog_EveryRowReachesCoreOnceInOrderAcrossACoreRestart`.
