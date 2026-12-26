# Sweeps, monitors and re-evaluation paths

Verified against: b3dfbae2

The inventory of every recurring or event-driven thing that can cause
replenishment to be re-evaluated, or that sweeps state on a timer. This is the
canonical list: [terminology.md](terminology.md) defines what a floor is and
points here for the passes, [lanes.md](lanes.md) points here for their order, and
[uop-threshold-replenishment.md](uop-threshold-replenishment.md) points here for
what re-evaluates a threshold.

The two loop tables are generated from each service's `Engine.Start` and list
every loop it starts, replenishment or not. Tickers started elsewhere and
unrelated to replenishment (SSE keepalives, reconnect jitter, partition
maintenance, backups, retention) are out of scope; none couples to this
machinery.

## Core — threshold decision

| Mechanism | Where | Started by | Cadence | What it does |
|---|---|---|---|---|
| `startupSweep` | `engine/threshold_monitor.go` | boot (`ThresholdMonitor.Run`) | one-shot, 3s after Start | evaluates every monitored place once, reading the open-episode set once for the pass; seeds the cold-start warm-up allowance. No rehydrate — the monitor keeps no copy |
| `checkBindings` + debounce | `engine/threshold_monitor.go` | every eval path | per pass, 15s debounce | the single fire gate; emits the below-threshold signal |
| `evaluatePayload` | `engine/threshold_monitor.go` | the callers below | per event | re-reads the authoritative sum (`decisionTotalFor` = `SystemUOPForPayload`), funnels to `checkBindings` |
| `OnBinUOPDelta` | `engine/threshold_monitor.go` | Edge UOP delta | per delta | → after-queue → `evaluatePayload` |
| `OnBucketApplied` | `engine/threshold_monitor.go` | bucket delta | per delta | → after-queue → `evaluatePayload` |
| `handleBinUpdated` | `engine/threshold_monitor.go` | `EventBinUpdated` | every bin move | → `evaluatePayload` |
| `NoteSwapRequestContradiction` | `engine/threshold_monitor.go` | complex order received | per order | contradiction re-check |
| `OnThresholdChanges` | `engine/threshold_monitor.go` | loader config edit | per registry change | clears debounce so a new threshold takes effect at once |
| `Resync` | `engine/threshold_monitor.go` | station resync | per resync | clears the station's timers and evaluates its payloads |
| `reconcileThresholdBindings` | `engine/threshold_episodes.go` | demand reconciler | reconcile interval | close-only: closes episodes whose place has no binding left |

The threshold monitor reads `demand_registry` and `demand_origins` on every evaluation and holds only timers. A read error at any path decides nothing — no open, no close, no order.

**The plant-claims snapshot is a safety net, not the delivery mechanism.** Changes reach Core via `PublishChanged` on every style/claim edit, and a full snapshot goes out on every registration — including the re-register Core asks for after it restarts. The ticker only has to catch a change whose publish was lost outright, so it is slow (60 minutes, `DefaultPlantClaimsSnapshotInterval`): a fast one would mostly resend unchanged config. It runs only while Core does not speak feeds: a Core that does answers this Edge's claims on every heartbeat ack, and the Edge re-publishes exactly the processes that differ (`(*PlantClaimsPublisher).SendClaims`, from the engine's cached digests), so a lost publish heals within a heartbeat or two. A claims write no hook reaches is read on the owned map's five-minute floor (`ownedFloor`).

**Every fire path reads Core's count, and the Edge's lineside report decides nothing.** The report is a per-carrier checksum: `HandleLinesideLevelReport` (`messaging/lineside_report_handler.go`) upserts it and, when a row moved, `service/lineside_divergence.go` compares it against Core's replica and opens or closes `report_divergence` episodes in `bin_uop_exception` (listed on `/inventory`). It triggers no evaluation.

## Core — background loops

Every loop Core's `Engine.Start` starts, in the order it starts them.

<!-- generated: shingo-core/engine Engine.Start -->

