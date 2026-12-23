package engine

// release_doors.go: every release door, as an adapter. A door builds its act
// (its origin, purpose and leg set) and runs it: the act's plan asks the loader
// for what it needs and decides every leg (release.PlanAct: scope, the trunk's
// gates, G1, G3, G6, G7), and the commit carries it out. No door here reads,
// writes or refuses anything itself, and the gate table's plans are called
// from this file alone (the census: releaseTrunkCallers, releasePlanCallers in
// release_census_test.go). A held leg waits on its intent, not a door: the
// intent worker re-plans it on each wake (wakeIntents) and on a floor while a
// machine-owned hold stands (intentFloor).
// PIN: TestReleaseDoorsDecideNothing, TestReleasePlanCallersAreCensused, TestReleaseTrunkCallersAreCensused
//
//	1  operator pair click          ReleaseStagedOrders
//	2  operator per-order click     ReleaseOrderWithLineside (also the sim's auto-operator)
//	3  Material page                ReleaseNodeWithRemainingUOP → releaseNodeWithClaim
//	4  (deleted)                    the changeover position evac: no door sent its fallback claim
//	5  changeover sweep / per node  ReleaseChangeoverWait / ReleaseChangeoverWaitForNode
//	6  a changeover node's station button: door 1 routes it to door 5
//	7  drop-situation evac          the trunk's drop arm
//	—  the intent worker            fireIntents

import (
	"errors"
	"fmt"

	"shingoedge/release"
	storeorders "shingoedge/store/orders"
)

// actLeg is one leg a door hands an act: the order, the disposition it
// carries, and its press (the legs one decision covers together).
type actLeg struct {
	orderID  int64
	label    string
	taskNode string
	press    string
	disp     ReleaseDisposition
	// pull is the parts the press books to the bench, for a leg the press
	// sends no disposition of its own (the pair's supply, the changeover act's
	// legs that carry no count): G9 asks it of every leg of the press
	// (release.Leg.Pulled). 0, and the leg's own disposition says.
	pull int
	// pressCount: the press stated a count, whichever leg it was handed to
	// (release.Leg.PressCount): one that no going leg takes is recorded.
	pressCount bool
	// order is the leg's row when the door has read it already (the intent
	// worker); nil, and the loader reads it.
	order *storeorders.Order
}

// runAct plans an act over its legs, loading what the plan asks for, and
// commits it. The plan is returned for the door's account. A leg whose row the
// door handed in has its order group taken from it (takeOrder), as the
// loader would have from its own read: the plan asks every leg's order group
// before any gate (release.PlanAct).
func (e *Engine) runAct(act *releaseAct, in []actLeg) (release.ActPlan, []*legLoad, error) {
	lls := make([]*legLoad, len(in))
	for i, l := range in {
		lls[i] = newLegLoad(l.orderID, l.label, l.taskNode, l.disp)
		lls[i].press = l.press
		if l.pull > 0 {
			lls[i].snap.Pulled = l.pull
		}
		lls[i].snap.PressCount = l.pressCount
		if l.order != nil {
			e.takeOrder(act, lls[i], l.order)
			lls[i].snap.Loaded |= release.NeedOrder
		}
	}
	p := release.PlanAct(act.Act, act.actFacts, actLegsOf(lls))
	for p.Need != 0 {
		if p.NeedLeg < 0 {
			e.loadAct(act, lls, p.Need)
		} else {
			e.loadLeg(act, lls[p.NeedLeg], p.Need)
		}
		p = release.PlanAct(act.Act, act.actFacts, actLegsOf(lls))
	}
	return p, lls, e.commitAct(act, p, lls)
}

func actLegsOf(lls []*legLoad) []release.ActLeg {
	out := make([]release.ActLeg, len(lls))
	for i, ll := range lls {
		out[i] = release.ActLeg{Leg: ll.snap, Point: ll.point, Press: ll.press}
	}
	return out
}

// refuseWhileCoreActs refuses a RELEASE tapped at a waiting position of an
// open changeover while a changeover act naming it is out (loadWaitsOnCore,
// release.WaitsOnCore): a tap that still arrives (a stale screen, a tap in
// flight) is refused before anything is written.
func (e *Engine) refuseWhileCoreActs(nodeID int64) error {
	if node := e.loadWaitsOnCore(nodeID); node != "" {
		return release.WaitsOnCore(node)
	}
	return nil
}

// ── Door 2 ────────────────────────────────────────────────────────────────

