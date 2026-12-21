// wiring_completion.go: the order-completion chain and node-failure handling.
// Subscribed via wireEventHandlers (wiring.go) on EventOrderCompleted and
// EventOrderFailed. handleNodeOrderCompleted walks completionChain
// (completion_table.go) and runs the first matching row's Apply, with
// loadOrderCompletionCtx's shared lookup and orderCompletionCtx's cached
// Claim and ToClaim; handleNormalReplenishment is the terminal row,
// handleOrphanedTaskOrderCompleted the non-success path, and
// handleNodeOrderFailed the EventOrderFailed counterpart, here because it
// reads the same node-task context the completion rows do.

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// orderCompletionCtx holds shared lookups for order completion handling.
// Loaded once by loadOrderCompletionCtx and passed to each table row's
// Match and Apply. Cascade-scope cache for expensive lookups (claim,
// toClaim) so multiple Match predicates that need the same value don't
// each hit the DB.
type orderCompletionCtx struct {
	order     *storeorders.Order
	node      *processes.Node
	runtime   *processes.RuntimeState
	toStyleID int64
	nodeTask  *processes.NodeTask // nil when no active changeover
	// changeover is the process's open changeover, nil when none: the one
	// point decides it once the cascade has run (changeoverPointFor).
	changeover *processes.Changeover

	// e is the engine reference used by lazy field accessors below to
	// perform their DB lookups on first access.
	e *Engine

	// Lazy field — the active NodeClaim at ctx.node. Resolved by Claim().
	// claimResolved distinguishes "not fetched yet" from "fetched and nil";
	// both are valid states (nil = no active style or claim row missing).
	claim         *processes.NodeClaim
	claimResolved bool

	// Lazy field — the to-style NodeClaim at ctx.node during a changeover.
	// Resolved by ToClaim(). toClaim==nil with toClaimResolved==true means
	// no active changeover (toStyleID==0) or the lookup failed.
	//
	// toClaimErr keeps the two apart. A nil claim because the to-style does
	// not claim this node is an ANSWER — the incoming style simply does not
	// feed here — and applyChangeoverRelease acts on it. A nil claim because
	// the read failed is not an answer, and acting on it would clear a
	// node's claim pointer on a transient database error. sql.ErrNoRows is
	// the first; anything else is the second; nil is "claim found".
	toClaim         *processes.NodeClaim
	toClaimErr      error
	toClaimResolved bool
}

// Claim returns the claim governing ctx.node, caching the lookup so repeated
// calls within one cascade don't re-query. Resolved by claimAtNode — the stored
// claim, else the claim synthesized from the node's Core loader — the same
// resolver the operator doors use. nil when neither exists.
func (c *orderCompletionCtx) Claim() *processes.NodeClaim {
	if !c.claimResolved {
		c.claim = c.e.claimAtNode(c.node)
		c.claimResolved = true
	}
	return c.claim
}

// ToClaim returns the to-style NodeClaim at ctx.node, looked up by
// (toStyleID, CoreNodeName). Caches the lookup. Returns nil if there's
// no active changeover or the lookup failed.
func (c *orderCompletionCtx) ToClaim() *processes.NodeClaim {
	if !c.toClaimResolved {
		if c.toStyleID != 0 {
			tc, err := c.e.db.GetStyleNodeClaimByNode(c.toStyleID, c.node.CoreNodeName)
			if err == nil {
				c.toClaim = tc
			}
			c.toClaimErr = err
		} else {
			c.toClaimErr = errNoActiveChangeover
		}
		c.toClaimResolved = true
	}
	return c.toClaim
}

// errNoActiveChangeover marks ToClaim()'s "there is no changeover to have a
// to-style" case, so toClaimErr is never nil alongside a nil claim.
var errNoActiveChangeover = errors.New("no active changeover on this process")

// ToStyleClaimsNothingHere reports that the incoming style genuinely has no
// claim at this node — the lookup ran and found none, as opposed to failing.
// Callers that would otherwise write a claim pointer use it to tell an answer
// from an absence of one.
func (c *orderCompletionCtx) ToStyleClaimsNothingHere() bool {
	c.ToClaim()
	return errors.Is(c.toClaimErr, sql.ErrNoRows)
}

// loadOrderCompletionCtx fetches the order, node, runtime, and changeover context.
// Returns nil if any required lookup fails (order, node, runtime).
// nodeTask may be nil when no active changeover exists — callers must check.
func (e *Engine) loadOrderCompletionCtx(completed OrderCompletedEvent) *orderCompletionCtx {
	if completed.ProcessNodeID == nil {
		return nil
	}
	order, err := e.db.GetOrder(completed.OrderID)
	if err != nil {
		return nil
	}
	node, err := e.db.GetProcessNode(*completed.ProcessNodeID)
	if err != nil {
		return nil
	}
	runtime, err := e.db.EnsureProcessNodeRuntime(node.ID)
	if err != nil {
		return nil
	}

	ctx := &orderCompletionCtx{order: order, node: node, runtime: runtime, e: e}

	if changeover, err := e.db.GetActiveProcessChangeover(node.ProcessID); err == nil {
		ctx.changeover = changeover
		ctx.toStyleID = changeover.ToStyleID
		if t, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, node.ID); err == nil &&
			!e.redirectedOffItsTask(order.ID, t, node) {
			ctx.nodeTask = t
		}
	}
	return ctx
}