| Loop | Where | Started by | Cadence | What it does |
|---|---|---|---|---|
| `afterQueue.run` | `shingo-core/engine/after.go` | `Engine.Start` | no ticker | run serves the queue until stop closes. |
| `DriverStarter.StartDriver` | `shingo-core/fleet/fleet.go` | `Engine.Start` | set by the implementation | DriverStarter is an optional interface implemented by fleet backends whose driver goroutine must launch AFTER the engine's event handlers are wired (the sim driver, which emits FINISHED events immediately, would fire into a dead handler before wireEventHandlers). |
| `Scanner.runPasses` | `shingo-core/fulfillment/scanner.go` | `Scanner.StartPeriodicSweep` | no ticker | runPasses is the one goroutine that runs triggered passes, one after another, until Stop. |
| `Scanner.StartPeriodicSweep` | `shingo-core/fulfillment/scanner.go` | `Engine.Start` | 60s | StartPeriodicSweep starts the pass worker and the timer that triggers it every interval, as a safety net. |
| `laneLivenessFloorLoop` | `shingo-core/engine/engine_background.go` | `Engine.Start` | 60s (`laneLivenessFloorInterval`) | laneLivenessFloorLoop is the lane liveness floor: the periodic pass over the two wait populations no other floor covers, gate-staged dwellers and compound legs Core has not yet handed to the fleet. |
| `OrderTracker.Start` | `shingo-core/fleet/tracker.go` | `Engine.Start` | set by the implementation | OrderTracker tracks active vendor orders and emits status change events. |
| `connectionHealthLoop` | `shingo-core/engine/engine_connection.go` | `Engine.Start` | 30s | connectionHealthLoop runs checkConnectionStatus every 30 seconds until the engine stops. |
| `robotRefreshLoop` | `shingo-core/engine/engine_background.go` | `startRobotPollLoops` | 2s (`protocol.RobotPollInterval`) | robotRefreshLoop polls robot status every 2 seconds, answers each live robot watch from the poll, and emits EventRobotsUpdated only when the robot state has actually changed. |
| `lidarHoursLoop` | `shingo-core/engine/robot_lidar.go` | `startRobotPollLoops` | computed by `nextLidarRound` | lidarHoursLoop runs one round per UTC hour (nextLidarRound) for as long as the engine runs. |
| `claimSweepLoop` | `shingo-core/engine/engine_background.go` | `startClaimAndTerminateSweeps` | config `staging.sweep_interval`, else 5m (`config.DefaultStagingSweepInterval`) | claimSweepLoop periodically releases claims an order no longer owns. |
| `terminateChaseLoop` | `shingo-core/engine/fleet_terminate_chase.go` | `startClaimAndTerminateSweeps` | 60s (`terminateChaseInterval`) | terminateChaseLoop runs chaseUnterminatedOrders every minute. |
| `mapSyncLoop` | `shingo-core/engine/engine_map_sync.go` | `Engine.Start` | 5m (`mapSyncInterval`) | mapSyncLoop evaluates both gates on a slow ticker. |
| `runDemandReconciler` | `shingo-core/engine/demand_reconciler.go` | `startDemandReconciler` | config `demand.reconcile_interval` | runDemandReconciler runs reconcileDemandEpisodes every demand reconcile interval until the engine stops. |
| `ReconciliationService.Loop` | `shingo-core/engine/reconciliation_service.go` | `startReconciliationLoop` | config `staging.sweep_interval`, else 5m (`config.DefaultStagingSweepInterval`) | Loop runs the reconciliation passes every interval until stopCh closes: the summary (logged when not ok), auto-confirm of stuck delivered orders (when its timeout is set), the stuck reshuffle-parent re-drive, the orphaned-reservation reap, the stranded-bin sweep and the shadow logs. |
| `Cache.Run` | `shingo-core/dispatch/eta/medians.go` | `Engine.Start` | 10m (`refreshInterval`) | Run refreshes the cache every refreshInterval until stopChan closes. |
| `binHoldLoop` | `shingo-core/engine/bin_hold.go` | `Engine.Start` | 60s (`binHoldTickInterval`) | binHoldLoop unlocks expired hold locks every minute until the engine stops. |
| `ThresholdMonitor.Run` | `shingo-core/engine/threshold_monitor.go` | `Engine.Start` | once, after 3s | Run waits a short grace period, performs the startup sweep, then returns; ctx cancelled ends it early. |
| `SourceabilityMonitor.Run` | `shingo-core/engine/sourceability_monitor.go` | `Engine.Start` | 2m (`sourceabilityFullInterval`) | Run does a startup full recompute, then runs the periodic full recompute until ctx is cancelled. |
| `KanbanKeeper.Run` | `shingo-core/engine/kanban_keeper.go` | `Engine.Start` | 30s (`keeperTickInterval`) | Run ticks until ctx is cancelled. |
| `Poster.Run` | `shingo-core/cms/poster/poster.go` | `runCMSPoster` | `Poster.cfg.PollInterval` | Run drains until ctx is done. |

