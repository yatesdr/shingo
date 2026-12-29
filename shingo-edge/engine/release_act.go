package engine

// release_act.go: the act's commit, its loads, and the intent worker's
// plumbing.

import (
	"errors"
	"fmt"
	"sort"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingoedge/corelink"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	"shingoedge/release"
	storeorders "shingoedge/store/orders"
)

// ── The act's commit ──────────────────────────────────────────────────────

// commitAct carries out an act's plan, in this order:
//
//  1. a refused act changes nothing;
//  2. the press: an operator's act declares what it declares whether its legs
//     go now or hold — the departing produce bin's count splits at the press,
//     and a sequential line moves to its partner (the held press). A leg an
//     earlier press released (release.Kept) is declared by that one alone;
//  3. the intents, for every leg the act covers, before any envelope;
//  4. each leg that goes, lifters first: its paperwork, the flush, the
//     envelope with its echo, and the intent's sent_at in the outbox's
//     transaction; each leg that holds: the sentence for the panel.
//
// A failure is I/O only, after every gate: the unsent intents remain, the panel
// says why, and the worker retries them.
func (e *Engine) commitAct(act *releaseAct, p release.ActPlan, lls []*legLoad) error {
	e.emitLogs(p.Logs)
	if p.Refusal != nil {
		return p.Refusal
	}
	operator := !act.Reevaluation
	if operator && act.pressPaperwork != nil && anyCovered(p) {
		if err := act.pressPaperwork(); err != nil {
			return err
		}
	}
	for _, d := range p.Decisions {
		ll := lls[d.Index]
		if !operator || (d.Verdict != release.Go && d.Verdict != release.Hold) {
			continue
		}
		if d.Trunk.Flip {
			if err := e.commitFlip(ll); err != nil {
				return err
			}
			ll.flipped = true
		}
		if d.Trunk.Finalize && ll.order != nil {
			if err := e.finalizeDepartingProduce(ll.node, ll.order, byAct(act)); err != nil {
				return err
			}
			ll.finalized = true
		}
	}
	for _, d := range p.Decisions {
		if d.Verdict == release.Go || d.Verdict == release.Hold {
			e.writeIntent(act, d, lls[d.Index])
		}
	}
	for _, d := range p.Decisions {
		ll := lls[d.Index]
		switch d.Verdict {
		case release.Go:
			e.emitLogs(d.Logs)
			trunk := d.Trunk
			trunk.Logs = nil
			released, err := e.commitLeg(act, trunk, ll)
			if err != nil {
				act.fail(d.OrderID, err)
				if ll.order != nil && ll.order.ReleaseHeld != err.Error() {
					e.setReleaseHeld(d.OrderID, err.Error())
				}
				continue
			}
			if released {
				// A sequential position's second robot is called by this release
				// of its first, at the line, and by nothing earlier.
				e.ensureSequentialBackfill(d.OrderID)
			}
			if ll.order != nil && ll.order.ReleaseHeld != "" {
				e.setReleaseHeld(d.OrderID, "")
			}
		case release.Hold:
			e.emitLogs(d.Logs)
			if d.DropIntent {
				if err := e.db.SetOrderReleaseIntent(d.OrderID, ""); err != nil {
					e.logRelease("order=%d: drop release intent: %v", d.OrderID, err)
				}
			}
			// Once per sentence: a held leg is re-planned on every press and
			// every 15 s floor, and a bypass can last a shift.
			if ll.order == nil || ll.order.ReleaseHeld != d.Sentence {
				e.setReleaseHeld(d.OrderID, d.Sentence)
				if d.Gate == release.G6 {
					e.noteReleaseHeld(d.OrderID, d.Sentence)
				}
			}
			e.logRelease("order=%d held at %s: %s", d.OrderID, d.Gate, d.Sentence)
		case release.Kept:
			// The earlier press is planned again now, not on the next floor.
			e.wakeOrderNodes(ll.order, "pressed again")
		default:
			e.emitLogs(d.Logs)
		}
	}
	if err := errors.Join(act.failures...); err != nil {
		return err
	}
	if operator {
		return p.Held()
	}
	return nil
}

func anyCovered(p release.ActPlan) bool {
	for _, d := range p.Decisions {
		if d.Verdict == release.Go || d.Verdict == release.Hold {
			return true
		}
	}
	return false
}