// redirectedOffItsTask reports whether orderID, task's next-material order,
// no longer brings node its new carrier: its stored steps, Core's plan since it
// sent the leg home (planRowOf applies it), are not arriving at any position
// of the node's claim (protocol.Arriving). It is then no longer the task's
// order: its delivery at home advances no task and makes no held leg. A leg
// with no stored steps (a plain retrieve) keeps its task. One read of the
// steps, then the claim's.
// PIN: TestFollowOns_APartnerRedirectedHomeMakesNoHeldLeg
func (e *Engine) redirectedOffItsTask(orderID int64, task *processes.NodeTask, node *processes.Node) bool {
	if task.NextMaterialOrderID == nil || *task.NextMaterialOrderID != orderID {
		return false
	}
	steps, err := e.storedStepsOf(orderID)
	if err != nil || len(steps) == 0 {
		return false
	}
	positions := append([]string{node.CoreNodeName}, e.claimAtNode(node).Positions()...)
	if protocol.Arriving(steps, positions...) {
		return false
	}
	log.Printf("changeover: order %d no longer brings %s its carrier (Core sent it home): it is not task %d's order",
		orderID, node.CoreNodeName, task.ID)
	return true
}

// decideChangeoverAfter is the open changeover's one point after an order's
// end (changeoverPointFor). A cancelling changeover it may finish: the ctx then
// forgets it, and the claims it read, so the keeper's kick that runs after it
// keeps the spot for the style that stays. One read, only while cancelling.
// PIN: TestKeepStagedChangeover_CancelWaitsForItsReturnAlreadyFlying
func (e *Engine) decideChangeoverAfter(ctx *orderCompletionCtx) {
	e.changeoverPointFor(ctx.changeover)
	if ctx.changeover.State != domain.ChangeoverCancelling {
		return
	}
	if co, err := e.db.GetActiveProcessChangeover(ctx.node.ProcessID); err == nil && co.ID == ctx.changeover.ID {
		return
	}
	ctx.changeover, ctx.toStyleID, ctx.nodeTask = nil, 0, nil
	ctx.claim, ctx.claimResolved = nil, false
	ctx.toClaim, ctx.toClaimErr, ctx.toClaimResolved = nil, nil, false
}

func (e *Engine) handleNodeOrderCompleted(completed OrderCompletedEvent) {
	ctx := e.loadOrderCompletionCtx(completed)
	if ctx == nil {
		return
	}
	// Any order of a keep-staged line going terminal re-runs the spot's
	// keeper once the cascade has settled the line's slots (kickKeepSpot),
	// Core's act ending one included, except a cancel a deciding flow asked
	// (domain.CancelByDecided: START's SEND BACK, whose START decides the
	// spot itself and drops the pass as it lets go, letGoDecided).
	// PIN: TestCancelDoorPin_KeepStagedSpotAsksNoCancel
	if completed.CancelBy != domain.CancelByDecided {
		defer e.kickKeepSpot(ctx)
	}
	// Any end, any terminal status, can clear a changing position: the open
	// changeover's one point decides once the cascade has run, ahead of the
	// keeper. No changeover open: no statement (the ctx read it).
	// PIN: TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell
	if ctx.changeover != nil {
		defer e.decideChangeoverAfter(ctx)
	}

	// EmitOrderCompleted fires for any terminal status, and the success-path
	// handlers below assume a delivered bin, so a cancel or a fail skips them;
	// one linked to a changeover task takes its own path, which stamps the
	// task (EventOrderFailed does not fire for a cancel).
	// Scar: edge-engine-cancelled-l1-filed-its-l2
	if ctx.order.Status != orders.StatusConfirmed {
		if ctx.order.Status == orders.StatusCancelled || ctx.order.Status == orders.StatusFailed {
			e.handleOrphanedTaskOrderCompleted(ctx.order)
			// A plain abort leaves the active-bin pointer stale (the bin
			// may be there or gone), so reconcile it against Core's word,
			// as the changeover cancel does. Best-effort.
			if ctx.order.ProcessNodeID != nil {
				e.reconcileActiveBinAfterCancel(*ctx.order.ProcessNodeID)
			}
		}
		// Release the node's order slot for any non-success terminal status,
		// skipped included: the operator screen shows "Order in progress" off a
		// bare non-nil pointer (isReplenishing in operator-state.js). A skip
		// stays out of the bin reconcile above: no bin was committed.
		// Scar: edge-engine-dead-order-pointer-badge
		if err := e.db.ClearProcessNodeRuntimeOrderRefs(ctx.order.ID); err != nil {
			log.Printf("clear runtime order refs for order %d: %v", ctx.order.ID, err)
		}
		return
	}

	// Success-path straggler check: loadOrderCompletionCtx only attaches a
	// nodeTask from an ACTIVE changeover, so a confirmed order whose changeover
	// already finalized arrives here with nodeTask == nil. Clear its runtime
	// order refs (phantom-[REP] class) before the chain runs; additive — the
	// chain still does whatever it can for the node.
	if ctx.nodeTask == nil {
		e.clearStragglerSuccess(ctx.order.ID)
	}

	for _, c := range completionChain {
		if !c.Match(ctx) {
			continue
		}
		if c.Apply(e, ctx) {
			return
		}
	}
}