<!-- /generated -->

Started outside `Engine.Start`, so not in the table above:

| Mechanism | Where | Started by | Cadence |
|---|---|---|---|
| `staleEdgeLoop` | `messaging/core_handler.go` | boot | 60s |
| RDS grace poller (the RDS backend's `OrderTracker`) | `rds/poller.go` | `OrderTracker.Start` | configured interval |

### The lane liveness floor — three passes, one tick

`laneLivenessFloorLoop` (defined in `engine/engine_background.go`, started by
`Engine.Start` in `engine/engine_lifecycle.go`) runs three passes on every tick,
and **the order is load-bearing** — each one re-drives machinery the next would
otherwise misread:

| # | Pass | Where | Acts or reports |
|---|------|-------|-----------------|
| 1 | `Dispatcher.SweepLaneWaiters` | `dispatch/lane_floor.go` | **acts** — re-drives waits an event should have released, writing a `lane_floor_release` recovery action naming the order and its cause |
| 2 | `Dispatcher.SweepMutualDigHolds` | `dispatch/dig_standoff_tripwire.go` | **reports** — digs waiting on each other in a closed loop that cannot self-clear (`dig_standoff_detected`) |
| 3 | `Dispatcher.SweepStalledChapters` | `dispatch/chapter_floor.go` | **acts** — a demand in `reshuffling` with an open leg; dissolves and re-queues, or records residue (`chapter_stalled_unresolvable`) |

The tripwire runs *after* the floor because the floor's re-drive clears waits
that only looked circular; asking first would report standoffs the next line
dissolves. The chapter watchdog runs last for the same reason. Dig admission is
supposed to make a mutual hold unreachable, so every one the tripwire reports is
a defect in the usable-capacity claim, not a routine event.

All three are silent at zero. Per-release logging is deliberately omitted — each
release writes its own `recovery_actions` row, and a periodic "released 0" line
would be exactly the cry-wolf the reconciliation sweeps warn about.

The floor interval is a **maximum wait**, not a poll interval: the events are the
primary release path and the floor is the backstop for when one does not fire.
The histogram of floor releases grouped by cause is therefore a ranked worklist
of missing emitters — see [queue-releasers.md](queue-releasers.md) for the
releaser doctrine that makes it readable.

## Core — per-event instruments (not sweeps)

These fire at a call site rather than on a ticker. They are listed here so this
page reads as the complete watchdog inventory, but nothing schedules them and
none of them will notice a problem on their own if the path is never taken.

| Instrument | Where | Fires on |
|---|---|---|
| `noteUngatedDigProposal` / `UngatedDigTally` | `dispatch/ungated_dig_tripwire.go` | a dig proposed without passing the gate |
| `refuseArrival` / `ArrivalRefusal` | `engine/arrival_guard.go` | an arrival that cannot be applied, carrying a reason and context |
| `NoteBurialShadow` / `BurialTally` | `service/burial_shadow.go` | an order-driven arrival into a lane slot, after its commit |

### The burial shadow

A burial is a placement landing shallower in a lane than a bin a live order holds. The burial
shadow reads, logs and counts burials and refuses nothing. Its two halves mean opposite things:

- **Soft holds are data.** The burial guard (the burial clause of `findStoreSlot`) refuses a store
  slot in front of a hard-claimed bin and does not look at soft holds: a soft hold is a plan, and the
  held-bin path re-resolves a buried plan into a dig. The count sizes how often that re-plan is paid
  for.
- **Hard claims are a tripwire.** The guard makes such a burial impossible through the store-slot
  selector, so an event means a placement reached a lane without consulting it; expected zero
  (`Bypass`). Three populations are counted apart so they cannot make the tripwire read dirty: a dig
  leg's placement, whose shuffle slots never consult the selector (`DigUncovered`); a claim created
  after the selector looked (`Churn`); and a dig admitted past a granted mouth (`DigPastGrant`).

It runs at the order-driven arrival funnels (`BinService.ApplyArrival`, and the engine for the
multi-bin settle), after the arrival transaction commits, and returns nothing:

1. Arrival is the one moment a burial is a fact; a count at the slot confirm records an intended
   burial that a cancel, or a holder pulling its bin out first, can undo.
2. The population is the right one: an operator's hand Move does not come through these funnels,
   and the bin event carries no field that would tell the two apart.
3. A bin lands once, where the slot confirm re-runs every dispatch tick.
4. A caller has nothing to branch on, so the instrument cannot refuse a placement.

The log line is the dataset: one line per buried bin, prefixed `burial-shadow`, naming
`holder_order`. `held_for` is the hold's age at burial, a lower bound on what protecting that class
would have cost; the full interval joins `holder_order` to `order_history`. The since-boot counters
(`BurialTally`) are a reading aid, reset on restart, printed once per reconciliation pass.

## Core — BinUpdatedEvent's two reader classes

`BinUpdatedEvent`'s subscribers split by what being wrong costs them, not by what
they read, and a new subscriber says which class it joins where it subscribes.

- **Nudge** subscribers re-read authoritative state: the fulfillment scanner
  trigger, the lane gate, the sourceability monitor, SSE and the threshold
  monitor. A duplicate event is harmless and a miss costs latency. Each but the
  threshold monitor has a periodic floor (the scanner's pass, the lane gate's
  waiter sweep, the sourceability full recompute); the threshold monitor re-reads
  on the payload's next bin event (`ThresholdMonitor.handleBinUpdated`).
- **Record** subscribers write a fact: the audit journal and the CMS ledger
  (`RecordMovementTransactions`). A duplicate is a false journal row or a phantom
  transfer at the plant's inventory boundary, and a miss is a permanent hole,
  since nothing re-derives a physical move. The event can fire more than once for
  one move, so a record subscriber carries its own dedup: for CMS, the event's
  `Replay` flag and the `idx_cms_txn_one_movement` unique index.

## Edge — background loops

Every loop Edge's `Engine.Start` starts, in the order it starts them.

<!-- generated: shingo-edge/engine Engine.Start -->

| Loop | Where | Started by | Cadence | What it does |
|---|---|---|---|---|
| `Manager.sseLoop` | `shingo-edge/plc/sse.go` | `Manager.StartWarLinkPoller` | no ticker | sseLoop is the top-level goroutine for SSE mode. |
| `Manager.warlinkPollLoop` | `shingo-edge/plc/manager.go` | `Manager.StartWarLinkPoller` | `WarLinkConfig.PollRate`, else 2s | warlinkPollLoop is the poll-mode goroutine: one WarLink fetch now, then one each WarLink poll rate until the poller or the manager stops. |
| `Manager.pollLoop` | `shingo-edge/plc/manager.go` | `Manager.StartPolling` | config `poll_rate`, else 1s (`config.DefaultPollRate`) | pollLoop reads every polled reporting point each counter poll interval until the manager stops. |
| `Watch.Run` | `protocol/liveness/liveness.go` | `Engine.Start` | 5s (`checkEvery`) | Run reads the loops every 5 s until stop closes. |
| `strandedMonitor.run` | `shingo-edge/engine/uop_stranded_monitor.go` | `startStrandedMonitor` | 60s (`strandedScanInterval`) | run sweeps once at boot, then scans every node each strandedScanInterval until the engine stops. |
| `runDemandReconciler` | `shingo-edge/engine/demand_reconciler.go` | `startDemandReconciler` | 60s (`demandReconcileInterval`) | runDemandReconciler runs reconcileDemand every demandReconcileInterval until the engine stops. |
| `runLinesideReporter` | `shingo-edge/engine/lineside_reporter.go` | `startLinesideReporter` | 60s (`linesideReportInterval`) | runLinesideReporter sends this Edge's lineside report every linesideReportInterval until the engine stops (reportLinesideLevels). |
| `catidMonitor.run` | `shingo-edge/engine/plc_catid_monitor.go` | `startCatidMonitor` | 500ms (`plcPollInterval`) | run is the monitor's goroutine: a read every plcPollInterval on the process clock, each stamped with it, so every time the monitor writes (a read, a confirm, the declaration's window, a refusal, the verify deadline) is on the clock the engine stamps its rows and changeovers with. |
| `catidMonitor.runSlotWatch` | `shingo-edge/engine/catid_slot_watch.go` | `startCatidMonitor` | 1m (`slotWatchInterval`) | runSlotWatch is the watch's goroutine: a pass a minute of the process clock until the engine stops, apart from the monitor's tick. |
| `startIntentWorker` | `shingo-edge/engine/release_act.go` | `Engine.Start` | 15s (`intentFloor`) | startIntentWorker runs the worker goroutine, the 15 s floor, and the boot sweep of every node holding an intent. |
| `robotWatchLoop` | `shingo-edge/engine/robot_watch.go` | `startRobotWatchLoop` | 5s (`protocol.RobotWatchInterval`) | robotWatchLoop opens and closes the ephemeral link as Core names the topic, and sends robot.watch at once when the shown orders change and again each interval (every) while any are shown, until the engine stops. |

