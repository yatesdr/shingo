//go:build sim

package engine

import (
	"context"
	"errors"
	"strconv"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	ordermgr "shingoedge/orders"
	"shingoedge/release"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// The sim-mode auto operator. It subscribes to the engine EventBus and, after a
// configurable delay, performs the manual-swap LOAD / CLEAR a person would: an
// empty delivered to a manual_swap produce node is LOADed, a full delivered to
// a manual_swap consume node is CLEARed. It is in package engine, sim-tagged, to
// use loadActiveNode and LoadBin/ClearBin without widening the engine's API.
//
// It runs a scheduled changeover (sim.operators.changeovers, sim_changeover.go)
// as a person does: START, the RELEASEs the screen offers, and CUTOVER once the
// gate reads can_complete with no blockers. Nothing else in the sim starts or
// cuts over a changeover; the CATID monitor (plc_catid_monitor.go) is production.

type simOperator struct {
	e   *Engine
	ops config.SimOperatorsConfig
	clk clock.Clock // sim clock; its After scales delays by live speed
	ctx context.Context

	// classify maps a delivered-to node to its operator action; a function
	// field so tests can inject a stub (the default reads the node's claim).
	classify func(nodeID int64) (delay time.Duration, label string, action func() error, ok bool)

	mu         lockcheck.Mutex[lockorder.SimOperator]
	pending    map[int64]bool // nodes with a LOAD/CLEAR scheduled/in-flight (idempotence)
	releasing  map[int64]bool // orders with a swap-ready release scheduled/in-flight
	confirming map[int64]bool // delivered swap legs with a confirm scheduled/in-flight
	// pressed is the station wait each leg's RELEASE went out for, kept only
	// with release_once (notePressed, pressedAtThisWait). Made on first use.
	pressed map[int64]pressedWait

	// changeovers are the scheduled changeovers (sim_changeover.go), counted
	// from startedAt on the sim clock. Read and written by the reconcile
	// goroutine only.
	changeovers []changeoverRun
	startedAt   time.Time

	// marketSlots caches the combined market's storage-slot node names for the
	// negative-bin sweep (clearNegativeBins). Populated lazily; read only by the
	// single reconcile goroutine, so no lock is needed.
	marketSlots []string
}

// StartSimOperator wires the sim operator to the EventBus. Sim builds only;
// called from the edge composition root's startSimSubsystems when
// sim.operators.enabled. The driver/fake run on their own clocks today; a
// shared clock for a manual-clock integration harness is deferred (J16).
func (e *Engine) StartSimOperator(ctx context.Context, simCfg config.SimConfig, clk clock.Clock) {
	op := &simOperator{
		e:           e,
		ops:         simCfg.Operators,
		clk:         clk,
		ctx:         ctx,
		pending:     make(map[int64]bool),
		releasing:   make(map[int64]bool),
		confirming:  make(map[int64]bool),
		startedAt:   clk.Now(),
		changeovers: newChangeoverRuns(simCfg.Operators.Changeovers),
	}
	op.classify = op.classifyFromClaim
	// The bus is synchronous (D4): handlers must not block — they dedupe and
	// spawn a delayed worker, then return. onDelivered drives the post-delivery
	// LOAD/CLEAR; onStatusChanged drives the swap-ready release. A scheduled
	// changeover is driven from the reconcile sweep (driveChangeovers).
	e.Events.SubscribeTypes(op.onDelivered, EventOrderDelivered)
	e.Events.SubscribeTypes(op.onStatusChanged, EventOrderStatusChanged)
	e.logFn("[sim] sim operator started (loader_auto_load=%s unloader_auto_clear=%s swap_release=%s)",
		op.loaderDelay(), op.unloaderDelay(), op.swapReleaseDelay())

	// The SubscribeTypes handlers fire on live transitions only, so an order
	// already mid-choreography at start (an Edge restart) would orphan;
	// runReconcileLoop re-derives pending actions from the database at start
	// and on a tick, through the same idempotent schedule* helpers.
	// PIN: TestSimOperator_ReconcileDrivesEveryScheduler
	go op.runReconcileLoop()
}

// dwell waits out a simulated operator's reaction time and reports whether the
// worker that called it may still act.
//
// THE RE-CHECK AFTER THE WAKE IS THE POINT, and it is what four hand-written
// copies of this select did not have. `select` picks uniformly at random among
// ready cases, so a worker whose timer and whose cancellation come due together
// takes the timer half the time and walks on into an operator that is stopping.
// Asking op.ctx a second time, after the wait rather than during it, makes
// cancellation win whenever it has happened at all.
func (op *simOperator) dwell(d time.Duration) bool {
	select {
	case <-op.ctx.Done():
		return false
	case <-op.clk.After(d):
	}
	return op.ctx.Err() == nil
}

// hasStore reports whether this operator still has an Edge store to read. A
// scheduled worker holds the Engine across a wait the sim clock can stretch,
// and a test fixture's Engine has no db, so a worker that wakes checks this
// before it touches the store.
// PIN: TestSimOperator_AWokenReleaseWorkerSurvivesAnEngineWithNoStore
func (op *simOperator) hasStore() bool { return op.e != nil && op.e.db != nil }

func (op *simOperator) loaderDelay() time.Duration {
	d := 5 * time.Second
	if op.ops.LoaderAutoLoad > 0 {
		d = op.ops.LoaderAutoLoad
	}
	// Base (simulated) delay; the sim clock's After applies the live speed
	// multiplier, so scaling here too would double-count.
	return d
}

func (op *simOperator) unloaderDelay() time.Duration {
	d := 8 * time.Second
	if op.ops.UnloaderAutoClear > 0 {
		d = op.ops.UnloaderAutoClear
	}
	return d // base delay; the sim clock's After applies live speed
}

func (op *simOperator) onDelivered(ev Event) {
	d, ok := ev.Payload.(OrderDeliveredEvent)
	if !ok || d.ProcessNodeID == nil {
		return
	}
	if !op.deliveryLandedHere(d) {
		// The bin this order was carrying came to rest somewhere else. Scheduling
		// a LOAD/CLEAR here would act on a node the delivery did not fill.
		op.e.debugFn("[sim] operator: order %d is tracked at node %d but its bin landed elsewhere — no LOAD/CLEAR",
			d.OrderID, *d.ProcessNodeID)
		return
	}
	op.schedule(*d.ProcessNodeID)                   // LOAD/CLEAR for manual_swap nodes
	op.scheduleConfirm(d.OrderID, *d.ProcessNodeID) // sign off swap legs delivered to a line node
}

// deliveryLandedHere reports whether the delivered order left a bin at the
// process node it is tracked against. A move whose source is this slot is the
// slot's bin leaving (an unloader's U2 is tracked at its window), so its
// delivery schedules no CLEAR; anything else (a delivery here, a complex leg
// with no delivery_node, an unreadable row) schedules as before.
// PIN: TestSimOperator_OutboundDeliveryDoesNotScheduleAClear, TestSimOperator_ReconcileOutboundDeliveryDoesNotScheduleAClear
func (op *simOperator) deliveryLandedHere(d OrderDeliveredEvent) bool {
	if op.e == nil || op.e.db == nil {
		return true // no store wired (unit fixtures) — behave exactly as before
	}
	node, err := op.e.db.GetProcessNode(*d.ProcessNodeID)
	if err != nil || node == nil || node.CoreNodeName == "" {
		return true // cannot tell — behave exactly as before
	}
	order, err := op.e.db.GetOrder(d.OrderID)
	if err != nil || order == nil {
		return true
	}
	return !(order.SourceNode == node.CoreNodeName && order.DeliveryNode != node.CoreNodeName)
}

// confirmDelay is the operator's reaction time before signing off a delivered
// swap leg — the headless equivalent of confirming receipt at the line. The sim
// clock's After scales it by live speed.
const confirmDelay = 2 * time.Second

// scheduleConfirm dedupes by order and spawns the confirm worker. Safe on the
// synchronous bus — it never blocks.
func (op *simOperator) scheduleConfirm(orderID, nodeID int64) {
	op.mu.Lock()
	if op.confirming[orderID] {
		op.mu.Unlock()
		return
	}
	op.confirming[orderID] = true
	op.mu.Unlock()
	go op.runConfirm(orderID, nodeID)
}

// runConfirm signs off a swap leg that delivered to a produce or consume line
// node: the sim has no person to confirm, and Core's auto-confirm sweep cannot
// move the Edge order, so the leg would sit delivered and CanAcceptOrders would
// block the next relief. ConfirmDelivery is the Edge receipt
// (docs/dev-env/sim-plant-design.md): both sides reach confirmed. It skips
// manual_swap nodes (LOAD/CLEAR confirm those), an auto-confirm leg (it signs
// itself off), and a leg that does not touch this node (legTouchesNode over a
// complex order's steps, delivery_node for a simple one), and re-checks
// delivered after the dwell.
// PIN: TestSimOperator_LegServesNode_ReadsStepsNotDeliveryNode, TestSimOperator_LegServesNode_SimpleOrderUsesDeliveryNode
func (op *simOperator) runConfirm(orderID, nodeID int64) {
	defer func() {
		op.mu.Lock()
		delete(op.confirming, orderID)
		op.mu.Unlock()
	}()

	node, _, claim, err := loadActiveNode(op.e.db, nodeID)
	if err != nil || node == nil || claim == nil {
		return
	}
	if claim.IsLoaderNode() {
		return // loader/unloader — LOAD/CLEAR owns its lifecycle
	}
	order, err := op.e.db.GetOrder(orderID)
	if err != nil || order == nil {
		return
	}
	if order.AutoConfirm {
		return // signs itself off on FINISHED; a receipt here would race it
	}
	if !op.legServesNode(order, node.CoreNodeName) {
		return
	}

	if !op.dwell(confirmDelay) {
		return
	}

	// Re-read after the dwell — Core's sweep or a sibling may have advanced it.
	order, err = op.e.db.GetOrder(orderID)
	if err != nil || order == nil || order.Status != protocol.StatusDelivered {
		return
	}
	if err := op.e.orderMgr.ConfirmDelivery(orderID, order.Quantity); err != nil {
		op.e.debugFn("[sim] operator auto-confirm order %d rejected: %v", orderID, err)
		return
	}
	op.e.logFn("[sim] operator auto-confirm delivered leg order %d at %s", orderID, node.CoreNodeName)
}

// legServesNode reports whether this order is one the operator at coreNodeName
// would sign for. A complex leg is judged by its STEPS (see runConfirm); a simple
// order by its delivery node, which says exactly where its one bin goes.
func (op *simOperator) legServesNode(order *storeorders.Order, coreNodeName string) bool {
	if order.OrderType != protocol.OrderTypeComplex {
		return order.DeliveryNode == coreNodeName
	}
	stepsJSON, err := op.e.db.GetOrderStepsJSON(order.ID)
	if err != nil {
		op.e.debugFn("[sim] operator confirm: order %d — cannot load steps: %v", order.ID, err)
		return false
	}
	steps, err := decodeSteps(stepsJSON)
	if err != nil {
		op.e.debugFn("[sim] operator confirm: order %d — %v", order.ID, err)
		return false
	}
	return legTouchesNode(steps, coreNodeName)
}

// legTouchesNode reports whether the leg does anything at node at all — waits,
// picks up, or drops off. Weaker than protocol.PlacesBinAt, and deliberately so: it
// answers "is this node part of this leg's job?", not "does the bin end up here".
// Press-index R1 serves the press by CLEARING it, so it leaves no bin behind and
// still needs signing off.
func legTouchesNode(steps []protocol.ComplexOrderStep, node string) bool {
	if node == "" {
		return false
	}
	for _, s := range steps {
		if s.Node == node {
			return true
		}
	}
	return false
}

// schedule dedupes by node and spawns the LOAD/CLEAR worker. It is
// safe on the synchronous EventBus. A second delivery to a node already in the
// delay window is dropped — engine validation is the backstop if it slips
// through.
func (op *simOperator) schedule(nodeID int64) {
	op.mu.Lock()
	if op.pending[nodeID] {
		op.mu.Unlock()
		return
	}
	op.pending[nodeID] = true
	op.mu.Unlock()
	go op.run(nodeID)
}

func (op *simOperator) run(nodeID int64) {
	defer func() {
		op.mu.Lock()
		delete(op.pending, nodeID)
		op.mu.Unlock()
	}()

	delay, label, action, ok := op.classify(nodeID)
	if !ok {
		return
	}
	if !op.dwell(delay) {
		return
	}

	// A LOAD/CLEAR can land in a gap (the empty not yet at the slot, the last
	// bin still awaiting its move out), and the node has no person to come
	// back, so it retries a bounded number of times; action() re-reads the
	// node's bins each call, so a retry before the slot is ready does nothing.
	const (
		maxAttempts = 8
		retryDelay  = 4 * time.Second
	)
	for attempt := 1; ; attempt++ {
		err := action()
		if err == nil {
			op.e.logFn("[sim] operator auto-%s node %d (attempt %d)", label, nodeID, attempt)
			return
		}
		if attempt >= maxAttempts {
			// Gave up: a precondition stayed unmet (order cancelled, slot never freed).
			op.e.debugFn("[sim] operator auto-%s node %d gave up after %d attempts: %v", label, nodeID, attempt, err)
			return
		}
		op.e.debugFn("[sim] operator auto-%s node %d attempt %d not ready, retrying: %v", label, nodeID, attempt, err)
		if !op.dwell(retryDelay) {
			return
		}
	}
}

// defaultSwapReleaseDelay is the simulated operator reaction time between a
// swap reaching its swap-ready wait (status "staged") and the operator pushing
// Release. The sim clock's After scales it by live speed.
const defaultSwapReleaseDelay = 3 * time.Second

// swapReleaseDelay is the configured reaction time, or the default.
//
// A KNOB BECAUSE THE DEFAULT CLOSES THE WINDOW UNDER TEST. Three seconds is a
// good imitation of a person and a poor instrument: a scenario built to observe
// a HELD release — one leg staged, its sibling still coming — has three seconds
// to look before the operator releases anyway.
// PIN: TestSimOperator_SwapReleaseDelayIsConfigurable
func (op *simOperator) swapReleaseDelay() time.Duration {
	if op.ops.SwapRelease > 0 {
		return op.ops.SwapRelease
	}
	return defaultSwapReleaseDelay
}

// onStatusChanged is the swap-ready auto-release trigger. Produce and consume
// single/two-robot swaps share one choreography (BuildSwapDispatch): both dwell
// at a "wait" leg until the operator confirms the swap, at which point the order
// is "staged" and the HMI lights a Release button. The sim has no human, so when
// an order reaches "staged" we fire that same release after a short delay — the
// headless equivalent of the click — once the bin is done (binNotDone); until
// then the reconcile sweep looks again. Simple moves and ingest-only modes never
// stage, so they're untouched. Must not block (synchronous bus): it dedupes and
// spawns a delayed worker, then returns.
func (op *simOperator) onStatusChanged(ev Event) {
	d, ok := ev.Payload.(OrderStatusChangedEvent)
	if !ok {
		return
	}
	if d.NewStatus == "staged" {
		op.scheduleRelease(d.OrderID)
	}
}

// scheduleRelease dedupes by order and spawns the swap-ready release worker.
// Called from both the live staged-transition event and the reconciliation
// sweep, so it must be idempotent — the releasing map guarantees at most one
// runRelease per order.
func (op *simOperator) scheduleRelease(orderID int64) {
	op.mu.Lock()
	if op.releasing[orderID] {
		op.mu.Unlock()
		return
	}
	op.releasing[orderID] = true
	op.mu.Unlock()
	go op.runRelease(orderID)
}

// reconcileInterval is how often the restart-safety sweep re-derives pending
// operator actions from current state. The sim clock's ticker scales it by live
// speed, matching the other operator delays.
const reconcileInterval = 10 * time.Second

// runReconcileLoop drives reconcile() once immediately (the restart-safety net)
// then on every reconcileInterval tick until ctx is done.
func (op *simOperator) runReconcileLoop() {
	op.reconcile()
	t := op.clk.NewTicker(reconcileInterval)
	defer t.Stop()
	for {
		select {
		case <-op.ctx.Done():
			return
		case <-t.C():
			op.reconcile()
		}
	}
}

// reconcile scans current non-terminal orders and drives any pending operator
// action through the same idempotent schedule* helpers the live-event handlers
// use. This is what makes the operator restart-safe: on startup (and periodically
// thereafter) it acts on orders that were already staged/delivered before this
// process existed — which the event subscriptions, being live-only, never see.
// The dedupe maps make redundant calls (event + sweep) harmless no-ops.
func (op *simOperator) reconcile() {
	active, err := op.e.db.ListActiveOrders()
	if err != nil {
		op.e.debugFn("[sim] reconcile: list active orders: %v", err)
		return
	}
	pending := 0
	for i := range active {
		o := active[i]
		switch o.Status {
		case protocol.StatusStaged:
			// No cutover arm: the release trunk flips the pair itself when the
			// partner can feed the line, so scheduleRelease is the whole action.
			// A LaneHeld leg is Core's to release and runRelease would be
			// refused, so the sweep does not schedule it.
			if o.LaneHeld {
				continue
			}
			op.scheduleRelease(o.ID)
			pending++
		case protocol.StatusDelivered:
			// The test onDelivered makes: a leg whose bin LEFT this node (a U2
			// empty-out) is not a delivery here, so neither a LOAD/CLEAR nor a
			// confirm belongs to it.
			// PIN: TestSimOperator_ReconcileOutboundDeliveryDoesNotScheduleAClear
			if o.ProcessNodeID != nil &&
				op.deliveryLandedHere(OrderDeliveredEvent{OrderID: o.ID, ProcessNodeID: o.ProcessNodeID}) {
				op.schedule(*o.ProcessNodeID)              // LOAD/CLEAR for manual_swap nodes
				op.scheduleConfirm(o.ID, *o.ProcessNodeID) // confirm delivered-at-line legs
				pending++
			}
		}
	}
	if pending > 0 {
		op.e.debugFn("[sim] reconcile: drove %d pending order(s)", pending)
	}
	// Negative-bin sweep: partials are fine in the combined market, but negative-UOP
	// bins must not circulate — reset them to clean empties. See clearNegativeBins.
	op.clearNegativeBins()
	// And the NODE sweep, which is the other half of restart-safety. See below.
	op.sweepManualSwapNodes()
	// The scheduled changeovers: START, and CUTOVER when the gate allows.
	op.driveChangeovers()
}

// sweepManualSwapNodes drives any manual_swap node holding a bin it should
// have acted on, whether or not an order says so: a loader holding an empty
// carrier is LOADed, an unloader holding a full bin is CLEARed
// (operatorHasWorkAt). It asks the node, not an order, so a bin that arrived
// any way (an order, a delivery-node fallback that emits no delivered event, a
// hand, a restart mid-swap) is acted on within a reconcile tick, and run()'s
// give-up is not permanent. It reads bins before it schedules, since a node
// with nothing to do costs eight retries per tick. The read is the board's
// (LocalNodeBins, Reading), as a person reads the sign: nothing swept while
// the bins are not known or the doors wait on Core.
// PIN: TestStageTwoPin_G17_TheSimClearsAtStageTwo
func (op *simOperator) sweepManualSwapNodes() {
	held := op.e.LocalNodeBins()
	if known, waiting := held.Reading(); !known || waiting {
		return
	}
	nodes, err := op.e.db.ListProcessNodes()
	if err != nil {
		op.e.debugFn("[sim] node sweep: list process nodes: %v", err)
		return
	}
	// wantsEmpty distinguishes the two readings: a loader is waiting for an empty
	// carrier to fill, an unloader for a full bin to drain.
	type target struct {
		id         int64
		wantsEmpty bool
		taps       bool // the station's panel is worked for every cart (sim_operator_tap.go)
	}
	byName := make(map[string]target, len(nodes))
	names := make([]string, 0, len(nodes))
	for i := range nodes {
		n := nodes[i]
		if n.CoreNodeName == "" {
			continue
		}
		// THE ENGINE METHOD, not the package function — see classifyFromClaim for
		// why that distinction is load-bearing for Core-owned loaders.
		node, runtime, claim, lErr := op.e.loadActiveNode(n.ID)
		if lErr != nil || !claim.IsLoaderNode() {
			continue
		}
		// Same A/B rule the classifier applies: a bin parked at the inactive side
		// is not the operator's to act on.
		if claim.PairedCoreNode != "" && runtime != nil && !runtime.ActivePull {
			continue
		}
		// A stage-2 window (TakesBare, a produce loader) is worked as an
		// unloader's: it wants a stocked cart, never an empty one.
		switch {
		case claim.ActsAsUnloader():
			byName[n.CoreNodeName] = target{id: n.ID, wantsEmpty: false, taps: op.unloaderTapAt(node) != ""}
		case claim.Role == protocol.ClaimRoleProduce:
			byName[n.CoreNodeName] = target{id: n.ID, wantsEmpty: true}
		default:
			continue
		}
		names = append(names, n.CoreNodeName)
	}
	if len(names) == 0 {
		return
	}
	swept := 0
	for _, name := range names {
		row, ok := held.Rows[name]
		if !ok {
			continue
		}
		t := byName[name]
		work := operatorHasWorkAt(t.wantsEmpty, row.BinID, row.Stocked)
		if t.taps {
			work = op.operatorTapsAt(row)
		}
		if !work {
			continue // nothing for the operator to do at this node right now
		}
		op.schedule(t.id) // deduped against anything already pending
		swept++
	}
	if swept > 0 {
		op.e.debugFn("[sim] node sweep: %d manual_swap node(s) holding an actionable bin", swept)
	}
}

// operatorHasWorkAt is the sweep's decision: does the bin at this node need the
// operator? A loader wants an empty carrier, an unloader a full bin. A row with
// bin id 0 is a node standing empty, not an empty carrier. Not stocked is
// empty (a count of 0 or below), so an over-consumed negative carrier at a
// loader window still waits to be filled.
// PIN: TestOperatorHasWorkAt
func operatorHasWorkAt(wantsEmpty bool, binID int64, stocked bool) bool {
	if binID == 0 {
		return false // the node is standing empty; there is nothing to act on
	}
	return !stocked == wantsEmpty
}

// negBinMarket is deleted: the markets are derived (collectMarketSlots), since
// a market name written down here can disagree with the plant.
// PIN: TestSimOperator_NamesNoPlantsNodes

// clearNegativeBins resets any negative-UOP bin in the plant's markets to a
// clean empty (payload cleared, uop 0): a market tolerates partial bins, but an
// over-consumed carrier must not re-enter circulation as supply or foul the
// empty pool. It polls market state rather than waiting on an order event, and
// runs from reconcile() (one goroutine), so marketSlots needs no lock.
func (op *simOperator) clearNegativeBins() {
	if op.e.cfg.SimCoreAPI == "" {
		return
	}
	if op.marketSlots == nil {
		op.marketSlots = op.collectMarketSlots()
	}
	if len(op.marketSlots) == 0 {
		return
	}
	// AN ORACLE READ: the negative count is the simulated floor's fact, which
	// no Edge-facing row carries (the bins table has no count, and the market's
	// slots are not on the watch list), so it is Core's own bin read
	// (sim_core_oracle.go), sim builds only.
	bins, err := readSimFloorBins(op.e.cfg.SimCoreAPI, op.marketSlots)
	if err != nil || len(bins) == 0 {
		return
	}
	cleared := 0
	for _, slot := range op.marketSlots {
		b, ok := bins[slot]
		if ok && b.Occupied && b.UOPRemaining < 0 {
			// Core hands back the new generation stamp, and the operator paths at
			// the LINE write it to their runtime row so the station keeps counting
			// under the current one. There is no runtime row here: this sweeps
			// supermarket slots, not a claim's window. So the stamp is dropped on
			// purpose rather than by omission.
			req := protocol.BinClearRequest{NodeName: slot, BinID: b.BinID}
			if _, err := askOrRefuse[BinClearResponse](op.e, protocol.AskBinClear, req); op.e.refused(err) == nil {
				cleared++
			}
		}
	}
	if cleared > 0 {
		op.e.logFn("[sim] operator cleared %d negative bin(s) across %d market slot(s) (reset to clean empties)", cleared, len(op.marketSlots))
	}
}

// collectMarketSlots enumerates the leaf storage-slot node names under the
// plant's markets, read from Core's node list (sim_core_oracle.go): a market's
// children are its lanes and direct slots, each lane's children its slots, and
// a child with no children is a slot. The markets are the active claims'
// InboundSource and OutboundDestination, the names the cells draw from and push
// into, so nothing has to be kept in step with the plant. A name that is not a
// group is a single slot.
func (op *simOperator) collectMarketSlots() []string {
	nodes, err := op.e.db.ListProcessNodes()
	if err != nil {
		op.e.debugFn("[sim] market slots: list process nodes: %v", err)
		return nil
	}
	markets := map[string]bool{}
	for i := range nodes {
		_, _, claim, lErr := op.e.loadActiveNode(nodes[i].ID)
		if lErr != nil || claim == nil {
			continue
		}
		for _, name := range []string{claim.InboundSource, claim.OutboundDestination} {
			if name != "" {
				markets[name] = true
			}
		}
	}

	seen := map[string]bool{}
	var slots []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			slots = append(slots, name)
		}
	}
	// One read of Core's node list for the whole walk (sim_core_oracle.go); a
	// failed read leaves every market a single slot, as an unanswered children
	// read did.
	tree, err := readSimNodeTree(op.e.cfg.SimCoreAPI)
	if err != nil {
		op.e.debugFn("[sim] market slots: read Core's nodes: %v", err)
		tree = &simNodeTree{}
	}
	for market := range markets {
		lanes := tree.childNames(market, true)
		if len(lanes) == 0 {
			add(market) // not a group — a node named directly
			continue
		}
		for _, lane := range lanes {
			laneSlots := tree.childNames(lane, false)
			if len(laneSlots) == 0 {
				add(lane) // direct slot child of the group
				continue
			}
			for _, s := range laneSlots {
				add(s)
			}
		}
	}
	return slots
}