// writeIntent records the act's promise to a leg for its station wait, with
// the changeover position's task the release marks released and its state
// before. An intent already held for the same wait keeps what its release out
// carries (sent_at, envelope, Core's hold, re-send mark, the task's state and
// the seat's count before); a re-evaluation never rewrites one.
func (e *Engine) writeIntent(act *releaseAct, d release.Decision, ll *legLoad) {
	if act.Reevaluation || ll.order == nil || (!ll.point.HasWait && !ll.point.NoWaits) {
		return
	}
	in := release.Intent{
		StationWait: ll.point.Ordinal,
		Purpose:     ll.point.Purpose,
		Origin:      act.Origin,
		CalledBy:    act.CalledBy,
		PressedAt:   clock.Now().UTC(),
		Choices: release.Choices{
			Mode: string(ll.disp.Mode), Captures: ll.disp.LinesideCapture, PartialCount: ll.disp.TypedCount(),
		},
	}
	if old := ll.snap.Intent; old != nil && old.StationWait == in.StationWait {
		in.SentAt, in.Env, in.Unsettled, in.Resent = old.SentAt, old.Env, old.Unsettled, old.Resent
		in.TaskID, in.TaskWas, in.Took = old.TaskID, old.TaskWas, old.Took
	}
	if t := ll.nodeTask; in.TaskID == 0 && t != nil && t.State != domain.NodeTaskReleased {
		in.TaskID, in.TaskWas = t.ID, string(t.State)
	}
	raw, err := in.Encode()
	if err == nil {
		err = e.db.SetOrderReleaseIntent(d.OrderID, raw)
	}
	if err != nil {
		e.logRelease("order=%d: release intent not written (%v)", d.OrderID, err)
		return
	}
	ll.snap.Intent = &in
}

func (e *Engine) setReleaseHeld(orderID int64, sentence string) {
	if err := e.db.SetOrderReleaseHeld(orderID, sentence); err != nil {
		e.logRelease("order=%d: release held sentence not written (%v)", orderID, err)
	}
}

// fail records a leg's commit failure on the act.
func (a *releaseAct) fail(orderID int64, err error) {
	if a.failed == nil {
		a.failed = map[int64]bool{}
	}
	a.failed[orderID] = true
	a.failures = append(a.failures, err)
}

// commitPairDoor is the pair door's own verdict: a refusal changes nothing.
func (e *Engine) commitPairDoor(p release.PairPlan) error {
	e.emitLogs(p.Logs)
	if p.Verdict == release.Refuse {
		return p.Refusal
	}
	return nil
}

// ── The act's loads ───────────────────────────────────────────────────────

// loadAct reads an act-level group: the legs' changeover rows (G10), or
// Core's point for the act's live legs, in one round trip (G3 when it fails).
func (e *Engine) loadAct(act *releaseAct, lls []*legLoad, need release.Need) {
	switch need {
	case release.NeedChangeover:
		e.loadEnding(act, lls)
	case release.NeedPoint:
		e.loadPoints(act, lls)
	}
	act.actFacts.Loaded |= need
}

func (e *Engine) loadPoints(act *releaseAct, lls []*legLoad) {
	var uuids []string
	byUUID := map[string]int64{}
	for _, ll := range lls {
		if ll.order == nil || protocol.IsTerminal(ll.order.Status) {
			continue
		}
		uuids = append(uuids, ll.order.UUID)
		byUUID[ll.order.UUID] = ll.order.ID
	}
	if len(uuids) == 0 {
		return
	}
	src := e.points
	if src == nil {
		switch why := e.link.Takes(protocol.AskReleasePoints); {
		case errors.Is(why, corelink.ErrCoreOlder):
			act.actFacts.PointRefused = corelink.Cannot("RELEASE", why)
			return
		case why != nil:
			act.actFacts.PointErr = why
			return
		}
		src = releasePointsAsker{e}
	}
	pts, err := src.ReleasePoints(e.cfg.StationID(), uuids)
	if err != nil {
		act.actFacts.PointErr = err
		e.logRelease("release points: %v — holding what would go until Core answers", err)
		return
	}
	act.actFacts.Points = map[int64]release.Point{}
	for _, pt := range pts {
		id, ok := byUUID[pt.OrderUUID]
		if !ok {
			continue
		}
		out := release.Point{Found: pt.Found, Enters: pt.Enters}
		for _, dep := range pt.AwaitsLift {
			lifter, ok := byUUID[dep.LifterUUID]
			if !ok {
				if o, err := e.db.GetOrderByUUID(dep.LifterUUID); err == nil && o != nil {
					lifter = o.ID
				}
			}
			out.AwaitsLift = append(out.AwaitsLift, release.LiftDep{Lifter: lifter, Node: dep.Node, CoRelease: dep.CoRelease})
		}
		act.actFacts.Points[id] = out
	}
}