<!-- /generated -->

## Edge — boot and per-event passes, and loops started elsewhere

| Mechanism | Where | Started by | Cadence |
|---|---|---|---|
| `SweepPushLoaders` / `rePushOwnLoader` | `engine/operator_demand_loader.go` / `engine/wiring_completion.go` | register ack / window free (CLEAR, L2 landing) | one-shot / per event, own loader only |
| `SweepPushUnloaders` / `rePushOwnUnloader` | `engine/operator_demand_unloader.go` / `engine/wiring_completion.go` | register ack / window free (CLEAR, PUSH EMPTY, U2 pickup; U2 landing as fallback) | one-shot / per event, own unloader only |
| `MaybeCreateUnloaderFullIn` | `engine/operator_demand_unloader.go` | produce release carrying `capture_lineside` (changeover evac at 0, sim operator, API client; not the station HMI) | per event |
| plant-claims snapshot | `messaging/plant_claims_publisher.go` | Start | **60m**; skipped while Core speaks feeds |
| `restoreChangeoverState` | `engine/changeover_restore.go` | Start | boot once |
| `sweepChangeovers` / `actAskedAgain` | `engine/changeover_act_again.go` | `reconcileDemand` looks: a waiting position nothing old works is planned once START's act is answered or has lapsed, and a changeover with an old order at a position it changes owes its act / the next heartbeat ack asks Core for it again | 60s / per ack that finds one owed |
| `applyHoldAndReplay` | `engine/wiring_counter_delta.go` | counter delta with no bound bin | per tick |
| `askAboutLiveOrders` / `EndOrdersCoreDoesNotHold` | `engine/core_sync_service.go` | `reconcileDemand` asks Core about the live orders / its answer ends one Core says twice, a pass apart, it does not hold, once its request has left the outbox | **5m** (`orderAskEvery`) while an order is live and Core is heard, and each pass while a release may be lost (`orders.UnansweredRelease`), whose answer ends nothing / per answer |
| `StartupReconcile` (the order reconcile alone) | `engine/reconciliation.go` | boot, Core's register request, `edge.stale`, the first ack after `feedAckGap` | per event |
| owned-map floor (`buildAllOwned`) | `engine/owned.go` | Start, then the heartbeat's quote (`OwnedDigests`) | boot once; **5m** (`ownedFloor`): every Edge-owned family (claims, watch list, cells) read again, under their save hooks |