// matchOrderBComplex matches the completion of Order B for the complex-
// evacuate path: linked OldMaterialReleaseOrderID + complex order type +
// swap-or-evacuate situation. Apply transitions the task to "released".
func matchOrderBComplex(ctx *orderCompletionCtx) bool {
	if ctx.nodeTask == nil || ctx.nodeTask.OldMaterialReleaseOrderID == nil || *ctx.nodeTask.OldMaterialReleaseOrderID != ctx.order.ID {
		return false
	}
	return ctx.order.OrderType == orders.TypeComplex &&
		(ctx.nodeTask.Situation == "swap" || ctx.nodeTask.Situation == "evacuate")
}

// applyOrderBComplex executes the complex Order B side effects:
// state transition to "released" and a try-complete on the parent
// changeover. UOP reset binds at delivery via handleNodeOrderDelivered,
// not here — release-click writes the incoming supply bin's UOP, the
// delivery handler re-affirms with the actually-arrived bin.
//
// For sequential EVAC, OrderB delivers to PairedCoreNode (not
// ctx.node.CoreNodeName which is the primary). Per-slot resets fire
// from handleNodeOrderDelivered for each leg of a sequential SWAP
// terminal step; applyOrderBComplex only advances the state machine.
func applyOrderBComplex(e *Engine, ctx *orderCompletionCtx) bool {
	// A TASK WITH NO NEXT-MATERIAL ORDER GETS ITS CARRIER FROM THIS ONE. The
	// single-robot changeover is one order that fetches the incoming carrier
	// (or takes a keep-staged right spare) and sets it down on the line, so no
	// other completion advances the claim (applyChangeoverRelease). Left alone, the node stayed on the outgoing claim after the
	// swap: the ALN_007 stale pointer. PIN: TestChangeover_Phase3SwapLifecycle.
	if ctx.nodeTask.NextMaterialOrderID == nil {
		if steps, err := e.storedStepsOf(ctx.order.ID); err == nil && protocol.PlacesBinAt(steps, ctx.node.CoreNodeName) {
			advanceClaimOnRelease(e, ctx)
		}
	}
	if err := e.db.UpdateChangeoverNodeTaskState(ctx.nodeTask.ID, domain.NodeTaskReleased); err != nil {
		log.Printf("update node task %d to released: %v", ctx.nodeTask.ID, err)
	}
	e.pokeCutover(ctx.node.ProcessID)
	return true
}

// matchOrderBSimple matches the completion of Order B for the simple-move
// path: manual path or drop task. Order type Move (any situation), or
// Complex order type that ISN'T in the swap/evacuate situation handled
// by matchOrderBComplex. The non-complex-evac discrimination is encoded
// explicitly rather than left to cascade ordering, mirroring the
// matchChangeoverRelease pattern.
func matchOrderBSimple(ctx *orderCompletionCtx) bool {
	if ctx.nodeTask == nil || ctx.nodeTask.OldMaterialReleaseOrderID == nil || *ctx.nodeTask.OldMaterialReleaseOrderID != ctx.order.ID {
		return false
	}
	if ctx.order.OrderType == orders.TypeMove {
		return true
	}
	if ctx.order.OrderType == orders.TypeComplex {
		// Complex in a non-swap/evacuate situation — order_b_complex won't
		// match; this row picks it up.
		return ctx.nodeTask.Situation != "swap" && ctx.nodeTask.Situation != "evacuate"
	}
	return false
}

// applyOrderBSimple runs the simple-move Order B's side effects: the seat
// clears (the bin left) and the task is stamped line_cleared unless it is
// already terminal at plan time. Only the carrier Order B took leaves: the
// next carrier may have landed by the time its completion arrives, so the
// seat clears only when the bound carrier is the order's bin (both in hand
// from loadOrderCompletionCtx, no statement). Otherwise the skip is logged,
// and the pickup (HandleBinPickedUp) is the departure's other door.
// PIN: TestPinH_OrderBSimpleCompletionLeavesADifferentCarrier
func applyOrderBSimple(e *Engine, ctx *orderCompletionCtx) bool {
	rt, ob := ctx.runtime.ActiveBinID, ctx.order.BinID
	if rt != nil && ob != nil && *rt == *ob {
		// A cart bound since the read keeps its seat; leaveSeat logs the refusal.
		if _, err := e.carrierLeftIfBound(ctx.node.ID, ctx.node.CoreNodeName, *ob, 0); err != nil {
			log.Printf("set runtime for node %d: %v", ctx.node.ID, err)
		}
	} else {
		log.Printf("order B %d completed at node %s: bound carrier %s is not the order's bin %s -- "+
			"leaving the seat as it stands", ctx.order.ID, ctx.node.CoreNodeName, binIDText(rt), binIDText(ob))
	}
	if domain.IsNodeTaskStateTerminal(ctx.nodeTask.State, ctx.nodeTask.Situation) {
		return true
	}
	if err := e.db.UpdateChangeoverNodeTaskState(ctx.nodeTask.ID, domain.NodeTaskLineCleared); err != nil {
		log.Printf("update node task %d to line_cleared: %v", ctx.nodeTask.ID, err)
	}
	e.pokeCutover(ctx.node.ProcessID)
	return true
}