// ReleaseOrderWithLineside performs the operator's release click on one
// order, its purpose that of the wait the leg is at or heading to. The leg
// goes (the flip of a sequential line, the departing produce bin's finalize,
// the capture, the count, the task, the flush, the envelope with its echo) or
// holds with an intent (the curtain, a lift, Core unreachable), and an order
// Core will not release is refused with Core's own account of why.
func (e *Engine) ReleaseOrderWithLineside(orderID int64, disp ReleaseDisposition) error {
	if node := e.loadOrderWaitsOnCore(orderID); node != "" {
		return release.WaitsOnCore(node)
	}
	act := e.newAct(release.OriginStationOrder, 0, disp.CalledBy)
	act.declareFull = disp.DeclareFull
	unlock := e.lockOrderNode(orderID)
	defer unlock()
	_, _, err := e.runAct(act, []actLeg{{orderID: orderID, disp: disp, pressCount: pressStatesCount(disp)}})
	return err
}

// ── Door 1 ────────────────────────────────────────────────────────────────

// ReleaseStagedOrders is the operator's one click on a paired node: both legs
// of the swap, in one act. The evac carries the operator's disposition and
// the supply none (its freshly loaded bin's manifest is not cleared). A leg
// that cannot go yet holds with an intent and goes by itself when it can: one
// not yet moving or at a wait Core releases when the other leg goes (G1, G2),
// one a gate holds (G3, G6, G7) whatever the other does. A
// changeover node whose work is not a coordinated two-robot swap (one leg, or
// two of another mode or with no claim) goes to the changeover act
// (release.PlanPair's Route, releaseChangeoverNode).
// PIN: TestReleaseS5Pins, TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress (integration)
func (e *Engine) ReleaseStagedOrders(nodeID int64, disp ReleaseDisposition) error {
	if err := e.refuseWhileCoreActs(nodeID); err != nil {
		return err
	}
	act := e.newAct(release.OriginStationPair, nodeID, disp.CalledBy)
	act.declareFull = disp.DeclareFull
	unlock := e.lockNode(nodeID)
	pl := &pairLoad{snap: release.Pair{NodeID: nodeID}}
	p := release.PlanPair(pl.snap)
	for p.Need != 0 {
		e.loadPair(act, pl, p.Need)
		p = release.PlanPair(pl.snap)
	}
	if p.Route {
		unlock()
		return e.releaseChangeoverNode(pl, disp)
	}
	defer unlock()
	if err := e.commitPairDoor(p); err != nil {
		return err
	}
	press := fmt.Sprintf("pair:%d", nodeID)
	var legs []actLeg
	if p.Evac != nil {
		legs = append(legs, actLeg{orderID: *p.Evac, label: "evac", press: press, disp: disp, pressCount: pressStatesCount(disp)})
	}
	if p.Supply != nil {
		legs = append(legs, actLeg{orderID: *p.Supply, label: "supply", press: press, disp: ReleaseDisposition{CalledBy: disp.CalledBy},
			pull: pulledToBench(disp), pressCount: pressStatesCount(disp)})
	}
	act.pressPaperwork = func() error { return e.commitPairPaperwork(act, p, pl) }
	_, _, err := e.runAct(act, legs)
	return err
}

// releaseChangeoverNode hands a changeover node's station click to the
// changeover act for that node (door 6).
func (e *Engine) releaseChangeoverNode(pl *pairLoad, disp ReleaseDisposition) error {
	res, err := e.ReleaseChangeoverWaitForNode(pl.routeProcess, pl.snap.NodeID, disp)
	if err != nil {
		return err
	}
	e.logFn("release-staged node=%s: changeover node release — released=%d pending=%d deferred=%d",
		pl.routeName, res.Released, res.Pending, res.Deferred)
	if res.Released == 0 && len(res.Held) > 0 {
		return release.NewHeldError(res.HeldGate, res.Held)
	}
	return nil
}

// ── Doors 5 and 6 ─────────────────────────────────────────────────────────