## Edge — the idle cancel rule

When a line has counted no part for its idle hour (`idle_cancel.go`), the Edge sends back the robots parked at that
line waiting on a person, tells Core, and the positions they were parked at hold their auto-reorder idle until the
line counts a part or a person restarts it. On a running line nothing is cancelled. Core keeps no clock of its own
for this: the Edge has the counter.

- **The line's clock** is `reporting_points.last_poll_at`, the engine's clock at the last read that counted, stamped
  before the stroke reaches the engine, so a stroke the strict-pack hold sets aside still moves it. One reporting
  point per process (`counters.ListPolledReportingPoints`); a process with no counter is outside the rule.
- **The hour starts** at the latest of the line's last counted part, the end of its last changeover, the position's
  last restart (a person's REQUEST, or turning auto-reorder on in Processes: the keeper row's `restarted_at`), the
  line's switch turned on, and when the group parked (the latest `orders.staged_at` among its legs).
  `orders.created_at` is never read: it is SQLite's wall clock.
- **It stands down**, with no limit, while a changeover is open, and while the counter has not read since this Edge
  started or has failed since (`stationHealthTracker.readSinceBoot`): a silence it cannot hear is not a stopped line.
- **What it sends back** is a parked group, a lone order or a whole swap pair, every live leg staged at a station
  wait this Edge authored (`parkedLeg`): never an order no robot has reached, one moving, one Core released, or a leg
  Core made. Cancelling a leg makes Core cancel its partner, so a pair goes back only whole.
