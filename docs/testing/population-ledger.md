# Test population ledger

One row per removed, folded or rewritten test. Codes: STRENGTHEN, STALE, TIMING, COST, DEAD, DUP, FOLD
(definitions: the gate-speed brief §3.3). `scripts/check-test-ledger.sh` fails the gate when a `func Test`
present at the merge base is absent at the tip without a row here.

## Coverage

Every row's coverage Δ comes from one measurement of the whole branch, not one per row: a profile per tag
set (untagged, `docker,lockcheck`, and `sim` over the sim-only tests) with
`-coverpkg=shingo/protocol/...,shingo/shared/...,shingocore/...,shingoedge/...,shingo/integration/...`, taken
before the first row and again at the tip, compared block by block over the files the branch did not change
(a changed file is compared by its covered statements). The base was profiled twice to see what moves between
two runs of one tree (untagged 1 block, docker 29, sim 3: goroutine and teardown races); a block lost only
within that noise is not counted.

Result: docker 0, sim 0, untagged 12 blocks (14 statements), none from a row below:

- 5 were covered by the edge `www` tests only through rows other tests had left in the database they all
  shared, which a database per test removes: `apiGetHourlyCounts`' sum over every process, a containment
  list loop and a process-service loop. (`TestApiGetHourlyCounts_NoProcessReturnsEmpty` asserts the status
  alone; nothing pins the sum.)
- 7 were reached only because the door walk ran for a minute: `Uptime() > 30`, three ticker cases and the
  PLC SSE backoff past 32 s. The walk now runs for ten seconds.

No assertion read any of the twelve.

## Rows

### STRENGTHEN — `TestDoorWalk_EveryWriteToAStationViewIsAnnounced`
- test: `TestDoorWalk_EveryWriteToAStationViewIsAnnounced` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestDoorWalk_EveryWriteToAStationViewIsAnnounced$'` · `shingo-edge/cmd/shingoedge/door_walk_test.go:128` @ `22c81558` · tags `none`
- code: STRENGTHEN
- assertion map: every old assertion kept, unchanged (status `door_walk_test.go:233-235` → `:270-272`; moved vs fixture `:248-250` → `:285-287`; judge `:360-380` → same function). Added: the read after each door quotes the ETag read before it, as `operator.js:180` does; a view the door did not move must answer 304 with that ETag and no body (`door_walk_test.go:326-330`), one it moved 200 with a new ETag (`:331-335`). Before, the walk compared the ETags of two plain GETs and never sent `If-None-Match`, so a populated board's 304 through the real router was asserted only by `TestIdleCost_TwentyTwoHomeBoard`.
- mutation: `writeConditional` answers every conditional GET with the body:
  ```diff
  --- a/shingo-edge/www/handlers_operator_stations.go
  +++ b/shingo-edge/www/handlers_operator_stations.go
  @@ -138,10 +138,6 @@ func writeConditional(w http.ResponseWriter, r *http.Request, body []byte) {
   	w.Header().Set("Cache-Control", "no-cache")
  -	if r.Header.Get("If-None-Match") == etag {
  -		w.WriteHeader(http.StatusNotModified)
  -		return
  -	}
   	w.Header().Set("Content-Type", "application/json")
  ```
  · old test at base: `go test -count=1 -tags lockcheck -run '^TestDoorWalk_EveryWriteToAStationViewIsAnnounced$' ./cmd/shingoedge/` → `--- PASS: TestDoorWalk_EveryWriteToAStationViewIsAnnounced (61.31s)` (not in its scope) · rewritten red at tip: same command → `door_walk_test.go:204: view 1 answered 200 and a full body to If-None-Match of its own ETag "W/\"466649ab5a41db53\""` (219 such lines), `--- FAIL: TestDoorWalk_EveryWriteToAStationViewIsAnnounced (11.89s)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `f4ea3b2c`

### STRENGTHEN — `TestRunningCost_ABoardRebuildsOnlyForItsOrders`
- test: `TestRunningCost_ABoardRebuildsOnlyForItsOrders` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestRunningCost_ABoardRebuildsOnlyForItsOrders$'` · `shingo-edge/cmd/shingoedge/running_cost_test.go:44` @ `22c81558` · tags `none`
- code: STRENGTHEN
- assertion map: every old assertion kept, unchanged (rebuilt iff the board draws the order `running_cost_test.go:134-136` → `:142-144`; first view 200 `:194-196` → `:204-206`). Added: the conditional view GET whose statements price a rebuild must answer 304 with at least one statement (`running_cost_test.go:97-103`); the header said it measured "one 304 view GET" and nothing checked the status. This is `TestIdleCost_TwentyTwoHomeBoard`'s 304 check (`idle_cost_test.go:87-89`), on the same 22-home board, router and counting store.
- mutation: the `writeConditional` diff above · old test at base: `go test -count=1 -tags lockcheck -run '^TestRunningCost_ABoardRebuildsOnlyForItsOrders$' ./cmd/shingoedge/` → `--- PASS: TestRunningCost_ABoardRebuildsOnlyForItsOrders (8.79s)` (not in its scope) · rewritten red at tip: same command → `running_cost_test.go:102: the press board's conditional view answered 200 with 18 statements: the cost measures no 304`, `--- FAIL: TestRunningCost_ABoardRebuildsOnlyForItsOrders (0.59s)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `f4ea3b2c`

### COST — `TestIdleCost_TwentyTwoHomeBoard`
- test: `TestIdleCost_TwentyTwoHomeBoard` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestIdleCost_TwentyTwoHomeBoard$'` · `shingo-edge/cmd/shingoedge/idle_cost_test.go:34` @ `22c81558` · tags `none`
- code: COST
- assertion map: first view answers 200 (`idle_cost_test.go:58-61`) → `running_cost_test.go:204-206` (same board) and `door_walk_test.go:331-337`; the idle poll answers 304 with statements > 0 (`:87-89`) → `running_cost_test.go:97-103` (same 22-home board) and `door_walk_test.go:326-330` (press and loader boards, after every door that moves nothing); Touch returns no error (`:93-95`) → `door_walk_test.go:682-705` (`touchedByStream`: the station is online and seen once its stream connects; the router's toucher discards Touch's error, so its effect is what can be asserted); the station stream sends a connected frame (`:146`) → `door_walk_test.go:669-672`. The per-hour statement and byte figures were logged, never asserted: dropped, numbers to the evidence file. `twentyTwoHomeBoard` moved verbatim to `running_cost_test.go:252`, its one remaining caller.
- mutation: the `writeConditional` diff above · old test red at base: `go test -count=1 -tags lockcheck -run '^TestIdleCost_TwentyTwoHomeBoard$' ./cmd/shingoedge/` → `idle_cost_test.go:88: the idle poll answered 200 with 19 statements: the measurement measured nothing` · survivors red at tip: the two STRENGTHEN rows above
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `f4ea3b2c`

### DUP — `TestFeedsPin_HeartbeaterCountsActiveOrders`
- test: `TestFeedsPin_HeartbeaterCountsActiveOrders` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestFeedsPin_HeartbeaterCountsActiveOrders$'` · `shingo-edge/cmd/shingoedge/main_feedspin_test.go:160` @ `22c81558` · tags `none`
- code: DUP
- assertion map: main.go's `messaging.NewHeartbeater` call has 5 arguments (`main_feedspin_test.go:179`) → the compiler: the constructor takes 5 (`messaging/heartbeat.go:83`) and its seven test callers pass 5 (`messaging/heartbeat_feedspin_test.go:51,70,111`, `messaging/heartbeat_test.go:18,43,64,92`); the last argument reads no `db.CountActiveOrders` (`:180-185`) → the compiler (the fifth parameter is `ordersTopic string`) and, for the per-beat count it stands for, `messaging/heartbeat_feedspin_test.go:79-85` (the body carries no `active_orders`); no call found (`:192-194`) dropped because `hb` is used at `main.go:295-343` and passed to `buildInboundRouter`, so a missing construction does not compile, and a renamed constructor is not a regression.
- mutation: X5's order count put back (constructor, call site, wire field):
  ```diff
  --- a/protocol/payloads.go
  +++ b/protocol/payloads.go
   type EdgeHeartbeat struct {
   	StationID string `json:"station_id"`
  +	Orders    int    `json:"active_orders"`
  --- a/shingo-edge/messaging/heartbeat.go
  +++ b/shingo-edge/messaging/heartbeat.go
  +// ActiveOrderCountFunc returns the number of active (non-terminal) orders.
  +type ActiveOrderCountFunc func() int
  +
   type Heartbeater struct {
  +	orderCountFn ActiveOrderCountFunc
  -func NewHeartbeater(client *Client, stationID, version, instance string, ordersTopic string) *Heartbeater {
  +func NewHeartbeater(client *Client, stationID, version, instance string, ordersTopic string, orderCountFn ActiveOrderCountFunc) *Heartbeater {
  +		orderCountFn: orderCountFn,
   	b := &protocol.EdgeHeartbeat{StationID: h.stationID}
  +	if h.orderCountFn != nil {
  +		b.Orders = h.orderCountFn()
  +	}
  --- a/shingo-edge/cmd/shingoedge/main.go
  +++ b/shingo-edge/cmd/shingoedge/main.go
  -	hb := messaging.NewHeartbeater(msgClient, stationID, Version, instanceID, cfg.Messaging.OrdersTopic)
  +	hb := messaging.NewHeartbeater(msgClient, stationID, Version, instanceID, cfg.Messaging.OrdersTopic, func() int {
  +		return db.CountActiveOrders()
  +	})
  ```
  · old test red at base: `go test -count=1 -tags lockcheck -run '^TestFeedsPin_HeartbeaterCountsActiveOrders$' ./cmd/shingoedge/` → `main_feedspin_test.go:189: NewHeartbeater argument count = 6, want 5 (after X5: 5)` and `main_feedspin_test.go:189: last argument reads db.CountActiveOrders = true, want false (after X5: false)` · survivor red at tip, arity arm: `go test -count=1 -tags lockcheck -run '^TestFeedsPin_HeartbeatCountsActiveOrdersEveryBeat$' ./messaging/` → `messaging\heartbeat_feedspin_test.go:51:62: not enough arguments in call to NewHeartbeater` (have 5, want 6); with those callers given `nil` for the new parameter → `heartbeat_feedspin_test.go:89: active_orders on the heartbeat body = true, want false (after X5 (was 1 order count per body): false)` and `--- FAIL: TestFeedsPin_HeartbeatBodyBytes`. Last-argument arm at arity 5 (the closure in place of `cfg.Messaging.OrdersTopic`): `go build ./cmd/shingoedge/` → `cmd\shingoedge\main.go:294:76: cannot use func() int {…} (value of type func() int) as string value in argument to messaging.NewHeartbeater`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `5d73ed29`

### STALE — `TestFeedsPin_SubjectClosureSteps`
- test: `TestFeedsPin_SubjectClosureSteps` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestFeedsPin_(SubjectClosureSteps|AckDoesNotReconcile|PublishOnRegister)$'` · `shingo-edge/cmd/shingoedge/main_feedspin_test.go:68` @ `22c81558` · tags `none` (the file header, shared with `TestFeedsPin_AckDoesNotReconcile` and `TestFeedsPin_PublishOnRegister`)
- code: STALE
- assertion map: no assertion change. The header (`main_feedspin_test.go:12-15`) said the closures sit inside a function that needs a live Kafka client, "so there is no seam to drive them". They are built by `buildInboundRouter` (`main.go:1112`, from "feat(www,edge): the boards are told, not polled, rebuild only what changed, and say what they know and how old it is (floor-visible)"), which needs no Kafka client, and the door walk dispatches every inbound key through it. The new header says so, says why the call lists stay source-shape pins (the walk asserts the board effect, not the calls), and says where the deleted heartbeater pin's assertions live.
- mutation: no assertion change; the header diff is the change
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `5d73ed29`
### TIMING — `TestReleaseU1_TheAskAddsNoWaitToTheRelease`
- test: `TestReleaseU1_TheAskAddsNoWaitToTheRelease` · pkg `shingoedge/engine` · run `-run '^TestReleaseU1_TheAskAddsNoWaitToTheRelease$'` · `shingo-edge/engine/unloader_ask_pending_test.go:79` @ `22c81558` · tags `none`
- code: TIMING
- assertion map:
  - `unloader_ask_pending_test.go:92-95` (median of 5 releases with Core silent, minus the median of 5 with no U1, under AskWait/2) → `unloader_ask_pending_test.go:87-101`: one release with Core silent and the ask's wait on a stopped `clock.Manual`; it must return. Any positive wait on the ask never runs out there, so the bound is now "no wait at all", where it was "under 1 s".
  - `:39-41` (each release's outcome string) → `:32-37` `wantReleased`, the same string, at `:93`.
  - added witness `:102-111`: the U1's `loader.retrieve` ask is on the outbox, Core answered none, the window shows it pending (the old form passed with no U1 asked at all).
  - `:90-91` `t.Logf` of the three medians: dropped because it asserted nothing; the Core-answering arm and the no-U1 baseline existed only to feed it and the subtraction. Base medians (solo, N=3): no U1 25.6/26.1/25.9 ms; Core silent 18.2/18.2/22.0 ms; Core answering 22.5/25.3/34.1 ms.
- mutation: `shingo-edge/engine/operator_demand_unloader.go`, `askUnloaderFulls`:
  ```diff
  -	a, err := e.AskLate(protocol.AskLoaderRetrieve, req, 0, func(a *protocol.EdgeAnswer) {
  +	a, err := e.AskLate(protocol.AskLoaderRetrieve, req, AskWait*3/4, func(a *protocol.EdgeAnswer) {
  ```
  · old test red at base: `go test -count=1 -tags lockcheck -run '^TestReleaseU1_TheAskAddsNoWaitToTheRelease$' ./engine/` → `unloader_ask_pending_test.go:93: release with Core not answering took 1.5184054s, 1.4942143s over the baseline 24.1911ms, want under 1s more: the U1's ask must not be waited for`
  · survivor red at tip: same command → `unloader_ask_pending_test.go:100: the release did not return within 30s with Core not answering its U1: it waits on the ask`
  · with `AskWait/4` in place of `AskWait*3/4`: old test GREEN at base (`median ... Core not answering 519.4563ms`, `--- PASS`), survivor red at tip (the same `:100` line). With `e.askUnloaderFulls(loader, window, served)` removed: survivor red at tip (`:103: no ask on the outbox`).
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (`git grep -n 'TheAskAddsNoWaitToTheRelease\|timedRelease'` over the five modules: the test's own file only)
- verified at: `cb19739f` with this commit's test diff applied

### STRENGTHEN — `TestRegression_RemovalOrderClearsBinPointer`
- test: `TestRegression_RemovalOrderClearsBinPointer` · pkg `shingoedge/engine` · run `-run '^TestRegression_RemovalOrderClearsBinPointer$'` · `shingo-edge/engine/uop_regression_test.go:24` @ `22c81558` · tags `none`
- code: STRENGTHEN
- assertion map:
  - `uop_regression_test.go:55-60` (the test nulled `active_bin_id` itself, "simulate pickup clear", then asserted it nil) → `uop_regression_test.go:49-53`: `HandleBinPickedUp` at the line's slot for the bound bin, then `ActiveBinID == nil`. The old comment's reason for not driving it ("needs inventoryDelta wired, which test contexts don't") was false: `testEngine` wires `fakeDeltaSink{db}` (`produce_swap_test.go:130`).
  - the same `:58-60` read after the completion → `:55-59`: still nil after `emitOrderCompleted` (a removal binds nothing).
  - fixture `seedReconcilerNode` (named for the reconciler deleted in "refactor: flip bin UOP authority to Edge, delete reconciler"; its only user) → `seedConsumeNode`, the same graph; `test_node_seed_test.go` deleted.
- mutation: `shingo-edge/engine/handler_bin_picked_up.go:230`, the leave at pickup:
  ```diff
  -	if bound {
  +	if false && bound {
  ```
  · old test GREEN at base: `go test -count=1 -tags lockcheck -run '^TestRegression_RemovalOrderClearsBinPointer$' ./engine/` → `ok  shingoedge/engine` (it set the pointer it asserted)
  · survivor red at tip: same command → `uop_regression_test.go:52: after the pickup ActiveBinID = 99, want nil (the bound bin left the slot)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: `shingo-edge/engine/uop_regression_test.go` T3's header cited the phantom `TestRegression_RemovalOrderClearsBinAndZeroesUOP`; it now cites this test, and the phantom's allow-list entry is dropped from `shingo-edge/engine/release_census_test.go` `phantomCitations`
- verified at: `004c6f8e` with this commit's test diff applied

### DUP — `TestRegression_11_DeliveryOrderStillResetsLineUOP`
- test: `TestRegression_11_DeliveryOrderStillResetsLineUOP` · pkg `shingoedge/engine` · run `-run '^TestRegression_11_DeliveryOrderStillResetsLineUOP$'` · `shingo-edge/engine/uop_regression_test.go:69` @ `22c81558` · tags `none`
- code: DUP
- assertion map: `uop_regression_test.go:106-110` (`RemainingUOPCached == 200` after a delivery of bin 202 to the line, Core's count 200 on the landing) → `uop_regression_test.go:104-107` @ tip in `TestRegression_DeliveryResetsToCapacityWithBin`: the same assertion, verbatim, on the same fixture shape (`seedConsumeNode` cap 200, runtime 50, complex order with steps to the node, confirmed, bin set, `emitOrderCompletedWithBinUOP(..., 200)`), which also asserts the bind (`:108-111`). The header's "positive counterpart" reason moves to the survivor's header; its `binArrivingAt`/`resolveReplenishUOP` lines (both deleted in "refactor(uop): bind runtime cache to release-click + delivered, not confirm") go with it.
- mutation: `shingo-edge/engine/handler_bin_landed.go:50`, the landing's count:
  ```diff
  -		BinID: l.BinID, Epoch: l.Epoch, Count: l.Count, PlacedSeq: &seq,
  +		BinID: l.BinID, Epoch: l.Epoch, Count: 0, PlacedSeq: &seq,
  ```
  · removed test red at base: `go test -count=1 -tags lockcheck -run '^TestRegression_11_DeliveryOrderStillResetsLineUOP$' ./engine/` → `uop_regression_test.go:108: RemainingUOP = 0, want 200 (the count Core stamped on the delivery envelope)`
  · survivor red at tip: `go test -count=1 -tags lockcheck -run '^TestRegression_DeliveryResetsToCapacityWithBin$' ./engine/` → `uop_regression_test.go:105: RemainingUOP = 0, want 200 (the count Core stamped on the delivery envelope)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (`git grep -n 'TestRegression_11_DeliveryOrderStillResetsLineUOP'` over the five modules: its own file only)
- verified at: `004c6f8e` with this commit's test diff applied

### STALE — `TestRegression_DeliveryResetsToCapacityWithBin`
- test: `TestRegression_DeliveryResetsToCapacityWithBin` · pkg `shingoedge/engine` · run `-run '^TestRegression_DeliveryResetsToCapacityWithBin$'` · `shingo-edge/engine/uop_regression_test.go:122` @ `22c81558` · tags `none`
- code: STALE
- assertion map: no assertion change. Header: "delivery completion ... seats the count Core stamped on the envelope" → the landing seats it (`emitOrderCompletedWithBinUOP` sends landing, delivered, completion); "Companion to TestRegression_RemovalOrderClearsBinAndZeroesUOP" (no such test) → `TestRegression_RemovalOrderClearsBinPointer`, plus the removed DUP's reason (a removal filter that swallowed deliveries).
- mutation: the DUP row's `handler_bin_landed.go:50` `Count: 0` · survivor red at tip → `uop_regression_test.go:105: RemainingUOP = 0, want 200 (the count Core stamped on the delivery envelope)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: the phantom citation above (`release_census_test.go` `phantomCitations` entry dropped)
- verified at: `004c6f8e` with this commit's test diff applied

### DUP — `TestWaitKindStation_MatchesCore`
- test: `TestWaitKindStation_MatchesCore` · pkg `shingoedge/orders` · run `-run '^TestWaitKindStation_MatchesCore$'` · `shingo-edge/orders/waitkind_test.go:11` @ `22c81558` · tags `none`
- code: DUP
- assertion map: `orders/waitkind_test.go:13-15` (`orders.WaitKindStation == "station"`) → `protocol/waitkind_test.go:11-14` `TestWaitKindStation_TheWireValue` (`protocol.WaitKindStation == "station"`). Its premise ("Edge cannot import Core, so the literal here is the contract") is gone: `orders.WaitKindStation = protocol.WaitKindStation` (`orders/types.go:99`), as is Core's (`dispatch/complex.go:21` → `dispatch/plan/legs.go:125` → `protocol/waitkind.go:11`). Nothing in protocol pinned the value before this row (`TestWaitKindsPartition` reads the constant). The file held only this test and is deleted.
- mutation: `protocol/waitkind.go:11`:
  ```diff
  -const WaitKindStation = "station"
  +const WaitKindStation = "stations"
  ```
  · removed test red at base: `go test -count=1 -tags lockcheck -run '^TestWaitKindStation_MatchesCore$' ./orders/` (shingo-edge) → `waitkind_test.go:14: orders.WaitKindStation = "stations", want "station" (dispatch.WaitKindStation)`
  · survivor red at tip: `go test -count=1 -run '^TestWaitKindStation_TheWireValue$' .` (protocol) → `waitkind_test.go:13: WaitKindStation = "stations", want "station": the value crosses the wire between an Edge and a Core of other builds`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: `shingo-edge/engine/material_orders.go:50-52` (cited `TestWaitKindStation_MatchesCore`; now `TestWaitKindStation_TheWireValue`, and "mirrors Core's dispatch.WaitKindStation" corrected to the protocol alias); `shingo-edge/orders/types.go:95-98` (same correction)
- verified at: `b47a96c7` with this commit's diff applied

### DUP — `TestWaitKindStation_MatchesCore`
- test: `TestWaitKindStation_MatchesCore` · pkg `shingoedge/engine` · run `-run '^TestWaitKindStation_MatchesCore$'` · `shingo-edge/engine/material_orders_invariant_test.go:327` @ `22c81558` · tags `none`
- code: DUP
- assertion map: `engine/material_orders_invariant_test.go:329-332` (`waitKindStation == "station"`; `waitKindStation = orders.WaitKindStation`, `material_orders.go:53` at the tip) → `protocol/waitkind_test.go:11-14` `TestWaitKindStation_TheWireValue`. Its premise ("Edge cannot import Core, so the value is duplicated") is false at the tip: one definition, `protocol/waitkind.go:11`, and `TestWaitOwnershipIsDeclaredOnce` forbids a second spelling in either module.
- mutation: the row above's `protocol/waitkind.go:11` `"stations"` · removed test red at base: `go test -count=1 -tags lockcheck -run '^TestWaitKindStation_MatchesCore$' ./engine/` (shingo-edge) → `material_orders_invariant_test.go:330: waitKindStation = "stations", want "station" — this must equal dispatch.WaitKindStation, which is what Core's release fence and its population partition read` · survivor red at tip: as above → `waitkind_test.go:13: WaitKindStation = "stations", want "station": ...`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: as the row above (`git grep -n 'TestWaitKindStation_MatchesCore'` over the five modules is empty at the tip)
- verified at: `b47a96c7` with this commit's diff applied

### STRENGTHEN — `TestHandlePayloadCatalog_StoresCATID`
- test: `TestHandlePayloadCatalog_StoresCATID` · pkg `shingoedge/engine` · run `-run '^TestHandlePayloadCatalog_StoresCATID$'` · `shingo-edge/engine/catid_pin_test.go:61` @ `22c81558` · tags `none`
- code: STRENGTHEN
- assertion map: `catid_pin_test.go:66-70` (a row written by the test's own `putCatalog` reads back its CATID; `HandlePayloadCatalog` never called, despite the name and doc) → `catid_pin_test.go:69-80`: `Engine.HandlePayloadCatalog` with two payloads, one replacing an older CATID on an existing row and one new; each row's CATID is Core's afterwards. The store's own read-back stays pinned by `store/payload_catalog_sync_test.go` `TestSyncPayloadCatalog_OneTxConditionalUpsertAndPrune`.
- mutation: `shingo-edge/engine/engine.go:821`, `HandlePayloadCatalog`'s row build:
  ```diff
   			UOPCapacity: b.UOPCapacity,
  -			CATID:       b.CATID,
   			Manifest:    b.Manifest,
  ```
  · old test GREEN at base, and so is every engine test matching `-run 'CATID|Catid|Catalog'` (28 pass): `go test -count=1 -tags lockcheck -run 'CATID|Catid|Catalog' ./engine/` → `ok  shingoedge/engine`
  · survivor red at tip: `go test -count=1 -tags lockcheck -run '^TestHandlePayloadCatalog_StoresCATID$' ./engine/` → `catid_pin_test.go:78: catalog PL-7 CATID = "" after the sync, want "40012345" (Core's)`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (`git grep -n 'TestHandlePayloadCatalog_StoresCATID'` over the five modules: its own file only)
- verified at: `d36d1a07` with this commit's test diff applied

### STALE — `TestReleaseOrderWithLineside_FallthroughLogShape_IncludesOrderAndDisposition`
- test: `TestReleaseOrderWithLineside_FallthroughLogShape_IncludesOrderAndDisposition` · pkg `shingoedge/engine` · run `-run '^TestReleaseOrderWithLineside_FallthroughLogShape_IncludesOrderAndDisposition$'` · `shingo-edge/engine/operator_release_fallthrough_test.go:212` @ `22c81558` · tags `none`
- code: STALE
- assertion map: no assertion change. The file header (`:3-11`) said `ReleaseOrderWithLineside` "has four code paths" that skip the manifest sync; at the tip it is a wrapper over `runAct` (`release_doors.go:80-86`) and the skips are in `Engine.applyLeg` (`release_commit.go:92,122`), `Engine.releaseOrderWithFullLineside` (`:254`) and `release.PlanLeg` (`release/plan.go:135`). The header now names those. The test's doc (`:207-211`) named `operator_release.go`, which does not exist; it now names `Engine.applyLeg`.
- mutation: `shingo-edge/engine/release_commit.go:92`:
  ```diff
  -		e.logRelease("order=%d disposition=%q — skipping manifest sync: no_process_node",
  +		e.logRelease("order=%d mode=%q — skipping manifest sync: no_process_node",
  ```
  · survivor red at tip: `go test -count=1 -tags lockcheck -run '^TestReleaseOrderWithLineside_FallthroughLogShape_IncludesOrderAndDisposition$' ./engine/` → `operator_release_fallthrough_test.go:243: log line missing disposition= field: "order=1 mode=\"capture_lineside\" — skipping manifest sync: no_process_node"`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `e217c1ff` with this commit's test diff applied

### STALE — `TestReleaseOrderWithLineside_NoActiveClaim_LogsSkip`
- test: `TestReleaseOrderWithLineside_NoActiveClaim_LogsSkip` · pkg `shingoedge/engine` · run `-run '^TestReleaseOrderWithLineside_NoActiveClaim_LogsSkip$'` · `shingo-edge/engine/operator_release_fallthrough_test.go:155` @ `22c81558` · tags `none`
- code: STALE
- assertion map: no assertion change. `:197` called the `toClaim is nil` line the "existing log line shape (pre-cleanup)"; the string is in no `engine/*.go` at the tip (a grep scoped to `engine/` reads the test as dead), it is written by `release.PlanLeg` (`release/plan.go:135`), which the comment now says.
- mutation: `shingo-edge/release/plan.go:135`, `toClaim is nil (runtime` → `toClaim is missing (runtime` · survivor red at tip: `go test -count=1 -tags lockcheck -run '^TestReleaseOrderWithLineside_NoActiveClaim_LogsSkip$' ./engine/` → `operator_release_fallthrough_test.go:206: toClaim==nil log line not found.`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `e217c1ff` with this commit's test diff applied

### FOLD — `TestFindCMSBoundary_StoreErrorPropagates`
- test: `TestFindCMSBoundary_StoreErrorPropagates` · pkg `shingocore/engine` · run `-run '^TestFindCMSBoundary_StoreErrorPropagates$'` · `shingo-core/engine/cms_transactions_test.go:135` @ `22c81558` · tags `docker`
- code: FOLD
- assertion map: the test called `material.FindCMSBoundary` (the `*Engine` method it once covered was deleted in "feat(cms): a bin crossing a storeroom boundary reaches the ledger"; the engine package holds no boundary walk) against real Postgres for node 99999. Split by what each half pins:
  - `cms_transactions_test.go:141-144` (`err != nil` for a missing node) → `shingo-core/store/material_store_docker_test.go:37-40,52-54`, case `FindCMSBoundary_StoreErrorPropagates` of `TestMaterialStore_AMissingRowIsAnError`: the real `*store.DB`, through `material.Store`, answers `GetNode` of a missing id with an error and no node. That is the assumption `material`'s fake encodes (`material/fake_store_test.go` `GetNode`), and it was checked nowhere else at the `*store.DB` layer (the mutation below leaves `store/nodes` `TestNodeCRUD` and `TestNodeGetByName` green).
  - `:145-147` (nil node and empty code alongside the error) → `material/material_test.go:191-202` `TestFindCMSBoundary_StoreErrorPropagates` (same name, fake store, untagged): the walk propagates the store's error with a nil node and an empty code.
  - The table's other cases (`GetBin`, `GetPayloadByCode` with `sql.ErrNoRows`) are the fake's other missing-row answers, same fixture (one test DB), tag (`docker`) and shape. The scar comment moves verbatim above the case.
- mutation: `shingo-core/store/nodes.go`, `(*DB).GetNode`:
  ```diff
  -func (db *DB) GetNode(id int64) (*nodes.Node, error) { return nodes.Get(db.DB, id) }
  +func (db *DB) GetNode(id int64) (*nodes.Node, error) {
  +	n, err := nodes.Get(db.DB, id)
  +	if err == sql.ErrNoRows {
  +		return &nodes.Node{ID: id}, nil
  +	}
  +	return n, err
  +}
  ```
  · removed test red at base: `go test -count=1 -tags docker,lockcheck -run '^TestFindCMSBoundary_StoreErrorPropagates$' ./engine/` (shingo-core) → `cms_transactions_test.go:142: expected error for missing node, got nil (node <nil>)`
  · survivor red at tip: `go test -count=1 -tags docker,lockcheck -run '^TestMaterialStore_AMissingRowIsAnError$' ./store/` → `material_store_docker_test.go:53: a missing row: found=true err=<nil>, want no value and an error` (subtest `FindCMSBoundary_StoreErrorPropagates`)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none needed. `git grep -n 'FindCMSBoundary_StoreErrorPropagates'` over the five modules at the tip: `shingo-core/material/material_test.go:186,191` (the material test of the same name, which stays) and the moved scar comment, which now resolves to that test.
- verified at: `37cf21bb` with this commit's diff applied

### STALE — `TestGateChoreo_RetrieveOwnDigLegIsNotParked`
- test: `TestGateChoreo_RetrieveOwnDigLegIsNotParked` · pkg `shingocore/dispatch` · run `-run '^TestGateChoreo_RetrieveOwnDigLegIsNotParked$'` · `shingo-core/dispatch/lane_gate_retrieve_docker_test.go:254` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: no assertion change. The MUTATION note (`:249-253`) named `laneOwnerFor`, which is no longer on this path: admission's foreign-dig arm asks `ownsDig`, which resolves through `digAskerFor`. The note now names `digAskerFor` and says the `laneOwnerFor` hop is not on the path.
- mutation: the note's own mutation at base, `lane_gate.go:922` `return *o.ParentOrderID, true` → `return orderID, true`: `ok shingocore/dispatch 6.122s` (green — the note was false) · re-derived, `lane_gate.go:760` `owner = *o.ParentOrderID` → `_ = owner`: `lane_gate_retrieve_docker_test.go:290: append calls = 0, want 1 — the leg is parked at the gate by its own parent's dig (leg 2, parent/dig owner 1, gate-staged=true)` (digAskerFor identical at base and tip)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `8cd5c7ca` + this commit

### FOLD — `TestBinMove_LosingTheBinIsNotAServerError`
- test: `TestBinMove_LosingTheBinIsNotAServerError` · pkg `shingocore/www` · run `-run '^TestBinMove_LosingTheBinIsNotAServerError$'` · `shingo-core/www/handlers_bin_race_test.go:53` @ `22c81558` · tags `docker`
- code: FOLD
- assertion map: same fixture (testHandlersWithSim, SetupStandardData, a bin at storage, an in-transit holder whose hard claim `claimForRobot` writes) and the same request. status != 500 (Fatal, `:70`) → survivor's status == 409 Fatal (`handlers_bin_move_reserved_test.go:125`); status == 409 (`:73`) → same line; message non-empty (`:81`) → survivor's message names `#holder` (`:128`); message names the bin (`:84`) → **added** to the survivor (`:131`); no core-operator row left pending (`:93-97`) → survivor's zero core-operator rows (`:138`, stronger). The scar comment moved verbatim above the survivor; `raceTheBin` had no other caller and went with the file.
- mutation: `engine/bin_move.go:328` RefusedClaimed's sentence drops the label (`"bin %s is already claimed by order #%d", label, r.Holder` → `"the bin is already claimed by order #%d", r.Holder`) · old test red at base: `handlers_bin_race_test.go:85: message "the bin is already claimed by order #1" does not name the bin` · survivor red at tip: `handlers_bin_move_reserved_test.go:131: message "the bin is already claimed by order #1" does not name the bin BIN-CLAIMED` · the survivor as it stood at base stays green under it (`ok shingocore/www 3.884s`): the label was pinned only by the folded test
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none in the five modules (the only mentions were the test's own); the survivor's header names it as replaced
- verified at: `e93355f1` + this commit

### DUP — `TestCitedTestsExist`
- test: `TestCitedTestsExist` · pkg `shingoedge/engine` · run `-run '^TestCitedTestsExist$'` · `shingo-edge/engine/release_census_test.go:343` @ `22c81558` · tags `none`
- code: DUP
- assertion map: every `Test…` named in a shingo-edge comment is a `func Test…` in the repo, `phantomCitations` excepted (`release_census_test.go:392-395`) → `shared/scripts/testcite` `Scan`, run by `scripts/check-test-citations.sh` over all five modules with no allow-list (`shared/scripts/testcite/main_test.go` `TestScan_Fixture`); the 49 `phantomCitations` rows were rewritten to the live test or to a gravestone, so the allow-list is gone with the test. A phantom whose test now exists must leave the list (`:396-401`) → dropped because there is no list. Narrower than the old reading in one place, on purpose: a name the words touching it mark as history ("it was TestX", "TestX was deleted") is a gravestone, not a pin, and is exempt (`TestCitations_Gravestones`); the old test allow-listed such lines by hand.
- mutation: `shingo-edge/domain/flow.go`, a comment citing a test that does not exist:
  ```diff
  +// Pinned by TestFlowMutation_NoSuchTest.
   package domain
  ```
  · old test red at base: `cd shingo-edge && go test -count=1 -run '^TestCitedTestsExist$' ./engine` (a `git archive 22c81558` extract) → `release_census_test.go:394: a comment cites a test that does not exist: TestFlowMutation_NoSuchTest @ domain/flow.go` · survivor red at tip: `bash scripts/check-test-citations.sh` → `shingo-edge/domain/flow.go:1: TestFlowMutation_NoSuchTest is cited but no such test exists`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (the name is cited nowhere)
- verified at: `ba1931d9` (working tree)

### DUP — `TestFeedsPin_HeartbeatAndAckTTL`
- test: `TestFeedsPin_HeartbeatAndAckTTL` · pkg `shingo/protocol` · run `-run '^TestFeedsPin_HeartbeatAndAckTTL$'` · `protocol/expiry_feedspin_test.go:18` @ `22c81558` · tags `none`
- code: DUP (the TTL-table arm only; the test stays, rewritten)
- assertion map: `DataTTLFor(subject) == 5m` for heartbeat, ack, register, registered (`expiry_feedspin_test.go:34-36`) → `protocol/protocol_test.go:304-307` (`TestDataTTLForSubjects`, the same four subjects at 5m, asserted `:320-321`); stamped lifetime `ExpiresAt - Timestamp == 5m` (`:42-44`) → kept, `expiry_feedspin_test.go:31-33`; a copy 2 minutes late is dispatched (`:45-47`) → kept, `:34-36`; the `ttlAfter`, `dispatchedLateAft` and `label` columns → dropped because every row's after equals its want (the TTL change landed) and only the failure messages read them. Not a whole-test DUP: the mutation `return clock.Now().UTC().After(hdr.ExpiresAt.Add(-4 * time.Minute))` in `IsExpiredHeader` reds this test alone in protocol (`expiry_feedspin_test.go:46: edge.heartbeat 2m0s late dispatched = false, want true (after F1: true)` at base, `:35` at tip); `TestDataTTLForSubjects` stays green under it.
- mutation:
  ```diff
   func DataTTLFor(subject string) time.Duration {
  +	if subject == SubjectEdgeHeartbeat {
  +		return 90 * time.Second
  +	}
  ```
  · old test red at base: `cd protocol && go test -count=1 .` → `expiry_feedspin_test.go:36: DataTTLFor(edge.heartbeat) = 1m30s, want 5m0s (after F1: 5m0s)` · survivor red at tip: same command → `protocol_test.go:321: DataTTLFor("edge.heartbeat") = 1m30s, want 5m0s` (the rewritten test also goes red: `expiry_feedspin_test.go:32: edge.heartbeat stamped lifetime = 1m30s, want 5m0s`)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (header rewritten; the name is cited nowhere else)
- verified at: `d912452e` (working tree)

### DUP — `TestFormatDuration_Ladder`
- test: `TestFormatDuration_Ladder` · pkg `shingo/protocol` · run `-run '^TestFormatDuration_Ladder$'` · `protocol/fault_sentence_test.go:180` @ `22c81558` · tags `none`
- code: DUP
- assertion map: its ten rows (`fault_sentence_test.go:185-194`, asserted `:197-199`) → `protocol/duration_test.go` `TestFormatDuration_TheLadder`: -5s → the -3s floor `:48-49`; 0 → `:24`; 18s → `:27`; 59s → `:28` (59.999s, same band and truncation); 1m → `:29`; 3m12s and 4m07s → `:30` (247s, the zero-padded seconds) and `:31`; 45m → `:33-34` (23m, 59m, same band); 1h30m → `:35-36` (1h 00m, 2h 05m); 25h → `:38-39` (1d 00h, 3d 04h); all asserted `:42-43`.
- mutation: a 13-mutation sweep over `FormatDuration`'s band edges and format strings: every mutation that reds the removed test reds the survivor (9 of 13); the other 4 (`<` → `<=` at 10m, 1h, 24h, and `%02dm` → `%dm`) red only the survivor. Quoted arm:
  ```diff
  -		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
  +		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes()))
  ```
  · old test red at base: `cd protocol && go test -count=1 -run '^(TestFormatDuration_Ladder|TestFormatDuration_TheLadder)$' .` → `fault_sentence_test.go:198: FormatDuration(1h30m0s) = "1h 90m", want "1h 30m"` · survivor red at tip: `go test -count=1 -run '^TestFormatDuration_TheLadder$' .` → `duration_test.go:43: FormatDuration(1h0m0s) = "1h 60m", want "1h 00m"`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (the name is cited nowhere)
- verified at: `d912452e` (working tree)

### STALE — `TestIngestor_HeaderDebugLineVsStationFilter_FeedsPin`
- test: `TestIngestor_HeaderDebugLineVsStationFilter_FeedsPin` · pkg `shingo/protocol` · run `-run '^TestIngestor_HeaderDebugLineVsStationFilter_FeedsPin$'` · `protocol/ingestor_debug_feedspin_test.go:18` @ `22c81558` · tags `none`
- code: STALE
- assertion map: debug-line prefixes (`:68`) → the same comparison, `:71`, message trimmed; dispatched (`:71`) → the same, `:74`. The header said the header line is written before the station filter; at the tip `Ingestor.HandleRaw` writes it after.
- mutation: no assertion change; header diff (the `after`/`label` columns had no reader but the messages)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandleEdgeHeartbeat`
- test: `TestFeedsPin_HandleEdgeHeartbeat` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandleEdgeHeartbeat$'` · `shingo-core/messaging/core_data_service_feedspin_test.go:110` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: every comparison kept unchanged (trace, register request, the no-ack branch, ack keys, station_id, timezone, server_ts, registry row); only the `afterTrace`/`afterAckKeys`/`label` fields, identical to the `want*` fields in every row, and the message text that printed them are gone. The doc's "today nothing at all is sent" on the error path is false: the handler acks.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandleNodeListRequest_Scope`
- test: `TestFeedsPin_HandleNodeListRequest_Scope` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandleNodeListRequest_Scope$'` · `shingo-core/messaging/core_data_service_feedspin_test.go:261` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: replies count, event subject, wantExact and wantHas kept unchanged; only the `afterReplies`/`label` fields (identical in every row) and their message text are gone.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandleNodeListRequest_GeometryAndDigest`
- test: `TestFeedsPin_HandleNodeListRequest_GeometryAndDigest` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandleNodeListRequest_GeometryAndDigest$'` · `shingo-core/messaging/core_data_service_feedspin_test.go:344` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: geometry, scene_revision, digest equals `NodesDigest`, digest stable across replies: kept unchanged. The doc's "no digest today" and `protocol.Digest` are replaced by the `NodesDigest(Nodes, Loaders, PayloadBinTypes, Family)` it asserts.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandleCatalogPayloadsRequest`
- test: `TestFeedsPin_HandleCatalogPayloadsRequest` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandleCatalogPayloadsRequest$'` · `shingo-core/messaging/core_data_service_feedspin_test.go:412` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: trace, key set {digest, payloads}, rows and code order kept unchanged; `afterKeys`, identical to `wantKeys`, is gone. The doc's "payloads only" key set is corrected.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_ListOpenSupplyRefusalsCallers`
- test: `TestFeedsPin_ListOpenSupplyRefusalsCallers` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_ListOpenSupplyRefusalsCallers$'` · `shingo-core/messaging/supply_refusal_callers_feedspin_test.go:22` @ `22c81558` · tags `none`
- code: STALE
- assertion map: callers == `["../messaging/feeds.go"]` (`:51`) → the same comparison (`:55`), message trimmed; the header now names `buildRefusalsFeed` as the one non-test caller.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandleSupplyRefusal`
- test: `TestFeedsPin_HandleSupplyRefusal` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandleSupplyRefusal$'` · `shingo-core/messaging/supply_refusal_plant_claims_feedspin_test.go:30` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: trace, payload identity, open rows, stored station/refused_by kept unchanged; the `after`/`label` columns and four "(after: same)" message suffixes are gone.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HandlePlantClaims`
- test: `TestFeedsPin_HandlePlantClaims` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandlePlantClaims$'` · `shingo-core/messaging/supply_refusal_plant_claims_feedspin_test.go:131` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: P1 mirror, P2 mirror and wantRows kept unchanged; the `after`/`label` columns and the "F5" message suffixes are gone.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### DUP — `TestFeedsPin_HandlePlantClaims_ReportRecord`
- test: `TestFeedsPin_HandlePlantClaims_ReportRecord` · pkg `shingocore/messaging` · run `-run '^TestFeedsPin_HandlePlantClaims_ReportRecord$'` · `shingo-core/messaging/supply_refusal_plant_claims_feedspin_test.go:242` @ `22c81558` · tags `docker`
- code: DUP
- assertion map (one condition, `:258`): the row exists, once (the Scan at `:256-257`) → `shingo-core/messaging/plant_claims_reports_test.go:58` (`TestHandlePlantClaims_ReportRow` step 0, P1 row `edge.test/d1`; `reportRow` returns "" with no row; more than one cannot happen, `process_id` is the primary key); station == edge.test → `:58`; digest == report.Digest → `:58`; `received_at IS NOT NULL` → dropped because the column is `NOT NULL` and `RecordPlantClaimsReport` writes it on insert and update, so a row that exists has it.
- mutation:
  ```diff
  -	prev, err := s.db.RecordPlantClaimsReport(report.ProcessID, station, report.Digest, clock.Now().UTC())
  +	prev, err := s.db.RecordPlantClaimsReport(report.ProcessID, station, "", clock.Now().UTC())
  ```
  (`shingo-core/messaging/plant_claims_reports.go`) · old test red at base: `cd shingo-core && go test -tags docker,lockcheck -count=1 -run '^TestFeedsPin_HandlePlantClaims_ReportRecord$' ./messaging/` → `supply_refusal_plant_claims_feedspin_test.go:259: report row = (1 rows, station "edge.test", digest "", stamped true), want 1 row from edge.test with digest "0123456789abcdef", stamped (F5)` · survivor red at tip: `-run '^TestHandlePlantClaims_ReportRow$' ./messaging/` → `plant_claims_reports_test.go:59: step 0: P1 row = "edge.test/", want "edge.test/d1"`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (the name is cited nowhere)
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_EdgesPageRow`
- test: `TestFeedsPin_EdgesPageRow` · pkg `shingocore/www` · run `-run '^TestFeedsPin_EdgesPageRow$'` · `shingo-core/www/handlers_edges_render_feedspin_test.go:21` @ `22c81558` · tags `docker`
- code: STALE
- assertion map: cells == want (`:52`) → the same (`:49`); no edge-unclaimed (`:55`) → the same (`:52`); `after := want` had no reader but the message.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_NodeListReplyApply`
- test: `TestFeedsPin_NodeListReplyApply` · pkg `shingoedge/engine` · run `-run '^TestFeedsPin_NodeListReplyApply$'` · `shingo-edge/engine/node_list_apply_feedspin_test.go:81` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:146`→`:154`, `:164`→`:172`, `:169`→`:177`, `:172`→`:180`, `:175`→`:183`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_EmptyLoaderSet`
- test: `TestFeedsPin_EmptyLoaderSet` · pkg `shingoedge/engine` · run `-run '^TestFeedsPin_EmptyLoaderSet$'` · `shingo-edge/engine/node_list_apply_feedspin_test.go:185` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:212`→`:220`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_CatalogApplyUnchangedWritesNothing`
- test: `TestFeedsPin_CatalogApplyUnchangedWritesNothing` · pkg `shingoedge/engine` · run `-run '^TestFeedsPin_CatalogApplyUnchangedWritesNothing$'` · `shingo-edge/engine/node_list_apply_feedspin_test.go:220` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:240`→`:248`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestHandleSupplyRefusalState_Arms_FeedsPin`
- test: `TestHandleSupplyRefusalState_Arms_FeedsPin` · pkg `shingoedge/engine` · run `-run '^TestHandleSupplyRefusalState_Arms_FeedsPin$'` · `shingo-edge/engine/supply_refusal_feedspin_test.go:67` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:148`→`:157`, `:154`→`:163`. The header's promised GetContainment non-200 pin went with GetContainment; the header now says so.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestSupplyRefusal_Emit_FeedsPin`
- test: `TestSupplyRefusal_Emit_FeedsPin` · pkg `shingoedge/engine` · run `-run '^TestSupplyRefusal_Emit_FeedsPin$'` · `shingo-edge/engine/supply_refusal_feedspin_test.go:168` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:206`→`:215`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestClearOnLoad_FeedsPin`
- test: `TestClearOnLoad_FeedsPin` · pkg `shingoedge/engine` · run `-run '^TestClearOnLoad_FeedsPin$'` · `shingo-edge/engine/supply_refusal_feedspin_test.go:220` @ `22c81558` · tags `none`
- code: STALE
- assertion map: unchanged, comments only: `:270`→`:279`, `:277`→`:286`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestSupplyRefusal_LostAckNeverReachesLoaderEdge_FeedsPin`
- test: `TestSupplyRefusal_LostAckNeverReachesLoaderEdge_FeedsPin` · pkg `shingoedge/engine` · run `-run '^TestSupplyRefusal_LostAckNeverReachesLoaderEdge_FeedsPin$'` · `shingo-edge/engine/supply_refusal_feedspin_test.go:296` @ `22c81558` · tags `none`
- code: STALE (the doc now says the lost ack heals; the name, which says the opposite, is kept)
- assertion map: unchanged, comments only: `:314`→`:326`, `:337`→`:349`, `:342`→`:354`, `:359`→`:371`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HeartbeatBodyBytes`
- test: `TestFeedsPin_HeartbeatBodyBytes` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_HeartbeatBodyBytes$'` · `shingo-edge/messaging/heartbeat_feedspin_test.go:19` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:55`→`:54`, `:58`→`:57` (comparison kept; `after`/`label` columns, equal to want in every row, and their message args dropped); want literal `:31`→`:34`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HeartbeatCountsActiveOrdersEveryBeat`
- test: `TestFeedsPin_HeartbeatCountsActiveOrdersEveryBeat` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_HeartbeatCountsActiveOrdersEveryBeat$'` · `shingo-edge/messaging/heartbeat_feedspin_test.go:68` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:82`→`:80`, `:89`→`:87` (comparison kept; `after`/`label` dropped); the active_orders case another lane cites as a survivor moved `:79-85`→`:77-83`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_NodeAndCatalogRequestBodies`
- test: `TestFeedsPin_NodeAndCatalogRequestBodies` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_NodeAndCatalogRequestBodies$'` · `shingo-edge/messaging/heartbeat_feedspin_test.go:97` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:115`→`:113`, `:118`→`:116` (comparison kept; `after`/`label` dropped). The doc now says the catalog request body is not pinned here, which has been true since the pin was written.
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_HeartbeatLoopReasksEverySecondTick`
- test: `TestFeedsPin_HeartbeatLoopReasksEverySecondTick` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_HeartbeatLoopReasksEverySecondTick$'` · `shingo-edge/messaging/heartbeat_feedspin_test.go:130` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:134`→`:134`, `:160`→`:154` (comparison kept; `after`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (`messaging/heartbeat_test.go:103` cites it by its unchanged name)
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_PlantClaimsReportBytes`
- test: `TestFeedsPin_PlantClaimsReportBytes` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_PlantClaimsReportBytes$'` · `shingo-edge/messaging/plant_claims_feedspin_test.go:35` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:59`→`:61`, `:64`→`:66`, `:68`→`:70`, `:72`→`:74`, `:75`→`:77` (comparison kept; `label` dropped); the digest comment now names `protocol.ClaimsDigest`
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_PlantClaimsHourlyLoop`
- test: `TestFeedsPin_PlantClaimsHourlyLoop` · pkg `shingoedge/messaging` · run `-run '^TestFeedsPin_PlantClaimsHourlyLoop$'` · `shingo-edge/messaging/plant_claims_feedspin_test.go:88` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:92`→`:95`, `:107`→`:108` (comparison kept; `after`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestFeedsPin_SourcingSnapshotRewrites`
- test: `TestFeedsPin_SourcingSnapshotRewrites` · pkg `shingoedge/store` · run `-run '^TestFeedsPin_SourcingSnapshotRewrites$'` · `shingo-edge/store/sourcing_state_feedspin_test.go:26` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:83`→`:82`, `:87`→`:86`, `:90`→`:89`, `:94`→`:93`, `:97`→`:96`, `:101`→`:100`, `:104`→`:103` (comparison kept; `after*`/`label` collapsed into `want*`, "was N" kept as row comments)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestContainmentJS_FeedsPin`
- test: `TestContainmentJS_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestContainmentJS_FeedsPin$'` · `shingo-edge/www/containment_js_feedspin_test.go:15` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:23`→`:24` (unchanged; doc only)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestStatus_Keys_FeedsPin`
- test: `TestStatus_Keys_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestStatus_Keys_FeedsPin$'` · `shingo-edge/www/handler_status_feedspin_test.go:19` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:55`→`:51`, `:62`→`:56` (comparison kept; the spent prediction prose dropped from the messages)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestContainmentState_FeedsPin`
- test: `TestContainmentState_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestContainmentState_FeedsPin$'` · `shingo-edge/www/handlers_containment_feedspin_test.go:214` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:219`→`:228`, `:223`→`:232`, `:260`→`:270` (all 11 rows' got/want kept; `base`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestContainmentPage_FeedsPin`
- test: `TestContainmentPage_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestContainmentPage_FeedsPin$'` · `shingo-edge/www/handlers_containment_feedspin_test.go:268` @ `22c81558` · tags `none`
- code: STALE
- assertion map: `:274`→`:284`, `:295`→`:304`, `:300`→`:309` (needles/want kept; `base`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestContainmentState_CoreDown_FeedsPin`
- test: `TestContainmentState_CoreDown_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestContainmentState_CoreDown_FeedsPin$'` · `shingo-edge/www/handlers_containment_feedspin_test.go:310` @ `22c81558` · tags `none`
- code: STALE (not a DUP: the empty-containment JSON check `:318` and its section check `:322` have no survivor)
- assertion map: `:319`→`:331`, `:323`→`:335`, `:330`→`:342`, `:345`→`:356`, `:348`→`:359`, `:351`→`:362` (conditions kept; base prose dropped from messages)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestProductionRefreshTriggers_FeedsPin`
- test: `TestProductionRefreshTriggers_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestProductionRefreshTriggers_FeedsPin$'` · `shingo-edge/www/production_refresh_feedspin_test.go:37` @ `22c81558` · tags `none`
- code: STALE (not a DUP of `TestProductionRefresh_OneStream`: the trigger list with throttles, the non-sse triggers, the handler names and the per-page rows have no survivor there)
- assertion map: `:43`→`:44`, `:48`→`:49`, `:70`→`:68`, `:104`→`:99` (comparison kept; `after`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STALE — `TestSSE_DebugLogReachesEveryClient_FeedsPin`
- test: `TestSSE_DebugLogReachesEveryClient_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestSSE_DebugLogReachesEveryClient_FeedsPin$'` · `shingo-edge/www/sse_debuglog_feedspin_test.go:70` @ `22c81558` · tags `none`
- code: STALE (the name, which says the opposite of what it asserts, is kept)
- assertion map: `:85`→`:86`, `:104`→`:103`, `:111`→`:110` (comparison kept; `after`/`label` dropped)
- mutation: no assertion change; header diff
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `d912452e` (working tree)

### STRENGTHEN — `TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire`
- test: `TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire$'` · `integration/scenarios/two_robot_release_test.go:63` @ `22c81558` · tags `docker`
- code: STRENGTHEN
- assertion map: every old assertion kept, unchanged (step 1 counts `two_robot_release_test.go:169-172` → `:172-175`; one envelope per leg `:183-185` → `:186-188`; the supply's carries nothing `:188-191` → `:191-194`; the evac's disposition `:194-204` → `:197-207`; no OrderRelease after the pickup `:236-239` → `:250-253`). Added: the evac reads not departed before `HandleRaw` (`:236-238`) and departed after it (`:244-247`): the BinPickedUp reached `HandleBinPickedUpMessage` for the evac it names (`stampDepartureIfLeftCell`). Before, step 3's absence held as well for an envelope never decoded, filtered out or routed nowhere. Its reader, `pendingReleases`, is the one step 1 shows finding both legs' envelopes. Not caught here and caught by the multi-node row below: a supply released again at the pickup (this supply is already released at the click, and a second release sends nothing). The header's `SetBinPickedUpHandler` (`:58-60`, a name nothing declares) now names the subject route the harness and `cmd/shingoedge` `buildInboundRouter` share.
- mutation: the pickup reaches no handler:
  ```diff
  --- a/shingo-edge/engine/handler_bin_picked_up.go
  +++ b/shingo-edge/engine/handler_bin_picked_up.go
   func (e *Engine) HandleBinPickedUpMessage(bp protocol.BinPickedUp) {
  +	if bp.OrderUUID != "" {
  +		return
  +	}
  ```
  · old test GREEN at base: `go test -count=1 -tags docker,lockcheck -run '^(TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire|TestScenario_MultiNodeChangeover_ReleasesStayOnTheirNode)$' ./scenarios/` (in `integration`) → `ok  shingo/integration/scenarios 5.276s` · survivor red at tip: same command → `two_robot_release_test.go:245: step 2: after its BinPickedUp the evac reads departed=false (err <nil>), want departed: the pickup never reached the handler`
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `02d36d96` with this commit's diff applied

### STRENGTHEN — `TestScenario_MultiNodeChangeover_ReleasesStayOnTheirNode`
- test: `TestScenario_MultiNodeChangeover_ReleasesStayOnTheirNode` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_MultiNodeChangeover_ReleasesStayOnTheirNode$'` · `integration/scenarios/changeover_release_multi_node_test.go:43` @ `22c81558` · tags `docker`
- code: STRENGTHEN
- assertion map: every old assertion kept, unchanged (two evac releases `changeover_release_multi_node_test.go:166-175` → `:172-181`; no OrderRelease after evac A's pickup `:196-199` → `:218-221`; none after evac B's `:217-220` → `:240-243`). Added: `departed` (`:189-197`) checks no evac departed before the pickups (`:214`), only evac A after A's (`:216`), both after B's (`:238`): each envelope reached the handler for its own evac and not the other. And after the pickups the operator's release of supply A sends one OrderRelease, supply A's (`:249-258`): the supplies the pickups left alone were releasable, so the two absences are the pickup's answer and not legs that could not have gone.
- mutation: (1) the pickup reaches no handler (the diff in the row above) · old test GREEN at base: the command above → `ok` · survivor red at tip: → `changeover_release_multi_node_test.go:216: after evac A pickup: evac 2 reads departed=false, want true`. (2) the supply goes at the evac's pickup again (the chain "feat(edge): a release is an intent the act plans and a worker keeps (S5)" deleted):
  ```diff
  --- a/shingo-edge/engine/handler_bin_picked_up.go
  +++ b/shingo-edge/engine/handler_bin_picked_up.go
   	if task, terr := e.db.GetChangeoverNodeTaskByEvacOrderID(order.ID); terr == nil && task != nil {
  +		if task.NextMaterialOrderID != nil {
  +			_ = e.ReleaseOrderWithLineside(*task.NextMaterialOrderID, ReleaseDisposition{CalledBy: "pickup"})
  +		}
  ```
  · old test red at base: → `changeover_release_multi_node_test.go:197: after evac A pickup: got 1 envelopes, want 0` · survivor red at tip: → `changeover_release_multi_node_test.go:219: after evac A pickup: got 1 envelopes, want 0` (the two-robot test is green under it at base and tip, as its row says)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none
- verified at: `02d36d96` with this commit's diff applied

### DEAD — `TestKeepStagedChangeover_EveryShapePin`
- test: `TestKeepStagedChangeover_EveryShapePin` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_EveryShapePin$'` · `shingo-edge/engine/keep_staged_changeover_pin_test.go:374` @ `22c81558` · tags `none`
- code: DEAD (the `today` column of `keepStagedChangeoverPin`; the test and its 101 subtests stay). The header `:38-43` was STALE with it and is rewritten in the same commit.
- assertion map: the one comparison, each subtest's observed row against its pin row (`keep_staged_changeover_pin_test.go:397-398`, `got != row.after`) → `:400-401` (`got != want`), the same 101 strings, unchanged. `pinRow.today` (`:425`, written by all 101 rows `:428-730`) dropped because nothing read it: the assertion arm moved to `row.after` in "fix(edge): the keeper is a keep-staged spot's only refill owner, through a changeover too" and its message in "fix(edge): a single-robot changeover collects the carrier it parked, never a stray" (both 2026-10-16); 89 of the 101 `today` strings differ from `after`. The header said "The test asserts today until that change lands, and after from then on"; both changes landed, so it now says what each row is and where the pre-change answers live (the file's history). The ALN_011 extra case's comment ("today's leg lifts it anyway", `:413`) described the `today` answer (`legs=S`); it now describes the row the test asserts (`legs=D+R+M`, the spare sent back).
- mutation: the read-by-nothing proof, then one the comparison catches. (1) every `today` string at base replaced with `"scrambled today"` (101 rows): `go test -count=1 -tags lockcheck -run '^TestKeepStagedChangeover_EveryShapePin$' ./engine/` → `ok  shingoedge/engine 7.260s`. (2) a changeover start sends no spare back:
  ```diff
  --- a/shingo-edge/engine/keep_staged_changeover.go
  +++ b/shingo-edge/engine/keep_staged_changeover.go
  @@ func (e *Engine) applyChangeoverSpots(
  -			e.returnSpare(n, ch.spot, c.InboundSource, read.payload, read.binID, origin)
  +			_, _ = read, origin
  ```
  · old test red at base: same command → `keep_staged_changeover_pin_test.go:398: got legs=M ret=0 ref=0 exp=2 n=1 | prev M | cancel ret=0 ref=0 | paused start=n cut=n / want legs=M ret=1 ref=0 exp=2 n=1 | prev M | cancel ret=1 ref=0 | paused start=n cut=n` (43 subtests FAIL) · survivor red at tip: same command → `keep_staged_changeover_pin_test.go:401:` the same got/want pair (43 subtests FAIL)
- coverage Δ: 0 in each tag set (untagged, docker,lockcheck, sim) beyond the noise floor; see Coverage above
- citations rewritten: none (`git grep -n 'pinRow\|keepStagedChangeoverPin'` over the five modules: this file only)
- verified at: `8dc164f9` with this commit's diff applied

### DUP — `TestScenario_SequentialLine_CyclesBackToBack`
- test: `TestScenario_SequentialLine_CyclesBackToBack` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_SequentialLine_CyclesBackToBack$'` · `integration/scenarios/sequential_line_test.go:134` @ `818e9d89` · tags `docker`
- code: DUP
- assertion map: every assertion is `TestScenario_SequentialLine_SecondRequestWaitsForTheSwap`'s (`integration/scenarios/sequential_line_test.go:152`), which builds the same `newKsrCell(sequential, plain)` per button and runs the same `seqRemoval`, `seqAtTheLine`, `seqLand` and `seqConfirm` for both of its two cycles, plus two refusals asserted to make nothing. removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "test(sim): the sequential line's back-to-back cycles are its refusal scenario's".
- mutation: none run for this row; the surviving test runs the removed one's helpers on the same cell, line for line
- coverage Δ: not measured for this row (no assertion or call left the package)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### STALE — `TestSeedDemo_KanbanIsSeededAtItsLevel`
- test: `TestSeedDemo_KanbanIsSeededAtItsLevel` · pkg `shingocore/cmd/seeddev` · run `-run '^TestSeedDemo_KanbanIsSeededAtItsLevel$'` · `shingo-core/cmd/seeddev/seed_demo_mg2_test.go:45` @ `818e9d89` · tags `docker`
- code: STALE
- assertion map: renamed `TestSeedDemo_KanbanIsSeededAtItsPools` (`shingo-core/cmd/seeddev/seed_demo_mg2_test.go:45`) when the seed moved to `plants/master.yaml`: the press-empties kanban is born at its pools (6 STANDARD resident, its want), so the old "at its level" assertion names a seed shape that no longer exists; the new pin reads the pools (red on the unsized seed: 6 of 8, 4 of 6). removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "test(sim): the planner golden is re-cut on the master".
- mutation: none run for this row; the rename's red-before is in that commit
- coverage Δ: not measured for this row (the same seed path runs under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestAutoCutover_UnmappedValue_StillCutsOver`
- test: `TestAutoCutover_UnmappedValue_StillCutsOver` · pkg `shingoedge/engine` · run `-run '^TestAutoCutover_UnmappedValue_StillCutsOver$'` · `shingo-edge/engine/plc_catid_monitor_test.go:355` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned a defect as intended behaviour (both CATID sets empty cut the process over); the opposite is `TestPredicate_BothSetsEmptyIsInert` (`shingo-edge/engine/catid_predicate_test.go:79`), and the automatic cutover it exercised was later removed outright (a notice and a one-tap instead). removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "fix(edge): the auto-cutover decides on one predicate, and -1 names no part".
- mutation: none run for this row; the replacing pin's red-before is in that commit
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeover_AutoCompleteFiresOnTerminalTransition`
- test: `TestChangeover_AutoCompleteFiresOnTerminalTransition` · pkg `shingoedge/engine` · run `-run '^TestChangeover_AutoCompleteFiresOnTerminalTransition$'` · `shingo-edge/engine/changeover_gate_test.go:105` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned `tryCompleteProcessChangeover` completing a changeover from an order's terminal transition; one door now completes a changeover (`completeCutover`) and a terminal transition pokes the cutover monitor instead, so the behaviour it asserted is the defect that commit's red-before list names ("a terminal transition completed a changeover"). The door's latch is `TestDoor_TerminalWriteLatchedForCompleteAndCancel` (`shingo-edge/engine/changeover_door_test.go:285`). removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "feat(edge): one door completes a changeover, and mark as running completes it".
- mutation: none run for this row
- coverage Δ: not measured for this row (`tryCompleteProcessChangeover` is gone)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestTryComplete_AutoPathRunsTheConfirmPrePass`
- test: `TestTryComplete_AutoPathRunsTheConfirmPrePass` · pkg `shingoedge/engine` · run `-run '^TestTryComplete_AutoPathRunsTheConfirmPrePass$'` · `shingo-edge/engine/changeover_gate_2prime_test.go:142` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestRestore_FlippedRowRunsTheConfirmPrePass` (`shingo-edge/engine/changeover_gate_2prime_test.go:143`): the automatic path it named (`tryCompleteProcessChangeover`) is gone, and the same pre-pass assertion (a delivered, unconfirmed placing leg does not hang the completion) now runs through the one door, from the restore of a flipped row. removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "feat(edge): one door completes a changeover, and mark as running completes it".
- mutation: none run for this row
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestReportingPoints_ListEnabledAndLookups`
- test: `TestReportingPoints_ListEnabledAndLookups` · pkg `shingoedge/store` · run `-run '^TestReportingPoints_ListEnabledAndLookups$'` · `shingo-edge/store/store_test.go:536` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestReportingPoints_ListPolledAndLookups` (`shingo-edge/store/store_test.go:541`) when the poll moved from every enabled point to `ListPolledReportingPoints` (the enabled point on its style's process's counter tag, one per process: a second enabled point drew every cart twice); the lookups' assertions are kept under the new list. removed on the changeover-catid-first branch before this ledger existed, carried by its rebase onto `818e9d89`; the row records the commit that removed it: "fix(edge): the poll counts one point per process, and names a point whose PLC WarLink lacks".
- mutation: none run for this row; that commit's red-before pins are `TestPoll_OnePointPerProcess` and `TestPoll_UnknownPLCRaisesAReadError`
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestScenario_H_R4_ALateLiftMovesTheTicksAfterTheLiftToTheNextBin`
- test: `TestScenario_H_R4_ALateLiftMovesTheTicksAfterTheLiftToTheNextBin` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_H_R4_ALateLiftMovesTheTicksAfterTheLiftToTheNextBin$'` · `integration/scenarios/carrier_handoff_pending_test.go:70` @ `818e9d89` · tags `docker`
- code: STALE
- assertion map: renamed `TestScenario_H_R4_ALateLiftsTicksAreLoggedTheNextBinLandsFresh` (`integration/scenarios/carrier_handoff_pending_test.go`): Core's old bin N - k, the after_lift refusal and no stale drop (kept); after the pickup nothing is held and the m ticks are logged (held m -> held 0, logged m); the next bin lands at M and takes its own tick in both books (M - m - 1 -> M - 1). Flipped by decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing).
- mutation: the source of this commit before the walk's consume arm became chargeOrLog (the characterisation commit's tree): the renamed test fails there on the flipped assertions, as `TestPinRuling55_SeatHoldsAndTheLedgersLandings` records case by case
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestCounterDelta_UnboundTickDrainsPileAndHoldsOnlyTheRemainder`
- test: `TestCounterDelta_UnboundTickDrainsPileAndHoldsOnlyTheRemainder` · pkg `shingoedge/engine` · run `-run '^TestCounterDelta_UnboundTickDrainsPileAndHoldsOnlyTheRemainder$'` · `shingo-edge/engine/lineside_bucket_pins_test.go:157` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestCounterDelta_UnboundTickDrainsPileAndLogsOnlyTheRemainder` (`shingo-edge/engine/lineside_bucket_pins_test.go`): the pile drains 2 and no bin delta is sent (kept); the remainder of 3 is logged, not held (pending 3 -> pending 0, logged 3). Flipped by decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing).
- mutation: the source of this commit before the walk's consume arm became chargeOrLog (the characterisation commit's tree): the renamed test fails there on the flipped assertions, as `TestPinRuling55_SeatHoldsAndTheLedgersLandings` records case by case
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestEvalStrandedGrowth_BindClearsMidWindow`
- test: `TestEvalStrandedGrowth_BindClearsMidWindow` · pkg `shingoedge/engine` · run `-run '^TestEvalStrandedGrowth_BindClearsMidWindow$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:78` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's growth window (evalStrandedGrowth): a bind clears it; decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestEvalStrandedGrowth_BoundNeverAlarms`
- test: `TestEvalStrandedGrowth_BoundNeverAlarms` · pkg `shingoedge/engine` · run `-run '^TestEvalStrandedGrowth_BoundNeverAlarms$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:64` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's growth window (evalStrandedGrowth): a bound seat never alarms; decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestEvalStrandedGrowth_IdleLineNeverAlarms`
- test: `TestEvalStrandedGrowth_IdleLineNeverAlarms` · pkg `shingoedge/engine` · run `-run '^TestEvalStrandedGrowth_IdleLineNeverAlarms$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:49` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's growth window (evalStrandedGrowth): a flat hold never alarms; decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestEvalStrandedGrowth_StallReArmsOnRenewedGrowth`
- test: `TestEvalStrandedGrowth_StallReArmsOnRenewedGrowth` · pkg `shingoedge/engine` · run `-run '^TestEvalStrandedGrowth_StallReArmsOnRenewedGrowth$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:93` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's growth window (evalStrandedGrowth): a stall re-arms; decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestEvalStrandedGrowth_SustainedGrowthFiresOnce`
- test: `TestEvalStrandedGrowth_SustainedGrowthFiresOnce` · pkg `shingoedge/engine` · run `-run '^TestEvalStrandedGrowth_SustainedGrowthFiresOnce$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:31` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's growth window over a consume seat's hold (evalStrandedGrowth); decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestPinR3_ReleasedEmptyIsNotChargedThenTheNextBinOfThePartTakesTheHold`
- test: `TestPinR3_ReleasedEmptyIsNotChargedThenTheNextBinOfThePartTakesTheHold` · pkg `shingoedge/engine` · run `-run '^TestPinR3_ReleasedEmptyIsNotChargedThenTheNextBinOfThePartTakesTheHold$'` · `shingo-edge/engine/carrier_handoff_pins_test.go:206` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestPinR3_ReleasedEmptyIsNotChargedItsStrokesAreLogged` (`shingo-edge/engine/carrier_handoff_pins_test.go`): every old assertion kept but two, flipped by decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing): past the pile the 2 strokes are logged at the position, not held (`held` 2 -> held 0, logged 2), and the next bin of the part lands at N and takes its own stroke (N - 3 -> N - 1). The released bin is still not charged (R3).
- mutation: the source of this commit before the walk's consume arm became chargeOrLog (the characterisation commit's tree): the renamed test fails there on the flipped assertions, as `TestPinRuling55_SeatHoldsAndTheLedgersLandings` records case by case
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestRuntimeBinding_PLCTicksHoldWhenNoBinThenReplayOntoNextBin`
- test: `TestRuntimeBinding_PLCTicksHoldWhenNoBinThenReplayOntoNextBin` · pkg `shingoedge/engine` · run `-run '^TestRuntimeBinding_PLCTicksHoldWhenNoBinThenReplayOntoNextBin$'` · `shingo-edge/engine/runtime_uop_binding_test.go:225` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestRuntimeBinding_PLCTicksWithNoBinAreLoggedTheNextBinStartsFresh` (`shingo-edge/engine/runtime_uop_binding_test.go`): the gap's 3 ticks are logged in the ledger, not held (pending 3 -> pending 0, logged 3); the cache stays 0 while unbound (kept); the first tick after the delivered bind is the new bin's alone (1000 - 4 -> 1000 - 1). Flipped by decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing).
- mutation: the source of this commit before the walk's consume arm became chargeOrLog (the characterisation commit's tree): the renamed test fails there on the flipped assertions, as `TestPinRuling55_SeatHoldsAndTheLedgersLandings` records case by case
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestStagedUnbound_TicksParkInPendingNoBinEverBound`
- test: `TestStagedUnbound_TicksParkInPendingNoBinEverBound` · pkg `shingoedge/engine` · run `-run '^TestStagedUnbound_TicksParkInPendingNoBinEverBound$'` · `shingo-edge/engine/wiring_staged_unbound_test.go:35` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: renamed `TestStagedUnbound_TicksWithNoBinEverBoundAreLogged` (`shingo-edge/engine/wiring_staged_unbound_test.go`): the unbound slot never binds (kept); its 46 ticks are logged in the ledger, not parked in pending (pending 46 -> 0, logged 46); the cache stays 0 (kept). Flipped by decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing).
- mutation: the source of this commit before the walk's consume arm became chargeOrLog (the characterisation commit's tree): the renamed test fails there on the flipped assertions, as `TestPinRuling55_SeatHoldsAndTheLedgersLandings` records case by case
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestStrandedCarrier_LabelFromCore`
- test: `TestStrandedCarrier_LabelFromCore` · pkg `shingoedge/engine` · run `-run '^TestStrandedCarrier_LabelFromCore$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:366` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks alarm's carrier label (resolveCarrier); decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestStrandedDetail_AsksOnlyOnceTheWaitIsLong`
- test: `TestStrandedDetail_AsksOnlyOnceTheWaitIsLong` · pkg `shingoedge/engine` · run `-run '^TestStrandedDetail_AsksOnlyOnceTheWaitIsLong$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:192` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the parked-ticks chip's two sentences (formatStrandedDetail, uop_accumulating_cta_after); decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestStrandedMonitor_DecisionLadder`
- test: `TestStrandedMonitor_DecisionLadder` · pkg `shingoedge/engine` · run `-run '^TestStrandedMonitor_DecisionLadder$'` · `shingo-edge/engine/node_walkers_decision_test.go:341` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned which consume seats the stranded monitor's consume arm watched; decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestStrandedMonitor_Evaluate_FiresNamedAlarm`
- test: `TestStrandedMonitor_Evaluate_FiresNamedAlarm` · pkg `shingoedge/engine` · run `-run '^TestStrandedMonitor_Evaluate_FiresNamedAlarm$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:120` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the stranded monitor's consume scan naming a growing seat hold (evaluate, EventUOPStranded); decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestBuildView_StrandedResolverPopulatesChip`
- test: `TestBuildView_StrandedResolverPopulatesChip` · pkg `shingoedge/service` · run `-run '^TestBuildView_StrandedResolverPopulatesChip$'` · `shingo-edge/service/station_stranded_test.go:15` @ `818e9d89` · tags `none`
- code: STALE
- assertion map: it pinned the station view's parked-ticks chip (StationNodeView.StrandedAlarm, SetStrandedResolver); decision 55 (a stroke charges the cart of its part standing at the position, or is logged in the ledger; a consume seat holds nothing) deleted the consume seat's hold, so there is nothing for the alarm to watch: a stroke with no cart of its part is a "no cart" row in the ledger, shown on the strip (`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`, `shingo-edge/engine/stroke_charged_or_logged_test.go`), and the monitor's produce sweep keeps its pins (`TestProduceHoldSweep_*`).
- mutation: none run for this row (the code it pinned is deleted)
- coverage Δ: not measured for this row (its statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestFlip_RecordsTheCarrierItLeaves`
- test: `TestFlip_RecordsTheCarrierItLeaves` · pkg `shingoedge/engine` · run `-run '^TestFlip_RecordsTheCarrierItLeaves$'` · `shingo-edge/engine/lineside_flip_stamp_test.go:143` @ `b3afc355` · tags `none`
- code: STALE
- assertion map: renamed `TestFlip_ChangesNoSeat` (`shingo-edge/engine/lineside_flip_seats_test.go`), the same five doors and seats: every seat now reads after the flip what it read before. Flipped by decision 57 (a cart's part is recorded at its bind, known or assumed; supersedes 38 rule 1 and 40): the unknown consume seats of the departing style are no longer stamped with its part (source flip), and the seat that landed unnamed since the changeover started keeps its bind's assumed record rather than an exemption from the stamp. The known, empty, produce, loader and incoming-only seats are unchanged, as before.
- mutation: the renamed test at `b3afc355`: `lineside_flip_seats_test.go:218: FS-UNSAID after completeCutover gated reads {part:PART-L known:true source:flip}, want {part: known:false source:} as before the flip`, at every flipping door
- coverage Δ: not measured for this row (the stamp's statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestLanding_AnUnnamedCartTakesItsOrdersPart`
- test: `TestLanding_AnUnnamedCartTakesItsOrdersPart` · pkg `shingoedge/engine` · run `-run '^TestLanding_AnUnnamedCartTakesItsOrdersPart$'` · `shingo-edge/engine/handler_bin_landed_test.go:18` @ `b3afc355` · tags `none`
- code: STALE
- assertion map: renamed `TestLanding_RecordsWhatTheDoorwayKnows` (same file): kept, the order's part from the delivery and Core's part from the landing where it differs from the order's. Flipped by decision 57: a landing whose Core part is the order's is recorded from the delivery (was landing); a landing neither names (no order, an empty brought, delivered elsewhere) records the claim's part assumed, not known (was unknown from the landing).
- mutation: the renamed test at `b3afc355`: `handler_bin_landed_test.go:64: the seat reads "" known false from "landing", want "PART-OLD" known false from "assumed"` (three rows) and `... "PART-X" known true from "landing", want "PART-X" known true from "delivery"`
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestPinChangeover_ACartThatCannotSayLogsTheIncomingStrokes`
- test: `TestPinChangeover_ACartThatCannotSayLogsTheIncomingStrokes` · pkg `shingoedge/engine` · run `-run '^TestPinChangeover_ACartThatCannotSayLogsTheIncomingStrokes$'` · `shingo-edge/engine/tick_other_part_test.go:203` @ `b3afc355` · tags `none`
- code: STALE
- assertion map: renamed `TestPinChangeover_ACartAssumedAtItsBindKeepsItsPart` (same file), the cart now recorded as its bind records it (RUN's part, assumed): kept, bound before the start an ALT stroke is logged and a MIRROR-R cart takes its own strokes, and RUN's stroke draws the cart. Flipped by decision 57 (supersedes 52's walk-time reading and 40): bound since the start, and with no changeover open, an ALT stroke is logged (was charged, stamped MIRROR-R).
- mutation: the renamed test at `b3afc355`: `tick_other_part_test.go:248: after an ALT stroke: cart 29, hold 0, logged 0; want cart 30, hold 0, logged 1` (both flipped rows)
- coverage Δ: not measured for this row (decision 52's statements are gone)
- citations rewritten: none
- verified at: the commit that adds this row
### STALE — `TestCarrierBound_ByAdjustmentIsUnknown`
- test: `TestCarrierBound_ByAdjustmentIsUnknown` · pkg `shingoedge/engine` · run `-run '^TestCarrierBound_ByAdjustmentIsUnknown$'` · `shingo-edge/engine/carrier_left_test.go:123` @ `b3afc355` · tags `none`
- code: STALE
- assertion map: renamed `TestCarrierBound_ByAdjustmentIsTheClaimsPartAssumed` (same file): every old assertion kept but the identity, flipped by decision 57: a bind whose envelope names no part records the claim's part assumed, not known (code "" -> PART-CL, known false kept, source assumed). The previous occupant's known identity still never survives.
- mutation: the renamed test at `b3afc355`: `carrier_left_test.go:140: bind recorded code="" known=false from "landing", want the claim's PART-CL assumed` and `:164: correction bind recorded code="" known=false from "delivery"`
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestEngineDbMethodsFrozen`
- test: `TestEngineDbMethodsFrozen` · pkg `shingocore/engine` · run `-run '^TestEngineDbMethodsFrozen$'` · `shingo-core/engine/engine_db_methods_freeze_test.go:30` @ `b9210bce` · tags `none`
- code: DEAD (the ratchet reached its floor; its own header says "When the count hits zero, this test and engine_db_methods.go both get deleted", and the count was 0)
- assertion map: the one assertion, the count of `func (e *Engine)` declarations in `engine_db_methods.go` equals `frozenPassthroughCount` (0), goes with the file it counted, which held only its header comment. Nothing survives it and nothing needs to: the file it read is gone, and the boundary it stood for (a www handler reaches the store through a service, not an Engine passthrough) is the `ServiceAccess` / `EngineOrchestration` split, whose widths `TestServiceAccessWidth` and `TestEngineOrchestrationWidth` pin.
- mutation: the read-by-nothing proof, then one it catches, both at base with the two files restored. (1) a passthrough added outside the file, `func (e *Engine) MutationPassthrough() *store.DB { return e.db }` appended to `engine/engine_accessors.go`: `go test -count=1 -run '^TestEngineDbMethodsFrozen$' ./engine/` → `ok  shingocore/engine 1.811s` (not in its scope; `engine_accessors.go` already declares `func (e *Engine) DB() *store.DB`). (2) the same method appended to `engine/engine_db_methods.go`: same command → `engine_db_methods_freeze_test.go:40: passthrough count grew: 1 > 0 (add to a service interface instead)`, `FAIL shingocore/engine`.
- coverage Δ: 0 (the test reads a source file; it covers no statement of the package)
- citations rewritten: `scripts/check-test-error-discard-ratchet.sh` (its three rules no longer cite the deleted test as the convention's home); `engine/recovery.go` (drops "see engine_db_methods.go"); `shingo-core/docs/engine_db_methods_residual.md` deleted with it
- verified at: the commit that adds this row

### FOLD — `TestWireProtocolDocSubjectsMatchCode`
- test: `TestWireProtocolDocSubjectsMatchCode` · pkg `shingo/protocol` · run `-run '^TestWireProtocolDocSubjectsMatchCode$'` · `protocol/docs_drift_test.go:31` @ `b9210bce` · tags `none`
- code: FOLD (the doc's Known Subjects table is now emitted from `protocol.AllSubjects()` by `shared/scripts/docgen`, so the table and the code cannot disagree, and `TestGeneratedBlocksAreCurrent` fails a stale block)
- assertion map: (1) every `AllSubjects()` value is a row and every row is a subject → the generated block is `AllSubjects()`, one row each, and the generator refuses a value no Subject constant holds; (2) `order.skipped` is never a subject row → a row can only come from `AllSubjects()`, which holds no message type
- mutation: at the tip, `"mutation.subject"` added to `CoreInboundSubjects()`: `go test -count=1 -run '^TestGeneratedBlocksAreCurrent$' ./scripts/docgen/` (shared) → `docs/wire-protocol.md:369: protocol/types.go AllSubjects: no Subject constant holds "mutation.subject"`, `FAIL`; restored
- coverage Δ: 0 (a doc-reading test; it covered no protocol statement beyond `AllSubjects`, which `TestGeneratedBlocksAreCurrent` calls)
- citations rewritten: `protocol/docs_drift_test.go` header; `docs/ui-style-guide/24-drift-detection.md` (generated inventory)
- verified at: the commit that adds this row

### FOLD — `TestWireProtocolDocNoExpiryRowsMatchCode`
- test: `TestWireProtocolDocNoExpiryRowsMatchCode` · pkg `shingo/protocol` · run `-run '^TestWireProtocolDocNoExpiryRowsMatchCode$'` · `protocol/docs_drift_test.go:74` @ `b9210bce` · tags `none`
- code: FOLD (the Subject-Specific TTL table is now emitted from `protocol.DataTTLFor` by `shared/scripts/docgen`; `TestGeneratedBlocksAreCurrent` fails a stale block)
- assertion map: the `**none**` rows equal the subjects whose `DataTTLFor` is `NoExpiry`, both ways → the generated TTL block renders every subject's `DataTTLFor`, `NoExpiry` included, so a change to the set changes the block
- mutation: at the tip, `SubjectEdgeAnswer` given `30 * time.Second` in `protocol/expiry.go`: `go test -count=1 -run '^TestGeneratedBlocksAreCurrent$' ./scripts/docgen/` (shared) → `docs/wire-protocol.md:425: the block generated from "protocol/expiry.go DataTTLFor" is stale; run make docs-gen`, `FAIL`; restored
- coverage Δ: 0 (a doc-reading test)
- citations rewritten: `protocol/docs_drift_test.go` header; `docs/ui-style-guide/24-drift-detection.md` (generated inventory)
- verified at: the commit that adds this row

### FOLD — `TestWireProtocolDocNoExpiryProseCountsTheTable`
- test: `TestWireProtocolDocNoExpiryProseCountsTheTable` · pkg `shingo/protocol` · run `-run '^TestWireProtocolDocNoExpiryProseCountsTheTable$'` · `protocol/docs_drift_test.go:109` @ `b9210bce` · tags `none`
- code: FOLD (into `TestWireProtocolDocNoExpiryProseCountsTheSet`, which counts the prose against `protocol/expiry.go`'s NoExpiry set instead of against the table, now that the table is generated)
- assertion map: the "N subjects carry NO expiry at all" sentence names the count → the same sentence, the same count word, counted from `DataTTLFor(s) == NoExpiry` over `AllSubjects()`
- mutation: at the tip, `SubjectEdgeAnswer` given `30 * time.Second` in `protocol/expiry.go`: `go test -count=1 -run '^TestWireProtocolDocNoExpiryProseCountsTheSet$' .` (protocol) → `prose says "**Nine subjects carry NO expiry at all** …" but 8 subjects are NoExpiry in protocol/expiry.go`, `FAIL`; restored
- coverage Δ: 0 (a doc-reading test)
- citations rewritten: none outside `protocol/docs_drift_test.go`
- verified at: the commit that adds this row

### DEAD — `TestStationCard_ShowsLeadBesideRatio`
- test: `TestStationCard_ShowsLeadBesideRatio` · pkg `shingoedge/www` · run `-run '^TestStationCard_ShowsLeadBesideRatio$'` · `shingo-edge/www/station_card_test.go:34` @ `f0291082` · tags `none`
- code: DEAD (it ran the checks of `station-card.test.js` whose names hold "the lead", and the file at base has none, so the runner ran zero checks and passed; its header describes a "0 ahead" line `station-card.js` at base does not draw)
- assertion map: none to move. The runner now fails a filter that matches no check (`station-card.test.js`, `ran === 0`), so a wrapper cannot pass on nothing again. What the card measures is asserted by `TestStationCard_PreTicksOnlyCountableUnboundPositionsWhenItIsTheOnlyStation` (the whole file: "the status: one line, singular and plural, amber only when stopped") and `TestStationCard_ListsEachCounterWithItsStatus`.
- mutation: the read-by-nothing proof at base, then one the survivors catch at the tip. (1) base `station-card.js`'s `measures` returns `{ ratio: 'BROKEN', stopped: 'BROKEN' }`: `node station-card.test.js "the lead"` → `station card: all passed`, exit 0 (the whole file: `FAIL the measures: …`, `FAIL the counting block: a station tag discovered …`). (2) at the tip, `status` says `'last click ' + n + ' strokes ago'` (the old plural): `node station-card.test.js` → `FAIL the status: one line, singular and plural, amber only when stopped`, `FAIL the station list: one row per counter, …`
- coverage Δ: 0 (a node-run JS test; it covers no Go statement)
- citations rewritten: none (`git grep -n TestStationCard_ShowsLeadBesideRatio` over the five modules: this file only)
- verified at: the commit that adds this row

### STALE — `TestCountingBlock_EachLineLabelledInThreeGroups`
- test: `TestCountingBlock_EachLineLabelledInThreeGroups` · pkg `shingoedge/www` · run `-run '^TestCountingBlock_EachLineLabelledInThreeGroups$'` · `shingo-edge/www/station_card_test.go:42` @ `f0291082` · tags `none`
- code: STALE (the Counting block's lines each carried a provenance chip, discovered, confirmed or measured, and the test asserted the chips; the block is now the Production counter section's MES slots and station counters rows, in words, with no chip, per `docs/ui-style-guide/33-settings-pages.md`)
- assertion map: the slots group then the stations group, in order → `TestCountingRows_TheTitleAndTheMESSlots` ("the counting rows: MES slots counted first, …": the slots row, then `rowOf(html, 'stations')`); each slot's line (`CATID`, `count`, `rising` / `not rising`, `not read at the last pass`) → the same check's slots row text, the counted slot first, unused slots folded (`Prod_Counter_04–05 unused`), unread slots folded; a leading slot with no record ("strokes since T are not in the record") → "the counting rows: unread slots fold, a slot leading with no record says so"; a station card's tag read or not, its positions, its clicks per part and its stop → `TestStationCard_ListsEachCounterWithItsStatus` (the row's tags, `counts …`, the one-line status, amber only when stopped). Dropped: the chip on every line (its label against its text, `a line shows the label it carries`), by design; the tip asserts no chip (`html.indexOf('pd-tag') < 0`).
- mutation: a slot's line loses its count. At base, `slotsGroup` without `' · count '`: `node station-card.test.js "the counting block"` → `FAIL the counting block: two groups, the MES slots discovered and the slot counted on confirmed`, `FAIL the counting block: a slot the PLC counts on, …`. At the tip, `slotsField`'s `reading` without `' · count '`: `node station-card.test.js "the counting rows"` → `FAIL the counting rows: MES slots counted first, in-use slots their own lines, unused ones folded`, `FAIL the counting rows: unread slots fold, a slot leading with no record says so`
- coverage Δ: 0 (a node-run JS test; it covers no Go statement)
- citations rewritten: none (`git grep -n TestCountingBlock_EachLineLabelledInThreeGroups` over the five modules: this file only)
- verified at: the commit that adds this row

### STALE — `TestMarkedEvacNodes_IsNotPressShaped`
- test: `TestMarkedEvacNodes_IsNotPressShaped` · pkg `shingoedge/domain` · run `-run '^TestMarkedEvacNodes_IsNotPressShaped$'` · `shingo-edge/domain/changeover_evac_nodes_test.go:59` @ `8e076d27` · tags `none`
- code: STALE (marks are on every line mode now; the premise that a non-press claim could mark its paired name changed: a sequential claim's paired name is its partner's line, which the partner marks)
- assertion map: a claim marking one of the several nodes it names gets that node back → `TestMarkedEvacNodes_EveryLineModeMarksItsOwnPositions` (each line mode marks its own positions; a sequential claim's mark of its partner's line is dropped, and refused at save by `TestValidateNodeClaim_EveryLineModeMarksItsPositions`)
- mutation: none run for this row
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none (`git grep -n TestMarkedEvacNodes_IsNotPressShaped` over the five modules: this ledger only)
- verified at: the commit that adds this row

### STALE — `TestApplyProducePlan_PrimeAutoConfirmIsMerged`
- test: `TestApplyProducePlan_PrimeAutoConfirmIsMerged` · pkg `shingoedge/engine` · run `-run '^TestApplyProducePlan_PrimeAutoConfirmIsMerged$'` · `shingo-edge/engine/produce_prime_test.go:492` @ `8e076d27` · tags `none`
- code: STALE (a prime is confirmed by its placement now, whatever the claim and the plant say: "feat(edge): one maker for a carrier to a position other than the line")
- assertion map: the matrix of claim × plant auto-confirm (false/false false, the rest true) → `TestApplyProducePlan_APrimeIsConfirmedByItsPlacement`, the same four rows, each now true
- mutation: the old test against the new maker, before it was rewritten: `go test -count=1 -run '^TestApplyProducePlan_PrimeAutoConfirmIsMerged$' ./engine/` → `produce_prime_test.go:525: claim=false cfg=false: prime AutoConfirm = true, want false (claim || config)`
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: `shingo-edge/engine/produce_prime_test.go` (the comment that pointed at it now points at its successor)
- verified at: the commit that adds this row

### DEAD — `TestBuildEvacuateChangeoverSteps_SingleRobot`
- test: `TestBuildEvacuateChangeoverSteps_SingleRobot` · pkg `shingoedge/engine` · run `-run '^TestBuildEvacuateChangeoverSteps_SingleRobot$'` · `shingo-edge/engine/step_builders_test.go:88` @ `8e076d27` · tags `none`
- code: DEAD (the evacuate builder and the `evacuate_on_changeover` switch it served are deleted; marks are the one tool change)
- assertion map: the mode's evacuate shape (where the Tooling done wait sat, which leg fetched) → the one tool change every mode now takes, `TestToolChange_TheTable` (mode × layout × flip × part × carrier × marks: no set-down on a marked position before its leg's `tooling_done` wait, no leg moving a carrier between two positions of a marked cell, every position of a part-marked cell planned, no order ending on a wait, the wait written by the decorator alone) and the swap golden's `toolChange` rows. The per-mode evacuate shape itself is retired with the switch
- mutation: none to run: the function the test called, `BuildEvacuateChangeoverSteps`, is deleted in "refactor(edge): one tool change; the evacuate builders and the old switch are gone", so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestBuildEvacuateChangeoverSteps_TwoRobot`
- test: `TestBuildEvacuateChangeoverSteps_TwoRobot` · pkg `shingoedge/engine` · run `-run '^TestBuildEvacuateChangeoverSteps_TwoRobot$'` · `shingo-edge/engine/step_builders_test.go:206` @ `8e076d27` · tags `none`
- code: DEAD (the evacuate builder and the `evacuate_on_changeover` switch it served are deleted; marks are the one tool change)
- assertion map: the mode's evacuate shape (where the Tooling done wait sat, which leg fetched) → the one tool change every mode now takes, `TestToolChange_TheTable` (mode × layout × flip × part × carrier × marks: no set-down on a marked position before its leg's `tooling_done` wait, no leg moving a carrier between two positions of a marked cell, every position of a part-marked cell planned, no order ending on a wait, the wait written by the decorator alone) and the swap golden's `toolChange` rows. The per-mode evacuate shape itself is retired with the switch
- mutation: none to run: the function the test called, `BuildEvacuateChangeoverSteps`, is deleted in "refactor(edge): one tool change; the evacuate builders and the old switch are gone", so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestBuildEvacuateChangeoverSteps_PressIndex_2Pos`
- test: `TestBuildEvacuateChangeoverSteps_PressIndex_2Pos` · pkg `shingoedge/engine` · run `-run '^TestBuildEvacuateChangeoverSteps_PressIndex_2Pos$'` · `shingo-edge/engine/step_builders_test.go:356` @ `8e076d27` · tags `none`
- code: DEAD (the evacuate builder and the `evacuate_on_changeover` switch it served are deleted; marks are the one tool change)
- assertion map: the mode's evacuate shape (where the Tooling done wait sat, which leg fetched) → the one tool change every mode now takes, `TestToolChange_TheTable` (mode × layout × flip × part × carrier × marks: no set-down on a marked position before its leg's `tooling_done` wait, no leg moving a carrier between two positions of a marked cell, every position of a part-marked cell planned, no order ending on a wait, the wait written by the decorator alone) and the swap golden's `toolChange` rows. The per-mode evacuate shape itself is retired with the switch
- mutation: none to run: the function the test called, `BuildEvacuateChangeoverSteps`, is deleted in "refactor(edge): one tool change; the evacuate builders and the old switch are gone", so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestBuildEvacuateChangeoverSteps_Sequential`
- test: `TestBuildEvacuateChangeoverSteps_Sequential` · pkg `shingoedge/engine` · run `-run '^TestBuildEvacuateChangeoverSteps_Sequential$'` · `shingo-edge/engine/step_builders_test.go:599` @ `8e076d27` · tags `none`
- code: DEAD (the evacuate builder and the `evacuate_on_changeover` switch it served are deleted; marks are the one tool change)
- assertion map: the mode's evacuate shape (where the Tooling done wait sat, which leg fetched) → the one tool change every mode now takes, `TestToolChange_TheTable` (mode × layout × flip × part × carrier × marks: no set-down on a marked position before its leg's `tooling_done` wait, no leg moving a carrier between two positions of a marked cell, every position of a part-marked cell planned, no order ending on a wait, the wait written by the decorator alone) and the swap golden's `toolChange` rows. The per-mode evacuate shape itself is retired with the switch
- mutation: none to run: the function the test called, `BuildEvacuateChangeoverSteps`, is deleted in "refactor(edge): one tool change; the evacuate builders and the old switch are gone", so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestBuildEvacuateChangeoverSteps_SequentialUnpaired_EmptyDispatch`
- test: `TestBuildEvacuateChangeoverSteps_SequentialUnpaired_EmptyDispatch` · pkg `shingoedge/engine` · run `-run '^TestBuildEvacuateChangeoverSteps_SequentialUnpaired_EmptyDispatch$'` · `shingo-edge/engine/step_builders_test.go:663` @ `8e076d27` · tags `none`
- code: DEAD (the evacuate builder and the `evacuate_on_changeover` switch it served are deleted; marks are the one tool change)
- assertion map: the mode's evacuate shape (where the Tooling done wait sat, which leg fetched) → the one tool change every mode now takes, `TestToolChange_TheTable` (mode × layout × flip × part × carrier × marks: no set-down on a marked position before its leg's `tooling_done` wait, no leg moving a carrier between two positions of a marked cell, every position of a part-marked cell planned, no order ending on a wait, the wait written by the decorator alone) and the swap golden's `toolChange` rows. The per-mode evacuate shape itself is retired with the switch
- mutation: none to run: the function the test called, `BuildEvacuateChangeoverSteps`, is deleted in "refactor(edge): one tool change; the evacuate builders and the old switch are gone", so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestBuildSequentialPerPositionEvacuate_StillCarriesAcrossABareWait`
- test: `TestBuildSequentialPerPositionEvacuate_StillCarriesAcrossABareWait` · pkg `shingoedge/engine` · run `-run '^TestBuildSequentialPerPositionEvacuate_StillCarriesAcrossABareWait$'` · `shingo-edge/engine/changeover_position_builder_test.go:160` @ `8e076d27` · tags `none`
- code: DEAD (`buildSequentialPerPositionEvacuate` is deleted with the switch; a sequential position's tool change is the one leg, `toolingPositionAction`)
- assertion map: the sequential position's leg carrying its carrier across a bare wait → the tool change's leg on a sequential cell in `TestToolChange_TheTable`, and `TestSequentialChangeoverEvacuate_OnePositionGetsOneCarrier` (the leg brings its own carrier back and gets no backfill)
- mutation: none to run: the builder is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestDiffStyleClaims_EvacuateFlagIgnoredOnPayloadChange`
- test: `TestDiffStyleClaims_EvacuateFlagIgnoredOnPayloadChange` · pkg `shingoedge/engine` · run `-run '^TestDiffStyleClaims_EvacuateFlagIgnoredOnPayloadChange$'` · `shingo-edge/engine/changeover_diff_test.go:344` @ `8e076d27` · tags `none`
- code: DEAD (the `evacuate_on_changeover` field is deleted, and Edge v47 drops its column)
- assertion map: a part change with the old switch on stays a Swap → nothing: the switch is gone; a part change at a marked position is `TestDiffStyleClaims_MarkedPositionsEvacuateAcrossAPayloadChange`
- mutation: none to run: the field is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestPlanNodeAction_Drop_WithEvacuateMarker`
- test: `TestPlanNodeAction_Drop_WithEvacuateMarker` · pkg `shingoedge/engine` · run `-run '^TestPlanNodeAction_Drop_WithEvacuateMarker$'` · `shingo-edge/engine/changeover_planner_test.go:116` @ `8e076d27` · tags `none`
- code: DEAD (the Drop read the old switch for its cutover wait; it reads the marks now)
- assertion map: a Drop whose cutover waits for the bin to leave → `TestPlanNodeAction_Drop_AtAMarkedNode` (the same wait, keyed on the node's mark)
- mutation: none to run: the field the test set is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestPlanNodeAction_Evacuate_Sequential`
- test: `TestPlanNodeAction_Evacuate_Sequential` · pkg `shingoedge/engine` · run `-run '^TestPlanNodeAction_Evacuate_Sequential$'` · `shingo-edge/engine/changeover_planner_test.go:394` @ `8e076d27` · tags `none`
- code: DEAD (the sequential evacuate builder and its `evacuate_sequential` tag are deleted; the planner plans a sequential position's ordinary swap and the decorator gives a marked one the tool change's leg)
- assertion map: one order for the position, its log tag → the tool change's leg on a sequential cell in `TestToolChange_TheTable`; the applier's log of every shape it creates, `TestLogChangeoverAction_EveryPlannedShapeSaysWhatItCreated`
- mutation: none to run: the builder it planned through is deleted
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestTopsAndBottomsPull_AReplayThatNoLongerResolvesFails`
- test: `TestTopsAndBottomsPull_AReplayThatNoLongerResolvesFails` · pkg `shingocore/engine` · run `-run '^TestTopsAndBottomsPull_AReplayThatNoLongerResolvesFails$'` · `shingo-core/engine/tops_and_bottoms_pull_docker_test.go:136` @ `8e076d27` · tags `docker`
- code: STALE (the find no longer looks a pull's press up from its outside: every Edge names the press, and intake is the one check, "refactor(core): the find looks no press up for a pull of tops & bottoms")
- assertion map: a waiting pull whose press stops carrying the part is failed at the replay with intake's sentence → `TestTopsAndBottomsPull_AReplayAsksForNoPress`: the same plant and the same edit, and the replay now takes the tops & bottoms that lands (the pull names its press; the Edge's START cancels SEND BACK's orders at a style change). Intake's refusal of a pull to no fed press's outside stays pinned by `TestTopsAndBottomsPull_IntakeRefuses`.
- mutation: the old test against the new find, before it was rewritten: `go test -count=1 -tags docker -run '^TestTopsAndBottomsPull_AReplayThatNoLongerResolvesFails$' ./engine/` → `tops_and_bottoms_pull_docker_test.go:150: the replay left the pull dispatched with "", want failed with "TBN-OUT is not the outside position of a press fed with TBN-PART"`
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionAsASwap`
- test: `TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionAsASwap` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionAsASwap$'` · `shingo-edge/engine/changeover_diff_test.go:866` @ `0ef21ca1` · tags `none`
- code: STALE (a position only the incoming style uses is planned from its seat: an Add unless a bin is bound there, "fix(edge): one pass plans every press position, and a new one is a delivery")
- assertion map: BACK, named only by the 3-position incoming claim, gets one diff → `TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionFromItsSeat` (still one diff, still nothing at MIDDLE); BACK is the Swap with the incoming claim as its from-claim → the same test with a bin bound on BACK (`SeatBin`); with no seat read BACK is now the Add of the incoming claim, by design.
- mutation: the old assertions against the new pass, before the test was rewritten: `go test -count=1 -run '^TestZZOldBody$' ./engine/` → `BACK situation = "add", want SituationSwap`, `BACK FromClaim = <nil>, want the incoming claim's (the from-style didn't have this position)`
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestValidateNodeClaim_EvacDestinationIsFreeForm`
- test: `TestValidateNodeClaim_EvacDestinationIsFreeForm` · pkg `shingoedge/domain` · run `-run '^TestValidateNodeClaim_EvacDestinationIsFreeForm$'` · `shingo-edge/domain/claim_validation_test.go:220` @ `0ef21ca1` · tags `none`
- code: DEAD (the tool change's own clearance destination, `changeover_evac_destination`, is deleted and Edge v47 drops its column; a marked position clears to the outgoing claim's ordinary destination)
- assertion map: a free-form clearance destination (node or group, blank) is never refused → nothing: the field is gone
- mutation: none to run: the field the test set is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_IgnoresTheToolingDestination`
- test: `TestResidentEvacDest_IgnoresTheToolingDestination` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_IgnoresTheToolingDestination$'` · `shingo-edge/engine/swap_evac_dest_fourth_door_test.go:96` @ `0ef21ca1` · tags `none`
- code: DEAD (the tool change's own clearance destination, `changeover_evac_destination`, is deleted and Edge v47 drops its column; a marked position clears to the outgoing claim's ordinary destination)
- assertion map: the resident carrier's aim ignores the clearance override → nothing: there is no override to ignore
- mutation: none to run: the field the test set is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestToolingChangeover_BlankDestinationMeansNormalRouting`
- test: `TestToolingChangeover_BlankDestinationMeansNormalRouting` · pkg `shingoedge/engine` · run `-run '^TestToolingChangeover_BlankDestinationMeansNormalRouting$'` · `shingo-edge/engine/changeover_position_builder_test.go:99` @ `0ef21ca1` · tags `none`
- code: DEAD (the tool change's own clearance destination, `changeover_evac_destination`, is deleted and Edge v47 drops its column; a marked position clears to the outgoing claim's ordinary destination)
- assertion map: with no override, nothing is redirected and the expanded leg is built against OutboundDestination → `TestToolingPositionAction_Shape` (the leg drops at the outgoing claim's outbound, MARKET) and `TestToolingBeatsRelabel`'s check that a marked position clears where an unmarked one does
- mutation: none to run: the decorator's override map and the press's evacDest field are deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestToolingClearanceOverrideRedirectsOnlyMarkedPositions`
- test: `TestToolingClearanceOverrideRedirectsOnlyMarkedPositions` · pkg `shingoedge/engine` · run `-run '^TestToolingClearanceOverrideRedirectsOnlyMarkedPositions$'` · `shingo-edge/engine/changeover_tooling_test.go:235` @ `0ef21ca1` · tags `none`
- code: DEAD (the tool change's own clearance destination, `changeover_evac_destination`, is deleted and Edge v47 drops its column; a marked position clears to the outgoing claim's ordinary destination)
- assertion map: a marked position goes to the override and an unmarked one does not → nothing: the override is gone; a marked position's clearance is the ordinary one (`TestToolingPositionAction_Shape`)
- mutation: none to run: the field the test set is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestToolingWithoutOverridePlansNoOutboundEdit`
- test: `TestToolingWithoutOverridePlansNoOutboundEdit` · pkg `shingoedge/engine` · run `-run '^TestToolingWithoutOverridePlansNoOutboundEdit$'` · `shingo-edge/engine/changeover_tooling_test.go:266` @ `0ef21ca1` · tags `none`
- code: DEAD (the tool change's own clearance destination, `changeover_evac_destination`, is deleted and Edge v47 drops its column; a marked position clears to the outgoing claim's ordinary destination)
- assertion map: with no override no outbound edit is queued; the staging hold is planned → nothing for the first (there is no edit to queue); the hold, `TestToolingAcrossDisjointNodes` and `TestToolChange_TheTable`
- mutation: none to run: the decorator's override map is deleted, so the test no longer compiles

### DEAD — `TestWithResidentEvacDest`
- test: `TestWithResidentEvacDest` · pkg `shingoedge/engine` · run `-run '^TestWithResidentEvacDest$'` · `shingo-edge/engine/swap_evac_dest_test.go:16` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: the copy that overrode one field of a claim → nothing: no claim is copied with another destination
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_ForeignResident_RoutesToResidentHome`
- test: `TestResidentEvacDest_ForeignResident_RoutesToResidentHome` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_ForeignResident_RoutesToResidentHome$'` · `shingo-edge/engine/swap_evac_dest_test.go:119` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: a foreign carrier on the cell goes to its own home → `TestByContents_ACarrierOfAnotherPartGoesToItsOwnHome` (shingo-core dispatch: a swap leg at its release and the Material page's move send a full of another part to its own outbound; a drop no claim names stands); the swap's evac leg is aimed at the requested claim's outbound → `TestRequest_AForeignCarrierIsAimedAtTheRequestedClaimsOutbound`
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_SameStyleResident_NoOverride`
- test: `TestResidentEvacDest_SameStyleResident_NoOverride` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_SameStyleResident_NoOverride$'` · `shingo-edge/engine/swap_evac_dest_test.go:167` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: the requested style's carrier keeps the claim's outbound → `TestReleaseNodeWithClaim_SameStyleResidentIsUnchanged`; Core leaves a carrier of the drop's own part alone, `TestByContents_ACarrierOfAnotherPartGoesToItsOwnHome` (shingo-core dispatch: a swap leg at its release and the Material page's move send a full of another part to its own outbound; a drop no claim names stands)
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_UnknownsFailOpen`
- test: `TestResidentEvacDest_UnknownsFailOpen` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_UnknownsFailOpen$'` · `shingo-edge/engine/swap_evac_dest_test.go:194` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: an unread carrier keeps the claim's outbound → every leg keeps it now; Core asks only of a carrier whose part it holds (otherPartHome)
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestReleaseNodeWithClaim_RoutesTheResidentCarrierHome`
- test: `TestReleaseNodeWithClaim_RoutesTheResidentCarrierHome` · pkg `shingoedge/engine` · run `-run '^TestReleaseNodeWithClaim_RoutesTheResidentCarrierHome$'` · `shingo-edge/engine/swap_evac_dest_fourth_door_test.go:20` @ `0ef21ca1` · tags `none`
- code: STALE (the Material page's release is aimed at the claim's outbound and carries the carrier's own part; Core sends it home)
- assertion map: the release of a foreign carrier goes to its own home → `TestReleaseNodeWithClaim_AimsAtTheClaimsOutbound` (the move is to the claim's outbound, carrying the carrier's part) and `TestByContents_ACarrierOfAnotherPartGoesToItsOwnHome` (shingo-core dispatch: a swap leg at its release and the Material page's move send a full of another part to its own outbound; a drop no claim names stands)
- mutation: the old assertion against the new code, by reading: the same fixture now answers the claim's outbound (the new test), not the resident's home; not run, the old body no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_PrefersTheCarriersOwnPayload`
- test: `TestResidentEvacDest_PrefersTheCarriersOwnPayload` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_PrefersTheCarriersOwnPayload$'` · `shingo-edge/engine/lineside_payload_test.go:22` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: the carrier's own part, from Core, decides its home → `TestByContents_ACarrierOfAnotherPartGoesToItsOwnHome` (shingo-core dispatch: a swap leg at its release and the Material page's move send a full of another part to its own outbound; a drop no claim names stands), which reads the bin itself
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_MatchingPayloadIsNoOverride`
- test: `TestResidentEvacDest_MatchingPayloadIsNoOverride` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_MatchingPayloadIsNoOverride$'` · `shingo-edge/engine/lineside_payload_test.go:55` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: a carrier of the requested part keeps the claim's outbound → `TestReleaseNodeWithClaim_SameStyleResidentIsUnchanged`
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_NoRecordedPayloadFallsThrough`
- test: `TestResidentEvacDest_NoRecordedPayloadFallsThrough` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_NoRecordedPayloadFallsThrough$'` · `shingo-edge/engine/lineside_payload_test.go:76` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: nothing recorded keeps the claim's outbound → every leg keeps it now
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestResidentEvacDest_AmbiguousPayloadDeclines`
- test: `TestResidentEvacDest_AmbiguousPayloadDeclines` · pkg `shingoedge/engine` · run `-run '^TestResidentEvacDest_AmbiguousPayloadDeclines$'` · `shingo-edge/engine/lineside_payload_test.go:94` @ `0ef21ca1` · tags `none`
- code: DEAD (the Edge's resident aim is deleted, "refactor(edge): the Edge aims every leg at its claim's outbound"; Core sends a carrier aimed at another part's outbound to its own claim's, at the lift)
- assertion map: two claims for the part at the node: no override → Core's otherPartHome keeps the drop and warns when the claims for the part disagree
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestChangeoverPlan_AimsTheOldCarrierAtItsOwnHome`
- test: `TestChangeoverPlan_AimsTheOldCarrierAtItsOwnHome` · pkg `shingoedge/engine` · run `-run '^TestChangeoverPlan_AimsTheOldCarrierAtItsOwnHome$'` · `shingo-edge/engine/changeover_already_done_test.go:115` @ `0ef21ca1` · tags `none`
- code: STALE (a changeover's Swap and Drop are aimed at the outgoing claim's outbound; Core sends a carrier of a third part to its own claim's)
- assertion map: the old carrier of a third style goes to its own home → `TestChangeoverPlan_AimsTheOldCarrierAtTheOutgoingClaimsOutbound` (aimed at the outgoing claim's outbound) and `TestByContents_ACarrierOfAnotherPartGoesToItsOwnHome` (shingo-core dispatch: a swap leg at its release and the Material page's move send a full of another part to its own outbound; a drop no claim names stands)
- mutation: the old assertion against the new code, by reading: the same fixture now answers the claim's outbound (the new test), not the resident's home; not run, the old body no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestClaimForLinesidePayload_IgnoresAClaimOfADeletedStyle`
- test: `TestClaimForLinesidePayload_IgnoresAClaimOfADeletedStyle` · pkg `shingoedge/store` · run `-run '^TestClaimForLinesidePayload_IgnoresAClaimOfADeletedStyle$'` · `shingo-edge/store/deleted_process_claims_test.go:57` @ `0ef21ca1` · tags `none`
- code: DEAD (ClaimForLinesidePayload is deleted with the resident aim, its one reader)
- assertion map: a deleted style's claim answers no lookup → Core's mirror is published from live claims of live styles (messaging/plant_claims_publisher.go reportFor); a deleted process's claims are retired, `TestDeleteProcess_RetiresItsClaims`
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestTestOrdersNodePicker_OffersOnlyValidNodes`
- test: `TestTestOrdersNodePicker_OffersOnlyValidNodes` · pkg `shingocore/www` · run `-run '^TestTestOrdersNodePicker_OffersOnlyValidNodes$'` · `shingo-core/www/handlers_test_orders_nodes_test.go:23` @ `4d13d68d` · tags `none`
- code: DEAD (buildNodePickerOptions is deleted: the Test orders page draws its nodes through the shared node adapter, shared/node-picker.js, as the Orders page does)
- assertion map: a disabled node is not offered → shown greyed "disabled" and not taken, `shared/testdata/components/node-picker.test.js` "no blanket rule…" and `core-pickers/test-orders-page.txt` (OLD-SLOT, GRP-OFF); every enabled node once, a group stays selectable and reads "group", a lane reads "lane", a slot reads neither and sits under its parent at any depth → node-picker.test.js "the tree…" and "cannot happen: a container whose children are lanes…", `test-orders-page.txt`'s rows; the two pages draw one list → `TestCorePickerPins` (`corePickerCensusBugs`, "the twins")
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestTemplates_NoCacheBustQuery`
- test: `TestTemplates_NoCacheBustQuery` · pkg `shingocore/www` · run `-run '^TestTemplates_NoCacheBustQuery$'` · `shingo-core/www/static_asset_query_guard_test.go:24` @ `7b695346` · tags `none`
- code: STALE (templates name static files through the asset handler's `assetURL`, and a hashed file name is the one cache-bust form; "test(www): every page's import map covers what it reaches, in both browsers, inside a budget", c71e6b49)
- assertion map: no template stamps a `?v=`/query on a /static URL → `TestTemplates_OnlyTheHandlersHashForm` (same file: a query is still refused, and the only versioned form allowed is the handler's own hash)
- mutation: the old assertion against the new code, by reading: a template with `?v=1` still fails the new test; not run, the old body was replaced in place
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestTemplates_NoCacheBustQuery`
- test: `TestTemplates_NoCacheBustQuery` · pkg `shingoedge/www` · run `-run '^TestTemplates_NoCacheBustQuery$'` · `shingo-edge/www/static_asset_query_guard_test.go:24` @ `7b695346` · tags `none`
- code: STALE (as Core's: the asset handler's hashed file name is the one versioned form, c71e6b49)
- assertion map: no template stamps a query on a /static URL → `TestTemplates_OnlyTheHandlersHashForm` (same file)
- mutation: the old assertion against the new code, by reading: a template with `?v=1` still fails the new test; not run, the old body was replaced in place
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestReplenishmentPage_AMintedStyleReadsNotSet`
- test: `TestReplenishmentPage_AMintedStyleReadsNotSet` · pkg `shingoedge/www` · run `-run '^TestReplenishmentPage_AMintedStyleReadsNotSet$'` · `shingo-edge/www/handlers_flow_mint_test.go:238` @ `7b695346` · tags `none`
- code: STALE (reorder_point_source is deleted, and with it the "not set" badge; "refactor(edge): delete reorder_point_source; Edge v48 drops it from both claims tables", 617da174)
- assertion map: a minted style's claims read "not set" → `TestReplenishmentPage_AMintedStyleReadsOff` (same file: its rows read reorder point 0, Auto reorder off, and offer Clear)
- mutation: the old assertion against the new code, by reading: no badge exists to read; the rows' 0/off is what the badge's "not set" stood for
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestBetweenBins_PastThePackDropsThePileAndLogs`
- test: `TestBetweenBins_PastThePackDropsThePileAndLogs` · pkg `shingoedge/engine` · run `-run '^TestBetweenBins_PastThePackDropsThePileAndLogs$'` · `shingo-edge/engine/produce_between_bins_test.go:76` @ `b0e65e2e` · tags `none`
- code: STALE (a pile past one pack is thrown away whole and the seat stops until a cart binds, SPR ALN_011 D2/D3; "fix(edge): past one pack, throw the whole pile away and stop the seat")
- assertion map: stroke 133 drops the pile of 132 as no_carrier, clears the mark, the next bind's tick is +1 with a no_bin row of 5 → `TestBetweenBins_PastThePackThrowsThePileAwayAndStops` (same file: one hold_cap row of 132, the mark cleared, the seat stopped; the strokes after it join the stretch, a carrier coming included; the next bind's tick is +1 with a no_bin row of 6)
- mutation: the old assertion against the new code: `produce_between_bins_test.go:89: drop 0 = {... Qty:132 Reason:hold_cap ...}, want {... Qty:132 Reason:no_carrier ...}`
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestStrictPack_HoldCapDropsTheExcessOverOnePack`
- test: `TestStrictPack_HoldCapDropsTheExcessOverOnePack` · pkg `shingoedge/engine` · run `-run '^TestStrictPack_HoldCapDropsTheExcessOverOnePack$'` · `shingo-edge/engine/wiring_counter_delta_holdreplay_test.go:479` @ `b0e65e2e` · tags `none`
- code: STALE (as above: the bound strict seat at its pack throws the pile away whole, D2)
- assertion map: a full bin with 131 held takes 5: the hold is capped at 132 with one hold_cap row of 4 → `TestStrictPack_PastOnePackThrowsThePileAwayAndStops` (same file: the hold goes to 0 with one hold_cap row of 131, the seat stops, and the 5 and the 3 after them join the no-cart stretch as 8)
- mutation: the old assertion against the new code: `wiring_counter_delta_holdreplay_test.go:483: seat = count 132, hold 0 of ""; want count 132, hold 132 of "WIDGET-A"` and `:492: drop = {... Qty:131 Reason:hold_cap ...}, want hold_cap of 4 WIDGET-A`
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestUpdateCellReorder_AClaimNamingALane`
- test: `TestUpdateCellReorder_AClaimNamingALane` · pkg `shingoedge/engine` · run `-run '^TestUpdateCellReorder_AClaimNamingALane$'` · `shingo-edge/engine/claim_leg_writers_test.go:117` @ `aea6321d` · tags `none`
- code: DEAD (`engine.UpdateCellReorder` went with the Replenishment page it backed: the reorder-idle build, E5)
- assertion map: a reorder edit of a claim naming a lane on any of five legs is refused → the same refusal at the one writer left, a flow save: `TestSaveFlow_ALaneOnEachLeg` (`claim_leg_writers_test.go`, unchanged) walks the composer's save over a lane on each leg.
- mutation: none needed: the code under test is deleted, and the test no longer compiles against the tree.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestUpdateCellReorder_LeavesUnmentionedColumnsAlone`
- test: `TestUpdateCellReorder_LeavesUnmentionedColumnsAlone` · pkg `shingoedge/engine` · run `-run '^TestUpdateCellReorder_LeavesUnmentionedColumnsAlone$'` · `shingo-edge/engine/claim_partial_update_test.go:88` @ `aea6321d` · tags `none`
- code: DEAD (`engine.UpdateCellReorder` went with the Replenishment page: E5)
- assertion map: a reorder-point edit through the page's door leaves every optional column as it was → the contract with no door: `TestPartialClaimUpdate_LeavesUnmentionedColumnsAlone` and `TestClaimUpdate_ExplicitEmptyStillClears` (same file, unchanged). The file header now names the page as the history and the contract as what stays pinned.
- mutation: none needed: the code under test is deleted.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestSaveFlow_ARestatedReorderPointLeavesThePreviewCurrent`
- test: `TestSaveFlow_ARestatedReorderPointLeavesThePreviewCurrent` · pkg `shingoedge/engine` · run `-run '^TestSaveFlow_ARestatedReorderPointLeavesThePreviewCurrent$'` · `shingo-edge/engine/flow_restated_reorder_test.go:16` @ `aea6321d` · tags `none`
- code: DEAD (its subject was the Replenishment page's Apply on an unchanged row; the page and its write are gone, E5, and the provenance stamp it once moved left in v48)
- assertion map: none carried: there is no second writer of a claim's reorder point outside the flow save the preview belongs to.
- mutation: none needed: the code under test is deleted.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestReplenishmentPage_AMintedStyleReadsOff`
- test: `TestReplenishmentPage_AMintedStyleReadsOff` · pkg `shingoedge/www` · run `-run '^TestReplenishmentPage_AMintedStyleReadsOff$'` · `shingo-edge/www/handlers_flow_mint_test.go:238` @ `aea6321d` · tags `none`
- code: DEAD (it read `/replenishment`, which is gone: E5)
- assertion map: a minted style's claims render on the page as point 0, auto-reorder off, with Clear → not re-pinned on Processes: the reorder cell draws a claim from its own point and flag (`processes-desktop.js` `reorderCell`), and no test reads that cell for a minted style.
- mutation: none needed: the page under test is deleted.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestInputFromClaimUngated_SpeaksNoGatedColumn`
- test: `TestInputFromClaimUngated_SpeaksNoGatedColumn` · pkg `shingoedge/domain` · run `-run '^TestInputFromClaimUngated_SpeaksNoGatedColumn$'` · `shingo-edge/domain/flow_ungated_test.go:25` @ `aea6321d` · tags `none`
- code: DEAD (`domain.InputFromClaimUngated` lost its only production caller, the Replenishment page's edit, and goes with it: E5)
- assertion map: none carried: no partial writer of a whole claim remains. The store test that re-saved a stale row through it (`TestUpsertClaim_StoresNoPairOnAModeThatNamesNone`) re-saves it through `InputFromClaim`, the whole echo, and asserts the same thing.
- mutation: none needed: the function under test is deleted.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestInputFromClaimUngated_SpeaksEveryUnconditionalColumn`
- test: `TestInputFromClaimUngated_SpeaksEveryUnconditionalColumn` · pkg `shingoedge/domain` · run `-run '^TestInputFromClaimUngated_SpeaksEveryUnconditionalColumn$'` · `shingo-edge/domain/flow_ungated_test.go:59` @ `aea6321d` · tags `none`
- code: DEAD (as the row above)
- assertion map: none carried (as above).
- mutation: none needed: the function under test is deleted.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestAcquiringStatusesRaiseAnAnomalyButAreNeverSwept`
- test: `TestAcquiringStatusesRaiseAnAnomalyButAreNeverSwept` · pkg `shingo/protocol` · run `-run '^TestAcquiringStatusesRaiseAnAnomalyButAreNeverSwept$'` · `protocol/status_test.go:470` @ `aea6321d` · tags `none`
- code: STALE (the never-swept half (`IsStuckSweepCandidate` false for both acquiring statuses, and the sweep set non-empty) had nothing left to answer: the predicate and the sweep are gone (reorder-idle build, C1))
- assertion map: the anomaly half, unchanged → `TestAcquiringStatusesRaiseAnAnomaly` (same file): every acquiring status is a runtime-stuck candidate.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestFleetRefusal_ADemotedOrderIsOutOfTheDestructiveSweep`
- test: `TestFleetRefusal_ADemotedOrderIsOutOfTheDestructiveSweep` · pkg `shingocore/dispatch` · run `-run '^TestFleetRefusal_ADemotedOrderIsOutOfTheDestructiveSweep$'` · `shingo-core/dispatch/fleet_demote_sweep_docker_test.go:48` @ `aea6321d` · tags `docker`
- code: STALE (the sweep half asked whether a demoted order could age into `AbandonStuckOrders`; the sweep is gone (C1))
- assertion map: the watched half, unchanged → `TestFleetRefusal_ADemotedOrderIsWatched` (same file): a demoted order rests in a runtime-stuck candidate status.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestApiOrders_CreationRequiresAuth_LifecycleDoesNot`
- test: `TestApiOrders_CreationRequiresAuth_LifecycleDoesNot` · pkg `shingoedge/www` · run `-run '^TestApiOrders_CreationRequiresAuth_LifecycleDoesNot$'` · `shingo-edge/www/handlers_api_orders_test.go:71` @ `aea6321d` · tags `none`
- code: STALE (it built its own copy of the routes, so a change to `router.go` could never fail it; and Submit and Abort moved behind login (the Orders page is their only caller; Abort writes a person's pause))
- assertion map: creation needs a login, unchanged; release stays public, unchanged; submit and abort now answer 303 signed out → `TestApiOrders_CreationSubmitAbortNeedLogin_ReleaseDoesNot` (same file), on the real `NewRouter`.
- mutation: moving submit or abort back to the public group turns the new test red.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: `shingo-edge/www/router.go`'s comment names the new test
- verified at: the commit that adds this row

### STALE — `TestStagedParent_OperatorStagedRow_StaysWithTheAbandonSweep`
- test: `TestStagedParent_OperatorStagedRow_StaysWithTheAbandonSweep` · pkg `shingocore/dispatch` · run `-run '^TestStagedParent_OperatorStagedRow_StaysWithTheAbandonSweep$'` · `shingo-core/dispatch/compound_staged_docker_test.go:232` @ `aea6321d` · tags `docker`
- code: STALE (the name and text said an operator-staged row was the abandon sweep's; the sweep is gone (C1) and the row is a person's (it waits on RELEASE))
- assertion map: unchanged assertion (`SweepStalledChapters` leaves an operator-staged parent alone) → `TestStagedParent_OperatorStagedRow_StaysWithAPerson` (same file), renamed with its comment and failure text.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestAbandonStuckOperatorGatedStaging`
- test: `TestAbandonStuckOperatorGatedStaging` · pkg `shingocore/engine` · run `-run '^TestAbandonStuckOperatorGatedStaging$'` · `shingo-core/engine/reconciliation_service_test.go:399` @ `aea6321d` · tags `docker`
- code: DEAD (`AbandonStuckOrders` and its 4 h class are removed (C1, owner ruling 2026-11-14: Core keeps no automatic cancel of a waiting order))
- assertion map: none carried: the Edge's idle rule replaces the bound (`shingo-edge/engine/idle_cancel_test.go`).
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestAbandonStuckOrders`
- test: `TestAbandonStuckOrders` · pkg `shingocore/engine` · run `-run '^TestAbandonStuckOrders$'` · `shingo-core/engine/reconciliation_service_test.go:335` @ `aea6321d` · tags `docker`
- code: DEAD (`AbandonStuckOrders` is removed (C1))
- assertion map: none carried: nothing in Core cancels on a timer; the Edge's idle rule sends back parked robots at an idle line (`TestIdleCancel_TheHourSendsBackAParkedPairAndSwitchesOff`).
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestAbandonSweep_ExemptsVacateWait`
- test: `TestAbandonSweep_ExemptsVacateWait` · pkg `shingocore/engine` · run `-run '^TestAbandonSweep_ExemptsVacateWait$'` · `shingo-core/engine/reconciliation_service_test.go:618` @ `aea6321d` · tags `docker`
- code: DEAD (an exemption of the removed sweep (C1))
- assertion map: none carried: with no sweep there is nothing to exempt a vacate hold from; its own bounds (the lift, the lifter's end, the hard release) are pinned in `dispatch`.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestGateStagedNotSwept`
- test: `TestGateStagedNotSwept` · pkg `shingocore/engine` · run `-run '^TestGateStagedNotSwept$'` · `shingo-core/engine/reconciliation_service_test.go:540` @ `aea6321d` · tags `docker`
- code: DEAD (an exemption of the removed sweep (C1))
- assertion map: none carried: nothing cancels a gate-staged order on a timer now.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestPreDispatchNotSwept`
- test: `TestPreDispatchNotSwept` · pkg `shingocore/engine` · run `-run '^TestPreDispatchNotSwept$'` · `shingo-core/engine/reconciliation_service_test.go:470` @ `aea6321d` · tags `docker`
- code: DEAD (an exemption of the removed sweep (C1))
- assertion map: none carried: nothing cancels a pre-dispatch order on a timer now; the Edge's idle rule leaves one alone (`TestIdleCancel_WhatItLeavesAlone`, "no robot has reached it").
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestStuckContext`
- test: `TestStuckContext` · pkg `shingocore/engine` · run `-run '^TestStuckContext$'` · `shingo-core/engine/cancel_return_test.go:58` @ `aea6321d` · tags `none`
- code: DEAD (`stuckContext`, the parenthesis the removed sweep added to its reason, goes with it (C1))
- assertion map: none carried.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.

### DEAD — `TestSceneGraph_AdjacencyIsUndirected`
- test: `TestSceneGraph_AdjacencyIsUndirected` · pkg `shingoedge/engine` · run `-run '^TestSceneGraph_AdjacencyIsUndirected$'` · `shingo-edge/engine/scene_graph_test.go:49` @ `aea6321d` · tags `none`
- code: DEAD (`engine.SceneAdjacency` is deleted: no caller in any of the five modules, owner follow-up F3; the key-route picker it was kept for walks the directed shared route model, shared/scene-net.js sceneRoute)
- assertion map: an undirected neighbour list, duplicates, self-segments and half-named segments dropped → nothing: no code asks for an undirected adjacency now. The directed route model the picker walks is pinned by `TestSceneNetRoutesAsTheDesktopDoes` (shared/testdata/js/scene-net.test.js)
- mutation: none to run: the function it called is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestFlowSave_GatedOffStationBodyIsRefused`
- test: `TestFlowSave_GatedOffStationBodyIsRefused` · pkg `shingoedge/www` · run `-run '^TestFlowSave_GatedOffStationBodyIsRefused$'` · `shingo-edge/www/handlers_flow_mint_test.go:97` @ `aea6321d` · tags `none`
- code: DEAD (the station's flow save: no station sends one. The operator station's composer previews and mints and never posts `flow/save`; the route is behind login since "fix(www): saving a style's flow needs a signed-in person", and the body builder it posted, composer-model.js's `flowSaveBody`, had no caller and is removed with it)
- assertion map: none carried for the save: an unauthenticated save is the login bounce (`TestRouter_FlowSaveIsBehindLogin`, `shingo-edge/www/router_flow_save_gate_test.go:20`). HMI setup's gate on the station's one write stays pinned from the station's own body (`TestFlowMint_SetupGatesTheStationsMint`, `shingo-edge/www/handlers_flow_mint_test.go:95`).
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestSaveFlow_RunningPositionMoveRefusesBothDoorsByName`
- test: `TestSaveFlow_RunningPositionMoveRefusesBothDoorsByName` · pkg `shingoedge/www` · run `-run '^TestSaveFlow_RunningPositionMoveRefusesBothDoorsByName$'` · `shingo-edge/www/handlers_flow_running_move_test.go:41` @ `aea6321d` · tags `none`
- code: STALE
- assertion map: renamed `TestSaveFlow_RunningPositionMoveRefusesByName` (`shingo-edge/www/handlers_flow_running_move_test.go:38`). The "HMI door" it also walked, a save with no session, no longer reaches the handler (flow save is behind login: `TestRouter_FlowSaveIsBehindLogin`). The desktop door's assertions are kept unchanged: 409 and the sentence naming the position, the bin and the move (`:122-127`), not stale (`:128-130`), and nothing moved after the refusal (`:134-146`). The gate-opening it did for the HMI door is gone: HMI setup does not gate a desktop save.
- mutation: none needed: the code under test is deleted or the assertion is unchanged under a new name.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestFlow_APressWhoseStylesDisagreeOnTheRefillIsWarnedNotRefused`
- test: `TestFlow_APressWhoseStylesDisagreeOnTheRefillIsWarnedNotRefused` · pkg `shingoedge/engine` · run `-run '^TestFlow_APressWhoseStylesDisagreeOnTheRefillIsWarnedNotRefused$'` · `shingo-edge/engine/refill_by_disagreement_test.go:21` @ `aea6321d` · tags `none`
- code: STALE (the behaviour it pinned is ruled wrong: which robot brings a press its next carrier may differ by style, owner 2026-11-14, "thats the whole point of styles. it can change by part". The warning it asserted, `domain.RefillByDisagreementFinding`, is deleted with its preview and save calls)
- assertion map: rewritten as `TestFlow_TwoStylesMayDifferOnTheNextCarrier` (`shingo-edge/engine/refill_by_per_style_test.go:19`) on the same fixture: the preview of a press whose two styles differ carries no next-carrier finding, the save goes through, and the saved claim keeps this style's Robot 2. Red before the deletion (the warning was present), green after.
- mutation: the new test was seen red at the base, with the deleted code in place.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestRobotMotionSaysWhenARobotMoves`
- test: `TestRobotMotionSaysWhenARobotMoves` · pkg `shingo/shared` · run `-run '^TestRobotMotionSaysWhenARobotMoves$'` · `shared/scene_geom_test.go:148` @ `02439175` · tags `none`
- code: DEAD
- assertion map: the test ran `shared/testdata/js/robot-motion.test.js` over `movedFrom` and `movingAt`, which "feat(core,edge): both robot maps read Core's word on which robots move" removes from every module: whether a robot moves is judged on Core's robot poll since "feat(core): Core's robot poll says which robots are moving", and `TestRobotMotion_OneDefinitionForBothSurfaces` (`shared/scene_geom_test.go:153`, the check at `:170`) fails a page that names either. Each case moves to the Go rule, `TestRobotMotion_AMovePastTheJitterWithinTheLinger`:
  - `robot-motion.test.js:32-39` (the jitter: 19 cm and 21 cm at 10 m rows, both axes, the 5 cm floor at 1 m rows, no scene, standing still) → `shingo-core/engine/robot_motion_test.go:37-44`, the same cases by name (the no-scene case split in two).
  - `:24-26` (moving at the move, within the linger, not once it has run out) → `:67-75`, on the poll's clock (moving at once, still 4 s on, not at 5 s).
  - `:27-28` (never seen moving, 0 and absent) → `:64-65` (a first sight is no move) and `:77-78` (a robot back after a poll that did not list it).
- mutation: the jitter share 2% → 3%, at the base in `shared/robot-motion.js` `movedFrom` (`scale * 0.02` → `scale * 0.03`), at the tip in `shingo-core/engine/robot_motion.go` (`robotMoveShare = 0.02` → `0.03`) · old red at base: `go test -count=1 -run '^TestRobotMotionSaysWhenARobotMoves$' .` in `shared` → `FAIL 10 m rows: 21 cm is a move`, `FAIL the move is a distance, both axes counted`, `--- FAIL: TestRobotMotionSaysWhenARobotMoves (0.08s)` · survivor red at tip: `go test -count=1 -run '^TestRobotMotion_AMovePastTheJitterWithinTheLinger$' ./engine/` in `shingo-core` → `robot_motion_test.go:47: 10 m rows: 21 cm is a move: moving = false, want true`, `--- FAIL: TestRobotMotion_AMovePastTheJitterWithinTheLinger (0.00s)`
- coverage Δ: not measured (no before/after profile); the test ran Node over a JS file and covered no Go statement of its own, and `runSceneJS` stays, read by the other scene tests
- citations rewritten: none (nothing outside its own file named it)
- verified at: the commit that adds this row

### STALE — `TestDemoteAfterFleetRefusal_RepeatedRefusalTellsOnce`
- test: `TestDemoteAfterFleetRefusal_RepeatedRefusalTellsOnce` · pkg `shingocore/dispatch` · run `-run '^TestDemoteAfterFleetRefusal_RepeatedRefusalTellsOnce$'` · `shingo-core/dispatch/dispatcher_test.go:1285` @ `b7d82846` · tags `docker`
- code: STALE (rewritten in place as `TestDemoteAfterFleetRefusal_EachRefusalTellsTheDispatchAndThePark`, then renamed `TestDemoteAfterFleetRefusal_OnlyTheFirstRefusalTellsThePark`, `shingo-core/dispatch/dispatcher_test.go:1313`, when `dispatched` became the fleet's yes: the station hears `queued v2` once over the three refusals, the base's one tell again)
- assertion map: the fixture, the three refusals and the per-pass status check (`queued` under `fleet_unavailable`, `:1314-1317` → `:1345-1348`) are kept unchanged. The count of wait-changed tells (`:1320-1323`, one over three refusals) becomes the list of the order's station tells with their versions (`:1352-1355`, `dispatched v2, queued v3` per pass). "feat(core): the station is told by the write that changed its order" tells the station from every status write: the hand's `dispatched` was told nobody before, and the park's `queued` was told once for the whole window. The caller's `told` snapshot, the only input the old assertion read, went with `NotifyWaitChanged`.
- mutation: the park tells nothing. At the base in `shingo-core/dispatch/dispatcher.go` `DemoteAfterFleetRefusal` (`d.NotifyWaitChanged(order)` → `_ = order`), at the tip in `shingo-core/store/order_tell.go` `queueTellTx` (`if told.Status == protocol.StatusQueued { return nil }` before the tell is built) · old red at base: `go test -count=1 -tags docker,lockcheck -run '^TestDemoteAfterFleetRefusal_RepeatedRefusalTellsOnce$' ./dispatch/` → `dispatcher_test.go:1321: wait-changed tells = 0 over 3 refusals, want 1` · survivor red at tip: `go test -count=1 -tags docker,lockcheck -run '^TestDemoteAfterFleetRefusal_OnlyTheFirstRefusalTellsThePark$' ./dispatch/` → `dispatcher_test.go:1349: station tells over 3 refusals = [], want [queued v2]`
- coverage Δ: not measured (no before/after profile); the rewritten test drives the same `DispatchDirect` and `DemoteAfterFleetRefusal` calls, and the tell it reads is written by `queueTellTx`
- citations rewritten: none (nothing outside its own file named it)
- verified at: the commit that adds this row

### DEAD — `TestReplySender_SendUpdate`
- test: `TestReplySender_SendUpdate` · pkg `shingocore/dispatch` · run `-run '^TestReplySender_SendUpdate$'` · `shingo-core/dispatch/replies_test.go:125` @ `b7d82846` · tags `docker`
- code: DEAD
- assertion map: `ReplySender.SendUpdate` is gone: "feat(core): the station is told by the write that changed its order" retires the per-call-site status sends, and every `order.update` is queued by the status write itself (`shingo-core/store/order_tell.go` `queueTellTx`). Each assertion moves to the tell's pins in `shingo-core/engine/status_tell_pin_test.go`:
  - one outbox row of type `order.update` (`replies_test.go:141-146`) → `requireTells` per writer (`status_tell_pin_test.go:112-121`), which reads every row the step adds, its type and its station;
  - the order's uuid and status (`:152-157`) → the same rows, read back from the payload (`tellsAfter`, `:57-87`);
  - the detail (`:158-160`) → the confirm's tell carrying its history sentence (`:288-291`).
- mutation: the update carries no detail. At the base in `shingo-core/dispatch/reply_sender.go` `SendUpdate` (`Detail: detail` → `Detail: ""`), at the tip in `shingo-core/store/order_tell.go` `queueTellTx` (the default to the write's detail removed) · old red at base: `go test -count=1 -tags docker,lockcheck -run '^TestReplySender_SendUpdate$' ./dispatch/` → `replies_test.go:159: detail = "", want "awaiting inventory"` · survivor red at tip: `go test -count=1 -tags docker,lockcheck -run '^TestStatusTellPin_RowsPerTypedWriter$/^ConfirmReceipt$' ./engine/` → `status_tell_pin_test.go:290: confirmed update = [...Detail: ...], want detail "receipt: confirmed, count: 1" and robot AMB-01`
- coverage Δ: not measured (no before/after profile); `SendUpdate` has no caller at the tip, and `queueTellTx` is reached by every status writer's pin
- citations rewritten: none (nothing outside its own file named it)
- verified at: the commit that adds this row

### STALE — `TestHandover_CreateFailureLeavesTheOrderClaimedAndDoesNotRollBack`
- test: `TestHandover_CreateFailureLeavesTheOrderClaimedAndDoesNotRollBack` · pkg `shingocore/dispatch` · run `-run '^TestHandover_CreateFailureLeavesTheOrderClaimedAndDoesNotRollBack$'` · `shingo-core/dispatch/fleet_handover_test.go:121` @ `b7d82846` · tags `docker`
- code: STALE (rewritten in place as `TestHandover_CreateFailureClosesTheAskAndLeavesTheOrderWhereItRests`, `shingo-core/dispatch/fleet_handover_test.go:121`)
- assertion map: the fixture, the refusing fleet and the call are kept. "status = dispatched, the claim stands" becomes "status = queued as it rested, the ask closed (in the row and in hand), the error AskClosed"; "vendor_order_id empty" is kept. `dispatched` became the fleet's yes: the hand opens an ask and writes no status, and a refusal closes the ask and demotes the hand in one transaction (refuseAsk), so there is no `dispatched` to leave and no claim left standing.
- mutation: the refusal does not close the ask. At the tip in `shingo-core/dispatch/fleet_handover.go` `handoverToFleet` (`if !d.refuseAsk(order, vendorOrderID) {` → `if true {`) · old red at base: not run (the base wrote `dispatched` in the hand; the assertion it pinned is the behaviour this change removes) · survivor red at tip: `go test -count=1 -tags docker,lockcheck -run '^TestHandover_CreateFailureClosesTheAskAndLeavesTheOrderWhereItRests$' ./dispatch/` → `fleet_handover_test.go:145: err = mock: not connected (*errors.errorString), want AskClosed` and `fleet_handover_test.go:151: status queued, ask "sg-1-…" (in hand "sg-1-…"); want queued, as it rested, with the ask closed`
- coverage Δ: not measured (no before/after profile); the rewritten test drives the same `dispatchToFleetCore` call
- citations rewritten: none (nothing outside its own file named it)
- verified at: the commit that adds this row

### DEAD — `TestDeckClassifierMatchesEngine`
- test: `TestDeckClassifierMatchesEngine` · pkg `shingocore/fleet/simulator` · run `-run '^TestDeckClassifierMatchesEngine$'` · `shingo-core/fleet/simulator/deck_classifier_parity_test.go:17` @ `82c487ff` · tags `sim`
- code: DEAD
- assertion map: the test held the simulator's copy of the engine's binTask classifier (`deckLoadsOn` / `deckEmptiesOn` against `engine.IsPickupBlock` / `engine.IsDropoffBlock`) to the original over 23 names. Both copies are gone: the deck reads the block's `fleet.OrderBlock.Action`, the label Core sent the block with, and no name is classified on either side, so there is no second copy to drift. What the deck does with the action is held by `TestDeck_LoadsOnPickupAndEmptiesOnFinalUnload` (`shingo-core/fleet/simulator/driver_deck_test.go:90`).
- mutation: the deck loading on a wait instead of a pickup (`shingo-core/fleet/simulator/deck_sim.go`, `case protocol.ActionPickup` → `case protocol.ActionWait` in `blockCompleted`) · survivor red: `go test -tags sim -count=1 -run '^TestDeck_LoadsOnPickupAndEmptiesOnFinalUnload$' ./fleet/simulator/` in `shingo-core` → `driver_deck_test.go:100: after the pickup AMR-01 should be busy, loaded, at A; got {ID:AMR-01 Busy:true At:A Loaded:false Fault:false}`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/fleet/simulator/deck_sim.go` (the comment that named the parity test is deleted with the copy)
- verified at: the commit that adds this row

### FOLD — `TestIsPickupBlock`
- test: `TestIsPickupBlock` · pkg `shingocore/engine` · run `-run '^TestIsPickupBlock$'` · `shingo-core/engine/wiring_block_completed_test.go:13` @ `82c487ff` · tags `none`
- code: FOLD
- assertion map: `IsPickupBlock` and `IsDropoffBlock` are folded into `legacyBlockAction`, the name rule kept for the orders sent before `orders.block_actions` and the leg rows written before legs carried their action. Its 21 cases are rows of `TestLegacyBlockAction` (`shingo-core/engine/wiring_block_completed_test.go:20`), each name with the action it reads as: the 10 pickups as `pickup`, the 8 non-pickups as the action the dual table gave them (`dropoff` for the unload, drop and release names, `wait` for Wait, `""` for Script and Navigate), the 3 substring cases as before.
- mutation: the substring precedence swapped, so "load" is tested before "unload" (`shingo-core/engine/wiring_block_completed.go`, `legacyBlockAction`) · survivor red: `go test -count=1 -run '^TestLegacyBlockAction$' ./engine/` in `shingo-core` → `legacyBlockAction("unloadCustomA") = "pickup", want "dropoff" — unload substring beats load`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/cmd/soakstat/bin_residence_overlap_docker_test.go` (`mustBlock`'s comment), `shingo-core/engine/stranded_transit.go` (`pickupAt`'s comment)
- verified at: the commit that adds this row

### FOLD — `TestIsDropoffBlock`
- test: `TestIsDropoffBlock` · pkg `shingocore/engine` · run `-run '^TestIsDropoffBlock$'` · `shingo-core/engine/wiring_block_completed_test.go:57` @ `82c487ff` · tags `none`
- code: FOLD
- assertion map: folded with `TestIsPickupBlock` into `TestLegacyBlockAction` (`shingo-core/engine/wiring_block_completed_test.go:20`): its 19 cases are rows there, each name with its one action, so the disjointness it checked (no name read as both) holds by construction: a name has one action.
- mutation: as `TestIsPickupBlock`'s row · survivor red: `legacyBlockAction("customUnloadSpecial") = "pickup", want "dropoff" — substring match on 'unload'`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as `TestIsPickupBlock`'s row
- verified at: the commit that adds this row

### STALE — `TestBuildMovement_DerivesFromUOPTimesPartsPerCycle`
- test: `TestBuildMovement_DerivesFromUOPTimesPartsPerCycle` · pkg `shingocore/material` · run `-run '^TestBuildMovement_DerivesFromUOPTimesPartsPerCycle$'` · `shingo-core/material/material_test.go:317` @ `68105255` · tags `none`
- code: STALE
- assertion map: the test pinned a CMS posting of a one-line template's bin as `uop_remaining × parts_per_cycle` (8 left at a ratio of 2 posted 16). The owner ruled (2026-11-18) that a bin of one part counts pieces and the line's ratio is an assembly's consume setting no reader multiplies, so the rule it pinned is retired, not lost. Its fixture moves whole to `TestBuildMovement_OnePartPostsTheBinsCount` (`shingo-core/material/material_test.go:321`), asserting the bin's count (−8/+8); a kit keeps the product and its pin, `TestBuildMovement_MultiPartTemplateProducesTwoRowsPerPart`, is unchanged.
- mutation: a one-line template given its ratio again (`shingo-core/material/material.go` `postablePerUnit`, `len(template) == 1` → never) · survivor red at tip: `go test -count=1 -run '^TestBuildMovement_OnePartPostsTheBinsCount$' ./material/` in `shingo-core` → `material_test.go:340: deltas = -16, 16; want -8, +8 (the bin's 8 pieces, not 8 x the ratio 2)`
- coverage Δ: not measured (no before/after profile was taken); the replacement runs the same fixture through the same function
- citations rewritten: `docs/uop-architecture.md` names the replacement; the replacement's own comment names the retired test
- verified at: the commit that adds this row

### STALE — `TestBaselineDDL_DeclaresEveryTable`
- test: `TestBaselineDDL_DeclaresEveryTable` · pkg `shingocore/store/schema` · run `-run '^TestBaselineDDL_DeclaresEveryTable$'` · `shingo-core/store/schema/ddl_totality_test.go:91` @ `e06b29b0` · tags `none`
- code: STALE (rewritten as `TestBaseline_CreatesEveryShippedTable`, same file, now package `schema_test`). It asked which half of the replaying schema each shipped table lived in, the baseline DDL constant or a migration named in `migrationOnlyTables`, and that the constant declared no table the snapshot had lost. The squash at v183 deletes the constant and leaves one half: the generated baseline creates every table.
- assertion map: every snapshot table is in the baseline DDL or `migrationOnlyTables` → every snapshot table is created by `store/schema/baseline.sql` (`ddl_totality_test.go:80-84`); the allowlist names no table the baseline declares, and none the snapshot lost → the allowlist is gone with its half; the baseline DDL declares no table the snapshot lost → the baseline creates no table the snapshot does not ship (`:85-90`). Added: the baseline carries no partition (`:92-95`) and no session setting (`:96-99`), and records schema_migrations v1..`store.RetiredChain` (`:101-111`). The allowlist's table notes are carried as `COMMENT ON TABLE` in `store/schema/comments.sql`.
- mutation: the committed baseline's `CREATE TABLE public.dashboards (` renamed `dashboards_x`, and `SET statement_timeout = 0;` put above its first statement · rewritten red: `go test -count=1 -run 'TestBaseline_CreatesEveryShippedTable' ./store/schema/` → `the snapshot ships table "dashboards" and the baseline does not create it`, `the baseline creates table "dashboards_x" and the snapshot does not ship it`, `the baseline changes a session setting ... SET statement_timeout = 0;`, `--- FAIL` (`build\lane-schema\c4-totality-drift-red.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `docs/ground-rules.md` (the one-home rule, now the generated baseline's)
- verified at: the commit that adds this row

### STALE — `TestBaselineDDL_DoesNotIndexMigrationAddedColumns`
- test: `TestBaselineDDL_DoesNotIndexMigrationAddedColumns` · pkg `shingocore/store` · run `-run '^TestBaselineDDL_DoesNotIndexMigrationAddedColumns$'` · `shingo-core/store/schema_index_drift_test.go:74` @ `e06b29b0` · tags `none`
- code: STALE (rewritten as `TestBaseline_CreatesEveryShippedIndex`, same file). It read the upgrade order: a baseline `CREATE INDEX` over a column a migration adds, not in `migrateAddBaselineColumns`, failed every boot of an existing database. Since the squash at v183 the baseline meets only a database with no tables, so that hazard has no path; what can still drift is the baseline against the snapshot.
- assertion map: no baseline index names a migration-added column outside the pre-baseline list → every index the snapshot ships is created by the baseline with the same statement, and the baseline creates no other (`schema_index_drift_test.go:57-83`). `TestSchemaDriftParsers_MatchTheShapesInUse` keeps its name and now pins the one parser against the snapshot's count and three real statement shapes (a partial, a unique partial, an `ON ONLY` parent index).
- mutation: the committed baseline's `idx_bins_status` built over `label` instead of `status` · rewritten red: `go test -count=1 -run 'TestBaseline_CreatesEveryShippedIndex' ./store/` → `the baseline creates idx_bins_status differently: baseline: ... (label); snapshot: ... (status)`, `--- FAIL` (`build\lane-schema\c4-totality-drift-red.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `docs/ui-style-guide/24-drift-detection.md` (generated block, `make docs-gen`)
- verified at: the commit that adds this row

### DEAD — `TestV72_RenamesTheOperatorStationEverywhere`
- test: `TestV72_RenamesTheOperatorStationEverywhere` · pkg `shingocore/store` · run `-run '^TestV72_RenamesTheOperatorStationEverywhere$'` · `shingo-core/store/migration_v72_station_test.go:60` @ `e06b29b0` · tags `docker`
- code: DEAD (v72, the rewrite of the old operator station across four tables, goes with the chain in the squash)
- assertion map: the old station's rows moved in orders, mission_telemetry, cell_config and dashboards, the array rewritten in place → nothing: a rewrite of rows from before v72, and nothing outside tests and `migrations.go` writes the old value (grep of `core-spot`: none)
- mutation: none to run: the test re-runs v72 through the self-heal, and the squash deletes v72 and the self-heal
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV72_IsSafeToRunTwice`
- test: `TestV72_IsSafeToRunTwice` · pkg `shingocore/store` · run `-run '^TestV72_IsSafeToRunTwice$'` · `shingo-core/store/migration_v72_station_test.go:106` @ `e06b29b0` · tags `docker`
- code: DEAD (v72's idempotence under the per-boot self-heal; the squash removes both)
- assertion map: three re-runs leave no old rows → nothing
- mutation: none to run: as `TestV72_RenamesTheOperatorStationEverywhere`'s row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV81_EpisodesBecomeProduceOrConsume`
- test: `TestV81_EpisodesBecomeProduceOrConsume` · pkg `shingocore/store` · run `-run '^TestV81_EpisodesBecomeProduceOrConsume$'` · `shingo-core/store/migration_v81_episode_role_test.go:75` @ `e06b29b0` · tags `docker`
- code: DEAD (v81, the rewrite of cell episodes from supply/evacuate to consume/produce, goes with the chain)
- assertion map: key and direction rewritten together, other kinds untouched → nothing: a rewrite of rows from before v81
- mutation: none to run: the test re-runs v81 through the self-heal, which the squash removes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV81_IsSafeToRunTwice`
- test: `TestV81_IsSafeToRunTwice` · pkg `shingocore/store` · run `-run '^TestV81_IsSafeToRunTwice$'` · `shingo-core/store/migration_v81_episode_role_test.go:143` @ `e06b29b0` · tags `docker`
- code: DEAD (v81's idempotence under the self-heal)
- assertion map: three re-runs leave key and direction right → nothing
- mutation: none to run: as `TestV81_EpisodesBecomeProduceOrConsume`'s row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV93_BackfillDerivesCrossingsDropsAndBoundaries`
- test: `TestV93_BackfillDerivesCrossingsDropsAndBoundaries` · pkg `shingocore/store` · run `-run '^TestV93_BackfillDerivesCrossingsDropsAndBoundaries$'` · `shingo-core/store/migration_v93_exception_test.go:49` @ `e06b29b0` · tags `docker`
- code: DEAD (v93's one-time backfill of bin_uop_exception from bin_uop_ledger goes with the chain)
- assertion map: crossings, drops and boundaries derived from history → nothing: the backfill's rows stay in every plant database and the live writers of exception rows are pinned in `uop` and `store/audit`
- mutation: none to run: the test deletes v93's `schema_migrations` row and re-opens; the squash deletes v93 and refuses a database with a hole in 1..183
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV93_IdempotentOnReapply`
- test: `TestV93_IdempotentOnReapply` · pkg `shingocore/store` · run `-run '^TestV93_IdempotentOnReapply$'` · `shingo-core/store/migration_v93_exception_test.go:139` @ `e06b29b0` · tags `docker`
- code: DEAD (v93's truncate-then-backfill on a re-run)
- assertion map: two applies write one row → nothing
- mutation: none to run: as `TestV93_BackfillDerivesCrossingsDropsAndBoundaries`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV93BackfillOpsMatchEpochBumpOps`
- test: `TestV93BackfillOpsMatchEpochBumpOps` · pkg `shingocore/store` · run `-run '^TestV93BackfillOpsMatchEpochBumpOps$'` · `shingo-core/store/migration_v93_exception_test.go:189` @ `e06b29b0` · tags `docker`
- code: DEAD (it pins `store.BumpOpsForBackfill`, v93's copy of the bump-op set, which goes with `migrations.go`)
- assertion map: the backfill's set equals `audit.EpochBumpOps` adjusted for the ops born or retired since → nothing: the audit set itself stays pinned to the bump call sites by `TestEpochBumpOpsCoversEveryBumpSite` (`shingo-core/store/audit/epoch_bump_ops_test.go:33`)
- mutation: none to run: the set it compares is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestV93_OpenNegativeBinsReadsTheExceptionTable`
- test: `TestV93_OpenNegativeBinsReadsTheExceptionTable` · pkg `shingocore/store` · run `-run '^TestV93_OpenNegativeBinsReadsTheExceptionTable$'` · `shingo-core/store/migration_v93_exception_test.go:223` @ `e06b29b0` · tags `docker`
- code: STALE (it ran no migration; moved to the reader's package and renamed)
- assertion map: every assertion kept → `TestOpenNegativeBins_DatesTheBinByItsExceptionRow` (`shingo-core/store/bins/ledger_integrity_test.go:166`): the bin is listed after its raw row is purged, and `NegativeSince` is the exception row's `occurred_at`. The raw row is seeded with `testdb.SeedAudit` instead of a local copy of it
- mutation: `bins.OpenNegativeBins` reads another exception kind (`e.kind = 'negative_crossingX'`) · survivor red at `27f5fb2e`: `ledger_integrity_test.go:194: NegativeSince = <nil>, want the exception row's occurred_at ...` (`data-model-attack-2026-11-19/build/lane-relocate/02-red-bins-exception-kind.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV94_BackfillAggregatesAtTheReviewedGrain`
- test: `TestV94_BackfillAggregatesAtTheReviewedGrain` · pkg `shingocore/store` · run `-run '^TestV94_BackfillAggregatesAtTheReviewedGrain$'` · `shingo-core/store/migration_v94_daily_test.go:46` @ `e06b29b0` · tags `docker`
- code: DEAD (v94's backfill of bin_uop_delta_daily goes with the chain; the grain it pinned is the daily job's, and is pinned on the job)
- assertion map: the five rows of the two-day history, every column, actor in the grain → `TestRollupBinUOPDeltaDay_AggregatesAtTheReviewedGrain` (`shingo-core/store/audit/bin_uop_purge_test.go:140`): the same history rolled up by `audit.RollupBinUOPDeltaDay` day by day, with the rows each day writes counted and every row compared whole (the old test compared three rows whole, two in part, and the actor on bin 1 only)
- mutation: on `audit.RollupBinUOPDeltaDay` at `27f5fb2e`, survivor red each time: `min(w.after_uop)` → `min(w.before_uop)` (rows 0-4, `lane-relocate/03-red-audit-min-of-before.log`); the epoch window scoped to the day (rows 3-4 in epoch 0, `lane-relocate/04-red-audit-day-scoped-window.log`); reason taken out of the grain (`day-2 rollup wrote 1 rows, want 2`, `lane-relocate/05-red-audit-reason-out-of-grain.log`), all under `data-model-attack-2026-11-19/build/`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestV94_RollupJobMatchesBackfill`
- test: `TestV94_RollupJobMatchesBackfill` · pkg `shingocore/store` · run `-run '^TestV94_RollupJobMatchesBackfill$'` · `shingo-core/store/migration_v94_daily_test.go:155` @ `e06b29b0` · tags `docker`
- code: STALE (its body never ran the backfill it was named for; moved to the job's package and renamed)
- assertion map: every assertion kept → `TestRollupBinUOPDeltaDay_TheEpochCarriesAcrossDays` (`shingo-core/store/audit/bin_uop_purge_test.go:190`): 2 rows then 1, day 2 in epoch 1, the epoch-1 row's six values
- mutation: the epoch window scoped to the day · survivor red at `27f5fb2e`: `bin_uop_purge_test.go:223: day-2 delta landed in epoch 0, want 1` (`data-model-attack-2026-11-19/build/lane-relocate/04-red-audit-day-scoped-window.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (the comment on `pgBumpOpsArraySQL` in `store/audit/bin_uop_daily.go` still describes a lockstep test against the backfill; production comments are outside this change)
- verified at: the commit that adds this row

### STALE — `TestV94_RollupJobIsIdempotentPerDay`
- test: `TestV94_RollupJobIsIdempotentPerDay` · pkg `shingocore/store` · run `-run '^TestV94_RollupJobIsIdempotentPerDay$'` · `shingo-core/store/migration_v94_daily_test.go:212` @ `e06b29b0` · tags `docker`
- code: STALE (it ran no migration; moved to the job's package and renamed)
- assertion map: every assertion kept → `TestRollupBinUOPDeltaDay_IsIdempotentPerDay` (`shingo-core/store/audit/bin_uop_purge_test.go:242`)
- mutation: the upsert accumulates (`ticks = bin_uop_delta_daily.ticks + EXCLUDED.ticks`) · survivor red at `27f5fb2e`: `after two rollups: rows=1 ticks=4 consumed=25, want 1/2/25` (`data-model-attack-2026-11-19/build/lane-relocate/06-red-audit-upsert-accumulates.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV99_PreservesEveryStoredValue`
- test: `TestV99_PreservesEveryStoredValue` · pkg `shingocore/store` · run `-run '^TestV99_PreservesEveryStoredValue$'` · `shingo-core/store/migration_v99_parts_per_cycle_test.go:76` @ `e06b29b0` · tags `docker`
- code: DEAD (v99's rename of payload_manifest.quantity goes with the chain)
- assertion map: six stored ratios unchanged across the rename → nothing: a property of the rename
- mutation: none to run: the test rewinds the column and re-runs v99, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestV99_DefaultBecomesOne`
- test: `TestV99_DefaultBecomesOne` · pkg `shingocore/store` · run `-run '^TestV99_DefaultBecomesOne$'` · `shingo-core/store/migration_v99_parts_per_cycle_test.go:113` @ `e06b29b0` · tags `docker`
- code: STALE (its assertion is the column's DEFAULT, reached by rewinding v99; the survivor inserts on the migrated schema)
- assertion map: a line inserted without a ratio reads 1 → `TestManifestLine_NoStatedRatioIsOnePerCycle` (`shingo-core/store/payloads/payloads_test.go:347`), read back through `payloads.ListManifest` instead of raw SQL. The one writer (`insertManifestLine`) names the column, so no live writer relies on the default today
- mutation: the column's DEFAULT set to 0 inside the survivor, as a baseline that lost it would read · red at `27f5fb2e`: `payloads_test.go:366: parts_per_cycle = 0, want 1` (`data-model-attack-2026-11-19/build/lane-relocate/21-red-payloads-default-zero.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV99_IsIdempotent`
- test: `TestV99_IsIdempotent` · pkg `shingocore/store` · run `-run '^TestV99_IsIdempotent$'` · `shingo-core/store/migration_v99_parts_per_cycle_test.go:142` @ `e06b29b0` · tags `docker`
- code: DEAD (v99's rename guard under the self-heal)
- assertion map: two applies keep the value → nothing
- mutation: none to run: as `TestV99_PreservesEveryStoredValue`'s row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV100_ATaggedNodeStillWalksAsABoundary`
- test: `TestV100_ATaggedNodeStillWalksAsABoundary` · pkg `shingocore/store` · run `-run '^TestV100_ATaggedNodeStillWalksAsABoundary$'` · `shingo-core/store/migration_v100_cms_storeroom_test.go:30` @ `e06b29b0` · tags `docker`
- code: DEAD (v100's delete of the retired key, checked from the positive side, goes with the chain)
- assertion map: v100 deletes no more than its key → nothing; the walk from a slot to its tagged synthetic root and that root's storeroom code → `TestFindCMSBoundary_LogsAtSyntheticRoot` (`shingo-core/engine/cms_transactions_test.go:92`), the same tree and the same three assertions, on the base already
- mutation: none to run: the test deletes v100's `schema_migrations` row and re-opens; the survivor named is unchanged
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestNodePropertyKeyAbsent_DoesNotReportAFailedQueryAsSuccess`
- test: `TestNodePropertyKeyAbsent_DoesNotReportAFailedQueryAsSuccess` · pkg `shingocore/store` · run `-run '^TestNodePropertyKeyAbsent_DoesNotReportAFailedQueryAsSuccess$'` · `shingo-core/store/migration_v100_cms_storeroom_test.go:87` @ `e06b29b0` · tags `docker`
- code: DEAD (its subject, `schema.NodePropertyKeyAbsent`, is called only by the v100 and v169 verifies, which go with the chain)
- assertion map: true for an absent key, false for a present one, false on a failed query → nothing in this row; if the squash keeps the function, the pin belongs beside it in `store/schema`'s tests
- mutation: none to run: its only callers are deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV100_RemovesTheRetiredBoundaryProperty`
- test: `TestV100_RemovesTheRetiredBoundaryProperty` · pkg `shingocore/store` · run `-run '^TestV100_RemovesTheRetiredBoundaryProperty$'` · `shingo-core/store/migration_v100_cms_storeroom_test.go:124` @ `e06b29b0` · tags `docker`
- code: DEAD (v100's keyed delete)
- assertion map: the retired key gone and `cms_storeroom` kept → nothing
- mutation: none to run: as `TestV100_ATaggedNodeStillWalksAsABoundary`'s row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestV102_HopkinsvilleDayOneCardIsNotRed`
- test: `TestV102_HopkinsvilleDayOneCardIsNotRed` · pkg `shingocore/store` · run `-run '^TestV102_HopkinsvilleDayOneCardIsNotRed$'` · `shingo-core/store/migration_v102_posting_backfill_test.go:41` @ `e06b29b0` · tags `docker`
- code: STRENGTHEN (it ran no migration; moved to the card's package and renamed)
- assertion map: both assertions kept → `TestCMSPostingService_HistoryThatPredatesTheFeedIsHealthy` (`shingo-core/service/cms_transaction_service_test.go:136`). Added: with the same history unqueued (NULL) the card reads unhealthy with the never-queued finding, so the absence of that wording cannot pass by the wording changing
- mutation: `cms.PostingHealth` counts `posting_id = 0` as unposted · survivor red at `27f5fb2e`: `cms_transaction_service_test.go:174: the card reports the plant's history as unqueued work: "12 transactions has been recorded but never queued for posting ..."` (`data-model-attack-2026-11-19/build/lane-relocate/11-red-cms-health-counts-zero.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV102_BackfillsLegacyRowsWithZero`
- test: `TestV102_BackfillsLegacyRowsWithZero` · pkg `shingocore/store` · run `-run '^TestV102_BackfillsLegacyRowsWithZero$'` · `shingo-core/store/migration_v102_posting_backfill_test.go:108` @ `e06b29b0` · tags `docker`
- code: DEAD (v102's backfill of NULL to 0 goes with the chain; the 0 rows it wrote stay at the plants, and their reading is pinned)
- assertion map: posting_id 0 after v102 → nothing; `PostingHealth` leaves a 0 row out of unposted → `TestPostingHealth_ARowThatPredatesTheFeedIsNotUnposted` (`shingo-core/store/cms/postings_test.go:537`), with a fresh row beside it so the count is 1, not 0, and the sender's queue (`ListUnpostedOlderThan`) leaving the 0 row out too
- mutation: on `store/cms` at `27f5fb2e`, survivor red each time: the health count reads `posting_id IS NULL OR posting_id = 0` (`postings_test.go:555: unposted = 2, want 1`, `lane-relocate/11-red-cms-health-counts-zero.log`); the queue reads the same (`postings_test.go:566: the sender's queue = [1 2], want only the fresh row 2`, `lane-relocate/12-red-cms-queue-lists-zero.log`), both under `data-model-attack-2026-11-19/build/`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestV102_BackfillDoesNotClaimNewWork`
- test: `TestV102_BackfillDoesNotClaimNewWork` · pkg `shingocore/store` · run `-run '^TestV102_BackfillDoesNotClaimNewWork$'` · `shingo-core/store/migration_v102_posting_backfill_test.go:168` @ `e06b29b0` · tags `docker`
- code: DUP (of `TestPostingHealth_CountsUnpostedTransactions`; it ran no migration)
- assertion map: a fresh transaction counts as unposted → `TestPostingHealth_CountsUnpostedTransactions` (`shingo-core/store/cms/postings_test.go:498`, two fresh rows count 2); a fresh row arrives NULL → `TestTransactions_StoreroomAndRobotRoundTrip` (`:332`)
- mutation: the health count made to count nothing (`... WHERE posting_id IS NULL AND false`) · both red at `27f5fb2e`: old `migration_v102_posting_backfill_test.go:185: unposted_transaction_count = 0, want 1`; survivor `postings_test.go:513: unposted = 0, want 2` (`data-model-attack-2026-11-19/build/lane-relocate/28-dup-v102-new-work-both-arms.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV108_MovesTheCATIDToThePartAndLeavesTheGuardAlone`
- test: `TestV108_MovesTheCATIDToThePartAndLeavesTheGuardAlone` · pkg `shingocore/store` · run `-run '^TestV108_MovesTheCATIDToThePartAndLeavesTheGuardAlone$'` · `shingo-core/store/migration_v108_manifest_identity_test.go:53` @ `e06b29b0` · tags `docker`
- code: DEAD (it drives `store.RunManifestIdentityCorrection`, v108's body, which goes with `migrations.go`)
- assertion map: the line re-pointed at the payload code, its cat id moved to the part → nothing; the guard's derived value for a line linked to a part is the part's cat id → `TestPayloadCATIDs` (`shingo-core/store/payloads/catids_test.go:25`)
- mutation: none to run: the correction it calls is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV108_LeavesAKitAloneAndStillDerivesItsCATIDs`
- test: `TestV108_LeavesAKitAloneAndStillDerivesItsCATIDs` · pkg `shingocore/store` · run `-run '^TestV108_LeavesAKitAloneAndStillDerivesItsCATIDs$'` · `shingo-core/store/migration_v108_manifest_identity_test.go:96` @ `e06b29b0` · tags `docker`
- code: DEAD (v108's correction leaving a kit's lines)
- assertion map: the kit's lines not re-pointed → nothing; a line with no part behind it still derives its own value → `TestPayloadCATIDs_ReadsAnUnrepointedLine` (`shingo-core/store/payloads/catids_test.go:83`)
- mutation: none to run: the correction it calls is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV108_DoesNotRefuseItsOwnSeedDeletion`
- test: `TestV108_DoesNotRefuseItsOwnSeedDeletion` · pkg `shingocore/store` · run `-run '^TestV108_DoesNotRefuseItsOwnSeedDeletion$'` · `shingo-core/store/migration_v108_manifest_identity_test.go:138` @ `e06b29b0` · tags `docker`
- code: DEAD (v108's verify exempting its own seed deletion)
- assertion map: the correction runs over the seed row and a neighbour → nothing: the correction and its verify are deleted
- mutation: none to run: the correction it calls is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV108_RefusesWhenTheGuardWouldChange`
- test: `TestV108_RefusesWhenTheGuardWouldChange` · pkg `shingocore/store` · run `-run '^TestV108_RefusesWhenTheGuardWouldChange$'` · `shingo-core/store/migration_v108_manifest_identity_test.go:185` @ `e06b29b0` · tags `docker`
- code: DEAD (v108's verify refusing a changed derived set)
- assertion map: the transaction refused and left as it was → nothing
- mutation: none to run: the correction it calls is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV119_BackfillPromotesReasonFromMetadata`
- test: `TestV119_BackfillPromotesReasonFromMetadata` · pkg `shingocore/store` · run `-run '^TestV119_BackfillPromotesReasonFromMetadata$'` · `shingo-core/store/migration_v119_reason_test.go:37` @ `e06b29b0` · tags `docker`
- code: DEAD (v119's 7-day backfill of bin_uop_ledger.reason goes with the chain)
- assertion map: which rows carry the reason after the backfill → nothing
- mutation: none to run: the test deletes v119's `schema_migrations` row and re-opens; the squash deletes v119 and refuses a hole in 1..183
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV128_TickKeyOnCellPartEvents`
- test: `TestV128_TickKeyOnCellPartEvents` · pkg `shingocore/store` · run `-run '^TestV128_TickKeyOnCellPartEvents$'` · `shingo-core/store/migration_v128_test.go:34` @ `e06b29b0` · tags `docker`
- code: DEAD (the chain's end-state shape: the index present, the side table and a column gone; it asserts no row)
- assertion map: the unique index's runtime effect, a redelivered tick is one row → `TestProductionTick_SameTickTwiceIsOneRow` (`shingo-core/messaging/production_tick_docker_test.go:147`); the shape → the committed snapshot (`store/schema/schema.snapshot.sql`, compared by `TestSchemaSnapshotIsCurrent`)
- mutation: none to run: it reads the catalog, and the runtime survivor named is on the base, unchanged
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV128_ToleratesADuplicateTick`
- test: `TestV128_ToleratesADuplicateTick` · pkg `shingocore/store` · run `-run '^TestV128_ToleratesADuplicateTick$'` · `shingo-core/store/migration_v128_test.go:53` @ `e06b29b0` · tags `docker`
- code: DEAD (v128 collapsing duplicates before it builds the index)
- assertion map: a duplicate group collapsed to one row and the index built → nothing
- mutation: none to run: the test drops the index and re-runs v128, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV131_PileMirrorShape`
- test: `TestV131_PileMirrorShape` · pkg `shingocore/store` · run `-run '^TestV131_PileMirrorShape$'` · `shingo-core/store/migration_v131_test.go:38` @ `e06b29b0` · tags `docker`
- code: DEAD (the chain's end-state shape of lineside_buckets and the drain ledger; its runtime half moved)
- assertion map: the state CHECK refusing `inactive` → `TestLinesideBuckets_ThePileIsKeyedByItsSeatAndOneOfTwoStates` (`shingo-core/store/inventory/buckets_test.go:152`), now naming the constraint, with `active` and `stranded` landing at the seat; the key (core_node_name, payload_code, state) → the same test, a second row per seat and state refused by the key's name, and as the level upsert's conflict target `TestBucketLevel_OneNodeOneRowAcrossStations` and `TestBucketLevel_ActiveAndStrandedRowsAreIndependent` (`shingo-core/uop/bucket_level_test.go:156`, `:134`); the dropped columns → the committed snapshot
- mutation: both constraints dropped inside the survivor · red at `27f5fb2e`: `buckets_test.go:164: state inactive: <nil>, want the state CHECK's refusal`, `buckets_test.go:172: a second active row at one seat: <nil>, want the seat key's refusal` (`data-model-attack-2026-11-19/build/lane-relocate/23-red-buckets-constraints-dropped.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV131_TruncatesAndReshapesAPlantDatabase`
- test: `TestV131_TruncatesAndReshapesAPlantDatabase` · pkg `shingocore/store` · run `-run '^TestV131_TruncatesAndReshapesAPlantDatabase$'` · `shingo-core/store/migration_v131_test.go:61` @ `e06b29b0` · tags `docker`
- code: DEAD (v131 over the pre-v131 shape)
- assertion map: truncation, reshaping, dedup rows and episode closes → nothing
- mutation: none to run: the test rewinds the tables and re-runs v131, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLoaderMigration_FedDirectlyBackfillMatchesBlankInbound`
- test: `TestLoaderMigration_FedDirectlyBackfillMatchesBlankInbound` · pkg `shingocore/store` · run `-run '^TestLoaderMigration_FedDirectlyBackfillMatchesBlankInbound$'` · `shingo-core/store/migration_v136_fed_directly_test.go:19` @ `e06b29b0` · tags `docker`
- code: DEAD (v136's backfill of fed_directly)
- assertion map: fed_directly equals a blank inbound for loaders written before the column → nothing
- mutation: none to run: the test drops the column and re-runs v136, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV138_QualityHoldStatusBecomesFlagged`
- test: `TestV138_QualityHoldStatusBecomesFlagged` · pkg `shingocore/store` · run `-run '^TestV138_QualityHoldStatusBecomesFlagged$'` · `shingo-core/store/migration_v138_quality_hold_status_test.go:16` @ `e06b29b0` · tags `docker`
- code: DEAD (v138's rewrite of the retired status)
- assertion map: the old status flagged, other statuses and the containment marker untouched → nothing
- mutation: none to run: the test deletes v138's `schema_migrations` row and re-opens
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV142_VendorTimesReadAsSeconds`
- test: `TestV142_VendorTimesReadAsSeconds` · pkg `shingocore/store` · run `-run '^TestV142_VendorTimesReadAsSeconds$'` · `shingo-core/store/migration_v142_vendor_seconds_test.go:18` @ `e06b29b0` · tags `docker`
- code: DEAD (v142's correction of stamps stored in the wrong unit)
- assertion map: the wrong-unit row corrected, the others untouched, twice → nothing
- mutation: none to run: the test deletes v142's `schema_migrations` row and re-opens
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV144_ProcessStylesStationID`
- test: `TestV144_ProcessStylesStationID` · pkg `shingocore/store` · run `-run '^TestV144_ProcessStylesStationID$'` · `shingo-core/store/migration_v144_test.go:17` @ `e06b29b0` · tags `docker`
- code: DEAD (a row written before v144 reads NULL)
- assertion map: the pre-v144 row reads NULL → nothing: the live writer names the column (`store/plantclaims/plantclaims.go:156`)
- mutation: none to run: the test drops the column and re-runs v144, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV145_OrdersStationUnaware`
- test: `TestV145_OrdersStationUnaware` · pkg `shingocore/store` · run `-run '^TestV145_OrdersStationUnaware$'` · `shingo-core/store/migration_v145_test.go:15` @ `e06b29b0` · tags `docker`
- code: DEAD (an order written before v145 reads false)
- assertion map: the pre-v145 order reads station_unaware false → nothing: the one orders INSERT names the column (`store/orders/orders.go:258`) and `TestWriter_RoundTripsEveryFieldItWrites` (`shingo-core/store/orders/writer_roundtrip_test.go:54`) round-trips it; the default serves only rows from before the column
- mutation: none to run: the test drops the column and re-runs v145, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV146_OrdersProjectsTo`
- test: `TestV146_OrdersProjectsTo` · pkg `shingocore/store` · run `-run '^TestV146_OrdersProjectsTo$'` · `shingo-core/store/migration_v146_test.go:16` @ `e06b29b0` · tags `docker`
- code: DEAD (an order written before v146 reads blank)
- assertion map: the pre-v146 order projects to nobody → nothing: the INSERT names the column, round-tripped by `TestWriter_RoundTripsEveryFieldItWrites` (`shingo-core/store/orders/writer_roundtrip_test.go:54`)
- mutation: none to run: the test drops the column and re-runs v146, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV147_OrdersPlan`
- test: `TestV147_OrdersPlan` · pkg `shingocore/store` · run `-run '^TestV147_OrdersPlan$'` · `shingo-core/store/migration_v147_test.go:15` @ `e06b29b0` · tags `docker`
- code: DEAD (an order written before v147 reads no plan)
- assertion map: the pre-v147 order carries no plan → nothing: the INSERT names the column, round-tripped by `TestWriter_RoundTripsEveryFieldItWrites` (`shingo-core/store/orders/writer_roundtrip_test.go:54`)
- mutation: none to run: the test drops the column and re-runs v147, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV148_SourcingBecomesQueuedWithACause`
- test: `TestV148_SourcingBecomesQueuedWithACause` · pkg `shingocore/store` · run `-run '^TestV148_SourcingBecomesQueuedWithACause$'` · `shingo-core/store/migration_v148_test.go:16` @ `e06b29b0` · tags `docker`
- code: DEAD (v148's rewrite of sourcing orders)
- assertion map: queued with a cause, history untouched, twice → nothing
- mutation: none to run: the test deletes v148's `schema_migrations` row and re-opens
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_LinesideReportCarriesNoCarrierColumns`
- test: `TestMigrate_LinesideReportCarriesNoCarrierColumns` · pkg `shingocore/store` · run `-run '^TestMigrate_LinesideReportCarriesNoCarrierColumns$'` · `shingo-core/store/migration_v149_test.go:18` @ `e06b29b0` · tags `docker`
- code: DEAD (the chain's end-state shape of edge_lineside_reports, guarding a re-add on boot that the squash's removal of the per-boot replay takes away)
- assertion map: the seat and reported_at present → `TestUpsertEdgeLinesideReport_LatestWins` (`shingo-core/store/edge_lineside_reports_docker_test.go:60`), which reads all four back through the upsert; the six absent columns → the committed snapshot
- mutation: none to run: it reads the catalog, and the survivor named is on the base, unchanged
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV173_AnOrdersCartsBecomeRowsPerLift`
- test: `TestV173_AnOrdersCartsBecomeRowsPerLift` · pkg `shingocore/store` · run `-run '^TestV173_AnOrdersCartsBecomeRowsPerLift$'` · `shingo-core/store/migration_v173_test.go:49` @ `e06b29b0` · tags `docker`
- code: DEAD (v173 and v174's conversion of orders.bin_id to rows per lift, its census and deferral, go with `order_carts_migration.go`)
- assertion map: the rows per case, the census lines, v174 deferred then completed → nothing; the writers' cart rows are pinned by the order-carts pins (`shingo-core/store/order_carts_pins_docker_test.go`, `shingo-core/engine/order_carts_pins_docker_test.go`)
- mutation: none to run: the test ages the tables and re-runs v173, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLoaderMigration_V176_EveryLoaderKeepsTheClear`
- test: `TestLoaderMigration_V176_EveryLoaderKeepsTheClear` · pkg `shingocore/store` · run `-run '^TestLoaderMigration_V176_EveryLoaderKeepsTheClear$'` · `shingo-core/store/migration_v176_no_clear_partials_test.go:20` @ `e06b29b0` · tags `docker`
- code: DEAD (v176's column over loaders written before it)
- assertion map: every older loader reads no_clear_partials false → nothing
- mutation: none to run: the test drops the column and re-runs v176, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_V177_DepthOnlyInLanes`
- test: `TestMigrate_V177_DepthOnlyInLanes` · pkg `shingocore/store` · run `-run '^TestMigrate_V177_DepthOnlyInLanes$'` · `shingo-core/store/migration_v177_depth_only_in_lanes_test.go:21` @ `e06b29b0` · tags `docker`
- code: DEAD (v177's clearing of depths a removed lane left behind)
- assertion map: the depth per case, twice → nothing; the rule the node writes hold is pinned by the node writers' tests
- mutation: none to run: the test deletes v177's `schema_migrations` row and re-opens
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLoaderMigration_V178_EveryLoaderPicksNoEdge`
- test: `TestLoaderMigration_V178_EveryLoaderPicksNoEdge` · pkg `shingocore/store` · run `-run '^TestLoaderMigration_V178_EveryLoaderPicksNoEdge$'` · `shingo-core/store/migration_v178_edge_station_uid_test.go:20` @ `e06b29b0` · tags `docker`
- code: DEAD (v178's column over loaders written before it)
- assertion map: every older loader reads a blank edge_station_uid → nothing
- mutation: none to run: the test drops the column and re-runs v178, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestBlockRecordMigration_V179_OldOrdersStayNullAndTheSeedLiftsAtItsLoad`
- test: `TestBlockRecordMigration_V179_OldOrdersStayNullAndTheSeedLiftsAtItsLoad` · pkg `shingocore/store` · run `-run '^TestBlockRecordMigration_V179_OldOrdersStayNullAndTheSeedLiftsAtItsLoad$'` · `shingo-core/store/migration_v179_block_record_test.go:23` @ `e06b29b0` · tags `docker`
- code: DEAD (v179 over orders and sequences written before it; its runtime half moved)
- assertion map: an older order reads NULL, and the name rule's fill of the other sequences → nothing; an order born now reads `{}`, empty and not NULL → `TestWriter_BornByTheColumnDefaults` (`shingo-core/store/orders/writer_roundtrip_test.go:283`); the seed lifts at 2 and the CHECK refuses 4 and -1 → `TestLoadSequences_TheSeedLiftsAtItsLoadAndTheCheckHoldsTheIndex` (`shingo-core/store/payloads/load_sequences_test.go:98`), read through `GetLoadSequence`, the refusals now naming the constraint and a legal 3 landing
- mutation: inside the survivors at `27f5fb2e`, red each time: block_actions' DEFAULT dropped (`writer_roundtrip_test.go:301: an order born now reads BlockActions map[], want empty and not nil`, `lane-relocate/24-red-orders-defaults-changed.log`); the CHECK dropped and the seed moved to 1 (`load_sequences_test.go:114`, `:120` twice, `lane-relocate/22-red-loadseq-check-dropped-seed-moved.log`), both under `data-model-attack-2026-11-19/build/`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBlockRecord_TheCreateReplacesAndTheAppendMerges`
- test: `TestBlockRecord_TheCreateReplacesAndTheAppendMerges` · pkg `shingocore/store` · run `-run '^TestBlockRecord_TheCreateReplacesAndTheAppendMerges$'` · `shingo-core/store/migration_v179_block_record_test.go:87` @ `e06b29b0` · tags `docker`
- code: STALE (it ran no migration; moved to the fleet's-yes writers' file and renamed)
- assertion map: every assertion kept → `TestBlockRecord_TheYesReplacesAndTheAppendMerges` (`shingo-core/store/handover_id_write_pins_docker_test.go:73`)
- mutation: at `27f5fb2e`, survivor red each time: `ClaimAppend` replaces instead of merging (`handover_id_write_pins_docker_test.go:108: after the append (owed true) the record is map[V-live-b3:dropoff V-live-b4:], want the create's two and the segment's two`, `lane-relocate/15-red-claimappend-replaces.log`); `FleetYesTx` records nothing (`:98: after the create the record is map[], want the two blocks it sent`, `lane-relocate/16-red-fleetyes-records-nothing.log`), both under `data-model-attack-2026-11-19/build/`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCarrierKeysMigration_V180_EveryFamilyStartsBlank`
- test: `TestCarrierKeysMigration_V180_EveryFamilyStartsBlank` · pkg `shingocore/store` · run `-run '^TestCarrierKeysMigration_V180_EveryFamilyStartsBlank$'` · `shingo-core/store/migration_v180_carrier_keys_test.go:32` @ `e06b29b0` · tags `docker`
- code: DEAD (v180's columns over families that existed)
- assertion map: an older family reads both keys blank → nothing; a family made now reads blank keys → `TestCarrierFamilyKeys_GoWithTheFamily` (`shingo-core/store/bins/bins_test.go:886`), the type made again under the same code
- mutation: none to run: the test drops the columns and re-runs v180, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCarrierFamilyKeys_SetReadsBackOnEveryTypeOfTheFamily`
- test: `TestCarrierFamilyKeys_SetReadsBackOnEveryTypeOfTheFamily` · pkg `shingocore/store` · run `-run '^TestCarrierFamilyKeys_SetReadsBackOnEveryTypeOfTheFamily$'` · `shingo-core/store/migration_v180_carrier_keys_test.go:61` @ `e06b29b0` · tags `docker`
- code: STALE (it ran no migration; moved under the same name to `store/bins`, the package that owns the functions)
- assertion map: every assertion kept → `TestCarrierFamilyKeys_SetReadsBackOnEveryTypeOfTheFamily` (`shingo-core/store/bins/bins_test.go:858`), calling `bins.CreateType`, `ListFamilies` and `SetFamilyKeys`, which the store's wrappers (`store/bin_types.go`) call one to one
- mutation: `bins.SetFamilyKeys` misses a gone family (`n == 0` → `n < 0`) · survivor red at `27f5fb2e`: `bins_test.go:877: setting a family that does not exist: <nil>, want ErrNoSuchFamily` (`data-model-attack-2026-11-19/build/lane-relocate/13-red-bins-setkeys-no-such-family.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCarrierFamilyKeys_GoWithTheFamily`
- test: `TestCarrierFamilyKeys_GoWithTheFamily` · pkg `shingocore/store` · run `-run '^TestCarrierFamilyKeys_GoWithTheFamily$'` · `shingo-core/store/migration_v180_carrier_keys_test.go:88` @ `e06b29b0` · tags `docker`
- code: STALE (it ran no migration; moved under the same name to `store/bins`)
- assertion map: every assertion kept → `TestCarrierFamilyKeys_GoWithTheFamily` (`shingo-core/store/bins/bins_test.go:886`)
- mutation: `bins.DeleteType` and `bins.SetTypeFamily` keep the emptied family (`AND false`) · survivor red at `27f5fb2e`: `bins_test.go:905`, `:909`, `:918` (`data-model-attack-2026-11-19/build/lane-relocate/14-red-bins-family-outlives-its-types.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOrderMigration_V181_EveryOrderStartsAtOne`
- test: `TestOrderMigration_V181_EveryOrderStartsAtOne` · pkg `shingocore/store` · run `-run '^TestOrderMigration_V181_EveryOrderStartsAtOne$'` · `shingo-core/store/migration_v181_order_version_test.go:19` @ `e06b29b0` · tags `docker`
- code: DEAD (v181's column over orders written before it; its runtime half moved)
- assertion map: older orders read version 1 → nothing; an order born now reads 1, the column's DEFAULT, since Create does not name it → `TestWriter_BornByTheColumnDefaults` (`shingo-core/store/orders/writer_roundtrip_test.go:283`)
- mutation: version's DEFAULT set to 2 inside the survivor · red at `27f5fb2e`: `writer_roundtrip_test.go:295: an order born now reads version 2, want 1` (`data-model-attack-2026-11-19/build/lane-relocate/24-red-orders-defaults-changed.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOrderMigration_V182_NoOrderIsAsking`
- test: `TestOrderMigration_V182_NoOrderIsAsking` · pkg `shingocore/store` · run `-run '^TestOrderMigration_V182_NoOrderIsAsking$'` · `shingo-core/store/migration_v182_order_ask_test.go:20` @ `e06b29b0` · tags `docker`
- code: DEAD (v182's column over orders written before it; its runtime half moved)
- assertion map: older orders read a blank ask → nothing; an order born now reads blank, and reads back a written ask → `TestWriter_BornByTheColumnDefaults` (`shingo-core/store/orders/writer_roundtrip_test.go:283`)
- mutation: the ask's DEFAULT set to `sg-born` inside the survivor · red at `27f5fb2e`: `writer_roundtrip_test.go:298: an order born now reads ask "sg-born", want blank` (`data-model-attack-2026-11-19/build/lane-relocate/24-red-orders-defaults-changed.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOrderMigration_V183_TheRuleRefusesANewBreakAndKeepsTheOldRows`
- test: `TestOrderMigration_V183_TheRuleRefusesANewBreakAndKeepsTheOldRows` · pkg `shingocore/store` · run `-run '^TestOrderMigration_V183_TheRuleRefusesANewBreakAndKeepsTheOldRows$'` · `shingo-core/store/migration_v183_dispatched_names_its_job_test.go:23` @ `e06b29b0` · tags `docker`
- code: DEAD (v183 adding the rule NOT VALID over rows already breaking it; its runtime half moved)
- assertion map: the old row kept and the rule present after v183 → nothing (such rows stay at the plants; `TestListTrackedVendorOrderIDs` holds one by dropping the rule); a new vendorless `dispatched` write refused by the rule's name, and one naming its job landing → `TestOrders_ADispatchedRowNamesItsJob` (`shingo-core/store/orders/orders_test.go:271`), which also reads the landed row back
- mutation: the rule dropped inside the survivor · red at `27f5fb2e`: ``orders_test.go:284: a vendorless `dispatched` write = <nil>, want the rule's refusal`` (`data-model-attack-2026-11-19/build/lane-relocate/25-red-orders-rule-dropped.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_PendingRestocksRetired`
- test: `TestMigrate_PendingRestocksRetired` · pkg `shingocore/store` · run `-run '^TestMigrate_PendingRestocksRetired$'` · `shingo-core/store/migrations_retire_test.go:211` @ `e06b29b0` · tags `docker`
- code: DEAD (v70's drop, read as the chain's end state)
- assertion map: pending_restocks absent → the committed snapshot
- mutation: none to run: it reads the catalog
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_CorrectionsRetired`
- test: `TestMigrate_CorrectionsRetired` · pkg `shingocore/store` · run `-run '^TestMigrate_CorrectionsRetired$'` · `shingo-core/store/migrations_retire_test.go:227` @ `e06b29b0` · tags `docker`
- code: DEAD (v104's drop surviving a second pass of the replaying baseline, which the squash removes)
- assertion map: corrections absent, and absent after a re-migrate → the committed snapshot; the second pass it guarded goes with the per-boot replay
- mutation: none to run: it calls `MigrateForTest` for the replay the squash removes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_RetiredTableNotResurrected`
- test: `TestMigrate_RetiredTableNotResurrected` · pkg `shingocore/store` · run `-run '^TestMigrate_RetiredTableNotResurrected$'` · `shingo-core/store/migrations_retire_test.go:245` @ `e06b29b0` · tags `docker`
- code: DEAD (the self-heal dropping a stray retired table)
- assertion map: a stray pending_restocks dropped by a migration pass → nothing: the pass is gone
- mutation: none to run: it calls `MigrateForTest` for the self-heal the squash removes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestRetireReshuffleRestore_CancelsStray`
- test: `TestRetireReshuffleRestore_CancelsStray` · pkg `shingocore/store` · run `-run '^TestRetireReshuffleRestore_CancelsStray$'` · `shingo-core/store/migrations_retire_test.go:261` @ `e06b29b0` · tags `docker`
- code: STRENGTHEN (it ran no migration; moved to the terminal chokepoint's file and renamed)
- assertion map: every assertion kept → `TestRetireReshuffleRestoreOrders_CancelsAStrayAndItsChild` (`shingo-core/store/orders_terminalize_test.go:183`). Added: the child read back as cancelled (the old test read the parent only). The stations told: `TestStatusTellPin_RowsPerTypedWriter/RetireReshuffleRestoreOrders` (`shingo-core/engine/status_tell_pin_test.go:571`)
- mutation: the sweep skips every child (`if true || protocol.IsTerminal(c.Status)`) · survivor red at `27f5fb2e`: `orders_terminalize_test.go:198: cancelled = 1, want 2 (parent + child)` (`data-model-attack-2026-11-19/build/lane-relocate/17-red-retire-skips-children.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestRetireReshuffleRestore_NoOpClean`
- test: `TestRetireReshuffleRestore_NoOpClean` · pkg `shingocore/store` · run `-run '^TestRetireReshuffleRestore_NoOpClean$'` · `shingo-core/store/migrations_retire_test.go:295` @ `e06b29b0` · tags `docker`
- code: STRENGTHEN (it ran no migration; moved and renamed)
- assertion map: the count kept → `TestRetireReshuffleRestoreOrders_LeavesACleanDatabaseAlone` (`shingo-core/store/orders_terminalize_test.go:215`). Added: the live order beside it read back at its status
- mutation: the sweep selects every other order type (`order_type<>$1`) · survivor red at `27f5fb2e`: `orders_terminalize_test.go:222: cancelled = 1 on a clean DB, want 0` (`data-model-attack-2026-11-19/build/lane-relocate/18-red-retire-wrong-type.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_NoMigrationOscillatesOnEveryBoot`
- test: `TestMigrate_NoMigrationOscillatesOnEveryBoot` · pkg `shingocore/store` · run `-run '^TestMigrate_NoMigrationOscillatesOnEveryBoot$'` · `shingo-core/store/migrations_retire_test.go:332` @ `e06b29b0` · tags `docker`
- code: DEAD (the self-heal's verify set over a migrated database; the squash removes the per-boot self-heal)
- assertion map: no migration fails its post-condition on a second pass → nothing: the post-tip migrations' Verify and the boot's drift report replace it
- mutation: none to run: `MigrationsFailingTheirPostCondition` walks the chain the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_StageTwoProduces`
- test: `TestMigrate_StageTwoProduces` · pkg `shingocore/store` · run `-run '^TestMigrate_StageTwoProduces$'` · `shingo-core/store/migrations_stage_two_test.go:17` @ `e06b29b0` · tags `docker`
- code: DEAD (v168's UPDATE and its self-heal on the next boot)
- assertion map: a stage 2 the store wrote consume made produce, partials and push off, by a re-migrate → nothing; the live door makes stage 2 produce → `TestCreateTwoStage_LinksStagesWithNoPlacement` (`shingo-core/service/loader_two_stage_docker_test.go:52`), and a produce loader refuses auto push at the door → `TestCreateLoader_TakesUnloaderSettingsAtCreate` (`:170`). A stage 2 written consume is no longer put right at boot; every binary from v168 on writes it produce
- mutation: none to run: it calls `MigrateForTest` for the self-heal the squash removes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_Kanbans_ThePivot`
- test: `TestMigrate_Kanbans_ThePivot` · pkg `shingocore/store` · run `-run '^TestMigrate_Kanbans_ThePivot$'` · `shingo-core/store/kanban_migration_docker_test.go:70` @ `e06b29b0` · tags `docker`
- code: DEAD (v169's pivot of node properties into kanbans and its census go with `kanban_migration.go`)
- assertion map: the census lines, each property's column, a second pass changing nothing → nothing
- mutation: none to run: the test ages the schema and re-runs v169, which the squash deletes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_V171_TheEpisodeKindIsKanban`
- test: `TestMigrate_V171_TheEpisodeKindIsKanban` · pkg `shingocore/store` · run `-run '^TestMigrate_V171_TheEpisodeKindIsKanban$'` · `shingo-core/store/kanban_migration_docker_test.go:244` @ `e06b29b0` · tags `docker`
- code: DEAD (v171's rewrite of the episode kind)
- assertion map: old-word rows read kanban, others untouched, twice → nothing
- mutation: none to run: the test deletes v171's `schema_migrations` row and re-migrates
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_V172_TheFamilies`
- test: `TestMigrate_V172_TheFamilies` · pkg `shingocore/store` · run `-run '^TestMigrate_V172_TheFamilies$'` · `shingo-core/store/kanban_migration_docker_test.go:281` @ `e06b29b0` · tags `docker`
- code: DEAD (v172's grouping of the types that predated families, and its census, go with `kanban_family_migration.go`; its runtime half moved)
- assertion map: the footprint families, the marker's, the code collision and the episode keys of the older types → nothing; a type inserted after with none stated takes a family of one coded by its code (the `bin_types_family_of_one` trigger) → `TestCreateType_ATypeWithNoFamilyTakesAFamilyOfOne` (`shingo-core/store/bins/bins_test.go:796`), which also pins the trigger's other branches: a bare marker takes its carrier's family, a code that names a family makes its own
- mutation: inside the survivor at `27f5fb2e`, red each time: the trigger dropped (`bins_test.go:819: insert type FAM-PLAIN: ERROR: null value in column "family_id" ...`, `lane-relocate/26-red-bintypes-trigger-dropped.log`); the collision branch removed (`bins_test.go:848: a type coded as an existing family is of family 3 (FAM-TAKEN) ...`, `lane-relocate/27-red-bintypes-collision-branch-removed.log`), both under `data-model-attack-2026-11-19/build/`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_V172_FamiliesAndThePool`
- test: `TestMigrate_V172_FamiliesAndThePool` · pkg `shingocore/store` · run `-run '^TestMigrate_V172_FamiliesAndThePool$'` · `shingo-core/store/kanban_family_migration_docker_test.go:34` @ `e06b29b0` · tags `docker`
- code: DEAD (v172 over the pre-family shape, and its census; its runtime half moved)
- assertion map: the families of the older types, the open episode's key, the census's near-footprint line → nothing; a type inserted with none stated takes a family of one, in the insert → `TestCreateType_ATypeWithNoFamilyTakesAFamilyOfOne` (`shingo-core/store/bins/bins_test.go:796`)
- mutation: as `TestMigrate_V172_TheFamilies`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRecordCount_NoCursorMeansNoFence`
- test: `TestRecordCount_NoCursorMeansNoFence` · pkg `shingocore/service` · run `-run '^TestRecordCount_NoCursorMeansNoFence$'` · `shingo-core/service/record_count_fence_test.go:86` @ `d2686a1d` · tags `docker`
- code: STALE
- assertion map: renamed `TestRecordCount_NoCursorFencesAtTheStart` (`shingo-core/service/record_count_fence_test.go`): one adjustment (kept); with no cursor in the generation the addressed station's copy is fenced at net 0, seq 0 for that station, and the count's `FenceFor` it gives the same (nil/nil/"" -> 0/0/the station). Flipped by the info-flow build's C6 ruling: every count Core states carries a fence per addressed station, at that station's own cursor, not "exactly one cursor, else none".
- mutation: `cursorFences` put back on the base's rule (fence only when exactly one station has a cursor, naming it; else none) · renamed test red: `record_count_fence_test.go:110: fence = {<nil>, <nil>, ""}, want {0, 0, "stn-test"}`, `--- FAIL: TestRecordCount_NoCursorFencesAtTheStart`
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRecordCount_TwoCountingStationsMeansNoFence`
- test: `TestRecordCount_TwoCountingStationsMeansNoFence` · pkg `shingocore/service` · run `-run '^TestRecordCount_TwoCountingStationsMeansNoFence$'` · `shingo-core/service/record_count_fence_test.go:118` @ `d2686a1d` · tags `docker`
- code: STALE
- assertion map: renamed `TestRecordCount_TwoCountingStationsEachIsFencedAtItsOwn` (`shingo-core/service/record_count_fence_test.go`): one adjustment, to the station claiming the seat (kept); it is fenced at that station's own cursor, never the other counting station's (no fence -> -3/1/the claiming station), and `FenceFor` the other station gives that station's own cursor. Flipped by C6, as the row above.
- mutation: as the row above · renamed test red: `record_count_fence_test.go:154: fence = {<nil>, <nil>, ""}, want {-3, 1, "stn-test"}`, `--- FAIL: TestRecordCount_TwoCountingStationsEachIsFencedAtItsOwn`
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiConfig_UpdateStationID`
- test: `TestApiConfig_UpdateStationID` · pkg `shingoedge/www` · run `-run '^TestApiConfig_UpdateStationID$'` · `shingo-edge/www/handlers_api_config_test.go:736` @ `d2686a1d` · tags `none`
- code: DEAD (E1's legacy `station_id` carry goes with the Station UID field: the Configuration page no longer sets the uid, so the door writes neither id)
- assertion map: a Station section carrying only the legacy `station_id` is saved → nothing (the key is not read); a section carrying a `station_uid` other than the running one is refused, the running one or none accepted → `TestPinEdgeConfig_StationID` (`shingo-edge/www/handlers_config_pins_test.go:367`)
- mutation: in the survivor, `applyStation`'s refusal never fires (`*s.StationUID == "never-posted"`): `--- FAIL: TestPinEdgeConfig_StationID/a_different_uid_is_refused`, `--- FAIL: TestPinEdgeConfig_StationID/a_blank_uid_is_refused`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `handlers_config_pins_test.go`'s Station UID block, which named it, is rewritten
- verified at: the commit that adds this row

### DEAD — `TestConfigPage_LegacyStationIDCarried`
- test: `TestConfigPage_LegacyStationIDCarried` · pkg `shingoedge/www` · run `-run '^TestConfigPage_LegacyStationIDCarried$'` · `shingo-edge/www/config_page_render_test.go:153` @ `d2686a1d` · tags `none`
- code: DEAD (the page's `data-legacy-station-id` carry goes with the Station UID field)
- assertion map: a legacy-only Edge's id in the page data, an Edge with a uid carrying none → nothing; the uid is rendered as text and as no field the page could post → `TestConfigPage_StationUIDIsText` (`shingo-edge/www/config_page_render_test.go:153`)
- mutation: not run (the carry it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestPinEdgeConfig_LegacyOnlyStationSaves`
- test: `TestPinEdgeConfig_LegacyOnlyStationSaves` · pkg `shingoedge/www` · run `-run '^TestPinEdgeConfig_LegacyOnlyStationSaves$'` · `shingo-edge/www/handlers_config_pins_test.go:1100` @ `d2686a1d` · tags `none`
- code: DEAD (E1's legacy carry, as `TestApiConfig_UpdateStationID`'s row)
- assertion map: a legacy-only Edge's timezone save with its `station_id` carried → nothing; a Station section with no `station_uid` saves its timezone and auto-confirm and leaves the uid → `TestPinEdgeConfig_StationID` `no_uid_is_accepted` (`shingo-edge/www/handlers_config_pins_test.go:367`)
- mutation: not run (the carry it pinned is deleted, not weakened)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCoreSyncService_StartupReconcileCallsAllHooks`
- test: `TestCoreSyncService_StartupReconcileCallsAllHooks` · pkg `shingoedge/engine` · run `-run '^TestCoreSyncService_StartupReconcileCallsAllHooks$'` · `shingo-edge/engine/engine_db_test.go:388` @ `d2686a1d` · tags `none`
- code: STALE (the behaviour it pinned was changed by ruling: StartupReconcile asks for no node list or catalog)
- assertion map: node-sync and catalog-sync hooks called once each → called 0 times each; the send-function error from the order status request → unchanged. Same fixture, renamed for what it now holds: `TestCoreSyncService_StartupReconcileAsksOnlyForOrders` (`shingo-edge/engine/engine_db_test.go`)
- mutation: the renamed test fails against the base's StartupReconcile (1/1 asks, want 0/0)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestSubProcessIDsRoundTrip`
- test: `TestSubProcessIDsRoundTrip` · pkg `shingocore/store/heartbeat` · run `-run '^TestSubProcessIDsRoundTrip$'` · `shingo-core/store/heartbeat/cellconfig_test.go:12` @ `d2686a1d` · tags `none`
- code: DEAD (the JSONB encoding of cell_config.sub_process_ids; v189 drops the table and the encoder with it)
- assertion map: nil/empty/one/many round-trip through `marshalIDs`/`unmarshalIDs` → nothing: no cell is stored, so no sub-process list is encoded
- mutation: none to run: the functions it calls are deleted with the table
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestUnmarshalIDsLenientInputs`
- test: `TestUnmarshalIDsLenientInputs` · pkg `shingocore/store/heartbeat` · run `-run '^TestUnmarshalIDsLenientInputs$'` · `shingo-core/store/heartbeat/cellconfig_test.go:44` @ `d2686a1d` · tags `none`
- code: DEAD (as `TestSubProcessIDsRoundTrip`: the decoder of a dropped column)
- assertion map: "", "null", "[]" decode to an empty slice → nothing
- mutation: none to run: `unmarshalIDs` is deleted with the table
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCoverage_CellConfig`
- test: `TestCoverage_CellConfig` · pkg `shingocore/store/heartbeat` · run `-run '^TestCoverage_CellConfig$'` · `shingo-core/store/heartbeat/cellconfig_docker_test.go:17` @ `d2686a1d` · tags `docker`
- code: DEAD (cell_config's CRUD; v189 drops the table and its functions)
- assertion map: list/upsert/get/update/delete of a cell_config row → nothing; the process-picker half (`DistinctProcesses`: one row per ticking process, most ticks first, its style) → nothing: `DistinctProcesses` and `GET /api/cells/processes`, the picker's endpoint, were deleted before merge (no Go, JS, template, sim or script reader), and `TestDistinctProcesses_RanksAStationsTickingProcesses`, which had carried it, went with them
- mutation: none to run: the code under both halves is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestProcessPickerAndFootprint_OverFixture`
- test: `TestProcessPickerAndFootprint_OverFixture` · pkg `shingocore/store/heartbeat` · run `-run '^TestProcessPickerAndFootprint_OverFixture$'` · `shingo-core/store/heartbeat/processes_docker_test.go:23` @ `d2686a1d` · tags `docker`
- code: DEAD for its picker half (`DistinctProcesses` and `GET /api/cells/processes` deleted: no reader); its Footprint half is kept and the test renamed for what it still pins
- assertion map: the picker's two options (process, ticks, style, last seen, most ticks first) → nothing (code deleted); `ProcessesManaged` = 3 distinct (cell, process) pairs over the same fixture → `TestFootprint_ProcessesManagedOverFixture`, unchanged
- mutation: none to run for the picker half; the Footprint half's assertion is carried whole
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestOnCoreAck_AQuietAckReadsOnePlusTwoPerProcess`
- test: `TestOnCoreAck_AQuietAckReadsOnePlusTwoPerProcess` · pkg `shingoedge/engine` · run `-run '^TestOnCoreAck_AQuietAckReadsOnePlusTwoPerProcess$'` · `shingo-edge/engine/feeds_claims_test.go:99` @ `ebdabedf` · tags `none`
- code: STALE (pin 9: the behaviour it pinned was changed by ruling D1, the owned map's cached digests)
- assertion map: a quiet ack reads exactly 1 + 2P statements, 0 writes, sends no report (P = 1, 3, 6) → a quiet heartbeat's quote and a quiet ack run 0 statements, build no family and send nothing, from a Core that speaks the owned map and from an older one, at the same P and fixture: `TestOnCoreAck_AQuietAckRunsNoStatementAndNoHash` (`shingo-edge/engine/owned_test.go`); 0 hashes by that and `TestOwned_EveryOwnedDigestIsInABuildOrASend`
- mutation: the new pin fails with the claims family rebuilt on every ack (4 statements and a build per family at P=1)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `PREDICTIONS.md` row 9 names it (a working doc, outside the repo)
- verified at: the commit that adds this row

### STALE — `TestClaimSendDue_GuardAndFlag`
- test: `TestClaimSendDue_GuardAndFlag` · pkg `shingoedge/engine` · run `-run '^TestClaimSendDue_GuardAndFlag$'` · `shingo-edge/engine/feeds_claims_test.go:53` @ `ebdabedf` · tags `none`
- code: STALE (`ClaimSendDue` and `ClaimsSettled` are gone; the claims keys go through `sendDue` and the family's `settleOwned`)
- assertion map: the same steps, digests and flag texts, through `sendDue(claimsGuardKey(p), …)` and `settleOwned` with P2 pending → `TestOwned_ClaimsGuardAndFlag` (`shingo-edge/engine/owned_test.go`)
- mutation: unchanged assertions; a guard that does not hold a repeat fails step 1 as before
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestReconcileClaims_RepublishesWhatDiffers`
- test: `TestReconcileClaims_RepublishesWhatDiffers` · pkg `shingoedge/messaging` · run `-run '^TestReconcileClaims_RepublishesWhatDiffers$'` · `shingo-edge/messaging/plant_claims_reconcile_test.go:91` @ `ebdabedf` · tags `none`
- code: FOLD (`ReconcileClaims` is gone: the compare is the engine's owned map, the read and send the publisher's `ClaimsMembers` and `SendClaims`)
- assertion map: same fixture (SAME, STALE, MISSING, BARE; Core holding SAME, STALE, BARE, GONE) and the same published set `BARE:0 GONE:0 MISSING:1 STALE:1`, from the owned map and from an older Core's Claims → `TestAnswerOwned_ClaimsRepublishesWhatDiffers` (`shingo-edge/engine/owned_test.go`); the empty report for a bare or gone name → `TestSendClaims_TheReportOrTheEmptyOne` (`shingo-edge/messaging/plant_claims_reconcile_test.go`)
- mutation: not run against the fold
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestReconcileClaims_GuardHoldsARepeat`
- test: `TestReconcileClaims_GuardHoldsARepeat` · pkg `shingoedge/messaging` · run `-run '^TestReconcileClaims_GuardHoldsARepeat$'` · `shingo-edge/messaging/plant_claims_reconcile_test.go:120` @ `ebdabedf` · tags `none`
- code: FOLD (`ReconcileClaims` is gone; the guard is the engine's real one, not a fake)
- assertion map: the same differing answer twice publishes each process once → the second half of `TestAnswerOwned_ClaimsRepublishesWhatDiffers` (`shingo-edge/engine/owned_test.go`)
- mutation: not run against the fold
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestReconcileClaims_FailedReadPublishesNothing`
- test: `TestReconcileClaims_FailedReadPublishesNothing` · pkg `shingoedge/messaging` · run `-run '^TestReconcileClaims_FailedReadPublishesNothing$'` · `shingo-edge/messaging/plant_claims_reconcile_test.go:137` @ `ebdabedf` · tags `none`
- code: FOLD (`ReconcileClaims` is gone)
- assertion map: a process list that cannot be read publishes nothing, not even the empty reports, and settles nothing → `TestAnswerOwned_AFailedReadPublishesNothing` (`shingo-edge/engine/owned_test.go`, the family never read and read before) and `TestClaimsMembers_AFailedListReadKnowsNothing` (`shingo-edge/messaging/plant_claims_reconcile_test.go`)
- mutation: not run against the fold
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestFeedScopes_CoverAllFeeds`
- test: `TestFeedScopes_CoverAllFeeds` · pkg `shingocore/messaging` · run `-run '^TestFeedScopes_CoverAllFeeds$'` · `shingo-core/messaging/feeds_test.go:320` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: renamed `TestCoreFeeds_EveryFeedHasARow` (`shingo-core/messaging/feeds_test.go`) when Core's three lists of a feed's facts (`feedScopes`, the build switch, the send switch) became one row per feed (`coreFeeds`): every feed key has a row and none names a key protocol does not list (kept, now as one row per key in `protocol.AllFeeds`' order); every ask subject is in `CoreInboundSubjects` (kept). The lifetime-or-noMemo check is gone with `noMemo` (a zero ttl is never memoised; the lifetimes are pinned by `TestFeedMemo_ScopeAndTTLCharacterised`). Added: every row has a build, a carrier and a send.
- mutation: the sourcing row without its send · rewritten red: `go test -count=1 -tags lockcheck -run 'TestCoreFeeds_' ./messaging/` → `feeds_test.go:337: sourcing: build set true, send set false, carrier "sourcing.state"; want all three`, `--- FAIL: TestCoreFeeds_EveryFeedHasARow`
- coverage Δ: not measured for this row (the same table is read under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRevision_IsAFunctionOfTheRowsOnly`
- test: `TestRevision_IsAFunctionOfTheRowsOnly` · pkg `shingocore/store/scene` · run `-run '^TestRevision_IsAFunctionOfTheRowsOnly$'` · `shingo-core/store/scene/revision_test.go:13` @ `d2686a1d` · tags `none`
- code: STALE
- assertion map: renamed `TestRevision_IsAFunctionOfTheContentOnly` (`shingo-core/store/scene/revision_test.go`) when the scene revision became a hash of what the rows say instead of each row's (id, synced_at): read order does not matter, a hex SHA-256, an unchanged scene keeps its revision, a row replaced with the count kept is a new scene, a point and an edge do not collide (kept, over content); a re-synced point (synced_at bumped, nothing else) is now the same scene, not a new one (flipped: the build's C4 ruling, one geometry send per Edge at upgrade). Added: a point moved a millimetre, handles at (0,0) against none, and the same text cut into different fields are each a new scene.
- mutation: the revision over (id, synced_at), as at `d2686a1d` · rewritten red: `go test -count=1 -run 'TestRevision_' ./store/scene/` → `revision_test.go:41: the same scene synced again has a new revision …`, `revision_test.go:48: a moved point left the revision unchanged`, `revision_test.go:60: handles at (0,0) hash like no handles`, `revision_test.go:72: two points that cut the same text into different fields hash alike`, `--- FAIL: TestRevision_IsAFunctionOfTheContentOnly`
- coverage Δ: not measured for this row (the same function runs under the new name)
- citations rewritten: `TestNodeFeed_TheSameSceneReSyncedIsNotSentAgain`'s header
- verified at: the commit that adds this row

### STRENGTHEN — `TestPayloadsChanged_DropsTheMemos`
- test: `TestPayloadsChanged_DropsTheMemos` · pkg `shingocore/messaging` · run `-run '^TestPayloadsChanged_DropsTheMemos$'` · `shingo-core/messaging/node_feed_test.go:351` @ `d2686a1d` · tags `docker`
- code: STRENGTHEN
- assertion map: renamed `TestFeedsChanged_PushesWhatTheWriteChanged` (`shingo-core/messaging/node_feed_test.go`) when the payload service's memo-drop hook (`PayloadsChanged`, gone) became the change doors' body (`CoreDataService.FeedsChanged`): a payload write through the service, wired as the composition root wires it, leaves no catalog memo and no station's node-list memo (kept); an Edge holding nothing is sent the catalog with the new part and a node list with its carrier row on its next heartbeat (kept, for the Edge Core never sent a feed). The heartbeat that sent an Edge holding the old digest the new catalog is now the push: each Edge Core has sent a feed to is pushed one catalog with the new part and one node list with its carrier row, and a heartbeat quoting what it was pushed is sent nothing; the Edge Core never sent anything is pushed nothing.
- mutation: `FeedsChanged` arms no push · rewritten red: `SHINGO_TEST_REQUIRE_DOCKER=1 go test -tags=docker,lockcheck -count=1 -p 1 -run 'TestFeedsChanged_' ./messaging/` → `node_feed_test.go:637: edge.test was pushed <nil>; want one catalog with the new part and one node list with its carrier row`, `--- FAIL: TestFeedsChanged_PushesWhatTheWriteChanged`
- coverage Δ: not measured for this row (the drop runs under the new name; the push is new)
- citations rewritten: `PayloadsChanged`'s doc, moved to `feed_doors.go`'s header
- verified at: the commit that adds this row

### STRENGTHEN — `TestPayloadService_PayloadsChangedHook`
- test: `TestPayloadService_PayloadsChangedHook` · pkg `shingocore/service` · run `-run '^TestPayloadService_PayloadsChangedHook$'` · `shingo-core/service/payload_service_test.go:247` @ `d2686a1d` · tags `docker`
- code: STRENGTHEN
- assertion map: renamed `TestPayloadService_EveryPayloadWriteGoesThroughTheDoor` (`shingo-core/service/payload_service_test.go`) when the hook became the change doors (`service.FeedDoors`): every payload write calls it once, after it succeeded, and a refused write calls nothing (kept). Added: each call is the plant-wide door (no stations).
- mutation: none run for this row; the assertions are the old test's on the renamed hook, and the door's red-before is `TestFeedsChanged_PushesWhatTheWriteChanged`'s row
- coverage Δ: not measured for this row (the same writes run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued`
- test: `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued` · pkg `shingoedge/messaging` · run `-run '^TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued$'` · `shingo-edge/messaging/c1_mixed_version_test.go:69` @ `d2686a1d` · tags `none`
- code: DEAD (the Edge's translation of an old Core's `sourcing`, on the live push and the boot snapshot, is deleted: no Core at or above `protocol.FloorCore` sends the word; Core's v148 moved every live order off it and no transition enters it)
- assertion map: a version-0 `sourcing` push with no code, or with its own code, stored as `queued` with that code or `waiting_for_material`; the old ladder's walk never stores `sourcing`; a `sourcing` snapshot stored as `queued` → nothing: the word takes the unknown-status arm on both paths. The new Core's sequences stay pinned by `TestMixedVersion_OldEdgeNewCore` (same file)
- mutation: not run (the translation it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file's header
- verified at: the commit that adds this row

### DEAD — `TestHandleOrderUpdate_KeepsQueueReasonWhileSourcing`
- test: `TestHandleOrderUpdate_KeepsQueueReasonWhileSourcing` · pkg `shingoedge/messaging` · run `-run '^TestHandleOrderUpdate_KeepsQueueReasonWhileSourcing$'` · `shingo-edge/messaging/queue_reason_clear_test.go:129` @ `d2686a1d` · tags `none`
- code: DEAD (as `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued`: an old Core's `sourcing` push)
- assertion map: a `sourcing` push keeps the queue reason → nothing; a `queued` push keeps it → `TestHandleOrderUpdate_KeepsQueueReasonWhileStillWaiting` (same file)
- mutation: not run (the translation it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApplyCoreStatus_Sourcing_TransitionsRow`
- test: `TestApplyCoreStatus_Sourcing_TransitionsRow` · pkg `shingoedge/orders` · run `-run '^TestApplyCoreStatus_Sourcing_TransitionsRow$'` · `shingo-edge/orders/manager_db_test.go:908` @ `d2686a1d` · tags `none`
- code: DEAD (as `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued`)
- assertion map: `ApplyCoreStatus(sourcing)` moves an acknowledged row to queued → nothing; a queued push moving an acknowledged row → `TestApplyCoreStatus_Queued_TransitionsRow` (same file)
- mutation: not run (the translation it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestHandleCoreStatusPush_Sourcing_LivePush`
- test: `TestHandleCoreStatusPush_Sourcing_LivePush` · pkg `shingoedge/orders` · run `-run '^TestHandleCoreStatusPush_Sourcing_LivePush$'` · `shingo-edge/orders/manager_db_test.go:1118` @ `d2686a1d` · tags `none`
- code: DEAD (as `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued`)
- assertion map: a live `sourcing` push through `HandleCoreStatusPush` stores queued → nothing; the live-push entry itself → `TestApplyCoreStatus_ForcesFleetStatusOverSkippedIntermediate` and `TestApplyCoreStatus_TerminalNotResurrected` (same file), which drive `HandleCoreStatusPush`
- mutation: not run (the translation it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestApplyCoreStatusSnapshot_SourcingAndFaulted`
- test: `TestApplyCoreStatusSnapshot_SourcingAndFaulted` · pkg `shingoedge/orders` · run `-run '^TestApplyCoreStatusSnapshot_SourcingAndFaulted$'` · `shingo-edge/orders/manager_db_test.go:1138` @ `d2686a1d` · tags `none`
- code: STALE (its `sourcing` case pinned the snapshot translation, deleted with `TestMixedVersion_NewEdgeOldCore_SourcingArrivesAsQueued`'s row)
- assertion map: a `sourcing` snapshot stores queued → nothing; a faulted snapshot over an in-transit row stores faulted → kept whole, renamed `TestApplyCoreStatusSnapshot_Faulted` (`shingo-edge/orders/manager_db_test.go`)
- mutation: not run (the faulted case is the old test's, unchanged)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestIsNoBinFailure`
- test: `TestIsNoBinFailure` · pkg `shingoedge/engine` · run `-run '^TestIsNoBinFailure$'` · `shingo-edge/engine/wiring_completion_matchers_test.go:7` @ `d2686a1d` · tags `none`
- code: DEAD (`isNoBinFailure` is deleted: the changeover's drop clears on Core's code, `protocol.OrderUpdate.ErrorCode`, not on a wording; no Core at or above `protocol.FloorCore` writes either wording it matched)
- assertion map: the two pickup wordings match, the capacity and fleet wordings do not → the code decides instead: `TestHandleNodeOrderFailed_DropNoBinAutoClears` (no_bin and no_source_bin clear, no code and another code do not) and `TestScenario_ChangeoverDrop_CoresNoBinFailureClearsTheLine` (integration)
- mutation: not run (the matcher it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMatcherOrdering`
- test: `TestMatcherOrdering` · pkg `shingoedge/engine` · run `-run '^TestMatcherOrdering$'` · `shingo-edge/engine/wiring_completion_matchers_test.go:73` @ `d2686a1d` · tags `none`
- code: DEAD (as `TestIsNoBinFailure`: with the wording matcher gone there is no order of two matchers to keep)
- assertion map: both matchers match the older pickup wording → nothing; that the capacity matcher matches it stays in `TestIsCapacityBlocked` (same file), and that a coded failure clears whatever its wording is `TestHandleNodeOrderFailed_DropNoBinAutoClears`
- mutation: not run (the matcher it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestHandleNodeOrderFailed_DropNoBinAutoClears`
- test: `TestHandleNodeOrderFailed_DropNoBinAutoClears` · pkg `shingoedge/engine` · run `-run '^TestHandleNodeOrderFailed_DropNoBinAutoClears$'` · `shingo-edge/engine/operator_switch_drop_test.go:69` @ `d2686a1d` · tags `none`
- code: STALE (it failed the evac with a wording no Core sends and no code)
- assertion map: a drop's evac failed with "no available bin at pickup …" ends line_cleared with a note → the same assertions, kept under the same name, over Core's code: no_bin and no_source_bin end line_cleared with the exact note; no code (a v0.18.0 Core's tell) and another code end error with no note
- mutation: `shingo-edge/engine/wiring_completion.go` put back as it was before the code arm (the `isNoBinFailure` arm) · rewritten red at tip: `go test -count=1 -run '^TestHandleNodeOrderFailed_DropNoBinAutoClears$' ./engine/` → `operator_switch_drop_test.go:126: drop task state after a failure coded "no_bin" = "error", want "line_cleared"` (and the same for `no_source_bin`), `--- FAIL: TestHandleNodeOrderFailed_DropNoBinAutoClears`; the no-code and other-code cases pass
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-edge/engine/wiring_completion.go` (`handleNodeOrderFailed`'s PIN)
- verified at: the commit that adds this row

### STALE — `TestSeedDemo_PressesDrawFromTheGroupAndTheUnloaderPushesBack`
- test: `TestSeedDemo_PressesDrawFromTheGroupAndTheUnloaderPushesBack` · pkg `shingocore/cmd/seeddev` · run `-run '^TestSeedDemo_PressesDrawFromTheGroupAndTheUnloaderPushesBack$'` · `shingo-core/cmd/seeddev/seed_demo_mg2_test.go:190` @ `6bd55616` · tags `docker`
- code: STALE (the return edge it required is the rig defect edge-db-followups Lane E removed)
- assertion map: renamed `TestSeedDemo_PressesDrawFromTheGroupAndOnlyTheKeeperRefillsIt` (same file). "some claim's outbound_destination is SYN_PRESS_EMPTIES" → "none is, and UNLOADER-A returns drained carriers to the pool ASSY draws its empties from". The push-in and the `coming` term it wanted exercised → `TestKanbanRig_PressAndP5KanbansKeepThePushIn` (`shingo-core/cmd/seeddev/kanban_rig_docker_test.go`), end to end on the two lineside press kanbans. The presses' draw and the second-style assertions are unchanged.
- mutation: none run for this row; owed: `plants/master.yaml`, UNLOADER-A's `outbound_destination` put back to SYN_PRESS_EMPTIES, which both new assertions refuse by reading
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (a grep of the tree after the rename found no mention left)
- verified at: the commit that adds this row

### STALE — `TestScanner_RunOnce_TriggerDuringScan_RerunsOnce`
- test: `TestScanner_RunOnce_TriggerDuringScan_RerunsOnce` · pkg `shingocore/fulfillment` · run `-run '^TestScanner_TriggerDuringAScan_IsOneMorePassByTheWorker$'` · `shingo-core/fulfillment/scanner_test.go:678` @ `6bd55616` · tags `none`
- code: STALE (the rerun inside RunOnce went: one worker runs the triggered passes off a one-slot wake)
- assertion map: a trigger during a scan makes RunOnce scan twice → `TestScanner_TriggerDuringAScan_IsOneMorePassByTheWorker`: RunOnce scans once, and two triggers during it make one more pass, by the worker
- mutation: `shingo-core/fulfillment/scanner.go` as it was at `6bd55616` (the rerun) · rewritten red at tip: `go test -count=1 -run '^TestScanner_TriggerDuringAScan_IsOneMorePassByTheWorker$' ./fulfillment/` → `scanner_test.go:698: RunOnce made 2 scans, want 1: a trigger during it is the next pass`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestScanner_AnOrderParkedThisPassIsNotReAskedInItsRerun`
- test: `TestScanner_AnOrderParkedThisPassIsNotReAskedInItsRerun` · pkg `shingocore/fulfillment` · run `-run '^TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne$'` · `shingo-core/fulfillment/scanner_test.go:783` @ `6bd55616` · tags `none`
- code: STALE (no rerun is left to re-ask in, and the asked-once set that only guarded it went with it)
- assertion map: one ask over a pass and its rerun → `TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne`: one ask in the pass, and one more by the pass its trigger asked for
- mutation: `shingo-core/fulfillment/scanner.go` as it was at `6bd55616` (the rerun) · rewritten red at tip: `go test -count=1 -run '^TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne$' ./fulfillment/` → `eventually.go:17: condition not met within 2s` (the triggered pass never came)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/fulfillment/scanner.go` (`passLocked`)
- verified at: the commit that adds this row

### STALE — `TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToNobody`
- test: `TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToNobody` · pkg `shingocore/service` · run `-run '^TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToNobody$'` · `shingo-core/service/lifecycle_announce_address_docker_test.go:184` @ `6bd55616` · tags `docker`
- code: STALE (owner ruling 2026-11-22: a correction at a seat several stations claim goes to every claimant)
- assertion map: renamed `TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToBoth` (same file): a lifecycle clear at a seat two stations claim sends no row (flipped: one row to each). The person's count and reset and the late draw are `TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat`
- mutation: the old assertions over the new rule, on a scratch copy at `f804d6946`, went red: `lifecycle_announce_address_docker_test.go:200: a seat two stations claim got announcement rows to ["edge-l2-a.line" "edge-l2-b.line"], want none`; the rewritten test against the old rule was not run
- coverage Δ: not measured for this row (the same function runs under the new name)
- citations rewritten: `TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat`'s header
- verified at: the commit that adds this row

### DEAD — `TestAutoRequestDrop_EveryRowReadsTheSame`
- test: `TestAutoRequestDrop_EveryRowReadsTheSame` · pkg `shingoedge/store` · run `-run '^TestAutoRequestDrop_EveryRowReadsTheSame$'` · `shingo-edge/store/auto_request_drop_migration_test.go:190` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v55 drops auto_request_payload and every other value reads the same → none for the one-time move; that a dropped column does not come back is TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestAutoRequestDrop_FreshNeverHasIt`
- test: `TestAutoRequestDrop_FreshNeverHasIt` · pkg `shingoedge/store` · run `-run '^TestAutoRequestDrop_FreshNeverHasIt$'` · `shingo-edge/store/auto_request_drop_migration_test.go:255` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v55 drops auto_request_payload and every other value reads the same → none for the one-time move; that a dropped column does not come back is TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCoreLoaderEdgeMigration_AddsTheColumnsBlank`
- test: `TestCoreLoaderEdgeMigration_AddsTheColumnsBlank` · pkg `shingoedge/store` · run `-run '^TestCoreLoaderEdgeMigration_AddsTheColumnsBlank$'` · `shingo-edge/store/core_loader_edge_migration_test.go:22` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v57 adds three columns blank to an older file → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCoreLoaderEdgeMigration_FreshHasThemAndTheyHold`
- test: `TestCoreLoaderEdgeMigration_FreshHasThemAndTheyHold` · pkg `shingoedge/store` · run `-run '^TestCoreLoaderEdgeMigration_FreshHasThemAndTheyHold$'` · `shingo-edge/store/core_loader_edge_migration_test.go:96` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a born database has the three v57 columns and they hold → TestCoreLoaderEdge_CachedAndKeptOnAScreen
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCoreLoadersCache_LeavesBareReplacesTheBareCodeColumn`
- test: `TestCoreLoadersCache_LeavesBareReplacesTheBareCodeColumn` · pkg `shingoedge/store` · run `-run '^TestCoreLoadersCache_LeavesBareReplacesTheBareCodeColumn$'` · `shingo-edge/store/core_loaders_options_test.go:65` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the chain swaps bare_bin_type_code for leaves_bare → none for the one-time move; the options are TestCoreLoadersCache_OptionsSurviveReopen
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV4DropsCycleSeconds_AgedThenIdenticalSecondBoot`
- test: `TestV4DropsCycleSeconds_AgedThenIdenticalSecondBoot` · pkg `shingoedge/store` · run `-run '^TestV4DropsCycleSeconds_AgedThenIdenticalSecondBoot$'` · `shingo-edge/store/cycle_seconds_drop_migration_test.go:85` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v3 drops payload_catalog.cycle_seconds and no start re-adds it → TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV4DropsCycleSeconds_FreshIsNoOp`
- test: `TestV4DropsCycleSeconds_FreshIsNoOp` · pkg `shingoedge/store` · run `-run '^TestV4DropsCycleSeconds_FreshIsNoOp$'` · `shingo-edge/store/cycle_seconds_drop_migration_test.go:120` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v3 drops payload_catalog.cycle_seconds and no start re-adds it → TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestDropAutoCutover_StaysDroppedOnTheSecondBoot`
- test: `TestDropAutoCutover_StaysDroppedOnTheSecondBoot` · pkg `shingoedge/store` · run `-run '^TestDropAutoCutover_StaysDroppedOnTheSecondBoot$'` · `shingo-edge/store/drop_auto_cutover_migration_test.go:18` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v42 drops processes.auto_cutover_enabled and no start re-adds it → TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestDropAutoCutover_FreshNeverHasIt`
- test: `TestDropAutoCutover_FreshNeverHasIt` · pkg `shingoedge/store` · run `-run '^TestDropAutoCutover_FreshNeverHasIt$'` · `shingo-edge/store/drop_auto_cutover_migration_test.go:50` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v42 drops processes.auto_cutover_enabled and no start re-adds it → TestBoot_ASecondStartChangesNothing and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestFrozenChainIsPinned`
- test: `TestFrozenChainIsPinned` · pkg `shingoedge/store` · run `-run '^TestFrozenChainIsPinned$'` · `shingo-edge/store/frozen_chain_pin_test.go:73` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the frozen chain's statement count and its tail → the chain is deleted; TestBaselineIsCurrent is the schema's one home
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestUpgradeDropsTheKeepStagedFlag`
- test: `TestUpgradeDropsTheKeepStagedFlag` · pkg `shingoedge/store` · run `-run '^TestUpgradeDropsTheKeepStagedFlag$'` · `shingo-edge/store/keep_staged_upgrade_migration_test.go:19` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the rebuild drops keep_staged, and a later start keeps a name set after it → none for the one-time move; the later start is TestBoot_ASecondStartChangesNothing (its claim names a spot)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLoaderWindowMigration_AddsTheColumnUnmarked`
- test: `TestLoaderWindowMigration_AddsTheColumnUnmarked` · pkg `shingoedge/store` · run `-run '^TestLoaderWindowMigration_AddsTheColumnUnmarked$'` · `shingo-edge/store/loader_window_migration_test.go:18` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v56 adds loader_window 0 to an older file → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLoaderWindowMigration_FreshHasItAndTheMarkOnlySets`
- test: `TestLoaderWindowMigration_FreshHasItAndTheMarkOnlySets` · pkg `shingoedge/store` · run `-run '^TestLoaderWindowMigration_FreshHasItAndTheMarkOnlySets$'` · `shingo-edge/store/loader_window_migration_test.go:79` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a born database has loader_window and the mark only sets → TestLoaderWindow_TheMarkOnlySets
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV27_FreshDatabaseHasNeitherTableNorKind`
- test: `TestV27_FreshDatabaseHasNeitherTableNorKind` · pkg `shingoedge/store` · run `-run '^TestV27_FreshDatabaseHasNeitherTableNorKind$'` · `shingo-edge/store/loader_wire_drop_migration_test.go:33` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v27 drops the carrier-mix tables and position kind → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV27_AgedDatabaseDropsThemAndTheNextBootLeavesThemDropped`
- test: `TestV27_AgedDatabaseDropsThemAndTheNextBootLeavesThemDropped` · pkg `shingoedge/store` · run `-run '^TestV27_AgedDatabaseDropsThemAndTheNextBootLeavesThemDropped$'` · `shingo-edge/store/loader_wire_drop_migration_test.go:49` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v27 drops the carrier-mix tables and position kind → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV27_ThePreviousBuildsLoaderStatementsStillRun`
- test: `TestV27_ThePreviousBuildsLoaderStatementsStillRun` · pkg `shingoedge/store` · run `-run '^TestV27_ThePreviousBuildsLoaderStatementsStillRun$'` · `shingo-edge/store/loader_wire_drop_migration_test.go:88` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a build older than v27 still runs its loader statements → none: that build is below the floor; the previous release on this schema is TestRetiredChainReleaseRunsOnThisSchema
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV27_RolledBackThenForward`
- test: `TestV27_RolledBackThenForward` · pkg `shingoedge/store` · run `-run '^TestV27_RolledBackThenForward$'` · `shingo-edge/store/loader_wire_drop_migration_test.go:122` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v27 drops the carrier-mix tables and position kind → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigration_CurtainMovesToNodes`
- test: `TestMigration_CurtainMovesToNodes` · pkg `shingoedge/store` · run `-run '^TestMigration_CurtainMovesToNodes$'` · `shingo-edge/store/migrations_curtain_test.go:34` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v6 moves the curtain settings from the process to its nodes → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_LinesidePilesFoldToOneIdentity`
- test: `TestMigrate_LinesidePilesFoldToOneIdentity` · pkg `shingoedge/store` · run `-run '^TestMigrate_LinesidePilesFoldToOneIdentity$'` · `shingo-edge/store/migrations_lineside_piles_test.go:56` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: old piles fold to one identity, which the database holds → none for the fold; the identity is TestPiles_OneRowPerNodePartAndState
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_LinesidePilesStrandsWhatTheActiveStyleDoesNotClaim`
- test: `TestMigrate_LinesidePilesStrandsWhatTheActiveStyleDoesNotClaim` · pkg `shingoedge/store` · run `-run '^TestMigrate_LinesidePilesStrandsWhatTheActiveStyleDoesNotClaim$'` · `shingo-edge/store/migrations_lineside_piles_test.go:138` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the fold strands what the active style does not claim → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_RenameRebuildLeavesNoDanglingReferences`
- test: `TestMigrate_RenameRebuildLeavesNoDanglingReferences` · pkg `shingoedge/store` · run `-run '^TestMigrate_RenameRebuildLeavesNoDanglingReferences$'` · `shingo-edge/store/migrations_rename_fk_test.go:35` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a rename-rebuild leaves no child naming the scratch table, with legacy_alter_table held and restored → TestSchema_NoForeignKeyNamesAMissingTable; v60's rebuild is TestV60_RebuildsWithoutLosing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildTable_AssertsLegacyAlterTableTook`
- test: `TestRebuildTable_AssertsLegacyAlterTableTook` · pkg `shingoedge/store` · run `-run '^TestRebuildTable_AssertsLegacyAlterTableTook$'` · `shingo-edge/store/migrations_rename_fk_test.go:200` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a rename-rebuild leaves no child naming the scratch table, with legacy_alter_table held and restored → TestSchema_NoForeignKeyNamesAMissingTable; v60's rebuild is TestV60_RebuildsWithoutLosing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestStrandedRebuild_IncompleteCopyRefusesToStart`
- test: `TestStrandedRebuild_IncompleteCopyRefusesToStart` · pkg `shingoedge/store` · run `-run '^TestStrandedRebuild_IncompleteCopyRefusesToStart$'` · `shingo-edge/store/migrations_stranded_rebuild_test.go:96` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a half-finished non-transactional v33 rebuild is refused or finished → none: that rebuild is deleted, and v60's is one transaction (TestV60_AFailureChangesNothing)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestStrandedRebuild_CompletedCopyFinishesTheDrop`
- test: `TestStrandedRebuild_CompletedCopyFinishesTheDrop` · pkg `shingoedge/store` · run `-run '^TestStrandedRebuild_CompletedCopyFinishesTheDrop$'` · `shingo-edge/store/migrations_stranded_rebuild_test.go:118` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a half-finished non-transactional v33 rebuild is refused or finished → none: that rebuild is deleted, and v60's is one transaction (TestV60_AFailureChangesNothing)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestStrandedRebuild_LeavesANormalMigrationAlone`
- test: `TestStrandedRebuild_LeavesANormalMigrationAlone` · pkg `shingoedge/store` · run `-run '^TestStrandedRebuild_LeavesANormalMigrationAlone$'` · `shingo-edge/store/migrations_stranded_rebuild_test.go:150` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a half-finished non-transactional v33 rebuild is refused or finished → none: that rebuild is deleted, and v60's is one transaction (TestV60_AFailureChangesNothing)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildStyleNodeClaims_PreservesRowsAndIDs`
- test: `TestRebuildStyleNodeClaims_PreservesRowsAndIDs` · pkg `shingoedge/store` · run `-run '^TestRebuildStyleNodeClaims_PreservesRowsAndIDs$'` · `shingo-edge/store/migrations_style_claims_test.go:88` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the v33 rebuild keeps rows and ids and runs once → none for the one-time move; a start that changes nothing is TestBoot_ASecondStartChangesNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildStyleNodeClaims_DropsTheDefaults`
- test: `TestRebuildStyleNodeClaims_DropsTheDefaults` · pkg `shingoedge/store` · run `-run '^TestRebuildStyleNodeClaims_DropsTheDefaults$'` · `shingo-edge/store/migrations_style_claims_test.go:127` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the rebuilt claims table arms nothing by default → TestClaimDefaults_AHandWrittenInsertArmsNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildStyleNodeClaims_ReferencesStillPointAtTheRealTable`
- test: `TestRebuildStyleNodeClaims_ReferencesStillPointAtTheRealTable` · pkg `shingoedge/store` · run `-run '^TestRebuildStyleNodeClaims_ReferencesStillPointAtTheRealTable$'` · `shingo-edge/store/migrations_style_claims_test.go:181` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the rebuild leaves no reference at its scratch table → TestSchema_NoForeignKeyNamesAMissingTable
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildStyleNodeClaims_DoesNotRunAgain`
- test: `TestRebuildStyleNodeClaims_DoesNotRunAgain` · pkg `shingoedge/store` · run `-run '^TestRebuildStyleNodeClaims_DoesNotRunAgain$'` · `shingo-edge/store/migrations_style_claims_test.go:220` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the v33 rebuild keeps rows and ids and runs once → none for the one-time move; a start that changes nothing is TestBoot_ASecondStartChangesNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRebuildStyleNodeClaims_Idempotent`
- test: `TestRebuildStyleNodeClaims_Idempotent` · pkg `shingoedge/store` · run `-run '^TestRebuildStyleNodeClaims_Idempotent$'` · `shingo-edge/store/migrations_style_claims_test.go:248` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the v33 rebuild keeps rows and ids and runs once → none for the one-time move; a start that changes nothing is TestBoot_ASecondStartChangesNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenMigratesLegacyOrdersWithoutProcessNodeID`
- test: `TestOpenMigratesLegacyOrdersWithoutProcessNodeID` · pkg `shingoedge/store` · run `-run '^TestOpenMigratesLegacyOrdersWithoutProcessNodeID$'` · `shingo-edge/store/migration_test.go:10` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a legacy shape is rebuilt or stripped by the chain → none for the one-time move; such a file is refused (TestSchemaConvergesAcrossVintages walks one up through v0.19.0)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenRebuildsOperatorStationsWithoutParentHierarchy`
- test: `TestOpenRebuildsOperatorStationsWithoutParentHierarchy` · pkg `shingoedge/store` · run `-run '^TestOpenRebuildsOperatorStationsWithoutParentHierarchy$'` · `shingo-edge/store/migration_test.go:66` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a legacy shape is rebuilt or stripped by the chain → none for the one-time move; such a file is refused (TestSchemaConvergesAcrossVintages walks one up through v0.19.0)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenMigratesLegacyProcessNodeTablesIntoNewProcessOwnershipModel`
- test: `TestOpenMigratesLegacyProcessNodeTablesIntoNewProcessOwnershipModel` · pkg `shingoedge/store` · run `-run '^TestOpenMigratesLegacyProcessNodeTablesIntoNewProcessOwnershipModel$'` · `shingo-edge/store/migration_test.go:137` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a legacy shape is rebuilt or stripped by the chain → none for the one-time move; such a file is refused (TestSchemaConvergesAcrossVintages walks one up through v0.19.0)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenCreatesNodeLinesideBucketTable`
- test: `TestOpenCreatesNodeLinesideBucketTable` · pkg `shingoedge/store` · run `-run '^TestOpenCreatesNodeLinesideBucketTable$'` · `shingo-edge/store/migration_test.go:283` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a born database has the pile table and its one UNIQUE → TestPiles_OneRowPerNodePartAndState and TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigration_DropsDropViaStagingColumn`
- test: `TestMigration_DropsDropViaStagingColumn` · pkg `shingoedge/store` · run `-run '^TestMigration_DropsDropViaStagingColumn$'` · `shingo-edge/store/migration_test.go:348` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a legacy shape is rebuilt or stripped by the chain → none for the one-time move; such a file is refused (TestSchemaConvergesAcrossVintages walks one up through v0.19.0)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigration_AddsQueueCodeColumn`
- test: `TestMigration_AddsQueueCodeColumn` · pkg `shingoedge/store` · run `-run '^TestMigration_AddsQueueCodeColumn$'` · `shingo-edge/store/migration_test.go:401` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: orders.queue_code arrives and round-trips → TestBoot_AQueuedOrderStaysQueuedWithItsReason
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestMigrate_V44_ABoundCartWithNoPartTakesItsClaimsPartAssumed`
- test: `TestMigrate_V44_ABoundCartWithNoPartTakesItsClaimsPartAssumed` · pkg `shingoedge/store` · run `-run '^TestMigrate_V44_ABoundCartWithNoPartTakesItsClaimsPartAssumed$'` · `shingo-edge/store/migration_v44_assumed_test.go:16` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v44 backfills a bound cart's part from its claim, assumed → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOneHome_TheBaselineCreatesNeitherNewTable`
- test: `TestOneHome_TheBaselineCreatesNeitherNewTable` · pkg `shingoedge/store` · run `-run '^TestOneHome_TheBaselineCreatesNeitherNewTable$'` · `shingo-edge/store/new_tables_one_home_test.go:22` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a new table's one home is the versioned chain → TestBaselineIsCurrent: the one home is a migration and the baseline generated from it
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOneHome_FreshAndV36DatabasesGetThemFromTheChain`
- test: `TestOneHome_FreshAndV36DatabasesGetThemFromTheChain` · pkg `shingoedge/store` · run `-run '^TestOneHome_FreshAndV36DatabasesGetThemFromTheChain$'` · `shingo-edge/store/new_tables_one_home_test.go:41` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a new table's one home is the versioned chain → TestBaselineIsCurrent: the one home is a migration and the baseline generated from it
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV3PendingIntent_AgedThenSecondBoot`
- test: `TestV3PendingIntent_AgedThenSecondBoot` · pkg `shingoedge/store` · run `-run '^TestV3PendingIntent_AgedThenSecondBoot$'` · `shingo-edge/store/orders_pending_intent_test.go:36` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v4 adds pending_intent once → none for the one-time move; the take stays TestPendingIntentTakeIsExactlyOnce
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV3PendingIntent_NoOpWhenColumnPresent`
- test: `TestV3PendingIntent_NoOpWhenColumnPresent` · pkg `shingoedge/store` · run `-run '^TestV3PendingIntent_NoOpWhenColumnPresent$'` · `shingo-edge/store/orders_pending_intent_test.go:86` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v4 is a no-op where the column stands → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV30_TheUpgradeAddsTheWantAndThePreviousBuildStillWrites`
- test: `TestV30_TheUpgradeAddsTheWantAndThePreviousBuildStillWrites` · pkg `shingoedge/store` · run `-run '^TestV30_TheUpgradeAddsTheWantAndThePreviousBuildStillWrites$'` · `shingo-edge/store/orders_want_migration_test.go:15` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v30 adds want, and a row stating none reads none → TestOrders_ARowStatingNoWantReadsNone
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV2DropsOrphanLoaderTables_AgedThenSecondBoot`
- test: `TestV2DropsOrphanLoaderTables_AgedThenSecondBoot` · pkg `shingoedge/store` · run `-run '^TestV2DropsOrphanLoaderTables_AgedThenSecondBoot$'` · `shingo-edge/store/orphan_loader_tables_migration_test.go:53` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v2 drops two orphan loader tables → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV2DropsOrphanLoaderTables_NoOpWhenAlreadyGone`
- test: `TestV2DropsOrphanLoaderTables_NoOpWhenAlreadyGone` · pkg `shingoedge/store` · run `-run '^TestV2DropsOrphanLoaderTables_NoOpWhenAlreadyGone$'` · `shingo-edge/store/orphan_loader_tables_migration_test.go:94` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v2 drops two orphan loader tables → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV2DropsOrphanLoaderTables_SelfHealsWhenRecordedButPresent`
- test: `TestV2DropsOrphanLoaderTables_SelfHealsWhenRecordedButPresent` · pkg `shingoedge/store` · run `-run '^TestV2DropsOrphanLoaderTables_SelfHealsWhenRecordedButPresent$'` · `shingo-edge/store/orphan_loader_tables_migration_test.go:123` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v2 drops two orphan loader tables → none for the one-time move; a born database's shape is TestBaselineIsCurrent
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestUpgradeClearsThePairsOfAModeThatNamesNone`
- test: `TestUpgradeClearsThePairsOfAModeThatNamesNone` · pkg `shingoedge/store` · run `-run '^TestUpgradeClearsThePairsOfAModeThatNamesNone$'` · `shingo-edge/store/paired_positions_upgrade_migration_test.go:18` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v29 clears pairs a mode names none of, once → none for the one-time move; the save rule is TestUpsertClaim_StoresNoPairOnAModeThatNamesNone
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseRetired_APositionPutBackOnNoScreenSurvivesARestart`
- test: `TestCollapseRetired_APositionPutBackOnNoScreenSurvivesARestart` · pkg `shingoedge/store` · run `-run '^TestCollapseRetired_APositionPutBackOnNoScreenSurvivesARestart$'` · `shingo-edge/store/process_node_dedupe_retired_test.go:88` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a position put back survives a restart beside its retired row → TestPositions_PutBackSurvivesARestart
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseRetired_APositionPutBackOnItsScreenChangesNothingAtARestart`
- test: `TestCollapseRetired_APositionPutBackOnItsScreenChangesNothingAtARestart` · pkg `shingoedge/store` · run `-run '^TestCollapseRetired_APositionPutBackOnItsScreenChangesNothingAtARestart$'` · `shingo-edge/store/process_node_dedupe_retired_test.go:110` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a position put back survives a restart beside its retired row → TestPositions_PutBackSurvivesARestart
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseRetired_LiveDuplicatesAreStillCollapsed`
- test: `TestCollapseRetired_LiveDuplicatesAreStillCollapsed` · pkg `shingoedge/store` · run `-run '^TestCollapseRetired_LiveDuplicatesAreStillCollapsed$'` · `shingo-edge/store/process_node_dedupe_retired_test.go:127` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: live duplicates are collapsed beside a retired row → none: the step is deleted; the index is TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_KeepsStationBoundRowAndRepoints`
- test: `TestCollapseDuplicateProcessNodes_KeepsStationBoundRowAndRepoints` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_KeepsStationBoundRowAndRepoints$'` · `shingo-edge/store/process_node_dedupe_test.go:58` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the boot collapse of duplicate positions → none: the step is deleted; the index that forbids the duplicates is TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_EnforcesUniqueAfterwards`
- test: `TestCollapseDuplicateProcessNodes_EnforcesUniqueAfterwards` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_EnforcesUniqueAfterwards$'` · `shingo-edge/store/process_node_dedupe_test.go:129` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: one live position per node in a process → TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_NoopWhenClean`
- test: `TestCollapseDuplicateProcessNodes_NoopWhenClean` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_NoopWhenClean$'` · `shingo-edge/store/process_node_dedupe_test.go:146` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the boot collapse of duplicate positions → none: the step is deleted; the index that forbids the duplicates is TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_UnboundNodesAreNotDuplicates`
- test: `TestCollapseDuplicateProcessNodes_UnboundNodesAreNotDuplicates` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_UnboundNodesAreNotDuplicates$'` · `shingo-edge/store/process_node_dedupe_test.go:180` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: positions naming no node are not duplicates → TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_MovesPilesThatDoNotCollide`
- test: `TestCollapseDuplicateProcessNodes_MovesPilesThatDoNotCollide` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_MovesPilesThatDoNotCollide$'` · `shingo-edge/store/process_node_dedupe_test.go:240` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the boot collapse of duplicate positions → none: the step is deleted; the index that forbids the duplicates is TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCollapseDuplicateProcessNodes_GroupIsAtomic`
- test: `TestCollapseDuplicateProcessNodes_GroupIsAtomic` · pkg `shingoedge/store` · run `-run '^TestCollapseDuplicateProcessNodes_GroupIsAtomic$'` · `shingo-edge/store/process_node_dedupe_test.go:290` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the boot collapse of duplicate positions → none: the step is deleted; the index that forbids the duplicates is TestPositions_OneLiveRowPerNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestUpgradeCollapsesARecipesOneNodeRoles`
- test: `TestUpgradeCollapsesARecipesOneNodeRoles` · pkg `shingoedge/store` · run `-run '^TestUpgradeCollapsesARecipesOneNodeRoles$'` · `shingo-edge/store/recipe_routing_migration_test.go:15` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the recipe migration collapses one-node roles → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV47MovesTheRefillSettingAndDropsTheSwitch`
- test: `TestV47MovesTheRefillSettingAndDropsTheSwitch` · pkg `shingoedge/store` · run `-run '^TestV47MovesTheRefillSettingAndDropsTheSwitch$'` · `shingo-edge/store/refill_by_migration_test.go:38` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v47 moves the refill setting and drops the switch → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV47FreshIsBornWithRefillBy`
- test: `TestV47FreshIsBornWithRefillBy` · pkg `shingoedge/store` · run `-run '^TestV47FreshIsBornWithRefillBy$'` · `shingo-edge/store/refill_by_migration_test.go:255` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a born claims table defaults refill_by to clearing_robot → TestClaimDefaults_AHandWrittenInsertArmsNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestReorderSourceDrop_EveryRowReadsTheSame`
- test: `TestReorderSourceDrop_EveryRowReadsTheSame` · pkg `shingoedge/store` · run `-run '^TestReorderSourceDrop_EveryRowReadsTheSame$'` · `shingo-edge/store/reorder_source_drop_migration_test.go:108` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v48 drops reorder_point_source and every other value reads the same → none for the one-time move; that it does not come back is TestBoot_ASecondStartChangesNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestReorderSourceDrop_FreshNeverHasIt`
- test: `TestReorderSourceDrop_FreshNeverHasIt` · pkg `shingoedge/store` · run `-run '^TestReorderSourceDrop_FreshNeverHasIt$'` · `shingo-edge/store/reorder_source_drop_migration_test.go:204` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v48 drops reorder_point_source and every other value reads the same → none for the one-time move; that it does not come back is TestBoot_ASecondStartChangesNothing
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRoutingBackfill_PlantA`
- test: `TestRoutingBackfill_PlantA` · pkg `shingoedge/store` · run `-run '^TestRoutingBackfill_PlantA$'` · `shingo-edge/store/routing_set_backfill_test.go:290` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v25's backfill over the two synthetic plants, and deleting a live source names its styles → none for the backfill; naming the styles is asserted in routing_set_test.go over DeleteRoutingNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRoutingBackfill_PlantB`
- test: `TestRoutingBackfill_PlantB` · pkg `shingoedge/store` · run `-run '^TestRoutingBackfill_PlantB$'` · `shingo-edge/store/routing_set_backfill_test.go:348` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v25's backfill over the two synthetic plants, and deleting a live source names its styles → none for the backfill; naming the styles is asserted in routing_set_test.go over DeleteRoutingNode
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV31V32SplitThresholdFromReorderPoint`
- test: `TestV31V32SplitThresholdFromReorderPoint` · pkg `shingoedge/store` · run `-run '^TestV31V32SplitThresholdFromReorderPoint$'` · `shingo-edge/store/threshold_split_migration_test.go:31` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v31 and v32 split the threshold from the reorder point → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestV31V32NoOpOnFreshDB`
- test: `TestV31V32NoOpOnFreshDB` · pkg `shingoedge/store` · run `-run '^TestV31V32NoOpOnFreshDB$'` · `shingo-edge/store/threshold_split_migration_test.go:65` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: v31 and v32 split the threshold from the reorder point → none for the one-time move
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenSeedsSchemaMigrationsBaseline_Fresh`
- test: `TestOpenSeedsSchemaMigrationsBaseline_Fresh` · pkg `shingoedge/store` · run `-run '^TestOpenSeedsSchemaMigrationsBaseline_Fresh$'` · `shingo-edge/store/versioned_migration_test.go:22` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: a fresh file records the whole chain → TestBorn_RecordsEveryVersion
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOpenSeedsSchemaMigrationsBaseline_Aged`
- test: `TestOpenSeedsSchemaMigrationsBaseline_Aged` · pkg `shingoedge/store` · run `-run '^TestOpenSeedsSchemaMigrationsBaseline_Aged$'` · `shingo-edge/store/versioned_migration_test.go:58` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: tables with no version table are adopted at v1 → reversed by the retirement: TestBoot_TheFilesAStartTakes refuses them, naming v0.19.0
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestEdgeSchemaBinLandedIsThePlacedSeqMigration`
- test: `TestEdgeSchemaBinLandedIsThePlacedSeqMigration` · pkg `shingoedge/store` · run `-run '^TestEdgeSchemaBinLandedIsThePlacedSeqMigration$'` · `shingo-edge/store/versioned_migration_test.go:190` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the landing gate's number is the placed_seq migration's → TestSchema_EveryBornDatabaseCanBindALanding
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestAlterPassMatchesBaselineCreate`
- test: `TestAlterPassMatchesBaselineCreate` · pkg `shingoedge/internal/schemadump` · run `-run '^TestAlterPassMatchesBaselineCreate$'` · `shingo-edge/internal/schemadump/snapshot_test.go:345` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run it)
- assertion map: the ALTER pass and the baseline CREATE declare a column the same way → none: there is one statement of a column now, the generated baseline's (TestBaselineIsCurrent)
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestClaimCapacity_StoredColumnIsNoLongerWritten`
- test: `TestClaimCapacity_StoredColumnIsNoLongerWritten` · pkg `shingoedge/store` · run `-run '^TestClaimCapacity_StoredColumnIsNoLongerWritten$'` · `shingo-edge/store/claim_capacity_test.go:289` @ `6bd55616` · tags `none`
- code: DEAD (Edge v60 drops style_node_claims.uop_capacity)
- assertion map: no writer fills the dead claim column → none: the column is gone (TestBaselineIsCurrent); that capacity is the catalog's stays in TestClaimCapacity_ResolvesFromCatalogNotTheStoredCopy
- mutation: not run (the column it pinned is dropped)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRoutingDerive_ALaneOnEachLeg`
- test: `TestRoutingDerive_ALaneOnEachLeg` · pkg `shingoedge/www` · run `-run '^TestRoutingDerive_ALaneOnEachLeg$'` · `shingo-edge/www/claim_leg_writers_test.go:394` @ `6bd55616` · tags `none`
- code: DEAD (the Edge's chain is retired at v59 and deleted: no database this build accepts can run v25)
- assertion map: v25's backfill derives a lane on each leg → none for the one-time move; every live writer handed a lane stays in this file's other censuses
- mutation: not run (the code it pinned is deleted, not weakened)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestEdgeHeartbeatAck_BinWatchGolden`
- test: `TestEdgeHeartbeatAck_BinWatchGolden` · pkg `shingo/protocol` · run `-run '^TestEdgeHeartbeatAck_BinWatchGolden$'` · `protocol/bins_feed_test.go` @ `6bd55616` · tags `none`
- code: DEAD (`EdgeHeartbeatAck.bin_watch` is deleted at the v0.19.0 floor: no Core fills it for an Edge that quotes the owned map, and every Edge at the floor does).
- assertion map: the ack's bytes, key order and the null rule → `TestOwned_AbsenceOnTheWire` "an ack with no owned answer", less `claims`; the three `bin_watch` renderings → nothing (the key is gone; `TestPeerWire_*` v0.19.0/EdgeHeartbeatAck says a v0.19.0 peer loses nothing else).

### DEAD — `TestH7_AnOlderCoresDeliveredNeverDisplacesADifferentCarrier`
- test: `TestH7_AnOlderCoresDeliveredNeverDisplacesADifferentCarrier` · pkg `shingoedge/engine` · run `-run '^TestH7_AnOlderCoresDeliveredNeverDisplacesADifferentCarrier$'` · `shingo-edge/engine/carrier_handoff_pending_test.go` @ `6bd55616` · tags `none`
- code: DEAD (`landFromOldCore`, the older Core's bind from order.delivered, is deleted at the v0.19.0 floor).
- assertion map: a delivered never displaces a different carrier (bin and count) → `TestH5_ADeliveredNeverDisplacesADifferentCarrier`, same assertion; onto an empty seat it binds → nothing (that bind is what went; `TestFloorWire_ADeliveredWithLandingSentIsTheOrdersAlone` pins the empty seat left empty, `TestControlH_EmptySeatLandingSeedsCoresCount` the landing's bind).

### DEAD — `TestHandleDelivered_FallbackCarriesThePayload`
- test: `TestHandleDelivered_FallbackCarriesThePayload` · pkg `shingoedge/orders` · run `-run '^TestHandleDelivered_FallbackCarriesThePayload$'` · `shingo-edge/orders/manager_db_test.go` @ `6bd55616` · tags `none`
- code: DEAD (`OrderDelivered.bin_payload_code` is deleted at the v0.19.0 floor: only `landFromOldCore` read it).
- assertion map: one fallback for an order with no Edge row → `TestHandleDelivered_FallbackNamesTheCarrierAndNode`, which adds the bin and node; the carrier's part on that path → `TestFallbackDelivered_RecordsTheCarrier`, through the landing that now carries it.

### DEAD — `TestHandleDeliveredWithExpiry_StoresStagedExpireAt`
- test: `TestHandleDeliveredWithExpiry_StoresStagedExpireAt` · pkg `shingoedge/orders` · run `-run '^TestHandleDeliveredWithExpiry_StoresStagedExpireAt$'` · `shingo-edge/orders/manager_db_test.go` @ `6bd55616` · tags `none`
- code: DEAD (`OrderDelivered.staged_expire_at` and its writer are deleted at the v0.19.0 floor: no Core sends it, staging no longer expires).
- assertion map: the order goes delivered → `TestFloorWire_ADeliveredWithLandingSentIsTheOrdersAlone`; the expiry is stored → nothing (no writer). An old row's value still read → the store's order round-trip test.

### DEAD — `TestHandleDeliveredWithExpiry_MissingOrder`
- test: `TestHandleDeliveredWithExpiry_MissingOrder` · pkg `shingoedge/orders` · run `-run '^TestHandleDeliveredWithExpiry_MissingOrder$'` · `shingo-edge/orders/manager_db_test.go` @ `6bd55616` · tags `none`
- code: DEAD (`HandleDeliveredWithExpiry` is deleted with the fields it carried).
- assertion map: an unknown order is an error → `TestHandleDeliveredNotice_MissingOrder`, the same assertion on the wire's handler.

### DEAD — `TestPinH7_AnOldEdgeGetsTodaysWireAddressed`
- test: `TestPinH7_AnOldEdgeGetsTodaysWireAddressed` · pkg `shingocore/service` · run `-run '^TestPinH7_AnOldEdgeGetsTodaysWireAddressed$'` · `shingo-core/service/carrier_landing_pending_docker_test.go` @ `6bd55616` · tags `docker`
- code: DEAD (`legacyBound`, the Bound for an Edge below the landing's schema, is deleted at the v0.19.0 floor).
- assertion map: one message, to the claiming station, addressed, for a set-down → `TestPinH3_TheRegisteredSchemaDoesNotDecideTheLanding`, the message now the landing; no Bound on a final drop → the same test (one landing).

### DEAD — `TestPinD19_AnOldEdgeAmongSeveralGetsItsBoundAddressed`
- test: `TestPinD19_AnOldEdgeAmongSeveralGetsItsBoundAddressed` · pkg `shingocore/service` · run `-run '^TestPinD19_AnOldEdgeAmongSeveralGetsItsBoundAddressed$'` · `shingo-core/service/carrier_landing_pending_docker_test.go` @ `6bd55616` · tags `docker`
- code: DEAD (the same arm).
- assertion map: each Edge of the last arm is told, addressed, once → `TestPinD19_EveryEdgeOnTheLastArmGetsTheLanding`, both by the landing.

### DEAD — `TestDispatcher_IncompleteFakeDoesNotSatisfy`
- test: `TestDispatcher_IncompleteFakeDoesNotSatisfy` · pkg `shingocore/messaging` · run `-run '^TestDispatcher_IncompleteFakeDoesNotSatisfy$'` · `shingo-core/messaging/dispatcher_test.go:188` @ `d2686a1d` · tags `none`
- code: DEAD (it asked whether a struct with no methods implements a seven-method interface, which no tree that compiles can answer yes to)
- assertion map: a struct without the handlers does not satisfy Dispatcher → the compiler, at the assertion beside the interface (`shingo-core/messaging/dispatcher.go:36`); the method set → `TestDispatcherInterface_HasAllSevenOrderHandlers`, which is unchanged
- mutation: two, at `d18ae20d`, which still has the test. An eighth method on the interface → the build fails at the assertion and at the test's fake (cannot use ... as Dispatcher value: missing method). The interface emptied → the build fails at core_handler's seven calls. Neither tree builds, so the deleted test could not report either. Unmutated it passes.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestCarrierKeysPin_EveryPinShapeKeyed`
- test: `TestCarrierKeysPin_EveryPinShapeKeyed` · pkg `shingocore/engine` · run `-run '^TestCarrierKeysPin_EveryPinShapeKeyed$'` · `shingo-core/engine/carrier_keys_pin_docker_test.go:200` @ `d2686a1d` · tags `docker`
- code: DUP (the plain leg of each of its 27 shapes; the test stays)
- assertion map: the plain run and its own checks → `TestBlockRecordPin_TheWireAndTheFinish`, the same run function on the same fixture; every comparison of the keyed run against the plain one → the same comparison against that test's pinned transcript. Added: each pinned shape has exactly one prediction.
- mutation: a wait sending its lift's key → old and new both red with the same fault (the wait in front of the lift went out jackload_default, want wait_default); a line changed beyond its binTask → both red; a break at a plant with no key → the block-record pin red in both; a prediction removed → the new test red (26 predictions for the 27 shapes). A break that shows only with no key now fails the block-record pin alone.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestLoaderPlacementPicks`
- test: `TestLoaderPlacementPicks` · pkg `shingocore/dispatch` · run `-run '^TestLoaderPlacementPicks$'` · `shingo-core/dispatch/loader_place_picks_docker_test.go:365` @ `d2686a1d` · tags `docker`
- code: DUP (one table row, buffer-walk with the home's carrier in flight; the test stays)
- assertion map: that row's placement, hold and want → the home-source row with the same three values. The point column is only the subtest's label.
- mutation: none run (the two rows' inputs are identical, so whatever fails one fails the other)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestProducePartials_TheLineFinishesItsPartial`
- test: `TestProducePartials_TheLineFinishesItsPartial` · pkg `shingo/integration/scenarios` · run `-run '^TestProducePartials_TheLineFinishesItsPartial$'` · `integration/scenarios/produce_partials_pin_test.go:473` @ `d2686a1d` · tags `docker`
- code: DEAD (three manual_swap skips over the configurable swap modes, which do not list it; this test's, and the two in the tables behind `TestProducePartialsPin_LiftDoors`; the tests stay)
- assertion map: every assertion kept; the subtest set is the same with the skips and without. That manual_swap is not configurable → `TestValidateNodeClaim_ManualSwapIsNotAConfigurableInput`
- mutation: none (no assertion moved)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestCompound_AdvanceSkipsFailedChild_PrematureCompletion`
- test: `TestCompound_AdvanceSkipsFailedChild_PrematureCompletion` · pkg `shingocore/engine` · run `-run '^TestCompound_AdvanceSkipsFailedChild_PrematureCompletion$'` · `shingo-core/engine/engine_compound_test.go:783` @ `d2686a1d` · tags `docker`
- code: STRENGTHEN (it skipped: child 2 had gone out before the test broke it)
- assertion map: the parent is not confirmed over a failed child → kept, and now reached; the blocker is claimed → the blocker lies at its shuffle slot unclaimed (the old assertion had never run, and the confirmed unbury releases that claim). Added: child 2 failed on its missing source node; the parent is neither terminal nor left reshuffling.
- mutation: the chapter end's stopped-short arm skipped → red (parent confirmed despite a failed child); the empty-source arm deleted → red (child 2 failed as a config failure). The old test skipped. Not pinned: the advance that follows the failure, which stays green when removed.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestDrainer_DeadLetter`
- test: `TestDrainer_DeadLetter` · pkg `shingo/protocol/outbox` · run `-run '^TestDrainer_DeadLetter$'` · `protocol/outbox/drainer_test.go:192` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: one retry increment → kept, for both attempts. Added: only the last attempt is reported dead-lettered, and neither is acked.
- mutation: five, each red at tip: the limit moved either way, the report removed, the increment removed, a dead letter acked. The old test was run on one of them, the report removed, and passed.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestSetFireAlarm`
- test: `TestSetFireAlarm` · pkg `shingocore/rds` · run `-run '^TestSetFireAlarm$'` · `shingo-core/rds/firealarm_test.go:92` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: no error → kept. Added: the request on the wire, for a trigger and for a clear with auto-resume.
- mutation: on sent inverted, on dropped, auto-resume dropped → each red at tip. The old test was run on the first and passed.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestMoveToTransit_Idempotent`
- test: `TestMoveToTransit_Idempotent` · pkg `shingocore/service` · run `-run '^TestMoveToTransit_Idempotent$'` · `shingo-core/service/bin_service_transit_test.go:61` @ `d2686a1d` · tags `docker`
- code: STRENGTHEN
- assertion map: two nil errors → kept. Added: the whole stored row is the same after the second move.
- mutation: the lift's already-in-transit guard removed → red at tip (the second move wrote to the bin); the old test survived
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestRecoveryFleetRefusalStaysTerminal`
- test: `TestRecoveryFleetRefusalStaysTerminal` · pkg `shingocore/engine` · run `-run '^TestRecoveryFleetRefusalStaysTerminal$'` · `shingo-core/engine/carried_bin_recovery_lane_park_docker_test.go:26` @ `d2686a1d` · tags `docker`
- code: STRENGTHEN
- assertion map: the operator gets an error → kept. Added: the recovery order is failed, with the fleet's refusal as its detail.
- mutation: the arm answering over a live row, parking it, failing it as a claim refusal → each red at tip (pending, queued, the wrong detail). The old test was run on the first and passed.
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestHTTPError`
- test: `TestHTTPError` · pkg `shingocore/rds` · run `-run '^TestHTTPError$'` · `shingo-core/rds/client_test.go:283` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: an error → an APIError carrying the status the server sent.
- mutation: the client's two status checks removed → red at tip (rds decode: invalid character, want the status check's refusal); the old test passed, because the same body fails the decode
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestGetBinDetails_ServerError`
- test: `TestGetBinDetails_ServerError` · pkg `shingocore/rds` · run `-run '^TestGetBinDetails_ServerError$'` · `shingo-core/rds/bins_test.go:94` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestUnbindGoods_ServerError`
- test: `TestUnbindGoods_ServerError` · pkg `shingocore/rds` · run `-run '^TestUnbindGoods_ServerError$'` · `shingo-core/rds/containers_test.go:81` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestDisableLift_ServerError`
- test: `TestDisableLift_ServerError` · pkg `shingocore/rds` · run `-run '^TestDisableLift_ServerError$'` · `shingo-core/rds/devices_test.go:274` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestOccupyMutexGroup_HTTPError`
- test: `TestOccupyMutexGroup_HTTPError` · pkg `shingocore/rds` · run `-run '^TestOccupyMutexGroup_HTTPError$'` · `shingo-core/rds/mutex_test.go:49` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestGetMutexGroupStatus_HTTPError`
- test: `TestGetMutexGroupStatus_HTTPError` · pkg `shingocore/rds` · run `-run '^TestGetMutexGroupStatus_HTTPError$'` · `shingo-core/rds/mutex_test.go:139` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestUploadScene_HTTPError`
- test: `TestUploadScene_HTTPError` · pkg `shingocore/rds` · run `-run '^TestUploadScene_HTTPError$'` · `shingo-core/rds/scenes_test.go:90` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestGetSimStateTemplate_HTTPError`
- test: `TestGetSimStateTemplate_HTTPError` · pkg `shingocore/rds` · run `-run '^TestGetSimStateTemplate_HTTPError$'` · `shingo-core/rds/simulation_test.go:55` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestUpdateSimState_HTTPError`
- test: `TestUpdateSimState_HTTPError` · pkg `shingocore/rds` · run `-run '^TestUpdateSimState_HTTPError$'` · `shingo-core/rds/simulation_test.go:115` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestGetProfiles_HTTPError`
- test: `TestGetProfiles_HTTPError` · pkg `shingocore/rds` · run `-run '^TestGetProfiles_HTTPError$'` · `shingo-core/rds/system_test.go:45` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestGetLicenseInfo_HTTPError`
- test: `TestGetLicenseInfo_HTTPError` · pkg `shingocore/rds` · run `-run '^TestGetLicenseInfo_HTTPError$'` · `shingo-core/rds/system_test.go:139` @ `d2686a1d` · tags `none`
- code: STRENGTHEN
- assertion map: as `TestHTTPError`' row
- mutation: as `TestHTTPError`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestCatid4x2_S8_CountedSlotStopsASiblingMoves`
- test: `TestCatid4x2_S8_CountedSlotStopsASiblingMoves` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S8_CountedSlotStopsASiblingMoves$'` · `integration/scenarios/catid_4x2_slot_test.go:48` @ `d2686a1d` · tags `docker`
- code: TIMING (the slot watch's passes are fired by the scenario)
- assertion map: the item within one watch interval of the move → at the watch's first pass after the move, and not before it; a read of the struct within the interval → each fired pass read the struct; the minute → `TestSlotWatch_TheDefaultClock`; every other assertion kept
- mutation: the interval at 2 min → the pin red (want a minute); the pass taking the tick's time → the pin red
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestCatid4x2_S4_JumpWithNoChangeover`
- test: `TestCatid4x2_S4_JumpWithNoChangeover` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S4_JumpWithNoChangeover$'` · `integration/scenarios/catid_4x2_jump_test.go:33` @ `d2686a1d` · tags `docker`
- code: TIMING (the tapped half's stability window is 10 s; untapped keeps 60)
- assertion map: nothing moved after a 62 s sleep → nothing moved after the monitor's logged decision on the jumped part; the trigger by prefix → the exact auto-catid; the 60 s → `TestCatidWindow_SixtySecondsOnEveryTracker` and the untapped half
- mutation: the window at 10 min → red waiting for that decision; the window at 2 min → the pin red
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestCatid4x2_S7_Restart`
- test: `TestCatid4x2_S7_Restart` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S7_Restart$'` · `integration/scenarios/catid_4x2_restart_test.go:20` @ `d2686a1d` · tags `docker`
- code: TIMING (the stability window is 10 s)
- assertion map: still open after a 62 s sleep → still open after the refused declaration logged since the restart, with no counted-part force logged since it; every other assertion kept
- mutation: the window at 10 min → red waiting for that decision; the window at 1 s → red (it closed before the restart the case is about)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestCatid4x2_S9_HandPlacedCart`
- test: `TestCatid4x2_S9_HandPlacedCart` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S9_HandPlacedCart$'` · `integration/scenarios/catid_4x2_handplaced_test.go:26` @ `d2686a1d` · tags `docker`
- code: TIMING (both halves' stability window is 10 s)
- assertion map: as `TestCatid4x2_S4_JumpWithNoChangeover`' row
- mutation: as `TestCatid4x2_S4_JumpWithNoChangeover`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestPinChangeover_ACommonPositionIsResuppliedWhileOpen`
- test: `TestPinChangeover_ACommonPositionIsResuppliedWhileOpen` · pkg `shingo/integration/scenarios` · run `-run '^TestPinChangeover_ACommonPositionIsResuppliedWhileOpen$'` · `integration/scenarios/catid_4x2_common_test.go:27` @ `d2686a1d` · tags `docker`
- code: TIMING (both halves' stability window is 10 s)
- assertion map: the trigger by prefix → the exact auto-catid; every other assertion kept; the 60 s → `TestCatidWindow_SixtySecondsOnEveryTracker` and `TestCatid4x2_S2_LateCutover`, which keeps it
- mutation: either constructor's copy of the window removed → that pin red
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestKanbanRig_WalkCounts`
- test: `TestKanbanRig_WalkCounts` · pkg `shingocore/cmd/seeddev` · run `-run '^TestKanbanRig_WalkCounts$'` · `shingo-core/cmd/seeddev/kanban_rig_docker_test.go:807` @ `d2686a1d` · tags `docker`
- code: TIMING (the rig's waits before a counted window)
- assertion map: wait until the store is quiet → fail if a statement reaches the store with nobody driving the rig, before the intake door, the CLEAR's door and the parked arm; the waits before a tick and a build are gone; every budget kept
- mutation: Engine.Stop without the sourceability monitor's stop → red (statements reached the store with nobody driving the rig)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestKanbanRig_R1_SteadyLoop`
- test: `TestKanbanRig_R1_SteadyLoop` · pkg `shingocore/cmd/seeddev` · run `-run '^TestKanbanRig_R1_SteadyLoop$'` · `shingo-core/cmd/seeddev/kanban_rig_docker_test.go:448` @ `d2686a1d` · tags `docker`
- code: TIMING
- assertion map: as `TestKanbanRig_WalkCounts`' row
- mutation: as `TestKanbanRig_WalkCounts`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### TIMING — `TestKanbanPin_TheClearCostsWhatItCost`
- test: `TestKanbanPin_TheClearCostsWhatItCost` · pkg `shingocore/cmd/seeddev` · run `-run '^TestKanbanPin_TheClearCostsWhatItCost$'` · `shingo-core/cmd/seeddev/kanban_pins_v5_docker_test.go:394` @ `d2686a1d` · tags `docker`
- code: TIMING
- assertion map: as `TestKanbanRig_WalkCounts`' row
- mutation: as `TestKanbanRig_WalkCounts`' row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestCatid4x2_S2_LateCutover_GreenGate_ProductionWindow`
- test: `TestCatid4x2_S2_LateCutover_GreenGate_ProductionWindow` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S2_LateCutover_GreenGate_ProductionWindow$'` · `integration/scenarios/catid_4x2_late_cutover_test.go:41` @ `2291c21a` · tags `docker`
- code: FOLD (removed by the owner's ruling, 2026-11-23: "if it works just remove them and put in removal candidates theyre out")
- assertion map: every assertion is `s2LateCutover`'s, which its twin `TestCatid4x2_S2_LateCutover/green_gate` (`integration/scenarios/catid_4x2_late_cutover_test.go:21`) still makes, the same body at `w6ShortWindow`. What only this leaf held was the order of events at production's 60 s window: open on the read before the window, completed by `auto-catid` on the read that closes it, one decision, the counted part's force meeting a green gate. That is `TestCatidMonitor_GreenGateCompletesAtTheProductionWindow` (`shingo-edge/engine/catid_engine_clock_test.go:544`), on the engine's manual clock with the monitor's own loop and the real door, at production values. Its comment's claim that the 60 s window "equals the monitor's retry of a refused cutover ..., an order of events its 10 s twin is not in" did not hold: its recorded runs decided once, at the declaration, with no refusal and so no retry, and the twin logs the same decision line.
- mutation: `autoArmStableWindow` (`shingo-edge/engine/plc_catid_monitor.go:32`) at `60*time.Second - plcPollInterval` · survivor red: `go test -count=1 -tags lockcheck -run '^TestCatidMonitor_GreenGateCompletesAtTheProductionWindow$' ./engine/` (shingo-edge) → `catid_engine_clock_test.go:554: 59.5 s after the change: changeover completed by "auto-catid", 1 decisions; want it open and none: the window is 60 s`; at `60*time.Second + plcPollInterval` → `catid_engine_clock_test.go:560: 60 s after the change: changeover active by "", the process on 1; want completed by auto-catid onto B (2)`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `catid_4x2_late_cutover_test.go` (the twin's comment), `catid_4x2_cell_test.go` (`w6ShortWindow`'s comment; `w6ProductionWindow` removed with its last caller), `.github/workflows/integration.yml` (the slice comment's count)
- verified at: the commit that adds this row

### FOLD — `TestCatid4x2_S2_LateCutover_RedGate_ProductionWindow`
- test: `TestCatid4x2_S2_LateCutover_RedGate_ProductionWindow` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S2_LateCutover_RedGate_ProductionWindow$'` · `integration/scenarios/catid_4x2_late_cutover_test.go:48` @ `2291c21a` · tags `docker`
- code: FOLD (removed by the owner's ruling, 2026-11-23, as the green gate's row)
- assertion map: every assertion is `s2LateCutover`'s, which its twin `TestCatid4x2_S2_LateCutover/red_gate` (`catid_4x2_late_cutover_test.go:21`) still makes at `w6ShortWindow`, the held leg's logged strokes and fresh landing included (also `TestPinForcedCutover_AHeldBackLegsStrokesAreLogged`, `shingo-edge/engine/catid_force_held_leg_test.go:24`). The order of events at production's window → `TestCatidMonitor_RedGateForcedAtTheProductionWindow` (`shingo-edge/engine/catid_engine_clock_test.go:577`): counted before the window (the order this leaf's runs were in), `auto-catid-forced` on the read that closes it, past the leg, the leg left running; counted only after it, refused at 60 s, decided again at 120 s (the window plus `cutoverRetryInterval`) and not a read sooner, then forced on the monitor's read after the first counted incoming part, not on the poll's stroke.
- mutation: `autoArmStableWindow` a read early, as the green gate's row → `catid_engine_clock_test.go:613: 59.5 s after the change: changeover completed by "auto-catid-forced", 1 decisions; want it open after 0`; a read late → `:615: 60 s after the change: changeover active by "" (notes "test changeover"); want completed by auto-catid-forced past the leg onto B`; `cutoverRetryInterval` (`plc_catid_monitor.go:35`) at `time.Minute - plcPollInterval` → `:632: a minute less a read after the refusal: changeover active by "", 2 decisions; want it open after 1`; at `time.Minute + plcPollInterval` → `:634: a minute after the refusal: changeover active by "", 1 decisions; want it open after 2`; the force on the poll (`noteCountedTick`, `catid_attribute.go:131`, also deciding on the caller's goroutine) → `:641: the first counted incoming part, before the monitor reads again: changeover completed by "auto-catid-forced", 3 decisions; want it open after 2`. Each run `-run '^TestCatidMonitor_RedGateForcedAtTheProductionWindow$/^counted_(before_the_window
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the green gate's row
- verified at: the commit that adds this row

### FOLD — `TestCatid4x2_S4_JumpWithNoChangeover_Untapped_ProductionWindow`
- test: `TestCatid4x2_S4_JumpWithNoChangeover_Untapped_ProductionWindow` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S4_JumpWithNoChangeover_Untapped_ProductionWindow$'` · `integration/scenarios/catid_4x2_jump_test.go:43` @ `2291c21a` · tags `docker`
- code: FOLD (removed by the owner's ruling, 2026-11-23, as the green gate's row)
- assertion map: every assertion is `s4Jump`'s untapped half, which its twin `TestCatid4x2_S4_JumpWithNoChangeover/untapped` (`integration/scenarios/catid_4x2_jump_test.go:24`) still makes at `w6ShortWindow`. That nothing moves past production's 60 s window → `TestCatidMonitor_NoChangeoverMovesNothingPastTheProductionWindow` (`shingo-edge/engine/catid_engine_clock_test.go:660`): the monitor's "nothing moves" line once, on the read that closes the window and not before; decided again on two pokes, at 180 s the process on A, no changeover row, no order, the line not repeated, the wrong-part item red offering the changeover. Also `TestAutoSwitch_NeverSwitchesWithoutAChangeover` (`catid_autoswitch_test.go:58`) in every mode.
- mutation: `autoArmStableWindow` a read early → `catid_engine_clock_test.go:680: 59.5 s after the jump: "CATID 1002 counted, which only Style-P3-TO runs, with no changeover open — nothing moves" said 1 times, want not yet: the window is 60 s`; the old automatic switch at the decision (`plc_catid_monitor.go:925` also calling `SetActiveStyle`) → `:686: 60 s after the jump: the process runs 2, want A (1): nothing switches without a changeover`; the line raised on every decision (`raiseOnce` dropped there) → `:696: 180 s after the jump: "..." said 3 times, want once however often it is decided`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `catid_4x2_jump_test.go` (the twin's comment); the rest as the green gate's row
- verified at: the commit that adds this row

### FOLD — `TestCatid4x2_S5_UnmappedPart`
- test: `TestCatid4x2_S5_UnmappedPart` · pkg `shingo/integration/scenarios` · run `-run '^TestCatid4x2_S5_UnmappedPart$'` · `integration/scenarios/catid_4x2_unmapped_test.go:23` @ `2291c21a` · tags `docker`
- code: FOLD (removed by the owner's ruling, 2026-11-23, as the green gate's row)
- assertion map: → `TestCatidMonitor_UnmappedPartAtTheProductionVerifyWindow` (`shingo-edge/engine/catid_engine_clock_test.go:714`), at the real `postCutoverVerifyWindow` on the engine's manual clock: 1003's strokes during the changeover held whole on one node-0 row, no cart drawn (`unmapped:37-43`); the CUTOVER completes, `manual` (`:45-50`); the watch closes on the read two minutes after it and not before, recording end_catid 1003 and flagging it, and the strip suggests the changeover's to-style on that changeover (`:53-66`); the pin lands (`:67`); the Charge's preview names every position's cart with nothing refused, the Charge draws the held count from each, hands the sink each cart's delta stamped its part, and emits no counter delta (`:68-71`); a later 1004 held whole, written off, nothing drawn (`:73-84`). Across the bus: the Charge walks the same `walkTick` → `inventoryDelta.Consumed` a counted stroke does (`shingo-edge/engine/catid_holds.go:114-129`), whose draws every staying w6 leaf's cart ledger follows to Core's carts; an unmapped part's held counts in the ledger and the record after a cutover, and every order confirmed → `TestCatid4x2_S6_MixedCell` (`integration/scenarios/catid_4x2_mixed_test.go:20`); a write-off draws nothing to send (`TestHold_WriteOffChargesNothing`, `shingo-edge/engine/catid_holds_test.go:258`); no second record from a Charge (`TestHold_ReleaseNeverReemitsTheDelta`, `:327`). Its record-only `triggered_by` note (the recorder's G16) is S6's alone now.
- mutation: `postCutoverVerifyWindow` (`shingo-edge/engine/catid_post_cutover.go:26`) at `2*time.Minute - plcPollInterval` → `catid_engine_clock_test.go:757: 119.5 s after the CUTOVER: end "1003", flag "1003"; want the watch still open: it is two minutes`; at `2*time.Minute + plcPollInterval` → `:764: 120 s after the CUTOVER: end "", flag ""; want 1003 recorded and flagged`; nothing held for an unmapped part (`holdHeldTick` not called, `wiring_counter_delta.go:207`) → `:735: 1003's strokes: holds [], want one open node-0 row of 4`; a Charge that draws nothing (`chargeHold` returning 0, `catid_holds.go:114`) → `:796: after the Charge P3-NODE's B cart reads 40, want 36`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `drawnNow` moved to `catid_4x2_cell_test.go` (the twin's untapped half calls it); the S5-only helpers (`wantCharged`, `chargeHold`, `writeOffHold`, `pin`) removed with it; `integration/harness/recorder.go` (its notes are S6's TriggeredBy alone)
- verified at: the commit that adds this row

### DUP — `TestProducePartialsPin_LiftDoors`
- test: `TestProducePartialsPin_LiftDoors` · pkg `shingo/integration/scenarios` · run `-run '^TestProducePartialsPin_LiftDoors$/^request/(single_robot|sequential|two_robot_press_index)/(bare|empty)$'` · `integration/scenarios/produce_partials_pin_test.go:365` @ `10f1b27f` · tags `docker`
- code: DUP (six table rows, `request/{single_robot,sequential,two_robot_press_index}/{bare,empty}`; the test and `request/two_robot/{bare,empty}` stay). Removal list B6 (`work/loc-census-2026-11-20/REMOVAL-CANDIDATES.md`), approved by the owner 2026-11-23 "if they truly are dead"
- assertion map: each row asserted `refused` (`produce_partials_pin_test.go:373-375`; the door `:198-206`). The refusal is the request's no-parts check (`shingo-edge/engine/operator_produce.go:170-173`), which reads no swap mode; the carrier class is Core's bin row, which reaches the Edge through `BinsPush`, not the bus. The recorder (T20) shows one orders view (`c629c17045b0`) in 16 of 16 runs and one delivered transcript (`edge.register`, `edge.registered`) in 11 of 11 across all eight cells. End to end → `request/two_robot/{bare,empty}` (kept, the same body). Per mode at the Edge: single_robot → `TestRequestCensus` row `shingo-edge/engine/request_census_test.go:247`; sequential → the row added before this removal, `:254`; the press → `TestRequest_ColdPressWithFullCell/produce request refuses` (`shingo-edge/engine/produce_prime_test.go:160-174`)
- mutation: the refusal dropped for every mode (`if false && plan.Chain.Count() == 0`, `operator_produce.go:171`) · existing guards red: `go test -count=1 -tags lockcheck -run '^(TestRequestCensus|TestRequest_ColdPressWithFullCell)$' ./engine/` (shingo-edge) → `request_census_test.go:286: got {...} refused "", want {...} refused "has no parts to finalize"` (`produce/single_robot/produce_request/occupied/count_0`) and `produce_prime_test.go:169: produce request = <nil>, want the no-parts refusal`; the refusal skipped for sequential alone (`&& claim.SwapMode != protocol.SwapModeSequential`) · the new row red, `request_census_test.go:286` (`produce/sequential/produce_request/occupied/count_0`), the single_robot row green. A removed row would have reported `accepted` on either (`produce_partials_pin_test.go:200-205`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (a comment at the two_robot rows names the Edge guards)
- verified at: the commit that adds this row

### DUP — `TestProducePartialsPin_LiftDoors`
- test: `TestProducePartialsPin_LiftDoors` · pkg `shingo/integration/scenarios` · run `-run '^TestProducePartialsPin_LiftDoors$/^material$/^two_robot$/^(bare|empty)$'` · `integration/scenarios/produce_partials_pin_test.go:365` @ `10f1b27f` · tags `docker`
- code: DUP (two table rows, `material/two_robot/{bare,empty}`; the test stays). Removal list B7, approved by the owner 2026-11-23 "if they truly are dead"
- assertion map: both asserted `at=KSR-DEST uop=0 part=- ledger=clear_and_claim cms=0` (rows `produce_partials_pin_test.go:317-320`, the door `:212-231`), the string `TestProducePartialsPin_MaterialPageCountOnAConsumeLine` (`:384-415`) asserts for a consume line's carrier of 40 released at 0. The recorder (T20) shows one orders view (`9cbc745a95ac`) in 16 of 16 runs and one delivered transcript, `remaining_uop: 0` included, in 11 of 11 for the three. What differed was off the bus: Core's bin before the door, and the Edge's role and branch. Core's clear at 0 → `TestPhase0_UOPBranch_PostState/zero_uop_clear_and_claim` (`shingo-core/dispatch/phase0_characterization_test.go:173`), the ledger row → `service/uid_under_actor_census_test.go:242-243`. The produce seat's 0 on the move, through `commitMaterial`'s cache branch (`shingo-edge/engine/release_commit.go:638`; the consume cell types its count, the override branch `:635`) → `TestProducePartials_TheMaterialPageSendsALineCountedAtNothing` (`shingo-edge/engine/produce_partials_edge_pin_test.go:80`), added before this removal
- mutation: the cache branch at `> 0` (`release_commit.go:638`) · new guard red: `go test -count=1 -tags lockcheck -run '^TestProducePartials_' ./engine/` (shingo-edge) → `produce_partials_edge_pin_test.go:98: the move carries remaining <nil>, want the line's 0`; `TestReleasePins`, `TestReleaseMatrix` green on it · the removed rows red on it: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestProducePartialsPin_(LiftDoors|MaterialPageCountOnAConsumeLine)$/^material$/^two_robot$/^(bare|empty)$' ./scenarios/` (integration) → bare `got at=KSR-DEST uop=0 part=- ledger=- cms=0`, empty `got at=KSR-DEST uop=0 part=KSR-PA ledger=- cms=0`, each `want at=KSR-DEST uop=0 part=- ledger=clear_and_claim cms=0`; the consume test green
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (the material rows' comment names the three guards)
- verified at: the commit that adds this row

### DUP — `TestScenario_ChangeoverStart_WithAChangingPositionAlreadyEmpty`
- test: `TestScenario_ChangeoverStart_WithAChangingPositionAlreadyEmpty` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_ChangeoverStart_WithAChangingPositionAlreadyEmpty$/^single_robot$'` · `integration/scenarios/changeover_start_lift_only_test.go:271` @ `10f1b27f` · tags `docker`
- code: DUP (one table row, `single_robot`; the test and its `sequential`, `two_robot` and `two_robot_press_index` rows stay). Removal list B8, approved by the owner 2026-11-23 "if they truly are dead"
- assertion map: every assertion is the shared body's (`emptyByRelease` `changeover_start_lift_only_test.go:56-98`, START not refused `:296-300`, `runChangeoverTo` `:142-223`), which `two_robot` still runs; the Edge-local parts (seat, changeover row, style, gate) were asserted identically in both. The recorder (T20) shows one orders view (`74efd9d022b4`) in 16 of 16 runs and one delivered transcript in 11 of 11. The one mode-dependent decision, the empty seat's Swap planned as an Add (`ApplyNodeState`, `shingo-edge/engine/changeover.go:613-614`; the Add plan reads no swap mode, `changeover_planner.go:436-458`) → `TestApplyNodeState` rows "single_robot swap, no bin: just deliver" and "two_robot swap, no bin: just deliver" (`shingo-edge/engine/changeover_already_done_test.go:52-53`), added before this removal
- mutation: the empty rule skipped for single_robot (`changeover.go:613`, `&& d.ToClaim.SwapMode != protocol.SwapModeSingleRobot`) · new rows red: `go test -count=1 -tags lockcheck -run '^TestApplyNodeState$' ./engine/` (shingo-edge) → `changeover_already_done_test.go:73: single_robot swap, no bin: just deliver: situation swap done false, want add done false` · the removed row red on it: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_ChangeoverStart_WithAChangingPositionAlreadyEmpty$/^(single_robot|two_robot)$' ./scenarios/` (integration) → `changeover_start_lift_only_test.go:300: timed out waiting for: single_robot: the changeover's legs done and its gate open` (the swap `reserve-holding` at Core); `two_robot` green
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the test's header comment (one case per position shape; single_robot's guard named)
- verified at: the commit that adds this row

### DUP — `TestScenario_PressMatrix`
- test: `TestScenario_PressMatrix` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_PressMatrix$/^two_robot_press_index$/^(consume|produce)$/^flipped$/^(changeover|cold)$'` · `integration/scenarios/press_matrix_test.go:199` @ `10f1b27f` · tags `docker`
- code: DUP (three cells, `two_robot_press_index/{consume,produce}/flipped/changeover` and `two_robot_press_index/produce/flipped/cold`, now skipped by the matrix's own rule as not existing, with their reasons; the test and the unflipped cells stay). Removal list B10, approved by the owner 2026-11-23 "if they truly are dead"
- assertion map: each ran the same code as its unflipped twin (`pmCold` `press_matrix_test.go:846-850`, `pmChangeoverIntoVacant` `:917-921` at the base), and the flip (`refill_by` Robot 2) is Edge-local with no wire field. The recorder (T20) shows the orders views equal in 16 of 16 runs (`ca73922acec8`, `c4666e4bd671`, `38837ae05af3`); delivered transcripts one for cold in 11 of 11, overlapping bands for the changeovers. The unflipped cells keep every assertion end to end. That the flip shapes nothing these cells make → `pmPressFlipShapesNothing` (`press_matrix_test.go:277`, called from `TestScenario_PressMatrix_TheCellsThatDoNotExist`), added before this removal: the cold press's plan less the swap its request drops, and the into-vacant changeover's per-position plan (an Add each), equal flipped and unflipped. The reasons the skips give: `pmFlipColdNoSwap`, `pmFlipVacantPress` (`:104-108`)
- mutation: a flipped press primes nothing (`shingo-edge/engine/vacant_line.go:144`, `&& claim.RefillBy.OrDefault() != protocol.RefillByIndexRobot`) · guard red: `press_matrix_test.go:250: the flip changed the cold press's plan beyond the swap its request drops: flipped {... Prime:[]}, unflipped {... Prime:[KSR-DECK]}` · the removed cold cell red on it: `one tap on a cold press refused: node KSR-LINE has no parts to finalize`; `produce/unflipped/cold` green. The empty-seat rule skipped when flipped (`shingo-edge/engine/changeover.go:613`, `&& d.ToClaim.RefillBy.OrDefault() != protocol.RefillByIndexRobot`) · guard red: `press_matrix_test.go:250: consume: the flip changed the plan of a changeover into the vacant press` (and produce) · the removed changeover cells red on it: `press_matrix_test.go:1003: START into a vacant press: legs 2, to the line 0, to the paired position 0, other 0; want an Add to each position and no leg`; the unflipped changeover cells green. Each run `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_PressMatrix(_TheCellsThatDoNotExist)?$/^two_robot_press_index$/^(consume|produce)$/^(flipped|unflipped)$/^(cold|changeover)$' ./scenarios/` (integration). A plant the guard caught and these cells did not (the flipped press not split per position, `changeover.go:152`: still one Add per position) was not counted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none here; the guard's commit rewrote `TestScenario_PressMatrix_TheCellsThatDoNotExist`'s comment (what it pins)
- verified at: the commit that adds this row

### COST — `TestBudget_ScannerPass`
- test: `TestBudget_ScannerPass` · pkg `shingocore/engine` · run `-run '^TestBudget_ScannerPass$'` · `shingo-core/engine/scanner_pass_budget_docker_test.go:67` @ `10f1b27f` · tags `docker`
- code: COST (out of every gate, not deleted: it skips unless `BUDGET_COUNTS` is set, the pattern of `TestReleaseCosts`, and stays the unification stream's before/after instrument)
- assertion map: none to move. Its checks are its fixture's: `MustNoErr` on setup (`:76-98`, `:150`, `:154`) and the Fatalf of `quiesce` (`:64`), the measurement's precondition. What it measures is logged (`BUDGET:` `:107`, `:140-142`, `:155`) and read by the Stage A `BUDGETS.md` (`library/unification/unification-stageA-2026-09-24/`), whose run column now sets the variable
- mutation: none can fail it (it asserts nothing) · with `BUDGET_COUNTS=1` (`go test -tags docker,lockcheck -p 1 -count=1 -v -run '^TestBudget_(ScannerPass|C2cQueuedGroupDrops|C2cGroupGateEvent|C2cGateEventLikeForLike)$' ./engine/`) it runs and prints its 14 `BUDGET:` lines, as at `10f1b27f`, every synchronous count equal (the async tails of passes 1 and 2 read 362 and 106 against 360 and 108: the tail `quiesce` waits out moves run to run); without it, `--- SKIP` at `scanner_pass_budget_docker_test.go:87`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file header (it said these run in every docker step; it now names the three that skip and the one that asserts) and the C2c section's run line
- verified at: the commit that adds this row

### COST — `TestBudget_C2cQueuedGroupDrops`
- test: `TestBudget_C2cQueuedGroupDrops` · pkg `shingocore/engine` · run `-run '^TestBudget_C2cQueuedGroupDrops$'` · `shingo-core/engine/scanner_pass_budget_docker_test.go:225` @ `10f1b27f` · tags `docker`
- code: COST (as the row of `TestBudget_ScannerPass`)
- assertion map: none to move: `MustNoErr` on setup (`:229-261`) and `quiesce` (`:64`); `BUDGET:` lines `:221`, `:271-274`, which no document quotes
- mutation: none can fail it · with `BUDGET_COUNTS=1` its 16 `BUDGET:` lines, every count equal to those at `10f1b27f`; without it, `--- SKIP` at `:246`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the row of `TestBudget_ScannerPass`
- verified at: the commit that adds this row

### COST — `TestBudget_C2cGroupGateEvent`
- test: `TestBudget_C2cGroupGateEvent` · pkg `shingocore/engine` · run `-run '^TestBudget_C2cGroupGateEvent$'` · `shingo-core/engine/scanner_pass_budget_docker_test.go:282` @ `10f1b27f` · tags `docker`
- code: COST (as the row of `TestBudget_ScannerPass`; its own file calls its two numbers "not a comparison" (`:365-368`), and the like-for-like pin that replaced it, `TestBudget_C2cGateEventLikeForLike`, still runs in every docker step)
- assertion map: none to move: `MustNoErr` on setup, `fixture: occupy lane` (`:313`) and `quiesce`; `BUDGET:` lines `:221`, `:357-359`
- mutation: none can fail it · with `BUDGET_COUNTS=1` its 10 `BUDGET:` lines, every count equal to those at `10f1b27f`; without it, `--- SKIP` at `:304`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the row of `TestBudget_ScannerPass`
- verified at: the commit that adds this row

### COST — `TestBudget_EdgeConsumeTwoRobot`
- test: `TestBudget_EdgeConsumeTwoRobot` · pkg `shingoedge/engine` · run `-run '^TestBudget_EdgeConsumeTwoRobot$'` · `shingo-edge/engine/choreography_budget_test.go:53` @ `10f1b27f` · tags `none`
- code: COST (as the row of `TestBudget_ScannerPass`, the same variable)
- assertion map: none to move. Its one check is its fixture's, `fixture: the REQUEST did not build a two-leg swap` (`:61`); that a two_robot consume request on an occupied line makes two legs is `TestRequestCensus` (`shingo-edge/engine/request_census_test.go:236`). `BUDGET:` line via `logBudget` (`:46-49`), read by `BUDGETS.md`
- mutation: none can fail it · with `BUDGET_COUNTS=1` (`go test -count=1 -tags lockcheck -v -run '^(TestBudget_Edge.*|TestArmIntentCost)$' ./engine/`) its `BUDGET:` line, the text equal to that at `10f1b27f` (47 statements); without it, `--- SKIP` at `choreography_budget_test.go:74`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file header's "RUN ON DEMAND", false while nothing skipped them, now true; "Nothing here asserts a count" now says what the one check is
- verified at: the commit that adds this row

### COST — `TestBudget_EdgeProduceTwoRobot`
- test: `TestBudget_EdgeProduceTwoRobot` · pkg `shingoedge/engine` · run `-run '^TestBudget_EdgeProduceTwoRobot$'` · `shingo-edge/engine/choreography_budget_test.go:67` @ `10f1b27f` · tags `none`
- code: COST (as the row of `TestBudget_EdgeConsumeTwoRobot`)
- assertion map: none to move: `fixture:` (`:75`); two legs on a two_robot produce line → `TestRequestCensus` (`request_census_test.go:250`)
- mutation: none can fail it · with the variable its `BUDGET:` line, the text equal to that at `10f1b27f`; without it, `--- SKIP` at `:89`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the row of `TestBudget_EdgeConsumeTwoRobot`
- verified at: the commit that adds this row

### COST — `TestBudget_EdgeChangeoverTwoRobot`
- test: `TestBudget_EdgeChangeoverTwoRobot` · pkg `shingoedge/engine` · run `-run '^TestBudget_EdgeChangeoverTwoRobot$'` · `shingo-edge/engine/choreography_budget_test.go:84` @ `10f1b27f` · tags `none`
- code: COST (as the row of `TestBudget_EdgeConsumeTwoRobot`)
- assertion map: none to move: `MustNoErr` on setup and `fixture:` (`:118`); a changeover start's both-legs swap task is the precondition of the Edge changeover tests (`changeover_abandon_test.go:33`, `changeover_applier_runtime_test.go:60`)
- mutation: none can fail it · with the variable its `BUDGET:` line, the text equal to that at `10f1b27f`; without it, `--- SKIP` at `:107`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the row of `TestBudget_EdgeConsumeTwoRobot`
- verified at: the commit that adds this row

### COST — `TestBudget_EdgeSourcingStateReplace`
- test: `TestBudget_EdgeSourcingStateReplace` · pkg `shingoedge/engine` · run `-run '^TestBudget_EdgeSourcingStateReplace$'` · `shingo-edge/engine/choreography_budget_test.go:132` @ `10f1b27f` · tags `none`
- code: COST (as the row of `TestBudget_EdgeConsumeTwoRobot`)
- assertion map: none to move: no check of any kind (`:132-155`); three `BUDGET:` lines (`:153`)
- mutation: none can fail it · with the variable its three `BUDGET:` lines, the text equal to that at `10f1b27f`; without it, `--- SKIP` at `:156`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: as the row of `TestBudget_EdgeConsumeTwoRobot`
- verified at: the commit that adds this row

### COST — `TestArmIntentCost`
- test: `TestArmIntentCost` · pkg `shingoedge/engine` · run `-run '^TestArmIntentCost$'` · `shingo-edge/engine/order_intent_restart_test.go:200` @ `10f1b27f` · tags `none`
- code: COST (as the row of `TestBudget_EdgeConsumeTwoRobot`, the same variable)
- assertion map: none to move: no check of any kind ("Cost record (not a budget assertion)", `:198`); one `COST` line (`:224`), whose only reader found is a 2026-09-26 fact census that listed it as "logs only, no assertion"
- mutation: none can fail it · with the variable its `COST` line; without it, `--- SKIP` at `order_intent_restart_test.go:203`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: its comment ("Run with -v") names the variable
- verified at: the commit that adds this row

### DEAD — `TestComplexOrder_RemainingUOP_ProcessNodeOnly`
- test: `TestComplexOrder_RemainingUOP_ProcessNodeOnly` · pkg `shingocore/dispatch` · run `-run '^TestComplexOrder_RemainingUOP_ProcessNodeOnly$'` · `shingo-core/dispatch/bin_lifecycle_test.go:337` @ `10f1b27f` · tags `docker`
- code: DEAD (an unconditional `t.Skip` is its second statement, `:339`, since `3d81bbde` (2026-05-01): it has asserted nothing for seven months; owner's ruling on REMOVAL-CANDIDATES A7)
- assertion map: nothing ran, so nothing moves. What its body meant to pin, that a complex order's `RemainingUOP` at intake touches only the bin at the process node, is parked intent: Phase 4b moved the count to release time, and Edge's `CreateComplexOrder` does not send it at submit. The release-time rule it became is pinned by `TestHandleOrderRelease_ACountLandsOnlyOnTheCartAtTheLine` (same file) and the three `TestHandleOrderRelease_RemainingUOP*` tests beside it. Its skip text named its revival: "RemainingUOP-at-intake deferred until persisted on order row"; that is a product question, not a test
- mutation: none (it ran nothing) · at `10f1b27f`: `go test -tags docker,lockcheck -p 1 -count=1 -v -run '^TestComplexOrder_RemainingUOP_ProcessNodeOnly$' ./dispatch/` → `bin_lifecycle_test.go:339: Phase 4b: RemainingUOP-at-intake deferred until persisted on order row`, `--- SKIP` (the 2.5 census: skip, 0.00 s)
- coverage Δ: 0 (a skipped body covers nothing)
- citations rewritten: none (no comment or doc names it)
- verified at: the commit that adds this row

### DUP — `TestScenario_BareLine_EveryButtonFillsIt`
- test: `TestScenario_BareLine_EveryButtonFillsIt` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_BareLine_EveryButtonFillsIt$'` · `integration/scenarios/bare_line_fill_test.go:25` @ `10f1b27f` · tags `docker`
- code: DUP (six of its twelve cells, `{sequential,single_robot}/{material,produce,empty-bin}_request`; the test stays with `two_robot/*` and `two_robot_press_index/*`; REMOVAL-CANDIDATES B1, owner's ruling)
- assertion map: every cell runs one body (not refused `:55-58`; no swap leg, one delivery to the line, none to the deck `:62-80`; every delivery confirmed at Core `:95-99`; one bin on the line `:106-109`) → the same body in `two_robot/*`, whose orders and answers are the removed cells' (one delivered-order transcript for all three modes in each of the recorder's 11 runs over A, B2 and C-on; equal orders views in 16 of 16). The swap mode is Edge-local: the Edge's bare-line decision per mode and door → `TestRequestCensus` (`shingo-edge/engine/request_census_test.go:233`, `:237`, `:244-245`, `:251-252`, `:262`, `:266`), and the doors agree → `TestRequestCensus_BareLineIsTheSameForBothRoles` (`:302`)
- mutation: `planVacantLine` (`shingo-edge/engine/vacant_line.go:231`) sets no line delivery for a sequential or single_robot claim (the bare-line downgrade skipped in those two modes) · removed cells red at `10f1b27f`: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_BareLine_EveryButtonFillsIt$' ./scenarios/` → all six `bare_line_fill_test.go:65: a swap leg 1 on a bare line, want a plain delivery`; the six kept cells green (they cannot see it) · guard red: `go test -count=1 -tags lockcheck -run '^TestRequestCensus$' ./engine/` (shingo-edge) → eight rows, each door in both modes, e.g. `TestRequestCensus/consume/sequential/material_request/bare: request_census_test.go:285: got {legs:1 toHead:0 ...} refused "", want {legs:0 toHead:1 ...}`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file header ("in every swap mode") and a comment at the mode loop naming the guard
- verified at: the commit that adds this row

### DUP — `TestScenario_PressBarePairedPosition_EveryButtonPrimesItThenSwaps`
- test: `TestScenario_PressBarePairedPosition_EveryButtonPrimesItThenSwaps` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_PressBarePairedPosition_EveryButtonPrimesItThenSwaps$'` · `integration/scenarios/press_paired_prime_test.go:25` @ `10f1b27f` · tags `docker`
- code: DUP (the whole test, three cells, and its file with its one helper `primeThenQueuedSwap`; REMOVAL-CANDIDATES B2, owner's ruling)
- assertion map: one prime to the deck, none to the line, two legs created after it and held at Core `waiting_for_outside` (`press_paired_prime_test.go:115-134`); the prime confirmed (`:74-76`); the head's old bin at the outbound and one bin each on line and deck (`:80-92`) → for the material and produce doors, `TestScenario_PressMatrix/two_robot_press_index/{consume,produce}/unflipped/vacant`, which asserts all of it (`press_matrix_test.go` `chain`, `finish`, `lineBinOut`) and more (the primed carrier indexed onto the line, `settled`); equal orders views in 16 of 16 runs, delivered-order bands overlapping by the prime's and the legs' interleaving. The empty-bin door, which the matrix does not press, is Edge-local and equal on the wire → `TestPairedPrime_EveryButtonPrimesThenQueuesTheSwap` (`shingo-edge/engine/paired_prime_test.go:46`: every press door primes first, then queues the two-leg swap; a second press is refused), `TestRequestCensus` (`request_census_test.go:241`, `:257`, `:270`) and the press loop of `TestRequestCensus_BareLineIsTheSameForBothRoles` (`:318-345`). The fixture difference (the plain cell's spare left on the spot, `:52`, against the matrix's `bareSpot`) is asserted by neither
- mutation: `produceRequest` (`shingo-edge/engine/operator_produce.go`, before `gateLineRows`) drops the chain for the empty-bin request when the line holds a bin, so a bare paired position gets no prime · removed cell red at `10f1b27f`: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_PressBarePairedPosition_EveryButtonPrimesItThenSwaps$' ./scenarios/` → `press_paired_prime_test.go:65: empty-bin request: deliveries to the line 0, to the paired position 0, swap legs 2; want 0, 1 and 2` (material and produce green) · guard red: `go test -count=1 -tags lockcheck -run '^(TestPairedPrime_EveryButtonPrimesThenQueuesTheSwap|TestRequestCensus|TestRequestCensus_BareLineIsTheSameForBothRoles)$' ./engine/` (shingo-edge) → `paired_prime_test.go:69: first press made [two complex legs], want a plain delivery to KS-DECK first and the two-leg swap behind it`; `request_census_test.go:285` on `produce/two_robot_press_index/empty-bin_request/head occupied, paired bare/count 0` (`toDeck:0`, want 1); `request_census_test.go:342` on four press subsets (empty-bin disagrees with material and produce)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `.github/workflows/integration.yml`'s slice comment (73 top-level tests)
- verified at: the commit that adds this row

### DUP — `TestScenario_LineInbound_FromASiblingStation`
- test: `TestScenario_LineInbound_FromASiblingStation` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_LineInbound_FromASiblingStation$'` · `integration/scenarios/line_inbound_test.go:79` @ `10f1b27f` · tags `docker`
- code: DUP (one cell, `empty-bin_request`; the test stays with `material_request` and `produce_request`; REMOVAL-CANDIDATES B3, owner's ruling)
- assertion map: the cell runs the produce cell's body on the same produce two_robot line (the sibling's press makes one delivery to the line `:91-101`; the line's press is refused and makes nothing while it is on its way `:103-112`; once it lands the line's press is taken, the swap runs, one bin on the line at Core `:114-144`), only the door differs (`pressAt`, `:62-73`) → `produce_request`, whose delivered-order transcript was the removed cell's in each of the recorder's 11 runs (orders views equal in 16 of 16). The door is Edge-local: the empty-bin door's answer in both states → `TestRequestButtons_OneAnswerPerLineState` (`shingo-edge/engine/request_buttons_test.go:350` another station's bin on its way: refused; `:354` delivered, not confirmed: the swap; `:413-415` the three doors agree); the sibling's bare-line press → `TestRequestCensus` (`request_census_test.go:249`, `:264`)
- mutation: `produceRequest` (`shingo-edge/engine/operator_produce.go`) skips `guardLineRequest` for the empty-bin request (`!ask.finalizes`) · removed cell red at `10f1b27f`: `go test -tags docker,lockcheck -p 1 -count=1 -run '^(TestScenario_LineInbound_FromASiblingStation|TestScenario_SequentialLine_SecondRequestWaitsForTheSwap)$' ./scenarios/` → `line_inbound_test.go:109: empty-bin request at the line while the sibling's bin is on its way: made 1 orders (err=<nil>), want a refusal and none` (material and produce green) · guard red: `go test -count=1 -tags lockcheck -run '^TestRequestButtons_OneAnswerPerLineState$' ./engine/` (shingo-edge) → `TestRequestButtons_OneAnswerPerLineState/another_station's_bin_on_its_way_to_the_bare_line/two_robot: request_buttons_test.go:410: empty-bin request: got {legs:0 toLine:1} refused "", want refused "node KS-LINE: order 1 is already bringing a bin to KS-LINE — wait for it to land"` and `:414: the buttons disagree` (all four modes)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file header and the test's comment ("every request button" → the two this test presses); `pressAt` loses its empty-bin arm, which no caller can reach
- verified at: the commit that adds this row

### DUP — `TestScenario_SequentialLine_SecondRequestWaitsForTheSwap`
- test: `TestScenario_SequentialLine_SecondRequestWaitsForTheSwap` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_SequentialLine_SecondRequestWaitsForTheSwap$'` · `integration/scenarios/sequential_line_test.go:175` @ `10f1b27f` · tags `docker`
- code: DUP (one cell, `empty-bin_request`; the test stays with `material_request` and `produce_request`; REMOVAL-CANDIDATES B4, owner's ruling)
- assertion map: the cell runs the produce cell's body (one removal, no backfill before the release, a second press refused twice, one backfill per release, both cycles confirmed at Core, one bin on the line, `:41-155`), only the door differs (`seqDoors`, `:21-38`) → `produce_request`, one delivered-order transcript with it in each of the recorder's 11 runs (orders views equal in 16 of 16). The door's answer on a sequential line → `TestRequestButtons_OneAnswerPerLineState`, all three doors: the line holds a bin, a swap of one leg (`request_buttons_test.go:301`); its own swap working it, refused (`:336`); the removal at the line, its backfill on its way, refused (`:359`); the removal done, its backfill delivered, refused (`:367`). The empty-bin door's backfill → `TestSequentialEmptyBin_RemovalMintsOneBackfill` (`shingo-edge/engine/sequential_backfill_doors_test.go:91`)
- mutation: the plant of `TestScenario_LineInbound_FromASiblingStation`'s row (the same run) · removed cell red at `10f1b27f`: `sequential_line_test.go:185: a second request, the removal at the line made 1 orders while the line's swap is in flight (err=<nil>), want a refusal and none` (material and produce green) · guard red, the same run: `the_line's_own_swap_working_it/sequential`, `the_removal_at_the_line,_its_backfill_on_its_way`, `the_removal_done,_its_backfill_delivered,_not_confirmed`: `request_buttons_test.go:410: empty-bin request: got {legs:1} refused "", want refused "node KS-LINE: a swap is already in progress — ..."`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `seqDoors`' comment, and the test's ("on every button")
- verified at: the commit that adds this row

### DUP — `TestScenario_KeepStagedRecovery_AfterCancelledChangeover`
- test: `TestScenario_KeepStagedRecovery_AfterCancelledChangeover` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_KeepStagedRecovery_AfterCancelledChangeover$'` · `integration/scenarios/keep_staged_recovery_test.go:1725` @ `10f1b27f` · tags `docker`
- code: DUP (two cells, `{consume,produce}/sequential/f`; the test and every other cell stay; REMOVAL-CANDIDATES B5, owner's ruling)
- assertion map: moment f runs d's two steps (A's spare leaves, B lands on the spot, `:1419-1420` against `:1409-1410`), then drives `swapLegs(co)` to their waits (`:1421-1441`). On a one-position sequential cell the changeover plans no leg that works the line (`produce_partials_pin_test.go:279-281`), so `swapLegs` is empty and f's waits pass on their first read: the recorder met both on pass 1 in both cells, and f added no message to d's (orders views equal in 16 of 16). After the cancel both cells run the same table loop (`:1744-1819`) → `.../sequential/d`, the same steps and assertions. The skip is the table's own idiom, as for e (`:1749`) and g (`:1746`): f is marked `swapRobots` and not built on a sequential cell; and f now stops `NOT REACHED` when `swapLegs` is empty, so no cell can pass it with no swap robot waiting (principle 6)
- mutation: the cancel sends no spare back (`cancelProcessChangeoverInternal`, `shingo-edge/engine/operator_changeover_cancel.go`: `applyChangeoverSpots(nil, ...)`), so B's spare stays on the spot · removed cells and guard red together at `10f1b27f`: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_KeepStagedRecovery_AfterCancelledChangeover$/^(consume|produce)$/^sequential$/^(d|f)$' ./scenarios/` → all four `keep_staged_recovery_test.go:1787: timed out waiting for: REQUEST: the removal and the backfill delivered and confirmed` (the dump: B's bin on the spot, the backfill `Waiting for material: KSR-PA in KSR-SPOT`); unplanted, all four pass · the new stop red: with the skip taken out, f on a sequential cell → `NOT REACHED: the changeover sent no leg that works the line: no swap robot to wait`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file header (the moment f exists only where the changeover sends a swap robot)
- verified at: the commit that adds this row
- restored (final brief 2b, 2026-11-25): a one-position sequential cell, a one-node line, plans one changeover
  leg that waits at the line, so `{consume,produce}/sequential/f` drive a real swap robot again and run (green);
  `{consume,produce}/sequential/{e,e-held}` leave the cell instead (`ksrDigOnTheSpotsRefill`): with a leg that
  fetches from the spot, Core sources B for the leg itself and the spot's refill never digs. 58 leaves to 56

### DUP — `TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs`
- test: `TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs$/^(two_robot|single_robot)$/^blocker-part-unclaimed$'` · `integration/scenarios/keep_staged_changeover_dig_cancel_test.go:26` @ `10f1b27f` · tags `docker`
- code: DUP (two table rows, `{two_robot,single_robot}/blocker-part-unclaimed`; the test and its `blocker-part-claimed` rows stay). Removal list B9, approved by the owner 2026-11-23 "if they truly are dead"
- assertion map: every assertion is the shared body's (nothing on a robot's forks or `_TRANSIT`, nothing claimed, B's lane not held, no terminal order holding a reservation), which the claimed rows still run end to end. The recorder (T20) shows the orders views equal in 16 of 16 runs (`9788878d715e`, `3ffa69b350f1`) and one delivered transcript in 11 of 11. The one difference is a mirror claim row written straight into Core, read on this path only by the cancel-return watch's `returnSources` (`shingo-core/engine/cancel_return.go:336-345`) for a bin on a carrier whose order was cancelled → `TestCancelReturn_AKeptDigLegsBinIsLeftToItsLeg` (`shingo-core/engine/cancel_return_docker_test.go:851`): the sweeps decide nothing about a kept dig leg's bin when no claim names its part, added before this removal
- mutation: the cascade cancels every live leg (`shingo-core/dispatch/compound.go:2369`, `if true || err != nil {`) · new guard red: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestCancelReturn_AKeptDigLegsBinIsLeftToItsLeg$' ./engine/` (shingo-core) → `cancel_return_docker_test.go:910: the lifted leg 2 is cancelled (parent order cancelled: changeover start) after its parent's cancel, want it storing its blocker` (and `:901` a `carried_bin_return_held` row, `:920` the blocker on the robot claimed by none) · the removed rows red on it, and the kept rows with them: `go test -tags docker,lockcheck -p 1 -count=1 -run '^TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs$' ./scenarios/` (integration) → `keep_staged_changeover_dig_cancel_test.go:41: the carrying leg 2 was cancelled: a robot holds its blocker, and the parent's cancel must let it finish its store`, all four rows FAIL
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the test's loop comment names the guard and the removal
- verified at: the commit that adds this row

### FOLD — `TestKanbanPin_TheRaidOnAChange`
- test: `TestKanbanPin_TheRaidOnAChange` · pkg `shingocore/cmd/seeddev` · run `-run '^TestKanbanPin_TheRaidOnAChange$'` · `shingo-core/cmd/seeddev/kanban_pins_v5_docker_test.go:288` @ `6bd55616` · tags `docker`
- code: FOLD (into `TestKanbanPin_TheWalkAllBigsToSmall`, docket T8, owner yes 2026-11-24)
- assertion map: the test and the walk's first step were the same call, `change("small to big")`, each on its own master plant. The walk now reads the supermarket's stock before that step and makes the raid's assertions after it; the added calls only read. Old line (at `87d993bf`, the same at `6bd55616`) → new line at `b6eb5ff5`, `kanban_pins_v5_docker_test.go`, the helper's assertion in brackets: KP-SM's four slots stocked `:291 (:244)` → `:210 (:252)`; found is the pool after every pass `:292 (:67)` → `:211 (:67)`; the fleet settles on every pass `:292 (:72)` → `:211 (:72)`; found is the pool at every ticked round `:292 (:120)` → `:211 (:120)`; every position takes big `:292 (:148)` → `:211 (:148)`; no stocked cart left the supermarket `:293 (:255)` → `:212 (:263)`; no keeper ask outside the group `:293 (:261)` → `:212 (:269)`; found 10 and 6 after the change `:294 (:45)` → `:213 (:45)`; K holds 2/2/2/6 `:295 (:173)` → `:214 (:173)`
- mutation: the keeper asks per type's gap instead of the family's deficit, `shingo-core/engine/kanban_keeper.go` `familyDeficits`:
  ```diff
  -	for _, f := range families {
  -		if d := f.Pool - f.Found - f.Asked; d > 0 {
  -			out[f.FamilyID] = d
  +	for i, r := range rows {
  +		if g := lines[i].state.Gap; g > 0 {
  +			out[r.FamilyID] += g
  ```
  · as an overlay at `b6eb5ff5`: `go test -overlay <it> -tags docker,lockcheck -p 1 -count=1 -run '^TestKanbanPin_TheWalkAllBigsToSmall$' ./cmd/seeddev/` (shingo-core) → `kanban_pins_v5_docker_test.go:212: small to big: KSM_006 holds cart 0, want its stocked 144: the keeper raided the supermarket` (and `KSM_008`), `:212: small to big: 2 asks outside with the family whole`, `:213: small to big: found(45x48) = 12, want the pool 10`, `:214: small to big: K holds 4 SMALL-45, want 2`; by line `:211` ×35, `:212` ×3, `:213`, `:214`, `:217`, `:218` ×39, `:219`, the lines and counts of the fold author's red at `be34717f`, where the deleted test failed at its `:292` ×35, `:293` ×3, `:294`, `:295` with the same messages · unplanted: green
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`scripts/check-test-citations.sh` ok)
- verified at: `b6eb5ff5` (`test-gate-fast`, the fold cherry-picked as `32206ba4` from `be34717f`)

### FOLD — `TestKanbanPin_TheBudgetsAtEachState`
- test: `TestKanbanPin_TheBudgetsAtEachState` · pkg `shingocore/cmd/seeddev` · run `-run '^TestKanbanPin_TheBudgetsAtEachState$'` · `shingo-core/cmd/seeddev/kanban_pins_v5_docker_test.go:357` @ `6bd55616` · tags `docker`
- code: FOLD (into `TestKanbanRig_WalkCounts`, docket T8, owner yes 2026-11-24)
- assertion map: the test asserted the tick, build and door budgets (at most 4, 10 and 8) in two of the four states `TestKanbanRig_WalkCounts` holds, reached by the same steps on a second master plant; it cleared the cart as lit where the walk clears as small, so the walk now asserts that small is what is lit. Old line in `kanban_pins_v5_docker_test.go` (at `87d993bf`, the same at `6bd55616`) → new line at `b6eb5ff5` in `kanban_rig_docker_test.go`; the walk's one budget check is `:813`, run by `log` at `:829`, `:841`, `:871` and `:882`, one per state: steady tick, at most 4 `:360 (:347)` → `:820`, `:813` at `:829`; steady build, at most 10 `:360 (:350)` → `:821`, `:813` at `:829`; the full leaves and lands `:362` → `:822 (:310, :314)`; the cart clears as lit `:364`, `:365` → `:825-:826`, `:828 (:340)`; intake takes the push `:366` → `:828 (:559)`; the door, at most 8 `:368` → `:828`, `:813` at `:829`; the refill flies and settles `:371-:373` → `:830-:832`; the changeover opens `:374` → `:835`; changeover tick, at most 4 `:375 (:347)` → `:836`, `:813` at `:841`; changeover build, at most 10 `:375 (:350)` → `:837`, `:813` at `:841`. The other two states (`:871`, `:882`) the deleted test never reached. The WALK lines at `b6eb5ff5`: tick first 3, settled 3; build 9; door 8, in each of the four states. Not carried, and not the fold's: `8319c666`'s map has "each count: the store goes quiet first → `:528`", its `settled()` wait before every count; `fff518c9` (on this branch before the fold) replaced it with `still()`, a check that nothing reaches the store in two debounce windows, which of the walk's counts runs before the door's only (`countDoor`, `:552`, failing at `:519`), so at `87d993bf` the deleted test and the walk counted the tick and the build with no wait alike
- mutation: two, each as an overlay at `b6eb5ff5`, run `go test -overlay <it> -tags docker,lockcheck -p 1 -count=1 -run '^TestKanbanRig_WalkCounts$' ./cmd/seeddev/` (shingo-core). A tick two statements dearer, `shingo-core/engine/kanban_keeper.go` `Tick`, after `ReadKanbanCounts`:
  ```diff
  +	_, _ = m.eng.db.ListOpenKeeperEpisodes()
  +	_, _ = m.eng.db.ListOpenKeeperEpisodes()
  ```
  → `kanban_rig_docker_test.go:829: WALK steady KP-SMALL: over budget: tick 5 of 4, build 9 of 10, door 8 of 8`, and the same at `:841` (changeover small -> 32), `:871` (steady KP-32) and `:882` (changeover 32 -> big): all four states, as it failed the deleted test in its two (the fold author's run at `8319c666`). A walk that lights nothing, `shingo-core/kanban/assign.go` `AssignAcross` answering `NoneShort` for every cart it walks → `kanban_rig_docker_test.go:826: WALK steady KP-SMALL: ULN_021 lit "", want "SMALL-45": fix what lights it, or the door counted below is not the board's tap`, the counts unchanged (3, 9, 8); both tests passed on it before the fold (the author's run at `8319c666`) · unplanted: green
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`scripts/check-test-citations.sh` ok)
- verified at: `b6eb5ff5` (`test-gate-fast`, the fold cherry-picked as `168396ef` from `8319c666`)

### STALE — `TestWireBinsFeed_EventsReachTheHooks`
- test: `TestWireBinsFeed_EventsReachTheHooks` · pkg `shingocore/cmd/shingocore` · run `-run '^TestWireBinsFeed_EventsReachTheHooks$'` · `shingo-core/cmd/shingocore/bins_feed_test.go:14` @ `93bd3cd6` · tags `none`
- code: STALE (the function it tests moved to the engine package as a method, `Engine.SubscribeBinsFeed`; the test moved with it and renamed)
- assertion map: every assertion kept → `TestSubscribeBinsFeed_EventsReachTheHooks` (`shingo-core/engine/bins_feed_test.go:12`): the same nine events emitted, the same eight hook calls in order, none for `EventNodeUpdated`; the bare bus becomes a bare engine's (`&Engine{Events: NewEventBus()}`)
- mutation: the lift's hook loses the node it left (`h.Changed(evt.Payload.BinID, evt.Payload.FromNodeID)` → `h.Changed(evt.Payload.BinID)`, `engine/bins_feed.go`) · survivor red: `bins_feed_test.go:43: hooks called = [... "changed 9 []" ...] want [... "changed 9 [5]" ...]` (`gate-fast/lanes-B/rig/runs/20261125T013932Z-45372.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/messaging/bins_epoch_push_census_test.go:28`
- verified at: the commit that adds this row

### STALE — `TestUpdateStatus_RefusesTerminal`
- test: `TestUpdateStatus_RefusesTerminal` · pkg `shingocore/store/orders` · run `-run '^TestUpdateStatus_RefusesTerminal$'` · `shingo-core/store/orders/orders_test.go:245` @ `6bd55616` · tags `docker`
- code: STALE (the function it tests, `orders.UpdateStatus`, was deleted with its last caller, docket D27; the test moved onto the CAS writer, which carries the same guard, and was renamed)
- assertion map: every assertion kept → `TestUpdateStatusFrom_RefusesTerminal` (`shingo-core/store/orders/orders_test.go:248`): each of failed, cancelled, skipped and confirmed is refused with an error, and the row stays pending; the write is from the row's own status, so only the guard can refuse it
- mutation: both CAS functions' terminal checks off (`if protocol.IsTerminal(protocol.Status(to))` → `if false && ...` in `UpdateStatusFromWithReason` and `UpdateStatusFromWithReasonTx`, `store/orders/orders.go`) · survivor red: `orders_test.go:257: UpdateStatusFrom("failed"): want error (terminals must go through TerminalizeOrder), got nil` (`gate-fast/lanes-B/rig3/runs/20261125T035602Z-83148.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/store/orders/orders.go` (`UpdateStatusFrom`'s doc names the new test); the new test's doc says the old one is gone
- verified at: the commit that adds this row

### STALE — `TestBuildSwapChangeoverSteps_SequentialUnpaired_EmptyDispatch`
- test: `TestBuildSwapChangeoverSteps_SequentialUnpaired_EmptyDispatch` · pkg `shingoedge/engine` · run `-run '^TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode$'` · `shingo-edge/engine/step_builders_test.go:458` @ `6bd55616` · tags `none`
- code: STALE (final brief 2b, point 2, the owner's "blank partner": a Sequential A/B claim with no partner is a one-node line, so the refusal it pinned is gone; the test was flipped and renamed)
- assertion map: the empty dispatch it asserted for an unpaired sequential claim → `TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode` (`shingo-edge/engine/step_builders_test.go:464`): one leg at the node, consume and produce (wait, lift, drop at the outbound destination, fetch, set down), no second leg, delivered at the node, auto-confirmed, carrying the from-payload
- mutation: the builder's old guard put back (`buildSequentialPerPositionSwap`, `if fromClaim.PairedCoreNode == "" || inactiveNode == ""`) → `step_builders_test.go:483: consume: StepsA = [], want [...]` (and produce); the current guard → pass
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `flowspec.go`'s sequential row and `buildSequentialPerPositionSwap`'s doc name the new test
- verified at: the commit that adds this row

### STALE — `TestPlanNodeAction_Sequential_RequiresPairedCoreNode`
- test: `TestPlanNodeAction_Sequential_RequiresPairedCoreNode` · pkg `shingoedge/engine` · run `-run '^TestPlanNodeAction_Sequential_NoPartnerPlansOneLeg$'` · `shingo-edge/engine/changeover_planner_test.go:388` @ `6bd55616` · tags `none`
- code: STALE (final brief 2b, point 2: the planner's "sequential changeover requires from-claim Paired core node" is gone with the requirement; the test was flipped and renamed)
- assertion map: the NodeAction.Err naming "Paired core node", for Swap and Evacuate → `TestPlanNodeAction_Sequential_NoPartnerPlansOneLeg` (`shingo-edge/engine/changeover_planner_test.go:393`): for Swap and Evacuate, no error, one complex order (`wait@N1 pickup@N1 dropoff@ODST_N1 pickup@SRC_N1 dropoff@N1`), no second, log tag `swap_sequential`
- mutation: the builder's old guard put back (above) → `changeover_planner_test.go:410: situation=swap: a one-node line was refused: cannot build swap steps for node N1 (mode "sequential")` (and evacuate); the current guard → pass
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestTerminateOrder_CancelsActiveOrder`
- test: `TestTerminateOrder_CancelsActiveOrder` · pkg `shingocore/engine` · run `-run '^TestCancelOrder_CancelsActiveOrder$'` · `shingo-core/engine/orders_test.go:203` @ `6bd55616` · tags `docker`
- code: STALE (final brief 5h, one word, cancel, in the code as on the screens: `Engine.TerminateOrder` became `Engine.CancelOrder`, and the test was renamed with it)
- assertion map: renamed `TestCancelOrder_CancelsActiveOrder` (`shingo-core/engine/orders_test.go:207`), every assertion kept, unchanged: the order reads cancelled, the cancelled event names it, its reason names the operator, its PreviousStatus is set; only the call (`eng.CancelOrder`) and its error label changed
- mutation: none run for this row: a rename with every assertion unchanged, green under the new name at the tip
- coverage Δ: not measured (the same path runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestTerminateOrder_RejectsTerminalStatus`
- test: `TestTerminateOrder_RejectsTerminalStatus` · pkg `shingocore/engine` · run `-run '^TestCancelOrder_RejectsTerminalStatus$'` · `shingo-core/engine/orders_test.go:252` @ `6bd55616` · tags `docker`
- code: STALE (final brief 5h: renamed with `Engine.CancelOrder`)
- assertion map: renamed `TestCancelOrder_RejectsTerminalStatus` (`shingo-core/engine/orders_test.go:256`), every assertion kept, unchanged: a confirmed order is refused with an error saying "cannot cancel"; only the call changed
- mutation: none run for this row: a rename with every assertion unchanged, green under the new name at the tip
- coverage Δ: not measured (the same path runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestTerminateOrder_MissingOrder`
- test: `TestTerminateOrder_MissingOrder` · pkg `shingocore/engine` · run `-run '^TestCancelOrder_MissingOrder$'` · `shingo-core/engine/orders_test.go:275` @ `6bd55616` · tags `docker`
- code: STALE (final brief 5h: renamed with `Engine.CancelOrder`)
- assertion map: renamed `TestCancelOrder_MissingOrder` (`shingo-core/engine/orders_test.go:279`), every assertion kept, unchanged: an unknown order id answers an error saying "not found"; only the call changed
- mutation: none run for this row: a rename with every assertion unchanged, green under the new name at the tip
- coverage Δ: not measured (the same path runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestTerminateOrder_RejectsConfirmedStatus_FullLifecycle`
- test: `TestTerminateOrder_RejectsConfirmedStatus_FullLifecycle` · pkg `shingocore/engine` · run `-run '^TestCancelOrder_RejectsConfirmedStatus_FullLifecycle$'` · `shingo-core/engine/engine_terminal_test.go:124` @ `6bd55616` · tags `docker`
- code: STALE (final brief 5h: renamed with `Engine.CancelOrder`)
- assertion map: renamed `TestCancelOrder_RejectsConfirmedStatus_FullLifecycle` (`shingo-core/engine/engine_terminal_test.go:122`), every assertion kept, unchanged: a retrieve run to confirmed through the simulator is refused by the UI door, makes no auto_return order and leaves its bin unclaimed; its failure messages name `CancelOrder`, and its header, which still said the status guard was missing, now records the bug it pinned as history
- mutation: none run for this row: a rename with every assertion unchanged, green under the new name at the tip
- coverage Δ: not measured (the same path runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestPinOrders_TerminateFailureAnswers`
- test: `TestPinOrders_TerminateFailureAnswers` · pkg `shingocore/www` · run `-run '^TestPinOrders_CancelFailureAnswers$'` · `shingo-core/www/lane_f_pins_test.go:208` @ `6bd55616` · tags `docker`
- code: STALE (final brief 5h: `apiTerminateOrder` became `apiCancelOrder` and its route `/api/orders/cancel`, and the test was renamed with them)
- assertion map: renamed `TestPinOrders_CancelFailureAnswers` (`shingo-core/www/lane_f_pins_test.go:210`), every assertion kept, unchanged: an unknown order answers 500 "order not found"; a delivered, confirmed or failed one answers 409 with its sentence; only the handler and the route it posts changed, and its header, which said the row only logs a failure, now says it toasts it (lane F)
- mutation: none run for this row: a rename with every assertion unchanged, green under the new name at the tip
- coverage Δ: not measured (the same path runs under the new name)
- citations rewritten: `shingo-core/engine/orders.go` (`OrderFinishedError`'s doc names the new test)
- verified at: the commit that adds this row

### STALE — `TestBuildSwapDispatch_TwoRobot_MissingStaging`
- test: `TestBuildSwapDispatch_TwoRobot_MissingStaging` · pkg `shingoedge/engine` · run `-run '^TestBuildSwapDispatch_TwoRobot_NoStagingWaitsAtTheSource$'` · `shingo-edge/engine/swap_dispatch_test.go:182` @ `9ab6851d` · tags `none`
- code: STALE (brief J J1: a 2-Robot Swap's blank staging is No staging, the supply waiting at its source, and REQUEST builds it)
- assertion map: rewritten as `TestBuildSwapDispatch_TwoRobot_NoStagingWaitsAtTheSource` (`shingo-edge/engine/swap_dispatch_test.go:189`): REQUEST still refuses a blank staging where the supply has nowhere to wait (no source; a keep-staged spot), and a blank staging with a source builds exactly the pair a staging equal to the source builds
- mutation: the new assertion was red at the commit that wrote it ("No staging refused at REQUEST: node CORE-NODE: two-robot swap requires inbound staging node")
- coverage Δ: not measured (the same builder path runs)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeover_EmptyCompletion`
- test: `TestChangeover_EmptyCompletion` · pkg `shingoedge/engine` · run `-run '^TestChangeover_EmptyCompletion$'` · `shingo-edge/engine/changeover_test.go:389` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the hand-walked Evacuate door (EvacuateNode) and its completion to line_cleared, deleted in the same commit)
- assertion map: none survives: the door is gone; START's legs complete through order_b_complex and changeover_release, pinned by TestChangeover_Phase3SwapLifecycle
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeover_ReleaseCompletion`
- test: `TestChangeover_ReleaseCompletion` · pkg `shingoedge/engine` · run `-run '^TestChangeover_ReleaseCompletion$'` · `shingo-edge/engine/changeover_test.go:433` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the hand-walked Evacuate then Deliver doors and the release_requested completion, deleted in the same commit)
- assertion map: none survives: both doors are gone and nothing writes release_requested
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeover_FullLifecycle`
- test: `TestChangeover_FullLifecycle` · pkg `shingoedge/engine` · run `-run '^TestChangeover_FullLifecycle$'` · `shingo-edge/engine/changeover_test.go:479` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the whole hand-walked ladder (stage, evacuate, deliver, switch), deleted in the same commit)
- assertion map: the switch and the cutover survive in TestChangeover_Phase3SwapLifecycle and the switch tests; the ladder's doors are gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeoverFlow_OrderAFails`
- test: `TestChangeoverFlow_OrderAFails` · pkg `shingoedge/engine` · run `-run '^TestChangeoverFlow_OrderAFails$'` · `shingo-edge/engine/changeover_flow_test.go:458` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: a failed supply going to error, then Retry through the stage door, deleted in the same commit)
- assertion map: the failure to error, and Retry as START's plan, in TestChangeoverFlow_RetryPlansTheNodeAsStartDoes
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestDeliverMaterialForPositionDeliversSomething`
- test: `TestDeliverMaterialForPositionDeliversSomething` · pkg `shingoedge/engine` · run `-run '^TestDeliverMaterialForPositionDeliversSomething$'` · `shingo-edge/engine/changeover_tooling_positions_test.go:219` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the Deliver door on a marked press position (DeliverNewMaterialForChangeover), deleted in the same commit)
- assertion map: none survives: the door is gone; START's tool-change leg delivers the position
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestKeepStagedChangeover_TheStageButtonStagesNothing`
- test: `TestKeepStagedChangeover_TheStageButtonStagesNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_TheStageButtonStagesNothing$'` · `shingo-edge/engine/keep_staged_changeover_test.go:610` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the stage door's refusal on a keep-staged spare (StageNodeChangeoverMaterial), deleted in the same commit)
- assertion map: none survives: the door is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestDiffBinTypePressIndex_BackPositionEvacuates`
- test: `TestDiffBinTypePressIndex_BackPositionEvacuates` · pkg `shingoedge/engine` · run `-run '^TestDiffBinTypePressIndex_BackPositionEvacuates$'` · `shingo-edge/engine/press_index_diff_bintype_test.go:211` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the Evacuate door on a fanned-out back position (EvacuateNode, changeoverFromClaim), deleted in the same commit)
- assertion map: none survives: the door is gone; START's per-position legs are pinned by the press-index fan-out tests
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestProducePartials_ManualEmptySendsTheOperatorsCount`
- test: `TestProducePartials_ManualEmptySendsTheOperatorsCount` · pkg `shingoedge/engine` · run `-run '^TestProducePartials_ManualEmptySendsTheOperatorsCount$'` · `shingo-edge/engine/produce_partials_edge_pin_test.go:23` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the Evacuate door's typed count on a produce position (EvacuateNode partialQty), deleted in the same commit)
- assertion map: the Material page's count survives in TestProducePartials_TheMaterialPageSendsALineCountedAtNothing; the door is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_StageNodeChangeoverMaterial_Success`
- test: `TestOperatorStations_StageNodeChangeoverMaterial_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_StageNodeChangeoverMaterial_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1350` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the stage-node route's 200, deleted in the same commit)
- assertion map: none survives: the route is gone (the door walk walks the routes that remain)
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_StageNodeChangeoverMaterial_InvalidNodeID`
- test: `TestOperatorStations_StageNodeChangeoverMaterial_InvalidNodeID` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_StageNodeChangeoverMaterial_InvalidNodeID$'` · `shingo-edge/www/handlers_operator_stations_test.go:1358` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the stage-node route's 400 on a bad id, deleted in the same commit)
- assertion map: none survives: the route is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_EvacuateNode_Success`
- test: `TestOperatorStations_EvacuateNode_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_EvacuateNode_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1367` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the evacuate-node route's 200, deleted in the same commit)
- assertion map: none survives: the route is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_DeliverNewMaterialForChangeover_Success`
- test: `TestOperatorStations_DeliverNewMaterialForChangeover_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_DeliverNewMaterialForChangeover_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1376` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the deliver-material route's 200, deleted in the same commit)
- assertion map: none survives: the route is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeover_StagingCompletion`
- test: `TestChangeover_StagingCompletion` · pkg `shingoedge/engine` · run `-run '^TestChangeover_StagingCompletion$'` · `shingo-edge/engine/changeover_test.go:364` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the staged_delivery completion row (matchStagedDelivery, applyStagedDelivery) on the fallback's stage order, deleted in the same commit)
- assertion map: none survives: the row and every order that reached it are gone; TestNoChangeoverLegBringsItsCartToInboundStaging pins that no START leg would
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeover_Phase3FallbackToManual`
- test: `TestChangeover_Phase3FallbackToManual` · pkg `shingoedge/engine` · run `-run '^TestChangeover_Phase3FallbackToManual$'` · `shingo-edge/engine/changeover_test.go:897` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the planner's fallback making a stage order and no evac when outbound staging is missing, deleted in the same commit)
- assertion map: the same configuration now errors at START with the field named, pinned by TestPlanNodeAction_APartChangeIntoNoStagingStartCannotPlanIsAnError
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestChangeoverFlow_KeepStagedMissingStaging`
- test: `TestChangeoverFlow_KeepStagedMissingStaging` · pkg `shingoedge/engine` · run `-run '^TestChangeoverFlow_KeepStagedMissingStaging$'` · `shingo-edge/engine/changeover_flow_test.go:694` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: the planner's fallback on a keep-staged claim with no staging, deleted in the same commit)
- assertion map: the configuration now errors at START, as TestPlanNodeAction_APartChangeIntoNoStagingStartCannotPlanIsAnError pins for its class
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestBuildStageSteps`
- test: `TestBuildStageSteps` · pkg `shingoedge/engine` · run `-run '^TestBuildStageSteps$'` · `shingo-edge/engine/step_builders_test.go:534` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: BuildStageSteps (source to staging), deleted in the same commit)
- assertion map: none survives: the builder is gone; stageSteps, which every staging builder uses, is pinned by the swap wire golden
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestBuildStageSteps_NoInboundStaging`
- test: `TestBuildStageSteps_NoInboundStaging` · pkg `shingoedge/engine` · run `-run '^TestBuildStageSteps_NoInboundStaging$'` · `shingo-edge/engine/step_builders_test.go:556` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: BuildStageSteps' nil with no inbound staging, deleted in the same commit)
- assertion map: none survives: the builder is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestBuildStageSteps_MissingInboundSource`
- test: `TestBuildStageSteps_MissingInboundSource` · pkg `shingoedge/engine` · run `-run '^TestBuildStageSteps_MissingInboundSource$'` · `shingo-edge/engine/step_builders_test.go:623` @ `9ab6851d` · tags `none`
- code: DEAD (brief J J2: BuildStageSteps with a blank source, deleted in the same commit)
- assertion map: none survives: the builder is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit, so no mutant of it can exist at the tip
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### STALE — `TestFirstPickupNode`
- test: `TestFirstPickupNode` · pkg `shingocore/dispatch` · run `-run '^TestLiftOrigin$'` · `shingo-core/dispatch/loader_place_test.go:66` @ `9ab6851d` · tags `none`
- code: STALE (brief J J3: `firstPickupNode` is gone; the loader park reads the cart a set-down carries from the lift that first picked it up, `liftOrigin`, and the test was moved onto it and renamed)
- assertion map: every row kept → `TestLiftOrigin` (`shingo-core/dispatch/loader_place_test.go:67`), asked at the set-down after the pickup: a return's leading wait is skipped (LINE), a supply lifts at its home (HOME), no pickup and an empty plan answer nothing, a node-less pickup is not the answer (HOME). "First of several pickups wins" becomes "a re-collect carries the cart it set down" (HOME, through STAGE). Added: a 1-Robot Swap's part change sets the line's old cart down last (LINE, not the trip's first lift HOME-B) and the new full on the line (HOME-B)
- mutation: `liftOrigin` follows no re-collect (`if o, ok := setDown[s.Node]; false && ...`) → `loader_place_test.go:101: liftOrigin(step 8) lifted at "OSTAGE", want "LINE"`, and the re-collect and new-full rows (`gate-fast/lanes-B/j-park/mutation-J3-liftorigin-spotclear.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestHomeClearForReturn_PassContextDecidesAsTheReads`
- test: `TestHomeClearForReturn_PassContextDecidesAsTheReads` · pkg `shingocore/dispatch` · run `-run '^TestSpotClearAt_PassContextDecidesAsTheReads$'` · `shingo-core/dispatch/loader_place_docker_test.go:949` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3: `homeClearForReturn` is gone as its own arm; its sibling loop is `spotClearAt`'s, the loader park's one spot question, and the test was moved onto it and renamed)
- assertion map: every shape and want kept → `TestSpotClearAt_PassContextDecidesAsTheReads` (`shingo-core/dispatch/loader_place_docker_test.go:787`): the home occupied and the sibling lifting it, true; the sibling lifting elsewhere, false; the home empty, true; a pass holding another leg falls back to the reads, true; asked with the pass context and without, alike. It asks at the return's set-down (`lastDropIndex`)
- mutation: `spotClearAt` credits no sibling (`... || true { return false }`) → `loader_place_docker_test.go:835: reads false, pass context false, want true for both` on the two sibling shapes (`gate-fast/lanes-B/j-park/mutation-J3-liftorigin-spotclear.log`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_BufferFull_Drains`
- test: `TestPlaceForDedicatedLoader_BufferFull_Drains` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_BufferFull_Drains$'` · `shingo-core/dispatch/loader_place_docker_test.go:143` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the no-wait leg lifted at a home, `pickup(home) dropoff(outbound)`, that Pattern A placed, and the drain only that leg reached; no Edge builder writes the leg, `TestLoaderPark_EveryBuilderLeg`)
- assertion map: nothing moves: it pinned the drain, which is gone. A set-down at no loader member (the outbound) is never touched by the walk; a full loader makes a set-down at a member wait (`TestLoaderPark_TheBriefsRows`, "Sequential removal through its home, no buffer free")
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_BufferFull_RecordsNoSlotAction`
- test: `TestPlaceForDedicatedLoader_BufferFull_RecordsNoSlotAction` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_BufferFull_RecordsNoSlotAction$'` · `shingo-core/dispatch/loader_place_docker_test.go:567` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the drain and its `loader_park_no_slot` recovery record; the record had no reader outside tests)
- assertion map: nothing moves: the record is no longer written. The other reader, `TestLoaderPark_EveryBuilderLeg`'s "drain" mark, went in the same commit
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_HomeFree_ReturnsHome`
- test: `TestPlaceForDedicatedLoader_HomeFree_ReturnsHome` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_HomeFree_ReturnsHome$'` · `shingo-core/dispatch/loader_place_docker_test.go:86` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the no-wait leg lifted at a home that Pattern A moved back onto that home; no Edge builder writes it)
- assertion map: nothing moves: the leg's drop is the outbound, no loader member, and stays there. A return to a free home stays home: `TestLoaderPlacementPicks` "return-home-clear / none"
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_HomeSource_PatternAStillShortCircuits`
- test: `TestPlaceForDedicatedLoader_HomeSource_PatternAStillShortCircuits` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_HomeSource_PatternAStillShortCircuits$'` · `shingo-core/dispatch/loader_place_docker_test.go:420` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3: Pattern A and its short-circuit are deleted)
- assertion map: nothing moves: the short-circuit is gone with the pattern
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_NonHomeSource_FallsThroughToPatternB`
- test: `TestPlaceForDedicatedLoader_NonHomeSource_FallsThroughToPatternB` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_NonHomeSource_FallsThroughToPatternB$'` · `shingo-core/dispatch/loader_place_docker_test.go:381` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3: the Pattern A / Pattern B split whose fall-through it pinned is deleted; one walk asks every set-down)
- assertion map: its landing (a set-down at a home with a restock in flight goes to the buffer) is `TestLoaderPlacementPicks` "home-capacity-gate / in-flight to home" and "return-home-clear / in-flight to home"
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_RestockInFlight_ParksBuffer`
- test: `TestPlaceForDedicatedLoader_RestockInFlight_ParksBuffer` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_RestockInFlight_ParksBuffer$'` · `shingo-core/dispatch/loader_place_docker_test.go:102` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the no-wait leg lifted at a home it rode)
- assertion map: its rule (a restock in flight to the home sends the cart to a buffer) is `TestLoaderPlacementPicks` "return-home-clear / in-flight to home" and `TestPlaceForDedicatedLoader_Race_RestockInFlight_AllYieldBuffer`, on returns with a wait
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_ReturnWithWait_UnknownRole_KeepsProxyBehaviour`
- test: `TestPlaceForDedicatedLoader_ReturnWithWait_UnknownRole_KeepsProxyBehaviour` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_ReturnWithWait_UnknownRole_KeepsProxyBehaviour$'` · `shingo-core/dispatch/loader_place_docker_test.go:540` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the role guess, `legReturnsToHome`, and the wait proxy, `hasWaitStep`, it pinned; the park reads no role)
- assertion map: its shape now lands on the home its sibling lifts, as the builder rows `{staged,home-staging}/two_robot/steady/B pn=none` in `TestLoaderPark_EveryBuilderLeg` pin (moved BUF to HOME in the same commit)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPlaceForDedicatedLoader_SelfDeliversHome_ParksBuffer`
- test: `TestPlaceForDedicatedLoader_SelfDeliversHome_ParksBuffer` · pkg `shingocore/dispatch` · run `-run '^TestPlaceForDedicatedLoader_SelfDeliversHome_ParksBuffer$'` · `shingo-core/dispatch/loader_place_docker_test.go:120` @ `9ab6851d` · tags `docker`
- code: STALE (brief J J3 deleted the no-wait leg lifted at a home it rode, `pickup(home) dropoff(home) dropoff(outbound)`)
- assertion map: nothing moves: its set-down at the home is clear at its step (its own pickup lifts the home's cart) and stays; a single-robot swap through its home is the builder row `{staged,home-staging}/single_robot/steady/A` (`TestLoaderPark_EveryBuilderLeg`, moved BUF to HOME in the same commit)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowReadiness_NilNilIsReady`
- test: `TestFlowReadiness_NilNilIsReady` · pkg `shingoedge/domain` · run `-run '^TestFlowReadiness_NilNilIsReady$'` · `shingo-edge/domain/flow_readiness_test.go:14` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted `ValidateFlowChangeoverReadiness`; the save preview's pair check asks the planner, engine `planFindings`)
- assertion map: two styles with no claims plan no action, so `planFindings` returns none: the planner's empty plan (`TestPreviewFlow_TheReadinessCheckAsksThePlanner` "plans" asserts no finding for a pair that plans)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowReadiness_MatchesPlannerRegistry`
- test: `TestFlowReadiness_MatchesPlannerRegistry` · pkg `shingoedge/domain` · run `-run '^TestFlowReadiness_MatchesPlannerRegistry$'` · `shingo-edge/domain/flow_readiness_test.go:28` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted both halves it compared: the readiness walk and the registry it walked, `flowspec.Changeover`)
- assertion map: nothing is left to agree: the check is the planner's own answer (`planFindings`), so it cannot disagree with it; `TestPreviewFlow_TheReadinessCheckAsksThePlanner` pins a pair each way (one the old table called unready that plans, one it called ready that cannot plan)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowReadiness_ReadySwapHasNoFindings`
- test: `TestFlowReadiness_ReadySwapHasNoFindings` · pkg `shingoedge/domain` · run `-run '^TestFlowReadiness_ReadySwapHasNoFindings$'` · `shingo-edge/domain/flow_readiness_test.go:58` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted `ValidateFlowChangeoverReadiness`)
- assertion map: a swap that plans has no finding: `TestPreviewFlow_TheReadinessCheckAsksThePlanner` "plans"
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowReadiness_OnlyOrderBuildingPairsAreChecked`
- test: `TestFlowReadiness_OnlyOrderBuildingPairsAreChecked` · pkg `shingoedge/domain` · run `-run '^TestFlowReadiness_OnlyOrderBuildingPairsAreChecked$'` · `shingo-edge/domain/flow_readiness_test.go:84` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2: the check reports every position the planner cannot plan, a drop and an add included, which this test said it skipped)
- assertion map: a drop whose leaving claim has no destination is now a finding, as START refuses it: `TestPreviewFlow_FindingsFromValidatorAndReadiness` (FLOW-SWAP/from/outbound_destination) and `TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowReadiness_PairsByNodeNameInOrder`
- test: `TestFlowReadiness_PairsByNodeNameInOrder` · pkg `shingoedge/domain` · run `-run '^TestFlowReadiness_PairsByNodeNameInOrder$'` · `shingo-edge/domain/flow_readiness_test.go:119` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted `ValidateFlowChangeoverReadiness`; the preview's findings are ordered by `sortFindings`, node then side then field)
- assertion map: the order is `sortFindings`', the same for every finding of the preview; claims pair by node in the planner's diff (`DiffStyleClaims`), as they did here
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowspecChangeoverOrderReproducesPlannerLists`
- test: `TestFlowspecChangeoverOrderReproducesPlannerLists` · pkg `shingoedge/domain/flowspec` · run `-run '^TestFlowspecChangeoverOrderReproducesPlannerLists$'` · `shingo-edge/domain/flowspec/flowspec_test.go:270` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted `flowspec.Changeover`, `ChangeoverOrder` and `RequiredSideFields`; a refusal names one field, the first its builder lacks)
- assertion map: which field each mode's swap names: `TestChangeoverSwap_PerModeNamesTheFieldAndTheStyle`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlowspecSaveCoversPlan`
- test: `TestFlowspecSaveCoversPlan` · pkg `shingoedge/domain/flowspec` · run `-run '^TestFlowspecSaveCoversPlan$'` · `shingo-edge/domain/flowspec/flowspec_test.go:367` @ `9ab6851d` · tags `none`
- code: STALE (brief K K2 deleted the plan-time table it compared the save's rows with)
- assertion map: the plan's needs are the builders' (`needsDirectTripFields`, `buildChangeoverSwap`); per row of every pair of swap types, whether each claim saves by its steady row and what the planner plans are in `TestChangeoverRules_Table`'s golden, and every refusal there names its style and field (`TestChangeoverRules_13_EveryRefusalNamesTheStyleAndTheField`). The one known way a saving pair cannot plan, a blank inbound source, is listed in docs/changeover-rules.md
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestFlowspecMatchesRequiredChangeoverFields`
- test: `TestFlowspecMatchesRequiredChangeoverFields` · pkg `shingoedge/engine` · run `-run '^TestFlowspecMatchesRequiredChangeoverFields$'` · `shingo-edge/engine/changeover_planner_test.go:1157` @ `9ab6851d` · tags `none`
- code: FOLD into `TestChangeoverSwap_AFullPairPlansAndARefusalNamesTheBlankSide` (brief K K2: the registry it compared the planner with is deleted)
- assertion map: kept: for every configurable mode, press_position and "simple", a fully populated pair plans; each side blanked on its own, a refusal names that side and never the full one. Gone: the registry-agreement half (no registry)
- mutation: `buildTwoRobotChangeoverSwap` names the entering style for a missing outbound destination: the new test fails ("mode "two_robot" with the from side blank: the refusal ... does not name that side")
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequiredChangeoverFields_PerMode`
- test: `TestRequiredChangeoverFields_PerMode` · pkg `shingoedge/engine` · run `-run '^TestRequiredChangeoverFields_PerMode$'` · `shingo-edge/engine/changeover_planner_test.go:799` @ `9ab6851d` · tags `none`
- code: FOLD into `TestChangeoverSwap_PerModeNamesTheFieldAndTheStyle` (brief K K2: `requiredChangeoverFields` is deleted; the builders name the field)
- assertion map: every case kept, through `planSwapAction`; the refusal is a `cannotPlanError` and names "leaving style" or "entering style" where it said "from-claim" or "to-claim". One case's answer moves with rule 6: a 1-Robot Swap into a claim with no staging and no source has no place for the new bin, so it is rule 8's direct trip, which names the entering style's inbound source (was "to-claim Inbound staging")
- mutation: `buildTwoRobotChangeoverSwap` without its destination check: `two_robot_missing_destination` fails ("expected a refusal, got none")
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRecipeSpots_AThirdPositionKeepsItsPairingLikeTheDeck`
- test: `TestRecipeSpots_AThirdPositionKeepsItsPairingLikeTheDeck` · pkg `shingoedge/domain` · run `-run '^TestRecipeSpots_AThirdPositionKeepsItsPairingLikeTheDeck$'` · `shingo-edge/domain/recipe_spots_test.go:20` @ `9ab6851d` · tags `none`
- code: FOLD into `TestRecipeSpots_TwoLegalMovesThatMakeAnUnknownPairingAreRefused` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: kept, on an on-deck spot in place of the third position: the spots and their targets, a move to a place no recipe pairs refused by name, two moves each legal alone that together make an unknown pairing refused, and the pre-fill offering neither. Gone: the third position as a job of its own (`SpotJobThird`, deleted)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildProducePlan_PrimesOnlyTheUnprimedPosition`
- test: `TestBuildProducePlan_PrimesOnlyTheUnprimedPosition` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_PrimesOnlyTheUnprimedPosition$'` · `shingo-edge/engine/produce_prime_test.go:239` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: with one on-deck position, "one of two vacant on-deck positions already inbound" cannot arise; a vacant on-deck with an empty already inbound is not primed again: the test before it in `produce_prime_test.go` (`plan.Chain.Count() != 0`)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildProducePlan_ThreePositionPrimesBoth`
- test: `TestBuildProducePlan_ThreePositionPrimesBoth` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_ThreePositionPrimesBoth$'` · `shingo-edge/engine/produce_prime_test.go:114` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press with its one on-deck vacant primes it ahead of the swap: `TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildSwapDispatch_TwoRobotPressIndex_ThreePosition`
- test: `TestBuildSwapDispatch_TwoRobotPressIndex_ThreePosition` · pkg `shingoedge/engine` · run `-run '^TestBuildSwapDispatch_TwoRobotPressIndex_ThreePosition$'` · `shingo-edge/engine/swap_dispatch_test.go:227` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: the two-position press's legs: `TestBuildSwapDispatch_TwoRobotPressIndex` and the wire golden (`TestSwapWireGolden`); a leg that places a bin on the press and ends elsewhere no longer exists
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionFromItsSeat`
- test: `TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionFromItsSeat` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_PressIndex2PosToPressIndex3Pos_PlansTheNewPositionFromItsSeat$'` · `shingo-edge/engine/changeover_diff_test.go:840` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press cannot gain a position on the same front; a position only the entering style uses is planned from its seat in `TestFanOutCrossMode_SingleRobotToPressIndex_PlansTheBackFromItsSeat`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutCrossMode_PressIndex3PosToPressIndex2Pos_SynthesizesDropForRetiredPosition`
- test: `TestFanOutCrossMode_PressIndex3PosToPressIndex2Pos_SynthesizesDropForRetiredPosition` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_PressIndex3PosToPressIndex2Pos_SynthesizesDropForRetiredPosition$'` · `shingo-edge/engine/changeover_diff_test.go:882` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press cannot lose a position on the same front; a position only the leaving style uses is a Drop in `TestFanOutCrossMode_PressIndexToSingleRobot_SynthesizesBackDrop`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestFanOutCrossMode_PressIndex3PosToSingleRobot_SynthesizesBackMiddleDrops`
- test: `TestFanOutCrossMode_PressIndex3PosToSingleRobot_SynthesizesBackMiddleDrops` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_PressIndex3PosToSingleRobot_SynthesizesBackMiddleDrops$'` · `shingo-edge/engine/changeover_diff_test.go:694` @ `9ab6851d` · tags `none`
- code: FOLD into `TestFanOutCrossMode_PressIndexToSingleRobot_SynthesizesBackDrop` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: every assertion kept for the one back position (Drop, from-claim kept with its outbound, paired cleared; front untouched); the middle position is gone
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestFanOutCrossMode_PressIndex3PosToTwoRobot_SynthesizesBackMiddleDrops`
- test: `TestFanOutCrossMode_PressIndex3PosToTwoRobot_SynthesizesBackMiddleDrops` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_PressIndex3PosToTwoRobot_SynthesizesBackMiddleDrops$'` · `shingo-edge/engine/changeover_diff_test.go:811` @ `9ab6851d` · tags `none`
- code: FOLD into `TestFanOutCrossMode_PressIndexToTwoRobot_SynthesizesBackDrop` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: kept: the cross-mode Drop for every position behind the front, now one
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestFanOutCrossMode_SingleRobotToPressIndex3Pos_PlansEachIncomingPositionFromItsSeat`
- test: `TestFanOutCrossMode_SingleRobotToPressIndex3Pos_PlansEachIncomingPositionFromItsSeat` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_SingleRobotToPressIndex3Pos_PlansEachIncomingPositionFromItsSeat$'` · `shingo-edge/engine/changeover_diff_test.go:753` @ `9ab6851d` · tags `none`
- code: FOLD into `TestFanOutCrossMode_SingleRobotToPressIndex_PlansTheBackFromItsSeat` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: kept, on the one back position: a bin bound there is the per-position Swap with both claims the incoming claim's and a Swap that builds; a vacant and an unknown seat are each the Add of the incoming claim with no inbound staging
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutPressIndexDifferentBinType_2PosTo3Pos_ThirdPositionAddOnly`
- test: `TestFanOutPressIndexDifferentBinType_2PosTo3Pos_ThirdPositionAddOnly` · pkg `shingoedge/engine` · run `-run '^TestFanOutPressIndexDifferentBinType_2PosTo3Pos_ThirdPositionAddOnly$'` · `shingo-edge/engine/changeover_diff_test.go:529` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press cannot gain a position on the same front
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutPressIndexDifferentBinType_3PosTo2Pos_ThirdPositionDropOnly`
- test: `TestFanOutPressIndexDifferentBinType_3PosTo2Pos_ThirdPositionDropOnly` · pkg `shingoedge/engine` · run `-run '^TestFanOutPressIndexDifferentBinType_3PosTo2Pos_ThirdPositionDropOnly$'` · `shingo-edge/engine/changeover_diff_test.go:497` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press cannot lose a position on the same front
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestFanOutPressIndexDifferentBinType_3PosTo3Pos_Emits3Diffs`
- test: `TestFanOutPressIndexDifferentBinType_3PosTo3Pos_Emits3Diffs` · pkg `shingoedge/engine` · run `-run '^TestFanOutPressIndexDifferentBinType_3PosTo3Pos_Emits3Diffs$'` · `shingo-edge/engine/changeover_diff_test.go:449` @ `9ab6851d` · tags `none`
- code: FOLD into `TestFanOutPressIndexDifferentBinType_Emits2Diffs` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: every assertion kept over the two positions: one Swap per position, synthesized claims at the press-position mode, the paired field cleared, each style's part kept
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPressPositions_APositionAddedToTheSamePressIsDeliveredTo`
- test: `TestPressPositions_APositionAddedToTheSamePressIsDeliveredTo` · pkg `shingoedge/engine` · run `-run '^TestPressPositions_APositionAddedToTheSamePressIsDeliveredTo$'` · `shingo-edge/engine/changeover_press_positions_test.go:80` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: a press cannot gain a position on the same front; a position only the entering style uses: `TestFanOutCrossMode_SingleRobotToPressIndex_PlansTheBackFromItsSeat`, `TestPressPositions_TheNewBackGetsNoLift`
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestClaimGeometryHasOneDerivationPoint`
- test: `TestClaimGeometryHasOneDerivationPoint` · pkg `shingo/protocol` · run `-run '^TestClaimGeometryHasOneDerivationPoint$'` · `protocol/claim_geometry_drift_test.go:61` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"): the guard refused a `[]string` naming both the paired and the second paired position, and the second is gone)
- assertion map: none left to keep: a list of a press's positions is now one name, which the guard never matched (a one-element list was its "positional read"); the derivations it pointed at stay (`NodeClaim.Positions`, `ExtensionPositions`, `plantspec.Claim.Positions`)
- mutation: none run for this row: the field it read is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `shingo-core/plantspec/plantspec.go` (Positions), `shingo-edge/domain/cell_picture_version.go` (claimFingerprint), `docs/ui-style-guide/24-drift-detection.md` (generated)
- verified at: the commit that adds this row

### STALE — `TestBuildSwapChangeoverSteps_PressIndex_3Pos`
- test: `TestBuildSwapChangeoverSteps_PressIndex_3Pos` · pkg `shingoedge/engine` · run `-run '^TestBuildSwapChangeoverSteps_PressIndex_3Pos$'` · `shingo-edge/engine/step_builders_test.go:211` @ `9ab6851d` · tags `none`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: the two-position press changeover's legs: `TestBuildSwapChangeoverSteps_PressIndex_2Pos` and the wire golden (`TestSwapWireGolden`)
- mutation: none run for this row: the code it ran is deleted
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestF1bBackstop_ThreePositionR2StillAlarms`
- test: `TestF1bBackstop_ThreePositionR2StillAlarms` · pkg `shingoedge/engine` · run `-run '^TestF1bBackstop_ThreePositionR2StillAlarms$'` · `shingo-edge/engine/wiring_delivered_f1b_noop_test.go:87` @ `9ab6851d` · tags `none`
- code: FOLD into `TestF1bBackstop_AFlippedR2StillAlarms` (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"))
- assertion map: kept: a leg that sets a bin on the press and ends elsewhere raises the one alarm; its steps are the flipped two-position R2's (it ends at the back after the refill), where they were the three-position R2's
- mutation: none run for this row: the predicate is unchanged; the test's steps moved to a shape a builder makes
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestVacantPickup_TheSecondPairedPositionToo`
- test: `TestVacantPickup_TheSecondPairedPositionToo` · pkg `shingocore/dispatch` · run `-run '^TestVacantPickup_TheSecondPairedPositionToo$'` · `shingo-core/dispatch/vacant_pickup_docker_test.go:556` @ `9ab6851d` · tags `docker`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"); Core no longer reads the second paired position)
- assertion map: a vacant dependent position's pickup is fetched from the press's inbound source: the on-deck (paired) position's, in the other `TestVacantPickup_` cases
- mutation: none run for this row: the column it read is no longer read
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestToteLift_ASecondPairedPositionIsNoOutside`
- test: `TestToteLift_ASecondPairedPositionIsNoOutside` · pkg `shingocore/engine` · run `-run '^TestToteLift_ASecondPairedPositionIsNoOutside$'` · `shingo-core/engine/tote_lift_docker_test.go:222` @ `9ab6851d` · tags `docker`
- code: STALE (the three-position index press is removed (brief K cut 4 item 1, owner: "full removal now"); Core no longer reads the second paired position)
- assertion map: the outside cart is the paired position's alone (`FedClaimSQL`), pinned by `TestToteLift_ASequentialPartnerIsNoOutside` and the `TestToteWant_TheShape` cases
- mutation: none run for this row: the column it set is no longer read
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestAssignDispatch_StepsA_PayloadStampFollowsCarriesFromPayloadA`
- test: `TestAssignDispatch_StepsA_PayloadStampFollowsCarriesFromPayloadA` · pkg `shingoedge/engine` · run `-run '^TestAssignDispatch_StepsA_PayloadStampFollowsCarriesFromPayloadA$'` · `shingo-edge/engine/step_builders_test.go:703` @ `9ab6851d` · tags `none`
- code: FOLD into `TestAssignSwap_Trip_PayloadStampFollowsCarriesLeaving` (brief M, M4: `assignDispatch` and `ChangeoverDispatch` are deleted; the one door's `assignSwap` wires a `positionSwap`'s legs)
- assertion map: both cases kept: a one-order trip whose take-away lifts an old bin (`carriesLeaving`, was `CarriesFromPayloadA`) names the leaving part (LK41) on its supply order; one whose take-away does not leaves the order's part blank
- mutation: `assignSwap` naming the leaving part on a trip whatever `carriesLeaving` says: the new test fails ("PayloadCode = "LK41", want blank")
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDirectSingleLegSwap_LeavesTheProcessNodeBlank`
- test: `TestDirectSingleLegSwap_LeavesTheProcessNodeBlank` · pkg `shingocore/www` · run `-run '^TestDirectSingleLegSwap_LeavesTheProcessNodeBlank$'` · `shingo-core/www/handlers_test_orders_swap_test.go:35` @ `9ab6851d` · tags `docker`
- code: STALE
- assertion map: renamed `TestDirectSingleLegSwap_NamesTheProcessNode` (`shingo-core/www/handlers_test_orders_swap_test.go`) and flipped when the /test-orders page began sending the Edge's legs (shared/parkvectors, whose process_node is the line on every case): one order, as before (kept); its process node is the line, not blank (flipped). The blank was the page's alone; the Edge names the process node on every leg it builds (`shingo-edge/engine/swap_dispatch.go` buildSwapDispatch). Commit: "fix(www): send the Edge's swap legs from the test-orders page".
- mutation: none run for this row; the new shapes pin, `TestTestOrdersSwapsAreTheEdgesShapes`, was seen red on the old builders (process node blank on the sequential and single-robot legs among its rows)
- coverage Δ: not measured for this row (the same handler path runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestBuildSwapDispatch_Simple`
- test: `TestBuildSwapDispatch_Simple` · pkg `shingoedge/engine` · run `-run '^TestBuildSwapDispatch_Simple$'` · `shingo-edge/engine/swap_dispatch_test.go:28` @ `9ab6851d` · tags `none`
- code: STALE
- assertion map: renamed `TestBuildSwapDispatch_ATypeWithNoSwapIsRefusedByName` (`shingo-edge/engine/swap_dispatch_test.go`) and flipped by the owner's answer 3 to brief M (2026-11-28: a swap type with no arm is refused by name; the bare-move fallback is deleted): the same blank, "simple" and unknown-name cases, plus manual_swap, now want no dispatch and the refusal naming the type, where they wanted (nil, nil) for the planner's bare move
- mutation: the new test run against the old `swap_dispatch.go`/`consume_plan.go`/`produce_plan.go`: every case fails (no error where the refusal is wanted)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestBuildConsumePlan_SimpleMode`
- test: `TestBuildConsumePlan_SimpleMode` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_SimpleMode$'` · `shingo-edge/engine/consume_plan_test.go:40` @ `9ab6851d` · tags `none`
- code: STALE
- assertion map: renamed `TestBuildConsumePlan_ATypeWithNoSwapIsRefused` (`shingo-edge/engine/consume_plan_test.go`) and flipped by the owner's answer 3 to brief M: a "simple" row on an occupied line wanted the bare delivery from its source (SimpleMove, FILLED-STORAGE to CONSUME-NODE); it now wants the refusal by name, on an occupied line and on a vacant one (REQUEST asks noSwapOfItsOwn before the vacant line's delivery)
- mutation: the new test run against the old plan builders: it fails on both lines (a plan, no error)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestOperatorStations_CompleteProductionCutover_Success`
- test: `TestOperatorStations_CompleteProductionCutover_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_CompleteProductionCutover_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1341` @ `9ab6851d` · tags `none`
- code: STALE
- assertion map: it posted CUTOVER on the stub engine with no changeover open and wanted 200 "ok", which pinned the defect (the engine's CUTOVER is a logged no-op with nothing open, and the HTTP door answered it as a cutover). Split in two and flipped (brief M, lane m-cutover-door): nothing open now wants 400 "no changeover is open on this process: nothing to cut over" and no broadcast (`TestOperatorStations_CompleteProductionCutover_NothingOpenIsRefused`, flipped); an open changeover with a green gate keeps 200 "ok" (`TestOperatorStations_CompleteProductionCutover_OpenChangeoverCutsOver`, kept, now on the real engine, and it reads back the row completed by `manual`, the style flipped and the cutover-complete broadcast). Added: `TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused` (cancelled; Mark as running). Commit: "fix(www): refuse a CUTOVER with no changeover open".
- mutation: none run for this row; the new pins run against the old handler: NothingOpenIsRefused and both EndedBeforeTheDoorIsRefused rows fail ("status: got 200, want 400"), OpenChangeoverCutsOver passes (the control)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestScenario_StagedToolingChangeover_RefusesWithoutStaging`
- test: `TestScenario_StagedToolingChangeover_RefusesWithoutStaging` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_StagedToolingChangeover_RefusesWithoutStaging$'` · `integration/scenarios/staged_tooling_changeover_test.go:201` @ `9ab6851d` · tags `docker`
- code: STALE (the owner's fifth answers, 2026-11-28, rules 1 and 2: START's refusal of a tool change with no inbound staging is deleted (`af1ca3dd`); no staging picked means the new bin waits at its source until Tooling done. The scenario was left red by that commit, whose lane ran no integration scenarios)
- assertion map: flipped into `TestScenario_StagedToolingChangeover_NothingPickedWaitsAtTheSource` (same file, same seed with no staging): START now plans, the marked position's order waits at its source `ST-SRC` right before its pickup there, and no robot waits on the line's apron, where the old test asked for a refusal naming the cell and the field and no active changeover
- mutation: none run for this row; the new pin is the ruled shape the engine pins already hold (`TestToolChange_NothingPickedWaitsAtTheSource`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the file's pass condition 6 (its header comment) now states the ruled shape
- verified at: the commit that adds this row

### STALE — `TestRefuseToolingChangeoverWithoutStaging`
- test: `TestRefuseToolingChangeoverWithoutStaging` · pkg `shingoedge/engine` · run `-run '^TestRefuseToolingChangeoverWithoutStaging$'` · `shingo-edge/engine/changeover_tooling_test.go:420` @ `9ab6851d` · tags `none`
- code: STALE (the owner's fifth answers, 2026-11-28, rule 2: START's refusal of a tool change with no inbound staging, `refuseToolingChangeoverWithoutStaging`, is deleted; no staging picked means each new bin waits at its source until Tooling done)
- assertion map: flipped into `TestToolChange_NothingPickedWaitsAtTheSource` (`shingo-edge/engine/changeover_tooling_test.go`): the same disjoint shape (a marked press on two nodes, the incoming press on two others with no staging) now plans, each added position held at its source, where it was refused naming the cell and the field
- mutation: none run for this row; the new pin run against the old decorator fails (the added positions were delivered with no hold: `retrieve(source=EMPTIES,delivery=PLN_005)`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestRefuseToolingChangeoverWithoutStaging_EveryMarkedMode`
- test: `TestRefuseToolingChangeoverWithoutStaging_EveryMarkedMode` · pkg `shingoedge/engine` · run `-run '^TestRefuseToolingChangeoverWithoutStaging_EveryMarkedMode$'` · `shingo-edge/engine/changeover_tooling_test.go:445` @ `9ab6851d` · tags `none`
- code: STALE (as above: the refusal is deleted)
- assertion map: a marked single-robot cell with no staging was refused at START; it now plans its own node held at its source, as every marked position with nothing picked (`TestToolChange_NothingPickedWaitsAtTheSource`, the same-node press; the save's half, `TestValidateNodeClaim_AToolChangeWithNoPickSaves`, every type that takes marks)
- mutation: none run for this row (the function it called is deleted)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRefuseToolingChangeoverWithoutStaging_IgnoresUnmarkedPresses`
- test: `TestRefuseToolingChangeoverWithoutStaging_IgnoresUnmarkedPresses` · pkg `shingoedge/engine` · run `-run '^TestRefuseToolingChangeoverWithoutStaging_IgnoresUnmarkedPresses$'` · `shingo-edge/engine/changeover_tooling_test.go:463` @ `9ab6851d` · tags `none`
- code: STALE (as above: the refusal is deleted, so there is nothing left for an unmarked changeover to be spared)
- assertion map: an unmarked changeover is not a tool change; `planToolingChangeover`'s zero value (`active()` false) still decorates nothing, which every unmarked row of `TestChangeoverRules_Table` keeps
- mutation: none run for this row (the function it called is deleted)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPartialHoldRetriesToComplete`
- test: `TestPartialHoldRetriesToComplete` · pkg `shingocore/dispatch` · run `-run '^TestPartialHoldRetriesToComplete$'` · `shingo-core/dispatch/complex_reserve_test.go:136` @ `07e0fa1a` · tags `docker`
- code: STALE (brief M eighth answers, loader model step 1: `Allocator.confirmComplexPlan` had no production caller and is deleted; the test now confirms through the hand a dispatch pass takes, `takeComplexHand`: `handFromComplexPlan` then `acquireHand`)
- assertion map: every assertion kept: tick 1 holds A only, tick 2 completes, both bins claimed by the order
- mutation: none run for this row (only the confirming door changed)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `dispatcher_test.go`'s TestAllocator_ConstructedAndWired comment names `takeComplexHand`
- verified at: the commit that adds this row

### STALE — `TestConfirmZeroRowsSurfacesClaimFailed`
- test: `TestConfirmZeroRowsSurfacesClaimFailed` · pkg `shingocore/dispatch` · run `-run '^TestConfirmZeroRowsSurfacesClaimFailed$'` · `shingo-core/dispatch/complex_reserve_test.go:196` @ `07e0fa1a` · tags `docker`
- code: STALE (as above: `confirmComplexPlan` deleted, the test moved onto the hand)
- assertion map: the reaped reservation refuses the confirm (a `codeClaimFailed` planning error → the hand's `HandRefusal` with `CauseClaimFailed`), the bin stays unclaimed, and the next reserve's confirm claims it (now asserted). Rider (a), a second confirm of a bin the order already claimed, is gone with the function: the hand opens the order's ask in its own transaction, so a dispatched order is never handed twice
- mutation: none run for this row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConfirmHealsClaimedButPendingBin`
- test: `TestConfirmHealsClaimedButPendingBin` · pkg `shingocore/dispatch` · run `-run '^TestConfirmHealsClaimedButPendingBin$'` · `shingo-core/dispatch/complex_reserve_test.go:256` @ `07e0fa1a` · tags `docker`
- code: STALE (as above)
- assertion map: every assertion kept: over the claimed-but-pending half-state the hand succeeds (the claim CAS is owner-idempotent), the reservation reads confirmed, exactly the one bin is claimed. `handFromComplexPlan`'s comment cites this test for that property
- mutation: none run for this row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConfirmPartialFailureConverges`
- test: `TestConfirmPartialFailureConverges` · pkg `shingocore/dispatch` · run `-run '^TestConfirmPartialFailureConverges$'` · `shingo-core/dispatch/complex_reserve_test.go:314` @ `07e0fa1a` · tags `docker`
- code: STALE (as above)
- assertion map: tick 1's failure on need #2 refuses the hand (was a `codeClaimFailed` planning error after A was claimed; now a `HandRefusal` and NONE of A, B, C claimed, because the hand is one transaction: stronger); tick 2's convergence assertions kept unchanged
- mutation: none run for this row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestReserveConfirm_EmptyLegClaimsEmptyCarrier`
- test: `TestReserveConfirm_EmptyLegClaimsEmptyCarrier` · pkg `shingocore/dispatch` · run `-run '^TestReserveConfirm_EmptyLegClaimsEmptyCarrier$'` · `shingo-core/dispatch/complex_empty_leg_test.go:27` @ `07e0fa1a` · tags `docker`
- code: STALE (as above); its fixture no longer seeds an ask, which the hand opens itself
- assertion map: every assertion kept: the empty claimed, the full not, the source leg's order_bins row names the empty
- mutation: none run for this row
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPulledDirectly_OffRestoresTodaysShape`
- test: `TestPulledDirectly_OffRestoresTodaysShape` · pkg `shingocore/service` · run `-run '^TestPulledDirectly_OffRestoresTodaysShape$'` · `shingo-core/service/two_stage_pulled_directly_docker_test.go:142` @ `9ab6851d` · tags `docker`
- code: STALE
- assertion map: renamed `TestPulledDirectly_OffKeepsTheGroup` (`shingo-core/service/two_stage_pulled_directly_docker_test.go`) and flipped by the owner's Q4 of brief M's eighth answers (every loader keeps its group, with one window and in pull mode too: no exemption): with pulled directly off, the window stands in stage 2's group, not in no group (flipped); a direct pair's stage 1 sends to that group, not to the one window (flipped, as a pulled-directly pair already did); a pull-mode pair's stage 1 sends to the wait group (kept); stage 2's own outbound is what the form sent (kept). Commit: "feat(nodes): make and keep a group for every loader".
- mutation: none run for this row; the renamed test was seen red at the parent `b0670e1a` (`red-c3-q4-at-parent.log` in the lane folder: "the window stands in <nil>")
- coverage Δ: not measured for this row (the same sync runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestSyncPairs_GroupsAnExistingStage1`
- test: `TestSyncPairs_GroupsAnExistingStage1` · pkg `shingocore/service` · run `-run '^TestSyncPairs_GroupsAnExistingStage1$'` · `shingo-core/service/two_stage_stage1_group_docker_test.go:119` @ `9ab6851d` · tags `docker`
- code: STALE
- assertion map: renamed `TestSyncPairs_MakesNoGroupAndKeepsTheOnesThereAre` (`shingo-core/service/two_stage_stage1_group_docker_test.go`) and flipped by the owner's R288 and the eighth answers' "the plants upgrade before anyone saves a loader" (Core makes a loader's group at its create and at the plant's save, never at its start): Core's start leaves a stage 1 that keeps no group with its window in no group (flipped), keeps the groups there are in step (a free stage-2 window joins stage 2's group, added), and the plant's save makes stage 1's group, TS-OLD · stage 1 (the old assertion, moved from the start to the save). Commit: "feat(nodes): make and keep a group for every loader".
- mutation: none run for this row; the renamed test was seen red at the parent `b0670e1a` (`red-c3-q4-at-parent.log`: "SyncPairs grouped stage 1's window")
- coverage Δ: not measured for this row
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### FOLD — `TestUtilsJSDashboardPrimitives`
- test: `TestUtilsJSDashboardPrimitives` · pkg `shingo/shared` · run `-run '^TestUtilsJSDashboardPrimitives$'` · `shared/dashboard_test.go:12` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.dashboard.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.dashboard.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsJSDelegateActions`
- test: `TestUtilsJSDelegateActions` · pkg `shingo/shared` · run `-run '^TestUtilsJSDelegateActions$'` · `shared/delegate_actions_test.go:12` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.delegateactions.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.delegateactions.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsEscapeJS`
- test: `TestUtilsEscapeJS` · pkg `shingo/shared` · run `-run '^TestUtilsEscapeJS$'` · `shared/escape_html_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.escape.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.escape.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsJSLiveDurations`
- test: `TestUtilsJSLiveDurations` · pkg `shingo/shared` · run `-run '^TestUtilsJSLiveDurations$'` · `shared/live_durations_test.go:12` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.livedurations.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.livedurations.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsPlantTimeJS`
- test: `TestUtilsPlantTimeJS` · pkg `shingo/shared` · run `-run '^TestUtilsPlantTimeJS$'` · `shared/planttimejs_test.go:17` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.planttime.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.planttime.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsJSSettingsPage`
- test: `TestUtilsJSSettingsPage` · pkg `shingo/shared` · run `-run '^TestUtilsJSSettingsPage$'` · `shared/settings_page_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.settings.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.settings.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestUtilsJSTableSort`
- test: `TestUtilsJSTableSort` · pkg `shingo/shared` · run `-run '^TestUtilsJSTableSort$'` · `shared/table_sort_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `utils.tablesort.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/utils.tablesort.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row
### DEAD — `TestCallDoor`
- test: `TestCallDoor` · pkg `shingocore/rds` · run `-run '^TestCallDoor$'` · `shingo-core/rds/devices_test.go:138` @ `9ab6851d` · tags `none`
- code: DEAD (`rds.Client.CallDoor` is deleted with the other fleet-client wrappers nothing calls: no caller in the five modules at this tip or at `9ab6851d`, none through `fleet.Backend` or the adapter's other interfaces, which reach the client only by name)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestCallDoor_Error`
- test: `TestCallDoor_Error` · pkg `shingocore/rds` · run `-run '^TestCallDoor_Error$'` · `shingo-core/rds/devices_test.go:172` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CallDoor` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestCallLift`
- test: `TestCallLift` · pkg `shingocore/rds` · run `-run '^TestCallLift$'` · `shingo-core/rds/devices_test.go:219` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CallLift` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestCallLift_Error`
- test: `TestCallLift_Error` · pkg `shingocore/rds` · run `-run '^TestCallLift_Error$'` · `shingo-core/rds/devices_test.go:240` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CallLift` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestCallTerminal`
- test: `TestCallTerminal` · pkg `shingocore/rds` · run `-run '^TestCallTerminal$'` · `shingo-core/rds/devices_test.go:10` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CallTerminal` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestCallTerminal_Error`
- test: `TestCallTerminal_Error` · pkg `shingocore/rds` · run `-run '^TestCallTerminal_Error$'` · `shingo-core/rds/devices_test.go:47` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CallTerminal` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestCreateJoinOrder`
- test: `TestCreateJoinOrder` · pkg `shingocore/rds` · run `-run '^TestCreateJoinOrder$'` · `shingo-core/rds/client_test.go:24` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CreateJoinOrder` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestCreateJoinOrder_Error`
- test: `TestCreateJoinOrder_Error` · pkg `shingocore/rds` · run `-run '^TestCreateJoinOrder_Error$'` · `shingo-core/rds/client_test.go:60` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.CreateJoinOrder` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestDisableDoor`
- test: `TestDisableDoor` · pkg `shingocore/rds` · run `-run '^TestDisableDoor$'` · `shingo-core/rds/devices_test.go:185` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.DisableDoor` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestDisableDoor_Error`
- test: `TestDisableDoor_Error` · pkg `shingocore/rds` · run `-run '^TestDisableDoor_Error$'` · `shingo-core/rds/devices_test.go:206` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.DisableDoor` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestDisableLift`
- test: `TestDisableLift` · pkg `shingocore/rds` · run `-run '^TestDisableLift$'` · `shingo-core/rds/devices_test.go:253` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.DisableLift` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestDownloadScene`
- test: `TestDownloadScene` · pkg `shingocore/rds` · run `-run '^TestDownloadScene$'` · `shingo-core/rds/scenes_test.go:13` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.DownloadScene` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestDownloadScene_HTTPError`
- test: `TestDownloadScene_HTTPError` · pkg `shingocore/rds` · run `-run '^TestDownloadScene_HTTPError$'` · `shingo-core/rds/scenes_test.go:36` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.DownloadScene` is deleted)
- assertion map: its refusal case (HTTPError) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetBlockDetails`
- test: `TestGetBlockDetails` · pkg `shingocore/rds` · run `-run '^TestGetBlockDetails$'` · `shingo-core/rds/orders_test.go:280` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetBlockDetails` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetBlockDetails_EmptyID`
- test: `TestGetBlockDetails_EmptyID` · pkg `shingocore/rds` · run `-run '^TestGetBlockDetails_EmptyID$'` · `shingo-core/rds/orders_test.go:314` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetBlockDetails` is deleted)
- assertion map: its refusal case (EmptyID) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetBlockDetails_NotFound`
- test: `TestGetBlockDetails_NotFound` · pkg `shingocore/rds` · run `-run '^TestGetBlockDetails_NotFound$'` · `shingo-core/rds/orders_test.go:328` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetBlockDetails` is deleted)
- assertion map: its refusal case (NotFound) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetDevicesStatus_Error`
- test: `TestGetDevicesStatus_Error` · pkg `shingocore/rds` · run `-run '^TestGetDevicesStatus_Error$'` · `shingo-core/rds/devices_test.go:123` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetDevicesStatus` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetDevicesStatus_NoFilter`
- test: `TestGetDevicesStatus_NoFilter` · pkg `shingocore/rds` · run `-run '^TestGetDevicesStatus_NoFilter$'` · `shingo-core/rds/devices_test.go:62` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetDevicesStatus` is deleted)
- assertion map: the request it sends (NoFilter) and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetDevicesStatus_WithFilter`
- test: `TestGetDevicesStatus_WithFilter` · pkg `shingocore/rds` · run `-run '^TestGetDevicesStatus_WithFilter$'` · `shingo-core/rds/devices_test.go:100` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetDevicesStatus` is deleted)
- assertion map: the request it sends (WithFilter) and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetLicenseInfo`
- test: `TestGetLicenseInfo` · pkg `shingocore/rds` · run `-run '^TestGetLicenseInfo$'` · `shingo-core/rds/system_test.go:59` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetLicenseInfo` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetLicenseInfo_EmptyData`
- test: `TestGetLicenseInfo_EmptyData` · pkg `shingocore/rds` · run `-run '^TestGetLicenseInfo_EmptyData$'` · `shingo-core/rds/system_test.go:121` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetLicenseInfo` is deleted)
- assertion map: its refusal case (EmptyData) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetLicenseInfo_RDSErrorCode`
- test: `TestGetLicenseInfo_RDSErrorCode` · pkg `shingocore/rds` · run `-run '^TestGetLicenseInfo_RDSErrorCode$'` · `shingo-core/rds/system_test.go:103` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetLicenseInfo` is deleted)
- assertion map: its refusal case (RDSErrorCode) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetMutexGroupStatus`
- test: `TestGetMutexGroupStatus` · pkg `shingocore/rds` · run `-run '^TestGetMutexGroupStatus$'` · `shingo-core/rds/mutex_test.go:111` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetMutexGroupStatus` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetMutexGroupStatus_BadJSON`
- test: `TestGetMutexGroupStatus_BadJSON` · pkg `shingocore/rds` · run `-run '^TestGetMutexGroupStatus_BadJSON$'` · `shingo-core/rds/mutex_test.go:153` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetMutexGroupStatus` is deleted)
- assertion map: its refusal case (BadJSON) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetOrderByBlockID`
- test: `TestGetOrderByBlockID` · pkg `shingocore/rds` · run `-run '^TestGetOrderByBlockID$'` · `shingo-core/rds/orders_test.go:154` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetOrderByBlockID` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetOrderByBlockID_EmptyID`
- test: `TestGetOrderByBlockID_EmptyID` · pkg `shingocore/rds` · run `-run '^TestGetOrderByBlockID_EmptyID$'` · `shingo-core/rds/orders_test.go:176` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetOrderByBlockID` is deleted)
- assertion map: its refusal case (EmptyID) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetOrderByExternalID`
- test: `TestGetOrderByExternalID` · pkg `shingocore/rds` · run `-run '^TestGetOrderByExternalID$'` · `shingo-core/rds/orders_test.go:96` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetOrderByExternalID` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetOrderByExternalID_EmptyID`
- test: `TestGetOrderByExternalID_EmptyID` · pkg `shingocore/rds` · run `-run '^TestGetOrderByExternalID_EmptyID$'` · `shingo-core/rds/orders_test.go:127` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetOrderByExternalID` is deleted)
- assertion map: its refusal case (EmptyID) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetOrderByExternalID_NotFound`
- test: `TestGetOrderByExternalID_NotFound` · pkg `shingocore/rds` · run `-run '^TestGetOrderByExternalID_NotFound$'` · `shingo-core/rds/orders_test.go:141` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetOrderByExternalID` is deleted)
- assertion map: its refusal case (NotFound) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetProfiles`
- test: `TestGetProfiles` · pkg `shingocore/rds` · run `-run '^TestGetProfiles$'` · `shingo-core/rds/system_test.go:13` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetProfiles` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetRobotMap`
- test: `TestGetRobotMap` · pkg `shingocore/rds` · run `-run '^TestGetRobotMap$'` · `shingo-core/rds/robots_test.go:115` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetRobotMap` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetRobotMap_HTTPError`
- test: `TestGetRobotMap_HTTPError` · pkg `shingocore/rds` · run `-run '^TestGetRobotMap_HTTPError$'` · `shingo-core/rds/robots_test.go:145` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetRobotMap` is deleted)
- assertion map: its refusal case (HTTPError) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestGetSimStateTemplate`
- test: `TestGetSimStateTemplate` · pkg `shingocore/rds` · run `-run '^TestGetSimStateTemplate$'` · `shingo-core/rds/simulation_test.go:11` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetSimStateTemplate` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestGetSimStateTemplate_RDSErrorCode`
- test: `TestGetSimStateTemplate_RDSErrorCode` · pkg `shingocore/rds` · run `-run '^TestGetSimStateTemplate_RDSErrorCode$'` · `shingo-core/rds/simulation_test.go:39` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.GetSimStateTemplate` is deleted)
- assertion map: its refusal case (RDSErrorCode) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestListOrders`
- test: `TestListOrders` · pkg `shingocore/rds` · run `-run '^TestListOrders$'` · `shingo-core/rds/client_test.go:130` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.ListOrders` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestMarkComplete`
- test: `TestMarkComplete` · pkg `shingocore/rds` · run `-run '^TestMarkComplete$'` · `shingo-core/rds/orders_test.go:66` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.MarkComplete` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestMarkComplete_Error`
- test: `TestMarkComplete_Error` · pkg `shingocore/rds` · run `-run '^TestMarkComplete_Error$'` · `shingo-core/rds/orders_test.go:84` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.MarkComplete` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestOccupyMutexGroup`
- test: `TestOccupyMutexGroup` · pkg `shingocore/rds` · run `-run '^TestOccupyMutexGroup$'` · `shingo-core/rds/mutex_test.go:11` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.OccupyMutexGroup` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestReleaseMutexGroup`
- test: `TestReleaseMutexGroup` · pkg `shingocore/rds` · run `-run '^TestReleaseMutexGroup$'` · `shingo-core/rds/mutex_test.go:63` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.ReleaseMutexGroup` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestReleaseMutexGroup_DecodeFailure`
- test: `TestReleaseMutexGroup_DecodeFailure` · pkg `shingocore/rds` · run `-run '^TestReleaseMutexGroup_DecodeFailure$'` · `shingo-core/rds/mutex_test.go:96` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.ReleaseMutexGroup` is deleted)
- assertion map: its refusal case (DecodeFailure) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestRestoreParamDefaults`
- test: `TestRestoreParamDefaults` · pkg `shingocore/rds` · run `-run '^TestRestoreParamDefaults$'` · `shingo-core/rds/robots_test.go:290` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.RestoreParamDefaults` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestRestoreParamDefaults_Error`
- test: `TestRestoreParamDefaults_Error` · pkg `shingocore/rds` · run `-run '^TestRestoreParamDefaults_Error$'` · `shingo-core/rds/robots_test.go:322` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.RestoreParamDefaults` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestSetLabel`
- test: `TestSetLabel` · pkg `shingocore/rds` · run `-run '^TestSetLabel$'` · `shingo-core/rds/orders_test.go:189` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetLabel` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestSetLabel_Error`
- test: `TestSetLabel_Error` · pkg `shingocore/rds` · run `-run '^TestSetLabel_Error$'` · `shingo-core/rds/orders_test.go:210` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetLabel` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestSetParamsPerm`
- test: `TestSetParamsPerm` · pkg `shingocore/rds` · run `-run '^TestSetParamsPerm$'` · `shingo-core/rds/robots_test.go:258` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetParamsPerm` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestSetParamsPerm_Error`
- test: `TestSetParamsPerm_Error` · pkg `shingocore/rds` · run `-run '^TestSetParamsPerm_Error$'` · `shingo-core/rds/robots_test.go:277` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetParamsPerm` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestSetParamsTemp`
- test: `TestSetParamsTemp` · pkg `shingocore/rds` · run `-run '^TestSetParamsTemp$'` · `shingo-core/rds/robots_test.go:217` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetParamsTemp` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestSetParamsTemp_Error`
- test: `TestSetParamsTemp_Error` · pkg `shingocore/rds` · run `-run '^TestSetParamsTemp_Error$'` · `shingo-core/rds/robots_test.go:245` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SetParamsTemp` is deleted)
- assertion map: its refusal case (Error) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestSyncScene`
- test: `TestSyncScene` · pkg `shingocore/rds` · run `-run '^TestSyncScene$'` · `shingo-core/rds/scenes_test.go:103` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SyncScene` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestSyncScene_RDSErrorCode`
- test: `TestSyncScene_RDSErrorCode` · pkg `shingocore/rds` · run `-run '^TestSyncScene_RDSErrorCode$'` · `shingo-core/rds/scenes_test.go:124` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.SyncScene` is deleted)
- assertion map: its refusal case (RDSErrorCode) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestUpdateSimState`
- test: `TestUpdateSimState` · pkg `shingocore/rds` · run `-run '^TestUpdateSimState$'` · `shingo-core/rds/simulation_test.go:69` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.UpdateSimState` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestUpdateSimState_RDSErrorCode`
- test: `TestUpdateSimState_RDSErrorCode` · pkg `shingocore/rds` · run `-run '^TestUpdateSimState_RDSErrorCode$'` · `shingo-core/rds/simulation_test.go:99` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.UpdateSimState` is deleted)
- assertion map: its refusal case (RDSErrorCode) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`

### DEAD — `TestUploadScene`
- test: `TestUploadScene` · pkg `shingocore/rds` · run `-run '^TestUploadScene$'` · `shingo-core/rds/scenes_test.go:50` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.UploadScene` is deleted)
- assertion map: the request it sends and the reply it reads → nothing (no Shingo code sends this endpoint)

### DEAD — `TestUploadScene_RDSErrorCode`
- test: `TestUploadScene_RDSErrorCode` · pkg `shingocore/rds` · run `-run '^TestUploadScene_RDSErrorCode$'` · `shingo-core/rds/scenes_test.go:74` @ `9ab6851d` · tags `none`
- code: DEAD (as above: `rds.Client.UploadScene` is deleted)
- assertion map: its refusal case (RDSErrorCode) → nothing for this endpoint; a status refusal and a non-zero `code` stay pinned on live wrappers by `TestHTTPError`, `TestCheckResponse` and `TestAPIError`
### DEAD — `TestParseSQLiteDDL_ReadsEachShape`
- test: `TestParseSQLiteDDL_ReadsEachShape` · pkg `shingo/shared/scripts/docgen` · run `-run '^TestParseSQLiteDDL_ReadsEachShape$'` · `shared/scripts/docgen/datamodel_test.go:139` @ `9ab6851d` · tags `none`
- code: DEAD (the owner's cut of `docs/data-model.md`'s Schema Reference: the Edge's SQLite DDL parser fed only its Edge block, and goes with it in the same commit)
- assertion map: none survives: the parser is gone; the schema's one home is each module's `baseline.sql`
- mutation: none run for this row: the code it pinned is deleted in the same commit
- coverage Δ: not measured (the code it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestSchemaSnapshotIsCurrent`
- test: `TestSchemaSnapshotIsCurrent` · pkg `shingocore/internal/schemadump` · run `-run '^TestSchemaSnapshotIsCurrent$'` · `shingo-core/internal/schemadump/snapshot_test.go:80` @ `9ab6851d` · tags `docker`
- code: DEAD (the schema snapshot twin `store/schema/schema.snapshot.sql` is cut, with `cmd/schemasnapshot` and `make schema-snapshot`; `baseline.sql` is the schema's one home)
- assertion map: the file it held current is gone. That a migration and the baseline agree is `TestBaselineIsCurrent` (same package), and in the plain tier `TestBaseline_CreatesEveryShippedTable`'s record of every version this build carries; the boot's drift report reads `schema.Baseline`, whose objects equal the snapshot's (1,200 of 1,200 at the parent)
- mutation: a v194 above the baseline, the baseline not regenerated: `TestBaselineIsCurrent` and `TestBaseline_CreatesEveryShippedTable` both fail (`red-cut2-*.log` in the lane folder)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `protocol/migrate/migrate_test.go`, `shingo-core/messaging/plant_claims_test.go`, `shingo-core/docs/architecture.md`
- verified at: the commit that adds this row

### DEAD — `TestSchemaSnapshotIsCurrent`
- test: `TestSchemaSnapshotIsCurrent` · pkg `shingoedge/internal/schemadump` · run `-run '^TestSchemaSnapshotIsCurrent$'` · `shingo-edge/internal/schemadump/snapshot_test.go:38` @ `9ab6851d` · tags `none`
- code: DEAD (the Edge's snapshot twin `store/schema/schema.snapshot.sql` is cut, with `cmd/schemasnapshot` and `make schema-snapshot`; no running Edge read it, its start asserts the shape of `schema.Baseline`)
- assertion map: the file it held current is gone; that a migration and the baseline agree is `TestBaselineIsCurrent` (same package, untagged)
- mutation: a v65 above the baseline, the baseline not regenerated: `TestBaselineIsCurrent` fails (`red-cut2-edge-TestBaselineIsCurrent.log` in the lane folder)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the name only here and in Core's row)
- verified at: the commit that adds this row

### DEAD — `TestBaseline_CreatesEveryShippedIndex`
- test: `TestBaseline_CreatesEveryShippedIndex` · pkg `shingocore/store` · run `-run '^TestBaseline_CreatesEveryShippedIndex$'` · `shingo-core/store/schema_index_drift_test.go:56` @ `9ab6851d` · tags `none`
- code: DEAD (it compared the baseline's indexes with the snapshot's; the snapshot is cut, so there is no pair to go stale against each other)
- assertion map: none survives as a pair check; the baseline's indexes against the migrations are `TestBaselineIsCurrent`'s byte compare, and against a live database the boot's drift report (`TestSchemaDrift_NamesAHandDroppedIndexAnAddedColumnAndAMissingTable`)
- mutation: none run for this row: the file it compared is deleted in the same commit
- coverage Δ: not measured (a source-reading test; it covered no statement)
- citations rewritten: `docs/ui-style-guide/24-drift-detection.md` (generated block, `make docs-gen`)
- verified at: the commit that adds this row

### DEAD — `TestSchemaDriftParsers_MatchTheShapesInUse`
- test: `TestSchemaDriftParsers_MatchTheShapesInUse` · pkg `shingocore/store` · run `-run '^TestSchemaDriftParsers_MatchTheShapesInUse$'` · `shingo-core/store/schema_index_drift_test.go:88` @ `9ab6851d` · tags `none`
- code: DEAD (it pinned the index regex of `TestBaseline_CreatesEveryShippedIndex`, deleted with it in the same commit)
- assertion map: none survives: the regex is gone
- mutation: none run for this row: the code it pinned is deleted in the same commit
- coverage Δ: not measured (a source-reading test; it covered no statement)
- citations rewritten: `docs/ui-style-guide/24-drift-detection.md` (generated block, `make docs-gen`)
- verified at: the commit that adds this row

### STALE — `TestEdgeDDLMatchesTheSchemaSnapshot`
- test: `TestEdgeDDLMatchesTheSchemaSnapshot` · pkg `shingocore/cmd/seeddev` · run `-run '^TestEdgeDDLMatchesTheSchemaSnapshot$'` · `shingo-core/cmd/seeddev/seed_edge_ddl_guard_test.go:38` @ `9ab6851d` · tags `none`
- code: STALE (renamed `TestEdgeDDLMatchesTheEdgeBaseline`, same file: it reads the Edge's `baseline.sql`, which holds the same CREATE TABLE statements as the cut snapshot)
- assertion map: every assertion kept: each guarded table of `edgeDDL` declares every column the Edge's schema has
- mutation: `edgeDDL`'s `style_node_claims` without `hold_limit`: the renamed test fails naming it (`red-cut2-seeddev-edge-ddl.log` in the lane folder)
- coverage Δ: not measured (a source-reading test)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestEmitSchema_RealSnapshots`
- test: `TestEmitSchema_RealSnapshots` · pkg `shingo/shared/scripts/docgen` · run `-run '^TestEmitSchema_RealSnapshots$'` · `shared/scripts/docgen/datamodel_test.go:193` @ `9ab6851d` · tags `none`
- code: STALE (renamed `TestEmitSchema_TheRealBaseline`, same file: the generator reads Core's `baseline.sql`; the Edge half went with the Schema Reference in the commit before)
- assertion map: kept for Core: every table parses with columns, one named table renders alone, an unknown table is refused; the index-links assertion went with the index (the commit before); added: a call naming no table is refused
- mutation: none run for this row; wire-protocol.md's `edge_registry` block renders byte-identical from the baseline (`TestGeneratedBlocksAreCurrent` green with only its marker changed)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
### DEAD — `TestOrderCartsPin_TheBinsFeedShipsTheCartThatDropsAtTheWatchedNode`
- test: `TestOrderCartsPin_TheBinsFeedShipsTheCartThatDropsAtTheWatchedNode` · pkg `shingocore/engine` · run `-run '^TestOrderCartsPin_TheBinsFeedShipsTheCartThatDropsAtTheWatchedNode$'` · `shingo-core/engine/order_carts_pins_docker_test.go:428` @ `9ab6851d` · tags `docker`
- code: DEAD (the bin type an inbound order sets down, `NodeBinsInbound.BinType`, left the wire with its join: no Edge release reads more of an inbound order than its UUID)
- assertion map: the inbound read lists the swap once for its delivery node: kept by `TestListInFlightByDeliveryNodes_IsTheGatesSet` (every listed row against the dropoff gate's count, with its Edge UUID). The bin type it shipped: none survives, the fact is gone
- mutation: none run for this row: the column it pinned is not read at the tip, so no mutant of it can exist
- coverage Δ: not measured (the join it covered is gone)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### FOLD — `TestAppEnterSubmitsJS`
- test: `TestAppEnterSubmitsJS` · pkg `shingocore/www` · run `-run '^TestAppEnterSubmitsJS$'` · `shingo-core/www/app_entersubmits_wrapper_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `app.entersubmits.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/app.entersubmits.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestBinsKeyStripJS`
- test: `TestBinsKeyStripJS` · pkg `shingocore/www` · run `-run '^TestBinsKeyStripJS$'` · `shingo-core/www/bins_keystrip_view_test.go:17` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `bins.keystrip.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/bins.keystrip.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestBinsRDSKeysViewsJS`
- test: `TestBinsRDSKeysViewsJS` · pkg `shingocore/www` · run `-run '^TestBinsRDSKeysViewsJS$'` · `shingo-core/www/bins_rdskeys_view_test.go:17` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `bins.rdskeys.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/bins.rdskeys.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestBinsRowViewJS`
- test: `TestBinsRowViewJS` · pkg `shingocore/www` · run `-run '^TestBinsRowViewJS$'` · `shingo-core/www/bins_row_view_test.go:25` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `bins.row.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/bins.row.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDashboardLandingMaxWaitJS`
- test: `TestDashboardLandingMaxWaitJS` · pkg `shingocore/www` · run `-run '^TestDashboardLandingMaxWaitJS$'` · `shingo-core/www/dashboard_landing_maxwait_wrapper_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `dashboard-landing.maxwait.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/dashboard-landing.maxwait.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDashboardMapCurveJS`
- test: `TestDashboardMapCurveJS` · pkg `shingocore/www` · run `-run '^TestDashboardMapCurveJS$'` · `shingo-core/www/dashboard_map_curve_test.go:27` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `dashboard-map.curve.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/dashboard-map.curve.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDashboardMapRenderJS`
- test: `TestDashboardMapRenderJS` · pkg `shingocore/www` · run `-run '^TestDashboardMapRenderJS$'` · `shingo-core/www/dashboard_map_render_test.go:25` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `dashboard-map.render.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/dashboard-map.render.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDashboardMapStallJS`
- test: `TestDashboardMapStallJS` · pkg `shingocore/www` · run `-run '^TestDashboardMapStallJS$'` · `shingo-core/www/dashboard_map_stall_test.go:25` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `dashboard-map.stall.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/dashboard-map.stall.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDrillsOnTheLayerJS`
- test: `TestDrillsOnTheLayerJS` · pkg `shingocore/www` · run `-run '^TestDrillsOnTheLayerJS$'` · `shingo-core/www/drills_layer_test.go:18` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `drills.layer.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/drills.layer.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestFleetNoticesJS`
- test: `TestFleetNoticesJS` · pkg `shingocore/www` · run `-run '^TestFleetNoticesJS$'` · `shingo-core/www/fleet_notices_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `fleet-notices.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/fleet-notices.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestLiveScheduleJS`
- test: `TestLiveScheduleJS` · pkg `shingocore/www` · run `-run '^TestLiveScheduleJS$'` · `shingo-core/www/live_schedule_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `live-schedule.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/live-schedule.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestLoadersFlowGatingJS`
- test: `TestLoadersFlowGatingJS` · pkg `shingocore/www` · run `-run '^TestLoadersFlowGatingJS$'` · `shingo-core/www/loaders_flow_gating_test.go:27` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `loaders.flow.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/loaders.flow.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestLocalizationBoardJS`
- test: `TestLocalizationBoardJS` · pkg `shingocore/www` · run `-run '^TestLocalizationBoardJS$'` · `shingo-core/www/localization_board_js_wrapper_test.go:19` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `localization-board.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/localization-board.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestMissionDetailStagesJS`
- test: `TestMissionDetailStagesJS` · pkg `shingocore/www` · run `-run '^TestMissionDetailStagesJS$'` · `shingo-core/www/mission_detail_stages_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `mission-detail.stages.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/mission-detail.stages.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestNodesDetailPopupSaveJS`
- test: `TestNodesDetailPopupSaveJS` · pkg `shingocore/www` · run `-run '^TestNodesDetailPopupSaveJS$'` · `shingo-core/www/nodes_detail_popup_save_wrapper_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `nodes-detail.popup-save.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/nodes-detail.popup-save.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestNodesEscapeLayerJS`
- test: `TestNodesEscapeLayerJS` · pkg `shingocore/www` · run `-run '^TestNodesEscapeLayerJS$'` · `shingo-core/www/nodes_escape_layer_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `nodes.escape-layer.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/nodes.escape-layer.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestPinOverview_OrderUpdateMaxWaitJS`
- test: `TestPinOverview_OrderUpdateMaxWaitJS` · pkg `shingocore/www` · run `-run '^TestPinOverview_OrderUpdateMaxWaitJS$'` · `shingo-core/www/overview_maxwait_wrapper_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `overview.maxwait.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/overview.maxwait.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestPayloadsEditSaveJS`
- test: `TestPayloadsEditSaveJS` · pkg `shingocore/www` · run `-run '^TestPayloadsEditSaveJS$'` · `shingo-core/www/payloads_edit_save_wrapper_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `payloads.edit-save.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/payloads.edit-save.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestSourcingReloadTriggersJS`
- test: `TestSourcingReloadTriggersJS` · pkg `shingocore/www` · run `-run '^TestSourcingReloadTriggersJS$'` · `shingo-core/www/sourcing_reload_triggers_test.go:23` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `sourcing.reload.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/sourcing.reload.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestPresetApplyLoop`
- test: `TestPresetApplyLoop` · pkg `shingoedge/www` · run `-run '^TestPresetApplyLoop$'` · `shingo-edge/www/apply_loop_test.go:21` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `apply-loop.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/apply-loop.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDesktopPagesSayAnAskIsPending`
- test: `TestDesktopPagesSayAnAskIsPending` · pkg `shingoedge/www` · run `-run '^TestDesktopPagesSayAnAskIsPending$'` · `shingo-edge/www/ask_pending_pages_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `ask-pending.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/ask-pending.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestComposerBootJS`
- test: `TestComposerBootJS` · pkg `shingoedge/www` · run `-run '^TestComposerBootJS$'` · `shingo-edge/www/composer_boot_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `composer-boot.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/composer-boot.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestConfigBackupsJS`
- test: `TestConfigBackupsJS` · pkg `shingoedge/www` · run `-run '^TestConfigBackupsJS$'` · `shingo-edge/www/config_backups_jsgate_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `config-backups.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/config-backups.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestConfigPageDoorsJS`
- test: `TestConfigPageDoorsJS` · pkg `shingoedge/www` · run `-run '^TestConfigPageDoorsJS$'` · `shingo-edge/www/config_page_doors_jsgate_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `config.doors.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/config.doors.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestContainmentJS_FeedsPin`
- test: `TestContainmentJS_FeedsPin` · pkg `shingoedge/www` · run `-run '^TestContainmentJS_FeedsPin$'` · `shingo-edge/www/containment_js_feedspin_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `containment.feedspin.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/containment.feedspin.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestDesktopBodiesCharacterization`
- test: `TestDesktopBodiesCharacterization` · pkg `shingoedge/www` · run `-run '^TestDesktopBodiesCharacterization$'` · `shingo-edge/www/desktop_bodies_characterization_test.go:19` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `desktop-bodies.characterization.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/desktop-bodies.characterization.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestChangeoverAdvisoryRenders`
- test: `TestChangeoverAdvisoryRenders` · pkg `shingoedge/www` · run `-run '^TestChangeoverAdvisoryRenders$'` · `shingo-edge/www/handlers_changeover_advisory_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `changeover.advisory.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/changeover.advisory.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestChangeoverRefreshJS`
- test: `TestChangeoverRefreshJS` · pkg `shingoedge/www` · run `-run '^TestChangeoverRefreshJS$'` · `shingo-edge/www/handlers_changeover_refresh_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `changeover.refresh.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/changeover.refresh.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestKanbanPinPushAsJS`
- test: `TestKanbanPinPushAsJS` · pkg `shingoedge/www` · run `-run '^TestKanbanPinPushAsJS$'` · `shingo-edge/www/kanban_pins_push_as_test.go:12` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `kanban_pins_push_as.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/kanban_pins_push_as.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestLegPickersOfferNoLane`
- test: `TestLegPickersOfferNoLane` · pkg `shingoedge/www` · run `-run '^TestLegPickersOfferNoLane$'` · `shingo-edge/www/leg_pickers_characterization_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `leg-pickers.characterization.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/leg-pickers.characterization.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorBoardModelJS`
- test: `TestOperatorBoardModelJS` · pkg `shingoedge/www` · run `-run '^TestOperatorBoardModelJS$'` · `shingo-edge/www/operator_board_model_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-board-model.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-board-model.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorBoardSettingsJS`
- test: `TestOperatorBoardSettingsJS` · pkg `shingoedge/www` · run `-run '^TestOperatorBoardSettingsJS$'` · `shingo-edge/www/operator_board_settings_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-board-settings.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-board-settings.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorBootWatchdogJS`
- test: `TestOperatorBootWatchdogJS` · pkg `shingoedge/www` · run `-run '^TestOperatorBootWatchdogJS$'` · `shingo-edge/www/operator_boot_watchdog_test.go:33` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-boot-watchdog.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-boot-watchdog.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorChangeoverLoadCard`
- test: `TestOperatorChangeoverLoadCard` · pkg `shingoedge/www` · run `-run '^TestOperatorChangeoverLoadCard$'` · `shingo-edge/www/operator_changeover_load_card_test.go:17` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-changeover-load-card.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-changeover-load-card.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorFlowGeometryPins`
- test: `TestOperatorFlowGeometryPins` · pkg `shingoedge/www` · run `-run '^TestOperatorFlowGeometryPins$'` · `shingo-edge/www/operator_flow_geometry_test.go:21` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-flow.geometry.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-flow.geometry.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorFlowSurfacePins`
- test: `TestOperatorFlowSurfacePins` · pkg `shingoedge/www` · run `-run '^TestOperatorFlowSurfacePins$'` · `shingo-edge/www/operator_flow_surface_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-flow.surface.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-flow.surface.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorLoaderStationJS`
- test: `TestOperatorLoaderStationJS` · pkg `shingoedge/www` · run `-run '^TestOperatorLoaderStationJS$'` · `shingo-edge/www/operator_loader_station_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-loader-station.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-loader-station.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalClearRunningJS`
- test: `TestOperatorModalClearRunningJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalClearRunningJS$'` · `shingo-edge/www/operator_modal_clear_running_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-clear-running.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-clear-running.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalDepartedJS`
- test: `TestOperatorModalDepartedJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalDepartedJS$'` · `shingo-edge/www/operator_modal_departed_test.go:25` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-departed.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-departed.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalHomeTransitJS`
- test: `TestOperatorModalHomeTransitJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalHomeTransitJS$'` · `shingo-edge/www/operator_modal_home_transit_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-home-transit.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-home-transit.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalLaneHeldJS`
- test: `TestOperatorModalLaneHeldJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalLaneHeldJS$'` · `shingo-edge/www/operator_modal_lane_held_test.go:23` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-lane-held.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-lane-held.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalLoaderClearJS`
- test: `TestOperatorModalLoaderClearJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalLoaderClearJS$'` · `shingo-edge/www/operator_modal_loader_clear_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-loader-clear.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-loader-clear.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalPairWaitJS`
- test: `TestOperatorModalPairWaitJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalPairWaitJS$'` · `shingo-edge/www/operator_modal_pair_wait_test.go:29` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-pair-wait.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-pair-wait.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalSendBackJS`
- test: `TestOperatorModalSendBackJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalSendBackJS$'` · `shingo-edge/www/operator_modal_send_back_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-send-back.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-send-back.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalSwapPairJS`
- test: `TestOperatorModalSwapPairJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalSwapPairJS$'` · `shingo-edge/www/operator_modal_swap_pair_test.go:23` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-swap-pair.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-swap-pair.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorModalWaitingJS`
- test: `TestOperatorModalWaitingJS` · pkg `shingoedge/www` · run `-run '^TestOperatorModalWaitingJS$'` · `shingo-edge/www/operator_modal_waiting_test.go:20` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-modal-waiting.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-modal-waiting.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorPulledDirectlyJS`
- test: `TestOperatorPulledDirectlyJS` · pkg `shingoedge/www` · run `-run '^TestOperatorPulledDirectlyJS$'` · `shingo-edge/www/operator_pulled_directly_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-pulled-directly.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-pulled-directly.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorQueueCause`
- test: `TestOperatorQueueCause` · pkg `shingoedge/www` · run `-run '^TestOperatorQueueCause$'` · `shingo-edge/www/operator_queue_cause_test.go:16` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-queue-cause.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-queue-cause.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorRefreshJS`
- test: `TestOperatorRefreshJS` · pkg `shingoedge/www` · run `-run '^TestOperatorRefreshJS$'` · `shingo-edge/www/operator_refresh_test.go:13` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-refresh.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-refresh.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorReleaseChangeover`
- test: `TestOperatorReleaseChangeover` · pkg `shingoedge/www` · run `-run '^TestOperatorReleaseChangeover$'` · `shingo-edge/www/operator_release_changeover_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-release-changeover.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-release-changeover.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorReleasePurposeJS`
- test: `TestOperatorReleasePurposeJS` · pkg `shingoedge/www` · run `-run '^TestOperatorReleasePurposeJS$'` · `shingo-edge/www/operator_release_purpose_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-release-purpose.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-release-purpose.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorReleaseSingleOutcome`
- test: `TestOperatorReleaseSingleOutcome` · pkg `shingoedge/www` · run `-run '^TestOperatorReleaseSingleOutcome$'` · `shingo-edge/www/operator_release_single_outcome_test.go:21` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-release-single-outcome.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-release-single-outcome.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorRenderClearPanelsJS`
- test: `TestOperatorRenderClearPanelsJS` · pkg `shingoedge/www` · run `-run '^TestOperatorRenderClearPanelsJS$'` · `shingo-edge/www/operator_render_clear_panels_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-render-clear-panels.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-render-clear-panels.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorRenderDrainJS`
- test: `TestOperatorRenderDrainJS` · pkg `shingoedge/www` · run `-run '^TestOperatorRenderDrainJS$'` · `shingo-edge/www/operator_render_drain_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-render-drain.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-render-drain.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorRenderStateWordsJS`
- test: `TestOperatorRenderStateWordsJS` · pkg `shingoedge/www` · run `-run '^TestOperatorRenderStateWordsJS$'` · `shingo-edge/www/operator_render_state_words_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-render-state-words.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-render-state-words.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorRobotPanelJS`
- test: `TestOperatorRobotPanelJS` · pkg `shingoedge/www` · run `-run '^TestOperatorRobotPanelJS$'` · `shingo-edge/www/operator_robot_panel_test.go:24` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-robot-panel.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-robot-panel.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorSafeTapsJS`
- test: `TestOperatorSafeTapsJS` · pkg `shingoedge/www` · run `-run '^TestOperatorSafeTapsJS$'` · `shingo-edge/www/operator_safe_taps_test.go:14` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-safe-taps.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-safe-taps.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestOperatorWindowStateJS`
- test: `TestOperatorWindowStateJS` · pkg `shingoedge/www` · run `-run '^TestOperatorWindowStateJS$'` · `shingo-edge/www/operator_window_state_test.go:15` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `operator-window-state.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/operator-window-state.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### FOLD — `TestProcessesDesktopPopoverActs`
- test: `TestProcessesDesktopPopoverActs` · pkg `shingoedge/www` · run `-run '^TestProcessesDesktopPopoverActs$'` · `shingo-edge/www/processes_desktop_popover_acts_test.go:18` @ `9ab6851d` · tags `none`
- code: FOLD into `TestJSUnits`, subtest `processes-desktop.popover-acts.test.js`: one table test runs the package's one-script Node wrappers
- assertion map: every assertion kept: the script is the assertion and runs unchanged as `-run 'TestJSUnits/processes-desktop.popover-acts.test.js'`; a failure names the script
- mutation: none run for this row; the table test was seen red on a broken script
- coverage Δ: none (no Go code under test; the same script runs)
- citations rewritten: the script's header, where it named the wrapper, names `TestJSUnits`
- verified at: the commit that adds this row

### DEAD — `TestClient_HandlerRegistration`
- test: `TestClient_HandlerRegistration` · pkg `shingocore/messaging` · run `-run '^TestClient_HandlerRegistration$'` · `shingo-core/messaging/client_test.go:215` @ `9ab6851d` · tags `none`
- code: DEAD (it wrote two handlers into `Client.handlers` itself and asserted the map held two: it called no code of the package, so no change to `Subscribe` could fail it)
- assertion map: that Subscribe records a handler while disconnected, for the restore: kept by `TestClient_Subscribe_NotConnected`, which goes through `Subscribe`
- mutation: none run for this row: the test reached no package code, so no mutant of the package could reach it
- coverage Δ: none (it covered no statement of the package)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestClient_BackoffCalculation`
- test: `TestClient_BackoffCalculation` · pkg `shingocore/messaging` · run `-run '^TestClient_BackoffCalculation$'` · `shingo-core/messaging/client_test.go:379` @ `9ab6851d` · tags `none`
- code: DEAD (its doc said it tested readLoop's backoff; it doubled a local constant ten times and checked its own cap, calling neither `readLoop` nor `protocol/backoff`)
- assertion map: the cap: kept by `TestNext_CapsAtMax` in `protocol/backoff`. The base and cap `readLoop` passes to `backoff.New`: none, never pinned
- mutation: none run for this row: the test reached no code outside itself
- coverage Δ: none (it covered no statement outside the test)
- citations rewritten: none (`git grep` finds the name only here)
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_ReleaseNodePartial_Success`
- test: `TestOperatorStations_ReleaseNodePartial_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_ReleaseNodePartial_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1165` @ `ab4ba649` · tags `none`
- code: DEAD (the route `POST /api/process-nodes/{id}/release-partial` and `apiReleaseNodePartial` are deleted: nothing sent to them; the keypad's no-callback arm, reached only through `ACTION_HANDLERS.keypad`, which no action named, was the one sender)
- assertion map: a 200 from the route against a stub engine → nothing: the route is gone. The engine's `ReleaseNodePartial` stays, read by `ReleaseNodeEmpty`, whose route keeps `TestOperatorStations_ReleaseNodeEmpty_Success`
- mutation: none to run: the handler is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_ReleaseNodePartial_InvalidJSON`
- test: `TestOperatorStations_ReleaseNodePartial_InvalidJSON` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_ReleaseNodePartial_InvalidJSON$'` · `shingo-edge/www/handlers_operator_stations_test.go:1174` @ `ab4ba649` · tags `none`
- code: DEAD (as the row above: the route and its handler are deleted)
- assertion map: a 400 on a body whose qty is not a number → nothing: the route is gone
- mutation: none to run: the handler is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestApiBinLoad_DeclaredZeroIsHonoured`
- test: `TestApiBinLoad_DeclaredZeroIsHonoured` · pkg `shingocore/www` · run `-run '^TestApiBinLoad_DeclaredZeroIsHonoured$'` · `shingo-core/www/handlers_telemetry_test.go:206` @ `ab4ba649` · tags `docker`
- code: STALE (the owner ruled that a LOAD of 0 is refused at every LOAD door: a carrier holding nothing is an empty bin, which CLEAR records; the test pinned the declared 0 being written)
- assertion map: a declared 0 at bin.load answers 200 and writes uop 0 → inverted: `TestBinLoadDoor_Arms` "a declared 0 is refused" (400, the sentence, nothing written) and "a replace declaring 0 is refused, its clear with it", each also through the ask
- mutation: none run for this row; the new arms were red before the refusal (status 200 where 400 was wanted)
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestLoadBin_DeclaredZeroIsNotAbsence`
- test: `TestLoadBin_DeclaredZeroIsNotAbsence` · pkg `shingoedge/engine` · run `-run '^TestLoadBin_DeclaredZeroIsNotAbsence$'` · `shingo-edge/engine/operator_bin_ops_epoch_test.go:264` @ `ab4ba649` · tags `none`
- code: STALE (as the row above: a LOAD of 0 is refused; the test pinned a declared 0 travelling to Core)
- assertion map: a declared 0 reaches Core as a pointer to 0 → inverted: `TestLoadBin_DeclaredZeroIsRefused` (the sentence, and Core is not asked), on a bare carrier and on a partial of its part (the replace). Absence still travels as absence: `TestLoadBin_UndeclaredCountTravelsAsAbsence`, unchanged
- mutation: none run for this row; the renamed test was red before the refusal (LoadBin answered nil and the bin-load was sent)
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestFlipCarry_PastOnePackTheExcessIsDropped`
- test: `TestFlipCarry_PastOnePackTheExcessIsDropped` · pkg `shingoedge/engine` · run `-run '^TestFlipCarry_PastOnePackTheExcessIsDropped$'` · `shingo-edge/engine/sequential_release_flip_test.go:309` @ the v0.21.1 release · tags `none`
- code: STALE
- assertion map: renamed `TestFlipCarry_PastOnePackThePileIsThrownAwayAndThePartnerStops` (`shingo-edge/engine/sequential_release_flip_test.go`) and flipped by the owner's rule that past the hold limit the whole pile is thrown away and the seat stops, which the sequential flip had not reached: the same fixture (pack 132, A at the pack with 5 held, B bound at the pack with 130 held); B held one pack and one `flip_carry_overflow` row of 3 was written (flipped: B holds 0 and is stopped, one `hold_cap` row of 135 by `edge:flip` naming the releasing order); A's bucket to 0 and no delta (kept); added: A's unheld episode ends, and B's next cart counts from 0 with no second row. Commit: "fix(edge): throw the whole pile away when a flip carry passes one pack".
- mutation: the past arm's row stamped as the tick's with no order, and A's unheld episode left open, each fail it; the renamed test was seen red at the v0.21.1 release (the B3 build evidence in the work folder: "hold 132 of \"WIDGET-C\"; want count 132, hold 0", "B is not stopped after its pile was thrown away")
- coverage Δ: not measured for this row (the same carry runs under the new name)
- citations rewritten: none (`git grep` finds the old name only here)
- verified at: the commit that adds this row

### STALE — `TestDigParent_TakesTheLaneInItsHandAndRestsHoldingNothing`
- test: `TestDigParent_TakesTheLaneInItsHandAndRestsHoldingNothing` · pkg `shingocore/dispatch` · run `-run '^TestDigParent_TakesTheLaneInItsHandAndRestsHoldingNothing$'` · `shingo-core/dispatch/dig_lock_at_rest_docker_test.go:21` @ `ab4ba649` · tags `docker`
- code: STALE
- assertion map: renamed `TestDigParent_TakesTheLaneInItsHandAndKeepsItUntilItsPickup` (same file) and flipped by the owner's rule that a dig's lane stays with its order until the pickup: the same fixture (a complex demand buried behind one blocker, its own dig driven to completion); at plan time one dig-mode `lanelock` row for the demand (kept); after the dig the demand rests `pending` (kept), holding no dig lock and no mouth row on its lane (flipped: the lane holds exactly the demand's own dig row, and `orders.ListDigLocksAtRest` reads the demand on its one lane); its one pending row on the target (kept); `AssertNoHoldsAtRest` (kept: a dig row is not a hard hold at rest). Commit: "fix(dispatch): keep a dig's lane for its order until its bin leaves".
- mutation: the old test at the tip → `dig_lock_at_rest_docker_test.go:77: the demand waits holding its dug lane: [order 1 is pending holding a dig lock on 1 lane(s) the resumed demand holds a dig mouth row on its dug lane, tagged lanelock]`; the renamed test at `af884ac83` (the tip's parent) → `dig_lock_at_rest_docker_test.go:67: lane GRP-TEST-L1 holds [] after the dig, want the demand 1's own dig row still: a dig's lane stays with its order until the pickup`
- coverage Δ: not measured for this row (the same dig runs under the new name)
- citations rewritten: `shingo-core/store/orders/holds_at_rest.go` (`DigLocksAtRestSQL`'s PIN)
- verified at: the commit that adds this row

### DEAD — `TestHandMeetsHandOff_NeitherSideAborts`
- test: `TestHandMeetsHandOff_NeitherSideAborts` · pkg `shingocore/dispatch` · run `-run '^TestHandMeetsHandOff_NeitherSideAborts$'` · `shingo-core/dispatch/hand_handoff_meeting_docker_test.go:28` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: a hand and a hand-off to the same picker commit without 40P01, one outbound row → nothing: `reservations.HandOffLaneToPicker` is deleted with the conversion; the hand's lock order (every lane first, then the order row) stays on `acquireHands`' comment beside `store.OpenCompoundTx`, the other writer that keeps it
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: `shingo-core/dispatch/hand.go` (`acquireHands`' PIN)
- verified at: the commit that adds this row

### DEAD — `TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound`
- test: `TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound` · pkg `shingocore/dispatch` · run `-run '^TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound$'` · `shingo-core/dispatch/dig_self_handoff_docker_test.go:30` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: gate-staged sub-test (the dig row becomes the picker's outbound row) → nothing: the dig row's conversion to its holder's outbound row (handOffDugLane) is deleted: no status holds a holder it could convert (`TestCensus_NoOrderTheFleetHasIsStillAPlan`); its fixture, `acknowledged` with a vendor order id, is not a state production reaches. Pending sub-test (the dig row stays, the soft hold covers the bin) → `TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin`. Plain sub-test (no conversion for a plain demand) → nothing
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger (`handOffDugLane`'s PIN went with it)
- verified at: the commit that adds this row

### DEAD — `TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated`
- test: `TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated` · pkg `shingocore/dispatch` · run `-run '^TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated$'` · `shingo-core/dispatch/dig_self_handoff_docker_test.go:245` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: a second pass keeps the outbound row the first converted → nothing: the dig row's conversion to its holder's outbound row (handOffDugLane) is deleted: no status holds a holder it could convert (`TestCensus_NoOrderTheFleetHasIsStillAPlan`)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestStrandedHandoff_ACollectedOwnerReleases`
- test: `TestStrandedHandoff_ACollectedOwnerReleases` · pkg `shingocore/dispatch` · run `-run '^TestStrandedHandoff_ACollectedOwnerReleases$'` · `shingo-core/dispatch/dig_stranded_handoff_docker_test.go:106` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the stranded walk releases a converted row whose owner has collected → the dig row itself is released for a holder that collected: `TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting`
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger (`maybeReleaseStrandedHandoff`'s PIN went with it)
- verified at: the commit that adds this row

### DEAD — `TestStrandedHandoff_AFaultedOwnerReleases`
- test: `TestStrandedHandoff_AFaultedOwnerReleases` · pkg `shingocore/dispatch` · run `-run '^TestStrandedHandoff_AFaultedOwnerReleases$'` · `shingo-core/dispatch/dig_stranded_handoff_docker_test.go:158` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the stranded walk releases a converted row whose owner is faulted → the faulted case of `TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting` (the dig row)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestStrandedHandoff_AReshufflingOwnerKeepsIt`
- test: `TestStrandedHandoff_AReshufflingOwnerKeepsIt` · pkg `shingocore/dispatch` · run `-run '^TestStrandedHandoff_AReshufflingOwnerKeepsIt$'` · `shingo-core/dispatch/dig_stranded_handoff_docker_test.go:81` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the stranded walk keeps a converted row whose owner is reshuffling → nothing: no row is converted any more, so the walk (`maybeReleaseStrandedHandoff`) and its floor sweep are deleted (TestCensus_NoOrderTheFleetHasIsStillAPlan)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt`
- test: `TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt` · pkg `shingocore/dispatch` · run `-run '^TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt$'` · `shingo-core/dispatch/dig_stranded_handoff_docker_test.go:128` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the stranded walk keeps a converted row whose owner still drops in the lane → the dig row's walk asks the same question (`holderStillOwesTheLane`): `TestSelfHandoff_ARelayHolderKeepsItsDugLaneUntilItsDrop`
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestStrandedHandoff_TheFloorReleasesAQuiescedLane`
- test: `TestStrandedHandoff_TheFloorReleasesAQuiescedLane` · pkg `shingocore/dispatch` · run `-run '^TestStrandedHandoff_TheFloorReleasesAQuiescedLane$'` · `shingo-core/dispatch/dig_stranded_handoff_docker_test.go:181` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the floor releases a stranded converted row with no event → the floor's sweep over dig rows: `TestDugLane_AnOrderThatResolvedElsewhereLetsGoOnTheFloor`
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger (`reservations.LanesHeldByHandoff`'s PIN went with it)
- verified at: the commit that adds this row

### DEAD — `TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately`
- test: `TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately` · pkg `shingocore/dispatch` · run `-run '^TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately$'` · `shingo-core/dispatch/committed_to_fleet_reshuffling_test.go:42` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: every status classified committed or not by `swapLegCommittedToFleet` → nothing: the function is deleted with its three callers (the conversion's gate 3 and the stranded walk); the committed set it named is the census's (`TestCensus_NoOrderTheFleetHasIsStillAPlan`)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger (`swapLegCommittedToFleet`'s PIN went with it)
- verified at: the commit that adds this row

### DEAD — `TestSwapLegCommittedToFleet_ReshufflingIsNotCommitted`
- test: `TestSwapLegCommittedToFleet_ReshufflingIsNotCommitted` · pkg `shingocore/dispatch` · run `-run '^TestSwapLegCommittedToFleet_ReshufflingIsNotCommitted$'` · `shingo-core/dispatch/committed_to_fleet_reshuffling_test.go:19` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: `reshuffling` reads not committed → nothing, as the row above
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestTableTurn_HardReleaseOffAngle`
- test: `TestTableTurn_HardReleaseOffAngle` · pkg `shingocore/dispatch` · run `-run '^TestTableTurn_HardReleaseOffAngle$'` · `shingo-core/dispatch/table_turn_hold_docker_test.go:391` @ `ab4ba649` · tags `docker`
- code: STALE
- assertion map: renamed `TestTableTurn_TheEngineersReleaseOffAngleStaysHeldAndSaysWhy` (same file) and flipped by the owner's rule that the engineer's release respects every hold: the same fixture (a lift held for a table reading 2.9°, wanted 90°); the old test's append off angle and its "TABLE TURN BYPASSED" audit row are gone with the bypass; the new one asserts the release is held, naming the turn's cause and the node, nothing appended, the audit row naming who asked, and, once the table reads the angle, the lift appended once
- mutation: the old test at the tip → `hard release: order 1 was not released: it is still held (table-turning): Turning the table at TT8-LINE to 90°`; the renamed test at `ec69cd2fd` (the tip's parent) → `table_turn_hold_docker_test.go:460: the engineer's release off angle: err <nil>, 1 appends; want it held, naming the turn's cause and TT8-LINE, nothing appended`
- coverage Δ: not measured for this row (the same turn hold runs under the new name; the bypass branch it reached is deleted)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### STALE — `TestVacate_HardReleaseOverridesAHold`
- test: `TestVacate_HardReleaseOverridesAHold` · pkg `shingocore/dispatch` · run `-run '^TestVacate_HardReleaseOverridesAHold$'` · `shingo-core/dispatch/vacate_hold_docker_test.go:309` @ `ab4ba649` · tags `docker`
- code: STALE
- assertion map: renamed `TestVacate_TheEngineersReleaseLeavesAHoldHeldAndSaysWhy` (same file) and flipped by the owner's rule that the engineer's release respects every hold: the same fixture (a return held for a bin that has not left); the old test's one append past the hold is now none, with the release held, naming the hold's cause and the bin; after the bin lifts, the same release appends once and a second press is told the order is past its wait
- mutation: the old test at the tip → `hard release of a held leg: order 2 was not released: it is still held (vacate-waiting-lift): Waiting for VHH-PARTIAL to leave VHH-B1`; the renamed test at `ec69cd2fd` (the tip's parent) → `vacate_hold_docker_test.go:368: the engineer's release before the lift: err <nil>, 1 appends; want it held, naming vacate-waiting-lift and VHH-PARTIAL, nothing appended`
- coverage Δ: not measured for this row (the same hold runs under the new name)
- citations rewritten: `shingo-core/dispatch/complex_release.go` (`HardReleaseStagedOrder`'s PIN)
- verified at: the commit that adds this row

### STALE — `TestToolingPositionAction_Shape`
- test: `TestToolingPositionAction_Shape` · pkg `shingoedge/engine` · run `-run '^TestToolingPositionAction_Shape$'` · `shingo-edge/engine/changeover_position_builder_test.go:68` @ `ab4ba649` · tags `none`
- code: STALE
- assertion map: renamed `TestToolChangeTrip_Shape` (`shingo-edge/engine/changeover_position_builder_test.go`): the function it named, `toolingPositionAction`, is deleted with the decorator; the planner builds a marked position's trip itself (`planClearingAction`). Every assertion kept, through the planner (`clearingAction`): the five steps held at staging, no evac order, the leaving payload on the order, the `evacuate_staged_position` tag.
- mutation: none run for this row (the same assertions, on the trip the planner builds)
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestToolingPositionAction_ProduceFetchesAnEmpty`
- test: `TestToolingPositionAction_ProduceFetchesAnEmpty` · pkg `shingoedge/engine` · run `-run '^TestToolingPositionAction_ProduceFetchesAnEmpty$'` · `shingo-edge/engine/changeover_position_builder_test.go:93` @ `ab4ba649` · tags `none`
- code: STALE
- assertion map: renamed `TestToolChangeTrip_ProduceFetchesAnEmpty` (`shingo-edge/engine/changeover_position_builder_test.go`), as the row above: a produce position's refill is Empty, a consume position's is not, through the planner's trip.
- mutation: none run for this row
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_SkipsWhenAllConditionsMet`
- test: `TestApplyReuseCompatibleBinsShortcut_SkipsWhenAllConditionsMet` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_SkipsWhenAllConditionsMet$'` · `shingo-edge/engine/changeover_diff_test.go:350` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a drained same-part press-index produce Swap reads Unchanged → nothing: the planner cannot build the state it was fed (a Swap diff for a position keeping its part and role; `domain.ChangeoverSituation` answers Unchanged or Evacuate there, `TestChangeoverSituation_EveryArm`), and the shortcut is deleted
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_BinNotDrainedStillSwaps`
- test: `TestApplyReuseCompatibleBinsShortcut_BinNotDrainedStillSwaps` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_BinNotDrainedStillSwaps$'` · `shingo-edge/engine/changeover_diff_test.go:365` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a not-drained bin keeps its Swap → nothing: the planner cannot build the state it was fed (a Swap diff for a position keeping its part and role; `domain.ChangeoverSituation` answers Unchanged or Evacuate there, `TestChangeoverSituation_EveryArm`), and the shortcut is deleted
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_NonPressIndexIgnored`
- test: `TestApplyReuseCompatibleBinsShortcut_NonPressIndexIgnored` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_NonPressIndexIgnored$'` · `shingo-edge/engine/changeover_diff_test.go:380` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a two_robot position keeps its Swap → nothing: the planner cannot build the state it was fed (a Swap diff for a position keeping its part and role; `domain.ChangeoverSituation` answers Unchanged or Evacuate there, `TestChangeoverSituation_EveryArm`), and the shortcut is deleted
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_DifferentPayloadStillSwaps`
- test: `TestApplyReuseCompatibleBinsShortcut_DifferentPayloadStillSwaps` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_DifferentPayloadStillSwaps$'` · `shingo-edge/engine/changeover_diff_test.go:395` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a changed part keeps its Swap → nothing: a changed part is a Swap the planner builds and no pass undoes now (the shortcut was the one that could)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_NilAccessorPreservesSwap`
- test: `TestApplyReuseCompatibleBinsShortcut_NilAccessorPreservesSwap` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_NilAccessorPreservesSwap$'` · `shingo-edge/engine/changeover_diff_test.go:410` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a nil drain reader keeps its Swap → nothing: the reader parameter is deleted with the shortcut
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_SkipsWithoutAnOptIn`
- test: `TestApplyReuseCompatibleBinsShortcut_SkipsWithoutAnOptIn` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_SkipsWithoutAnOptIn$'` · `shingo-edge/engine/changeover_diff_test.go:960` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: the shortcut runs without `reuse_compatible_bins` → nothing, as the first row; the field's doc no longer cites this test (`domain.NodeClaim.ReuseCompatibleBins`)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: `shingo-edge/domain/process.go` (`ReuseCompatibleBins`'s PIN)
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_ConsumeNeverSkips`
- test: `TestApplyReuseCompatibleBinsShortcut_ConsumeNeverSkips` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_ConsumeNeverSkips$'` · `shingo-edge/engine/changeover_diff_test.go:981` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: a drained consume Swap stays a Swap → nothing: the planner cannot build the state it was fed (a Swap diff for a position keeping its part and role; `domain.ChangeoverSituation` answers Unchanged or Evacuate there, `TestChangeoverSituation_EveryArm`), and the shortcut is deleted
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestApplyReuseCompatibleBinsShortcut_UnknownDrainStateNeverSkips`
- test: `TestApplyReuseCompatibleBinsShortcut_UnknownDrainStateNeverSkips` · pkg `shingoedge/engine` · run `-run '^TestApplyReuseCompatibleBinsShortcut_UnknownDrainStateNeverSkips$'` · `shingo-edge/engine/changeover_diff_test.go:998` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: unknown and not-drained keep their Swap → nothing: the planner cannot build the state it was fed (a Swap diff for a position keeping its part and role; `domain.ChangeoverSituation` answers Unchanged or Evacuate there, `TestChangeoverSituation_EveryArm`), and the shortcut is deleted; its zero-value assertion (the zero `DrainState` is `DrainUnknown`) moved to `TestBinDrainState_UnwiredCounterIsUnknownNotDrained`, since the planner still reads `NodeState.Drain` (`holdsTheIncomingPart`)
- mutation: none to run: the code it pins is deleted, so the test no longer compiles
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none outside this ledger
- verified at: the commit that adds this row
### FOLD — `TestCleanRefusal_EveryGuard`
- test: `TestCleanRefusal_EveryGuard` · pkg `shingocore/engine` · run `-run '^TestCleanRefusal_EveryGuard$'` · `shingo-core/engine/cleaning_test.go:22` @ `ab4ba649` · tags `none`
- code: FOLD
- assertion map: every guard's words are pinned again by `TestCallRefusal_EveryGuard` (`shingo-core/engine/maintenance_test.go`), with in-error, off-dispatch and charging now eligible and the opt-out guard gone
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestPickCleaningRobot`
- test: `TestPickCleaningRobot` · pkg `shingocore/engine` · run `-run '^TestPickCleaningRobot$'` · `shingo-core/engine/cleaning_test.go:58` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: the interval's due-oldest picker died with the schedule (v195); a call-over is a person's act and names its robot
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestCleaningFinalState`
- test: `TestCleaningFinalState` · pkg `shingocore/engine` · run `-run '^TestCleaningFinalState$'` · `shingo-core/engine/cleaning_test.go:98` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: the mission finalizer died with the schedule (v195); a call-over closes when a person releases it, pinned by `TestCalls_Lifecycle`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestParseCleaningFrequency`
- test: `TestParseCleaningFrequency` · pkg `shingocore/engine` · run `-run '^TestParseCleaningFrequency$'` · `shingo-core/engine/cleaning_test.go:133` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: the frequency parser died with the schedule (v195)
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestValidateCleaningSetup`
- test: `TestValidateCleaningSetup` · pkg `shingocore/engine` · run `-run '^TestValidateCleaningSetup$'` · `shingo-core/engine/cleaning_test.go:145` @ `ab4ba649` · tags `none`
- code: FOLD
- assertion map: the battery-floor bound is pinned through the door by `TestMaintenanceSetup_SaveAndFieldErrors` (`shingo-core/www/handlers_maintenance_test.go`)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestCleaningWords`
- test: `TestCleaningWords` · pkg `shingocore/engine` · run `-run '^TestCleaningWords$'` · `shingo-core/engine/cleaning_test.go:191` @ `ab4ba649` · tags `none`
- code: DEAD
- assertion map: the tab's live words were the loop's status; the loop is gone (v195)
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestCleanNowRefusal`
- test: `TestCleanNowRefusal` · pkg `shingocore/engine` · run `-run '^TestCleanNowRefusal$'` · `shingo-core/engine/cleaning_test.go:162` @ `ab4ba649` · tags `none`
- code: FOLD
- assertion map: the verb-level refusal words are pinned by `TestCallRefusal_EveryGuard` and the doors' 401/409 agreement in `TestMaintenance_CallOverAndRelease_Doors` and `TestMaintenance_KioskKey` (`shingo-core/www/handlers_maintenance_test.go`)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestCleaning_TickSendsOnePinnedOrderAndNoOrdersRow`
- test: `TestCleaning_TickSendsOnePinnedOrderAndNoOrdersRow` · pkg `shingocore/engine` · run `-run '^TestCleaning_TickSendsOnePinnedOrderAndNoOrdersRow$'` · `shingo-core/engine/cleaning_docker_test.go:82` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the no-orders-row invariant and the pinned vendor order are pinned by `TestCallOver_OnePinnedOrderAndNoOrdersRow` (`shingo-core/engine/maintenance_docker_test.go`)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestCleaning_MaxAgeCancelsAtTheVendorThenFails`
- test: `TestCleaning_MaxAgeCancelsAtTheVendorThenFails` · pkg `shingocore/engine` · run `-run '^TestCleaning_MaxAgeCancelsAtTheVendorThenFails$'` · `shingo-core/engine/cleaning_docker_test.go:137` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the age rule and the vendor cancel died with the schedule (v195); a call that fails to record cancels its own order, pinned inside `TestCallOver_Refusals`' sibling `TestCallOver_OnePinnedOrderAndNoOrdersRow`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestCleaning_NoSetupOrEmptyPointsDoesNothing`
- test: `TestCleaning_NoSetupOrEmptyPointsDoesNothing` · pkg `shingocore/engine` · run `-run '^TestCleaning_NoSetupOrEmptyPointsDoesNothing$'` · `shingo-core/engine/cleaning_docker_test.go:178` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the tick is gone (v195); the no-setup and unsaved-point refusals are pinned by `TestCallOver_Refusals`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestCleaning_SimulatorIsNeverSent`
- test: `TestCleaning_SimulatorIsNeverSent` · pkg `shingocore/engine` · run `-run '^TestCleaning_SimulatorIsNeverSent$'` · `shingo-core/engine/cleaning_docker_test.go:204` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the seam gate died with the schedule (v195); the simulator takes call-over orders, pinned by `TestCallOver_OnePinnedOrderAndNoOrdersRow`
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestCleanNow_SendsManualAndAudits`
- test: `TestCleanNow_SendsManualAndAudits` · pkg `shingocore/engine` · run `-run '^TestCleanNow_SendsManualAndAudits$'` · `shingo-core/engine/cleaning_docker_test.go:247` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: send-and-audit is pinned by `TestCallOver_OnePinnedOrderAndNoOrdersRow` (the record with who called) and the audit rows by the doors tests in `shingo-core/www/handlers_maintenance_test.go`
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestSaveCleaningSetup_Refusals`
- test: `TestSaveCleaningSetup_Refusals` · pkg `shingocore/engine` · run `-run '^TestSaveCleaningSetup_Refusals$'` · `shingo-core/engine/cleaning_docker_test.go:284` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the setup refusals (scene check, lane check, battery bound) are pinned by `TestMaintenanceSetup_SaveAndFieldErrors` and `TestCallOver_Refusals`
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestSetup_RoundTrip`
- test: `TestSetup_RoundTrip` · pkg `shingocore/store/cleaning` · run `-run '^TestSetup_RoundTrip$'` · `shingo-core/store/cleaning/cleaning_docker_test.go:18` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the one-row setup round trip is pinned by `TestSetup_RoundTrip` in the package's replacement (`shingo-core/store/maintenance/maintenance_docker_test.go`)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestMissions_Lifecycle`
- test: `TestMissions_Lifecycle` · pkg `shingocore/store/cleaning` · run `-run '^TestMissions_Lifecycle$'` · `shingo-core/store/cleaning/cleaning_docker_test.go:53` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the record lifecycle is pinned by `TestCalls_Lifecycle` (call, one-open-per-robot, release, double-release)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestViews_LastDispatchAndOptOut`
- test: `TestViews_LastDispatchAndOptOut` · pkg `shingocore/store/cleaning` · run `-run '^TestViews_LastDispatchAndOptOut$'` · `shingo-core/store/cleaning/cleaning_docker_test.go:113` @ `ab4ba649` · tags `docker`
- code: DEAD
- assertion map: the per-robot views read died with the schedule; the opt-out table is dropped (v195)
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestPruneMissions_NinetyDaysAtMostDaily`
- test: `TestPruneMissions_NinetyDaysAtMostDaily` · pkg `shingocore/store/cleaning` · run `-run '^TestPruneMissions_NinetyDaysAtMostDaily$'` · `shingo-core/store/cleaning/cleaning_docker_test.go:162` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: retention and the once-a-day condition are pinned by `TestCalls_Prune`
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestCleaningSetup_SaveAndFieldErrors`
- test: `TestCleaningSetup_SaveAndFieldErrors` · pkg `shingocore/www` · run `-run '^TestCleaningSetup_SaveAndFieldErrors$'` · `shingo-core/www/handlers_cleaning_test.go:46` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the door's field-keyed refusals and the saved-read-back are pinned by `TestMaintenanceSetup_SaveAndFieldErrors` (`shingo-core/www/handlers_maintenance_test.go`)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### FOLD — `TestCleaning_RefusalIsThePostsWords`
- test: `TestCleaning_RefusalIsThePostsWords` · pkg `shingocore/www` · run `-run '^TestCleaning_RefusalIsThePostsWords$'` · `shingo-core/www/handlers_cleaning_test.go:111` @ `ab4ba649` · tags `docker`
- code: FOLD
- assertion map: the page-refusal-is-the-POST's-words agreement is pinned by `TestMaintenance_CallOverAndRelease_Doors` and the kiosk-key refusals by `TestMaintenance_KioskKey`
- mutation:
- coverage Δ: none - the replacement pins the same surface

### STALE — `TestReleaseOrder_MarkCompleteRefusedByRDSIsAnEndedOrder`
- test: `TestReleaseOrder_MarkCompleteRefusedByRDSIsAnEndedOrder` · pkg `shingocore/fleet/seerrds` · run `-run '^TestReleaseOrder_MarkCompleteRefusedByRDSIsAnEndedOrder$'` · `shingo-core/fleet/seerrds/adapter_release_honesty_test.go:170` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: it pinned the adapter turning any RDS error on the blockless mark-complete into `fleet.ErrOrderEnded`, the reclassification that let an RDS 503 close a maintenance call while RDS still held the robot. The reclassification is reverted (the mark-complete returns RDS's error as it came, `fleet.VendorError` in its chain) and `ErrOrderEnded` is gone. Whether the call closes is now decided in the engine by the order's state: `TestReleaseMaintenance_TheCallClosesOnlyWhenTheOrderIsOver` (engine, docker), which runs this adapter against an RDS that refuses the mark; RDS's "no such order" is pinned by `TestGetVendorOrderDetail_NoSuchOrderIsItsOwnAnswer`.
- mutation: none run for this row; the engine test was seen red at the reclassifying tree (an RDS 503 with the order WAITING closed the call)
- coverage Δ: not measured for this row
- citations rewritten: `fleet/vendor_error.go` (`ErrOrderEnded` replaced by `ErrNoSuchOrder`)
- verified at: the commit that adds this row

### STALE — `TestReleaseOrder_MarkCompleteTransportFailureIsNotEnded`
- test: `TestReleaseOrder_MarkCompleteTransportFailureIsNotEnded` · pkg `shingocore/fleet/seerrds` · run `-run '^TestReleaseOrder_MarkCompleteTransportFailureIsNotEnded$'` · `shingo-core/fleet/seerrds/adapter_release_honesty_test.go:198` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: the other half of the row above: a transport failure was not `fleet.ErrOrderEnded`. With the sentinel gone the question is the engine's: a release that failed, whatever its error, closes the call only when the fleet then says the order is over (`TestReleaseMaintenance_TheCallClosesOnlyWhenTheOrderIsOver`, its "no answer, the order STOPPED" and "RDS 503" cases).
- mutation: none run for this row
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestHold_OffPlanChargesMatchingCartsHoldsTheRest`
- test: `TestHold_OffPlanChargesMatchingCartsHoldsTheRest` · pkg `shingoedge/engine` · run `-run '^TestHold_OffPlanChargesMatchingCartsHoldsTheRest$'` · `shingo-edge/engine/catid_holds_test.go:128` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: renamed `TestHold_OffPlanChargesNoCartHoldsEveryShare` (`shingo-edge/engine/catid_holds_test.go`): the attribution (off-plan on S), the hour's row under S and the other part's carts left at 40 with their shares held off-plan (kept); S's carts of its part are no longer charged, so they stay at 40 too (38 -> 40) and their shares are held beside the others' (2 holds -> 5, each 2 of PART-S, off-plan). Flipped by the wrong-part ruling (an off-plan stroke at a seat whose part differs under the running style is recorded under the PLC's part with outcome wrong part, with or without a cart at the seat, and charges no cart; the test's five nodes are claimed by S alone); `TestWrongPart_ACartAtTheSeatIsNotCharged` pins it at one seat across bands, `TestWrongPart_ACommonPositionsCartIsCharged` the common seat that still charges.
- mutation: the source of this commit before the rule's off-plan arm moved (`protocol.PLCPartOther` decided as a person's Charge): the renamed test fails there on the flipped assertions (`catid_holds_test.go:147: S's cart at node 2 = 38, want 40 (held)`, and the same at nodes 3 and 4; `holds = [...two rows...], want the five nodes' shares`)
- coverage Δ: not measured for this row (the same paths run under the new name)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestEmptySlotBind_TheSameCarrierAtItsCurrentStampBinds`
- test: `TestEmptySlotBind_TheSameCarrierAtItsCurrentStampBinds` · pkg `shingoedge/engine` · run `-run '^TestEmptySlotBind_TheSameCarrierAtItsCurrentStampBinds$'` · `shingo-edge/engine/epoch_monotonic_test.go:219` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: it pinned a person's count at an empty seat re-binding the cart Core's Released took off, at the stamp the cart left at ("an equal stamp is not older"). The ruling is the reverse: a count at an empty seat does not re-bind a cart Core has said left, so the same count is refused, and `TestRunTwice_EveryInboundKey`'s row "a person's count at an empty seat, then the cart leaves" no longer lets the copy's bind and the pickup's copy's leave through. Replaced by `TestEmptySlotBind_TheCarrierThatLeftIsNotBoundAtTheStampItLeftAt` (same fixture, `departedSlotFixture`): at the stamp it left at the count binds nothing; at a newer stamp it binds, as this test's bind did.
- mutation: the guard as it was (`last_bin_epoch > ?` in `writeBindEmptySlotUnlessDeparted`) · replacement red: `epoch_monotonic_test.go:239: a count at 5, the stamp the cart left at: active bin = 7107 at 11, want none: the count re-bound a cart Core said left`
- coverage Δ: not measured for this row
- citations rewritten: `writeBindEmptySlotUnlessDeparted`'s PIN line
- verified at: the commit that adds this row

### DEAD — `TestAnomalySummary_CountsCarriersTheRuleRefuses`
- test: `TestAnomalySummary_CountsCarriersTheRuleRefuses` · pkg `shingocore/uop` · run `-run '^TestAnomalySummary_CountsCarriersTheRuleRefuses$'` · `shingo-core/uop/undeclared_carrier_docker_test.go:89` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the anomaly summary's undeclared-carrier count died with the tab: the Count history tab and what only it read went (owner, CS27). The stamp it counted stays pinned at the produce door (`TestProduceFinalize_UndescribedPayloadConstrainsNothing`, the sparse arm), at the rebind (`TestProduceTickRebind_FlagsAnUndeclaredCarrier`), on a retype (`TestBinEdit_ReTypeOfALoadedBinRecomputesUndeclaredCarrier`) and in the /material-flags read (`TestCarrierBindings_CarriesTheCarrierRuleFinding`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryLedgerExceptions_CarriesRatiosAboveOne`
- test: `TestApiInventoryLedgerExceptions_CarriesRatiosAboveOne` · pkg `shingocore/www` · run `-run '^TestApiInventoryLedgerExceptions_CarriesRatiosAboveOne$'` · `shingo-core/www/handlers_inventory_test.go:328` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: /api/inventory/ledger-exceptions died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryLedgerExceptions_HoldDropsAtALineRunningFull`
- test: `TestApiInventoryLedgerExceptions_HoldDropsAtALineRunningFull` · pkg `shingocore/www` · run `-run '^TestApiInventoryLedgerExceptions_HoldDropsAtALineRunningFull$'` · `shingo-core/www/handlers_inventory_test.go:361` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: /api/inventory/ledger-exceptions died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryLedgerExceptions_ListsHoldDropsAndStamps`
- test: `TestApiInventoryLedgerExceptions_ListsHoldDropsAndStamps` · pkg `shingocore/www` · run `-run '^TestApiInventoryLedgerExceptions_ListsHoldDropsAndStamps$'` · `shingo-core/www/handlers_inventory_test.go:413` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: /api/inventory/ledger-exceptions died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestApiInventoryLedgerExceptions_ListsOpenReportDivergences`
- test: `TestApiInventoryLedgerExceptions_ListsOpenReportDivergences` · pkg `shingocore/www` · run `-run '^TestApiInventoryLedgerExceptions_ListsOpenReportDivergences$'` · `shingo-core/www/handlers_inventory_test.go:280` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: every assertion kept, through InventoryService.OpenReportDivergences, the read the dashboard's count anomalies make, as `TestOpenReportDivergences_ListsOnlyTheOpenEpisodes` (handlers_inventory_test.go); the route it went through died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestClassifyTickFeed`
- test: `TestClassifyTickFeed` · pkg `shingocore/service` · run `-run '^TestClassifyTickFeed$'` · `shingo-core/service/tick_feed_test.go:17` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the tick feed panel's classification (ClassifyTickFeed) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestCloseout_3_RefusedThenLandedDeltaIsRecovered`
- test: `TestCloseout_3_RefusedThenLandedDeltaIsRecovered` · pkg `shingocore/messaging` · run `-run '^TestCloseout_3_RefusedThenLandedDeltaIsRecovered$'` · `shingo-core/messaging/delta_integrity_heal_test.go:26` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta-integrity panel's recovered strokes (DeltaIntegrityByPayload) died with the tab: the Count history tab and what only it read went (owner, CS27). A refused delta's anomaly flag stays pinned by `TestInventoryDelta_C6_AnomalyObservability`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestDeltaIntegrity_NetIsSignedTowardTheLedger`
- test: `TestDeltaIntegrity_NetIsSignedTowardTheLedger` · pkg `shingocore/store` · run `-run '^TestDeltaIntegrity_NetIsSignedTowardTheLedger$'` · `shingo-core/store/delta_integrity_test.go:101` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta-integrity panel's read (DeltaIntegrityByPayload) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestDeltaIntegrity_ReboundIsNotALoss`
- test: `TestDeltaIntegrity_ReboundIsNotALoss` · pkg `shingocore/store` · run `-run '^TestDeltaIntegrity_ReboundIsNotALoss$'` · `shingo-core/store/delta_integrity_test.go:55` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta-integrity panel's read (DeltaIntegrityByPayload) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestDeltaIntegrity_RespectsTheWindow`
- test: `TestDeltaIntegrity_RespectsTheWindow` · pkg `shingocore/store` · run `-run '^TestDeltaIntegrity_RespectsTheWindow$'` · `shingo-core/store/delta_integrity_test.go:164` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta-integrity panel's read (DeltaIntegrityByPayload) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestDeltaIntegrity_SilentWhenNothingDropped`
- test: `TestDeltaIntegrity_SilentWhenNothingDropped` · pkg `shingocore/store` · run `-run '^TestDeltaIntegrity_SilentWhenNothingDropped$'` · `shingo-core/store/delta_integrity_test.go:145` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta-integrity panel's read (DeltaIntegrityByPayload) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHandleInventory_TickFeedPanel`
- test: `TestHandleInventory_TickFeedPanel` · pkg `shingocore/www` · run `-run '^TestHandleInventory_TickFeedPanel$'` · `shingo-core/www/handlers_inventory_tick_feed_test.go:15` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the tick feed panel died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHoldDropped_PinARunNamesItsStation`
- test: `TestHoldDropped_PinARunNamesItsStation` · pkg `shingocore/messaging` · run `-run '^TestHoldDropped_PinARunNamesItsStation$'` · `shingo-core/messaging/hold_dropped_handler_test.go:130` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the hold-drop runs read (ListHoldDropRuns) died with the tab: the Count history tab and what only it read went (owner, CS27). The envelope's station on Core's hold_dropped row stays pinned by `TestHoldDropped_WritesOneRowWithNoBin`
- mutation:
- coverage Δ: none - the code is gone

### FOLD — `TestInventoryLedgerPanelsJS`
- test: `TestInventoryLedgerPanelsJS` · pkg `shingocore/www` · run `-run '^TestInventoryLedgerPanelsJS$'` · `shingo-core/www/inventory_ledger_panels_test.go:18` @ `e5a7b37b` · tags `none`
- code: FOLD
- assertion map: its Nodes kanban checks (21) and Bins lineside checks (3) run unchanged under `TestJSUnits` as nodes-kanban.keeper.test.js and bins-lineside.buckets.test.js; its Count history checks died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the replacement pins the same surface

### DEAD — `TestInventoryPageHasTheReportDivergencePanel`
- test: `TestInventoryPageHasTheReportDivergencePanel` · pkg `shingocore/www` · run `-run '^TestInventoryPageHasTheReportDivergencePanel$'` · `shingo-core/www/report_divergence_panel_test.go:16` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the tab's report-divergence panel died with it: the Count history tab and what only it read went (owner, CS27). The list it drew stays pinned by `TestOpenReportDivergences_ListsOnlyTheOpenEpisodes`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestInventoryPageReadsTheUndeclaredCarrierCount`
- test: `TestInventoryPageReadsTheUndeclaredCarrierCount` · pkg `shingocore/www` · run `-run '^TestInventoryPageReadsTheUndeclaredCarrierCount$'` · `shingo-core/www/undeclared_carrier_watcher_drift_test.go:19` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the tab's half of the carrier-rule watcher died with it: the Count history tab and what only it read went (owner, CS27). /material-flags lists the carriers
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestInventory_RejectedAndDroppedCountDifferentPopulations`
- test: `TestInventory_RejectedAndDroppedCountDifferentPopulations` · pkg `shingocore/www` · run `-run '^TestInventory_RejectedAndDroppedCountDifferentPopulations$'` · `shingo-core/www/handlers_inventory_test.go:538` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the anomaly summary's two counts died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestNegativeExcursions_FindsCrossingNotContinuation`
- test: `TestNegativeExcursions_FindsCrossingNotContinuation` · pkg `shingocore/store/bins` · run `-run '^TestNegativeExcursions_FindsCrossingNotContinuation$'` · `shingo-core/store/bins/ledger_integrity_test.go:20` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the excursions list (NegativeExcursions) died with the tab: the Count history tab and what only it read went (owner, CS27). The negative_crossing rows stay read by the discrepancies list (ListBinUOPDiscrepancies); the unclamped negative count stays pinned by `TestThresholdMonitor_NegativeTotal_StillEmitsSignal`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestNegativeExcursions_OpenExcursionHasNoRecovery`
- test: `TestNegativeExcursions_OpenExcursionHasNoRecovery` · pkg `shingocore/store/bins` · run `-run '^TestNegativeExcursions_OpenExcursionHasNoRecovery$'` · `shingo-core/store/bins/ledger_integrity_test.go:55` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the excursions list (NegativeExcursions) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestNegativeExcursions_PrecededByRelease`
- test: `TestNegativeExcursions_PrecededByRelease` · pkg `shingocore/store/bins` · run `-run '^TestNegativeExcursions_PrecededByRelease$'` · `shingo-core/store/bins/ledger_integrity_test.go:79` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the excursions list (NegativeExcursions) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestOpenNegativeBins_AndNegativePayloads`
- test: `TestOpenNegativeBins_AndNegativePayloads` · pkg `shingocore/store/bins` · run `-run '^TestOpenNegativeBins_AndNegativePayloads$'` · `shingo-core/store/bins/ledger_integrity_test.go:105` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the open-negatives lists (OpenNegativeBins, NegativePayloads) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestOpenNegativeBins_DatesTheBinByItsExceptionRow`
- test: `TestOpenNegativeBins_DatesTheBinByItsExceptionRow` · pkg `shingocore/store/bins` · run `-run '^TestOpenNegativeBins_DatesTheBinByItsExceptionRow$'` · `shingo-core/store/bins/ledger_integrity_test.go:164` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the open-negatives list (OpenNegativeBins) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestOpenNegativeBins_EmptyWhenHealthy`
- test: `TestOpenNegativeBins_EmptyWhenHealthy` · pkg `shingocore/store/bins` · run `-run '^TestOpenNegativeBins_EmptyWhenHealthy$'` · `shingo-core/store/bins/ledger_integrity_test.go:139` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the open-negatives list (OpenNegativeBins) died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickFeedOldestUnsentAgeText`
- test: `TestTickFeedOldestUnsentAgeText` · pkg `shingocore/service` · run `-run '^TestTickFeedOldestUnsentAgeText$'` · `shingo-core/service/tick_feed_test.go:53` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the tick feed panel's age text died with the tab: the Count history tab and what only it read went (owner, CS27)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryInvariant_EmptyDB`
- test: `TestApiInventoryInvariant_EmptyDB` · pkg `shingocore/www` · run `-run '^TestApiInventoryInvariant_EmptyDB$'` · `shingo-core/www/handlers_inventory_test.go:123` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: GET /api/inventory/invariant and the sums behind it (SumInvariant, SumBinUOP, SumLinesideBuckets) went with the Count history tab (owner, CS27: the invariant API goes too); no page or tool fetched it
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryInvariant_ReflectsBinAndBucketSums`
- test: `TestApiInventoryInvariant_ReflectsBinAndBucketSums` · pkg `shingocore/www` · run `-run '^TestApiInventoryInvariant_ReflectsBinAndBucketSums$'` · `shingo-core/www/handlers_inventory_test.go:144` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: GET /api/inventory/invariant and the sums behind it (SumInvariant, SumBinUOP, SumLinesideBuckets) went with the Count history tab (owner, CS27: the invariant API goes too); no page or tool fetched it
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestApiInventoryInvariant_ReportsNegativeBinSum`
- test: `TestApiInventoryInvariant_ReportsNegativeBinSum` · pkg `shingocore/www` · run `-run '^TestApiInventoryInvariant_ReportsNegativeBinSum$'` · `shingo-core/www/handlers_inventory_test.go:188` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: GET /api/inventory/invariant and the sums behind it (SumInvariant, SumBinUOP, SumLinesideBuckets) went with the Count history tab (owner, CS27: the invariant API goes too); no page or tool fetched it. The unclamped negative count stays pinned by `TestThresholdMonitor_NegativeTotal_StillEmitsSignal`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestFence_AdjustmentsRacingTicksAndFlushesKeepTheInvariant`
- test: `TestFence_AdjustmentsRacingTicksAndFlushesKeepTheInvariant` · pkg `shingoedge/engine` · run `-run '^TestFence_AdjustmentsRacingTicksAndFlushesKeepTheInvariant$'` · `shingo-edge/engine/count_fence_pins_test.go:259` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's cart half went at the flip (D27 (1)): an Edge on the station log flushes no bin delta and holds no cart's tick unflushed, so the fenced count's drift reads a stream the upgrade stopped (store migration v72) and nothing races it. The fenced count on the stopped stream stays pinned by `TestP0f_EdgeRebasesOnCoresCursor` and `TestFence_Statements`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestFence_UnflushedTicksStayOnTheEdge`
- test: `TestFence_UnflushedTicksStayOnTheEdge` · pkg `shingoedge/engine` · run `-run '^TestFence_UnflushedTicksStayOnTheEdge$'` · `shingo-edge/engine/count_fence_pins_test.go:83` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's cart half went at the flip (D27 (1)): an Edge on the station log flushes no bin delta and holds no cart's tick unflushed, so the fenced count's drift reads a stream the upgrade stopped (store migration v72) and nothing races it: no tick is unflushed for a cart. The fenced count on the stopped stream stays pinned by `TestP0f_EdgeRebasesOnCoresCursor`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPinDropRelease_EmptyIsNotChargedAfter`
- test: `TestPinDropRelease_EmptyIsNotChargedAfter` · pkg `shingoedge/engine` · run `-run '^TestPinDropRelease_EmptyIsNotChargedAfter$'` · `shingo-edge/engine/drop_release_fence_pins_test.go:68` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: released_empty went at the flip (owner: a cart being emptied is charged until the robot lifts it); a cart released at 0 is now charged like any release, pinned by `TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift`
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestPinNoCart_ACartReleasedAtZeroThenStrokedIsLoggedTheCartStaysZero`
- test: `TestPinNoCart_ACartReleasedAtZeroThenStrokedIsLoggedTheCartStaysZero` · pkg `shingoedge/engine` · run `-run '^TestPinNoCart_ACartReleasedAtZeroThenStrokedIsLoggedTheCartStaysZero$'` · `shingo-edge/engine/stroke_charged_or_logged_test.go:154` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: it pinned a cart released at 0 staying at 0 while the strokes after the release were logged with no cart (released_empty). The ruling is the reverse (owner: charged until the lift), and released_empty went at the flip. Replaced by `TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift` (same fixture, `fenceFixture`): the two strokes after the release draw the released cart to -2 and its draw rows charge it -2
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestPinR3_ReleasedEmptyIsNotChargedItsStrokesAreLogged`
- test: `TestPinR3_ReleasedEmptyIsNotChargedItsStrokesAreLogged` · pkg `shingoedge/engine` · run `-run '^TestPinR3_ReleasedEmptyIsNotChargedItsStrokesAreLogged$'` · `shingo-edge/engine/carrier_handoff_pins_test.go:186` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: released_empty went at the flip (owner: a cart being emptied is charged until the robot lifts it); pinned the other way by `TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift` and `TestPinRuling55`'s "a cart released at 0 is charged until its lift, after the pile"
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestReportLinesideLevels_CountIsAsOfFlushedSeqWithoutFlushing`
- test: `TestReportLinesideLevels_CountIsAsOfFlushedSeqWithoutFlushing` · pkg `shingoedge/engine` · run `-run '^TestReportLinesideLevels_CountIsAsOfFlushedSeqWithoutFlushing$'` · `shingo-edge/engine/lineside_reporter_test.go:273` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: it pinned the report stating each count as of its flushed seq, less the accumulator's unflushed ticks, without flushing. Since the flip the Edge states each count at its log head (LogEra, LogID) and flushes no bin delta. Replaced by `TestReportLinesideLevels_CountIsAtTheLogHeadWithoutFlushing` (same fixture): the count is the seat's, the row names the log head and no flushed seq, and the pile's pending level is still not flushed by the report
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestReportLinesideLevels_FlushesRacingReportsStateTheNetAtFlushedSeq`
- test: `TestReportLinesideLevels_FlushesRacingReportsStateTheNetAtFlushedSeq` · pkg `shingoedge/engine` · run `-run '^TestReportLinesideLevels_FlushesRacingReportsStateTheNetAtFlushedSeq$'` · `shingo-edge/engine/lineside_reporter_test.go:396` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: no bin flush races a report since the flip (the accumulator's cart half went, D27 (1)); a report racing strokes is pinned at the log head by `TestReportLinesideLevels_TicksRacingReportsNeverMoveTheStatedCount`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_Lag`
- test: `TestTickShipper_Lag` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_Lag$'` · `shingo-edge/messaging/tick_shipper_test.go:314` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: TickShipper.Lag went with the tick shipper's last reader (PLAN 24): the Edge sends no production.ticks since the flip, and the station log's lag is the shipper's (`TestLogShip_TheLagIsTheTickShippersOnOneInput`)
- mutation:
- coverage Δ: none - the code is gone

### STRENGTHEN — `TestLineCount_TicksAfterTheReplyAreNotLost`
- test: `TestLineCount_TicksAfterTheReplyAreNotLost` · pkg `shingoedge/engine` · run `-run '^TestLineCount_TicksAfterTheReplyAreNotLost$'` · `shingo-edge/engine/count_fence_pins_test.go:178` @ `e5a7b37b` · tags `none`
- code: STRENGTHEN
- assertion map: rewritten as `TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow` (same fixture, `fenceFixture`). Since the flip Core declares the line count at the log row the ask names and states it with no stream fence, so the rebase is the log's (D34, `countAtRow`), not the fence's. Old assertions kept: after the reply the seat holds Core's number (`count_fence_pins_test.go:197-199` → the "after the count" check, at k = 0); 3 parts drawn after the reply survive Core's announcement (`:208-211` → "after 3 more and both copies"). Added: k = 1 and 5 strokes drawn while the count is out stay on top of Core's number; the announcement landing before the reply, and a reply never heard (the announcement alone sets the seat at the row); 1 stroke after both counts once.
- mutation: `countAtRow` writes Core's number with nothing on top (`remaining = n`) · rewritten red at tip: `count_fence_pins_test.go:182: after the count = 50, want 45: Core's 50 at the row with the 5 drawn since on top` (6 of 9 cases); the announcement written as is (`takeCountAsk`'s branch off) · red: `count_fence_pins_test.go:182: after 3 more and both copies = 50, want 47: the second copy moves nothing`
- coverage Δ: not measured for this row
- citations rewritten: `countAtRow`'s and `RecordBinCount`'s PIN lines name the new test; its gate-skips line (the flip's known red) is gone
- verified at: the commit that adds this row

### DEAD — `TestConsume_ALedgerRowReleasesInItsOwnUnit`
- test: `TestConsume_ALedgerRowReleasesInItsOwnUnit` · pkg `shingoedge/engine` · run `-run '^TestConsume_ALedgerRowReleasesInItsOwnUnit$'` · `shingo-edge/engine/wiring_counter_delta_test.go:741` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the ledger release is gone (K12, D27 (1)): nothing on the Edge releases a ledger row, so no unit is converted at a release
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestEngineStop_TheLastFlushCarriesEveryCount`
- test: `TestEngineStop_TheLastFlushCarriesEveryCount` · pkg `shingoedge/engine` · run `-run '^TestEngineStop_TheLastFlushCarriesEveryCount$'` · `shingo-edge/engine/release_s5_test.go:357` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's final flush went with its cart half (K12, D27 (1)); Stop's no-count-after-return is pinned by `TestStop_NoTickAfterReturn`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_AResolvedHoldTakesNoMoreStrokes`
- test: `TestHold_AResolvedHoldTakesNoMoreStrokes` · pkg `shingoedge/engine` · run `-run '^TestHold_AResolvedHoldTakesNoMoreStrokes$'` · `shingo-edge/engine/catid_holds_test.go:346` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): no row resolves, and no stroke grows a row
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ChargeLatchesOnce`
- test: `TestHold_ChargeLatchesOnce` · pkg `shingoedge/engine` · run `-run '^TestHold_ChargeLatchesOnce$'` · `shingo-edge/engine/catid_holds_test.go:227` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no Charge to latch
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ChargeReachesAStationCountedPosition`
- test: `TestHold_ChargeReachesAStationCountedPosition` · pkg `shingoedge/engine` · run `-run '^TestHold_ChargeReachesAStationCountedPosition$'` · `shingo-edge/engine/station_holds_test.go:115` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no Charge to route
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ChargeRefusedOnAnUnmappedOrSharedCATID`
- test: `TestHold_ChargeRefusedOnAnUnmappedOrSharedCATID` · pkg `shingoedge/engine` · run `-run '^TestHold_ChargeRefusedOnAnUnmappedOrSharedCATID$'` · `shingo-edge/engine/catid_holds_test.go:306` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no Charge to refuse
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ChargeRefusedOntoAWrongPartCarrier`
- test: `TestHold_ChargeRefusedOntoAWrongPartCarrier` · pkg `shingoedge/engine` · run `-run '^TestHold_ChargeRefusedOntoAWrongPartCarrier$'` · `shingo-edge/engine/catid_holds_test.go:278` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no Charge to refuse
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ChargeWalkNeverDrawsAWrongPartCart`
- test: `TestHold_ChargeWalkNeverDrawsAWrongPartCart` · pkg `shingoedge/engine` · run `-run '^TestHold_ChargeWalkNeverDrawsAWrongPartCart$'` · `shingo-edge/engine/catid_holds_test.go:386` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no Charge walk; a wrong-part stroke is its draw row (`wantWrongPartRecord`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ReleaseChargesWhatItLatched`
- test: `TestHold_ReleaseChargesWhatItLatched` · pkg `shingoedge/engine` · run `-run '^TestHold_ReleaseChargesWhatItLatched$'` · `shingo-edge/engine/catid_holds_test.go:493` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no release of a row
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ReleaseNeverReemitsTheDelta`
- test: `TestHold_ReleaseNeverReemitsTheDelta` · pkg `shingoedge/engine` · run `-run '^TestHold_ReleaseNeverReemitsTheDelta$'` · `shingo-edge/engine/catid_holds_test.go:327` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no release, and the Edge sends no bin delta
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ShareAtADeletedPositionIsRefused`
- test: `TestHold_ShareAtADeletedPositionIsRefused` · pkg `shingoedge/engine` · run `-run '^TestHold_ShareAtADeletedPositionIsRefused$'` · `shingo-edge/engine/catid_holds_test.go:457` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no share to charge
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_ShareTheChargeStyleDoesNotClaimStaysOpen`
- test: `TestHold_ShareTheChargeStyleDoesNotClaimStaysOpen` · pkg `shingoedge/engine` · run `-run '^TestHold_ShareTheChargeStyleDoesNotClaimStaysOpen$'` · `shingo-edge/engine/catid_holds_test.go:430` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no share to charge
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_StationShareTheChargeStyleDoesNotClaimStaysOpen`
- test: `TestHold_StationShareTheChargeStyleDoesNotClaimStaysOpen` · pkg `shingoedge/engine` · run `-run '^TestHold_StationShareTheChargeStyleDoesNotClaimStaysOpen$'` · `shingo-edge/engine/station_holds_test.go:180` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no share to charge
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHold_WriteOffChargesNothing`
- test: `TestHold_WriteOffChargesNothing` · pkg `shingoedge/engine` · run `-run '^TestHold_WriteOffChargesNothing$'` · `shingo-edge/engine/catid_holds_test.go:258` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): there is no hold Write off (KindWriteOff stays for piles and seats)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPinNoCart_ChargeAndWriteOffActOnALoggedRow`
- test: `TestPinNoCart_ChargeAndWriteOffActOnALoggedRow` · pkg `shingoedge/engine` · run `-run '^TestPinNoCart_ChargeAndWriteOffActOnALoggedRow$'` · `shingo-edge/engine/stroke_charged_or_logged_test.go:218` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): a logged stroke is a draw row nothing on the Edge acts on
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestPinStrip_TheLedgersItemsAreInfoTheWrongPartStaysRed`
- test: `TestPinStrip_TheLedgersItemsAreInfoTheWrongPartStaysRed` · pkg `shingoedge/engine` · run `-run '^TestPinStrip_TheLedgersItemsAreInfoTheWrongPartStaysRed$'` · `shingo-edge/engine/ledger_items_one_colour_test.go:16` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: the strip lists no ledger item since K12 (the hold items went, D27 (1)); the wrong-part item's colour is kept by the renamed `TestPinStrip_TheWrongPartItemIsRed` (same file)
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestPin_P0j_AbandonedAccumulatorMovedTheRuntimeAndWroteNoRow`
- test: `TestPin_P0j_AbandonedAccumulatorMovedTheRuntimeAndWroteNoRow` · pkg `shingoedge/engine` · run `-run '^TestPin_P0j_AbandonedAccumulatorMovedTheRuntimeAndWroteNoRow$'` · `shingo-edge/engine/accumulator_abandoned_test.go:20` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's cart half is gone (K12, D27 (1)): no abandoned accumulator moves a seat
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPreview_TheRefusalSaysWhatTheCartIsRecordedAs`
- test: `TestPreview_TheRefusalSaysWhatTheCartIsRecordedAs` · pkg `shingoedge/engine` · run `-run '^TestPreview_TheRefusalSaysWhatTheCartIsRecordedAs$'` · `shingo-edge/engine/tick_other_part_test.go:260` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): the Charge preview and its wrong-part refusal (wrongPartRefusal, carrierRecordSaid) went with it
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProduceHoldSweep_ClosesANoBinEpisodeOnABoundSeat`
- test: `TestProduceHoldSweep_ClosesANoBinEpisodeOnABoundSeat` · pkg `shingoedge/engine` · run `-run '^TestProduceHoldSweep_ClosesANoBinEpisodeOnABoundSeat$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:54` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; the no-bin episode is not sent
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestShutdown_AnOpenNoCartStretchIsWritten`
- test: `TestShutdown_AnOpenNoCartStretchIsWritten` · pkg `shingoedge/engine` · run `-run '^TestShutdown_AnOpenNoCartStretchIsWritten$'` · `shingo-edge/engine/produce_between_bins_test.go:856` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; there is no open stretch to write at shutdown
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestShutdown_TheStretchIsWrittenAfterThePollJoins`
- test: `TestShutdown_TheStretchIsWrittenAfterThePollJoins` · pkg `shingoedge/engine` · run `-run '^TestShutdown_TheStretchIsWrittenAfterThePollJoins$'` · `shingo-edge/engine/produce_between_bins_test.go:879` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; there is no stretch to write after the poll joins
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestThrowAway_TheSweepLeavesAStoppedSeatsStretchOpen`
- test: `TestThrowAway_TheSweepLeavesAStoppedSeatsStretchOpen` · pkg `shingoedge/engine` · run `-run '^TestThrowAway_TheSweepLeavesAStoppedSeatsStretchOpen$'` · `shingo-edge/engine/produce_between_bins_test.go:479` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; there is no stretch for the sweep to leave
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestUnboundProduceTick_StrokesWithNoBinAreOneRowAtTheNextBind`
- test: `TestUnboundProduceTick_StrokesWithNoBinAreOneRowAtTheNextBind` · pkg `shingoedge/engine` · run `-run '^TestUnboundProduceTick_StrokesWithNoBinAreOneRowAtTheNextBind$'` · `shingo-edge/engine/wiring_counter_delta_holdreplay_test.go:917` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; no row is written at the next bind
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestUnboundProduceTick_StrokesWithNoBinEndWhenACarrierIsComing`
- test: `TestUnboundProduceTick_StrokesWithNoBinEndWhenACarrierIsComing` · pkg `shingoedge/engine` · run `-run '^TestUnboundProduceTick_StrokesWithNoBinEndWhenACarrierIsComing$'` · `shingo-edge/engine/wiring_counter_delta_holdreplay_test.go:947` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The no-cart stretch's sends went (K12, D27 (1)): a stroke no cart took is its draw row (StrokeOutcome.Stretch/Logged), Core places it; no stretch ends
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestPLCTruth_ResetShipsAsATick`
- test: `TestPLCTruth_ResetShipsAsATick` · pkg `shingoedge/plc` · run `-run '^TestPLCTruth_ResetShipsAsATick$'` · `shingo-edge/plc/plc_truth_test.go:67` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): the reset is counted, not shipped; renamed `TestPLCTruth_ResetIsCountedAsATick`, asserting the counted read's NewCount
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestProductionTick_PreservesPerTickAcrossBinSwapGap`
- test: `TestProductionTick_PreservesPerTickAcrossBinSwapGap` · pkg `shingoedge/plc` · run `-run '^TestProductionTick_PreservesPerTickAcrossBinSwapGap$'` · `shingo-edge/plc/manager_production_tick_test.go:20` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): there is no tick to ship across a swap
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTick_ReachesTransportWithinThePass`
- test: `TestProductionTick_ReachesTransportWithinThePass` · pkg `shingoedge/plc` · run `-run '^TestProductionTick_ReachesTransportWithinThePass$'` · `shingo-edge/plc/manager_production_tick_test.go:126` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): no tick reaches the transport
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTick_ShipFilter`
- test: `TestProductionTick_ShipFilter` · pkg `shingoedge/plc` · run `-run '^TestProductionTick_ShipFilter$'` · `shingo-edge/plc/manager_production_tick_test.go:97` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): the ship filter went with the shipper's last reader
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTick_SnapshotRowCarriesTheTick`
- test: `TestProductionTick_SnapshotRowCarriesTheTick` · pkg `shingoedge/plc` · run `-run '^TestProductionTick_SnapshotRowCarriesTheTick$'` · `shingo-edge/plc/production_tick_store_test.go:19` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): no snapshot row is written; the poll's reading row carries the stroke
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestShipper_RowShipsUnderTheAttributedStyle`
- test: `TestShipper_RowShipsUnderTheAttributedStyle` · pkg `shingoedge/plc` · run `-run '^TestShipper_RowShipsUnderTheAttributedStyle$'` · `shingo-edge/plc/attribution_test.go:39` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): replaced by `TestPoll_TheCountedReadCarriesTheAttributedIdentity` (same file): the counted read carries the attributed identity
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestSnapshot_RowCarriesTheCATID`
- test: `TestSnapshot_RowCarriesTheCATID` · pkg `shingoedge/plc` · run `-run '^TestSnapshot_RowCarriesTheCATID$'` · `shingo-edge/plc/attribution_test.go:23` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The Edge writes no counter_snapshots and ships no production.ticks since the flip (K12, D27 (1)): no snapshot row is written; the counted read's identity is pinned by `TestPoll_TheCountedReadCarriesTheAttributedIdentity`
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestCaptureToLineside_FreshCaptureSendsLevelAndBinDelta`
- test: `TestCaptureToLineside_FreshCaptureSendsLevelAndBinDelta` · pkg `shingoedge/uop` · run `-run '^TestCaptureToLineside_FreshCaptureSendsLevelAndBinDelta$'` · `shingo-edge/uop/capture_pins_test.go:76` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: the Edge sends no bin delta since the flip (K12, D27 (1)): a capture's level still ships and its parts are the log's capture row; renamed in the same file to drop the delta's half
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it
- verified at: the commit that adds this row

### DEAD — `TestCatidHoldRoutes`
- test: `TestCatidHoldRoutes` · pkg `shingoedge/www` · run `-run '^TestCatidHoldRoutes$'` · `shingo-edge/www/handlers_catid_health_test.go:74` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: The hold ledger's Charge and Write off went with the ledger (K12, D27 (1): the Edge writes no catid_holds; Charge, Write off and the Edge's lists go): the hold routes (Charge, Write off, the Edge's lists) are gone
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestScenario_H_ALateDrawAtTheNextSeatReachesItsEdge`
- test: `TestScenario_H_ALateDrawAtTheNextSeatReachesItsEdge` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_H_ALateDrawAtTheNextSeatReachesItsEdge$'` · `integration/scenarios/carrier_handoff_late_seat_test.go:33` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: a delta-wire subject the census (CS9) rules deleted: the window an Edge flushes at a lift (bin_uop_delta), applied late at Core after the cart landed at the next seat, reaching that seat's Edge as Core's late-draw announcement. Under the flip the Edge sends no bin delta or window (K12, D27 (1)), and Core places a late lift's draws by the log's verdicts (M6 row 7); AnnounceLateDrawTx keeps its Core pin, `TestCountsCoreStates_AreFencedPerAddressedStation`
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN line of `shingo-core/service/late_draw_announce.go` names `TestCountsCoreStates_AreFencedPerAddressedStation`
- verified at: the commit that adds this row

### DEAD — `TestScenario_H_R4_ALateLiftsTicksAreLoggedTheNextBinLandsFresh`
- test: `TestScenario_H_R4_ALateLiftsTicksAreLoggedTheNextBinLandsFresh` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_H_R4_ALateLiftsTicksAreLoggedTheNextBinLandsFresh$'` · `integration/scenarios/carrier_handoff_pending_test.go:65` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: a delta-wire subject the census (CS9) rules deleted: Core refusing the windows that start after a lift (after_lift) and the Edge taking the same windows out of its books at the pickup (uop.Mutator.TakeAfterLift), so the next bin lands fresh at both ends. Under the flip the Edge sends no bin delta or window (K12, D27 (1)), and Core places a late lift's draws by the log's verdicts (M6 row 7); the Edge's half keeps `TestTakeTicksAfterLift_AProduceHoldCarriesTheClaimsPart`
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the two PIN lines of `shingo-edge/engine/handler_bin_picked_up.go` drop its name
- verified at: the commit that adds this row

### DEAD — `TestScenario_H_R1_CountReleaseTicksBeforeTheLiftLandInBothBooks`
- test: `TestScenario_H_R1_CountReleaseTicksBeforeTheLiftLandInBothBooks` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_H_R1_CountReleaseTicksBeforeTheLiftLandInBothBooks$'` · `integration/scenarios/carrier_handoff_test.go:218` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): its ticks reached Core as bin deltas through the applier and its release passed a stream fence (CS9 census items 1 and 2: delete, or rewrite at the log row). Held on the log: the Edge's `TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift` and Core's `TestRelease_AtItsLogRowTheCountStandsThereAndNothingBumps`
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestScenario_H_R5_ReleaseAtOneThenATickLeavesLabelledAtZero`
- test: `TestScenario_H_R5_ReleaseAtOneThenATickLeavesLabelledAtZero` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_H_R5_ReleaseAtOneThenATickLeavesLabelledAtZero$'` · `integration/scenarios/carrier_handoff_test.go:258` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): its tick reached Core as a bin delta through the applier (CS9 census items 1 and 2: delete, or rewrite at the log row). Held on the log: Core's `TestPin_ReleaseAtOneThenATickLeavesTheCarrierLabelledAtZero` and the Edge's `TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift`
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestScenario_StaleEpochDeltaDroppedAndRecordedAfterRelease`
- test: `TestScenario_StaleEpochDeltaDroppedAndRecordedAfterRelease` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_StaleEpochDeltaDroppedAndRecordedAfterRelease$'` · `integration/scenarios/swap_ingest_and_epoch_test.go:173` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the stale-epoch drop end to end (CS9 census item 1: delete)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestIsProductionReason`
- test: `TestIsProductionReason` · pkg `shingocore/messaging` · run `-run '^TestIsProductionReason$'` · `shingo-core/messaging/core_data_service_tick_test.go:13` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): isProductionReason, whose only caller was HandleBinUOPDelta's debug line
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestLinesideDivergence_EpisodeOpenedShortClosesWhenTheHealLands`
- test: `TestLinesideDivergence_EpisodeOpenedShortClosesWhenTheHealLands` · pkg `shingocore/messaging` · run `-run '^TestLinesideDivergence_EpisodeOpenedShortClosesWhenTheHealLands$'` · `shingo-core/messaging/lineside_divergence_test.go:387` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`); an episode's close on an agreeing report is `TestLinesideDivergence_AgreementClosesTheEpisode`
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestLinesideDivergence_FencedCountAgreesAtTheSameSeq`
- test: `TestLinesideDivergence_FencedCountAgreesAtTheSameSeq` · pkg `shingocore/messaging` · run `-run '^TestLinesideDivergence_FencedCountAgreesAtTheSameSeq$'` · `shingo-core/messaging/count_fence_divergence_test.go:23` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): Core's count moved by bin deltas behind a fenced count; CS9 census item 2 deletes count_fence_divergence_test.go whole
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestLinesideDivergence_LostMiddleDeltaHealsAndOpensNothing`
- test: `TestLinesideDivergence_LostMiddleDeltaHealsAndOpensNothing` · pkg `shingocore/messaging` · run `-run '^TestLinesideDivergence_LostMiddleDeltaHealsAndOpensNothing$'` · `shingo-core/messaging/lineside_divergence_test.go:357` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`); the report's gate on a log station is `TestLinesideDivergence_ACountAtTheLogHeadIsJudgedAtCoresAppliedRow`
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplier_ALateDrawIsBookedAtTheLiftsNode`
- test: `TestApplier_ALateDrawIsBookedAtTheLiftsNode` · pkg `shingocore/service` · run `-run '^TestApplier_ALateDrawIsBookedAtTheLiftsNode$'` · `shingo-core/service/lane_h_lift_pins_test.go:390` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a late window's draw booked at the lift's node and announced (AnnounceLateDrawTx, brief item 7: its only caller was the applier)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplier_APreLiftWindowAppliesAfterTheLanding`
- test: `TestApplier_APreLiftWindowAppliesAfterTheLanding` · pkg `shingocore/service` · run `-run '^TestApplier_APreLiftWindowAppliesAfterTheLanding$'` · `shingo-core/service/lane_h_lift_pins_test.go:338` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a pre-lift window applied after the landing; a late lift's draws are placed by the log's verdicts (M6 row 7)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplier_AfterAResetAtTheNextSeatALateWindowDrops`
- test: `TestApplier_AfterAResetAtTheNextSeatALateWindowDrops` · pkg `shingocore/service` · run `-run '^TestApplier_AfterAResetAtTheNextSeatALateWindowDrops$'` · `shingo-core/service/lane_h_lift_pins_test.go:439` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a late window dropped after a reset at the next seat
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplier_AfterTheLiftATimeRule`
- test: `TestApplier_AfterTheLiftATimeRule` · pkg `shingocore/service` · run `-run '^TestApplier_AfterTheLiftATimeRule$'` · `shingo-core/service/lane_h_lift_pins_test.go:229` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the after-lift rule (refuseAfterLift) on a bin delta's window; a late lift's draws are placed by the log's verdicts at the seat (M6 row 7). GEN's clean (PLAN 28) skips the rule
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestRecordCount_SameEpochDeltaAfterTheCountAppliesOnTop`
- test: `TestRecordCount_SameEpochDeltaAfterTheCountAppliesOnTop` · pkg `shingocore/service` · run `-run '^TestRecordCount_SameEpochDeltaAfterTheCountAppliesOnTop$'` · `shingo-core/service/core_writer_epoch_pins_test.go:63` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the delta applied on top of the count goes; renamed `TestRecordCount_WritesTheCountInItsGenerationAndAnnouncesIt` (same file), the count written in its generation and announced
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestRelease_ADeltaWaitingBehindAFencedRelease`
- test: `TestRelease_ADeltaWaitingBehindAFencedRelease` · pkg `shingocore/service` · run `-run '^TestRelease_ADeltaWaitingBehindAFencedRelease$'` · `shingo-core/service/lane_h_lift_pins_test.go:101` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the delta's half goes; the fence's half is `TestRelease_AFencedReleaseBumpsNothingAndMovesTheCursor` (same file); its gate-skips.txt line (B18) goes
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it; scripts/gate-skips.txt drops its line
- verified at: the commit that adds this row

### STALE — `TestRelease_FencedReleaseSkipsALatePreReleaseDelta`
- test: `TestRelease_FencedReleaseSkipsALatePreReleaseDelta` · pkg `shingocore/service` · run `-run '^TestRelease_FencedReleaseSkipsALatePreReleaseDelta$'` · `shingo-core/service/lane_h_lift_pins_test.go:44` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the delta's half goes; the fence's half (no bump, the station's cursor moved to the fence) is `TestRelease_AFencedReleaseBumpsNothingAndMovesTheCursor` (same file)
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestSystemUOPForPayload_StagedCarrierTakesAcceptedDeltas`
- test: `TestSystemUOPForPayload_StagedCarrierTakesAcceptedDeltas` · pkg `shingocore/service` · run `-run '^TestSystemUOPForPayload_StagedCarrierTakesAcceptedDeltas$'` · `shingo-core/service/inventory_staged_bin_onhand_test.go:70` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): renamed `TestSystemUOPForPayload_StagedCarrierTakesItsStrokes` (same file): the staged carrier's count taken from ten draws counted from the log, 140 on hand
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestCycleOpMatchesTheApplier`
- test: `TestCycleOpMatchesTheApplier` · pkg `shingocore/store/audit` · run `-run '^TestCycleOpMatchesTheApplier$'` · `shingo-core/store/audit/cycle_time_test.go:38` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a source pin on uop/applier.go's ledger INSERT literal, which is gone; cycle time reads stationlog.DrawsSQL (`TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip`, `TestCycleTime_PinACycleIsTheSendingStations`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: shingo-core/store/audit/cycle_time.go drops its PIN line
- verified at: the commit that adds this row

### DEAD — `TestCycleSurfaceAwaitsTheNodeRegrain`
- test: `TestCycleSurfaceAwaitsTheNodeRegrain` · pkg `shingocore/store/audit` · run `-run '^TestCycleSurfaceAwaitsTheNodeRegrain$'` · `shingo-core/store/audit/cycle_time_test.go:58` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a source pin on uop/applier.go's ledger INSERT columns, which are gone; cycle time reads stationlog.DrawsSQL
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: shingo-core/store/audit/cycle_time.go drops its PIN line
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_APullPartsClearBelowZeroIsAnOverpack`
- test: `TestApplyBinUOPDelta_APullPartsClearBelowZeroIsAnOverpack` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_APullPartsClearBelowZeroIsAnOverpack$'` · `shingo-core/uop/applier_test.go:399` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a capture below zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_CaptureReductionFromOneToZeroBoundary`
- test: `TestApplyBinUOPDelta_CaptureReductionFromOneToZeroBoundary` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionFromOneToZeroBoundary$'` · `shingo-core/uop/applier_test.go:517` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a capture to zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_CaptureReductionLargerNegativeFiresClear`
- test: `TestApplyBinUOPDelta_CaptureReductionLargerNegativeFiresClear` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionLargerNegativeFiresClear$'` · `shingo-core/uop/applier_test.go:456` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a capture below zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_CaptureReductionOverpackToNegativeFiresClear`
- test: `TestApplyBinUOPDelta_CaptureReductionOverpackToNegativeFiresClear` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionOverpackToNegativeFiresClear$'` · `shingo-core/uop/applier_test.go:342` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a capture below zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplyBinUOPDelta_CaptureReductionReplayShortCircuits`
- test: `TestApplyBinUOPDelta_CaptureReductionReplayShortCircuits` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionReplayShortCircuits$'` · `shingo-core/uop/applier_test.go:539` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_CaptureReductionToZeroFiresClearForReuse`
- test: `TestApplyBinUOPDelta_CaptureReductionToZeroFiresClearForReuse` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionToZeroFiresClearForReuse$'` · `shingo-core/uop/applier_test.go:256` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a capture to zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: shingo-edge/engine/operator_release_uop_test.go names `TestCountFromLog_EachEffectWritesTheApplierRows`
- verified at: the commit that adds this row

### DEAD — `TestApplyBinUOPDelta_CaptureReductionZeroOnEmptyBinIsIdempotent`
- test: `TestApplyBinUOPDelta_CaptureReductionZeroOnEmptyBinIsIdempotent` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_CaptureReductionZeroOnEmptyBinIsIdempotent$'` · `shingo-core/uop/applier_test.go:576` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a capture of nothing from an empty bin; the log counts no change for it, so no effect runs
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplyBinUOPDelta_ConsumeMismatchStillRejectsButLoudly`
- test: `TestApplyBinUOPDelta_ConsumeMismatchStillRejectsButLoudly` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_ConsumeMismatchStillRejectsButLoudly$'` · `shingo-core/uop/applier_test.go:736` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the refusal of a delta naming another part; on the log the stroke rule decides a wrong part at the Edge (protocol.Stroke, StrokeWrongPart)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_ConsumeTickNeverBindsBlankBin`
- test: `TestApplyBinUOPDelta_ConsumeTickNeverBindsBlankBin` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_ConsumeTickNeverBindsBlankBin$'` · `shingo-core/uop/applier_test.go:790` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a consume stroke onto a blank cart"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_ConsumeTickThenCaptureReductionClears`
- test: `TestApplyBinUOPDelta_ConsumeTickThenCaptureReductionClears` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_ConsumeTickThenCaptureReductionClears$'` · `shingo-core/uop/applier_test.go:480` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a consume, then a capture to zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_ConsumeTickToZeroDoesNotFireClearForReuse`
- test: `TestApplyBinUOPDelta_ConsumeTickToZeroDoesNotFireClearForReuse` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_ConsumeTickToZeroDoesNotFireClearForReuse$'` · `shingo-core/uop/applier_test.go:301` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a consume stroke to zero"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestApplyBinUOPDelta_FirstDeltaBindWritesTheManifest`
- test: `TestApplyBinUOPDelta_FirstDeltaBindWritesTheManifest` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_FirstDeltaBindWritesTheManifest$'` · `shingo-core/uop/produce_bind_manifest_docker_test.go:72` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): renamed `TestCountFromLog_AFirstBindWritesTheManifest` (same file), the bind's manifest written for a stroke counted from the log
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_FirstDeltaBindsBlankProduceBin`
- test: `TestApplyBinUOPDelta_FirstDeltaBindsBlankProduceBin` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_FirstDeltaBindsBlankProduceBin$'` · `shingo-core/uop/applier_test.go:608` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a bind at zero onto a blank cart"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_FirstDeltaRebindsStaleLabelAtZero`
- test: `TestApplyBinUOPDelta_FirstDeltaRebindsStaleLabelAtZero` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_FirstDeltaRebindsStaleLabelAtZero$'` · `shingo-core/uop/applier_test.go:649` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a bind at zero over a stale label"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplyBinUOPDelta_NoNodeStampsNull`
- test: `TestApplyBinUOPDelta_NoNodeStampsNull` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_NoNodeStampsNull$'` · `shingo-core/uop/applier_test.go:994` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the node stamp of the ledger's stroke row; a log stroke writes no ledger row and the timeline places it by its verdict's node (`TestCartRows_TheSameRowsBeforeAndAfterTheFlip`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### FOLD — `TestApplyBinUOPDelta_ProduceRebindWithInventoryKeepsCounting`
- test: `TestApplyBinUOPDelta_ProduceRebindWithInventoryKeepsCounting` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_ProduceRebindWithInventoryKeepsCounting$'` · `shingo-core/uop/applier_test.go:681` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): its effect is run by CountedTx for a stroke counted from the log; folded into its case of `TestCountFromLog_EachEffectWritesTheApplierRows` (shingo-core/uop/applier_test.go), whose want is the applier's rows for the case, read from the applier at 81117af56: case "a rebind with parts aboard"
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestApplyBinUOPDelta_RebindWithInventoryWritesTheManifest`
- test: `TestApplyBinUOPDelta_RebindWithInventoryWritesTheManifest` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_RebindWithInventoryWritesTheManifest$'` · `shingo-core/uop/produce_bind_manifest_docker_test.go:93` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1): renamed `TestCountFromLog_ARebindWithPartsAboardWritesTheManifest` (same file), on the log
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestApplyBinUOPDelta_StampsTheBinsNodeOnTheLedgerRow`
- test: `TestApplyBinUOPDelta_StampsTheBinsNodeOnTheLedgerRow` · pkg `shingocore/uop` · run `-run '^TestApplyBinUOPDelta_StampsTheBinsNodeOnTheLedgerRow$'` · `shingo-core/uop/applier_test.go:963` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the node stamp of the ledger's stroke row; a log stroke writes no ledger row and the timeline places it by its verdict's node (`TestCartRows_TheSameRowsBeforeAndAfterTheFlip`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestExceptionLedger_PayloadMismatchDropWritesException`
- test: `TestExceptionLedger_PayloadMismatchDropWritesException` · pkg `shingocore/uop` · run `-run '^TestExceptionLedger_PayloadMismatchDropWritesException$'` · `shingo-core/uop/applier_exception_test.go:108` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the payload_mismatch exception of a refused delta; the kind stays for its rows on disk
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestExceptionLedger_StaleEpochDropWritesException`
- test: `TestExceptionLedger_StaleEpochDropWritesException` · pkg `shingocore/uop` · run `-run '^TestExceptionLedger_StaleEpochDropWritesException$'` · `shingo-core/uop/applier_exception_test.go:82` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the stale_epoch exception of a dropped delta; the kind stays for its rows on disk
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_AppliedDeltaRecordsItsEpoch`
- test: `TestInventoryDelta_AppliedDeltaRecordsItsEpoch` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_AppliedDeltaRecordsItsEpoch$'` · `shingo-core/uop/applier_test.go:919` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_AppliesToAuthoritative`
- test: `TestInventoryDelta_BinUOPDelta_AppliesToAuthoritative` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_AppliesToAuthoritative$'` · `shingo-core/uop/applier_test.go:56` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_BootstrapEpochZeroApplies`
- test: `TestInventoryDelta_BinUOPDelta_BootstrapEpochZeroApplies` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_BootstrapEpochZeroApplies$'` · `shingo-core/uop/applier_test.go:166` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_DedupesReplay`
- test: `TestInventoryDelta_BinUOPDelta_DedupesReplay` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_DedupesReplay$'` · `shingo-core/uop/applier_test.go:89` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_OutOfOrderRejectsLowerSeq`
- test: `TestInventoryDelta_BinUOPDelta_OutOfOrderRejectsLowerSeq` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_OutOfOrderRejectsLowerSeq$'` · `shingo-core/uop/applier_test.go:188` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_RejectsMismatchedPayload`
- test: `TestInventoryDelta_BinUOPDelta_RejectsMismatchedPayload` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_RejectsMismatchedPayload$'` · `shingo-core/uop/applier_test.go:213` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the payload-mismatch refusal
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: shingo-edge/engine/wiring_release_test.go drops its name
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_RejectsUnknownBin`
- test: `TestInventoryDelta_BinUOPDelta_RejectsUnknownBin` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_RejectsUnknownBin$'` · `shingo-core/uop/applier_test.go:236` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_BinUOPDelta_StaleEpochDroppedAndAudited`
- test: `TestInventoryDelta_BinUOPDelta_StaleEpochDroppedAndAudited` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_BinUOPDelta_StaleEpochDroppedAndAudited$'` · `shingo-core/uop/applier_test.go:121` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the stale-epoch drop and its observation row
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestInventoryDelta_C6_AnomalyObservability`
- test: `TestInventoryDelta_C6_AnomalyObservability` · pkg `shingocore/uop` · run `-run '^TestInventoryDelta_C6_AnomalyObservability$'` · `shingo-core/uop/applier_test.go:816` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the drop counters and anomaly stamp of a refused delta (droppedStaleEpoch, droppedPayloadMismatch, item 4)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestPinH_EpochRefreshInAGroupGoesOnlyWhereAStationPublishesTheChild`
- test: `TestPinH_EpochRefreshInAGroupGoesOnlyWhereAStationPublishesTheChild` · pkg `shingocore/uop` · run `-run '^TestPinH_EpochRefreshInAGroupGoesOnlyWhereAStationPublishesTheChild$'` · `shingo-core/uop/epoch_refresh_addressing_pin_test.go:107` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: shingo-core/store/internal/helpers/place_bin.go drops the PIN line naming it
- verified at: the commit that adds this row

### DEAD — `TestPinH_EpochRefreshIsAddressedToTheDroppingStation`
- test: `TestPinH_EpochRefreshIsAddressedToTheDroppingStation` · pkg `shingocore/uop` · run `-run '^TestPinH_EpochRefreshIsAddressedToTheDroppingStation$'` · `shingo-core/uop/epoch_refresh_addressing_pin_test.go:83` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestPinH_EpochRefreshIsNotSentForABinAtStorage`
- test: `TestPinH_EpochRefreshIsNotSentForABinAtStorage` · pkg `shingocore/uop` · run `-run '^TestPinH_EpochRefreshIsNotSentForABinAtStorage$'` · `shingo-core/uop/epoch_refresh_addressing_pin_test.go:67` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestQuietPlant_TheDropAnswers`
- test: `TestQuietPlant_TheDropAnswers` · pkg `shingocore/uop` · run `-run '^TestQuietPlant_TheDropAnswers$'` · `shingo-core/uop/epoch_repair_test.go:63` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: protocol/payloads.go BinEpochRefresh names `TestBinCountDoor_Arms`
- verified at: the commit that adds this row

### DEAD — `TestQuietPlant_TheRepairDoesNotStorm`
- test: `TestQuietPlant_TheRepairDoesNotStorm` · pkg `shingocore/uop` · run `-run '^TestQuietPlant_TheRepairDoesNotStorm$'` · `shingo-core/uop/epoch_repair_test.go:119` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestQuietPlant_TheRepairIsResentAfterTheWindow`
- test: `TestQuietPlant_TheRepairIsResentAfterTheWindow` · pkg `shingocore/uop` · run `-run '^TestQuietPlant_TheRepairIsResentAfterTheWindow$'` · `shingo-core/uop/epoch_repair_test.go:194` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRedelivery_CaptureToZeroRedeliveredIsADuplicate`
- test: `TestRedelivery_CaptureToZeroRedeliveredIsADuplicate` · pkg `shingocore/uop` · run `-run '^TestRedelivery_CaptureToZeroRedeliveredIsADuplicate$'` · `shingo-core/uop/redelivery_test.go:39` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRedelivery_NeverAppliedOldEpochIsStillStaleDropped`
- test: `TestRedelivery_NeverAppliedOldEpochIsStillStaleDropped` · pkg `shingocore/uop` · run `-run '^TestRedelivery_NeverAppliedOldEpochIsStillStaleDropped$'` · `shingo-core/uop/redelivery_test.go:77` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRepairIsOncePerGenerationPerMinute`
- test: `TestRepairIsOncePerGenerationPerMinute` · pkg `shingocore/uop` · run `-run '^TestRepairIsOncePerGenerationPerMinute$'` · `shingo-core/uop/repair_window_test.go:30` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRepairMapIsBounded`
- test: `TestRepairMapIsBounded` · pkg `shingocore/uop` · run `-run '^TestRepairMapIsBounded$'` · `shingo-core/uop/repair_window_test.go:61` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`); its lock-order entry (lockorder.UOPRepaired) goes with it
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRepairNotSentForACarrierAtNoNode`
- test: `TestRepairNotSentForACarrierAtNoNode` · pkg `shingocore/uop` · run `-run '^TestRepairNotSentForACarrierAtNoNode$'` · `shingo-core/uop/epoch_repair_test.go:163` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): repairEpoch's epoch refresh answering a stale drop; Core sends no SubjectBinEpochRefresh since, and a door's refusal carries the refresh as its body (`TestBinCountDoor_Arms`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_AbsentRowAppliesTheNet`
- test: `TestRunningNet_AbsentRowAppliesTheNet` · pkg `shingocore/uop` · run `-run '^TestRunningNet_AbsentRowAppliesTheNet$'` · `shingo-core/uop/running_net_heal_test.go:155` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_BinDeltaCursor`
- test: `TestRunningNet_BinDeltaCursor` · pkg `shingocore/uop` · run `-run '^TestRunningNet_BinDeltaCursor$'` · `shingo-core/uop/running_net_heal_test.go:222` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): inventory.BinDeltaCursor, which had no production caller (CS9 census item 2), deleted with its pin
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestRunningNet_CoreStatementsPerDelta`
- test: `TestRunningNet_CoreStatementsPerDelta` · pkg `shingocore/uop` · run `-run '^TestRunningNet_CoreStatementsPerDelta$'` · `shingo-core/uop/running_net_test.go:255` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the bin half's statement count goes; the pile level's half moves to `TestBucketLevel_CoreStatementsPerLevel` (bucket_level_test.go), the same count (wantBucketLevelStatements)
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: the PIN lines naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_DeadLetteredMiddleHealsOnTheNext`
- test: `TestRunningNet_DeadLetteredMiddleHealsOnTheNext` · pkg `shingocore/uop` · run `-run '^TestRunningNet_DeadLetteredMiddleHealsOnTheNext$'` · `shingo-core/uop/running_net_heal_test.go:94` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`); a pile level's lost middle is `TestBucketLevel_LostMiddleLevelCostsNothing`
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_DuplicateIsANoOp`
- test: `TestRunningNet_DuplicateIsANoOp` · pkg `shingocore/uop` · run `-run '^TestRunningNet_DuplicateIsANoOp$'` · `shingo-core/uop/running_net_heal_test.go:63` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: shingo-core/domain/cycle_time.go names `TestApplyPage_ARepeatedPageIsANoOp` alone
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_NilNetAppliesTheDeltaAndLeavesNoAnchor`
- test: `TestRunningNet_NilNetAppliesTheDeltaAndLeavesNoAnchor` · pkg `shingocore/uop` · run `-run '^TestRunningNet_NilNetAppliesTheDeltaAndLeavesNoAnchor$'` · `shingo-core/uop/running_net_heal_test.go:170` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_NullAnchorAppliesDeltaThenNet`
- test: `TestRunningNet_NullAnchorAppliesDeltaThenNet` · pkg `shingocore/uop` · run `-run '^TestRunningNet_NullAnchorAppliesDeltaThenNet$'` · `shingo-core/uop/running_net_heal_test.go:128` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_P0a_RequeueAfterLaterSeqIsHarmless`
- test: `TestRunningNet_P0a_RequeueAfterLaterSeqIsHarmless` · pkg `shingocore/uop` · run `-run '^TestRunningNet_P0a_RequeueAfterLaterSeqIsHarmless$'` · `shingo-core/uop/running_net_test.go:83` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_P0b_ReorderAppliesTheTotal`
- test: `TestRunningNet_P0b_ReorderAppliesTheTotal` · pkg `shingocore/uop` · run `-run '^TestRunningNet_P0b_ReorderAppliesTheTotal$'` · `shingo-core/uop/running_net_test.go:118` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_P0d_RestoreIsDetectedAndBumps`
- test: `TestRunningNet_P0d_RestoreIsDetectedAndBumps` · pkg `shingocore/uop` · run `-run '^TestRunningNet_P0d_RestoreIsDetectedAndBumps$'` · `shingo-core/uop/running_net_test.go:159` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a restored Edge's bin stream detected and bumped (recordEdgeRollback, RebaseAfterEdgeRollbackTx); a restored Edge on the log re-keys its era (`TestScenario_StationLog_ARestoredEdgeRekeysAndShips`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### STALE — `TestRunningNet_P0g_TwoEdgeStreamsOnOneCoreBucketKey`
- test: `TestRunningNet_P0g_TwoEdgeStreamsOnOneCoreBucketKey` · pkg `shingocore/uop` · run `-run '^TestRunningNet_P0g_TwoEdgeStreamsOnOneCoreBucketKey$'` · `shingo-core/uop/running_net_test.go:213` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: the pile level's half of a running-net file deleted under CS9 (K12 X1 item 1): moved to bucket_level_test.go as `TestBucketLevel_TwoEdgeStreamsOnOneCoreName`, unchanged
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRunningNet_RefusedLabelThenAcceptedLabelLandsBoth`
- test: `TestRunningNet_RefusedLabelThenAcceptedLabelLandsBoth` · pkg `shingocore/uop` · run `-run '^TestRunningNet_RefusedLabelThenAcceptedLabelLandsBoth$'` · `shingo-core/uop/running_net_heal_test.go:197` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the running net and the per-scope seq of a bin delta, which a log station never sends; a stroke is a row of its station's log, counted once (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestS1bTail_FlushBeforeIngestDropsNothing`
- test: `TestS1bTail_FlushBeforeIngestDropsNothing` · pkg `shingocore/uop` · run `-run '^TestS1bTail_FlushBeforeIngestDropsNothing$'` · `shingo-core/uop/produce_ingest_tail_docker_test.go:31` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the order of an old Edge's last flush window and its produce ingest at Core; a log station sends no window
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestDeclaration_ACaptureClearWaitsForTheStationBeforeItHoldsTheCart`
- test: `TestDeclaration_ACaptureClearWaitsForTheStationBeforeItHoldsTheCart` · pkg `shingocore/uop` · run `-run '^TestDeclaration_ACaptureClearWaitsForTheStationBeforeItHoldsTheCart$'` · `shingo-core/uop/applier_test.go:401` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): a capture clear made by the applier, waiting for the station's page apply; on the log the clear runs inside the page's own transaction (CountedTx), which holds the station's applied row. Added after e5a7b37b, so the ledger check does not require this row
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestDeclaration_AnEdgeRollbackWaitsForTheStationBeforeItHoldsTheCart`
- test: `TestDeclaration_AnEdgeRollbackWaitsForTheStationBeforeItHoldsTheCart` · pkg `shingocore/uop` · run `-run '^TestDeclaration_AnEdgeRollbackWaitsForTheStationBeforeItHoldsTheCart$'` · `shingo-core/uop/applier_test.go:427` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the edge_rollback rebase (RebaseAfterEdgeRollbackTx, deleted: its only caller was the applier). Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestDeclaration_AnEdgeRollbackIsJudgedAgainOnceItHoldsTheStation`
- test: `TestDeclaration_AnEdgeRollbackIsJudgedAgainOnceItHoldsTheStation` · pkg `shingocore/uop` · run `-run '^TestDeclaration_AnEdgeRollbackIsJudgedAgainOnceItHoldsTheStation$'` · `shingo-core/uop/applier_test.go:467` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the edge_rollback rebase (RebaseAfterEdgeRollbackTx, deleted). Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRedelivery_AnOldEdgesResentDeltasAreCopiedOnce`
- test: `TestRedelivery_AnOldEdgesResentDeltasAreCopiedOnce` · pkg `shingocore/uop` · run `-run '^TestRedelivery_AnOldEdgesResentDeltasAreCopiedOnce$'` · `shingo-core/uop/redelivery_test.go:107` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the delta applier's bin path, deleted under CS9 (K12 X1 item 1; CS9 Part 4: "Core's TestRunningNet_* and the applier's bin-path pins go with the code"): the dual write's draws half (store.WithDrawCopiedSQL, CopyDrawToHistory, helpers.HistoryDrawsSQL), deleted; the draws history's rows on disk are read by stationlog.DrawsSQL, and tests seed them with testdb.CopyDrawToHistory. Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTick_ProjectsEveryColumn`
- test: `TestProductionTick_ProjectsEveryColumn` · pkg `shingocore/messaging` · run `-run '^TestProductionTick_ProjectsEveryColumn$'` · `shingo-core/messaging/production_tick_docker_test.go:107` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned a tick's projection into cell_part_events column by column, a table nothing writes now (v209 drops it)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTick_ReusedIDAfterRestore`
- test: `TestProductionTick_ReusedIDAfterRestore` · pkg `shingocore/messaging` · run `-run '^TestProductionTick_ReusedIDAfterRestore$'` · `shingo-core/messaging/production_tick_docker_test.go:186` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned cell_part_events' dedup key for a restored Edge's reused id; a restored Edge on the log re-keys its era (`TestScenario_StationLog_ARestoredEdgeRekeysAndShips`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTick_SameIDTwoStationsIsTwoRows`
- test: `TestProductionTick_SameIDTwoStationsIsTwoRows` · pkg `shingocore/messaging` · run `-run '^TestProductionTick_SameIDTwoStationsIsTwoRows$'` · `shingo-core/messaging/production_tick_docker_test.go:164` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned cell_part_events' dedup key across stations; the copy is keyed (station, era, id)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTick_SameTickTwiceIsOneRow`
- test: `TestProductionTick_SameTickTwiceIsOneRow` · pkg `shingocore/messaging` · run `-run '^TestProductionTick_SameTickTwiceIsOneRow$'` · `shingo-core/messaging/production_tick_docker_test.go:144` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned cell_part_events' dedup of a re-sent tick; a repeated log page writes nothing (`TestApplyPage_ARepeatedPageIsANoOp`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTicks_BadRowDoesNotSinkThePage`
- test: `TestProductionTicks_BadRowDoesNotSinkThePage` · pkg `shingocore/messaging` · run `-run '^TestProductionTicks_BadRowDoesNotSinkThePage$'` · `shingo-core/messaging/production_ticks_docker_test.go:129` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned the row-by-row retry of a refused tick page and its edge_registry.tick_rejected count (AddTickRejected, deleted; the column goes in v209, D28); a bad log row is set aside (`TestScenario_StationLog_ABadRowIsSetAsideAndTheRestGoOn`)
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTicks_BatchProjectsSynchronously`
- test: `TestProductionTicks_BatchProjectsSynchronously` · pkg `shingocore/messaging` · run `-run '^TestProductionTicks_BatchProjectsSynchronously$'` · `shingo-core/messaging/production_ticks_docker_test.go:28` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned the synchronous projection and its emits
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTicks_OneStatementPerMessage`
- test: `TestProductionTicks_OneStatementPerMessage` · pkg `shingocore/messaging` · run `-run '^TestProductionTicks_OneStatementPerMessage$'` · `shingo-core/messaging/production_ticks_docker_test.go:69` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned the projection's one statement per message
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestCellPulse_OneReadingPulsesTheCellsOnce`
- test: `TestCellPulse_OneReadingPulsesTheCellsOnce` · pkg `shingocore/messaging` · run `-run '^TestCellPulse_OneReadingPulsesTheCellsOnce$'` · `shingo-core/messaging/log_page_docker_test.go:498` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned one pulse a reading when a log Edge sent it both ways; with one way left, `TestHandleLogPage_AStoredTickPulsesTheCells` holds the pulse. Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestDualWrite_MatchesWhatV200Copies`
- test: `TestDualWrite_MatchesWhatV200Copies` · pkg `shingocore/store` · run `-run '^TestDualWrite_MatchesWhatV200Copies$'` · `shingo-core/store/migrations_docker_test.go:1027` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned the dual write's readings half (helpers.HistoryReadingsSQL, deleted) against v200's copy; v200's copy keeps `TestV200_CopiesTheLastNinetyDaysOnceAndDownRemovesThem`. Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestProductionTicks_AnOldEdgesResentMinuteIsCopiedOnce`
- test: `TestProductionTicks_AnOldEdgesResentMinuteIsCopiedOnce` · pkg `shingocore/messaging` · run `-run '^TestProductionTicks_AnOldEdgesResentMinuteIsCopiedOnce$'` · `shingo-core/messaging/production_ticks_docker_test.go:164` @ `81117af56` · tags `docker`
- code: DEAD
- assertion map: the production.ticks handler, deleted under CS9 (K12 X1 item 1: "the production.ticks handler"): a log station's readings reach Core on its log pages, stored in Core's copy and pulsed once (`TestHandleLogPage_AStoredTickPulsesTheCells`); the cells pages read the copy (`TestListEvents_ReadsTheCopyAsTheTicks`). Core routes the subject to a no-op until k12x2 removes it. This pinned the dual write's copy of a re-sent minute into the readings history. Added after e5a7b37b
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestEdgeHeartbeat_RecordsTickLag`
- test: `TestEdgeHeartbeat_RecordsTickLag` · pkg `shingocore/messaging` · run `-run '^TestEdgeHeartbeat_RecordsTickLag$'` · `shingo-core/messaging/production_ticks_docker_test.go:96` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: D28 (K12 X1 item 3; owner, CS27: "remove them (this is the ask)"): registry.UpdateHeartbeat's tick columns (tick_pending, tick_oldest_unsent_age_ms, tick_reported_at) had no reader but /api/edges JSON, which no JS reads; the write is deleted and v209 drops the columns. The heartbeat's registry write keeps `TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing` and the feed pin's status, zone and stamp
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestHoldDropped_IncompleteMessageIsStillWritten`
- test: `TestHoldDropped_IncompleteMessageIsStillWritten` · pkg `shingocore/messaging` · run `-run '^TestHoldDropped_IncompleteMessageIsStillWritten$'` · `shingo-core/messaging/hold_dropped_handler_test.go:109` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: D28 (K12 X1 item 3; owner, CS27: "remove them (this is the ask)"): Core's hold-dropped handler and audit.AppendHoldDropped are deleted: nothing read the bin_uop_exception hold_dropped rows (k12hist, item 4). Core routes the subject to a no-op until k12x2 removes it
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestHoldDropped_WritesOneRowWithNoBin`
- test: `TestHoldDropped_WritesOneRowWithNoBin` · pkg `shingocore/messaging` · run `-run '^TestHoldDropped_WritesOneRowWithNoBin$'` · `shingo-core/messaging/hold_dropped_handler_test.go:32` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: D28 (K12 X1 item 3; owner, CS27: "remove them (this is the ask)"): Core's hold-dropped handler and audit.AppendHoldDropped are deleted: nothing read the bin_uop_exception hold_dropped rows (k12hist, item 4). Core routes the subject to a no-op until k12x2 removes it
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: any PIN line naming it sat on the deleted code and went with it
- verified at: the commit that adds this row

### DEAD — `TestRollupBinUOPDeltaDay_AggregatesAtTheReviewedGrain`
- test: `TestRollupBinUOPDeltaDay_AggregatesAtTheReviewedGrain` · pkg `shingocore/store/audit` · run `-run '^TestRollupBinUOPDeltaDay_AggregatesAtTheReviewedGrain$'` · `shingo-core/store/audit/bin_uop_purge_test.go:127` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: v209 drops bin_uop_delta_daily with its roll-up (K12 X1 item 2: "drop bin_uop_delta_daily with its roll-up call"): nothing read the table; audit.RollupBinUOPDeltaDay, its store wrapper and the daily pass's call are deleted. TestV209_UpAndDown pins the drop and the down step's empty table. This pin held the roll-up's grain
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: none; the PIN lines sat on the deleted code
- verified at: the commit that adds this row

### DEAD — `TestRollupBinUOPDeltaDay_IsIdempotentPerDay`
- test: `TestRollupBinUOPDeltaDay_IsIdempotentPerDay` · pkg `shingocore/store/audit` · run `-run '^TestRollupBinUOPDeltaDay_IsIdempotentPerDay$'` · `shingo-core/store/audit/bin_uop_purge_test.go:218` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: v209 drops bin_uop_delta_daily with its roll-up (K12 X1 item 2: "drop bin_uop_delta_daily with its roll-up call"): nothing read the table; audit.RollupBinUOPDeltaDay, its store wrapper and the daily pass's call are deleted. TestV209_UpAndDown pins the drop and the down step's empty table. This pin held the roll-up's per-day idempotency
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: none; the PIN lines sat on the deleted code
- verified at: the commit that adds this row

### DEAD — `TestRollupBinUOPDeltaDay_TheEpochCarriesAcrossDays`
- test: `TestRollupBinUOPDeltaDay_TheEpochCarriesAcrossDays` · pkg `shingocore/store/audit` · run `-run '^TestRollupBinUOPDeltaDay_TheEpochCarriesAcrossDays$'` · `shingo-core/store/audit/bin_uop_purge_test.go:175` @ `e5a7b37b` · tags `docker`
- code: DEAD
- assertion map: v209 drops bin_uop_delta_daily with its roll-up (K12 X1 item 2: "drop bin_uop_delta_daily with its roll-up call"): nothing read the table; audit.RollupBinUOPDeltaDay, its store wrapper and the daily pass's call are deleted. TestV209_UpAndDown pins the drop and the down step's empty table. This pin held the roll-up's epoch window
- mutation:
- coverage Δ: none - the code is gone
- citations rewritten: none; the PIN lines sat on the deleted code
- verified at: the commit that adds this row

### FOLD — `TestCoverage_HeartbeatStore`
- test: `TestCoverage_HeartbeatStore` · pkg `shingocore/store/heartbeat` · run `-run '^TestCoverage_HeartbeatStore$'` · `shingo-core/store/heartbeat/store_docker_test.go:18` @ `e5a7b37b` · tags `docker`
- code: FOLD
- assertion map: v209 drops cell_part_events with its partitions and upkeep (K12 X1 item 2: "drop cell_part_events with its partitions and upkeep"): heartbeat.EnsurePartitions and DropOldPartitions, their store wrappers and the daily pass's calls are deleted, so the partition half is DEAD. Its other half, ListEvents' ascending read, is held by `TestListEvents_ReadsTheCopyAsTheTicks` (its reflect.DeepEqual against ticksIn, sorted by time, over 12 ticks)
- mutation:
- coverage Δ: not measured for this row
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestHoldDroppedEnvelope_IsAnOutboxRowForCore`
- test: `TestHoldDroppedEnvelope_IsAnOutboxRowForCore` · pkg `shingoedge/orders` · run `-run '^TestHoldDroppedEnvelope_IsAnOutboxRowForCore$'` · `shingo-edge/orders/manager_test.go:242` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the Edge's hold_dropped message goes with its sender (D28, owner, CS27: "remove them"): orders.Manager.HoldDroppedEnvelope is gone, and each drop is a hold_dropped row of the station log, pinned through the engine's drop pins (`holdDropsAfter`, the rule pin's `dropsSince`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_OneMessagePerPass`
- test: `TestTickShipper_OneMessagePerPass` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_OneMessagePerPass$'` · `shingo-edge/messaging/tick_shipper_test.go:108` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_CursorMovesOnlyOnSuccess`
- test: `TestTickShipper_CursorMovesOnlyOnSuccess` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_CursorMovesOnlyOnSuccess$'` · `shingo-edge/messaging/tick_shipper_test.go:155` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_PagesUntilCaughtUp`
- test: `TestTickShipper_PagesUntilCaughtUp` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_PagesUntilCaughtUp$'` · `shingo-edge/messaging/tick_shipper_test.go:186` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_StatementBudget`
- test: `TestTickShipper_StatementBudget` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_StatementBudget$'` · `shingo-edge/messaging/tick_shipper_test.go:213` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_FirstBootStartsAfterTheOutboxEra`
- test: `TestTickShipper_FirstBootStartsAfterTheOutboxEra` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_FirstBootStartsAfterTheOutboxEra$'` · `shingo-edge/messaging/tick_shipper_test.go:250` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTickShipper_StopPersistsAndExits`
- test: `TestTickShipper_StopPersistsAndExits` · pkg `shingoedge/messaging` · run `-run '^TestTickShipper_StopPersistsAndExits$'` · `shingo-edge/messaging/tick_shipper_test.go:286` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the production tick shipper goes (K12, CS9: the old stream is deleted in this release; brief K12 X2: `TickShipper` goes): no production caller started it since the flip, and the readings it shipped go to Core as the station log's pages (logship)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTick_NotifiesOncePerShippablePass`
- test: `TestProductionTick_NotifiesOncePerShippablePass` · pkg `shingoedge/plc` · run `-run '^TestProductionTick_NotifiesOncePerShippablePass$'` · `shingo-edge/plc/production_tick_notify_test.go:12` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the poll pass's ring to the tick shipper goes with the shipper (K12, CS9; brief K12 X2: `TickShipper` goes): nothing set the ring since the flip (Engine.SetProductionTickNotifier had no caller); the station log rings its own shipper on each row (stationlog.Append)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPurgeOldCounterSnapshots_KeepsTheWindowOnly`
- test: `TestPurgeOldCounterSnapshots_KeepsTheWindowOnly` · pkg `shingoedge/store` · run `-run '^TestPurgeOldCounterSnapshots_KeepsTheWindowOnly$'` · `shingo-edge/store/retention_test.go:52` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: counter_snapshots' retention goes with the table (brief K12 X2: `counter_snapshots` goes; the Edge writes no snapshot since the flip, D27 (1)); the retention ticker keeps the station log's purge (logship.Shipper.Purge), and `TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt` now fills and deletes station_log rows
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTakeTicksAfterLift_AProduceHoldCarriesTheClaimsPart`
- test: `TestTakeTicksAfterLift_AProduceHoldCarriesTheClaimsPart` · pkg `shingoedge/engine` · run `-run '^TestTakeTicksAfterLift_AProduceHoldCarriesTheClaimsPart$'` · `shingo-edge/engine/wiring_counter_delta_holdreplay_test.go:997` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the take-back goes with the accumulator's cart half (brief K12 X2 item 6, from the flip's hand-back: "Delete it with the accumulator's cart half (`recordBin`, `takeAfterLift`) if nothing else reaches them"): no window is recorded since the flip, so the in-memory sum is always 0, and its outbox fallback read only the pre-upgrade bin deltas, which v72's cutover row already carries to Core; the pickup now leaves the seat with nothing held (`TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing` keeps the pickup's word)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestThrowAway_AfterLiftTicksPastOnePack`
- test: `TestThrowAway_AfterLiftTicksPastOnePack` · pkg `shingoedge/engine` · run `-run '^TestThrowAway_AfterLiftTicksPastOnePack$'` · `shingo-edge/engine/produce_between_bins_test.go:171` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the take-back goes with the accumulator's cart half (brief K12 X2 item 6, from the flip's hand-back: "Delete it with the accumulator's cart half (`recordBin`, `takeAfterLift`) if nothing else reaches them"): no window is recorded since the flip, so the in-memory sum is always 0, and its outbox fallback read only the pre-upgrade bin deltas, which v72's cutover row already carries to Core; the pickup now leaves the seat with nothing held (`TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing` keeps the pickup's word); the throw-away past one pack keeps its tick-path pins (`TestStrictPack_PastOnePackThrowsThePileAwayAndStops`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestAccumulator_EvictDoesNotLoseRacingDelta`
- test: `TestAccumulator_EvictDoesNotLoseRacingDelta` · pkg `shingoedge/uop` · run `-run '^TestAccumulator_EvictDoesNotLoseRacingDelta$'` · `shingo-edge/uop/accumulator_evict_race_test.go:42` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the pile half's eviction keeps its own retry (bucketLevelEntry.evicted)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestInventoryDeltaReporter_BinAccumulationAndFlush`
- test: `TestInventoryDeltaReporter_BinAccumulationAndFlush` · pkg `shingoedge/uop` · run `-run '^TestInventoryDeltaReporter_BinAccumulationAndFlush$'` · `shingo-edge/uop/accumulator_test.go:46` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the accumulator's send-then-sweep, concurrency and stop-flush pins now mark a pile key (`TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact`, `_ConcurrentRecordsThenFlush`, `_StopFlushesPending`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestInventoryDeltaReporter_ScopeKeysIndependent`
- test: `TestInventoryDeltaReporter_ScopeKeysIndependent` · pkg `shingoedge/uop` · run `-run '^TestInventoryDeltaReporter_ScopeKeysIndependent$'` · `shingo-edge/uop/accumulator_test.go:106` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the accumulator's send-then-sweep, concurrency and stop-flush pins now mark a pile key (`TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact`, `_ConcurrentRecordsThenFlush`, `_StopFlushesPending`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestInventoryDeltaReporter_ZeroDeltaNoFlush`
- test: `TestInventoryDeltaReporter_ZeroDeltaNoFlush` · pkg `shingoedge/uop` · run `-run '^TestInventoryDeltaReporter_ZeroDeltaNoFlush$'` · `shingo-edge/uop/accumulator_test.go:81` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the accumulator's send-then-sweep, concurrency and stop-flush pins now mark a pile key (`TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact`, `_ConcurrentRecordsThenFlush`, `_StopFlushesPending`)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPin_CaptureSurvivesSeveralTicks`
- test: `TestPin_CaptureSurvivesSeveralTicks` · pkg `shingoedge/uop` · run `-run '^TestPin_CaptureSurvivesSeveralTicks$'` · `shingo-edge/uop/capture_reason_pin_test.go:55` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the capture's reduction is the release's capture row in the log, with no window to label
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPin_CaptureThenTickInOneWindowKeepsTheCapture`
- test: `TestPin_CaptureThenTickInOneWindowKeepsTheCapture` · pkg `shingoedge/uop` · run `-run '^TestPin_CaptureThenTickInOneWindowKeepsTheCapture$'` · `shingo-edge/uop/capture_reason_pin_test.go:19` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the capture's reduction is the release's capture row in the log, with no window to label
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestPin_TickThenCaptureInOneWindowKeepsTheCapture`
- test: `TestPin_TickThenCaptureInOneWindowKeepsTheCapture` · pkg `shingoedge/uop` · run `-run '^TestPin_TickThenCaptureInOneWindowKeepsTheCapture$'` · `shingo-edge/uop/capture_reason_pin_test.go:34` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; the capture's reduction is the release's capture row in the log, with no window to label
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestRunningNet_AllocateSeqIsOneStatement`
- test: `TestRunningNet_AllocateSeqIsOneStatement` · pkg `shingoedge/uop` · run `-run '^TestRunningNet_AllocateSeqIsOneStatement$'` · `shingo-edge/uop/running_net_test.go:27` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log; `AllocateInventoryDeltaSeq` goes with it (the bin scopes' rows stay, read by the record-count fence)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestRunningNet_FailedEnqueueDoesNotDoubleTheNet`
- test: `TestRunningNet_FailedEnqueueDoesNotDoubleTheNet` · pkg `shingoedge/uop` · run `-run '^TestRunningNet_FailedEnqueueDoesNotDoubleTheNet$'` · `shingo-edge/uop/running_net_test.go:80` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestRunningNet_FlushStampsTheRunningNet`
- test: `TestRunningNet_FlushStampsTheRunningNet` · pkg `shingoedge/uop` · run `-run '^TestRunningNet_FlushStampsTheRunningNet$'` · `shingo-edge/uop/running_net_test.go:54` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the accumulator's bin half goes (brief K12 X2: "The accumulator's bin half and the take-back"; CS9: the old stream is deleted in this release): `recordBin` has had no production caller since the flip, so no bin window is recorded, flushed or numbered; a stroke reaches Core as its draw row in the station log
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestTakeAfterLift_TheWindowsAfterTheLiftComeOutOfTheBooks`
- test: `TestTakeAfterLift_TheWindowsAfterTheLiftComeOutOfTheBooks` · pkg `shingoedge/uop` · run `-run '^TestTakeAfterLift_TheWindowsAfterTheLiftComeOutOfTheBooks$'` · `shingo-edge/uop/accumulator_test.go:241` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the take-back goes with the accumulator's cart half (brief K12 X2 item 6, from the flip's hand-back: "Delete it with the accumulator's cart half (`recordBin`, `takeAfterLift`) if nothing else reaches them"): no window is recorded since the flip, so the in-memory sum is always 0, and its outbox fallback read only the pre-upgrade bin deltas, which v72's cutover row already carries to Core; the pickup now leaves the seat with nothing held (`TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing` keeps the pickup's word)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestCounterSnapshots_InsertKeepsTheAnomalyAsARecord`
- test: `TestCounterSnapshots_InsertKeepsTheAnomalyAsARecord` · pkg `shingoedge/store` · run `-run '^TestCounterSnapshots_InsertKeepsTheAnomalyAsARecord$'` · `shingo-edge/store/store_test.go:564` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: counter_snapshots goes in Edge migration v73 (brief K12 X2 item 1: "`counter_snapshots`, `production_tick_cursor` and `TickShipper`"; CS9: the old stream is deleted in this release), and `counters.InsertSnapshot`, the test-only door it pinned, goes with the table (brief item 6: "The test-only doors `InsertSnapshot`, `ListOpenCatidHolds` and `HoldCatidDraw` go with their tables"); a counted read's record is its reading row in the station log, whose anomaly `TestCountedReads_TheLastCountIsTheSnapshotsOnOneInput`'s input carries
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestReleaseCountWithCursor_WritesTheCountAndReadsTheCursorInOneStatement`
- test: `TestReleaseCountWithCursor_WritesTheCountAndReadsTheCursorInOneStatement` · pkg `shingoedge/store` · run `-run '^TestReleaseCount_WritesTheDeclaredCount$'` · `shingo-edge/store/count_fence_test.go:17` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: renamed `TestReleaseCount_WritesTheDeclaredCount`. The release's statement no longer reads the cart's stream position (next_seq and net of its bin scope; no caller used them since the flip) and no longer writes `released_bin_id`, `released_count` and `released_at`, which v73 drops (brief K12 X2 item 6: "Delete the three SET lines in `releaseCountWithCursor` with them, and flip the pins the flip named"; the flip's hand-back: the `released_*` columns and `released_empty` have no reader). The cursor assertions go; the count assertions (7, then 0) stay, and the test now asserts the write leaves every other column of the seat as it was
- mutation: drop the `remaining_uop_cached` SET: "a release of 7: found=true written=25 seat 25"
- coverage Δ: none beyond the deleted statement terms

### DEAD — `TestBinUOPDelta_RoundTrip`
- test: `TestBinUOPDelta_RoundTrip` · pkg `shingo/protocol` · run `-run '^TestBinUOPDelta_RoundTrip$'` · `protocol/inventory_delta_test.go:14` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: protocol.BinUOPDelta leaves protocol with its last sender, the Edge's accumulator bin half (brief K12 X2 item 5: "the old-stream subjects (`production.ticks`, bin-scope `BinUOPDelta`), as far as CS9 deletes them"; CS9: the subject and the type go, the reason constants stay). The reason constants stay (CS9 blocks them), and no wire carries them now; the round trip's check that a reason went on the wire as its constant's string goes with the message
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestRunningNet_WireShape`
- test: `TestRunningNet_WireShape` · pkg `shingo/protocol` · run `-run '^TestRunningNet_WireShape$'` · `protocol/running_net_test.go:30` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the running net was BinUOPDelta.Net, which goes with the type (brief K12 X2 item 5; CS9)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTicks_SubjectIsCoreInboundAndNoExpiry`
- test: `TestProductionTicks_SubjectIsCoreInboundAndNoExpiry` · pkg `shingo/protocol` · run `-run '^TestProductionTicks_SubjectIsCoreInboundAndNoExpiry$'` · `protocol/production_ticks_subject_test.go:11` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: SubjectProductionTicks leaves protocol (brief K12 X2 item 5; CS9 names this file deleted). Core still drops a floor Edge's production.ticks without a word, pinned by `TestSubjectRouter_TheFloorsOldStreamIsDroppedSilently`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestProductionTickFeed_LateDelivery`
- test: `TestProductionTickFeed_LateDelivery` · pkg `shingo/protocol` · run `-run '^TestProductionTickFeed_LateDelivery$'` · `protocol/production_tick_expiry_test.go:51` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: the feed's late delivery goes with the subject (CS9 names this file deleted); its two helpers, `agedEnvelope` and `dispatchedAfter`, move to `expiry_feedspin_test.go`, whose heartbeat pin still calls them
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestHeartbeater_CarriesTickLag`
- test: `TestHeartbeater_CarriesTickLag` · pkg `shingoedge/messaging` · run `-run '^TestHeartbeater_CarriesTickLag$'` · `shingo-edge/messaging/heartbeat_test.go:59` @ `e5a7b37b` · tags `none`
- code: DEAD
- assertion map: EdgeHeartbeat.TickPending and TickOldestUnsentAgeMS leave protocol, and with them Heartbeater.TickLagFn (D28, owner, CS27: "remove them"; brief K12 X2 item 5). Core dropped its columns in v209 (k12x1). The status page keeps the lag (`ProductionTickLag`, `TestStatus_ReportsProductionTickLag`)
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestS1bIngest_OneGenerationBehindAppliesOnlyWhenTheLiftWasTheLastBump`
- test: `TestS1bIngest_OneGenerationBehindAppliesOnlyWhenTheLiftWasTheLastBump` · pkg `shingocore/dispatch` · run `-run '^TestS1bIngest_AnIngestAfterTheLiftAppliesAndOneAGenerationBehindIsRefused$'` · `shingo-core/dispatch/produce_ingest_s1b_docker_test.go:210` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: renamed `TestS1bIngest_AnIngestAfterTheLiftAppliesAndOneAGenerationBehindIsRefused`. A lift ends no generation (DESIGN-counting M14; brief K12, GEN), so the ingest's one-behind allowance (`bins.LiftedAt`) goes: the ingest after the lift and the landing is at the bin's generation and applies (31, confirmed), and one a reset's generation behind is refused, both kept
- mutation: the lift's UPDATE bumps `delta_epoch` again: "an ingest after the lift and the landing: uop=0 confirmed=false, want 31 true"
- coverage Δ: none beyond the deleted allowance

### STALE — `TestLift_AStorageLiftEndsNoGeneration`
- test: `TestLift_AStorageLiftEndsNoGeneration` · pkg `shingocore/service` · run `-run '^TestLift_EndsNoGenerationOffASeatOrStorage$'` · `shingo-core/service/lane_h_lift_pins_test.go:522` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: folded into `TestLift_EndsNoGenerationOffASeatOrStorage`: the storage lift's case is kept (delta_epoch and the pickup's Epoch unchanged, no `lifted` row) beside a seat lift by the station's order and by Core, which no longer end the generation (M14)
- mutation: the lift's UPDATE bumps `delta_epoch`: "BIN-ENG-SEAT: the lift left delta_epoch 1 -> 2 (the pickup carries 2); a lift ends no generation", and the same for BIN-ENG-CORE and BIN-ENG-STOR
- coverage Δ: none beyond the deleted bump

### STALE — `TestLift_OffAGroupsChildEndsTheGenerationOnlyWhereAStationPublishesIt`
- test: `TestLift_OffAGroupsChildEndsTheGenerationOnlyWhereAStationPublishesIt` · pkg `shingocore/service` · run `-run '^TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt$'` · `shingo-core/service/lane_h_lift_pins_test.go:496` @ `e5a7b37b` · tags `docker`
- code: STALE
- assertion map: renamed `TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt`. The seat judgement it pinned through the bump is read through the `lifted` row now (1 at the published child, 0 at the child nobody claims), with delta_epoch unchanged at both and the statement budgets kept
- mutation: the lift's UPDATE bumps `delta_epoch`: "published child syn-seat-lift-W1: the lift moved delta_epoch 1 -> 2; a lift ends no generation"
- coverage Δ: none beyond the deleted bump

### STALE — `TestTheLiftIsTheOneUnannouncedBump`
- test: `TestTheLiftIsTheOneUnannouncedBump` · pkg `shingocore/store/audit` · run `-run '^TestEveryBumpIsBumpEpochRaws$'` · `shingo-core/store/audit/epoch_bump_ops_test.go:194` @ `e5a7b37b` · tags `none`
- code: STALE
- assertion map: renamed `TestEveryBumpIsBumpEpochRaws`. The named exception is gone with the lift's bump, so the table holds one statement, bumpEpochRaw; the scan is unchanged
- mutation: the lift's UPDATE carries `delta_epoch = delta_epoch + 1`: "store/bins/bins.go carries 1 generation bump(s) (delta_epoch=delta_epoch+…), want 0"
- coverage Δ: none - a source scan

### STRENGTHEN — `TestLatestPullsReturnsNewestPerVehicle`
- test: `TestLatestPullsReturnsNewestPerVehicle` · pkg `shingocore/store/deviceconfig` · run `-run '^TestLatestPullsReturnsNewestPerVehicle$'` · `shingo-core/store/deviceconfig/deviceconfig_docker_test.go:23` @ `b7a0a9dc` · tags `docker`
- code: STRENGTHEN (rewritten under the owner's 2026-12-11 no-history ruling: the pull stores keep ONE row per robot, the latest pull, so the append the old pin assumed is now a contract violation)
- assertion map: the carried pin is LatestPulls serving the newest insert per vehicle, ordered by vehicle — whole into `TestSavePullKeepsLatestOnly` (`shingo-core/store/deviceconfig/deviceconfig_docker_test.go`), which adds the ruling's own: two saves for one vehicle leave ONE row (`SELECT count(*) = 1`) carrying the newer values.
- mutation: the upsert's conflict arm removed (`SavePull` a plain INSERT again) · survivor red at tip: `go test -count=1 -tags docker -run '^TestSavePullKeepsLatestOnly$' ./store/deviceconfig/` in `shingo-core` → `deviceconfig_docker_test.go:36: save new AMR-01: deviceconfig pull save: ERROR: duplicate key value violates unique constraint "idx_robot_deviceconfig_pulls_vehicle" (SQLSTATE 23505)` — the unique index and the count pin refuse the append together.
- coverage Δ: not measured for this branch (no before/after profile was taken)
- citations rewritten: none — the old name was cited nowhere outside this ledger
- verified at: the commit that adds this row

### DEAD — `TestP0f_EdgeRebasesOnCoresCursor`
- test: `TestP0f_EdgeRebasesOnCoresCursor` · pkg `shingoedge/engine` · run `-run '^TestP0f_EdgeRebasesOnCoresCursor$'` · `shingo-edge/engine/count_fence_pins_test.go:82` @ `18268cec` · tags `none`
- code: DEAD
- assertion map: the Edge's record-count fence goes at log stations (CS41, owner: "delete the count fence at log stations ... the Edge's `fencedCount` and `SetCountFenced`"): a count Core states with no row of the station's log is written as stated, pinned by `TestCount_ACountWithNoRowIsWrittenAsStated` (the same stopped stream, 50 where the fence rebased to 45); one naming its row is applied there, pinned by `TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt`
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestFence_OlderAdjustmentIsIgnored`
- test: `TestFence_OlderAdjustmentIsIgnored` · pkg `shingoedge/engine` · run `-run '^TestFence_OlderAdjustmentIsIgnored$'` · `shingo-edge/engine/count_fence_pins_test.go:99` @ `18268cec` · tags `none`
- code: DEAD
- assertion map: the fence's seq refusal goes with `processes.SetCountFenced` and the seat's `adj_*` columns (CS41; Edge v74 drops them): nothing on the seat remembers a count's place in a stream the upgrade stopped. `TestCount_ACountWithNoRowIsWrittenAsStated` pins that a count fenced at an older seq, delivered after, lands as stated
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestFence_AnotherStationsCursorIsNotRebasedOn`
- test: `TestFence_AnotherStationsCursorIsNotRebasedOn` · pkg `shingoedge/engine` · run `-run '^TestFence_AnotherStationsCursorIsNotRebasedOn$'` · `shingo-edge/engine/count_fence_pins_test.go:134` @ `18268cec` · tags `none`
- code: DEAD
- assertion map: a fence for another station's stream: with the fence gone (CS41) no fence is rebased on, the station's own included; the absolute write it fell back to is `TestFence_OldCoreKeepsTheAbsoluteWrite`'s and `TestCount_ACountWithNoRowIsWrittenAsStated`'s
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestFence_Statements`
- test: `TestFence_Statements` · pkg `shingoedge/engine` · run `-run '^TestFence_Statements$'` · `shingo-edge/engine/count_fence_pins_test.go:255` @ `18268cec` · tags `none`
- code: DEAD
- assertion map: the fence's statement count on the Pi (5 unfenced, 6 fenced, 5 refused): its subject, the flushed-net read and the seq column, goes (CS41). A fenced copy now takes the as-stated write's 5; a copy naming its row costs 4 (superseded) to 6 (a person's, applied), measured for the lane's hand-back, with no cost-only test (the Edge's rule)
- mutation:
- coverage Δ: none - the code is gone

### DEAD — `TestControlH_TheFencedCountRebases`
- test: `TestControlH_TheFencedCountRebases` · pkg `shingoedge/engine` · run `-run '^TestControlH_TheFencedCountRebases$'` · `shingo-edge/engine/carrier_handoff_pins_test.go:596` @ `18268cec` · tags `none`
- code: DEAD
- assertion map: lane H's control on the fence's rebase (A5): the rebase goes (CS41), and the inverted property, a fenced count written as stated, is `TestCount_ACountWithNoRowIsWrittenAsStated`
- mutation:
- coverage Δ: none - the code is gone

### STALE — `TestKanban_RefusesNonFlatGroup`
- test: `TestKanban_RefusesNonFlatGroup` · pkg `shingocore/service` · run `-run '^TestKanban_RefusesNonFlatGroup$'` · `shingo-core/service/node_service_kanban_test.go:114` @ `e5a7b37b2` · tags `docker`
- code: STALE (the rule it pinned, a kanban holds its level in direct positions only, is deleted: a kanban may hold its level in a lane)
- assertion map: its one assertion (a station on a group with a LANE child is refused, naming the lane) is reversed and pinned by `TestKanban_ALaneKanbansLevelCheck` (same file): the same settings on a lane group are accepted, a level no lane slot admits is refused naming its type, and no refusal names the LANE node
- mutation: restoring the flat-rule block in `ValidateKanban` fails `TestKanban_ALaneKanbansLevelCheck` (the lane group's station refused)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none (`git grep` finds the old name only here)
### DEAD — `TestAuditLaneGeometry`
- test: `TestAuditLaneGeometry` · pkg `shingocore/store/reservations` · run `-run '^TestAuditLaneGeometry$'` · `shingo-core/store/reservations/mouth_test.go:357` @ `e5a7b37b` · tags `docker`
- code: DEAD (`nodes.AuditLaneGeometry`, its `store.DB` delegate and its boot log are deleted: the log had no reader, and a group whose spots the map shows as a row is marked on its Nodes page card, `service.GroupMapMarks`, pinned by `TestApiGetGroupLayout_TheGroupAsThePopUpDrawsIt`)
- assertion map: both assertions go with the function they read: a depth other than 1 under a non-LANE parent is flagged, and a LANE nested under a LANE is flagged. Neither shape is reported anywhere now; the node writes keep a depth directly under a group at 1 (`nodes.flattenOffLaneSQL`).
- mutation: none; the function is gone
- coverage Δ: the deleted function's statements only
- citations rewritten: `dispatch/plan/finder.go` and `store/nodes/lanes.go` (`LaneForNode`) no longer name the audit
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_NonForceBlocked`
- test: `TestApiReparentNode_NonForceBlocked` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_NonForceBlocked$'` · `shingo-core/www/handlers_nodegroup_test.go:444` @ `e5a7b37b` · tags `docker`
- code: DEAD (plan row L2: the reparent's guard on pending orders that name the node's old group as their source is deleted; an order naming only the group is not bound to the node and passes. The door now refuses a move a live order is bound to, `service.NodeService.OrdersBoundTo`)
- assertion map: the 409 with `order_ids` and zero writes (`:444-480`) → `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused` (an order whose source names the node) and `TestApiReparentNode_AnOrderHoldingACartThereIsRefused` (an order naming only the group that has claimed the cart at the node): both assert 409, `order_ids` naming the order, the node's parent unchanged. The trigger it used, a pending order naming the group, now passes: `TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses`.
- mutation: the base handler (`git show HEAD:shingo-core/www/handlers_nodegroup.go`) with the new tests: `go test -tags docker -p 1 -count=1 -run 'TestApiReparentNode_' ./www/` → `handlers_nodegroup_test.go:507: got 200 {"status":"ok"}` (bound by name), `:547: got 200` (bound by a claimed cart), `:580: order 1 was failed by the reparent` (group-only order); both cart clauses of `boundOrdersSQL` dropped → `:547: got 200 {"status":"ok"}`
- coverage Δ: the deleted guard's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_ForceFailsBlockedOrdersEmitsEvents`
- test: `TestApiReparentNode_ForceFailsBlockedOrdersEmitsEvents` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_ForceFailsBlockedOrdersEmitsEvents$'` · `shingo-core/www/handlers_nodegroup_test.go:487` @ `e5a7b37b` · tags `docker`
- code: DEAD (the reparent's force mode, which failed every pending order naming the old group with `group_restructured`, is deleted with the guard it answered; no page sent `force` to `/api/nodes/reparent`, `nodes-supermarket.js` `reparentNode`)
- assertion map: orders failed and `EventOrderFailed` with EdgeUUID and StationID (`:487-547`) go with the force path; the group delete's force (`TestApiDeleteNodeGroup_ForceFailsBlockedOrdersThenDeletes`) still pins that event's fields. The reverse is pinned: `TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses` posts `force:true` and asserts the move and no `group_restructured` ending.
- mutation: see the row above (the base handler fails `TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses` at `:580`)
- coverage Δ: the deleted force path's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestLKND_PacksDeepestLaneAheadOfEmptiest`
- test: `TestLKND_PacksDeepestLaneAheadOfEmptiest` · pkg `shingocore/dispatch/binresolver` · run `-run '^TestLKND_PacksDeepestLaneAheadOfEmptiest$'` · `shingo-core/dispatch/binresolver/group_resolver_test.go:281` @ `e5a7b37b` · tags `none`
- code: STALE (renamed `TestLKND_ALanesOwnDepthRanksNothing`, same file and fixture: a LANE's own depth is no longer read by the like-kind put-away, so the two lanes tie and the emptier wins; the pin is inverted, not dropped)
- assertion map: the one assertion (which lane's slot the put-away takes) kept, its expected slot flipped from the deeper lane's to the emptier lane's
- mutation: the lane candidate's `depth: nodeDepth(child)` restored in `storeCandidatesLKND` · rewritten red at tip: `go test -count=1 -run '^TestLKND_ALanesOwnDepthRanksNothing$' ./dispatch/binresolver/` → `--- FAIL: TestLKND_ALanesOwnDepthRanksNothing`
- coverage Δ: not measured (no before/after profile was taken); the lane arm is still run by the renamed test

### DEAD — `TestAuditLaneDepths_FlagsOccupiedDepthlessChild`
- test: `TestAuditLaneDepths_FlagsOccupiedDepthlessChild` · pkg `shingocore/store` · run `-run '^TestAuditLaneDepths_FlagsOccupiedDepthlessChild$'` · `shingo-core/store/lane_depth_audit_test.go:43` @ `e5a7b37b` · tags `docker`
- code: DEAD (`nodes.AuditLaneDepths`, its `store.DB` delegate and its boot log are deleted. The CHECK `nodes_parented_has_depth` (migration v198) refuses a physical node with a parent and no depth, so the state the audit reported cannot be written; the pin's fixture had to drop the constraint to make it. Its one other reach, a bin standing at a synthetic node with no depth in a lane, is a stray on a synthetic node, which the anomalies list shows: `bins.ListAnomalousTransitBins`, pinned by `TestListAnomalies_SeesAStrayOnAnySyntheticNode`. Nothing but the boot read it.)
- assertion map: the warning naming an occupied depth-less lane child goes with the function; the rule that replaces it is pinned by `TestV198_TheDepthRulesHoldAndDownDropsThem`
- mutation: none; the function is gone
- coverage Δ: the deleted function's statements only
- citations rewritten: `store/internal/helpers/lane_reachability.go` names the constraint instead of the audit
- verified at: the commit that adds this row

### DEAD — `TestAuditLaneDepths_QuietWhenNothingIsWrong`
- test: `TestAuditLaneDepths_QuietWhenNothingIsWrong` · pkg `shingocore/store` · run `-run '^TestAuditLaneDepths_QuietWhenNothingIsWrong$'` · `shingo-core/store/lane_depth_audit_test.go:69` @ `e5a7b37b` · tags `docker`
- code: DEAD (as the row above: `nodes.AuditLaneDepths` is deleted, replaced by the CHECK `nodes_parented_has_depth`, migration v198)
- assertion map: "a healthy lane is not flagged" goes with the function; there is no flag left to raise
- mutation: none; the function is gone
- coverage Δ: the deleted function's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestNodeService_GetGroupLayout`
- test: `TestNodeService_GetGroupLayout` · pkg `shingocore/service` · run `-run '^TestNodeService_GetGroupLayout$'` · `shingo-core/service/node_service_test.go:320` @ `e5a7b37b` · tags `docker`
- code: DEAD (`NodeService.GetGroupLayout`, `store.DB.GetGroupLayout` and their types `GroupLayout`, `GroupLaneInfo`, `GroupSlotInfo`, `GroupStats` are deleted: the test was their only caller once `GET /api/nodegroup/layout` moved to `NodeService.GroupSetup`)
- assertion map: one lane, its two slots and the slot count: the group pop-up's read draws a group's lanes and their slots front to back, pinned by `TestApiGetGroupLayout_TheGroupAsThePopUpDrawsIt`; the per-slot bin and the occupied/claimed counts were read by nothing
- mutation: none; the function is gone
- coverage Δ: the deleted functions' statements only
- citations rewritten: `store/nodes/nodes.go`'s package comment and `store/node_group.go`'s header no longer name it
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused`
- test: `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_AnOrderBoundToTheNodeIsRefused$'` · `shingo-core/www/handlers_nodegroup_test.go:509` @ `9b24be477` · tags `docker`
- code: DEAD (`POST /api/nodes/reparent`, `apiReparentNode`, is deleted: no page posts to it since the group pop-up saves its layout in one go through `POST /api/nodegroup/layout`, and it was a second writer of depth. `NodeService.OrdersBoundTo`, the door's way into the bound-order read, goes with it; the read itself, `boundOrders`, stays with the layout save)
- assertion map: an order whose source names the node is bound to it: 409 naming the order, the node unmoved, the order running on → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/bound` (an order naming the slot bare: 409, `order_ids` naming it, the slot unmoved)
- mutation: the bare-name arm (`o.source_node = m.name`) dropped from `boundOrdersSQL` at `9b24be477` with the new pin → `handlers_nodegroup_test.go:821: 200 {OK:true ...}, want 409 saying "Order 1 at GRP-LAYH-L1-S1"`
- coverage Δ: the handler's statements only; `boundOrders` is still run by the layout save
- citations rewritten: `OrdersBoundTo`'s PIN goes with it
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_AnOrderHoldingACartThereIsRefused`
- test: `TestApiReparentNode_AnOrderHoldingACartThereIsRefused` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_AnOrderHoldingACartThereIsRefused$'` · `shingo-core/www/handlers_nodegroup_test.go:547` @ `9b24be477` · tags `docker`
- code: DEAD (as `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused`: the door is deleted)
- assertion map: an order naming only the group that has claimed the cart standing at the node is bound to it: 409, `order_ids`, the node unmoved → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/bound` (the same order and claim, at the layout save)
- mutation: both cart arms (the bin reservation and `bins.claimed_by`) dropped from `boundOrdersSQL` at `9b24be477` with the new pin → `handlers_nodegroup_test.go:827: 200 {OK:true ...}, want 409 saying "Order 2 at GRP-LAYH-L1-S1"` and `:829: a refused save moved GRP-LAYH-L1-S1`
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses`
- test: `TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_AnOrderNamingOnlyTheGroupPasses$'` · `shingo-core/www/handlers_nodegroup_test.go:584` @ `9b24be477` · tags `docker`
- code: DEAD (as `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused`: the door is deleted)
- assertion map: a live order naming only the node's group, holding nothing there, does not stop the move and is not ended by it → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/bound` (the slot moves, 200, and the order's status is unchanged)
- mutation: a group-name arm added to `boundOrdersSQL` (an order whose source names any parent binds) at `9b24be477` with the new pin → `handlers_nodegroup_test.go:837: 409 {... Error:Order 3 at GRP-LAYH-L1-S2: ...}, want 200: an order naming only the slot's group is bound to no slot`
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_HappyPathEmitsStructureChanged`
- test: `TestApiReparentNode_HappyPathEmitsStructureChanged` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_HappyPathEmitsStructureChanged$'` · `shingo-core/www/handlers_nodegroup_test.go:554` @ `e5a7b37b` · tags `docker`
- code: DEAD (as `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused`: the door is deleted)
- assertion map: a node moved between groups takes the new parent and the Edges are told the structure changed (`SubjectNodeStructureChanged` in the outbox) → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/saves` (a slot taken from another group's lane: its depth in the new lane, a `reparented` node event, `requireOutboxSubject(SubjectNodeStructureChanged)`)
- mutation: none; the door is gone
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReparentNode_OutOfAGroupWithALane`
- test: `TestApiReparentNode_OutOfAGroupWithALane` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_OutOfAGroupWithALane$'` · `shingo-core/www/handlers_nodegroup_test.go:808` @ `9b24be477` · tags `docker`
- code: DEAD (as `TestApiReparentNode_AnOrderBoundToTheNodeIsRefused`: the door and its `reindexLaneSlots` are deleted; the store's `ReparentNode` stays for the Loaders page's group, `service/loader_group.go`)
- assertion map: a flat slot dropped into a lane takes depth 1 there → `TestNodeLeavingALaneIsAFlatPosition` (the store's `nodes.Reparent` into a lane at a position takes it); the flat slots left in the group stay at 1 → `TestNodeLeavingALaneIsAFlatPosition` (a node under a group is at 1, whatever position is asked); a LANE's own depth is never written → `TestWriteGroupLayout_TheWholeLayoutInOneTransaction` (the layout save's lanes; `nodes.RenumberLaneTx` writes slots only)
- mutation: none; the door is gone
- coverage Δ: the handler's reindex only
- citations rewritten: the handler's PIN goes with it
- verified at: the commit that adds this row

### DUP — `TestApiReparentNode_DropAtATakenPosition`
- test: `TestApiReparentNode_DropAtATakenPosition` · pkg `shingocore/www` · run `-run '^TestApiReparentNode_DropAtATakenPosition$'` · `shingo-core/www/handlers_nodegroup_test.go:845` @ `9b24be477` · tags `docker`
- code: DUP (the door is deleted with `apiReparentNode`; what it asserted is the store's `nodes.Reparent`, which stays, pinned at the store)
- assertion map: a flat slot dropped into a lane at the front slot's position takes it and the lane's slots shift one back (X 1, S1 2, S2 3) → `TestReparent_IntoATakenPosition` (X dropped at 1: X 1, A 2, B 3)
- mutation: none; the door is gone
- coverage Δ: none in the store
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestNodeService_SetNodePayloads`
- test: `TestNodeService_SetNodePayloads` · pkg `shingocore/service` · run `-run '^TestNodeService_SetNodePayloads$'` · `shingo-core/service/node_service_test.go:423` @ `e5a7b37b` · tags `docker`
- code: DEAD (`NodeService.SetNodePayloads`, `store.DB.SetNodePayloads` and `nodes.SetPayloads` are deleted: their one product caller was the reparent's adopt, which cleared a node's payload list; no screen writes `node_payloads`. The layout save clears an adopted node's rows in its own transaction, `writeLayoutPlaces`; seeddev assigns through `AssignPayloadToNode`, which the seven dispatch and service fixtures that used `SetNodePayloads` on an empty node now call)
- assertion map: replacing a node's payload list and clearing it go with the writer; adding one is pinned by `TestPayloadAssignments` (which keeps its `AssignPayload` half)
- mutation: none; the function is gone
- coverage Δ: the deleted functions' statements only
- citations rewritten: `store/node_payloads.go`'s header no longer names `SetPayloads`
- verified at: the commit that adds this row

### DEAD — `TestNodeService_SetNodeStations`
- test: `TestNodeService_SetNodeStations` · pkg `shingocore/service` · run `-run '^TestNodeService_SetNodeStations$'` · `shingo-core/service/node_service_test.go:457` @ `e5a7b37b` · tags `docker`
- code: DEAD (`NodeService.SetNodeStations` is deleted: its one caller was the reparent's adopt. `store.DB.SetNodeStations` stays, called by `NodeService.ApplyStations`, the node form's and the settings save's station write)
- assertion map: stations set, replaced and cleared → `TestNodeService_EveryWriteGoesThroughADoor` (through `ApplyStations`: two set, moved to another, none) and `TestHandleNodeUpdate_HappyPathRewritesAssignments` (replaced, not appended)
- mutation: none; the function is gone
- coverage Δ: the wrapper's statements only
- citations rewritten: the feed-doors census (`messaging/feed_doors_census_test.go`) no longer lists it
- verified at: the commit that adds this row

### DEAD — `TestNodeService_ReparentNode_MovesUnderNewParent`
- test: `TestNodeService_ReparentNode_MovesUnderNewParent` · pkg `shingocore/service` · run `-run '^TestNodeService_ReparentNode_MovesUnderNewParent$'` · `shingo-core/service/node_service_test.go:816` @ `e5a7b37b` · tags `docker`
- code: DEAD (`NodeService.ReparentNode` is deleted with the door that called it; the store's `ReparentNode` stays for the Loaders page's group)
- assertion map: a node reparented into a lane has the lane as its parent → `TestNodeReparent` and `TestNodeLeavingALaneIsAFlatPosition` (the store's reparent into a lane)
- mutation: none; the function is gone
- coverage Δ: the wrapper's statements only
- citations rewritten: the feed-doors census no longer lists it; `TestNodeService_EveryWriteGoesThroughADoor` takes a layout save in its place
- verified at: the commit that adds this row

### DEAD — `TestApiReorderLaneSlots_HappyPath`
- test: `TestApiReorderLaneSlots_HappyPath` · pkg `shingocore/www` · run `-run '^TestApiReorderLaneSlots_HappyPath$'` · `shingo-core/www/handlers_nodegroup_test.go:389` @ `e5a7b37b` · tags `docker`
- code: DEAD (`POST /api/nodegroup/reorder-lane`, `apiReorderLaneSlots`, is deleted with `laneOrderRefused`, `NodeService.ReorderLaneSlots`, `store.DB.ReorderLaneSlots` and `nodes.ReorderLaneSlots`: no page posts to it, the group pop-up writes a lane's slot order in its layout save, and it was a second writer of depth. The store's lane renumber the layout save uses, `nodes.RenumberLaneTx`, stays)
- assertion map: a lane's slots written in the order given and a `reordered` node event for it → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/saves` (the lane's slots reversed, each at its new depth, `reordered` for the slot that moved to the front)
- mutation: none; the door is gone
- coverage Δ: the handler's and the store writer's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReorderLaneSlots_NotALane`
- test: `TestApiReorderLaneSlots_NotALane` · pkg `shingocore/www` · run `-run '^TestApiReorderLaneSlots_NotALane$'` · `shingo-core/www/handlers_nodegroup_test.go:425` @ `e5a7b37b` · tags `docker`
- code: DEAD (as `TestApiReorderLaneSlots_HappyPath`: the door and the store's refusal it answered, `nodes.ErrNotALane`, are deleted)
- assertion map: a group's id posted as the lane is a 400; the layout save names lanes by the group it reads, so it has no node to mistake for a lane
- mutation: none; the door is gone
- coverage Δ: the handler's refusal only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiReorderLaneSlots_AnIDOutsideTheLaneIsRefused`
- test: `TestApiReorderLaneSlots_AnIDOutsideTheLaneIsRefused` · pkg `shingocore/www` · run `-run '^TestApiReorderLaneSlots_AnIDOutsideTheLaneIsRefused$'` · `shingo-core/www/handlers_nodegroup_test.go:442` @ `9b24be477` · tags `docker`
- code: DEAD (as `TestApiReorderLaneSlots_HappyPath`: the door and `laneOrderRefused` are deleted)
- assertion map: a slot of another lane, or an order leaving a slot out, refused with the node's name and nothing written: the door's own rule, with no counterpart in the layout save, where a node listed under a lane is placed there (taken from another lane or group) and a node listed nowhere leaves the group; that save's refusals are pinned by `TestApiWriteGroupLayout_TheSaveAndItsRefusals/refuses`
- mutation: none; the door is gone
- coverage Δ: `laneOrderRefused`'s statements only
- citations rewritten: `laneOrderRefused`'s PIN goes with it
- verified at: the commit that adds this row

### DEAD — `TestNodeService_ReorderLaneSlots`
- test: `TestNodeService_ReorderLaneSlots` · pkg `shingocore/service` · run `-run '^TestNodeService_ReorderLaneSlots$'` · `shingo-core/service/node_service_test.go:385` @ `e5a7b37b` · tags `docker`
- code: DEAD (as `TestApiReorderLaneSlots_HappyPath`: `NodeService.ReorderLaneSlots` is deleted with the door)
- assertion map: a lane's slots listed in the order written → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/saves` and `TestWriteGroupLayout_TheWholeLayoutInOneTransaction` (the store's layout write puts a lane's slots at depths 1..n in the order given)
- mutation: none; the function is gone
- coverage Δ: the wrapper's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestReorderLaneSlots`
- test: `TestReorderLaneSlots` · pkg `shingocore/store/nodes` · run `-run '^TestReorderLaneSlots$'` · `shingo-core/store/nodes/nodes_test.go:255` @ `e5a7b37b` · tags `docker`
- code: DEAD (`nodes.ReorderLaneSlots` is deleted: its one product caller was the reorder door)
- assertion map: three slots reversed take depths 1..3 → `TestWriteGroupLayout_TheWholeLayoutInOneTransaction` (the layout write's slot order). The two store tests that used it to make another writer's change (`TestWriteGroupLayout_AConcurrentEditIsRefused`, `TestGroupLayoutVersion_MovesWithTheLayoutOnly`) reorder by hand in one transaction, and `TestV198_TheDepthRulesHoldAndDownDropsThem` swaps two depths in one, which the deferred lane-depth rule lets commit
- mutation: none; the function is gone
- coverage Δ: the deleted function's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestReorderLaneSlots_AGroupAndItsLane`
- test: `TestReorderLaneSlots_AGroupAndItsLane` · pkg `shingocore/store/nodes` · run `-run '^TestReorderLaneSlots_AGroupAndItsLane$'` · `shingo-core/store/nodes/depth_off_lane_test.go:208` @ `9b24be477` · tags `docker`
- code: DEAD (`nodes.ReorderLaneSlots` and its refusal `nodes.ErrNotALane` are deleted)
- assertion map: a group's children handed over as a lane's are refused, and the LANE's own depth is not written: the refusal goes with the function; the layout write renumbers only slots (`nodes.RenumberLaneTx`, pinned by `TestWriteGroupLayout_TheWholeLayoutInOneTransaction`)
- mutation: none; the function is gone
- coverage Δ: the deleted function's statements only
- citations rewritten: `ErrNotALane`'s PIN goes with it
- verified at: the commit that adds this row

### DEAD — `TestReorderLaneSlots_ANodeOfAnotherParent`
- test: `TestReorderLaneSlots_ANodeOfAnotherParent` · pkg `shingocore/store/nodes` · run `-run '^TestReorderLaneSlots_ANodeOfAnotherParent$'` · `shingo-core/store/nodes/depth_off_lane_test.go:233` @ `9b24be477` · tags `docker`
- code: DEAD (`nodes.ReorderLaneSlots`, `slotOrderWith` and `nodes.ErrNotTheLanesSlot` are deleted)
- assertion map: an order naming another parent's node or one slot twice is refused and writes nothing, and a slot left out goes behind: the reorder's own rules, which go with it (see `TestApiReorderLaneSlots_AnIDOutsideTheLaneIsRefused`)
- mutation: none; the function is gone
- coverage Δ: the deleted functions' statements only
- citations rewritten: `ErrNotTheLanesSlot`'s PIN goes with it
- verified at: the commit that adds this row

### DEAD — `TestApiAddLane_AGroupWithoutWaitingSpotsIsTold`
- test: `TestApiAddLane_AGroupWithoutWaitingSpotsIsTold` · pkg `shingocore/www` · run `-run '^TestApiAddLane_AGroupWithoutWaitingSpotsIsTold$'` · `shingo-core/www/handlers_nodegroup_test.go:307` @ `e5a7b37b` · tags `docker`
- code: DEAD (`POST /api/nodegroup/add-lane`, `apiAddLane`, is deleted with `NodeService.AddLane`: no page posts to it; the Nodes page's "+ Add lane" opens Make it a lane, which writes the layout save, and the pop-up's lanes are made there. `store.DB.AddLane` and `nodes.AddLane` stay: about forty fixtures make lanes through them)
- assertion map: a lane added to a group with no waiting spots is a 400 naming them → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/refuses` (a layout with a lane and no waiting spot: 400, "A group with lanes needs a waiting spot") and `TestLane_NeverWithoutAMark` (the store's rule); clearing the last spot of a group with a lane through the property delete is a 400 → `TestApiNodePropertyDelete_TheLastSpotOfAGroupWithALane`
- mutation: the property delete's `IsLaneUnmarked` branch dropped at `9b24be477` with the new pin → `handlers_nodes_test.go:558: clear the last waiting spot of a group with a lane: 500 {"error":"a lane needs a waiting spot: ..."}`
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiAddLane_HappyPath`
- test: `TestApiAddLane_HappyPath` · pkg `shingocore/www` · run `-run '^TestApiAddLane_HappyPath$'` · `shingo-core/www/handlers_nodegroup_test.go:333` @ `e5a7b37b` · tags `docker`
- code: DEAD (as `TestApiAddLane_AGroupWithoutWaitingSpotsIsTold`: the door is deleted)
- assertion map: a LANE made under the group, its id answered, and a `created` node event for it → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/saves` (a lane made by the layout save: `lanes_made` answers its id, it is found by name, and a `created` event names it)
- mutation: none; the door is gone
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiAddLane_MissingFields`
- test: `TestApiAddLane_MissingFields` · pkg `shingocore/www` · run `-run '^TestApiAddLane_MissingFields$'` · `shingo-core/www/handlers_nodegroup_test.go:377` @ `e5a7b37b` · tags `docker`
- code: DEAD (as `TestApiAddLane_AGroupWithoutWaitingSpotsIsTold`: the door is deleted)
- assertion map: no group and no name is a 400 → the layout save refuses a lane with no name (`TestApiWriteGroupLayout_TheSaveAndItsRefusals/refuses`, "A lane needs a name.") and one named with spaces (`TestNodeGroupDoors_ANameOfSpaces`); a save naming no group answers 400 too (`node 0 is not a node group`, `NodeService.WriteGroupLayout`), and no test pins that
- mutation: none; the door is gone
- coverage Δ: the handler's statements only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestNodeService_AddLane`
- test: `TestNodeService_AddLane` · pkg `shingocore/service` · run `-run '^TestNodeService_AddLane$'` · `shingo-core/service/node_service_test.go:277` @ `e5a7b37b` · tags `docker`
- code: DEAD (`NodeService.AddLane` is deleted with the door that was its one caller; the fixtures that used it call `store.DB.AddLane`)
- assertion map: a LANE under the group → `TestNodeLeavingALaneIsAFlatPosition` and its siblings make lanes through `nodes.AddLane`; the layout save's made lane → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/saves`. `TestNodeService_EveryWriteGoesThroughADoor`'s refused write is a group named with spaces in its place
- mutation: none; the function is gone
- coverage Δ: the wrapper's statements only
- citations rewritten: the feed-doors census no longer lists it
- verified at: the commit that adds this row

### DEAD — `TestApiNodePropertySet_AWaitPointAnotherGroupListsIsRefused`
- test: `TestApiNodePropertySet_AWaitPointAnotherGroupListsIsRefused` · pkg `shingocore/www` · run `-run '^TestApiNodePropertySet_AWaitPointAnotherGroupListsIsRefused$'` · `shingo-core/www/handlers_nodes_test.go:550` @ `9b24be477` · tags `docker`
- code: DEAD (`POST /api/nodes/properties/set` no longer writes `group_wait_points`: it refuses the key, naming the layout save, and its wait-point branch is deleted with `waitPointsRefused` and `Dispatcher.DuplicateWaitPoints`. No page posted that key to it; the group pop-up saves its spots in the layout save's body)
- assertion map: a spot another group lists is a 400 naming the spot and that group, nothing written → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/refuses` (`"LM50" already belongs to group <other>`, the layout kept); the store's rule → `TestWriteGroupLayout_RefusesAndWritesNothing`; the property door refusing the key → `TestApiNodePropertySet_AKeyOrValueNothingReadsIsRefused`
- mutation: `nodes.WaitPointsTaken` returning nil at `9b24be477` with the layout pin → `handlers_nodegroup_test.go:788: 200 ..., want 400 saying "\"LM50\" already belongs to group GRP-LAYH"`
- coverage Δ: the property door's wait-point branch only
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApiNodePropertySet_WaitPointsAgainstTheMap`
- test: `TestApiNodePropertySet_WaitPointsAgainstTheMap` · pkg `shingocore/www` · run `-run '^TestApiNodePropertySet_WaitPointsAgainstTheMap$'` · `shingo-core/www/handlers_nodegroup_map_test.go:53` @ `9b24be477` · tags `docker`
- code: DEAD (as `TestApiNodePropertySet_AWaitPointAnotherGroupListsIsRefused`: the property door refuses `group_wait_points`)
- assertion map: with a scene synced, a spot that is the lane's way in, on its path, not on the map, or closing every way out is a 400 in the map's words and nothing is written; a spot beside the road is stored → `TestApiWriteGroupLayout_TheSaveAndItsRefusals/refuses` (the four sentences in full, the layout kept) and `/saves` (spots stored); the picker's greying → `TestApiNodeGroupWaitSpots_GreysTheWayInThePathAndTheLastWayOut`
- mutation: none here; the layout save's four sentences were pinned at `3e4899e1e` and pass at `9b24be477`
- coverage Δ: `waitPointsRefused`'s statements only
- citations rewritten: the property door's `PIN: TestApiNodePropertySet_WaitPointsAgainstTheMap` goes with the branch
- verified at: the commit that adds this row

### STALE — `TestLaneGate_ResolveHolds`
- test: `TestLaneGate_ResolveHolds` · pkg `shingocore/dispatch` · run `-run '^TestLaneGate_ResolveHolds$'` · `shingo-core/dispatch/lane_gate_test.go:111` @ `68b9afca` · tags `docker`
- code: STALE (renamed `TestLaneGate_ResolveHolds_APullSharesAnInLaneMoveLocks`, same file and fixture: a plain retrieve's source hold is outbound, shared between the lane's pulls, so several pulls from one lane are sent together; the pin is inverted, not dropped)
- assertion map: a retrieve's one hold on its source lane kept, its mode flipped from dig to outbound; added: a move with both ends in one lane holds it as dig (its drop is owed after its lift, and `ReleaseLaneHandoff` keeps only a dig row past the lift); a store's no hold kept
- mutation: `resolveOrderLaneHolds` returning `ModeDig` for every source · rewritten red at tip: `go test -tags docker -p 1 -count=1 -run '^TestLaneGate_ResolveHolds_APullSharesAnInLaneMoveLocks$' ./dispatch/` → `lane_gate_test.go:159: pull holds = [{laneID:3 mode:dig}], want one outbound hold on lane 3, shared with the lane's other pulls`
- coverage Δ: not measured (no before/after profile was taken); the function's both arms are run by the renamed test
- citations rewritten: `resolveOrderLaneHolds`' `PIN:`
- verified at: the commit that adds this row

### STALE — `TestResolveLock_PlacementIntoALockedLaneIsRefused`
- test: `TestResolveLock_PlacementIntoALockedLaneIsRefused` · pkg `shingocore/dispatch` · run `-run '^TestResolveLock_PlacementIntoALockedLaneIsRefused$'` · `shingo-core/dispatch/resolve_lane_lock_docker_test.go:28` @ `68b9afca` · tags `docker`
- code: STALE (renamed `TestResolveLock_APutAwayIsKeptOutOfAPulledLaneByTheBurialGuard`, same file: the lane a demand resolved onto is no longer locked, so "a put-away is still excluded" is asserted where it now holds, the burial guard over the demand's claim; its own MUTATION line named this change)
- assertion map: "the lane is locked" → the pull's one row is outbound and the lane is not locked; "the store is held at the mark" → the store slot read (`FindStoreSlotInLane`, which the group resolver asks) gives `ErrLaneClosedByClaim` while the cart stands behind the mouth slot; "a wait, not a wall" kept: once the cart has left the lane the read gives a slot. The demand is sent as the scanner sends it (soft hold, cart row, `DispatchHand`), so its claim is the hand's, not a fixture's
- mutation: `FindStoreSlotInLaneExcluding` passing `guard=false` to `findStoreSlot` · rewritten red at tip: `go test -tags docker -p 1 -count=1 -run '^TestResolveLock_APutAwayIsKeptOutOfAPulledLaneByTheBurialGuard$' ./dispatch/` → `resolve_lane_lock_docker_test.go:80: the store slot read gave &{4 RLOCK-CHURN-S0 …}, <nil>; want ErrLaneClosedByClaim`; and with `ModeDig` for every source: `:71: lane 5 holds [{OrderID:1 Mode:dig ReservedBy:lanegate}] (<nil>), want the pull 1's one outbound source hold`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestResolveLock_ClearsOnThePickupAndNotBefore`
- test: `TestResolveLock_ClearsOnThePickupAndNotBefore` · pkg `shingocore/dispatch` · run `-run '^TestResolveLock_ClearsOnThePickupAndNotBefore$'` · `shingo-core/dispatch/resolve_lane_lock_docker_test.go:77` @ `68b9afca` · tags `docker`
- code: STALE (renamed `TestResolveLock_ThePullsSharedHoldClearsOnThePickupAndNotBefore`, same file: the hold is outbound, released at the lift by `ReleaseLaneHandoff`, not by the dig row's release walk)
- assertion map: "held after acquire" kept for the outbound row; "not dropped by the release walk while the bin is in the lane" → not dropped by another pull's exit from the lane (`HandleTransitForLaneGate`, which runs that walk) nor by the floor's pass; "dropped at the pickup" kept, through the exit handler. Added: a second pull of the lane is admitted beside the first
- mutation: `releaseOrderLaneFor` not calling `ReleaseLaneHandoff` · rewritten red at tip: `go test -tags docker -p 1 -count=1 -run '^TestResolveLock_ThePullsSharedHoldClearsOnThePickupAndNotBefore$' ./dispatch/` → `resolve_lane_lock_docker_test.go:144: the second pull's exit left its own hold standing`; and with `ModeDig` for every source: `:129: the demand must hold its source lane outbound (admitted=true)`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder`
- test: `TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder` · pkg `shingocore/dispatch` · run `-run '^TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder$'` · `shingo-core/dispatch/dig_mark_exemption_docker_test.go:304` @ `68b9afca` · tags `docker`
- code: STALE (renamed `TestDigMarkExemption_AnInLaneMoveIsAdmittedPastAMarkHolder`, same file and fixture: a retrieve's source hold is outbound and asks no mark exemption; the in-lane move is the plain order that still takes ModeDig and reaches it. The exemption is not extended to outbound: no door writes the inbound row that could refuse a pull)
- assertion map: the one assertion (admitted past a holder staged at the mark) kept, asked of an in-lane move; a fixture assertion added that the move's hold is ModeDig
- mutation: `acquireOrderLanes` passing a nil staged set · rewritten red at tip: `dig_mark_exemption_docker_test.go:340: the in-lane move was refused (lane-held-traffic on DME6-WALL) by order 2, which is standing at DME6-WALL's mark and is not in the corridor`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` lines in `admitMouth`, `acquireOrderLanes` and `StagedOutside`
- verified at: the commit that adds this row

### STALE — `TestDigMarkExemption_TheCycleBreaksEndToEnd`
- test: `TestDigMarkExemption_TheCycleBreaksEndToEnd` · pkg `shingocore/dispatch` · run `-run '^TestDigMarkExemption_TheCycleBreaksEndToEnd$'` · `shingo-core/dispatch/dig_mark_exemption_docker_test.go:347` @ `68b9afca` · tags `docker`
- code: STALE (renamed `TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd`, as the test above)
- assertion map: the three links kept, the retrieve replaced by an in-lane move; link 3's move sets its bin down one slot nearer the mouth instead of lifting it out, and the dweller's re-bind resolves to the slot in front of it
- mutation: `acquireOrderLanes` passing a nil staged set · rewritten red at tip: `dig_mark_exemption_docker_test.go:374: link 1: the in-lane move must be admitted (<nil> lane-held-traffic DME7-WALL)`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDigExclusion_OneLaneSourceLockParksTheEmptyPull`
- test: `TestDigExclusion_OneLaneSourceLockParksTheEmptyPull` · pkg `shingocore/dispatch` · run `-run '^TestDigExclusion_OneLaneSourceLockParksTheEmptyPull$'` · `shingo-core/dispatch/dig_blind_pins_docker_test.go:288` @ `4ef95e03` · tags `docker`
- code: STALE (inverted and renamed `TestDigExclusion_OneLaneSecondPullFindsTheCartBehindInTurn`, same file and fixture; HANDBACK-cpins pin 1. Brief section 5 (four pulls are all sent, and enter one at a time in cart order) with ruling G7 (a pull's source hold is shared, outbound) and ruling G8 as amended (IN TURN): the second pull's search no longer waits, it finds the cart behind)
- assertion map: "the first pull holds a mouth row of the lane" kept; "the second search waits under finder-group-empty with no bin and no buried pick, three times" → the second search finds the cart behind (OutcomeFound, that cart, no buried pick), three times
- mutation: `resolveOrderLaneHolds` taking `ModeDig` · rewritten red at tip: `dig_blind_pins_docker_test.go:352: search 1: outcome 1 cause "finder-group-empty" bin <nil> buried <nil>, want 0 the cart behind (2)`; the same line at the base `4ef95e03`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestEmptyBurst_FourPullsOneLane_OneAtATime`
- test: `TestEmptyBurst_FourPullsOneLane_OneAtATime` · pkg `shingocore/engine` · run `-run '^TestEmptyBurst_FourPullsOneLane_OneAtATime$'` · `shingo-core/engine/lane_pull_burst_docker_test.go:96` @ `4ef95e03` · tags `docker`
- code: STALE (inverted and renamed `TestEmptyBurst_FourPullsOneLane_AllSentInCartOrder`, same file and fixture; HANDBACK-cpins pin 2. Brief section 5: four pulls are all sent, and enter one at a time in cart order; rulings G7 and G8 as amended)
- assertion map: "one pull sent, three parked under finder-group-empty" → all four sent, pull i for the i-th cart from the mouth; "the lift sends exactly one more, for the cart at depth 2" → each lift lets exactly the next pull into the lane (its pickup reaches the fleet), in cart order, the rest waiting at the spot
- mutation: `resolveOrderLaneHolds` taking `ModeDig` · rewritten red at tip: `lane_pull_burst_docker_test.go:122: 1 pulls sent (1 fleet orders), want all 4: the carts behind are in turn (parked: eb4-2: finder-group-empty, ...)`; the same line at the base `4ef95e03`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestUnification_TheLiftRedrivesAFinderParkedEmptyPull`
- test: `TestUnification_TheLiftRedrivesAFinderParkedEmptyPull` · pkg `shingocore/engine` · run `-run '^TestUnification_TheLiftRedrivesAFinderParkedEmptyPull$'` · `shingo-core/engine/lane_unification_redrive_docker_test.go:144` @ `4ef95e03` · tags `docker`
- code: STALE (re-read and renamed `TestUnification_TheLiftLetsTheWaitingSecondPullIn`, same file and fixture; HANDBACK-cpins pin 3. Under ruling G7 and ruling G8 as amended the second pull is sent at once and waits at the spot, so the finder-parked state the pin built no longer arises from two pulls on one lane, and the lift's waker is the gate's pass, not the scanner's re-drive)
- assertion map: "the second pull is parked by the finder with no robot" (precondition) → the second pull is sent for the cart behind and waits at the spot; "the lift sends it within 10 s, for the cart the lift uncovered" → the lift lets it off the mark within 10 s, against the 60 s sweep. The scanner's lift subscriptions keep their census pins (`TestSubscriberCensus`)
- mutation: drop both the pickout and the block-completed pass in `wireLaneGateHandlers` · rewritten red at tip (line as committed): `lane_unification_redrive_docker_test.go:182: order liftwake-2 was not released from the mark within 10s`; at the base `4ef95e03` (before this doc was trimmed): `:177: the second pull is queued with vendor "", staged=false, source "LIFTWAKE-GRP", cause "finder-group-empty"`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDigMarkExemption_AnInLaneMoveIsAdmittedPastAMarkHolder`
- test: `TestDigMarkExemption_AnInLaneMoveIsAdmittedPastAMarkHolder` · pkg `shingocore/dispatch` · run `-run '^TestDigMarkExemption_AnInLaneMoveIsAdmittedPastAMarkHolder$'` · `shingo-core/dispatch/dig_mark_exemption_docker_test.go:307` @ `c791c237b` · tags `docker`
- code: STALE (inverted and renamed `TestDigMarkExemption_AnInLaneMoveIsRefusedByAMarkHolder`, same file; the owner's ruling of 2026-12-13, "any move into a lane store or retrieve or from any source needs to follow the lane lock": an in-lane move loses the mark exemption, and only an excavation keeps it. The holder is now the production one, a pull waiting at the spot holding its outbound row (`pullWaitingAtTheSpot`), not a stated inbound row no door writes)
- assertion map: "the in-lane move is admitted past a holder staged at the mark" → refused, under `lane-held-source`; the fixture assertion that the move's hold is ModeDig kept (`moveBehindThePull`). `TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd` keeps its name and is re-based on the same ruling and fixture: the move's hand is refused, the pull goes in and lifts, the move's hand is then taken
- mutation: `acquireOrderLanes` passing `stagedAtMarkByLane` for a ModeDig acquire · rewritten red at tip: `dig_mark_exemption_docker_test.go:322: the in-lane move was admitted while pull 2 waits at the spot for the cart in front of the move's: a move within a lane follows the lane lock, and only an excavation passes a holder at the mark`; the same line at the base `c791c237b`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` lines in `admitMouth`, `acquireOrderLanes`, `acquireLanesTx` and `StagedOutside`
- verified at: the commit that adds this row

### STALE — `TestLaneGate_ResolveHolds_APullSharesAnInLaneMoveLocks`
- test: `TestLaneGate_ResolveHolds_APullSharesAnInLaneMoveLocks` · pkg `shingocore/dispatch` · run `-run '^TestLaneGate_ResolveHolds_APullSharesAnInLaneMoveLocks$'` · `shingo-core/dispatch/lane_gate_test.go:144` @ `9cd24f7ef` · tags `docker`
- code: STALE (re-based and renamed `TestLaneGate_ResolveHolds_EveryOrderSharesItsSourceLane`, same file and fixture; the owner's ruling of 2026-12-14, "why doesnt it all follow the same machinery?": an in-lane move takes the shared hold a pull takes, and `resolveOrderLaneHolds` reads the source alone)
- assertion map: a pull's one outbound hold on its source lane kept; "a move within one lane holds it whole (dig)" → the same outbound hold, asked from the lane's front and deeper slots alike (the destination is no longer an input); a store's no hold kept
- mutation: `resolveOrderLaneHolds` returning `ModeDig` for every source · rewritten red at tip: `lane_gate_test.go:161: holds from RES-MOUTH-S0 = [{laneID:3 mode:dig}], want one outbound hold on lane 3, shared with the lane's other orders sourcing from it — a pull out of the lane and a move within it alike`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `resolveOrderLaneHolds`' `PIN:`
- verified at: the commit that adds this row

### STALE — `TestLaneGate_SameLaneSourceAndDest_OneHoldStrongestMode`
- test: `TestLaneGate_SameLaneSourceAndDest_OneHoldStrongestMode` · pkg `shingocore/dispatch` · run `-run '^TestLaneGate_SameLaneSourceAndDest_OneHoldStrongestMode$'` · `shingo-core/dispatch/lane_gate_test.go:186` @ `9cd24f7ef` · tags `docker`
- code: STALE (re-based and renamed `TestLaneGate_SameLaneSourceAndDest_OneSharedHold`, same file and fixture; the owner's ruling of 2026-12-14, "why doesnt it all follow the same machinery?")
- assertion map: "one dig hold" → one outbound hold; the acquire admitting with one row kept; the scar (two holds for one owner on one lane) kept
- mutation: `resolveOrderLaneHolds` returning `ModeDig` for every source · rewritten red at tip: `lane_gate_test.go:194: same-lane holds = [{laneID:3 mode:dig}], want ONE shared hold on lane 3 — two rows for one owner on one lane is the incoherent state admitMouth refuses, and the refusal it raises never triggers the conflict rollback`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDigMarkExemption_AnInLaneMoveIsRefusedByAMarkHolder`
- test: `TestDigMarkExemption_AnInLaneMoveIsRefusedByAMarkHolder` · pkg `shingocore/dispatch` · run `-run '^TestDigMarkExemption_AnInLaneMoveIsRefusedByAMarkHolder$'` · `shingo-core/dispatch/dig_mark_exemption_docker_test.go:308` @ `9cd24f7ef` · tags `docker`
- code: STALE (inverted and renamed `TestDigMarkExemption_AnInLaneMoveSharesAMarkHoldersRow`, same file and fixture; the owner's ruling of 2026-12-14, "why doesnt it all follow the same machinery?": an in-lane move takes the shared hold a pull takes, so a pull at the spot shares its row with the move and the gate decides who goes in)
- assertion map: "the move is refused under `lane-held-source`" → admitted, the pull's and the move's outbound rows both on the lane; the fixture assertion on the move's hold (`moveBehindThePull`) flipped from ModeDig to ModeOutbound. `TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd` keeps its name and is re-based on the same ruling and fixture: the move's hand is taken and it waits at the spot, the pull goes in and lifts, the move goes in
- mutation: `resolveOrderLaneHolds` returning `ModeDig` for every source · rewritten red at tip: `dig_mark_exemption_docker_test.go:322: the move's soft hold: reservations: bin stands in a lane held by another order's dig`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` lines in `admitMouth`, `acquireOrderLanes` and `StagedOutside`
- verified at: the commit that adds this row

### STALE — `TestClassifyLaneHoldCause_SplitsExcavationFromSourceLock`
- test: `TestClassifyLaneHoldCause_SplitsExcavationFromSourceLock` · pkg `shingocore/dispatch` · run `-run '^TestClassifyLaneHoldCause_SplitsExcavationFromSourceLock$'` · `shingo-core/dispatch/lane_hold_kind_test.go:20` @ `9cd24f7ef` · tags none
- code: STALE (re-based and renamed `TestClassifyLaneHoldCause_AForeignDigRowIsADig`, same file; the owner's ruling of 2026-12-14, "why doesnt it all follow the same machinery?": an in-lane move takes the shared outbound hold, so only an excavation writes a dig row, and the classifier's source-lock row lost its only refuser and was deleted)
- assertion map: excavation → lane-held-dig kept; "a dig-mode source lock → lane-held-source" → a gate-tagged dig row reads lane-held-dig; "a pull's outbound row → lane-held-source" → lane-held-traffic (an outbound row shares with the outbound ask, so it is never the refuser); traffic, own rows, a later lane's dig, an unreadable sibling and unreadable-outranks kept
- mutation: `classifyLaneHoldCause` returning lane-held-dig only for a row tagged as an excavation · red at tip: `lane_hold_kind_test.go:108: classifyLaneHoldCause = "lane-held-traffic", want "lane-held-dig"`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `classifyLaneHoldCause`' `PIN:`, `docs/lanes.md`
- verified at: the commit that adds this row

### STALE — `TestAdmit_ForeignSourceLockRefusesUnderItsOwnName`
- test: `TestAdmit_ForeignSourceLockRefusesUnderItsOwnName` · pkg `shingocore/dispatch` · run `-run '^TestAdmit_ForeignSourceLockRefusesUnderItsOwnName$'` · `shingo-core/dispatch/lane_hold_kind_docker_test.go:201` @ `9cd24f7ef` · tags `docker`
- code: STALE (re-based and renamed `TestAdmit_AForeignDigRowRefusesAsADigWhateverItsTag`, same file and fixture; the same ruling: admission's split of a foreign dig row into lane-held-source and lane-dig-active lost its only non-excavation writer and was deleted)
- assertion map: the keep-out on a gate-tagged dig row kept, its cause lane-held-source → lane-dig-active; an excavation refused under lane-dig-active kept
- mutation: admission's dig arm asking `ExcavationOwner` in place of `DigOwner` · red at tip: `lane_hold_kind_docker_test.go:211: admitted=true cause="" against another order's dig row, want refused with "lane-dig-active"`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: admission's `PIN:`, `CauseLaneHeldSource`'s `PIN:` (now `TestAdmit_AStoreWaitsBehindAPullsSourceHold`), `docs/lanes.md`
- verified at: the commit that adds this row

### STALE — `TestDigExclusion_SourceLockDivertsToTheFreeLane`
- test: `TestDigExclusion_SourceLockDivertsToTheFreeLane` · pkg `shingocore/dispatch` · run `-run '^TestDigExclusion_SourceLockDivertsToTheFreeLane$'` · `shingo-core/dispatch/dig_blind_pins_docker_test.go:164` @ `413f11bad` · tags `docker`
- code: STALE (renamed `TestDigExclusion_TheDigRowAloneDivertsToTheFreeLane`, same file, body and fixture; the owner's ruling of 2026-12-14, "why doesnt it all follow the same machinery?": an in-lane move takes the shared outbound hold, so no order's source hold is a dig row and the "source lock" the name described is no longer written. Its fixture was always the lane lock's own row (`LaneLock.TryLock`, tagged as an excavation) with nothing claimed, so what it proves stands: the dig row alone hides a carrier the dig has not claimed)
- assertion map: every assertion kept, unchanged; the failure and log words say "dig row" and "dug-lane loop" for "source lock" and "source-lock loop"
- mutation: `bins.NotForeignDugArm` matching no row · red at tip: `dig_blind_pins_docker_test.go:187: tick 1 selected bin 2, in dig-held lane 5, while bin 4 sat equally diggable in a FREE lane. That is the dug-lane loop: nothing is claimed, so only the dig row can hide the carrier, ...`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `bins.NotForeignDugArm`'s doc and `PIN:`
- verified at: the commit that adds this row

### STALE — `TestOperatorStations_ReleaseNodeEmpty_Success`
- test: `TestOperatorStations_ReleaseNodeEmpty_Success` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_ReleaseNodeEmpty_Success$'` · `shingo-edge/www/handlers_operator_stations_test.go:1157` @ `68b9afca` · tags `none`
- code: STALE (inverted and renamed `TestOperatorStations_ReleaseNodeEmpty_APostWithNoCountIsRefused`, same file; the owner's ruling of 2026-12-14, "The release that declares nothing: no page reaches it. Delete it.": `ReleaseNodeEmpty` and the route's no-count arm are deleted, and the route requires `partial_count`)
- assertion map: "a post with no body answers 200" → 400 with nothing released (the stub engine's `ReleaseNodeWithRemainingUOP` not called), for no body, an empty body and an actor alone. `TestOperatorStations_ReleaseNodeEmpty_ACountNamesItsActor` keeps the counted post's 200; the door walk's fixture for the route is re-based on the same ruling (400, nothing moved)
- mutation: none run · rewritten red against the route before the arm's deletion: `handlers_operator_stations_test.go:1195: status: got 200, want 400`, once per body
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBinsPage_CountShownOnEveryBinThatHasOne`
- test: `TestBinsPage_CountShownOnEveryBinThatHasOne` · pkg `shingocore/www` · run `-run '^TestBinsPage_CountShownOnEveryBinThatHasOne$'` · `shingo-core/www/handlers_bins_carried_docker_test.go:262` @ `60aa0b56` · tags `docker`
- code: STALE (inverted and renamed `TestBinsPage_OnlyABinWithAPartShowsACount`, same file and fixture; the owner's ruling of 2026-12-15: "The Bins page shows a dash, not a count, for a bin with no part, as it does for the other empty bins.")
- assertion map: "a payload-less bin at -3 shows -3" → it shows the dash, sorts as 0 with the other empty bins, and its stored count is still -3; a loaded bin's count and an empty bin's dash are kept; a bin with a part at -4 shows -4 is added. The JavaScript twin's case in `bins.row.test.js` is inverted with it
- mutation: none run · rewritten red against the page before the change: `handlers_bins_carried_docker_test.go:212: no UoP cell sorted by 0 in row`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCancelReturn_ASpareLiftedOffItsSpotGoesToTheSourceNotTheSpot`
- test: `TestCancelReturn_ASpareLiftedOffItsSpotGoesToTheSourceNotTheSpot` · pkg `shingocore/engine` · run `-run '^TestCancelReturn_ASpareLiftedOffItsSpotGoesToTheSourceNotTheSpot$'` · `shingo-core/engine/cancel_return_staged_spare_docker_test.go:22` @ `896b4cbb` · tags `docker`
- code: STALE (inverted and renamed `TestCancelReturn_ASpareLiftedOffItsSpotGoesBackToTheSpot`, same file and fixture; the reorder-cancel shape's section 5, rule 1: a bin the order fetched goes back where the order first lifted it, if it can drop there. A spare's spot is not a line position, so the cancelled order's spare goes back onto its spot)
- assertion map: "the return goes to the claim's source slot, not the spot" → with the spot free it goes to the spot; with another bin on the spot it goes to the claim's source slot (the old answer, now the fall-through)
- mutation: `dispatch.Dispatcher.BinHome`'s fetched arm skipped · red at tip: `cancel_return_staged_spare_docker_test.go:46: the spare's return goes to KSS-S1, want KSS-SPOT (spot KSS-SPOT, claim's source KSS-GRP)`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer`
- test: `TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer` · pkg `shingocore/engine` · run `-run '^TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer$'` · `shingo-core/engine/cancel_return_test.go:60` @ `896b4cbb` · tags `none`
- code: STALE (moved, same name and body, to `shingocore/dispatch`'s `bin_home_test.go` with the function it pins: the cancel return's chooser moved into `dispatch.Dispatcher.BinHome`, and `ownProcessNodes` with it; its words say "process node" for "press")
- assertion map: every assertion kept, unchanged
- mutation: none run · the body and its subject are unchanged
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `ownProcessNodes`' `PIN:` resolves in its new package
- verified at: the commit that adds this row

### DEAD — `TestWaitingAtStage`
- test: `TestWaitingAtStage` · pkg `shingoedge/engine` · run `-run '^TestWaitingAtStage$'` · `shingo-edge/engine/cancel_staged_carrier_test.go:35` @ `896b4cbb` · tags `none`
- code: DEAD (its subject, `waitingAtStage`, is deleted with the Edge's staged-bin clean-up: Core takes a bin a cancelled or failed order set down short of its last drop home, `engine.returnSetDownBins` in shingo-core)
- assertion map: the steps reading of a two-robot supply's wait at staging → none: nothing on the Edge reads it
- mutation: none run · the function it called is gone
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCancelledAtItsStagingWait_SendsTheCarrierBack`
- test: `TestCancelledAtItsStagingWait_SendsTheCarrierBack` · pkg `shingoedge/engine` · run `-run '^TestCancelledAtItsStagingWait_SendsTheCarrierBack$'` · `shingo-edge/engine/cancel_staged_carrier_test.go:76` @ `896b4cbb` · tags `none`
- code: STALE (inverted into `TestFollowOns_ACancelAtTheStagingWaitLeavesTheCarrierToCore`: the Edge's send-back is deleted, and Core's set-down return takes the carrier home)
- assertion map: "one move STG-1 -> SRC-LOADER" → no move off STG-1 after the status event, Core's tell and notice, an older Core's cancel and the reconciler's pass
- mutation: a move off staging made on the status event, the notice and the reconciler's pass · red at tip: `order_follow_ons_test.go:362: the demand reconciler's pass: 1 move(s) off STG-1`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCancelledAtItsStagingWait_OnlyThatCase`
- test: `TestCancelledAtItsStagingWait_OnlyThatCase` · pkg `shingoedge/engine` · run `-run '^TestCancelledAtItsStagingWait_OnlyThatCase$'` · `shingo-edge/engine/cancel_staged_carrier_test.go:113` @ `896b4cbb` · tags `none`
- code: DEAD (pinned which status changes `carrierLeftWaiting` answered; the function is deleted with the clean-up, so no status change sends a carrier back)
- assertion map: the three non-cases → none: no case sends one
- mutation: none run · the function it called is gone
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCancelledAtItsStagingWait_LeavesAKeepStagedSpare`
- test: `TestCancelledAtItsStagingWait_LeavesAKeepStagedSpare` · pkg `shingoedge/engine` · run `-run '^TestCancelledAtItsStagingWait_LeavesAKeepStagedSpare$'` · `shingo-edge/engine/cancel_staged_carrier_test.go:137` @ `896b4cbb` · tags `none`
- code: DEAD (pinned that the Edge's send-back skipped a keep-staged spot; the send-back is deleted. Core's set-down return does not know kept spots, so a carrier a cancel left set down on a kept spot now goes home: a question for the lead in the lane's report)
- assertion map: "a carrier on the keep-staged spot reads as not stranded" → none on the Edge
- mutation: none run · the function it called is gone
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCancelledAtItsStagingWait_TheFloorSendsTheCarrierBack`
- test: `TestCancelledAtItsStagingWait_TheFloorSendsTheCarrierBack` · pkg `shingoedge/engine` · run `-run '^TestCancelledAtItsStagingWait_TheFloorSendsTheCarrierBack$'` · `shingo-edge/engine/cancel_staged_carrier_test.go:158` @ `896b4cbb` · tags `none`
- code: STALE (inverted into `TestFollowOns_ACancelAtTheStagingWaitLeavesTheCarrierToCore`'s reconciler pass in each case: the floor `returnCarriersLeftWaiting` and its read `CancelledAtAWaitWithNothingSince` are deleted; Core's stranded sweep makes a missing set-down return)
- assertion map: "two reconciler passes make one move" → a reconciler pass makes none
- mutation: a move off staging made on the reconciler's pass · red at tip: `order_follow_ons_test.go:381: the demand reconciler's pass: 1 move(s) off STG-1`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFollowOns_CoresCancelledNoticeSendsTheWaitingCarrierBackOnce`
- test: `TestFollowOns_CoresCancelledNoticeSendsTheWaitingCarrierBackOnce` · pkg `shingoedge/engine` · run `-run '^TestFollowOns_CoresCancelledNoticeSendsTheWaitingCarrierBackOnce$'` · `shingo-edge/engine/order_follow_ons_test.go:328` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestFollowOns_ACancelAtTheStagingWaitLeavesTheCarrierToCore`, same file and fixture: the follow-on on Core's order.cancelled, `onCancelledMessage`, is deleted with the clean-up)
- assertion map: "one carrier back on the notice, none on the tell or the reply" → none on any of them; the trail of status events and the history rows are kept
- mutation: a move off staging made on the status event · red at tip: `order_follow_ons_test.go:362`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSingleRobotCancel_FinishesTheParkedBinsTrip`
- test: `TestSingleRobotCancel_FinishesTheParkedBinsTrip` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotCancel_FinishesTheParkedBinsTrip$'` · `shingo-edge/engine/single_robot_cancel_park_test.go:37` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestSingleRobotCancel_LeavesTheParkedBinToCore`, same file and fixture: `finishParkedTrips` is deleted, and Core's set-down return takes the parked bin home by its section 5 rules)
- assertion map: "one move off outbound staging to KSCO-DEST" → no move off outbound staging
- mutation: a move off either staging made at the cancel · red at tip: `single_robot_cancel_park_test.go:73: the cancel moved [KSCO-OUT-L1->X]`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestSingleRobotCancel_NothingParkedMovesNothing`
- test: `TestSingleRobotCancel_NothingParkedMovesNothing` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotCancel_NothingParkedMovesNothing$'` · `shingo-edge/engine/single_robot_cancel_park_test.go:95` @ `896b4cbb` · tags `none`
- code: DEAD (the cancel makes no move off staging in any case now; `TestSingleRobotCancel_LeavesTheParkedBinToCore` pins the case with a bin there)
- assertion map: "no move with nothing parked" → covered by the case with a bin parked
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestTwoRobotCancel_MovesNothingOffStaging`
- test: `TestTwoRobotCancel_MovesNothingOffStaging` · pkg `shingoedge/engine` · run `-run '^TestTwoRobotCancel_MovesNothingOffStaging$'` · `shingo-edge/engine/single_robot_cancel_park_test.go:112` @ `896b4cbb` · tags `none`
- code: DEAD (pinned that the park reading skipped a two-robot changeover; the reading is deleted and the cancel moves nothing off staging for any mode)
- assertion map: "no move off inbound staging" → covered by `TestSingleRobotCancel_LeavesTheStagedBinToCore`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSingleRobotCancel_SendsTheStagedBinBack`
- test: `TestSingleRobotCancel_SendsTheStagedBinBack` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotCancel_SendsTheStagedBinBack$'` · `shingo-edge/engine/single_robot_cancel_park_test.go:134` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestSingleRobotCancel_LeavesTheStagedBinToCore`, same file and fixture: the staged bin goes home by Core's set-down return)
- assertion map: "one move off inbound staging to SRC-NEW" → no move off inbound staging
- mutation: a move off either staging made at the cancel · red at tip: `single_robot_cancel_park_test.go:112: the cancel moved [SPOT->X]`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestSingleRobotCancel_StageNotYetFlownMovesNothing`
- test: `TestSingleRobotCancel_StageNotYetFlownMovesNothing` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotCancel_StageNotYetFlownMovesNothing$'` · `shingo-edge/engine/single_robot_cancel_park_test.go:181` @ `896b4cbb` · tags `none`
- code: DEAD (pinned the park reading's `flown` gate; the reading is deleted)
- assertion map: "no move for a stage not yet flown" → no move in any case
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSingleRobotRequest_MovesABinLeftOnOutboundStaging`
- test: `TestSingleRobotRequest_MovesABinLeftOnOutboundStaging` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotRequest_MovesABinLeftOnOutboundStaging$'` · `shingo-edge/engine/single_robot_request_park_test.go:86` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestSingleRobotRequest_LeavesOutboundStagingToCore`, same file and fixture: `clearStrandedPark` and the request's read of outbound staging are deleted)
- assertion map: "one move to the outbound destination" → none; the swap legs and the no-node-bins-call assertions are kept
- mutation: a move off outbound staging made at the request · red at tip: `single_robot_request_park_test.go:108: the request moved [KS-OUT->KS-DEST]`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestSingleRobotRequest_ABinAlreadyLeavingIsLeft`
- test: `TestSingleRobotRequest_ABinAlreadyLeavingIsLeft` · pkg `shingoedge/engine` · run `-run '^TestSingleRobotRequest_ABinAlreadyLeavingIsLeft$'` · `shingo-edge/engine/single_robot_request_park_test.go:140` @ `896b4cbb` · tags `none`
- code: DEAD (pinned `clearStrandedPark`'s live-move guard; the function and the door it used, `CreateMoveOrderCarrying`, are deleted)
- assertion map: "the move already going is not sent twice" → no request moves anything off outbound staging
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestTwoRobotRequest_LeavesOutboundStagingAlone`
- test: `TestTwoRobotRequest_LeavesOutboundStagingAlone` · pkg `shingoedge/engine` · run `-run '^TestTwoRobotRequest_LeavesOutboundStagingAlone$'` · `shingo-edge/engine/single_robot_request_park_test.go:154` @ `896b4cbb` · tags `none`
- code: DEAD (pinned that a two-robot request did not read or move outbound staging; no request does now)
- assertion map: "no move, no read of outbound staging" → covered by `TestSingleRobotRequest_LeavesOutboundStagingToCore`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRequestEmptyBin_MovesABinLeftOnOutboundStaging`
- test: `TestRequestEmptyBin_MovesABinLeftOnOutboundStaging` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_MovesABinLeftOnOutboundStaging$'` · `shingo-edge/engine/request_empty_bin_door_test.go:63` @ `896b4cbb` · tags `none`
- code: DEAD (pinned `clearStrandedPark` at the empty-bin door; the function is deleted)
- assertion map: "one move to the outbound destination" → none; the produce request path is pinned by `TestSingleRobotRequest_LeavesOutboundStagingToCore`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestReorderHold_Rank`
- test: `TestReorderHold_Rank` · pkg `shingoedge/domain` · run `-run '^TestReorderHold_Rank$'` · `shingo-edge/domain/reorder_hold_test.go:64` @ `896b4cbb` · tags `none`
- code: STALE (renamed `TestKeeperHold_Rank`, `shingo-edge/domain/keeper_state_test.go`; the reorder-cancel build's stage 4: a position's hold moved onto its keeper row, `domain.KeeperHold`, and the stored kinds are a retry, idle and a person's hold for paused, off and a person's off)
- assertion map: none and an unknown word rank 0 kept, and the decided kinds (the line's switch, the count) added at 0; "paused < off < a person's off" → retry < idle < a person's hold
- mutation: `KeeperHolds` in the order idle, retry, person · rewritten red at tip: `go test -count=1 -run '^TestKeeperHold_Rank$' ./domain/` → `keeper_state_test.go:117: "retry" ranks 2, want 1 (retry < idle < a person's)`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFlipAutoReorder_OffAndOnAtEveryPosition`
- test: `TestFlipAutoReorder_OffAndOnAtEveryPosition` · pkg `shingoedge/engine` · run `-run '^TestFlipAutoReorder_OffAndOnAtEveryPosition$'` · `shingo-edge/engine/auto_reorder_switch_test.go:22` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestFlipAutoReorder_TheSwitchWritesNothingIntoTheRows`, same file and fixture; the build's brief, stage 4 item 4: the line's switch is a setting the sweep reads, and turning it off or on writes nothing into the rows, so a person's hold outlives it)
- assertion map: "off is a person's off at every position, over any hold" → off holds every position through the line's setting (`HoldLineOff`) and each row is as it was; "on clears every hold, a person's off included" → on ends the line's hold and a person's hold at one position stands; "each flip is recorded, newest first" → the process row reads the newest flip, who, from where, stamped (`ListAutoReorderFlips` had no caller left outside the test and is deleted); "the sweep does not ask while it is off" kept
- mutation: `FlipAutoReorder` clearing the keeper rows when it turns the line on · rewritten red at tip: `go test -count=1 -run '^TestFlipAutoReorder_TheSwitchWritesNothingIntoTheRows$' ./engine/` → `auto_reorder_switch_test.go:70: after the switch on: position 1 holds "", want "person" as before`; and with `AutoReorderHeld` not reading the switch: `:63: a position with no hold of its own, the line switched off: held "", want the line's`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` lines of `engine/auto_reorder_switch.go`'s file comment and `processes.FlipAutoReorder`
- verified at: the commit that adds this row

### STALE — `TestGo_RequestClearsAPauseAndAnOffNotAPersonsOff`
- test: `TestGo_RequestClearsAPauseAndAnOffNotAPersonsOff` · pkg `shingoedge/engine` · run `-run '^TestGo_RequestClearsAPauseAndAnOffNotAPersonsOff$'` · `shingo-edge/engine/reorder_pause_test.go:125` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestGo_ARequestEndsEveryHoldButTheLines`, same file and fixture; the build's brief, stage 4 item 3 (answer 52): a person's REQUEST at a position restarts its keepers, a person's hold included; the line's switch is the line's, not the position's)
- assertion map: a pause and an off cleared kept (a retry and idle); "a person's off stays" → a person's hold ends; "the go is stamped" → the restart is stamped (`restarted_at`); "the sweep's own ask is not a go" kept; added: the line switched off stays off after the REQUEST
- mutation: the restart leaving a person's hold · rewritten red at tip: `go test -count=1 -run '^TestGo_ARequestEndsEveryHoldButTheLines$' ./engine/` → `reorder_pause_test.go:146: after REQUEST the position holds "person", want none`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestHoldReorder_RefusesAKindThatDoesNotHold`
- test: `TestHoldReorder_RefusesAKindThatDoesNotHold` · pkg `shingoedge/engine` · run `-run '^TestHoldReorder_RefusesAKindThatDoesNotHold$'` · `shingo-edge/engine/reorder_hold_test.go:71` @ `896b4cbb` · tags `none`
- code: STALE (renamed `TestHoldKeeper_RefusesAKindThatDoesNotHold`, `shingo-edge/engine/keeper_state_test.go`; the write is `processes.HoldKeeper`, on the keeper row)
- assertion map: none and an unknown word refused kept; added: the two decided kinds (the line's switch, the count), which no row stores
- mutation: `HoldKeeper` without its rank check · rewritten red at tip: `go test -count=1 -run '^TestHoldKeeper_RefusesAKindThatDoesNotHold$' ./engine/` → `keeper_state_test.go:98: HoldKeeper("") wrote; it is not a hold` (and the same for "line_off", "count" and "snoozed")
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestHoldReorder_TheRankNeverStepsDown`
- test: `TestHoldReorder_TheRankNeverStepsDown` · pkg `shingoedge/engine` · run `-run '^TestHoldReorder_TheRankNeverStepsDown$'` · `shingo-edge/engine/reorder_hold_test.go:30` @ `896b4cbb` · tags `none`
- code: STALE (renamed `TestHoldKeeper_TheRankNeverStepsDown`, `shingo-edge/engine/keeper_state_test.go`; the write is `processes.HoldKeeper`, one row per position and keeper)
- assertion map: every pair of kinds, the write landing only at or above the held rank, both runtime reads reading kind, stamp and who back, and equal kinds restamping, kept; added: for each keeper, the other keeper's row untouched
- mutation: `HoldKeeper`'s rank guard always true · rewritten red at tip: `go test -count=1 -run '^TestHoldKeeper_TheRankNeverStepsDown$' ./engine/` → `keeper_state_test.go:68: "idle" over "person" wrote = true, want false`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `processes.HoldKeeper`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestSpotPause_FromTheRows`
- test: `TestSpotPause_FromTheRows` · pkg `shingoedge/engine` · run `-run '^TestSpotPause_FromTheRows$'` · `shingo-edge/engine/keep_staged_decide_test.go:77` @ `896b4cbb` · tags `none`
- code: STALE (the keep-staged keeper's stop is stored on its keeper row, not decided from the line's orders on each pass; the build's brief, stage 4 item 1. The decision from the rows survives once, in v75's move of today's stops, pinned by `TestV75_TodaysHoldsMoveAndTheColumnsGo`; which keeper an order's end holds is `TestKeeperOf_TheSpotsOrdersAreKeepStagedsAndTheRestTheLines`, same file)
- assertion map: "any cancel pauses" → a person's cancel of a refill holds keep-staged as a person's (`TestKeepStagedKeeper_APersonsCancelOfARefillHoldsOnlyKeepStaged`), and a failure, a skip and Core's own cancel hold it for a retry (`TestKeepStagedKeeper_EndedRefillIsNotRecreated`); "a REQUEST re-arms" → `TestKeepStagedKeeper_CancelPausesAndRequestResumes`; "a resume stamp no earlier than the end re-arms", "a later order of the line re-arms", "a later claim save re-arms" → v75's move leaves no hold for each (`TestV75_TodaysHoldsMoveAndTheColumnsGo`, nodes 3, 4 and 5); after v75 a claim save is no restart
- mutation: v75's move ignoring the resume stamp (`v75KeptLine.stopped` returning true) · red at tip: `go test -count=1 -run '^TestV75' ./store/` → `migration_v75_test.go:124: the keeper rows after v75:` (node 3 held), and `:205: positions "2 3 7" hold no resume stamp after down 75, want 2 7`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `keepSpotLocked`'s and `spotFactsOf`'s comments
- verified at: the commit that adds this row

### STALE — `TestApiOrders_AbortPausesThePositionsAutoReorder`
- test: `TestApiOrders_AbortPausesThePositionsAutoReorder` · pkg `shingoedge/www` · run `-run '^TestApiOrders_AbortPausesThePositionsAutoReorder$'` · `shingo-edge/www/handlers_api_orders_test.go:859` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestApiOrders_ACancelHoldsThePositionsAutoReorder`, same file and fixture; SHAPE section 6: a person's cancel holds the keeper as a person's, with no timer, until a person restarts it)
- assertion map: the cancel's 200 kept; "the position is paused" → the position's auto-reorder holds a person's hold
- mutation: `holdPersonAt` writing a retry · rewritten red at tip: `go test -count=1 -run '^TestApiOrders_ACancelHoldsThePositionsAutoReorder$' ./www/` → `handlers_api_orders_test.go:883: after a person's cancel the position holds "retry", want a person's hold`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBlockNodeSet_IncludesPositionsButNotUnchangedNodes`
- test: `TestBlockNodeSet_IncludesPositionsButNotUnchangedNodes` · pkg `shingoedge/engine` · run `-run '^TestBlockNodeSet_IncludesPositionsButNotUnchangedNodes$'` · `shingo-edge/engine/changeover_surface_test.go:69` @ `896b4cbb` · tags `none`
- code: STALE (renamed `TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse`, same file and fixture; SHAPE section 7: START no longer refuses an order in flight, it names the changing nodes and a changed press's positions to Core's look and act)
- assertion map: "the block set holds the changed node and its positions" → the ask set holds them; "not an unchanged node's positions" kept
- mutation: `askNodeSet` without the positions a changed press indexes over · rewritten red at tip: `go test -count=1 -run '^TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse$' ./engine/` → `changeover_surface_test.go:83: askNodeSet = [PLN_01], want the changed node PLN_01 and its position PLN_02`; and `TestChangeoverStart_CancelsAQueuedSwapsClearAndPrime` → `changeover_start_chain_test.go:57: the clear is submitted after START; want cancelled true`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `askNodeSet`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestCancelDoorPin_StartCancels`
- test: `TestCancelDoorPin_StartCancels` · pkg `shingoedge/engine` · run `-run '^TestCancelDoorPin_StartCancels$'` · `shingo-edge/engine/cancel_door_pin_test.go:460` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestCancelDoorPin_StartAsksNoCancel`, same file and fixture; SHAPE section 7: START cancels nothing itself, Core's act ends the order and its word is coded `not_needed`)
- assertion map: "START asks the cancel and queues it" → the order keeps its status with no cancel asked or queued, and Core is asked the act naming the node; "Core's word ends it and clears the slot" kept; "no toast for START's own cancel" → Core's cancel toasts as Core's
- mutation: START cancelling the orders at its changing nodes itself (`Manager.CancelOrder` in `decideStart`) · rewritten red at tip: `go test -count=1 -run '^TestCancelDoorPin_StartAsksNoCancel$' ./engine/` → `cancel_door_pin_test.go:475: the queued order reads queued sent=true ... after START, want queued with no cancel` and `:478: START: the Edge queued [...], want []`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverStart_CancelReportsWhatItCancelled`
- test: `TestChangeoverStart_CancelReportsWhatItCancelled` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_CancelReportsWhatItCancelled$'` · `shingo-edge/engine/changeover_cancel_start_test.go:199` @ `896b4cbb` · tags `none`
- code: STALE (`cancelPreDispatchAtParticipants` is deleted: the Edge cancels nothing at START. What the act takes away is Core's answer, each order with its verdict and why (`protocol.ChangeoverOrders`), pinned on Core by `TestChangeoverOrders_EachOrderByWhatItsRobotHasDone`, shown on the confirm by `TestChangeoverStart_UnconfirmedAnswersTheConfirm` and toasted per order by `TestCancelDoorPin_StartAsksNoCancel`)
- assertion map: "the cancel returns the IDs it cancelled" → Core's answer names each order it acts on; the unconfirmed START's 409 carries them (`orders`)
- mutation: the handler starting without the operator's confirm · red at tip: `go test -count=1 -run '^TestChangeoverStart_UnconfirmedAnswersTheConfirm$' ./www/` → `handlers_flow_test.go:592: status: got 200, want 409` and `:598: unconfirmed start orders = <nil>, want Core's one`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverStart_CancelsBothSwapSiblings`
- test: `TestChangeoverStart_CancelsBothSwapSiblings` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_CancelsBothSwapSiblings$'` · `shingo-edge/engine/changeover_cancel_start_test.go:107` @ `896b4cbb` · tags `none`
- code: STALE (replaced at stage 0 by `TestChangeoverStart_CancelsAQueuedLegsSiblingAtAnyStatus`, which this stage inverts as `TestChangeoverStart_TheEdgeCancelsNeitherLegOfAPair`, same file and fixture; SHAPE section 7: the pair rule is Core's (`resolveSwapPeer`), and the Edge cancels neither leg)
- assertion map: "both legs cancelled" → both legs as they were after START, the act left to Core
- mutation: START cancelling its changing nodes' orders itself · rewritten red at tip: `go test -count=1 -run '^TestChangeoverStart_TheEdgeCancelsNeitherLegOfAPair$' ./engine/` → `changeover_cancel_start_test.go:131: queued supply = cancelled, want queued: Core's act ends it`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverStart_CancelsPreDispatchAtParticipant`
- test: `TestChangeoverStart_CancelsPreDispatchAtParticipant` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_CancelsPreDispatchAtParticipant$'` · `shingo-edge/engine/changeover_cancel_start_test.go:76` @ `896b4cbb` · tags `none`
- code: STALE (inverted into `TestChangeoverStart_NothingInFlightRefusesIt`, same file and fixture, its queued and pending cases; SHAPE section 7: Core's act cancels an order no robot has yet, the Edge does not. That the act cancels it is `TestChangeoverStart_LeavesAnotherProcessAlone` and `TestChangeoverStart_ClearsTheRuntimeSlotItCancelled`, through testEngine's Core)
- assertion map: "a queued or pending order is cancelled by START" → START goes on and the order is as it was, with the one act asked for the changeover
- mutation: START cancelling its changing nodes' orders itself · rewritten red at tip: `go test -count=1 -run '^TestChangeoverStart_NothingInFlightRefusesIt$' ./engine/` → `changeover_cancel_start_test.go:93: the queued order is cancelled after START: the Edge cancels nothing, Core's act does` (and pending)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverStart_LeavesBlockingOrdersAlone`
- test: `TestChangeoverStart_LeavesBlockingOrdersAlone` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_LeavesBlockingOrdersAlone$'` · `shingo-edge/engine/changeover_cancel_start_test.go:167` @ `896b4cbb` · tags `none`
- code: STALE (inverted into `TestChangeoverStart_NothingInFlightRefusesIt`, same file and fixture, its in_transit, staged and faulted cases; SHAPE section 7: nothing in flight refuses START, Core acts on each order by what its robot has done)
- assertion map: "START refused" → START goes on; "the order left exactly as it was" kept (by the Edge); added: the one act asked
- mutation: `decideStart` refusing an order in flight at a changing node · rewritten red at tip: `go test -count=1 -run '^TestChangeoverStart_NothingInFlightRefusesIt$' ./engine/` → `changeover_cancel_start_test.go:90: START refused with a in_transit order at the node: order 1 in flight` (and staged, faulted)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay`
- test: `TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay$'` · `shingo-edge/engine/changeover_start_lift_only_test.go:124` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestChangeoverStart_CancelsAReleasedLiftNotYetLifted`, same file and fixture; SHAPE answer 49: an evac that has not lifted is the process's and is cancelled, so START goes on)
- assertion map: "START refused while the released lift is on its way" → START goes on and the lift is cancelled by Core's act; both seat cases kept
- mutation: `decideStart` refusing an order in flight at a changing node · rewritten red at tip: `go test -count=1 -run '^TestChangeoverStart_CancelsAReleasedLiftNotYetLifted$' ./engine/` → `changeover_start_lift_only_test.go:142: START refused while a released order is on its way to lift CO-NODE's bin: order 1 in flight`; Core's pick rule by `protocol.Arriving` reds `TestChangeoverOrders_EachOrderByWhatItsRobotHasDone` (co-evac-unlifted not picked)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_AFlyingRefillRefusesStart`
- test: `TestKeepStagedChangeover_AFlyingRefillRefusesStart` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_AFlyingRefillRefusesStart$'` · `shingo-edge/engine/keep_staged_changeover_test.go:612` @ `896b4cbb` · tags `none`
- code: STALE (replaced by `TestKeepStagedChangeover_ARefillOutIsCoresAtStart`, same file and fixture; SHAPE section 7: a refill out to a kept spot is Core's to act on at START, named in the ask with the changing nodes)
- assertion map: "START refused with a refill flying" → START goes on, no refill live after it, and the act named the line and the spot
- mutation: `askNodeSet` without the keep-staged spots · red at tip: `go test -count=1 -run '^TestKeepStagedChangeover_ARefillOutIsCoresAtStart$' ./engine/` → `keep_staged_changeover_test.go:674: live refills after START = map[L1:1], want none` and `:678: Core was asked [...Nodes:[L1]], want the act naming L1 and SPOT`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `askNodeSet`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart`
- test: `TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart$'` · `shingo-edge/engine/keep_staged_changeover_test.go:632` @ `896b4cbb` · tags `none`
- code: STALE (replaced by `TestKeepStagedChangeover_ARefillOutIsCoresAtStart`, same file and fixture; SHAPE section 7: Core's act, not the Edge, ends the queued refill)
- assertion map: "the Edge cancels the queued refill" → no refill live after START, the act naming the spot
- mutation: `askNodeSet` without the keep-staged spots · red at tip: as the row above (`keep_staged_changeover_test.go:674`, `:678`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `askNodeSet`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestStartChangeover_RefusesWhileNodeHasOrderInFlight`
- test: `TestStartChangeover_RefusesWhileNodeHasOrderInFlight` · pkg `shingoedge/engine` · run `-run '^TestStartChangeover_RefusesWhileNodeHasOrderInFlight$'` · `shingo-edge/engine/changeover_test.go:863` @ `896b4cbb` · tags `none`
- code: STALE (replaced by `TestChangeoverStart_NothingInFlightRefusesIt`, `changeover_cancel_start_test.go`; SHAPE section 7: nothing in flight refuses START)
- assertion map: "refused with an order in flight" → START goes on, the order as it was by the Edge, the one act asked
- mutation: `decideStart` refusing an order in flight at a changing node · red at tip: `go test -count=1 -run '^TestChangeoverStart_NothingInFlightRefusesIt$' ./engine/` → `changeover_cancel_start_test.go:90: START refused with a staged order at the node: order 1 in flight`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestStart_AStagedSwapOfTheReplacedPartSaysCancel`
- test: `TestStart_AStagedSwapOfTheReplacedPartSaysCancel` · pkg `shingoedge/engine` · run `-run '^TestStart_AStagedSwapOfTheReplacedPartSaysCancel$'` · `shingo-edge/engine/changeover_test.go:977` @ `896b4cbb` · tags `none`
- code: STALE (inverted and renamed `TestStart_AStagedSwapAsksToConfirm`, same file and fixture; SHAPE section 7: START asks the operator to confirm when Core would send a robot home with its bin, and a confirmed START goes on)
- assertion map: "START refused with 'Cancel it' or 'Release the wait'" → the unconfirmed START answers the confirm and has written nothing; added: the confirmed one starts
- mutation: START never asking to confirm · rewritten red at tip: `go test -count=1 -run '^TestStart_AStagedSwapAsksToConfirm$' ./engine/` → `changeover_test.go:931: START with a PART-NEW swap staged: <nil>, want the confirm` (and PART-OLD)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSimChangeover_ARefusalIsReadAsAPersonReadsIt`
- test: `TestSimChangeover_ARefusalIsReadAsAPersonReadsIt` · pkg `shingoedge/engine` · run `-tags sim -run '^TestSimChangeover_ARefusalIsReadAsAPersonReadsIt$'` · `shingo-edge/engine/sim_changeover_test.go:154` @ `896b4cbb` · tags `sim`
- code: STALE (same name, file and fixture, its cases rewritten; SHAPE section 7: nothing in flight refuses START, so the sim operator's reading of "a carrier is on its way" and "order N is staged" had no refusal left to read, and is deleted with `pressReleaseNow`)
- assertion map: "an order in transit at the node: START refused, waited out, pressed again once it lands" → another START of the process waiting on Core: refused, waited out, pressed again once it ends; "a faulted order at the node: refused and left" → a Core whose ack names no changeover ask: refused and left
- mutation: the operator leaving every refusal · red at tip: `go test -tags sim -count=1 -run '^TestSimChangeover_ARefusalIsReadAsAPersonReadsIt$' ./engine/` → `sim_changeover_test.go:188: after the refusal the run is 3, want 0`; waiting out every refusal → `sim_changeover_test.go:188: after the refusal the run is 0, want 3`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCancelDoorPin_ChangeoverCancel`
- test: `TestCancelDoorPin_ChangeoverCancel` · pkg `shingoedge/engine` · run `-run '^TestCancelDoorPin_ChangeoverCancel$'` · `shingo-edge/engine/cancel_door_pin_test.go:515` @ `cb4c2965` · tags `none`
- code: STALE (inverted in place, same name and fixture; SHAPE section 7: CANCEL does to the changeover's own orders what START does, through Core's act; the Edge cancels no order itself)
- assertion map: "each leg's cancel asked and queued, the leg keeping Core's status" → each leg keeps Core's status with no cancel asked or queued, and Core was asked the act for the changeover naming the position with no origin left alone; the row, style, slots and redirect assertions kept; "no toast" → Core's word, coded not_needed, toasted once for the swap; added: the task reads cancelled
- mutation: `CancelChangeover` keeping the changeover's origin on the ask (`ask.Origin = ""` removed) · red at tip: `go test -count=1 -run '^TestCancelDoorPin_ChangeoverCancel$' ./engine/` → both subtests `CANCEL asked Core ... want the act for changeover 1 naming P3-NODE, no origin left alone`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `CancelChangeover`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestCancelDoorPin_KeepStagedSpotCancels`
- test: `TestCancelDoorPin_KeepStagedSpotCancels` · pkg `shingoedge/engine` · run `-run '^TestCancelDoorPin_KeepStagedSpotCancels$'` · `shingo-edge/engine/cancel_door_pin_test.go:611` @ `cb4c2965` · tags `none`
- code: STALE (inverted and renamed `TestCancelDoorPin_KeepStagedSpotAsksNoCancel`, same file and fixtures; SHAPE section 7: Core's act ends the spot's return not yet flown; an order's end is the keeper's next decision point, stage 4)
- assertion map: "the return's cancel asked and queued first" → the return keeps its status with no cancel, nothing queued, the act naming SPOT; "nothing live after Core's word" kept; "the keeper waits after the legs' ends" → the cancel orders nothing and drops what it turned away (kept), and Core's word ending the legs orders the staying part's refill behind the spare that is leaving; the sweep orders no second
- mutation: the completion never running the keeper (`handleNodeOrderCompleted`'s `kickKeepSpot` skipped) · red at tip: `go test -count=1 -run '^TestCancelDoorPin_KeepStagedSpotAsksNoCancel$' ./engine/` → `the_return_flying_is_left,_and_the_keeper_refills_at_Core's_word` red
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `handleNodeOrderCompleted`'s `PIN:`
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_CancelCountsAReturnAlreadyFlying`
- test: `TestKeepStagedChangeover_CancelCountsAReturnAlreadyFlying` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_CancelCountsAReturnAlreadyFlying$'` · `shingo-edge/engine/keep_staged_landing_test.go:197` @ `cb4c2965` · tags `none`
- code: STALE (rewritten in place, same name and fixture; stage 4: Core's act ending the legs, coded not_needed and holding no keeper, is the keeper's next decision point)
- assertion map: "one return, the flying one" kept; "no refill after the cancel; one PART-OLD after the keeper's pass" → one PART-OLD refill at Core's word, and still one after the sweep; added: no leg live after the cancel
- mutation: the CANCEL's act never queued · red at tip: `fixture: 2 legs live after the cancel, want Core's act to have ended them`; and `kickKeepSpot` skipped → `PART-OLD refills at Core's word = 0, want 1`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots`
- test: `TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots$/^a_cancel$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:340` @ `cb4c2965` · tags `none`
- code: STALE (the `a cancel` subtest rewritten; `a start` unchanged)
- assertion map: "no refill once the cancel let go" kept, with Core's act ending nothing (`pickNothing`); "the keeper's one PART-OLD after the sweep" → the keeper's one PART-OLD at Core's word ending the legs, by hand, and still one after the sweep
- mutation: `kickKeepSpot` skipped · red at tip: `a_cancel` → `refills at Core's word = [], want the keeper's one for PART-OLD`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedLanding_FlownIncomingRefillAfterCancelGoesBack`
- test: `TestKeepStagedLanding_FlownIncomingRefillAfterCancelGoesBack` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedLanding_FlownIncomingRefillAfterCancelGoesBack$'` · `shingo-edge/engine/keep_staged_landing_test.go:113` @ `cb4c2965` · tags `none`
- code: STALE (split and renamed `TestKeepStagedLanding_FlownIncomingRefillAtCancel`, same file and fixture; SHAPE section 7: CANCEL's act on Core ends a flown refill to the spot, its recovery taking the bin home)
- assertion map: "the flown refill survives the cancel, lands and goes back to its source carrying its part" → `<role>/of the changeover's episode, Core's act ends it` (a refill the keeper made behind the changeover's live leg carries its episode, `liftingOrigin`): the refill ended, no return ordered; the old assertions kept in `<role>/of no episode, it lands and goes back`: the act takes the changeover's own orders alone (`ChangeoverAsk.OnlyOrigin`), so Core leaves it (before `OnlyOrigin` the subtest was `landed before the act, it goes back`, under `pickNothing`)
- mutation: the CANCEL's act never queued · red: both episode subtests → `the flown refill reads ... status:in_transit ... want ended by Core's act`; CANCEL's ask with no origin (`Origin ""`, no `OnlyOrigin`) · red: both no-episode subtests → `fixture: no incoming-style refill survived the cancel in flight`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing`
- test: `TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing$'` · `shingo-edge/engine/keep_staged_landing_test.go:156` @ `cb4c2965` · tags `none`
- code: STALE (fixture only: Core's act names nothing, `pickNothing`, so the flown refill lands; with Core's act ending it there is no landing to count)
- assertion map: every assertion kept, unchanged
- mutation: none new; the fixture's reason is the row above's flip
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKanbanPin_CancelLeavesAnotherFlowsOrderLive`
- test: `TestKanbanPin_CancelLeavesAnotherFlowsOrderLive` · pkg `shingoedge/engine` · run `-run '^TestKanbanPin_CancelLeavesAnotherFlowsOrderLive$'` · `shingo-edge/engine/kanban_pins_changeover_test.go:229` @ `cb4c2965` · tags `none`
- code: STALE (inverted and renamed `TestKanbanPin_CancelEndsAnotherFlowsOrderAtAChangingNode`, same file and fixture, while CANCEL's act left no origin alone; flipped back under its own name when the act took the changeover's own orders alone, `ChangeoverAsk.OnlyOrigin`, lead's decision 83)
- assertion map: "the other flow's order queued after the cancel" → cancelled by Core's act → queued again: the act takes the changeover's own orders alone
- mutation: (first flip) the CANCEL's act never queued · red: `the other flow's order = queued after cancel, want cancelled by Core's act`; (flip back) CANCEL's ask with no origin, `Origin ""` and no `OnlyOrigin` · red: `the other flow's order = cancelled after cancel, want queued: the act takes the changeover's own alone`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRobot3_ACancelledChangeoverAbortsTheCarrierNotYetFlown`
- test: `TestRobot3_ACancelledChangeoverAbortsTheCarrierNotYetFlown` · pkg `shingoedge/engine` · run `-run '^TestRobot3_ACancelledChangeoverAbortsTheCarrierNotYetFlown$'` · `shingo-edge/engine/robot3_follow_on_test.go:185` @ `cb4c2965` · tags `none`
- code: STALE (its function, `abortCarriersComingBehindFronts`, is deleted: Core's act on the positions START stored as indexed over ends a carrier coming behind a front; pinned by `TestChangeoverCancel_ThroughCoresAct` in `changeover_cancel_act_test.go`)
- assertion map: "the carrier not yet flown aborted; the moving one and the order to the line left" → the act names the stored indexed-over position (`CO-INDEX-B`); which order Core ends there is Core's (`dispatch.ChangeoverOrders`)
- mutation: `changeoverAskOfOpen` without the stored positions · red at tip: `TestChangeoverCancel_ThroughCoresAct` → `Core was asked [{... Nodes:[CO-NODE]}], want the act ... naming CO-NODE and CO-INDEX-B`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused`
- test: `TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused$'` · `shingo-edge/www/handlers_operator_stations_test.go:1506` @ `cb4c2965` · tags `none`
- code: STALE (fixture only: the engine is told Core answers every ask kind, as CANCEL now needs Core's act; nobody answers, so the `cancelled` case waits AskWait)
- assertion map: every assertion kept, unchanged
- mutation: none new
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestScenario_KeepStagedCell_CallChangeoverCancel`
- test: `TestScenario_KeepStagedCell_CallChangeoverCancel` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_KeepStagedCell_CallChangeoverCancel$'` · `integration/scenarios/keep_staged_cell_test.go:67` @ `cb4c2965` · tags `docker`
- code: STALE (part 3 inverted: CANCEL goes through Core's act, which ends an order whose robot has lifted nothing, so the spare's return with a robot on it is cancelled and the spare stays on the spot; the keeper orders nothing; the landing and the keeper's refill after it are gone with the landing)
- assertion map: "the flown return still landing" → the return cancelled at Core and the spare on the spot; "the cancel made nothing" kept; "the keeper's one refill after the landing" → dropped (no landing)
- mutation: the keeper's `actOutAt` guard off · red at tip: `the cancel made legs=0 refills=1 returns=0, want nothing: the spare stays on the spot`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestScenario_KeepStagedRecovery_AfterCancelledChangeover`
- test: `TestScenario_KeepStagedRecovery_AfterCancelledChangeover` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_KeepStagedRecovery_AfterCancelledChangeover$'` · `integration/scenarios/keep_staged_recovery_test.go` @ `cb4c2965` · tags `docker`
- code: STALE (CANCEL goes through Core's act: a robot at its wait is sent home with its bins (dispatch.RedirectHome), and a bin a cancelled leg set down short goes home by Core's set-down return. Moment f now runs the robots sent home to the end (`ksrSentHomeArrive`); the end state takes a delivered Core return of B as done, as it already did for any other part)
- assertion map: "no live Core order for B" → none but a delivered return (`RecoversOrderID`), which waits for the delivered-order auto-confirm
- mutation: at tip without the two changes · red: moments d and g `Core order 5 (move KSR-SPOT->KSR-MKT-B-1) for B is still delivered`; moment f `timed out waiting for: REQUEST: the swap's legs with the fleet` (B on the spot, claimed by the leg sent home)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused`
- test: `TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused$'` · `shingo-edge/www/handlers_operator_stations_test.go:1506` @ `6b00dfe2` · tags `none`
- code: STALE (its `cancelled` case ended the changeover with a CANCEL no Core answered, which cancelled once the tap's wait ran out; CANCEL now applies on Core's answer to its act, so the case gives that answer late, `cancelAnsweredLate`)
- assertion map: unchanged: the door answers 400 naming the cancel and broadcasts nothing
- mutation: the answer's applier reads no CANCEL (`applyChangeoverAct` ignoring `OnlyOrigin`) · red: `cancelled` → `status: got 200, want 400`, `broadcasts = 1, want none`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_CancelChangeover_AsRedirect`
- test: `TestOperatorStations_CancelChangeover_AsRedirect` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_CancelChangeover_AsRedirect$'` · `shingo-edge/www/handlers_operator_stations_test.go:1414` @ `03bc2613` · tags `none`
- code: DEAD (pinned the CANCEL door's `next_style_id`, the one-press cancel-and-start-another; no screen ever sent it, and the field, its engine arm and its `redirected` answer are deleted)
- assertion map: "a body naming next_style_id answers action redirected" → none; the plain CANCEL door is pinned by `TestOperatorStations_CancelChangeover_Success` and `TestOperatorStations_CancelChangeover_UnconfirmedAnswersTheConfirm`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCancelDoorPin_ChangeoverCancel`
- test: `TestCancelDoorPin_ChangeoverCancel` · pkg `shingoedge/engine` · run `-run '^TestCancelDoorPin_ChangeoverCancel$'` · `shingo-edge/engine/cancel_door_pin_test.go:527` @ `03bc2613` · tags `none`
- code: STALE (its `redirect=true` subtest drove `CancelProcessChangeoverRedirect`, deleted with the one-press cancel-and-start-another; the plain CANCEL is now the whole test)
- assertion map: every assertion of the `redirect=false` subtest kept, unchanged; the redirect subtest's "the next changeover is open to the third style" → none
- mutation: none new
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestChangeoverBlockerNeverSaysInFlightAboutAQueuedOrder`
- test: `TestChangeoverBlockerNeverSaysInFlightAboutAQueuedOrder` · pkg `shingoedge/engine` · run `-run '^TestChangeoverBlockerNeverSaysInFlightAboutAQueuedOrder$'` · `shingo-edge/engine/changeover_test.go:946` @ `03bc2613` · tags `none`
- code: DEAD (drove `changeoverBlockerFor` over every blocking status; its staged and in-flight arms had no caller but this test, and the function is deleted; the faulted sentence, its one production use, is inlined in `sendBackAtStart`)
- assertion map: "the faulted blocker names the fault" → `TestChangeoverStart_SendBackFaultedNamesTheFault`; "queued does not block" → `protocol.TestBlocksChangeoverStartMembership`; "the staged blocker names the release remedy" → none (no production path renders it)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestAbandon_PlainCancelsSupplyAndSettlesTask`
- test: `TestAbandon_PlainCancelsSupplyAndSettlesTask` · pkg `shingoedge/engine` · run `-run '^TestAbandon_PlainCancelsSupplyAndSettlesTask$'` · `shingo-edge/engine/changeover_abandon_test.go:122` @ `03bc2613` · tags `none`
- code: DEAD (pinned ABANDON's plain cancel of a supply parked for material; ABANDON (`AbandonChangeoverSupply`), its door and its buttons are deleted (answer 59))
- assertion map: "the supply's cancel asks Core with the ordinary reason; the evac is not cancelled by the Edge; the task lands abandoned with a note" → none (no sender left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestAbandon_RefusedWhileEvacInFlight`
- test: `TestAbandon_RefusedWhileEvacInFlight` · pkg `shingoedge/engine` · run `-run '^TestAbandon_RefusedWhileEvacInFlight$'` · `shingo-edge/engine/changeover_abandon_test.go:160` @ `03bc2613` · tags `none`
- code: DEAD (pinned ABANDON's refusal while the partner evac is with the fleet (`ErrPartnerInFlight`); ABANDON and the refusal are deleted (answer 59))
- assertion map: "a plain abandon is refused while the evac moves, nothing cancelled" → none (no sender left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestAbandon_AcceptHalfSwapReason`
- test: `TestAbandon_AcceptHalfSwapReason` · pkg `shingoedge/engine` · run `-run '^TestAbandon_AcceptHalfSwapReason$'` · `shingo-edge/engine/changeover_abandon_test.go:185` @ `03bc2613` · tags `none`
- code: DEAD (pinned Accept Half-Swap's cancel reason `protocol.CancelReasonAcceptHalfSwap`; the Edge's button and sender are deleted (answer 59, decision 51))
- assertion map: "the Edge sends the accept_half_swap reason" → none (no sender left); Core's reading of the reason from an older Edge → `TestSwapPeerTerminal_Abandoned_LeavesPartner` (shingocore/dispatch), unchanged
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestAbandon_Guards`
- test: `TestAbandon_Guards` · pkg `shingoedge/engine` · run `-run '^TestAbandon_Guards$'` · `shingo-edge/engine/changeover_abandon_test.go:214` @ `03bc2613` · tags `none`
- code: DEAD (pinned ABANDON's guards (task not awaiting material, supply moving); ABANDON is deleted (answer 59))
- assertion map: "ABANDON refuses before any cancel" → none (no sender left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestAwaitingMaterial_BlocksGateUntilAbandon`
- test: `TestAwaitingMaterial_BlocksGateUntilAbandon` · pkg `shingoedge/engine` · run `-run '^TestAwaitingMaterial_BlocksGateUntilAbandon$'` · `shingo-edge/engine/changeover_abandon_test.go:239` @ `03bc2613` · tags `none`
- code: DEAD (drove ABANDON to open the cutover gate past a task awaiting material; ABANDON is deleted (answer 59))
- assertion map: "awaiting_material blocks the gate" → `TestNodeTaskState_AwaitingMaterialIsNeverTerminal` (shingoedge/domain; the gate reads `IsTerminal`); "ABANDON opens it" → none
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestCancelDoorPin_Abandon`
- test: `TestCancelDoorPin_Abandon` · pkg `shingoedge/engine` · run `-run '^TestCancelDoorPin_Abandon$'` · `shingo-edge/engine/cancel_door_pin_test.go:225` @ `03bc2613` · tags `none`
- code: DEAD (the cancel door pin of ABANDON; ABANDON is deleted (answer 59), and with it the orphan handler's arm that kept ABANDON's note when Core ended the supply)
- assertion map: every assertion → none (no sender left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestAbandonRefusal`
- test: `TestAbandonRefusal` · pkg `shingoedge/domain` · run `-run '^TestAbandonRefusal$'` · `shingo-edge/domain/changeover_abandon_test.go:14` @ `03bc2613` · tags `none`
- code: DEAD (pinned `domain.AbandonRefusal`, the one rule ABANDON and the station's `can_skip` read; both readers and the rule are deleted (answer 59))
- assertion map: every assertion → none (no reader left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
### DEAD — `TestCanSkipChangeoverStep`
- test: `TestCanSkipChangeoverStep` · pkg `shingoedge/service` · run `-run '^TestCanSkipChangeoverStep$'` · `shingo-edge/service/station_skip_step_test.go:14` @ `03bc2613` · tags `none`
- code: DEAD (pinned the station view's `can_skip`, which offered ABANDON - SKIP THIS STEP; the field, its JS reader and the button are deleted (answer 59))
- assertion map: every assertion → none (no reader left)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeover_NodeAndStationTaskMutations`
- test: `TestChangeover_NodeAndStationTaskMutations` · pkg `shingoedge/service` · run `-run '^TestChangeover_NodeAndStationTaskMutations$'` · `shingo-edge/service/changeover_service_test.go:187` @ `03bc2613` · tags `none`
- code: STALE (renamed `TestChangeover_NodeTaskMutations`: its station-task half read and wrote the changeover_station_tasks record, which nothing writes or reads now; the Changeover page's station badge is derived from the node tasks)
- assertion map: "the station task's state round-trips" → none (no record); every node-task assertion kept, unchanged, in `TestChangeover_NodeTaskMutations`; the station badge → `TestStationBadge`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse`
- test: `TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse` · pkg `shingoedge/engine` · run `-run '^TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse$'` · `shingo-edge/engine/changeover_surface_test.go:68` @ `a9b1eaca` · tags `none`
- code: STRENGTHEN (in place, same name; SHAPE section 7 step 2, "the changing positions and changing spots together": START's ask names only the keep-staged spots the changeover changes, `spotChange.changes`, where it named every spot either style keeps)
- assertion map: "the changed node and its position, not the unchanged node's" kept; added: the changed node's spot is in the set, the spot an unchanged node keeps in both styles is not, and an unchanged node's spot that moves between the styles is, at both ends
- mutation: `askNodeSet` naming every spot (`if true || ch.changes(changing)`) · red: `changeover_surface_test.go:92: askNodeSet = [PLN_01 PLN_02 SPOT_01 SPOT_04 SPOT_06A SPOT_06B], want ...`; `spotChange.changes` reading only the lines (no moved spot) · red: `askNodeSet = [PLN_01 PLN_02 SPOT_01], want ... PLN_06's moved spot, both ends`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `askNodeSet`'s `PIN:` names `TestKeepStagedChangeover_OnlyAChangingLinesSpotIsCoresAtStart` in place of `TestKeepStagedChangeover_ARefillOutIsCoresAtStart`, which holds a changing line's spot and is unchanged
- verified at: the commit that adds this row

### STALE — `TestPlanChangeoverFrom_AgreesWithPlanChangeover`
- test: `TestPlanChangeoverFrom_AgreesWithPlanChangeover` · pkg `shingoedge/engine` · run `-run '^TestPlanChangeoverFrom_AgreesWithPlanChangeover$'` · `shingo-edge/engine/flow_seam_test.go:77` @ `d266a356` · tags `none`
- code: STALE (rewritten in place, same name: its `materialize=true` arm drove `planChangeover(…, true)`, a door with no production caller since CONFIRM decides before it writes, `seatPlan`; the parameter is gone from `planChangeover` and `planChangeoverFrom`, and what the arm held is moved to `TestSeatPlan_ChangesThePlanOnlyByTheRowsItMade`, same file)
- assertion map: "the two doors plan alike, materialize=false" kept, for every seeded shape; "the two doors plan alike, materialize=true" (the first door writes the marked press's rows, the second plans over them) → the plan `seatPlan` leaves is reflect.DeepEqual to the plan made once the rows exist, for every seeded shape; added: at least one shape makes a row, or the run fails
- mutation: `seatPlan` not taking the re-read nodes (`_ = unresolved` for the assignment) · red: `TestSeatPlan_ChangesThePlanOnlyByTheRowsItMade/shapes/marked_press_(tool_change)` and `…/disjoint_press_(cross-mode_fan-out)`: `the seated plan differs from the plan made over its rows`; `seatPlan` writing nothing (`planNodes(…, false)`) · red: `flow_seam_test.go:137: no shape made a row: seatPlan wrote nothing, so the comparison held nothing it could break`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `seatPlan`'s `PIN:` adds `TestSeatPlan_ChangesThePlanOnlyByTheRowsItMade`
- verified at: the commit that adds this row

### DEAD — `TestBinTypeSnapshot_ReadsSyncedCatalogNotCore`
- test: `TestBinTypeSnapshot_ReadsSyncedCatalogNotCore` · pkg `shingoedge/engine` · run `-run '^TestBinTypeSnapshot_ReadsSyncedCatalogNotCore$'` · `shingo-edge/engine/changeover_bin_type_snapshot_test.go:18` @ `896b4cbb` · tags `none`
- code: DEAD (`binTypeSnapshot`, the one function it called, is deleted: the planner passes the held catalog, `PayloadBinTypes`, whole to the carrier rule, `ridesBinAt`, instead of a first code per part; the reorder-cancel build's stage 6 part B)
- assertion map: "the planner's carrier answers come from the catalog `SetPayloadBinTypes` holds" → `TestSequentialReuseSkip_NoCatalogNoSkip` (no catalog held, none held) and `TestChangeoverRules_9_AShiftAsksWhetherTheEnteringPartRidesTheBinStanding` (each case's catalog through `SetPayloadBinTypes`, read by `PreviewChangeoverPlan`); "no Core HTTP request" → no longer reachable: the plan reads `PayloadBinTypes`, a copy of the held slice, and holds no Core client; "a part missing from the catalog maps to blank" → a part with no carrier rows rides anything (`TestFanOutPressIndexDifferentBinType_APartWithNoCarrierRowsRidesAnything`)
- mutation: none run (the function is gone)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutCrossMode_FrontNodeMoves_SharedBackPosition_UnknownBinType_NoFanOut`
- test: `TestFanOutCrossMode_FrontNodeMoves_SharedBackPosition_UnknownBinType_NoFanOut` · pkg `shingoedge/engine` · run `-run '^TestFanOutCrossMode_FrontNodeMoves_SharedBackPosition_UnknownBinType_NoFanOut$'` · `shingo-edge/engine/changeover_diff_test.go:831` @ `896b4cbb` · tags `none`
- code: STALE (renamed `TestFanOutCrossMode_FrontNodeMoves_SharedBackPosition_EnteringPartWithNoCarrierRows_NoFanOut`, same file, fixture and answer; the stage 6 part B ruling: a part with no carrier rows rides anything, Core's reading, where before a missing first code was read as "same". Its comment said the index refusal holds only when no Core is configured; it holds until Core's catalog arrives, `payloadBinTypesKnown`)
- assertion map: "the shared back is not fanned out" kept; the reason is now the carrier rule (`ridesStanding`), not an unknown signal
- mutation: `ridesStanding`'s blank arm returning `listed && enteringListed` (a part with no rows rides nothing) · rewritten red at tip: `go test -count=1 -run '^TestFanOutCrossMode_FrontNodeMoves_SharedBackPosition_EnteringPartWithNoCarrierRows_NoFanOut$' ./engine/` → `changeover_diff_test.go:838: a part with no carrier rows must not fan out the shared back position, got &{CoreNodeName:PLN_02 Situation:swap ...}`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestFanOutPressIndexDifferentBinType_MissingEntries_NoFanOut`
- test: `TestFanOutPressIndexDifferentBinType_MissingEntries_NoFanOut` · pkg `shingoedge/engine` · run `-run '^TestFanOutPressIndexDifferentBinType_MissingEntries_NoFanOut$'` · `shingo-edge/engine/changeover_diff_test.go:431` @ `896b4cbb` · tags `none`
- code: STALE (inverted in part and renamed `TestFanOutPressIndexDifferentBinType_APartWithNoCarrierRowsRidesAnything`, same file and fixture; the stage 6 part B rulings: a part with no carrier rows rides anything, and with no reading of the line the bin standing is one the leaving part rides)
- assertion map: "no catalog: no fan-out" kept; "only the leaving part listed: no fan-out" kept (the entering part rides anything); "an empty catalog" dropped (the same answer as none); "the entering part listed with a blank code" dropped (Core sends no row without a bin type); added: only the entering part listed → fan-out, two diffs (the leaving part could stand on any carrier)
- mutation: the planner's carrier question restored to the first-code compare, unknown read as the same (`ridesBinAt` before this change) · rewritten red at tip: `go test -count=1 -run '^TestFanOutPressIndexDifferentBinType_APartWithNoCarrierRowsRidesAnything$' ./engine/` → `changeover_diff_test.go:448: carriers map[PART-B:T1]: 1 diffs, want 2`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSequentialReuseSkip_NoCatalogAnswerBuildsBothOrders`
- test: `TestSequentialReuseSkip_NoCatalogAnswerBuildsBothOrders` · pkg `shingoedge/engine` · run `-run '^TestSequentialReuseSkip_NoCatalogAnswerBuildsBothOrders$'` · `shingo-edge/engine/changeover_test.go:1613` @ `896b4cbb` · tags `none`
- code: STALE (split into `TestSequentialReuseSkip_NoCatalogNoSkip` and `TestSequentialReuseSkip_TheParkedSideStaysWhenTheEnteringPartRidesItsEmpty`, same file; the stage 6 part B rulings: a part with no carrier rows rides anything, so "one side only" and "blank entries" are no longer unknowns; the one unknown is Core's catalog not yet arrived, and the shortcut then does not run, `payloadBinTypesKnown`)
- assertion map: "core down: both sides swapped" → no catalog held: actions at both sides, through `PreviewChangeoverPlan`; "one side only: both swapped" → the entering part with no rows rides the parked empty: the parked side kept (C5); "blank entries" dropped (Core sends no row without a bin type); added: two carriers for the entering part (C3), two for the running part (C4), the record naming no type (C9 and ruling 1), and Core's catalog arriving empty keeps the parked side
- mutation: the shortcut run before Core's catalog arrives (`if true || e.payloadBinTypesKnown()`) · rewritten red at tip: `go test -count=1 -run '^TestSequentialReuseSkip_NoCatalogNoSkip$' ./engine/` → `changeover_test.go:1670: no catalog from Core: actions at "LINE_B", want "LINE LINE_B"`; and the first-code compare restored: `changeover_test.go:1641: the entering part rides two carriers, the parked empty its second: A_POS is "swap", want "unchanged"` (and C4, ruling 1)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestNodeTaskState_AwaitingMaterialIsNeverTerminal`
- test: `TestNodeTaskState_AwaitingMaterialIsNeverTerminal` · pkg `shingoedge/domain` · run `-run '^TestNodeTaskState_AwaitingMaterialIsNeverTerminal$'` · `shingo-edge/domain/changeover_node_state_test.go:12` @ `43eba5336` · tags `none`
- code: DEAD (pinned that `awaiting_material` holds the cutover gate; the state is deleted, its only writer, the version-0 arm's `stampAwaitingMaterial`, having no sender: a changeover starts only with a Core that answers its act (`refuseWithoutCoresAct`), whose words are versioned; Edge v79 moves any task left in it to `staging_requested`)
- assertion map: "awaiting_material is never terminal" → none (no state); the gate holding a `staging_requested` task, where v79 puts them → `domain.NodeTaskState.IsTerminal` and `TestV79_AnAwaitingTaskMovesToStagingRequested`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestAwaitingMaterial_EntryFromQueueReasonPush`
- test: `TestAwaitingMaterial_EntryFromQueueReasonPush` · pkg `shingoedge/engine` · run `-run '^TestAwaitingMaterial_EntryFromQueueReasonPush$'` · `shingo-edge/engine/changeover_abandon_test.go:42` @ `43eba5336` · tags `none`
- code: DEAD (pinned `stampAwaitingMaterial`, entered only from a version-0 order.update's waiting_for_material code; no Core that can start this build's changeover sends one, and the stamp, the state and the Changeover page's arm are deleted)
- assertion map: every assertion → none (no writer left); the order's queue reason the version-0 arm still writes → `TestHandleOrderUpdate_KeepsQueueReasonWhileStillWaiting`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_AWrongBinIsLeftStanding`
- test: `TestKeepStagedKeeper_AWrongBinIsLeftStanding` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_AWrongBinIsLeftStanding$'` · `shingo-edge/engine/keep_staged_decide_test.go:371` @ `bab90ba6e` · tags `none`
- code: STALE
- assertion map: the behaviour it pinned is reversed, so each assertion is replaced, not kept. "No refill and no return with a wrong bin on the spot" → `TestKeepStagedKeeper_AWrongBinIsTakenHome`: one take-home naming the bin and no destination, no refill while it stands, one refill once the spot reads bare. "The board names the spot for a person to move" → `TestKeepStagedKeeper_AWrongBinStays` (a person's stop, a bin Core does not name, a take-home Core refused) and the rows of `TestDecideSpot_TheRule`.
- mutation: `decideSpot` answers a wrong bin with "Move it by hand" and no take-home, as at the base → `TestKeepStagedKeeper_AWrongBinIsTakenHome` fails both subtests (`returns=0`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `decideSpot`'s PIN line names `TestKeepStagedKeeper_AWrongBinIsTakenHome`
- verified at: the commit that adds this row

### STALE — `TestLegSetAsideOn_WhereTheLegStands`
- test: `TestLegSetAsideOn_WhereTheLegStands` · pkg `shingoedge/engine` · run `-run '^TestLegSetAsideOn_WhereTheLegStands$'` · `shingo-edge/engine/changeover_cancel_act_test.go:852` @ `9afa1c513` · tags `none`
- code: STALE
- assertion map: it pinned `legSetAsideOn`, the CANCEL's own test of whether a leg stood between setting a bin down on the spot and lifting it again, which is deleted with the CANCEL's own spot decision. The behaviour it served, no take-home of a bin a leg set down there and still lifts, is now the keeper's guard for any leg still dropping onto the spot (`legDropsOnSpot`), pinned by `TestChangeoverCancel_ASpotALegSetABinDownOnIsCores` (no take-home while the flown leg is live; one once Core's act ended a leg not yet with the fleet). The guard is coarser: it waits for the leg to end, not only for it to pass the spot.
- mutation: `legDropsOnSpot` ignores a leg's drop onto the spot → `TestChangeoverCancel_ASpotALegSetABinDownOnIsCores/set_down_and_waiting` fails (one take-home of the bin the flown leg set down, want none)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `keepCancelledSpots` names `TestChangeoverCancel_ASpotALegSetABinDownOnIsCores`
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_SwapThatDropsOnTheSpotOrdersNothing`
- test: `TestKeepStagedKeeper_SwapThatDropsOnTheSpotOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_SwapThatDropsOnTheSpotOrdersNothing$'` · `shingo-edge/engine/keep_staged_keeper_test.go:117` @ `ba3c7162c` · tags `none`
- code: STALE
- assertion map: the behaviour it pinned is reversed for a leg Core holds queued. "Nothing ordered while the line's queued swap stages on the spot behind a wrong bin" → `TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap`: the take-home is made while the swap is queued, no refill while the swap is queued, on its way, set down or collecting its carrier, one refill once it ends. The wait it pinned stays for a leg past Core's queue and for a holding leg → `TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome`, the drops rows of `TestDecideSpot_TheRule`, and `TestLegAtSpot`.
- mutation: `keepSpotLocked` returns early on a queued leg as on a dispatched one (`f.drops || f.queued`), as at the base → `TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap` fails (`refills=0 returns=0`)
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: its SPR ALN_011 scar moves to `TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap`
- verified at: the commit that adds this row

### STALE — `TestScenario_KeepStagedWrongSpare_APersonsMoveIsTheExit`
- test: `TestScenario_KeepStagedWrongSpare_APersonsMoveIsTheExit` · pkg `shingo/integration/scenarios` · run `-run '^TestScenario_KeepStagedWrongSpare_APersonsMoveIsTheExit$'` · `integration/scenarios/keep_staged_wrong_spare_test.go:34` @ `ba3c7162c` · tags `docker`
- code: STALE
- assertion map: its exit is reversed: a person's move at Core is no longer the way out, the keeper's take-home is. "Core sends nothing with a wrong bin on the swap's staging spot" → `wrongBinUnderTheQueuedSwap`, run by both new scenarios (both legs queued at Core with no vendor order, one held dropoff-occupied). "Nothing on the Edge moves the wrong bin" → reversed: `TestScenario_KeepStagedWrongSpare_TakenHomePastTheLinesQueuedSwap` (the take-home holds the bin at Core and carries it to its market); still true under a person's stop → `TestScenario_KeepStagedWrongSpare_APersonsStopHoldsItUntilTheRestart` (no take-home over the held interval, the bin on the spot, the legs queued at both, the tile's sentence). "The held swap goes once the spot clears, its carrier from the market" → `wrongBinGoesHomeThenTheSwap` (`finishSwap`: the legs with the fleet, staged, released, confirmed). Under this change it still passed, on timing alone: the take-home came from the keeper pass the bins copy ran after its check, not the one its `RestartKeeper` ran (the run's log: "the bins copy — the keeper decides it again", then "bin 2 on KSW-SPOT is not its spare — Core takes it home").
- mutation: the old guard order (a queued leg waited for as one on its way) → `TestScenario_KeepStagedWrongSpare_TakenHomePastTheLinesQueuedSwap` fails (timed out waiting for the keeper's take-home), as at its red commit
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBootAsks_TheRegisteredReplyAsksOnlyPastThirtySeconds`
- test: `TestBootAsks_TheRegisteredReplyAsksOnlyPastThirtySeconds` · pkg `shingoedge/cmd/shingoedge` · run `-run '^TestBootAsks_TheRegisteredReplyAsksOnlyPastThirtySeconds$'` · `shingo-edge/cmd/shingoedge/main_feedspin_test.go:326` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced. "The registered reply asks for the node list and catalog only past 30 s of uptime, and only of a Core not known to answer feeds" → `TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds`: the reply is taken only as an answer to this process's own register (`TakeCoreAnswer`), and asks only once an ack of this process was heard (`LastCoreAck` non-zero) from a Core not known to answer feeds; the 30 s uptime test is gone, since a leftover reply from the process before is now ignored at the gate rather than outwaited.
- mutation: the uptime test put back in the registered reply's closure → `TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds` fails in 2 cases
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: main_feedspin_test.go's header named the old pin; it names the new one
- verified at: the commit that adds this row

### STALE — `TestApplyNodeState`
- test: `TestApplyNodeState` · pkg `shingoedge/engine` · run `-run '^TestApplyNodeState$'` · `shingo-edge/engine/changeover_already_done_test.go:29` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "An empty position is an Add" → none; "a node already holding the entering part is done" → `TestApplyAlreadyDone`
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestApplyNodeState_EmptyIsAdd_ThreeAnswers`
- test: `TestApplyNodeState_EmptyIsAdd_ThreeAnswers` · pkg `shingoedge/engine` · run `-run '^TestApplyNodeState_EmptyIsAdd_ThreeAnswers$'` · `shingo-edge/engine/changeover_start_lift_only_test.go:218` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). The three answers to "is this node empty" are read by rule 12 alone now → `TestNodeStateAt_EmptyIsCoresRecord`, `TestChangeoverRules_12_APlanThatLeavesAPositionWrongIsRefused`
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBareLineGate_ExemptsLoaders`
- test: `TestBareLineGate_ExemptsLoaders` · pkg `shingoedge/engine` · run `-run '^TestBareLineGate_ExemptsLoaders$'` · `shingo-edge/engine/loader_gate_characterization_test.go:196` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequestGate_ExemptsLoaders` (the gate's new name)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestBinOnNode_IsTheRequestsAnswer`
- test: `TestBinOnNode_IsTheRequestsAnswer` · pkg `shingoedge/engine` · run `-run '^TestBinOnNode_IsTheRequestsAnswer$'` · `shingo-edge/engine/consume_downgrade_race_test.go:631` @ `896b4cbb` · tags `none`
- code: DEAD
- assertion map: `binOnNode` and its landing rule are deleted: no request asks what stands at the line. Rule 12's reading → `TestNodeStateAt_EmptyIsCoresRecord`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildConsumePlan_NodeEmptyDowngrade`
- test: `TestBuildConsumePlan_NodeEmptyDowngrade` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_NodeEmptyDowngrade$'` · `shingo-edge/engine/consume_plan_test.go:59` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "An empty line gets a plain move" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildConsumePlan_PressIndexAllEmptyPrimes`
- test: `TestBuildConsumePlan_PressIndexAllEmptyPrimes` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_PressIndexAllEmptyPrimes$'` · `shingo-edge/engine/consume_plan_test.go:84` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "An empty index line primes both positions" → the swap goes with one prime for the bare back: `TestBuildConsumePlan_PressIndexVacantBack`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildConsumePlan_PressIndexHeadEmptyPairedFull`
- test: `TestBuildConsumePlan_PressIndexHeadEmptyPairedFull` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_PressIndexHeadEmptyPairedFull$'` · `shingo-edge/engine/consume_plan_test.go:120` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "An empty front with a full back gets a plain move" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildConsumePlan_TwoRobot_Occupied`
- test: `TestBuildConsumePlan_TwoRobot_Occupied` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_TwoRobot_Occupied$'` · `shingo-edge/engine/consume_plan_test.go:139` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: the two legs of a 2-Robot Swap → `TestRequest_SendsTheWholeSwapWhateverTheCopySays` (two_robot rows)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_ColdPressPlansTheChain`
- test: `TestBuildProducePlan_ColdPressPlansTheChain` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_ColdPressPlansTheChain$'` · `shingo-edge/engine/produce_prime_test.go:108` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: the prime and its count → `TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap`, `TestRequestProduceSwap_ColdPressPrimesInOneTap`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCarryover_AVacantPositionIsBroughtABinNotRoundTripped`
- test: `TestCarryover_AVacantPositionIsBroughtABinNotRoundTripped` · pkg `shingoedge/engine` · run `-run '^TestCarryover_AVacantPositionIsBroughtABinNotRoundTripped$'` · `shingo-edge/engine/changeover_carryover_test.go:167` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: "brought its bin alone, not round-tripped" → `TestCarryover_AVacantPositionIsRefilledNotRoundTripped`: not round-tripped, and cleared and refilled as any marked position
- mutation: `planToolingChangeover` round-trips a vacant position → `TestCarryover_AVacantPositionIsRefilledNotRoundTripped` fails
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverPress_BarePositionGetsNoLift`
- test: `TestChangeoverPress_BarePositionGetsNoLift` · pkg `shingoedge/engine` · run `-run '^TestChangeoverPress_BarePositionGetsNoLift$'` · `shingo-edge/engine/changeover_bare_position_test.go:87` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "no lift at a bare position" → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays`; Core's side is `TestFitToFloor_TheFloorIsReadFromCoresRows` and the fit vectors
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap`
- test: `TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap$'` · `shingo-edge/engine/consume_downgrade_race_test.go:481` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "a cart that landed this second still gets the swap" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne`
- test: `TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne$'` · `shingo-edge/engine/consume_downgrade_race_test.go:606` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown`, which asks with the line reading full and empty
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestConsumeDowngrade_ALandingPastItsSettleDoesNotOutrankCore`
- test: `TestConsumeDowngrade_ALandingPastItsSettleDoesNotOutrankCore` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_ALandingPastItsSettleDoesNotOutrankCore$'` · `shingo-edge/engine/consume_downgrade_race_test.go:585` @ `896b4cbb` · tags `none`
- code: DEAD
- assertion map: the 30 s landing rule is deleted with its one reader
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConsumeDowngrade_AnEmptyCellStillDowngrades`
- test: `TestConsumeDowngrade_AnEmptyCellStillDowngrades` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_AnEmptyCellStillDowngrades$'` · `shingo-edge/engine/consume_downgrade_race_test.go:567` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "a plain move at an empty line" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_LoaderWindowIsExempt`
- test: `TestConsumeDowngrade_LoaderWindowIsExempt` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_LoaderWindowIsExempt$'` · `shingo-edge/engine/consume_downgrade_race_test.go:280` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequest_LoaderWindowIsExempt` (renamed)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_MintsOncePlacementIsRecorded`
- test: `TestConsumeDowngrade_MintsOncePlacementIsRecorded` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_MintsOncePlacementIsRecorded$'` · `shingo-edge/engine/consume_downgrade_race_test.go:406` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequest_GoesOncePlacementIsRecorded`; the order it makes is the whole swap
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_MintsOnceTheSwapCompletes`
- test: `TestConsumeDowngrade_MintsOnceTheSwapCompletes` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_MintsOnceTheSwapCompletes$'` · `shingo-edge/engine/consume_downgrade_race_test.go:188` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequest_GoesOnceTheSwapCompletes`; the order it makes is the whole swap
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConsumeDowngrade_OnlyOnAnActableEmptyRow`
- test: `TestConsumeDowngrade_OnlyOnAnActableEmptyRow` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_OnlyOnAnActableEmptyRow$'` · `shingo-edge/engine/consume_downgrade_race_test.go:234` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). Its table of what the copy may say → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`, one answer for every row
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_RefusesWhileTheDepartedSwapHasNotPlacedYet`
- test: `TestConsumeDowngrade_RefusesWhileTheDepartedSwapHasNotPlacedYet` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_RefusesWhileTheDepartedSwapHasNotPlacedYet$'` · `shingo-edge/engine/consume_downgrade_race_test.go:373` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet`
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight`
- test: `TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight$'` · `shingo-edge/engine/consume_downgrade_race_test.go:143` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown`
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestConsumeDowngrade_StillDowngradesWhenTheNodeIsTrulyBare`
- test: `TestConsumeDowngrade_StillDowngradesWhenTheNodeIsTrulyBare` · pkg `shingoedge/engine` · run `-run '^TestConsumeDowngrade_StillDowngradesWhenTheNodeIsTrulyBare$'` · `shingo-edge/engine/consume_downgrade_race_test.go:208` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "a plain move at a bare line" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation`
- test: `TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation` · pkg `shingoedge/engine` · run `-run '^TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation$'` · `shingo-edge/engine/spot_guard_test.go:93` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the gate asks whether an order has still to set a bin down here, not whether one works the position. Its table → `TestLineRows_WhatEachStops`
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation_KeepStaged`
- test: `TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation_KeepStaged` · pkg `shingoedge/engine` · run `-run '^TestGuardPositionSpokenFor_ArmTwoRefusesEveryNonLinePopulation_KeepStaged$'` · `shingo-edge/engine/spot_guard_test.go:158` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: as the row above → `TestLineRows_WhatEachStops_KeepStaged`
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedNode_ARightSpareStartsMidOrder`
- test: `TestKeepStagedNode_ARightSpareStartsMidOrder` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedNode_ARightSpareStartsMidOrder$'` · `shingo-edge/engine/keep_staged_every_mode_test.go:303` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "the swap opens with the lift of the spare at the spot" → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot`; Core's side is `TestFitToFloor_TheFloorIsReadFromCoresRows` and the fit vectors
- mutation: `refillPickup` fetches from the spot, as at the base → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot` and eleven more `TestKeepStaged` tests fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedNode_SequentialAndPressFetchFromTheSpot`
- test: `TestKeepStagedNode_SequentialAndPressFetchFromTheSpot` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedNode_SequentialAndPressFetchFromTheSpot$'` · `shingo-edge/engine/keep_staged_every_mode_test.go:59` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "these two fetch from the spot" → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot`, every swap type
- mutation: `refillPickup` fetches from the spot, as at the base → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot` and eleven more `TestKeepStaged` tests fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedNode_TheChangeoverLegTakesTheSpareAsRequestDoes`
- test: `TestKeepStagedNode_TheChangeoverLegTakesTheSpareAsRequestDoes` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedNode_TheChangeoverLegTakesTheSpareAsRequestDoes$'` · `shingo-edge/engine/keep_staged_every_mode_test.go:220` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: REQUEST and changeover alike → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot`
- mutation: `refillPickup` names no spot → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot` and more fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedOneOwner_AnUnknownSpotRefusesStart`
- test: `TestKeepStagedOneOwner_AnUnknownSpotRefusesStart` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_AnUnknownSpotRefusesStart$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:446` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: reversed: `TestStart_AnUnreadSpotRefusesNothing`
- mutation: `decideStart` refuses when a spot is unread → `TestStart_AnUnreadSpotRefusesNothing` and `TestKeepStagedOneOwner_PreviewIsStart` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedOneOwner_TheWrongSpareGoesBackAndTheLegNeverTakesIt`
- test: `TestKeepStagedOneOwner_TheWrongSpareGoesBackAndTheLegNeverTakesIt` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_TheWrongSpareGoesBackAndTheLegNeverTakesIt$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:164` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: the take-home → `TestKeepStagedOneOwner_TheWrongSpareGoesBack`; "the leg never takes it" is Core's to hold: `TestFitToFloor_ABinOfTheWrongPartIsNoSpare`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedRequest_ALeavingSpareIsNotTaken`
- test: `TestKeepStagedRequest_ALeavingSpareIsNotTaken` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedRequest_ALeavingSpareIsNotTaken$'` · `shingo-edge/engine/keep_staged_request_test.go:289` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). A spare another order holds is not taken: `TestFitToFloor_TheFloorIsReadFromCoresRows` (Core reads its own claims)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedRequest_ASpareOnItsWayIsWaitedFor`
- test: `TestKeepStagedRequest_ASpareOnItsWayIsWaitedFor` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedRequest_ASpareOnItsWayIsWaitedFor$'` · `shingo-edge/engine/keep_staged_request_test.go:257` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). The swap waits at Core's drop gate for the refill's landing, in dispatch
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedRequest_AsksOnlyForTheLine`
- test: `TestKeepStagedRequest_AsksOnlyForTheLine` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedRequest_AsksOnlyForTheLine$'` · `shingo-edge/engine/keep_staged_request_test.go:167` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot`
- mutation: `refillPickup` names no spot → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot` and more fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedRequest_EmptyLineIsFedFromTheSpot`
- test: `TestKeepStagedRequest_EmptyLineIsFedFromTheSpot` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedRequest_EmptyLineIsFedFromTheSpot$'` · `shingo-edge/engine/keep_staged_request_test.go:322` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "a plain move from the spot" → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot`; Core's side is `TestFitToFloor_TheFloorIsReadFromCoresRows` and the fit vectors
- mutation: `refillPickup` names no spot → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot` and more fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedRequest_UnknownSpotOrdersNothing`
- test: `TestKeepStagedRequest_UnknownSpotOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedRequest_UnknownSpotOrdersNothing$'` · `shingo-edge/engine/keep_staged_request_test.go:303` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: reversed: `TestKeepStagedRequest_AutoReorderAsksWithTheSpotUnread`
- mutation: `refillPickup` names no spot → `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot` and more fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedSwap_LiftsTheSpareOnceAfterTheWait`
- test: `TestKeepStagedSwap_LiftsTheSpareOnceAfterTheWait` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedSwap_LiftsTheSpareOnceAfterTheWait$'` · `shingo-edge/engine/keep_staged_shape_test.go:70` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "one lift of the spare, after the wait" → the fitted plan: `TestFit_IsTheEdgesPlanOrADifferenceWrittenDown`; the Edge's plan → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot`
- mutation: `refillPickup` fetches from the spot, as at the base → `TestKeepStagedNode_OnlyTheFetchNamesTheSpot` and eleven more `TestKeepStaged` tests fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound`
- test: `TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound` · pkg `shingoedge/engine` · run `-run '^TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound$'` · `shingo-edge/engine/changeover_press_positions_test.go:46` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays`
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPressPositions_ANewPositionReadsCoresRecord`
- test: `TestPressPositions_ANewPositionReadsCoresRecord` · pkg `shingoedge/engine` · run `-run '^TestPressPositions_ANewPositionReadsCoresRecord$'` · `shingo-edge/engine/changeover_press_positions_test.go:86` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays`
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestPressPositions_TheNewBackGetsNoLift`
- test: `TestPressPositions_TheNewBackGetsNoLift` · pkg `shingoedge/engine` · run `-run '^TestPressPositions_TheNewBackGetsNoLift$'` · `shingo-edge/engine/changeover_press_positions_test.go:125` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays`
- mutation: `PlanPressPositions` plans a new position its bin alone where the record reads empty, as at the base → `TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays` and `TestChangeoverRules_Table` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestProduceEmptyLine_EveryModeDeliversAnEmpty`
- test: `TestProduceEmptyLine_EveryModeDeliversAnEmpty` · pkg `shingoedge/engine` · run `-run '^TestProduceEmptyLine_EveryModeDeliversAnEmpty$'` · `shingo-edge/engine/produce_empty_line_test.go:174` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). "a plain empty in every mode" → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestProduceEmptyLine_PositionStillWorkedRefuses`
- test: `TestProduceEmptyLine_PositionStillWorkedRefuses` · pkg `shingoedge/engine` · run `-run '^TestProduceEmptyLine_PositionStillWorkedRefuses$'` · `shingo-edge/engine/produce_empty_line_test.go:148` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` (produce)
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestProduceEmptyLine_SingleRobotRequestDeliversAnEmpty`
- test: `TestProduceEmptyLine_SingleRobotRequestDeliversAnEmpty` · pkg `shingoedge/engine` · run `-run '^TestProduceEmptyLine_SingleRobotRequestDeliversAnEmpty$'` · `shingo-edge/engine/produce_empty_line_test.go:40` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestRequest_SendsTheWholeSwapWhateverTheCopySays` (produce, single_robot)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestProduceEmptyLine_TheRetrieveNamesNoLoadType`
- test: `TestProduceEmptyLine_TheRetrieveNamesNoLoadType` · pkg `shingoedge/engine` · run `-run '^TestProduceEmptyLine_TheRetrieveNamesNoLoadType$'` · `shingo-edge/engine/produce_empty_line_test.go:111` @ `896b4cbb` · tags `none`
- code: DEAD
- assertion map: the retrieve it read is no longer made; a swap's fetch names its empty → `TestRefill_AProduceRefillAsksForAnEmptyWithOrWithoutASource`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestProduceRequest_ACartLandedThisSecondKeepsTheSwap`
- test: `TestProduceRequest_ACartLandedThisSecondKeepsTheSwap` · pkg `shingoedge/engine` · run `-run '^TestProduceRequest_ACartLandedThisSecondKeepsTheSwap$'` · `shingo-edge/engine/consume_downgrade_race_test.go:520` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestProduceRequest_ALandingDoesNotLetASecondSwapPastTheInFlightOne`
- test: `TestProduceRequest_ALandingDoesNotLetASecondSwapPastTheInFlightOne` · pkg `shingoedge/engine` · run `-run '^TestProduceRequest_ALandingDoesNotLetASecondSwapPastTheInFlightOne$'` · `shingo-edge/engine/consume_downgrade_race_test.go:550` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` (produce)
- mutation: `gateLineRows` skips every row → `TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown` and `TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequestCensus_BareLineIsTheSameForBothRoles`
- test: `TestRequestCensus_BareLineIsTheSameForBothRoles` · pkg `shingoedge/engine` · run `-run '^TestRequestCensus_BareLineIsTheSameForBothRoles$'` · `shingo-edge/engine/request_census_test.go:281` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: both roles over full and bare lines → `TestRequestCensus`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequestEmptyBin_PositionStillWorkedRefuses`
- test: `TestRequestEmptyBin_PositionStillWorkedRefuses` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_PositionStillWorkedRefuses$'` · `shingo-edge/engine/request_empty_bin_door_test.go:22` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: → `TestRequestEmptyBin_ABinOnItsWayRefuses`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestSpotBoundRetrieve_ShutsTheCellForAnOrdinaryClaim`
- test: `TestSpotBoundRetrieve_ShutsTheCellForAnOrdinaryClaim` · pkg `shingoedge/engine` · run `-run '^TestSpotBoundRetrieve_ShutsTheCellForAnOrdinaryClaim$'` · `shingo-edge/engine/spot_guard_test.go:109` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the sweep half → `TestSpotBoundRetrieve_SilencesTheSweepForAnOrdinaryClaim`; the request half is reversed, since that order sets nothing down at the line → `TestLineRows_WhatEachStops`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestTooling_AVacantMarkedPositionIsBroughtItsBinOnly`
- test: `TestTooling_AVacantMarkedPositionIsBroughtItsBinOnly` · pkg `shingoedge/engine` · run `-run '^TestTooling_AVacantMarkedPositionIsBroughtItsBinOnly$'` · `shingo-edge/engine/changeover_tooling_test.go:690` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the rule it pinned is replaced: every request and changeover leg is sent whole and Core fits it to the floor as it sends the robots (`plan.Fit`). → `TestTooling_AVacantMarkedPositionIsPlannedAsAnOccupiedOne`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none

### STALE — `TestPin_P0c_PartialFailureReordersAScope`
- test: `TestPin_P0c_PartialFailureReordersAScope` · pkg `shingo/protocol/outbox` · run `-run '^TestPin_P0c_PartialFailureReordersAScope$'` · `protocol/outbox/drainer_count_subject_test.go:133` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: the behaviour it pinned is reversed. "A row refused once is sent after the one behind it" → `TestDrainer_ARefusedRowSendsNothingBehindIt`: the pass ends at the refused row and the next begins with it, for an ordinary and a must-arrive row; where a row may still go past one → `TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast`, `TestDrainer_AnOutageLetsAtMostOneRowPast`.
- mutation: `drain` goes on past a refused row, as at the base → all of `TestDrainer_ARefusedRowSendsNothingBehindIt`, `TestDrainer_ABatchBoundaryDoesNotReorder` and `TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast` fail
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `declBroker`'s PIN line names `TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast`
- verified at: the commit that adds this row

### DEAD — `TestArch_RefillSpotHasOneCaller`
- test: `TestArch_RefillSpotHasOneCaller` · pkg `shingoedge/engine` · run `-run '^TestArch_RefillSpotHasOneCaller$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:549` @ `debec180` · tags `none`
- code: DEAD
- assertion map: `refillSpot` is deleted: the Edge makes no refill → `TestCensus_EdgeCreationSites`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestArch_TakeSpotBinHomeHasOneCaller`
- test: `TestArch_TakeSpotBinHomeHasOneCaller` · pkg `shingoedge/engine` · run `-run '^TestArch_TakeSpotBinHomeHasOneCaller$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:563` @ `debec180` · tags `none`
- code: DEAD
- assertion map: `takeSpotBinHome` is deleted: the Edge makes no take-home → `TestCensus_EdgeCreationSites`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks`
- test: `TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks` · pkg `shingoedge/engine` · run `-run '^TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks$'` · `shingo-edge/engine/changeover_cancel_lock_pin_test.go:21` @ `debec180` · tags `none`
- code: DEAD
- assertion map: the deadlock cannot happen: the keep-spot kick takes no cell lock, and CANCEL holds the cells only for its one write (`markCancelling`)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDecideSpot_CountsOnlyThisPart`
- test: `TestDecideSpot_CountsOnlyThisPart` · pkg `shingoedge/engine` · run `-run '^TestDecideSpot_CountsOnlyThisPart$'` · `shingo-edge/engine/keep_staged_decide_test.go:147` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. What counts as the spare → `TestSpareIsRight` for the ask, and `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine) "another part"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestDecideSpot_TheRule`
- test: `TestDecideSpot_TheRule` · pkg `shingoedge/engine` · run `-run '^TestDecideSpot_TheRule$'` · `shingo-edge/engine/keep_staged_decide_test.go:25` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. Its table → `TestKeepSpot` (shingo-core/dispatch/plan); the switches' rows → `TestKeepSpot_WhatEachSwitchAsks`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeepStagedCarrier_ACancelDecidesTheSameAtAnyClock`
- test: `TestKeepStagedCarrier_ACancelDecidesTheSameAtAnyClock` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedCarrier_ACancelDecidesTheSameAtAnyClock$'` · `shingo-edge/engine/keep_staged_carrier_test.go:145` @ `debec180` · tags `none`
- code: DEAD
- assertion map: no decision reads the clock: a cancel asks Core → `TestKeepStagedChangeover_ACancelAsksForTheStayingPart`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedCarrier_AFullOrPartialOnAWrongCarrierIsNotASpare`
- test: `TestKeepStagedCarrier_AFullOrPartialOnAWrongCarrierIsNotASpare` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedCarrier_AFullOrPartialOnAWrongCarrierIsNotASpare$'` · `shingo-edge/engine/keep_staged_carrier_test.go:108` @ `debec180` · tags `none`
- code: FOLD
- assertion map: every row → `TestSpareIsRight`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedCarrier_AWrongCarrierAtEveryDecision`
- test: `TestKeepStagedCarrier_AWrongCarrierAtEveryDecision` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedCarrier_AWrongCarrierAtEveryDecision$'` · `shingo-edge/engine/keep_staged_carrier_test.go:39` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. The predicate → `TestSpareIsRight`; the tool change's leg → `TestToolChange_ItsLegCarriesAWrongSpareOut`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpotToItsReturn`
- test: `TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpotToItsReturn` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpotToItsReturn$'` · `shingo-edge/engine/keep_staged_changeover_test.go:807` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. "an unchanged line's spot is not the cancel's" → `TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpot`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_ACancelLeavesTheKeepersUnsentReturnToRun`
- test: `TestKeepStagedChangeover_ACancelLeavesTheKeepersUnsentReturnToRun` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_ACancelLeavesTheKeepersUnsentReturnToRun$'` · `shingo-edge/engine/keep_staged_changeover_test.go:840` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpot`; which orders a CANCEL ends → `TestSpareKeep_AChangeoversCancelEndsItsTakeHome`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps`
- test: `TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps$'` · `shingo-edge/engine/keep_staged_changeover_test.go:286` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedChangeover_ACancelClearsASpotNoLineKeeps`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_ACancelsActEndingTheReturnLeavesTheSpare`
- test: `TestKeepStagedChangeover_ACancelsActEndingTheReturnLeavesTheSpare` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_ACancelsActEndingTheReturnLeavesTheSpare$'` · `shingo-edge/engine/keep_staged_landing_test.go:304` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_AChangeoversCancelEndsItsTakeHome` (Core ends it unsent and the staying style's ask finds the spare standing)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_CancelKeepsTheSpareThatNeverLeft`
- test: `TestKeepStagedChangeover_CancelKeepsTheSpareThatNeverLeft` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_CancelKeepsTheSpareThatNeverLeft$'` · `shingo-edge/engine/keep_staged_changeover_test.go:469` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_AChangeoversCancelEndsItsTakeHome`, and the "right" rows of `TestKeepStagedChangeover_EveryShapePin`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_CancelKeepsTheStayingStylesEmpty`
- test: `TestKeepStagedChangeover_CancelKeepsTheStayingStylesEmpty` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_CancelKeepsTheStayingStylesEmpty$'` · `shingo-edge/engine/keep_staged_landing_test.go:349` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → the "produce/…/right" rows of `TestKeepStagedChangeover_EveryShapePin`: the cancel asks nothing
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_CancelPutsTheSpotBack`
- test: `TestKeepStagedChangeover_CancelPutsTheSpotBack` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_CancelPutsTheSpotBack$'` · `shingo-edge/engine/keep_staged_changeover_test.go:416` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedChangeover_ACancelAsksForTheStayingPart`, every kept mode
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_CancelWaitsForItsReturnAlreadyFlying`
- test: `TestKeepStagedChangeover_CancelWaitsForItsReturnAlreadyFlying` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_CancelWaitsForItsReturnAlreadyFlying$'` · `shingo-edge/engine/keep_staged_landing_test.go:249` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. A take-home already flying is answered with a sentence and asked again: `TestKeepSpot` (shingo-core/dispatch/plan) "its take-home under way"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedChangeover_PartChangeSendsTheSpareBack`
- test: `TestKeepStagedChangeover_PartChangeSendsTheSpareBack` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedChangeover_PartChangeSendsTheSpareBack$'` · `shingo-edge/engine/keep_staged_changeover_test.go:200` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedChangeover_APartChangeAsksForTheEnteringPart`; the wrong bin goes home and the spare is brought: `TestSpareKeep_FromAWrongBinToTheSpare`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_ALegHoldingTheLiftedSpareOrdersNothing`
- test: `TestKeepStagedKeeper_ALegHoldingTheLiftedSpareOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_ALegHoldingTheLiftedSpareOrdersNothing$'` · `shingo-edge/engine/keep_staged_keeper_test.go:146` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepSpot` (shingo-core/dispatch/plan) "a robot waiting there with the bin it lifted"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome`
- test: `TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome$'` · `shingo-edge/engine/keep_staged_keeper_test.go:255` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepSpot` (shingo-core/dispatch/plan) "a wrong bin, a robot on its way to set down there"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_ALiftAtTheSpotOrdersTheRefill`
- test: `TestKeepStagedKeeper_ALiftAtTheSpotOrdersTheRefill` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_ALiftAtTheSpotOrdersTheRefill$'` · `shingo-edge/engine/keep_staged_decide_test.go:583` @ `debec180` · tags `none`
- code: STALE
- assertion map: the lift asks → `TestKeepSpot_TheLiftAsksWhateverTheCopyShows`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_APersonsStopNamesTheBinTheLinesSwapWaitsFor`
- test: `TestKeepStagedKeeper_APersonsStopNamesTheBinTheLinesSwapWaitsFor` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_APersonsStopNamesTheBinTheLinesSwapWaitsFor$'` · `shingo-edge/engine/keep_staged_keeper_test.go:305` @ `debec180` · tags `none`
- code: STALE
- assertion map: the tile names the bin whenever a wrong one stands there under a person's stop → `TestKeepSpot_WhatEachSwitchAsks`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_ARefillOnItsWaySuppresses`
- test: `TestKeepStagedKeeper_ARefillOnItsWaySuppresses` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_ARefillOnItsWaySuppresses$'` · `shingo-edge/engine/keep_staged_keeper_test.go:371` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepSpot` (shingo-core/dispatch/plan) "bare, the refill on its way", "the refill queued"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeepStagedKeeper_AResumeThatMeetsTheCellDecidedRunsOnceItIsFree`
- test: `TestKeepStagedKeeper_AResumeThatMeetsTheCellDecidedRunsOnceItIsFree` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_AResumeThatMeetsTheCellDecidedRunsOnceItIsFree$'` · `shingo-edge/engine/keep_staged_decide_test.go:269` @ `debec180` · tags `none`
- code: DEAD
- assertion map: the keeper takes no cell lock and is never turned away, so there is no turned-away pass to run; two asks at once → `TestSpareKeep_AsksAtOnceMakeOneOrder`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap`
- test: `TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap$'` · `shingo-edge/engine/keep_staged_keeper_test.go:199` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine) "another part, the line's queued swap to set down there"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_AWrongBinIsTakenHome`
- test: `TestKeepStagedKeeper_AWrongBinIsTakenHome` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_AWrongBinIsTakenHome$'` · `shingo-edge/engine/keep_staged_decide_test.go:459` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine) "another part"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_AWrongBinStays`
- test: `TestKeepStagedKeeper_AWrongBinStays` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_AWrongBinStays$'` · `shingo-edge/engine/keep_staged_decide_test.go:500` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. A person's stop → `TestKeepSpot_WhatEachSwitchAsks`; nowhere to go, held, locked → `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine); a refused take-home is not repeated → `TestSpareKeep_AFailedTakeHomeIsSaidNotRepeated`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_DecidesFromTheTable`
- test: `TestKeepStagedKeeper_DecidesFromTheTable` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_DecidesFromTheTable$'` · `shingo-edge/engine/keep_staged_keeper_test.go:498` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. The copy only saves an ask → `TestKeepSpot_ARightSpareAsksNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_IdleBareSpotGetsOneRefill`
- test: `TestKeepStagedKeeper_IdleBareSpotGetsOneRefill` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_IdleBareSpotGetsOneRefill$'` · `shingo-edge/engine/keep_staged_keeper_test.go:387` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. "one refill" → `TestSpareKeep_AsksAtOnceMakeOneOrder` and `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine) "bare, with stock"; idle lines ask at the sweep → `TestKeepSpot_WhatEachSwitchAsks`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_NothingAheadOfALift`
- test: `TestKeepStagedKeeper_NothingAheadOfALift` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_NothingAheadOfALift$'` · `shingo-edge/engine/keep_staged_decide_test.go:441` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepSpot_ARightSpareAsksNothing`, `TestKeepSpot_TheLiftAsksWhateverTheCopyShows`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedKeeper_RequestAndKeeperTogetherCreateOnce`
- test: `TestKeepStagedKeeper_RequestAndKeeperTogetherCreateOnce` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_RequestAndKeeperTogetherCreateOnce$'` · `shingo-edge/engine/keep_staged_keeper_test.go:405` @ `debec180` · tags `none`
- code: STALE
- assertion map: REQUEST orders nothing for the spot → `TestRequestEmptyBin_KeepStagedSpotIsRefilled`, `TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot`; two asks at once → `TestSpareKeep_AsksAtOnceMakeOneOrder`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedKeeper_TheLineSwitchedOffStopsTheSpot`
- test: `TestKeepStagedKeeper_TheLineSwitchedOffStopsTheSpot` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedKeeper_TheLineSwitchedOffStopsTheSpot$'` · `shingo-edge/engine/keep_staged_decide_test.go:412` @ `debec180` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestKeepSpot_WhatEachSwitchAsks`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedLanding_FlownIncomingRefillAtCancel`
- test: `TestKeepStagedLanding_FlownIncomingRefillAtCancel` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedLanding_FlownIncomingRefillAtCancel$'` · `shingo-edge/engine/keep_staged_landing_test.go:121` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedChangeover_ACancelAsksForTheStayingPart`; the bin that lands is then a wrong bin: `TestKeepSpot` (shingo-core/dispatch/plan)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedLanding_IncomingRefillBeforeCutoverStays`
- test: `TestKeepStagedLanding_IncomingRefillBeforeCutoverStays` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedLanding_IncomingRefillBeforeCutoverStays$'` · `shingo-edge/engine/keep_staged_landing_test.go:92` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. A refill for the entering part that lands before the cutover is the entering part's spare → `TestKeepStagedChangeover_APartChangeAsksForTheEnteringPart`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing`
- test: `TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing$'` · `shingo-edge/engine/keep_staged_landing_test.go:202` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine): no row makes a second order
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedOneOwner_ABareSpotIsRefilledBehindTheLeg`
- test: `TestKeepStagedOneOwner_ABareSpotIsRefilledBehindTheLeg` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_ABareSpotIsRefilledBehindTheLeg$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:67` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepSpot` (shingo-core/dispatch/plan) "bare, a queued swap that lifts there first"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots`
- test: `TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:298` @ `debec180` · tags `none`
- code: DEAD
- assertion map: the keeper keeps no marked passes to drop; the lines a changeover does not change keep asking → `TestKeepStagedChangeover_OnlyAChangingLinesSpotIsCoresAtStart`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedOneOwner_ARightSpareIsRefilledAtTheLift`
- test: `TestKeepStagedOneOwner_ARightSpareIsRefilledAtTheLift` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_ARightSpareIsRefilledAtTheLift$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:110` @ `debec180` · tags `none`
- code: STALE
- assertion map: → `TestKeepSpot_TheLiftAsksWhateverTheCopyShows`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStagedOneOwner_AStartThatAbortsARefillLeavesTheKeeperArmed`
- test: `TestKeepStagedOneOwner_AStartThatAbortsARefillLeavesTheKeeperArmed` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_AStartThatAbortsARefillLeavesTheKeeperArmed$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:405` @ `debec180` · tags `none`
- code: FOLD
- assertion map: a refill Core's act ended holds nothing, and the entering part is asked for → `TestKeepStagedChangeover_ARefillOutIsCoresAtStart`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint`
- test: `TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:177` @ `debec180` · tags `none`
- code: DEAD
- assertion map: the bins copy decides nothing and triggers nothing; the 60 s sweep asks → `TestKeepSpot_ARightSpareAsksNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedOneOwner_TheWrongSpareGoesBack`
- test: `TestKeepStagedOneOwner_TheWrongSpareGoesBack` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedOneOwner_TheWrongSpareGoesBack$'` · `shingo-edge/engine/keep_staged_one_owner_test.go:134` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestSpareKeep_FromAWrongBinToTheSpare`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedReturn_NamesTheBinItWasFor`
- test: `TestKeepStagedReturn_NamesTheBinItWasFor` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedReturn_NamesTheBinItWasFor$'` · `shingo-edge/engine/keep_staged_return_bin_test.go:49` @ `debec180` · tags `none`
- code: STALE
- assertion map: Core names the bin on its own rows → `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine) and `TestSpareKeep_WhatTheStationHears` "a take-home"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedSave_LeavingTheSpotReadsTheTable`
- test: `TestKeepStagedSave_LeavingTheSpotReadsTheTable` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedSave_LeavingTheSpotReadsTheTable$'` · `shingo-edge/engine/keep_staged_changeover_test.go:591` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedSave_LeavingTheSpotAsksCoreToClearIt`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack`
- test: `TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack` · pkg `shingoedge/engine` · run `-run '^TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack$'` · `shingo-edge/engine/keep_staged_changeover_test.go:526` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. → `TestKeepStagedSave_LeavingTheSpotAsksCoreToClearIt`, `TestLeftSpot_AskedUntilCoreHasNothingToDo`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing`
- test: `TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing` · pkg `shingoedge/engine` · run `-run '^TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing$'` · `shingo-edge/engine/changing_position_test.go:172` @ `debec180` · tags `none`
- code: FOLD
- assertion map: every assertion → `TestKeepSpot_AChangingPositionWaitingOnCoreAsksNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeptSpotRows_LiveRowsAndTheThreeNewest`
- test: `TestKeptSpotRows_LiveRowsAndTheThreeNewest` · pkg `shingoedge/store` · run `-run '^TestKeptSpotRows_LiveRowsAndTheThreeNewest$'` · `shingo-edge/store/orders_spot_read_index_test.go:20` @ `debec180` · tags `none`
- code: DEAD
- assertion map: `ListKeptSpotRows` is deleted with its one reader, the Edge's spot decision
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestKeptSpotRows_ReadsNoHistory`
- test: `TestKeptSpotRows_ReadsNoHistory` · pkg `shingoedge/store` · run `-run '^TestKeptSpotRows_ReadsNoHistory$'` · `shingo-edge/store/orders_spot_read_index_test.go:72` @ `debec180` · tags `none`
- code: DEAD
- assertion map: `ListKeptSpotRows` is deleted with its one reader, the Edge's spot decision
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestLegAtSpot`
- test: `TestLegAtSpot` · pkg `shingoedge/engine` · run `-run '^TestLegAtSpot$'` · `shingo-edge/engine/keep_staged_decide_test.go:110` @ `debec180` · tags `none`
- code: STALE
- assertion map: what a kept spot needs is Core's to decide (`spare.keep`); the Edge asks and orders nothing. What an order still does at the spot is Core's reading → `TestKeepSpot` (shingo-core/dispatch/plan), `TestSpareKeep_WhatTheSpotNeeds` (shingo-core/engine)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestKanbanPin_LandedReceiptConfirmsThreePrefixesOnly`
- test: `TestKanbanPin_LandedReceiptConfirmsThreePrefixesOnly` · pkg `shingocore/engine` · run `-run '^TestKanbanPin_LandedReceiptConfirmsThreePrefixesOnly$'` · `shingo-core/engine/kanban_pins_test.go:17` @ `896b4cbb` · tags `none`
- code: STRENGTHEN (renamed `TestKanbanPin_LandedReceiptConfirmsFivePrefixesOnly`, same file: a kept spot's orders are the fourth prefix Core confirms as they land, and the move out a LOAD or a CLEAR orders the fifth)
- assertion map: every old row kept, unchanged. Added: `core-ks-` files `core_spare_landed` and `core-out-` files `core_out_landed`, and the literal check of the prefixes names both, so no two arms share one
- mutation: drop the `core-ks-` arm from `landedReceipt` → `landedReceipt("core-ks-1") = "", want "core_spare_landed"`
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `SurplusEdgeUUIDPrefix`'s comment (`shingo-core/store/kanban_unloader_reads.go`) named the old test; it names the new one
- verified at: the commit that adds this row

### STALE — `TestChainReadiness_JudgesTheCarrierOnTheOnDeck`
- test: `TestChainReadiness_JudgesTheCarrierOnTheOnDeck` · pkg `shingoedge/engine` · run `-run '^TestChainReadiness_JudgesTheCarrierOnTheOnDeck$'` · `shingo-edge/engine/chain_readiness_test.go:37` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestFedPosition_AWrongBinGoesHomeAndThePairGoes`, `TestVacantPickup_TheOnDeckPickupBindsWhatItNames` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChainReadiness_VacantUnknownAndComing`
- test: `TestChainReadiness_VacantUnknownAndComing` · pkg `shingoedge/engine` · run `-run '^TestChainReadiness_VacantUnknownAndComing$'` · `shingo-edge/engine/chain_readiness_test.go:85` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestVacantPickup_ACarrierComingIsWaitedFor`, `TestFedPosition_TheStationsOwnClearIsTheOnlyMove` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChainReadiness_OnlyAPressHasDependentPositions`
- test: `TestChainReadiness_OnlyAPressHasDependentPositions` · pkg `shingoedge/engine` · run `-run '^TestChainReadiness_OnlyAPressHasDependentPositions$'` · `shingo-edge/engine/chain_readiness_test.go:118` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestFedPosition_NoTakeHomeAnywhereElse` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildPlans_ReadyOnDeckBuildsTheSwap`
- test: `TestBuildPlans_ReadyOnDeckBuildsTheSwap` · pkg `shingoedge/engine` · run `-run '^TestBuildPlans_ReadyOnDeckBuildsTheSwap$'` · `shingo-edge/engine/chain_readiness_test.go:132` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestRequestCensus` (both roles, paired position held and bare)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRequestNodeMaterial_AWrongCarrierIsClearedThenPrimedThenSwapped`
- test: `TestRequestNodeMaterial_AWrongCarrierIsClearedThenPrimedThenSwapped` · pkg `shingoedge/engine` · run `-run '^TestRequestNodeMaterial_AWrongCarrierIsClearedThenPrimedThenSwapped$'` · `shingo-edge/engine/request_clear_test.go:21` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestFedPosition_AWrongBinGoesHomeAndThePairGoes` (shingo-core), and end to end `TestScenario_PressMatrix` (wrong, marker)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildConsumePlan_ATypeWithNoSwapIsRefused`
- test: `TestBuildConsumePlan_ATypeWithNoSwapIsRefused` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_ATypeWithNoSwapIsRefused$'` · `shingo-edge/engine/consume_plan_test.go:37` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the refusal by name → `TestPlanSwap_WhatARequestRefusesToPlan`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildConsumePlan_PressIndexVacantBack`
- test: `TestBuildConsumePlan_PressIndexVacantBack` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_PressIndexVacantBack$'` · `shingo-edge/engine/consume_plan_test.go:52` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestRequestCensus` (head occupied, paired bare), `TestVacantPickupPin_AnOnDeckEmptyTakenWhileParkedIsFetchedFromTheInboundSource` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildConsumePlan_Sequential`
- test: `TestBuildConsumePlan_Sequential` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_Sequential$'` · `shingo-edge/engine/consume_plan_test.go:73` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the take-away alone at REQUEST → `TestBuildSwapDispatch_Sequential`, `TestRequestCensus` (sequential rows)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestBuildConsumePlan_QuantityFloor`
- test: `TestBuildConsumePlan_QuantityFloor` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_QuantityFloor$'` · `shingo-edge/engine/consume_plan_test.go:86` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: the plan carries no quantity. The floor is the door's own (`requestNodeMaterialFor`), which `TestRequestCensus` passes 1
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildConsumePlan_PreconditionErrors`
- test: `TestBuildConsumePlan_PreconditionErrors` · pkg `shingoedge/engine` · run `-run '^TestBuildConsumePlan_PreconditionErrors$'` · `shingo-edge/engine/consume_plan_test.go:97` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the other role's claim → `TestPlanSwap_WhatARequestRefusesToPlan`. A nil claim is refused by the door before a plan (`requestNodeMaterialFor`). A vacant back with no inbound source → `TestBuildSwapDispatch_TwoRobotPressIndex_MissingFields`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_NoSwapModeErrors`
- test: `TestBuildProducePlan_NoSwapModeErrors` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_NoSwapModeErrors$'` · `shingo-edge/engine/produce_plan_test.go:29` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the refusal by name → `TestPlanSwap_WhatARequestRefusesToPlan`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_Sequential`
- test: `TestBuildProducePlan_Sequential` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_Sequential$'` · `shingo-edge/engine/produce_plan_test.go:39` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: one order, auto-confirmed → `TestBuildSwapDispatch_Sequential`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_TwoRobotPressIndex_OK`
- test: `TestBuildProducePlan_TwoRobotPressIndex_OK` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_TwoRobotPressIndex_OK$'` · `shingo-edge/engine/produce_plan_test.go:56` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: both legs → `TestBuildSwapDispatch_TwoRobotPressIndex_OK`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_PreconditionErrors`
- test: `TestBuildProducePlan_PreconditionErrors` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_PreconditionErrors$'` · `shingo-edge/engine/produce_plan_test.go:67` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the other role's claim → `TestPlanSwap_WhatARequestRefusesToPlan`. A nil claim is refused by the door before a plan (`requestProduceSwapPick`)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap`
- test: `TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap$'` · `shingo-edge/engine/produce_prime_test.go:68` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestRequestCensus` (head occupied, paired bare: two legs, two expected)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_FullCellStillSwaps`
- test: `TestBuildProducePlan_FullCellStillSwaps` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_FullCellStillSwaps$'` · `shingo-edge/engine/produce_prime_test.go:87` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the two legs alone → `TestRequestCensus` (occupied)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequest_ColdPressWithFullCell`
- test: `TestRequest_ColdPressWithFullCell` · pkg `shingoedge/engine` · run `-run '^TestRequest_ColdPressWithFullCell$'` · `shingo-edge/engine/produce_prime_test.go:109` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: both buttons at a count of 0, the paired position held or bare → `TestRequestOnce_NothingCountedFinalizesNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestBuildProducePlan_UnknownOccupancyPrimesNothing`
- test: `TestBuildProducePlan_UnknownOccupancyPrimesNothing` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_UnknownOccupancyPrimesNothing$'` · `shingo-edge/engine/produce_prime_test.go:143` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: no request reads what stands at a paired position → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestBuildProducePlan_AlreadyPrimedAddsNoPrime`
- test: `TestBuildProducePlan_AlreadyPrimedAddsNoPrime` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_AlreadyPrimedAddsNoPrime$'` · `shingo-edge/engine/produce_prime_test.go:169` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestVacantPickup_ACarrierComingIsWaitedFor` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestBuildProducePlan_OtherModesHaveNoChain`
- test: `TestBuildProducePlan_OtherModesHaveNoChain` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_OtherModesHaveNoChain$'` · `shingo-edge/engine/produce_prime_test.go:188` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: there is no chain. Each type's orders → `TestRequestCensus`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestBuildProducePlan_NoInboundSourceRefuses`
- test: `TestBuildProducePlan_NoInboundSourceRefuses` · pkg `shingoedge/engine` · run `-run '^TestBuildProducePlan_NoInboundSourceRefuses$'` · `shingo-edge/engine/produce_prime_test.go:210` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: a missing source or destination → `TestBuildSwapDispatch_TwoRobotPressIndex_MissingFields`, `TestBuildSwapDispatch_TwoLegModes_RejectBlankOutboundDestination`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestApplyProducePlan_ChainOnly`
- test: `TestApplyProducePlan_ChainOnly` · pkg `shingoedge/engine` · run `-run '^TestApplyProducePlan_ChainOnly$'` · `shingo-edge/engine/produce_prime_test.go:237` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: a round of primes with no swap is gone: nothing counted at a seated bin refuses → `TestRequestOnce_NothingCountedFinalizesNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRequestProduceSwap_PrimeThenSwapOnce`
- test: `TestRequestProduceSwap_PrimeThenSwapOnce` · pkg `shingoedge/engine` · run `-run '^TestRequestProduceSwap_PrimeThenSwapOnce$'` · `shingo-edge/engine/produce_prime_test.go:301` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: the second press → `TestRequestOnce_TheSecondPressMeetsTheSwap`. a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRequestProduceSwap_ColdPressPrimesInOneTap`
- test: `TestRequestProduceSwap_ColdPressPrimesInOneTap` · pkg `shingoedge/engine` · run `-run '^TestRequestProduceSwap_ColdPressPrimesInOneTap$'` · `shingo-edge/engine/produce_prime_test.go:344` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: nothing counted at a seated bin refuses, whatever the paired position holds; the station offers the empty-bin request there, which sends the swap → `TestRequestOnce_NothingCountedFinalizesNothing`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRequestProduceSwap_UnknownPairedNodeIsNotPrimed`
- test: `TestRequestProduceSwap_UnknownPairedNodeIsNotPrimed` · pkg `shingoedge/engine` · run `-run '^TestRequestProduceSwap_UnknownPairedNodeIsNotPrimed$'` · `shingo-edge/engine/produce_prime_test.go:370` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: no request reads what stands at a paired position. A name Core does not know, where START reads it → `TestRecordKnownNodesOnly_ReadsTheListHeld`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRequestProduceSwap_EmptyCoreNodeSetStillPrimes`
- test: `TestRequestProduceSwap_EmptyCoreNodeSetStillPrimes` · pkg `shingoedge/engine` · run `-run '^TestRequestProduceSwap_EmptyCoreNodeSetStillPrimes$'` · `shingo-edge/engine/produce_prime_test.go:400` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: as above → `TestRecordKnownNodesOnly_ReadsTheListHeld` (no list heard)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestApplyProducePlan_APrimeIsConfirmedByItsPlacement`
- test: `TestApplyProducePlan_APrimeIsConfirmedByItsPlacement` · pkg `shingoedge/engine` · run `-run '^TestApplyProducePlan_APrimeIsConfirmedByItsPlacement$'` · `shingo-edge/engine/produce_prime_test.go:424` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: the one bin the Edge still sends to a position other than the line, behind Robot 3's lift, auto-confirms → `TestRobot3_TheFollowOnsRetrieveSpec`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRequestEmptyBin_PrimesTheVacantPositionAheadOfTheSwap`
- test: `TestRequestEmptyBin_PrimesTheVacantPositionAheadOfTheSwap` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_PrimesTheVacantPositionAheadOfTheSwap$'` · `shingo-edge/engine/request_empty_prime_test.go:101` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: a request sends the line's swap and nothing for a paired position; Core brings a bare one its bin and takes a wrong one home as it sends the robots → `TestRequestCensus` (empty-bin request, head occupied, paired bare)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequestEmptyBin_SecondPressMeetsTheSwap`
- test: `TestRequestEmptyBin_SecondPressMeetsTheSwap` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_SecondPressMeetsTheSwap$'` · `shingo-edge/engine/request_empty_prime_test.go:137` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: → `TestRequestOnce_TheSecondPressMeetsTheSwap` (empty-bin request)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestRequestEmptyBin_WholeCellStillSwaps`
- test: `TestRequestEmptyBin_WholeCellStillSwaps` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_WholeCellStillSwaps$'` · `shingo-edge/engine/request_empty_prime_test.go:165` @ `6c4ac35f` · tags `none`
- code: FOLD
- assertion map: → `TestRequestCensus` (empty-bin request, occupied)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestRequestEmptyBin_UnreachableCoreDoesNotPrime`
- test: `TestRequestEmptyBin_UnreachableCoreDoesNotPrime` · pkg `shingoedge/engine` · run `-run '^TestRequestEmptyBin_UnreachableCoreDoesNotPrime$'` · `shingo-edge/engine/request_empty_prime_test.go:187` @ `6c4ac35f` · tags `none`
- code: DEAD
- assertion map: no request reads what stands at a paired position → `TestRequest_SendsTheWholeSwapWhateverTheCopySays`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestPairedPrime_EveryButtonPrimesThenQueuesTheSwap`
- test: `TestPairedPrime_EveryButtonPrimesThenQueuesTheSwap` · pkg `shingoedge/engine` · run `-run '^TestPairedPrime_EveryButtonPrimesThenQueuesTheSwap$'` · `shingo-edge/engine/paired_prime_test.go:46` @ `6c4ac35f` · tags `none`
- code: STRENGTHEN (renamed `TestRequestOnce_TheSecondPressMeetsTheSwap`, `shingo-edge/engine/request_once_test.go`)
- assertion map: the second press, every button, kept. The first press now makes the two legs and nothing for the bare position
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestPairedPrime_NothingWhileASwapWorksTheCell`
- test: `TestPairedPrime_NothingWhileASwapWorksTheCell` · pkg `shingoedge/engine` · run `-run '^TestPairedPrime_NothingWhileASwapWorksTheCell$'` · `shingo-edge/engine/paired_prime_test.go:85` @ `6c4ac35f` · tags `none`
- code: STRENGTHEN (renamed `TestRequestOnce_NothingWhileASwapWorksTheCell`, `shingo-edge/engine/request_once_test.go`)
- assertion map: unchanged
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestApplyProducePlan_BothLegsGoOutPaired`
- test: `TestApplyProducePlan_BothLegsGoOutPaired` · pkg `shingoedge/engine` · run `-run '^TestApplyProducePlan_BothLegsGoOutPaired$'` · `shingo-edge/engine/paired_leg_uuid_test.go:68` @ `6c4ac35f` · tags `none`
- code: STRENGTHEN (renamed `TestSendSwap_BothLegsGoOutPaired`, same file)
- assertion map: unchanged, through the one sender both roles use
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestOccupancyKnownNodesOnly_ReadsTheListHeld`
- test: `TestOccupancyKnownNodesOnly_ReadsTheListHeld` · pkg `shingoedge/engine` · run `-run '^TestOccupancyKnownNodesOnly_ReadsTheListHeld$'` · `shingo-edge/engine/core_node_groups_test.go:117` @ `6c4ac35f` · tags `none`
- code: STRENGTHEN (renamed `TestRecordKnownNodesOnly_ReadsTheListHeld`, same file)
- assertion map: every row kept. The one reader left is START, so an empty name Core does not know now reads "cannot answer"
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing`
- test: `TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing` · pkg `shingoedge/engine` · run `-run '^TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing$'` · `shingo-edge/engine/dependent_positions_test.go:185` @ `6c4ac35f` · tags `none`
- code: STALE
- assertion map: what is coming to a paired position is read by Core, by the legs' places → `TestVacantPickup_ACarrierComingIsWaitedFor` (shingo-core)
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestTakeHome_TheStationsAskIsAMoveToItsHome`
- test: `TestTakeHome_TheStationsAskIsAMoveToItsHome` · pkg `shingocore/engine` · run `-run '^TestTakeHome_TheStationsAskIsAMoveToItsHome$'` · `shingo-core/engine/cancel_return_docker_test.go:1363` @ `82fcb6c9` · tags `docker`
- code: STALE
- assertion map: no station asks for a take-home by order: it asks `spare.keep` and Core decides. The move to the bin's home, and the refusals of a bin that is held or has no home → `TestSpareKeep_WhatTheSpotNeeds`; which home → `TestTakeHome_WhereEachBinOnAKeptSpotGoes`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestLiveOrderPlacing_OneStatementAnswersEachNode`
- test: `TestLiveOrderPlacing_OneStatementAnswersEachNode` · pkg `shingoedge/store` · run `-run '^TestLiveOrderPlacing_OneStatementAnswersEachNode$'` · `shingo-edge/store/orders_live_delivery_node_index_test.go:165` @ `26e62887` · tags `none`
- code: DEAD
- assertion map: the set form went with REQUEST's reading of a paired position, its one caller; `PlacingAt` asks of one node. Each node judged on its own → `TestLiveOrderPlacing_Answers`, `TestComingVectors_TheEdgesReadersAgree`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestChangeoverStart_CancelsAQueuedSwapsClearAndPrime`
- test: `TestChangeoverStart_CancelsAQueuedSwapsClearAndPrime` · pkg `shingoedge/engine` · run `-run '^TestChangeoverStart_CancelsAQueuedSwapsClearAndPrime$'` · `shingo-edge/engine/changeover_start_chain_test.go:23` @ `26e62887` · tags `none`
- code: STRENGTHEN (renamed `TestChangeoverStart_CancelsWhatWorksThePositionBehindTheFront`, same file)
- assertion map: every assertion kept: a move off the position behind the front, one to it, and the index leg are cancelled by START
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestStartLocksLine_ThePredicateTheDoorsReCheck`
- test: `TestStartLocksLine_ThePredicateTheDoorsReCheck` · pkg `shingoedge/engine` · run `-run '^TestStartLocksLine_ThePredicateTheDoorsReCheck$'` · `shingo-edge/engine/changeover_start_chain_test.go:108` @ `26e62887` · tags `none`
- code: STRENGTHEN (renamed `TestStartLockedLines_EveryChangingLineAndEverySpotLine`, same file)
- assertion map: the predicate by swap type is gone: START holds every line it changes, of every type, and every line that keeps a spot
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestWorksTheCell_APrimeToAPositionBehindTheFrontDoesNot`
- test: `TestWorksTheCell_APrimeToAPositionBehindTheFrontDoesNot` · pkg `shingoedge/engine` · run `-run '^TestWorksTheCell_APrimeToAPositionBehindTheFrontDoesNot$'` · `shingo-edge/engine/coming_to_another_position_test.go:20` @ `26e62887` · tags `none`
- code: STRENGTHEN (renamed `TestWorksTheCell_ABinToAPositionBehindTheFrontDoesNot`, same file)
- assertion map: every row kept, unchanged
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestProduceHoldSweep_TheScanDropsAStandingPile`
- test: `TestProduceHoldSweep_TheScanDropsAStandingPile` · pkg `shingoedge/engine` · run `-run '^TestProduceHoldSweep_TheScanDropsAStandingPile$'` · `shingo-edge/engine/uop_stranded_monitor_test.go:52` @ `923112a1` · tags `none`
- code: DUP
- assertion map: the boot pass and the scan are one method (`strandedMonitor.sweep`), so a standing pile dropped with one sweep row → `TestProduceHoldSweep_BootDropsAStandingPileAndTheNextBindTakesOne`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestChangeoverPress_PlansEachPositionFromItsOwnSeat`
- test: `TestChangeoverPress_PlansEachPositionFromItsOwnSeat` · pkg `shingoedge/engine` · run `-run '^TestChangeoverPress_PlansEachPositionFromItsOwnSeat$'` · `shingo-edge/engine/changeover_bare_position_test.go:54` @ `896b4cbb` · tags `none`
- code: STALE
- assertion map: a bare position no longer splits an index press's changeover; the same five floors, each one swap → `TestChangeoverPress_IsOneSwapWhateverStandsAtIt`; Core's half → `TestElseFrom_ABareBackIsFetchedForOnEveryFloor`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestCarryover_AVacantPositionIsRefilledNotRoundTripped`
- test: `TestCarryover_AVacantPositionIsRefilledNotRoundTripped` · pkg `shingoedge/engine` · run `-run '^TestCarryover_AVacantPositionIsRefilledNotRoundTripped$'` · `shingo-edge/engine/changeover_carryover_test.go:168` @ `cbab579b` · tags `none`
- code: STALE
- assertion map: START no longer reads the position: a vacant one makes the round trip, whose lift back names where to fetch → `TestCarryover_TheTripBackNamesWhereToFetch`; that the robot then fetches a bin after Tooling done → Core's `TestFit_IsTheEdgesPlanOrADifferenceWrittenDown` and `TestFitToFloor_AToolChangeGoesOnEveryFloor`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STALE — `TestToolChange_ItsLegCarriesAWrongSpareOut`
- test: `TestToolChange_ItsLegCarriesAWrongSpareOut` · pkg `shingoedge/engine` · run `-run '^TestToolChange_ItsLegCarriesAWrongSpareOut$'` · `shingo-edge/engine/keep_staged_carrier_test.go:62` @ `cbab579b` · tags `none`
- code: STALE
- assertion map: the leg clears the spot whatever the bins copy shows, but where a person stopped keep-staged → `TestToolChange_ItsLegClearsTheSpotItHoldsOn`; that a wrong bin goes and a right one stays → Core's `TestFitToFloor_AToolChangeGoesOnEveryFloor`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles`
- test: `TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles` · pkg `shingocore/dispatch` · run `-run '^TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles$'` · `shingo-core/dispatch/complex_no_shuffle_slot_docker_test.go:147` @ `896b4cbb` · tags `docker`
- code: DUP
- assertion map: intake's own burial entry is gone, and a buried request goes to the acquire as every other does. The wait, its cause, nothing held and the dig once a slot frees → `TestComplexReplay_NoShuffleSlot_WaitsThenReshuffles`; the station told once, through the door → `TestQueueReason_EachIntakePathSendsOneMessage`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DUP — `TestComplexIntake_PlannerFaultStillFails`
- test: `TestComplexIntake_PlannerFaultStillFails` · pkg `shingocore/dispatch` · run `-run '^TestComplexIntake_PlannerFaultStillFails$'` · `shingo-core/dispatch/complex_no_shuffle_slot_docker_test.go:218` @ `896b4cbb` · tags `docker`
- code: DUP
- assertion map: the same entry: a geometry fault fails the parent → `TestComplexReplay_PlannerFaultStillFails`, which now also asserts the one failed event
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestOperatorStations_AHeldRequestAnswersSent`
- test: `TestOperatorStations_AHeldRequestAnswersSent` · pkg `shingoedge/www` · run `-run '^TestOperatorStations_AHeldRequestAnswersSent$'` · `shingo-edge/www/handlers_operator_stations_test.go:1749` @ `79245bf5` · tags `none`
- code: DEAD
- assertion map: its two doors answered a stub engine's `ErrAskPending`; the engine makes no ask for a REQUEST, so neither door is answered so and both arms are gone. The answer itself → `TestWriteAskPending_SaysSentNotFailed`; at a door that asks → `TestOperatorStations_APendingPushBinIsHeldAsAnAsk`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestCreateComplexOrderSibling_CarriesSiblingUUID`
- test: `TestCreateComplexOrderSibling_CarriesSiblingUUID` · pkg `shingoedge/orders` · run `-run '^TestCreateComplexOrderSibling_CarriesSiblingUUID$'` · `shingo-edge/orders/manager_db_test.go:161` @ `79245bf5` · tags `none`
- code: FOLD
- assertion map: renamed with the door the code uses: the creator it called had no caller but this test. Every assertion kept → `TestCreateComplexOrderPaired_CarriesSiblingUUID`, which also asserts the leg goes out and is stored under the uuid minted for it
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` on `CreateComplexOrderPaired`
- verified at: the commit that adds this row

### FOLD — `TestStillTheProcesss`
- test: `TestStillTheProcesss` · pkg `shingocore/dispatch` · run `-run '^TestStillTheProcesss$'` · `shingo-core/dispatch/swap_peer_test.go:242` @ `79245bf5` · tags `docker`
- code: FOLD
- assertion map: renamed with the rule it pins (`stillWorksTheProcess`); every case and assertion kept → `TestStillWorksTheProcess`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: two `PIN:` lines in `swap_peer.go`
- verified at: the commit that adds this row

### STRENGTHEN — `TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount`
- test: `TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount` · pkg `shingoedge/engine` · run `-run '^TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount$'` · `shingo-edge/engine/side_cycle_pins_test.go:575` @ `896b4cbb` · tags `none`
- code: STRENGTHEN (renamed `TestPinConfirmL1_OldestDeliveredAtTheCoreNode`, same file: the receipt goes ahead of the LOAD's ask, so it has no count to say)
- assertion map: which order is confirmed, through a sibling row and past a delivered full, kept unchanged. The receipt's count: the LOAD's → 0
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: `docs/scars.md`, edge-engine-l2-guard-sibling-row
- verified at: the commit that adds this row

### DEAD — `TestRecordLinesideCarrierUndoably_PutsBackOnlyWhatItWrote`
- test: `TestRecordLinesideCarrierUndoably_PutsBackOnlyWhatItWrote` · pkg `shingoedge/engine` · run `-run '^TestRecordLinesideCarrierUndoably_PutsBackOnlyWhatItWrote$'` · `shingo-edge/engine/lineside_carrier_doorway_test.go:112` @ `896b4cbb` · tags `none`
- code: DEAD
- assertion map: the early record of a LOAD's part and its undo are deleted: the empty is received before the ask, so nothing of the LOAD is written ahead of Core's answer → `TestLoadBin_TheEmptysReceiptGoesAheadOfTheAsk`, `TestLoadBin_ARefusedLoadRecordsNoIdentity`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### STRENGTHEN — `TestJSUnits`, the station tile's and panel's cases
- test: `TestJSUnits` (kept) · pkg `shingoedge/www` · run `-run 'TestJSUnits/operator-(tile|modal-waiting|modal-pair-wait|modal-departed|queue-cause|render-drain|render-state-words|release-purpose|board-model|loader-station).test.js'` · `shingo-edge/www/jsunits_test.go:17` @ `4be56102` · tags `none`
- code: STRENGTHEN: the cases of what the tile and its panel no longer draw are gone from the scripts, each with a successor in the new `operator-tile.test.js` or in its own script
- assertion map: `waitingLabel`, `blockerPhrase` and `pairWaitingLabel`'s one long label → how many of the two robots are parked on the button, each cause once under it (operator-modal-pair-wait, operator-modal-waiting). `withQueueCause` → the cause under the button (operator-queue-cause). `orderStatusChip`'s words, no raw status → `ordersSaid` (operator-modal-departed). `isReleaseReady`'s glow → the tile is blue exactly when the card has a RELEASE (operator-release-purpose, operator-tile). `appendETAPills`, `unloaderWindowColour`, `windowWords`, the chips and their confirm, the held keeper's paragraph → `tileView`'s one status and the panel's rows (operator-tile, operator-loader-station section 21)
- mutation: 11 rules of `operator-tile.js` and `operator-modal.js` removed one at a time, each red
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: the `PIN:` lines on `pairWaitAction`, `ordersSaid` and `moves`
- verified at: the commit that adds this row

### FOLD — `TestReorderHoldChip`
- test: `TestReorderHoldChip` · pkg `shingoedge/domain` · run `-run '^TestReorderHoldChip$'` · `shingo-edge/domain/reorder_hold_words_test.go:14` @ `4be56102` · tags `none`
- code: FOLD
- assertion map: renamed with the function: the tile says one word for both keepers ("off", "paused") and nothing where the header says it → `TestKeeperChip`, every hold kept. The reorder point the chip carried, the pack of a produce claim and the parts in brackets → `TestReorderPointNote`. Which cause, who and when → `TestAutoReorderHeld`, `TestKeepStagedHeld`
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### DEAD — `TestStageOperatorEmpty_NilLoader`
- test: `TestStageOperatorEmpty_NilLoader` · pkg `shingoedge/engine` · run `-run '^TestStageOperatorEmpty_NilLoader$'` · `shingo-edge/engine/loader_retrieve_ask_test.go:169` @ `896b4cbb` · tags `none`
- code: DEAD
- assertion map: `stageOperatorEmpty` is folded into its one caller, `maybeStageLoaderEmpty`, whose two callers never pass a nil loader (`rePushOwnLoader` returns on one, `SweepPushLoaders` ranges over the loaders); the nil guard went with it
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row

### FOLD — `TestStageOperatorEmpty_NoInboundTracePrefix`
- test: `TestStageOperatorEmpty_NoInboundTracePrefix` · pkg `shingoedge/engine` · run `-run '^TestStageOperatorEmpty_NoInboundTracePrefix$'` · `shingo-edge/engine/loader_retrieve_ask_test.go:179` @ `896b4cbb` · tags `none`
- code: FOLD
- assertion map: renamed `TestLoaderPush_NoInboundTracePrefix` with the function it calls; the skip still asks nothing and says so under the same prefix, without the payload, which the push never names
- mutation: none run
- coverage Δ: not measured (no before/after profile was taken)
- citations rewritten: none
- verified at: the commit that adds this row