// releasePointSource is Core's release points read: the release points
// read-ask (releasePointsAsker), or a source set in its place.
type releasePointSource interface {
	ReleasePoints(station string, orderUUIDs []string) ([]protocol.ReleasePoint, error)
}

// releasePointsAsker is releasePointSource over the release points read-ask
// (protocol.AskReleasePoints), waiting AskWait. An answer still pending is an
// error, as an unreachable Core was: the act holds what would go until Core
// answers. Core reads the station from the ask's envelope.
type releasePointsAsker struct{ e *Engine }

func (r releasePointsAsker) ReleasePoints(station string, orderUUIDs []string) ([]protocol.ReleasePoint, error) {
	a, err := r.e.Ask(protocol.AskReleasePoints, protocol.ReleasePointsRequest{OrderUUIDs: orderUUIDs}, AskWait)
	if err != nil {
		return nil, fmt.Errorf("release points: %w", err)
	}
	resp, err := askInto[protocol.ReleasePointsResponse](a)
	if err != nil {
		return nil, fmt.Errorf("release points: %w", err)
	}
	return resp.Points, nil
}

// SetReleasePointSource replaces the release points ask as the act's point source:
// for an Edge running without a Core (the integration harness, which answers
// from engine/releasefake). Call before Start.
func (e *Engine) SetReleasePointSource(src interface {
	ReleasePoints(station string, orderUUIDs []string) ([]protocol.ReleasePoint, error)
}) {
	e.points = src
}

// ── The intent worker ─────────────────────────────────────────────────────

// heldIntent is one leg a node's intents hold, with its choices and the row
// they were read from, which the act takes instead of reading it again (P5).
type heldIntent struct {
	orderID int64
	disp    ReleaseDisposition
	order   *storeorders.Order
}

func (e *Engine) heldIntentLegs(nodeID int64) []heldIntent {
	ids, err := e.db.ListReleaseIntentOrders(nodeID)
	if err != nil {
		e.logRelease("release intents at node %d: %v", nodeID, err)
		return nil
	}
	out := make([]heldIntent, 0, len(ids))
	for _, id := range ids {
		o, err := e.db.GetOrder(id)
		if err != nil {
			continue
		}
		in, err := release.DecodeIntent(o.ReleaseIntent)
		// A sent intent is not held: its release went out. holdAgain makes it
		// held again.
		if err != nil || in == nil || in.Sent() {
			continue
		}
		out = append(out, heldIntent{orderID: id, order: o, disp: ReleaseDisposition{
			Mode: ReleaseDispositionMode(in.Choices.Mode), LinesideCapture: in.Choices.Captures,
			PartialCount: in.Choices.PartialCount, CalledBy: in.CalledBy,
		}})
	}
	return out
}

// intentQueue is the worker's deduplicated node queue.
type intentQueue struct {
	mu      lockcheck.Mutex[lockorder.IntentQueue]
	order   []int64
	why     map[int64]string
	running bool          // a worker goroutine drains it: true from start until the worker leaves at Stop
	signal  chan struct{} // the worker's wake
}

// nodeLocks is one lock per node, shared by the click doors and the worker,
// and the count of acts in flight on this goroutine's behalf: a wake raised
// inside an act is drained when the act ends, never under its lock.
type nodeLocks struct {
	mu       lockcheck.Mutex[lockorder.NodeLocks]
	locks    map[int64]*lockcheck.Mutex[lockorder.Node]
	inFlight int
}

func (e *Engine) nodeLock(nodeID int64) *lockcheck.Mutex[lockorder.Node] {
	e.relLocks.mu.Lock()
	defer e.relLocks.mu.Unlock()
	if e.relLocks.locks == nil {
		e.relLocks.locks = map[int64]*lockcheck.Mutex[lockorder.Node]{}
	}
	l := e.relLocks.locks[nodeID]
	if l == nil {
		l = &lockcheck.Mutex[lockorder.Node]{}
		e.relLocks.locks[nodeID] = l
	}
	return l
}

// lockNodes takes the nodes' locks in id order (no two acts can deadlock on
// them) and returns their release.
func (e *Engine) lockNodes(nodeIDs []int64) func() {
	ids := append([]int64(nil), nodeIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var held []*lockcheck.Mutex[lockorder.Node]
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		l := e.nodeLock(id)
		l.Lock()
		held = append(held, l)
	}
	e.sectionBegins()
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
		e.sectionEnds()
	}
}

// sectionBegins counts a section under node or cell locks in flight, so a wake
// raised inside it is not drained on its goroutine (wakeIntents).
func (e *Engine) sectionBegins() {
	e.relLocks.mu.Lock()
	e.relLocks.inFlight++
	e.relLocks.mu.Unlock()
}