// binIDText renders a bin pointer for a log line: the id, or "none".
func binIDText(id *int64) string {
	if id == nil {
		return "none"
	}
	return fmt.Sprintf("%d", *id)
}

// matchChangeoverRelease matches Order A, the node task's linked next-material
// order, completing: the changeover's new cart is on the line. The UOP turnover
// runs on this arrival, not at the release, so a fault between the two does
// not show capacity for a bin that has not landed. It also advances the claim
// pointer (applyChangeoverRelease). No START leg delivers to the to-claim's
// inbound staging (TestNoChangeoverLegBringsItsCartToInboundStaging).
func matchChangeoverRelease(ctx *orderCompletionCtx) bool {
	if ctx.nodeTask == nil ||
		ctx.nodeTask.NextMaterialOrderID == nil ||
		*ctx.nodeTask.NextMaterialOrderID != ctx.order.ID {
		return false
	}
	return true
}

// applyChangeoverRelease advances the node task to released and points the
// node's claim at the entering style's claim. The delivery that landed the
// entering material bound active_claim_id through requestedClaimAtNode, which
// resolves from the process's active style, still the leaving one mid-change,
// and a consume node commonly takes its material before the changeover
// completes. The row fires only for the changeover's own planned material, so
// it is intent catching up with its delivery. When the entering style claims
// nothing here the pointer is cleared; a failed lookup changes nothing
// (ToStyleClaimsNothingHere). The count is written back unchanged.
// PIN: TestApplyChangeoverRelease_AdvancesTheClaimToTheIncomingStyle, TestApplyChangeoverRelease_ClearsWhenTheIncomingStyleClaimsNothingHere, TestApplyChangeoverRelease_LeavesThePointerAloneWhenTheLookupFails
func applyChangeoverRelease(e *Engine, ctx *orderCompletionCtx) bool {
	advanceClaimOnRelease(e, ctx)
	if err := e.db.UpdateChangeoverNodeTaskState(ctx.nodeTask.ID, domain.NodeTaskReleased); err != nil {
		log.Printf("update node task %d to released: %v", ctx.nodeTask.ID, err)
	}
	e.pokeCutover(ctx.node.ProcessID)
	return true
}

// advanceClaimOnRelease points ctx.node's claim at the incoming style's claim,
// or clears it when the incoming style claims this node not at all. A lookup
// that FAILED leaves the pointer alone: clearing on a database error would take
// a node off its claim for a reason that has nothing to do with the node.
func advanceClaimOnRelease(e *Engine, ctx *orderCompletionCtx) {
	sink := e.deltaSink()
	if sink == nil {
		return
	}
	var claimID *int64
	switch {
	case ctx.ToClaim() != nil:
		id := ctx.ToClaim().ID
		claimID = &id
	case ctx.ToStyleClaimsNothingHere():
		log.Printf("changeover release: node %s -- the incoming style claims this node not at all; "+
			"clearing the claim pointer rather than leaving it on the outgoing style",
			ctx.node.CoreNodeName)
	default:
		log.Printf("changeover release: node %s -- could not read the incoming style's claim; "+
			"leaving the claim pointer as it stands", ctx.node.CoreNodeName)
		return
	}
	// The claim only, never the count read with ctx.
	if err := sink.SetClaim(ctx.node.ID, claimID); err != nil {
		log.Printf("changeover release: advance claim for node %d: %v", ctx.node.ID, err)
	}
}

// matchLoaderEmptyIn matches an L1 retrieve_empty order completing at a
// manual_swap producer (loader) node: the empty that brought a carrier to the
// window has been confirmed — by the operator's LOAD, the window's CONFIRM, or
// Core's auto-confirm sweep for a Core-born empty.
func matchLoaderEmptyIn(ctx *orderCompletionCtx) bool {
	if !ctx.order.RetrieveEmpty {
		return false
	}
	claim := ctx.Claim()
	return claim.IsLoaderNode() &&
		claim.Role == protocol.ClaimRoleProduce
}