// ReleaseChangeoverWaitResult reports a release-wait click: Released is the
// legs whose envelopes were queued; Pending the legs a later click is owed for
// (not yet at a wait, or a position the line still pulls from); Deferred the
// legs held with an intent, which go by themselves when they can. Terminal
// legs count nowhere.
type ReleaseChangeoverWaitResult struct {
	Released int `json:"released"`
	Pending  int `json:"pending"`
	Deferred int `json:"deferred"`
	// NeedsFlip names the A/B positions a SWEEP declined because the line is
	// still pulling from them: a sweep is not aimed at one aisle, so it does
	// not move the line for the operator.
	NeedsFlip []string `json:"needs_flip,omitempty"`
	// Held is each held leg's sentence (the panel's words), and HeldGate the
	// first hold's gate.
	Held     []string `json:"held,omitempty"`
	HeldGate string   `json:"-"`
}

// ReleaseChangeoverWait releases the changeover's decision on every node (the
// sweep): one act over every in-scope task's legs, its purpose the earliest
// decision they owe.
func (e *Engine) ReleaseChangeoverWait(processID int64, disp ReleaseDisposition) (ReleaseChangeoverWaitResult, error) {
	return e.releaseChangeoverWaitScoped(processID, 0, disp, "")
}

// ReleaseChangeoverWaitForNode releases one node's changeover decision: the
// operator's per-node click, the same act narrowed to one task.
func (e *Engine) ReleaseChangeoverWaitForNode(processID, processNodeID int64, disp ReleaseDisposition) (ReleaseChangeoverWaitResult, error) {
	return e.releaseChangeoverWaitScoped(processID, processNodeID, disp, "")
}

// ReleaseChangeoverWaitFor releases the changeover decision a button names
// (release.Purpose: ready, tooling_done) on one node, or every node with 0:
// a "ready" act covers the legs at, or heading to, a ready wait and no others,
// so it carries no leg through "tooling done". A button with no purpose takes
// it from the legs at a wait (ReleaseChangeoverWait).
func (e *Engine) ReleaseChangeoverWaitFor(processID, processNodeID int64, purpose release.Purpose, disp ReleaseDisposition) (ReleaseChangeoverWaitResult, error) {
	return e.releaseChangeoverWaitScoped(processID, processNodeID, disp, purpose)
}

func (e *Engine) releaseChangeoverWaitScoped(processID, onlyNodeID int64, disp ReleaseDisposition, purpose release.Purpose) (ReleaseChangeoverWaitResult, error) {
	if onlyNodeID != 0 {
		if err := e.refuseWhileCoreActs(onlyNodeID); err != nil {
			return ReleaseChangeoverWaitResult{}, err
		}
	}
	origin, scope := release.OriginChangeoverSweep, "all-nodes"
	if onlyNodeID != 0 {
		origin, scope = release.OriginChangeoverNode, fmt.Sprintf("node=%d", onlyNodeID)
	}
	act := e.newAct(origin, onlyNodeID, disp.CalledBy)
	act.Purpose = purpose
	cl := e.loadChangeover(act, processID, onlyNodeID, disp)
	plan := release.PlanChangeover(cl.snap, act.actFacts)
	if plan.Refusal != nil {
		return ReleaseChangeoverWaitResult{}, plan.Refusal
	}
	e.logFn("release_changeover_wait: process=%d changeover=%d tasks=%d scope=%s called_by=%q",
		processID, cl.coID, len(cl.tasks), scope, disp.CalledBy)
	// A leg that carries the line's count (release.PlanChangeover's Slot.Count)
	// carries the task's disposition; every other leg rides through with no
	// manifest action. Every leg is asked G9 with the press's pull (actLeg.pull),
	// and knows the press stated a count (actLeg.pressCount).
	supplyDisp := ReleaseDisposition{CalledBy: disp.CalledBy}
	pull := pulledToBench(disp)
	var res ReleaseChangeoverWaitResult
	var legs []actLeg
	for _, tp := range plan.Tasks {
		e.emitLogs(tp.Logs)
		if !tp.InScope {
			continue
		}
		task := cl.snap.Tasks[tp.Task]
		if tp.NeedsFlip {
			res.NeedsFlip = append(res.NeedsFlip, task.CoreName)
			res.Pending++
			continue
		}
		for _, s := range tp.Slots {
			d := supplyDisp
			if s.Count {
				d = cl.countDisp[tp.Task]
			}
			legs = append(legs, actLeg{orderID: s.Order, label: s.Kind, taskNode: task.NodeName,
				press: fmt.Sprintf("task:%d", task.NodeID), disp: d, pull: pull, pressCount: pressStatesCount(disp)})
		}
	}
	if len(legs) == 0 {
		return res, nil
	}
	unlock := e.lockNodes(nodesOfTasks(cl))
	defer unlock()
	p, _, err := e.runAct(act, legs)
	var failures []error
	var held *release.HeldError
	if err != nil && !errors.As(err, &held) {
		failures = append(failures, err)
	}
	for _, d := range p.Decisions {
		switch {
		case d.Verdict == release.Go && !act.failed[d.OrderID]:
			res.Released++
		case d.Verdict == release.Hold:
			res.Deferred++
			res.Held = append(res.Held, d.Sentence)
			if res.HeldGate == "" {
				res.HeldGate = d.Gate
			}
		case d.Verdict == release.Skip && d.Trunk.Skip == release.SkipNotReleasable:
			res.Pending++
		}
	}
	return res, errors.Join(failures...)
}