// sectionEnds ends one, and drains the wakes it held back once none is left.
func (e *Engine) sectionEnds() {
	e.relLocks.mu.Lock()
	e.relLocks.inFlight--
	idle := e.relLocks.inFlight == 0
	e.relLocks.mu.Unlock()
	if idle {
		e.drainIntentsInline()
	}
}

func (e *Engine) lockNode(nodeID int64) func() { return e.lockNodes([]int64{nodeID}) }

// lockOrderNode locks the order's process node (none: no lock to take).
func (e *Engine) lockOrderNode(orderID int64) func() {
	if o, err := e.db.GetOrder(orderID); err == nil && o.ProcessNodeID != nil {
		return e.lockNode(*o.ProcessNodeID)
	}
	return e.lockNodes(nil)
}

// stopping reports whether Stop has begun: the stop channel is closed.
func (e *Engine) stopping() bool {
	select {
	case <-e.stopChan:
		return true
	default:
		return false
	}
}

// wakeIntents asks the worker to re-plan a node's held intents. On a stopped
// engine it does nothing: the intents are rows, and the next start's boot
// sweep wakes every node that holds one (startIntentWorker). PIN:
// TestIntentWorker_AStoppedEngineReleasesNothing.
func (e *Engine) wakeIntents(nodeID int64, why string) {
	if e.stopping() {
		return
	}
	q := &e.intents
	q.mu.Lock()
	if q.why == nil {
		q.why = map[int64]string{}
	}
	if _, queued := q.why[nodeID]; !queued {
		q.order = append(q.order, nodeID)
	}
	q.why[nodeID] = why
	running, signal := q.running, q.signal
	q.mu.Unlock()
	if running {
		select {
		case signal <- struct{}{}:
		default:
		}
		return
	}
	e.relLocks.mu.Lock()
	idle := e.relLocks.inFlight == 0
	e.relLocks.mu.Unlock()
	if idle {
		e.drainIntentsInline()
	}
}

// drainIntentsInline runs the queued wakes on this goroutine, when no worker
// goroutine runs them (tests, and an engine not started). On a stopped engine
// nothing is queued (wakeIntents) and the drain returns at once.
func (e *Engine) drainIntentsInline() {
	q := &e.intents
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()
	e.drainIntents()
}

// drainIntents re-plans each queued node in turn. A stop ends it between
// nodes: the act in flight finishes, and the wakes still queued are dropped
// with the process (the next start's boot sweep wakes those nodes again).
func (e *Engine) drainIntents() {
	q := &e.intents
	for {
		if e.stopping() {
			return
		}
		q.mu.Lock()
		if len(q.order) == 0 {
			q.mu.Unlock()
			return
		}
		node := q.order[0]
		q.order = q.order[1:]
		why := q.why[node]
		delete(q.why, node)
		q.mu.Unlock()
		e.fireIntents(node, why)
	}
}

// intentFloor is the floor's period: machine-owned holds (Core's point, the
// curtain, a lift) are re-planned this often while they stand.
const intentFloor = 15 * time.Second

// startIntentWorker runs the worker goroutine, the 15 s floor, and the boot
// sweep of every node holding an intent. Both goroutines run on the engine's
// group and leave on the stop channel, and Stop waits for them: a stopped
// engine releases nothing from its floor. The leaving is
// PIN: TestIntentWorker_AStoppedEngineReleasesNothing, the wait
// PIN: TestEngineStop_WaitsForTheLoopsStartLaunched.
func (e *Engine) startIntentWorker() {
	q := &e.intents
	q.mu.Lock()
	q.running, q.signal = true, make(chan struct{}, 1)
	q.mu.Unlock()
	// The freeze alarm: each drain is one turn; a drain inside one turn past
	// 30 s is reported (liveness). Two atomic stores per drain.
	var turnover *liveness.Loop
	if e.watch != nil {
		turnover = e.watch.Loop("the release intent worker")
	}
	e.loops.spawn(func() {
		// Gone with the stop: no goroutine drains the queue from here on.
		defer func() {
			q.mu.Lock()
			q.running = false
			q.mu.Unlock()
		}()
		for {
			select {
			case <-e.stopChan:
				return
			case <-q.signal:
				turnover.Turn(e.drainIntents)
			}
		}
	})
	e.loops.spawn(func() {
		t := time.NewTicker(intentFloor)
		defer t.Stop()
		for {
			select {
			case <-e.stopChan:
				return
			case <-t.C:
				e.wakeIntentNodes("floor")
				e.lookAtSign()
			}
		}
	})
	e.wakeIntentNodes("boot")
}