// applyLoaderEmptyIn is the L1's bookkeeping: no runtime pointer keeps naming
// a confirmed order, and no outbound move is filed. The L2 is the operator's
// LOAD's (fileLoadedOutbound), which knows what the carrier holds; Core
// confirms a Core-born empty minutes after it lands, filled or not. When LOAD
// is the confirmer it moves the pointer itself, so a known part on the row
// (LOAD's hand) writes nothing here; any other confirmer clears the pointer
// when it names the L1. It is its own row because normal_replenishment reads
// the Edge's spelling of the type only, and an echoed L1 is retrieve_empty.
// PIN: TestPinEcho_SharedWindowL1ToASiblingWindow, TestHandleLoaderEmptyInCompletion_FilesNoL2
func applyLoaderEmptyIn(e *Engine, ctx *orderCompletionCtx) bool {
	rt := ctx.runtime
	if rt == nil || (rt.LinesidePayloadKnown && rt.LinesidePayloadCode != "") {
		return true
	}
	id := ctx.order.ID
	if (rt.ActiveOrderID == nil || *rt.ActiveOrderID != id) && (rt.StagedOrderID == nil || *rt.StagedOrderID != id) {
		return true
	}
	if err := e.db.ClearProcessNodeRuntimeOrderRefs(id); err != nil {
		log.Printf("side-cycle: clear runtime pointers to loader L1 %d: %v", id, err)
	}
	return true
}

// matchManualSwap matches a move order completion on a manual_swap node.
// The bin has been sent to destination, the node is vacant.
func matchManualSwap(ctx *orderCompletionCtx) bool {
	if ctx.order.OrderType != orders.TypeMove {
		return false
	}
	claim := ctx.Claim()
	return claim.IsLoaderNode()
}

func applyManualSwap(e *Engine, ctx *orderCompletionCtx) bool {
	// The L2 or U2 reached the supermarket; the bin left the window at its
	// pickup (HandleBinPickedUp nulled active_bin_id). Confirm clears only
	// the runtime order pointers, so CanAcceptOrders sees no stale id; the
	// next L1 or U1 delivery rebinds the cache.
	if err := e.db.ClearProcessNodeRuntimeOrders(ctx.node.ID); err != nil {
		log.Printf("update runtime orders for node %d: %v", ctx.node.ID, err)
	}
	// Push-driven unloader: the U2 just landed. The re-pull normally
	// happened at its pickup (rePullOnEmptyOutPickup); this is the fallback
	// for a pickup the Edge never heard of, or whose ask went unanswered,
	// behind rePushOwnUnloaderIfUncovered's local check.
	claim := ctx.Claim() // cached on first access in Match
	if claim.Role == protocol.ClaimRoleConsume && claim.AutoPush {
		e.rePushOwnUnloaderIfUncovered(ctx.node, "")
	}
	// Push-driven loader (operator-staged): the L2 landed, so the window is
	// free; stage the next empty at the loader this node belongs to only.
	// Threshold loaders are Core's to feed, and a stage 2 is skipped.
	// PIN: TestLanding_RePushesOnlyItsOwnLoader
	if claim.Role == protocol.ClaimRoleProduce {
		e.rePushOwnLoader(ctx.node)
	}
	return true
}

// rePushOwnLoader stages one empty at the operator-staged produce loader that
// owns node, through maybeStageLoaderEmpty: one loader retrieve ask, which Core
// counts and places. A node that belongs to no loader, to a threshold one, or to a
// stage 2 (TakesBare: stage 1 or Core's stage-2 pull brings its carts) stages
// nothing. It is the produce CLEAR's push and the L2-landed push; the startup
// sweep is SweepPushLoaders. PIN: TestProduceClear_RePushesOnlyItsOwnLoader,
// TestLanding_RePushesOnlyItsOwnLoader and the stage-2 pins
// (TestStageTwoPin_G2Prime_..., _G7_..., _G8_...).
func (e *Engine) rePushOwnLoader(node *processes.Node) {
	l, err := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName))
	if err != nil || l == nil {
		return
	}
	if l.Role() != domain.RoleProduce || !l.UsesOperatorStaging() || l.TakesBare() {
		return
	}
	e.maybeStageLoaderEmpty(l)
}

// rePushOwnUnloader offers the next full-in (U1) at the consume loader that
// owns node, and only that one: one loader retrieve ask naming the parts it
// serves, not waited for (offerUnloaderFulls; none when the unloader has no
// inbound source or no payloads). The re-pull gates call it (CLEAR, PUSH
// EMPTY, the U2's pickup and, behind a local check, the U2's landing), each
// behind its own AutoPush condition; each unloader's own taps, the
// lineside-release event and the startup SweepPushUnloaders re-pull it.
// PIN: TestPinUnloaderGate_Clear, TestPinUnloaderGate_PushEmpty, TestPinUnloaderGate_U2Landed
func (e *Engine) rePushOwnUnloader(node *processes.Node) {
	l, err := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName))
	if err != nil || l == nil {
		return
	}
	if l.Role() != domain.RoleConsume {
		return
	}
	e.offerUnloaderFulls(l, l.PayloadSet())
}