func nodesOfTasks(cl *changeoverLoad) []int64 {
	out := make([]int64, 0, len(cl.snap.Tasks))
	for _, t := range cl.snap.Tasks {
		if t.InScope {
			out = append(out, t.NodeID)
		}
	}
	return out
}

// ── Door 3 ────────────────────────────────────────────────────────────────

// ReleaseNodePartial releases the active claim's bin as a move of qty with no
// count declared: the manifest sync uses the runtime's cached count. No route
// sends it (the release-empty route requires the count a person typed, and
// sends ReleaseNodeWithRemainingUOP); the engine's tests and the integration
// scenarios reach door 3 through it, TestUOP_OwnersExample_StoresPartsReadsUOP
// among them.
func (e *Engine) ReleaseNodePartial(nodeID int64, qty int64) (*storeorders.Order, error) {
	return e.releaseNodeWithClaim(nodeID, qty, nil, "")
}

// ReleaseNodeWithRemainingUOP is ReleaseNodePartial with the operator's count
// of what is left in the bin (0 = empty, the manifest cleared), superseding a
// cache that may be stale or zeroed: a person's count, by actor, as the count
// door's (materialCount).
func (e *Engine) ReleaseNodeWithRemainingUOP(nodeID int64, qty int64, remainingUOP int, actor string) (*storeorders.Order, error) {
	v := remainingUOP
	return e.releaseNodeWithClaim(nodeID, qty, &v, actor)
}

// releaseNodeWithClaim is the Material page's release (door 3) of the bin the
// node's own claim filled. The door is an admin release and should stay free
// of a line-pull guard: it sends a bin to the outbound destination without
// asking whether the line pulls from it, and a line-pull guard belongs on the
// wait, not on another door. It is gated on the curtain at the node the bin
// leaves and on one robot per bin (release.PlanMaterial: G6, G8). actor is
// who typed overrideRemainingUOP ("" with none).
func (e *Engine) releaseNodeWithClaim(nodeID int64, qty int64, overrideRemainingUOP *int, actor string) (*storeorders.Order, error) {
	act := e.newAct(release.OriginMaterialPage, nodeID, "")
	ml := &materialLoad{nodeID: nodeID, snap: release.Material{Qty: qty}}
	p := release.PlanMaterial(ml.snap)
	for p.Need != 0 {
		e.loadMaterial(act, ml, p.Need)
		p = release.PlanMaterial(ml.snap)
	}
	return e.commitMaterial(p, ml, qty, overrideRemainingUOP, actor)
}

// ── The intent worker ─────────────────────────────────────────────────────

// fireIntents re-plans a node's held intents as one act (Origin intent): each
// leg at its intent's wait, with the intent's choices. It holds or releases: a
// refusal there becomes a hold (release.Act's Reevaluation). One lock per
// node, shared with the click doors.
func (e *Engine) fireIntents(nodeID int64, why string) {
	unlock := e.lockNode(nodeID)
	defer unlock()
	held := e.heldIntentLegs(nodeID)
	if len(held) == 0 {
		return
	}
	act := e.newAct(release.OriginIntent, nodeID, "")
	act.Reevaluation = true
	legs := make([]actLeg, 0, len(held))
	for _, h := range held {
		legs = append(legs, actLeg{orderID: h.orderID, label: "intent", press: fmt.Sprintf("intent:%d", nodeID), disp: h.disp, order: h.order})
	}
	p, _, err := e.runAct(act, legs)
	if err != nil {
		e.logFn("release intents at node %d (%s): %v", nodeID, why, err)
	}
	for _, d := range p.Decisions {
		if d.Verdict == release.Go && !act.failed[d.OrderID] {
			e.logFn("release intent: order %d released at node %d (%s)", d.OrderID, nodeID, why)
		}
	}
}