// runRelease dwells for the operator-reaction delay, then pushes the release
// once the bin is done (binNotDone).
func (op *simOperator) runRelease(orderID int64) { op.release(orderID, true) }

func (op *simOperator) release(orderID int64, whenDone bool) {
	defer func() {
		op.mu.Lock()
		delete(op.releasing, orderID)
		op.mu.Unlock()
	}()
	if !op.dwell(op.swapReleaseDelay()) {
		return
	}
	// AND IT MUST STILL HAVE AN ENGINE TO ACT ON. See dwell's note: the sim
	// clock can make the wait above arbitrarily long, and this is the only
	// worker whose first act on waking is to reach into the store.
	if !op.hasStore() {
		return
	}
	// A leg parked at a wait Core releases (a lane wait, a vacate hold, a kind
	// this Edge does not know) is Core's (protocol.IsCoreWaitKind); Core's next
	// OrderStaged, at the station wait, schedules this again.
	// PIN: TestPinSimOperator_CoreHeldWaitIsNotReleased
	if o, err := op.e.db.GetOrder(orderID); err == nil && protocol.IsCoreWaitKind(o.WaitKind) {
		return
	}
	// A LaneHeld leg (a Core-created child with no Edge step plan) is Core's
	// to release and Core refuses it; the refusal rolls back to staged and
	// would reschedule this forever. Checked before the pair branch.
	// PIN: TestPinSimOperator_LaneHeldChildIsNotReleased
	if o, err := op.e.db.GetOrder(orderID); err == nil && o.LaneHeld {
		return
	}
	// WHAT THE SCREEN OFFERS: a leg's RELEASE while it stands staged with no
	// release pressed for its wait, sent or held (isStationReleasable in
	// operator-modal.js). A staged sibling is pressed on its own trigger. With
	// release_once, a leg pressed at this wait already is not pressed again.
	// PIN: TestSimOperator_PressesOnlyALegTheScreenOffers, TestSimOperator_ReleaseOncePressesARolledBackReleaseOnce
	if o, err := op.e.db.GetOrder(orderID); err == nil {
		if o.Status != protocol.StatusStaged || o.ReleaseSent || o.ReleaseWaits {
			op.e.debugFn("[sim] operator leaves order %d: the screen offers no RELEASE for it (%s, release sent %v, held %v)",
				orderID, o.Status, o.ReleaseSent, o.ReleaseWaits)
			return
		}
		if op.pressedAtThisWait(o) {
			return
		}
	}
	// A same-part swap waits for its bin to be done; the sweep looks again.
	// PIN: TestSimOperator_ReleasesASamePartSwapWhenTheBinIsDone
	if o, err := op.e.db.GetOrder(orderID); whenDone && err == nil && o.ProcessNodeID != nil {
		if why := op.binNotDone(*o.ProcessNodeID, orderID); why != "" {
			op.e.debugFn("[sim] operator leaves order %d staged: %s", orderID, why)
			return
		}
	}
	// THE TILE'S CHANGEOVER RELEASE, where the screen shows one: RELEASE:
	// TOOLING DONE or RELEASE: READY, through the changeover's release door,
	// sending what its offer takes.
	if o, err := op.e.db.GetOrder(orderID); err == nil && o.ProcessNodeID != nil {
		if node, nerr := op.e.db.GetProcessNode(*o.ProcessNodeID); nerr == nil && node != nil {
			if purpose, offer, ok := op.changeoverRelease(node.ID); ok {
				disp, _ := op.consumeDisposition(node.ID, offer)
				disp.CalledBy = "sim-operator"
				if _, err := op.e.ReleaseChangeoverWaitFor(node.ProcessID, node.ID, purpose, disp); err != nil {
					op.e.debugFn("[sim] operator changeover release (%s) at node %d rejected: %v", purpose, node.ID, err)
					return
				}
				op.e.logFn("[sim] operator changeover release (%s) at node %s (order %d)", purpose, node.CoreNodeName, orderID)
				op.notePressed(orderID)
				return
			}
		}
	}
	if op.ops.PairRelease {
		op.releaseAsPair(orderID)
		return
	}
	// Two-robot swaps release through the per-node door (releaseAsPair), the
	// one an operator's RELEASE button uses; sequential and single-robot modes
	// stay per leg (ReleaseStagedOrders rejects them). A consume node's
	// disposition is declared on both paths (consumeDisposition); produce sends
	// a blank one here.
	disp := ReleaseDisposition{}
	if order, err := op.e.db.GetOrder(orderID); err == nil && order != nil && order.ProcessNodeID != nil {
		if _, _, claim, lerr := loadActiveNode(op.e.db, *order.ProcessNodeID); lerr == nil && claim != nil &&
			claim.SwapMode.IsTwoRobot() {
			op.releaseAsPair(orderID)
			return
		}
		offer, read := op.releaseOffer(*order.ProcessNodeID, strconv.FormatInt(orderID, 10))
		if !read {
			op.e.debugFn("[sim] operator leaves order %d staged: its release's offer is unread", orderID)
			return
		}
		if d, ok := op.consumeDisposition(*order.ProcessNodeID, offer); ok {
			disp = d
		}
	}
	// Tolerated failure (order already advanced/cancelled): log at debug.
	if err := op.e.ReleaseOrderWithLineside(orderID, disp); err != nil {
		op.e.debugFn("[sim] operator auto-release order %d rejected: %v", orderID, err)
		return
	}
	op.e.logFn("[sim] operator auto-release order %d (swap-ready)", orderID)
	op.notePressed(orderID)
}