// rePushOwnUnloaderIfUncovered is rePushOwnUnloader behind a local check: when
// the order table already shows Core would order nothing, it does not ask. held
// names a window that still holds its carrier although no order says so ("" for
// none). CLEAR and PUSH EMPTY pass the tapped window, whose carrier leaves at
// the U2's pickup, so a one-window unloader asks nothing at the tap and a
// two-window one with a free peer asks Core. The U2's landing passes "": the
// fallback for a pickup never reported. The pickup gate calls
// rePushOwnUnloader directly, since the window is free there.
// PIN: TestPinAutoPushGate_ClearIsTheOnlyTriggerWhileAPeerFullIsUnconfirmed, TestPinAutoPushGate_PushEmptyFillsASiblingNothingElseTriggered, TestAutoPushLanding_PullsWhenNoPickupWasReported
func (e *Engine) rePushOwnUnloaderIfUncovered(node *processes.Node, held string) {
	l, err := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName))
	if err != nil || l == nil {
		return
	}
	if l.Role() != domain.RoleConsume {
		return
	}
	payloads := l.PayloadSet()
	if e.unloaderPullsCovered(l, payloads, held) {
		e.debugFn("side-cycle: unloader %s — every pull Core could make is already in flight or held; no re-pull asked", l.ID())
		return
	}
	e.offerUnloaderFulls(l, payloads)
}

// unloaderPullsCovered reports, from the order table alone (one SQLite read, no
// ask), whether Core would order nothing for these payloads: every payload has
// a non-terminal full-in in the unloader's delivery set, or those full-ins,
// plus the held window if none delivers to it, number the windows. Covered is
// exact (the rows are a subset of Core's, and dispatch.ReplenishLoader
// subtracts the part's live fulls across the unloader's windows); uncovered is
// only a read (a carrier set down by hand is invisible here), and Core then
// decides. An unreadable order list is uncovered.
func (e *Engine) unloaderPullsCovered(l *domain.Loader, payloads []domain.PayloadCode, held string) bool {
	windows := l.DeliveryNodes()
	active, err := e.db.ListActiveOrdersByDeliveryNodeSet(nodeIDStrings(windows))
	if err != nil {
		return false // cannot tell — let Core decide
	}
	perPayload := map[string]int{}
	perNode := map[string]bool{}
	fulls := 0
	for _, o := range active {
		if o.OrderType != orders.TypeRetrieve || o.RetrieveEmpty {
			continue
		}
		fulls++
		perPayload[o.PayloadCode]++
		perNode[o.DeliveryNode] = true
	}
	occupied := fulls
	if held != "" && !perNode[held] {
		for _, w := range windows {
			if string(w) == held {
				occupied++
				break
			}
		}
	}
	if len(windows) > 0 && occupied >= len(windows) {
		return true
	}
	if len(payloads) == 0 {
		return true // nothing to offer
	}
	for _, p := range payloads {
		if perPayload[string(p)] == 0 {
			return false
		}
	}
	return true
}

// handleNormalReplenishment handles standard retrieve/complex order completion.
// Cache binding is owned by the landing (HandleBinLanded) — the placed
// bin's authoritative UOP arrives on its landing and
// seeds active_bin_id + remaining_uop_cached. Confirm only does
// order-pointer bookkeeping for manual_swap nodes.
func (e *Engine) handleNormalReplenishment(ctx *orderCompletionCtx) {
	if ctx.order.OrderType != orders.TypeRetrieve && ctx.order.OrderType != orders.TypeComplex {
		return
	}
	claim := ctx.Claim()
	if claim == nil {
		return
	}

	// manual_swap nodes: clear order slots so CanAcceptOrders and the
	// multi-order queue don't see stale IDs. Standard consume/produce
	// nodes manage order slots via complex order progression.
	if claim.IsLoaderNode() {
		if err := e.db.ClearProcessNodeRuntimeOrders(ctx.node.ID); err != nil {
			log.Printf("update runtime orders for node %d: %v", ctx.node.ID, err)
		}
		// Pre-side-cycle, this called e.tryAutoRequest to re-evaluate
		// threshold demand and queue a new empty-in. Removed: the
		// side-cycle drives empty-in creation from line REQUESTs via
		// the loader replenishment path, not from completion-time sweeps.
	}
}