- **Within a pass** it runs first (`reconcileDemand`) and writes the idle hold at a group's position before it
  cancels, so the level pass after it asks for nothing. The cancels go through `orders.Manager.AskCancel`, with
  `protocol.CancelReasonLineIdle` and `protocol.CancelActorEdge`; the cancel never expires.
- **A counted part ends an idle hold.** The rule's own hold (`held_by` the idle rule, `domain.KeeperByIdleRule`)
  ends when the line's last counted part (`reporting_points.last_part_at`) passes its `held_at`, read from the
  database, so a restart while the Edge was down ends it too (`processes.EndIdleHolds`). Core's give-up (an idle hold
  by Core) may have been written at a running line, where a part ends nothing. A pass that finds the line's last part
  its hour ago, with the counter read, makes it the rule's own on its row (`processes.TakeIdleHolds`: the who, not the
  why the board shows), so the next part ends it whether the Edge restarted in the stop or not. An Edge that was off,
  or could not read the counter, while the line ran has seen no stop. A person's restart ends either.
- **Cost per pass:** one statement (the polled points); per line silent for its hour, two more (`TakeIdleHolds`,
  `ChangeoverBounds`) and its live orders when no changeover is open; only for a group parked past its hour, the
  line's nodes and a re-read under the locks. Nothing per PLC tick.

## Edge — the anomaly board's staleness bounds

The Edge's anomaly board (`ListAnomalies` in `shingo-edge/store/reconciliation`) flags a live order that has not
advanced: after two hours when its `queue_code` is `waiting_for_material`, after thirty minutes otherwise. That
mirrors Core's split (`stuckOrderAge` and `materialWaitAge` in `shingo-core/store/reconciliation`): an order
waiting on material is waiting by definition, and a board that flags every such wait at thirty minutes trains
people to ignore it.

It keys on the code, not the cause, because the cause is Core's alone and does not cross the wire. So it is coarser
than Core's by construction: `waiting_for_material` covers the real shortages and the fail-closed family
(read-failed, claim-failed), which Core separates by cause, so an outage on an Edge order gets two hours of quiet
where Core raises it at thirty minutes; Core's board is the one to read for that. The node-group resolver's two
causes land on the same answer on both boards: the long bound under `waiting_for_material`, the short one under
`waiting_for_slot`. Pinned by `TestListAnomalies_MaterialWaitGetsTheLongerBound`.