// pressedWait is the station wait a leg's RELEASE went out for, and whether
// the operator has said it will not press there again.
type pressedWait struct {
	wait int
	told bool
}

// pressedAtThisWait reports whether, with release_once, the operator pressed
// RELEASE for this leg at the station wait it stands at, and logs that once. A
// leg with no numbered wait (an older Core's) is never held back.
func (op *simOperator) pressedAtThisWait(o *storeorders.Order) bool {
	if !op.ops.ReleaseOnce || o.StationWait == nil {
		return false
	}
	op.mu.Lock()
	p, ok := op.pressed[o.ID]
	held := ok && p.wait == *o.StationWait
	tell := held && !p.told
	if tell {
		p.told = true
		op.pressed[o.ID] = p
	}
	op.mu.Unlock()
	if tell {
		op.e.logFn("[sim] operator does not press order %d again at station wait %d (release_once)", o.ID, *o.StationWait)
	}
	return held
}

// notePressed records, with release_once, the station wait of each leg a
// press just released: every leg at the order's node that reads released from
// its wait (a pair's press covers both), or the order alone with no node.
func (op *simOperator) notePressed(orderID int64) {
	if !op.ops.ReleaseOnce {
		return
	}
	o, err := op.e.db.GetOrder(orderID)
	if err != nil || o == nil {
		op.e.debugFn("[sim] operator: order %d unread after its press (release_once): %v", orderID, err)
		return
	}
	legs := []storeorders.Order{*o}
	if o.ProcessNodeID != nil {
		if legs, err = op.e.db.ListActiveOrdersByProcessNode(*o.ProcessNodeID); err != nil {
			op.e.debugFn("[sim] operator: node %d's legs unread after its press (release_once): %v", *o.ProcessNodeID, err)
			return
		}
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.pressed == nil {
		op.pressed = map[int64]pressedWait{}
	}
	for _, l := range legs {
		if l.StationWait == nil || !release.ReleasedFromWait(l.Status, l.StationWait, l.ReleaseIntent) {
			continue
		}
		if p, ok := op.pressed[l.ID]; !ok || p.wait != *l.StationWait {
			op.pressed[l.ID] = pressedWait{wait: *l.StationWait}
		}
	}
}

// consumeDisposition returns the disposition a person would declare for the
// carrier leaving a consume node on a release offering offer (the station's,
// service.ReleaseOffers), and whether the node is one. Every release path
// asks it: Core settles a count only at release, and a blank disposition
// leaves the carrier labelled. A release taking no count gets none.
// Scar: edge-engine-sim-consume-disposition-unshared
//
//	tracked <= 0  -> RELEASE UNDERPACK. The carrier is empty; the tracked count
//	                 disagreeing (negative, from an over-count) is exactly what
//	                 this disposition is for — same wire shape as release-empty,
//	                 and the tag carries the "physical inventory was less than
//	                 tracked" signal so Core records released_underpack.
//	0 < tracked <= the pull (LinesidePullPercent of the pack, rounded up)
//	              -> CAPTURE LINESIDE. The operator pulls the last parts into the
//	                 lineside bucket and releases the bin empty; the weld runs on
//	                 the bucket through the exchange (SimMachineReady). Only
//	                 where the offer has PULL PARTS (a changeover's has none:
//	                 release gate G9), else it takes the next arm.
//	tracked >  the pull -> SEND PARTIAL BACK. Stock is left; the bin returns to the pool
//	                 with its count and manifest intact, which is what makes it
//	                 re-sourceable oldest-first.
//
// Produce is not handled here: the per-leg path's produce branch skips the
// manifest sync, and sequential produce nodes stay per leg.
func (op *simOperator) consumeDisposition(nodeID int64, offer release.Offer) (ReleaseDisposition, bool) {
	node, _, claim, err := loadActiveNode(op.e.db, nodeID)
	if err != nil || claim == nil || claim.Role != protocol.ClaimRoleConsume {
		return ReleaseDisposition{}, false
	}
	if !offer.TakesCount() {
		return ReleaseDisposition{CalledBy: "sim-operator"}, true
	}
	disp := ReleaseDisposition{CalledBy: "sim-operator", Mode: DispositionSendPartialBack}
	// AN ORACLE READ: the parts a person counts in the bin in front of them,
	// the simulated floor's count (Core's own bin read, sim_core_oracle.go);
	// the bins table carries no count.
	bins, ferr := readSimFloorBins(op.e.cfg.SimCoreAPI, []string{node.CoreNodeName})
	b := bins[node.CoreNodeName]
	switch {
	case ferr == nil && b.Occupied && b.UOPRemaining <= 0:
		disp.Mode = DispositionReleaseUnderpack
	case ferr == nil && b.Occupied && b.PayloadCode != "" && offer.Pull &&
		b.UOPRemaining <= op.linesidePullAt(b.PayloadCode, claim.UOPCapacity):
		// The floor's pull: the last few parts go into the lineside bucket and
		// the bin is released empty, so the weld runs on the bucket through the
		// exchange. The capture door is the HMI's: the pile gains the remainder
		// and the bin's capture_reduction takes it to 0.
		disp.Mode = DispositionCaptureLineside
		disp.LinesideCapture = map[string]int{b.PayloadCode: b.UOPRemaining}
	case ferr != nil:
		// A sim-harness hazard, not a production one: the default,
		// SendPartialBack, returns the carrier labelled, so a telemetry
		// blip shrinks the empty pool by one for good and reads like a
		// carrier famine.
		op.e.debugFn("sim-operator: node %s — the floor's count unread (%v), defaulting to send-partial-back; "+
			"the carrier returns labelled and leaves the empty pool",
			node.CoreNodeName, ferr)
	}
	return disp, true
}

// linesidePullAt is the count at or under which the consume operator pulls the
// rest of a bin lineside: LinesidePullPercent of the pack, rounded up. The pack
// is the payload catalog's (where a part's standard pack lives), the claim's
// capacity when the catalog has none. 0 when the knob is off or no pack is
// known, so no positive count is ever pulled.
func (op *simOperator) linesidePullAt(payload string, claimCap int) int {
	pct := op.ops.LinesidePullPercent
	if pct <= 0 {
		return 0
	}
	pack := claimCap
	if entry, err := op.e.db.GetPayloadCatalogByCode(payload); err == nil && entry != nil && entry.UOPCapacity > 0 {
		pack = entry.UOPCapacity
	}
	if pack <= 0 {
		return 0
	}
	return (pack*pct + 99) / 100
}

// releaseAsPair presses the operator's RELEASE button for the node this order
// belongs to (ReleaseStagedOrders, the per-node door) rather than releasing one
// leg, so the sim covers what only the pair path owns: the lift hold on a
// placing leg while its sibling is still coming, the press paperwork, the
// intent a held leg carries, and the disposition split (the evac leg gets the
// operator's choice, the supply leg a bare one), as the pair's offer allows
// it. A produce node declares capture_lineside, so the U1 side-cycle trigger
// can fire; a station's produce RELEASE is a bare body (releaseBody in
// operator-release.js), so a sim run sees full-ins at the unloaders that a
// plant's releases do not order.
func (op *simOperator) releaseAsPair(orderID int64) {
	order, err := op.e.db.GetOrder(orderID)
	if err != nil || order == nil || order.ProcessNodeID == nil {
		op.e.debugFn("[sim] operator pair-release: order %d has no process node: %v", orderID, err)
		return
	}
	nodeID := *order.ProcessNodeID
	// WHAT THE SCREEN OFFERS, for the pair: its one RELEASE shows on the tile's
	// swap_ready (operator-modal.js), not on any staged leg. A two_robot pair's
	// supply parked first waits for the evac; that leg's staging asks again.
	// PIN: TestSimOperator_PressesAPairOnlyOnSwapReady
	ready, err := op.e.stationService.NodeSwapReady(nodeID)
	if err != nil || !ready {
		op.e.debugFn("[sim] operator leaves node %d's pair: the screen offers no pair RELEASE (order %d; swap_ready %v, %v)",
			nodeID, orderID, ready, err)
		return
	}
	offer, read := op.releaseOffer(nodeID, "pair")
	if !read {
		op.e.debugFn("[sim] operator pair-release: node %d's pair offer is unread; the sweep looks again", nodeID)
		return
	}
	disp, isConsume := op.consumeDisposition(nodeID, offer)
	if !isConsume {
		disp = ReleaseDisposition{CalledBy: "sim-operator"}
		if _, _, claim, lerr := loadActiveNode(op.e.db, nodeID); lerr == nil && claim != nil &&
			claim.Role == protocol.ClaimRoleProduce {
			disp.Mode = DispositionCaptureLineside
		}
	}
	if err := op.e.ReleaseStagedOrders(nodeID, disp); err != nil {
		// A HELD release is the gate working, not a failure, and it must read
		// that way in the log — a sim run that reports every hold as a rejection
		// is a run nobody can tell a wedge from.
		if _, ok := errors.AsType[*release.HeldError](err); ok {
			op.e.logFn("[sim] operator pair-release node %d HELD: %v — it goes by itself", nodeID, err)
			return
		}
		op.e.debugFn("[sim] operator pair-release node %d rejected: %v", nodeID, err)
		return
	}
	op.e.logFn("[sim] operator pair-release node %d (order %d was swap-ready)", nodeID, orderID)
	op.notePressed(orderID)
}

// classifyFromClaim inspects the node's active claim and returns the
// loader/unloader action + delay, or ok=false when the node isn't an
// active-pull manual_swap loader/unloader the sim operator should drive.
func (op *simOperator) classifyFromClaim(nodeID int64) (time.Duration, string, func() error, bool) {
	// The Engine method, not the package function: it synthesizes a
	// manual_swap claim for a Core-owned loader window (synthLoaderClaim),
	// which has no per-style claim, so the sim LOADs those windows as the HMI
	// does.
	// Scar: edge-engine-sim-core-owned-loader-invisible
	node, runtime, claim, err := op.e.loadActiveNode(nodeID)
	if err != nil || node == nil || claim == nil {
		return 0, "", nil, false
	}
	if !claim.IsLoaderNode() {
		return 0, "", nil, false // only operator-driven manual_swap nodes
	}
	// A/B pair: only the active-pull side is the live window — a bin parked at
	// the inactive side is not the operator's to act on (review I4).
	if claim.PairedCoreNode != "" && runtime != nil && !runtime.ActivePull {
		op.e.debugFn("[sim] operator: skip inactive A/B side %s", node.CoreNodeName)
		return 0, "", nil, false
	}
	switch {
	case claim.TakesBare && op.fullOnPart(node.CoreNodeName) != "": // a consume side's stage 2: a bare cart → FULL ON
		c := *claim
		c.PayloadCode = op.fullOnPart(node.CoreNodeName)
		return op.unloaderDelay(), "full on", func() error { return op.loadBin(nodeID, node.CoreNodeName, &c) }, true
	case claim.ActsAsUnloader(): // unloader: full bin arrived → CLEAR it; at a stage 2 a bare cart → Send on
		if mode := op.unloaderTapAt(node); mode != "" { // the panel's lit choice (sim_operator_tap.go)
			name := node.CoreNodeName
			return op.unloaderDelay(), "tap", func() error { return op.tapUnloader(nodeID, name, mode) }, true
		}
		return op.unloaderDelay(), "clear", func() error { return op.e.ClearBin(nodeID, op.sees(node.CoreNodeName), "", false, nil) }, true
	case claim.Role == protocol.ClaimRoleProduce: // loader: empty bin arrived → LOAD it
		c := claim
		return op.loaderDelay(), "load", func() error { return op.loadBin(nodeID, node.CoreNodeName, c) }, true
	}
	return 0, "", nil, false
}

// fullOnPart is the part a consume side's stage 2 puts on a bare cart (FULL
// ON): the first consume part of the lines that source from it
// (Loader.StageTwoParts). "" at any other window, and at a stage 2 serving a
// produce line or both, where a bare cart gets the empty (Send on).
func (op *simOperator) fullOnPart(coreNode string) string {
	l, err := op.e.loaders().LoaderForNode(domain.NodeID(coreNode))
	if err != nil || l == nil || !l.TakesBare() {
		return ""
	}
	parts := op.e.stageTwoParts(l)
	if domain.StageTwoSide(parts) != domain.StageTwoSideConsume {
		return ""
	}
	return domain.StageTwoPartCodes(parts, protocol.ClaimRoleConsume)[0]
}

// sees is the bin at coreNode as a page's tile draws it, off the bins copy: a
// page sends it with a press, and this operator, which has no page, looks as it
// taps.
func (op *simOperator) sees(coreNode string) ordermgr.SeenBin {
	row, ok := op.e.copies.BinsRow(coreNode)
	if !ok || !row.Occupied {
		return ordermgr.SeenBin{}
	}
	return ordermgr.SeenBin{ID: row.BinID, Epoch: row.Epoch}
}

// loadBin loads the claim's payload at its capacity, with a one-item manifest
// (a person scans a card; the sim fills the configured payload). A Core-owned
// loader's synthesized claim carries neither, so each falls back: the payload
// to the first of the claim's allowed set (SynthClaim scopes it to this node,
// the list the load gate accepts), the capacity to payload_catalog's standard
// pack, else 1. A stored claim's own values win.
func (op *simOperator) loadBin(nodeID int64, coreNode string, claim *processes.NodeClaim) error {
	payload := claim.PayloadCode
	if payload == "" {
		if codes := claim.AllowedPayloads(); len(codes) > 0 {
			payload = codes[0]
		}
	}
	capacity := int64(claim.UOPCapacity)
	if capacity <= 0 && payload != "" {
		if entry, err := op.e.db.GetPayloadCatalogByCode(payload); err == nil && entry != nil && entry.UOPCapacity > 0 {
			capacity = int64(entry.UOPCapacity)
		}
	}
	if capacity <= 0 {
		capacity = 1
	}
	manifest := []protocol.IngestManifestItem{{PartNumber: payload, Quantity: capacity}}
	// The sim declares a count, so it travels as a value rather than as the
	// absence that asks Core for the standard pack.
	err := op.e.LoadBin(nodeID, op.sees(coreNode), payload, &capacity, manifest)
	if err == nil || !op.clearedLabelledAtZero(nodeID) {
		return err
	}
	return op.e.LoadBin(nodeID, op.sees(coreNode), payload, &capacity, manifest)
}

// clearedLabelledAtZero is what a trained person at the loader does with a
// carrier that came back labelled but reading 0: confirm it is empty, CLEAR it,
// then load (LOAD refuses such a carrier: no outbound move is coming). A
// labelled carrier with units is stock and is not cleared. The read, the
// board's row as a person reads it, happens only after a refused load.
// PIN: TestSimOperator_ClearsAndLoadsALabelledCarrierAtZero, TestSimOperator_NeverClearsALabelledCarrierWithUnits
func (op *simOperator) clearedLabelledAtZero(nodeID int64) bool {
	node, err := op.e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return false
	}
	b, ok := op.e.LocalNodeBins().Rows[node.CoreNodeName]
	if !ok || !b.Occupied || b.PayloadCode == "" || b.Stocked {
		return false
	}
	if cerr := op.e.ClearBin(nodeID, ordermgr.SeenBin{ID: b.BinID, Epoch: b.Epoch}, "", false, nil); cerr != nil {
		op.e.debugFn("[sim] operator: clear labelled carrier at 0 on %s: %v", node.CoreNodeName, cerr)
		return false
	}
	op.e.logFn("[sim] operator cleared %s's labelled carrier at 0 (%s) before loading", node.CoreNodeName, b.PayloadCode)
	return true
}