// handleOrphanedTaskOrderCompleted reconciles a changeover_node_task whose
// linked order reached cancelled or failed outside a changeover CANCEL (the
// per-order cancel, a Core-side cancel):
// the success path bails on a non-confirmed status, and EventOrderFailed fires
// only for a failure. It looks the task up by order id
// (FindChangeoverNodeTaskByOrderID), so a task whose changeover already
// finalized is still reconciled, and the finalized-changeover guard is here.
func (e *Engine) handleOrphanedTaskOrderCompleted(order *storeorders.Order) {
	task, changeoverState, err := e.db.FindChangeoverNodeTaskByOrderID(order.ID)
	if err != nil {
		return
	}
	if changeoverState.IsTerminal() {
		log.Printf("orphan: skip task %d stamp — changeover %d already %s", task.ID, task.ProcessChangeoverID, changeoverState)
		return
	}
	// A task whose changeover is cancelling is CANCEL's, read off the row
	// across a restart: Core's act ends its legs, then the cancel's writes
	// cancel the task (finishCancelIfClear); a cancelled task was CANCEL's.
	// Not an operator cancelling one order, and nothing for the completion.
	// PIN: TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
	if task.State == domain.NodeTaskCancelled || changeoverState == domain.ChangeoverCancelling {
		return
	}
	// An operator-cancelled order lands the task abandoned, not cancelled: the
	// changeover stays active and a cancelled task is not terminal, so cutover
	// would block with no way out. A failed order lands NodeTaskError (it waits
	// on a retry). The note is the order's own cancel reason from Core.
	// PIN: TestChangeover_OrphanCancelStampsTask
	newState := domain.NodeTaskAbandoned
	note := fmt.Sprintf("order %d cancelled", order.ID)
	if why := e.orderEndReason(order.ID, orders.StatusCancelled); why != "" {
		note += ": " + why
	}
	if order.Status == orders.StatusFailed {
		newState = domain.NodeTaskError
		note = ""
	}
	if err := e.db.UpdateChangeoverNodeTaskState(task.ID, newState); err != nil {
		log.Printf("orphan: update task %d to %s: %v", task.ID, newState, err)
		return
	}
	if note != "" {
		if err := e.db.SetChangeoverNodeTaskSkipNote(task.ID, note); err != nil {
			log.Printf("orphan: set skip note on task %d: %v", task.ID, err)
		}
	}
	log.Printf("orphan: task %d stamped %s for order %d (%s)", task.ID, newState, order.ID, order.Status)
	node, err := e.db.GetProcessNode(task.ProcessNodeID)
	if err != nil {
		return
	}
	e.pokeCutover(node.ProcessID)
}

// orderEndReasonMax bounds the reason a chip line carries.
const orderEndReasonMax = 140

// orderEndReason is the detail of the order's newest history row into status —
// for a cancel Core sent, Core's OrderCancelled.Reason as mirrored — or "" when
// none is recorded. Bounded, because it is rendered as one line.
func (e *Engine) orderEndReason(orderID int64, status protocol.Status) string {
	hist, err := e.db.ListOrderHistory(orderID)
	if err != nil {
		return ""
	}
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].NewStatus != status {
			continue
		}
		why := strings.TrimSpace(hist[i].Detail)
		if r := []rune(why); len(r) > orderEndReasonMax {
			why = string(r[:orderEndReasonMax]) + "…"
		}
		return why
	}
	return ""
}

// ── Order failure ───────────────────────────────────────────────────

// handleNodeOrderFailed marks a changeover node task as "error" when one
// of its tracked orders fails. Lives in this file because the failure
// branch reads the same active-changeover / node-task context as the
// completion handlers above; folding the two negative- and positive-path
// counterparts together keeps changeover orchestration in one place.
func (e *Engine) handleNodeOrderFailed(failed OrderFailedEvent) {
	order, err := e.db.GetOrder(failed.OrderID)
	if err != nil || order.ProcessNodeID == nil {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil {
		return
	}

	// The failed order stays in runtime tracking: it gates nothing
	// (CanAcceptOrders walks past a terminal order), the level sweep asks
	// only when no live order points at the node, and the operator clears
	// and retries from the material page.

	// If this order was part of a changeover, mark node task as failed (requires manual retry)
	changeover, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil {
		// No ACTIVE changeover — but the order may belong to a FINALIZED one
		// (a straggler: the leg died after cutover). Today's broad gate makes
		// this unreachable; the 2′-scoped gate is what makes it reachable, so
		// the disposition lands here rather than being discovered as a
		// stranded task in a post-mortem.
		e.stampStragglerFailure(failed.OrderID)
		return
	}
	nodeTask, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, node.ID)
	if err != nil {
		// An active changeover exists but not for this node — the order may
		// still be a PREVIOUS changeover's leg. Same straggler stamping.
		e.stampStragglerFailure(failed.OrderID)
		return
	}
	if (nodeTask.NextMaterialOrderID != nil && *nodeTask.NextMaterialOrderID == order.ID) ||
		(nodeTask.OldMaterialReleaseOrderID != nil && *nodeTask.OldMaterialReleaseOrderID == order.ID) {
		newState := domain.NodeTaskError
		// A drop whose removal Core failed for want of a bin is cleared:
		// its intent is a clear line. Core says so by its code
		// (failed.Code: TermNoBin, TermNoSourceBin), never by wording; no
		// code, or any other, is an error, and a swap's failed evac too.
		// Dropoff capacity (isCapacityBlocked, after the code) is amber.
		// PIN: TestScenario_ChangeoverDrop_CoresNoBinFailureClearsTheLine, TestHandleNodeOrderFailed_DropNoBinAutoClears
		if nodeTask.Situation == "drop" {
			switch code := protocol.TermCode(failed.Code); {
			case code == protocol.TermNoBin || code == protocol.TermNoSourceBin:
				newState = domain.NodeTaskLineCleared
			case isCapacityBlocked(failed.Reason):
				newState = domain.NodeTaskCapacityBlocked
			}
		}
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, newState); err != nil {
			log.Printf("update node task %d to %s: %v", nodeTask.ID, newState, err)
		}
		switch newState {
		case domain.NodeTaskLineCleared:
			note := "evac auto-cleared: no bin to remove at " + nodeTask.NodeName
			if err := e.db.SetChangeoverNodeTaskSkipNote(nodeTask.ID, note); err != nil {
				log.Printf("changeover: set skip_note on drop auto-clear for task %d: %v", nodeTask.ID, err)
			}
			log.Printf("changeover: drop auto-cleared for node %s — order %d failed %s: %q", node.Name, order.ID, failed.Code, failed.Reason)
		case domain.NodeTaskCapacityBlocked:
			note := "drop waiting for downstream capacity: " + failed.Reason
			if err := e.db.SetChangeoverNodeTaskSkipNote(nodeTask.ID, note); err != nil {
				log.Printf("changeover: set skip_note on capacity-blocked task %d: %v", nodeTask.ID, err)
			}
			// Distinct log tag — counts let us validate whether the
			// typed ReasonCode refactor (Item D) is needed in practice
			// (Dev A's note on the Item C plan). Grep "changeover:
			// drop capacity-blocked" in production logs to size the
			// occurrence rate.
			log.Printf("changeover: drop capacity-blocked for node %s — order %d queued with reason=%q", node.Name, order.ID, failed.Reason)
		default:
			log.Printf("changeover: order failed for node %s, marked as error — manual retry needed", node.Name)
		}
		e.pokeCutover(node.ProcessID)
	}
}