// wakeIntentNodes wakes every node holding an intent.
func (e *Engine) wakeIntentNodes(why string) {
	nodes, err := e.db.ListReleaseIntentNodes()
	if err != nil {
		e.logRelease("release intents: list nodes: %v", err)
		return
	}
	for _, n := range nodes {
		e.wakeIntents(n, why)
	}
}

// ── The wakes ─────────────────────────────────────────────────────────────

// onStagedMessage is Core's OrderStaged — the message, never the status
// event, so a rollback cannot wake a re-fire. A leg staged at a later station
// wait has consumed its intent; staged again at the same wait after its
// release went out (the faulted no-op), the release is re-sent once. Either
// way the leg's node, and its sibling's, are re-planned.
func (e *Engine) onStagedMessage(orderID int64, stationWait *int) {
	o, err := e.db.GetOrder(orderID)
	if err != nil {
		return
	}
	in, _ := release.DecodeIntent(o.ReleaseIntent)
	var purpose release.Purpose
	if facts, ferr := release.DecodeFacts(o.ReleaseFacts); ferr == nil && stationWait != nil {
		purpose = facts.PurposeAt(*stationWait)
	}
	switch in.OnStaged(stationWait, purpose) {
	case release.StageConsume:
		if err := e.db.SetOrderReleaseIntent(orderID, ""); err != nil {
			e.logRelease("order=%d: consume release intent: %v", orderID, err)
		}
	case release.StageAdvance:
		// A creation's standing intent (S7): the leg reached the next wait put
		// in front of a curtained node, and the intent now waits there.
		in.StationWait, in.Resent = *stationWait, false
		e.holdAgain(orderID, in)
	case release.StageResend:
		in.Resent = true
		e.holdAgain(orderID, in)
		e.logRelease("order=%d staged again at station wait %d after its release went out — re-sending once", orderID, in.StationWait)
	}
	e.wakeOrderNodes(o, "staged")
}

// onReleaseLost is a release Core did not take (orders.Manager.
// resendLostRelease). It is planned again with the rest of its node, so the
// robot goes only if the line's gates still let it.
// PIN: TestVersionedRelease_ALostReleaseWaitsForItsGates
func (e *Engine) onReleaseLost(o *storeorders.Order, in *release.Intent) {
	e.holdAgain(o.ID, in)
	e.wakeOrderNodes(o, "release lost")
}

// holdAgain makes a sent release a held one, which its node's next plan sends
// again. A count a person typed went on the seat with the first send, and the
// line has drawn from it since, so the copy takes the seat's; a typed 0, a bin
// with nothing left, stands.
// PIN: TestVersionedRelease_ACopyDeclaresWhatTheBinHoldsNow
func (e *Engine) holdAgain(orderID int64, in *release.Intent) {
	in.SentAt = ""
	if n := in.Choices.PartialCount; n != nil && *n > 0 {
		in.Choices.PartialCount = nil
	}
	raw, err := in.Encode()
	if err == nil {
		err = e.db.SetOrderReleaseIntent(orderID, raw)
	}
	if err != nil {
		e.logRelease("order=%d: hold the release again: %v", orderID, err)
	}
}

// wakeOrderNodes wakes the order's node and its sibling's.
func (e *Engine) wakeOrderNodes(o *storeorders.Order, why string) {
	if o.ProcessNodeID != nil {
		e.wakeIntents(*o.ProcessNodeID, why)
	}
	if o.SiblingOrderID != nil {
		if s, err := e.db.GetOrder(*o.SiblingOrderID); err == nil && s.ProcessNodeID != nil {
			e.wakeIntents(*s.ProcessNodeID, fmt.Sprintf("%s (sibling %d)", why, o.ID))
		}
	}
}

// onPickupForIntents is BinPickedUp for any leg, at any location — before the
// pickup handler's station-node filter: a lifter's lift is a held placer's
// wake wherever it happened.
//
// It takes the order, not its uuid: HandleBinPickedUp has just read the order
// by uuid, and a second read is one more statement per pickup on the one
// SQLite connection. PIN: TestPinH_PickupHandlerReadsItsOrderOnce.
func (e *Engine) onPickupForIntents(o *storeorders.Order) {
	if o != nil {
		e.wakeOrderNodes(o, "lift")
	}
}

// onTerminalForIntents wakes a terminal leg's sibling: its placer may wait on
// it no longer, or die with it.
func (e *Engine) onTerminalForIntents(orderID int64) {
	if o, err := e.db.GetOrder(orderID); err == nil {
		e.wakeOrderNodes(o, "sibling ended")
	}
}