// isCapacityBlocked recognizes Core's dropoff-side capacity failures
// (destination occupied, NGRP saturated, no slot): retriable, so the HMI shows
// them amber (NodeTaskCapacityBlocked), apart from green and red (NodeTaskError).
// The substrings are the wordings of Core's dispatch errors:
//
//	"no available slot in node group %s"           binresolver.GroupResolver's store resolvers, the slot and lane choices
//	"no bin of requested payload in node group %s"  GroupResolver's classifyEmptyGroup
//	"no available bin at %s"                        a Core before v0.17.2
//
// The caller asks it after Core's code (TermNoBin, TermNoSourceBin clear first).
func isCapacityBlocked(reason string) bool {
	return strings.Contains(reason, "no available slot in node group") ||
		strings.Contains(reason, "no available bin at ") ||
		strings.Contains(reason, "no bin of requested payload in node group")
}

// stampStragglerFailure records the disposition of an order that reached a
// non-success terminal after its changeover finalized: looked up by order id
// (the active-changeover walk cannot see a completed changeover's task), one
// STRAGGLER log, the task stamped to error with a note, and no completion
// re-run, since the changeover row is closed. The stamp is the record of why
// the task ended; a finalized changeover's tasks gate nothing.
func (e *Engine) stampStragglerFailure(orderID int64) {
	task, coState, err := e.db.FindChangeoverNodeTaskByOrderID(orderID)
	if err != nil || task == nil {
		return // genuinely not a changeover order
	}
	if !coState.IsTerminal() {
		return // its changeover is live; the active-path branches own it
	}
	if domain.IsNodeTaskStateTerminal(task.State, task.Situation) {
		return // task already reached a final disposition — nothing to record
	}
	log.Printf("STRAGGLER: order %d reached non-success terminal AFTER changeover finalized — stamping task %d (node %s, was %s) to error; completion is NOT re-run",
		orderID, task.ID, task.NodeName, task.State)
	if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskError); err != nil {
		log.Printf("straggler: stamp task %d: %v", task.ID, err)
	}
	if err := e.db.SetChangeoverNodeTaskSkipNote(task.ID,
		"straggler: linked order failed/cancelled after cutover"); err != nil {
		log.Printf("straggler: note task %d: %v", task.ID, err)
	}
}

// clearStragglerSuccess is the success-path twin: an order that CONFIRMS after
// its changeover finalized. The task needs no stamp (the work physically
// happened), but the node's runtime order slots still point at the order —
// and the operator screen renders [REP] off a bare non-nil pointer, so a
// confirmed straggler leaves a phantom badge until the next Edge restart (the
// phantom-[REP] class). Clear the refs, say so once.
func (e *Engine) clearStragglerSuccess(orderID int64) {
	task, coState, err := e.db.FindChangeoverNodeTaskByOrderID(orderID)
	if err != nil || task == nil || !coState.IsTerminal() {
		return
	}
	log.Printf("STRAGGLER: order %d confirmed AFTER changeover finalized (task %d, node %s) — clearing runtime order refs",
		orderID, task.ID, task.NodeName)
	if err := e.db.ClearProcessNodeRuntimeOrderRefs(orderID); err != nil {
		log.Printf("straggler: clear runtime refs for order %d: %v", orderID, err)
	}
}
