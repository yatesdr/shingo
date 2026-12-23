package engine

// The release layer's loader. Plan (package release) decides every release
// from data; at a gate whose facts are not loaded it returns the group it needs
// (release.Need), and the door's loop loads that group here and plans again, so
// the reads go in gate order and stop at the gate that decides. Every fact a
// plan decides from is read here: the order and its release facts, the node,
// its runtime and claims, the pull state, the light curtain's tags (readCurtain)
// and the changeover's tasks. Its one write is the default runtime row
// EnsureProcessNodeRuntime creates for a node that had none.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/plc"
	"shingoedge/release"
	"shingoedge/service"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// curtainReadTimeout bounds the direct WarLink read. A release click waits
// at most this long for the curtain's answer; past it the release refuses.
// Short on purpose - WarLink answers in milliseconds on a healthy plant, and
// a gate that hangs the operator's button is its own failure.
const curtainReadTimeout = 3 * time.Second

// CurtainHeldError is the light curtain's typed refusal, defined with the plan
// that returns it.
type CurtainHeldError = release.CurtainHeldError

// releaseAct is one act: what the door decided it is, and what it has already
// read, so each curtained node is read once and each leg's facts decoded once
// however many legs and doors the act goes through.
type releaseAct struct {
	release.Act
	actFacts release.ActFacts
	// declareFull is the station's RELEASE FULL, from the door's disposition:
	// the departing produce bin is declared at its pack however short
	// (finalizeBy.declareFull).
	declareFull bool
	// pressPaperwork is the door's own declaration at the press (the pair
	// click's departing-bin finalize), run when the act covers a leg.
	pressPaperwork  func() error
	failed          map[int64]bool
	failures        []error
	curtainedLoaded bool
	curtainedErr    error
	curtained       map[string]*processes.Node // by core node name
	// required caches the bin-dictates resolution per (node, order): the
	// crossing bin's claim's curtain flag, resolved once per act.
	required map[string]bool
	verdict  map[int64]error    // by node id; nil = clear
	facts    map[int64]legFacts // by order id
	departs  map[int64]bool     // by order id: releasing it takes a produce bin away
}

func (e *Engine) newAct(origin release.Origin, node int64, calledBy string) *releaseAct {
	return &releaseAct{Act: release.Act{Origin: origin, Node: node, CalledBy: calledBy}}
}

// ── A leg's release facts ─────────────────────────────────────────────────

// legFacts is a leg's release.Facts and how they were come by. An order this
// Edge created with steps carries them on its row; any other (a row older than
// the column, a plain retrieve or move, steps written by a test) has them
// computed from steps_json, with the three ways that can fail kept apart
// because each question treats them differently.
type legFacts struct {
	facts release.Facts
	// fromSteps: computed here rather than read from the row.
	fromSteps   bool
	readErr     error  // steps_json could not be read
	undecodable error  // steps_json did not decode
	none        bool   // no steps ("", "null", "[]")
	raw         string // steps_json as read, when fromSteps
}

// legFactsOf returns a leg's facts, once per act.
func (e *Engine) legFactsOf(act *releaseAct, order *storeorders.Order) legFacts {
	if act != nil {
		if f, ok := act.facts[order.ID]; ok {
			return f
		}
	}
	f := e.readLegFacts(order)
	if act != nil {
		if act.facts == nil {
			act.facts = map[int64]legFacts{}
		}
		act.facts[order.ID] = f
	}
	return f
}

func (e *Engine) readLegFacts(order *storeorders.Order) legFacts {
	if order.ReleaseFacts != "" {
		if f, err := release.DecodeFacts(order.ReleaseFacts); err == nil {
			if f.StoredBeforeReleases() {
				raw, _ := e.db.GetOrderStepsJSON(order.ID)
				f = f.WithReleasesFromSteps(raw)
			}
			return legFacts{facts: f}
		}
	}
	lf := legFacts{fromSteps: true}
	raw, err := e.db.GetOrderStepsJSON(order.ID)
	if err != nil {
		lf.readErr = err
		return lf
	}
	lf.raw = raw
	if raw == "" || raw == "null" || raw == "[]" {
		lf.none = true
		return lf
	}
	steps, err := decodeSteps(raw)
	if err != nil {
		lf.undecodable = err
		return lf
	}
	// The node-keyed answers are what the release reads; Role is the
	// creation-time label and is not computed for a row that has none.
	lf.facts = release.FactsFromSteps(steps, "")
	return lf
}

// placesBinAt is the supply/evac discriminator over a leg's facts. An
// unreadable leg is an error, not a guess: guessing "evac" wipes a supply bin's
// manifest (isSupplyLeg).
func (lf legFacts) placesBinAt(orderID int64, node string) (bool, error) {
	switch {
	case lf.readErr != nil:
		return false, fmt.Errorf("supply-leg check: order %d: load steps: %w", orderID, lf.readErr)
	case lf.fromSteps && lf.raw == "":
		return false, fmt.Errorf("supply-leg check: order %d: no steps stored", orderID)
	case lf.undecodable != nil:
		return false, fmt.Errorf("supply-leg check: order %d: %w", orderID, lf.undecodable)
	}
	return lf.facts.PlacesBinAt(node), nil
}

// ── The trunk's loads ─────────────────────────────────────────────────────

// legLoad is one leg's load: the snapshot Plan reads, and the objects commit
// acts on.
type legLoad struct {
	snap    release.Leg
	disp    ReleaseDisposition
	order   *storeorders.Order
	node    *processes.Node
	runtime *processes.RuntimeState
	// toClaim is the claim the release resets against and its offer is decided
	// against (service.OfferClaimAt), read at NeedKind; claimErr, it could not
	// be read.
	toClaim  *processes.NodeClaim
	claimErr error
	nodeTask *processes.NodeTask
	// coTask is the node's task in its process's open changeover, nil with
	// none, as the act's changeover group read it (loadCancelling); coRead,
	// it did, so NeedKind takes it rather than reading the rows again.
	coTask  *processes.NodeTask
	coRead  bool
	partner *processes.Node // the flip's target
	press   string
	point   release.StaticPoint
	// flipped / finalized: the act's press paperwork already did these.
	flipped, finalized bool
}

// echo is the release's station wait (OrderRelease.StationWait): the wait the
// leg is at or heading to; none past its last.
func (ll *legLoad) echo() *int {
	if !ll.point.HasWait {
		return nil
	}
	n := ll.point.Ordinal
	return &n
}

// marks is the changeover task this release moves to released: the position's,
// none while it waits. A waiting position has no leg of its own yet, so the leg
// released is the leaving style's, and the position is planned once that is gone.
// PIN: TestChangeoverStart_AReleaseOfTheOldPairLeavesThePositionToPlan
func (ll *legLoad) marks() *processes.NodeTask {
	if ll.nodeTask == nil || ll.nodeTask.State == domain.NodeTaskWaiting {
		return nil
	}
	return ll.nodeTask
}

func newLegLoad(orderID int64, label, taskNode string, disp ReleaseDisposition) *legLoad {
	return &legLoad{
		snap: release.Leg{OrderID: orderID, Label: label, TaskNode: taskNode, Mode: string(disp.Mode), Pulled: pulledToBench(disp)},
		disp: disp,
	}
}

// pressStatesCount reports whether a press's disposition states the cart's
// count (RELEASE PARTIAL, RELEASE EMPTY, BIN EMPTY) rather than a pull: the
// count release.Leg.PressCount marks on every leg of the press, whichever leg
// the disposition was handed to (release.legStatesCount asks that of one leg).
func pressStatesCount(disp ReleaseDisposition) bool {
	return disp.Mode != "" && pulledToBench(disp) == 0
}

// pulledToBench is the parts a disposition books to the bench: a capture-
// lineside's quantities, summed. Every other mode pulls nothing.
func pulledToBench(disp ReleaseDisposition) int {
	if disp.Mode != DispositionCaptureLineside {
		return 0
	}
	n := 0
	for _, q := range disp.LinesideCapture {
		if q > 0 {
			n += q
		}
	}
	return n
}

// loadLeg reads one group of a leg's facts.
func (e *Engine) loadLeg(act *releaseAct, ll *legLoad, need release.Need) {
	s := &ll.snap
	switch need {
	case release.NeedOrder:
		order, err := e.db.GetOrder(s.OrderID)
		if err != nil {
			s.ReadErr = err
			break
		}
		e.takeOrder(act, ll, order)
	case release.NeedCurtain:
		if pt, ok := act.actFacts.Points[s.OrderID]; ok && pt.Found {
			s.Curtain = e.curtainForNodes(act, ll.order, pt.Enters)
		} else {
			s.Curtain = e.curtainForLeg(act, ll.order)
		}
	case release.NeedNode:
		node, err := e.db.GetProcessNode(s.ProcessNodeID)
		if err != nil {
			s.NodeErr = err
			break
		}
		ll.node = node
		s.NodeName, s.CoreNode = node.Name, node.CoreNodeName
	case release.NeedPull:
		// An unreadable pull state declines, as the scoped door does: the
		// answer to "may a robot strip this position" must not depend on which
		// button was pressed. Asked before the runtime row below would be
		// created with the bit off.
		if _, own, _, err := e.linePullsFrom(ll.node.ID); err != nil {
			if own == "" {
				own = ll.node.CoreNodeName
			}
			s.PullErr, s.PullNode = err, own
		}
	case release.NeedRuntime:
		runtime, err := e.db.EnsureProcessNodeRuntime(ll.node.ID)
		if err != nil {
			s.RuntimeErr = err
			break
		}
		ll.runtime = runtime
		s.ActiveClaim = "<nil>"
		if runtime != nil && runtime.ActiveClaimID != nil {
			s.ActiveClaim = fmt.Sprintf("%d", *runtime.ActiveClaimID)
		}
	case release.NeedKind:
		ll.toClaim, ll.claimErr = e.stationService.OfferClaimAt(ll.node, ll.runtime)
		if task, _ := e.db.GetChangeoverNodeTaskByEvacOrderID(s.OrderID); task != nil && task.Situation == "drop" {
			s.Drop = true
			break
		}
		if ll.coRead {
			ll.nodeTask = ll.coTask
		} else if co, err := e.db.GetActiveProcessChangeover(ll.node.ProcessID); err == nil {
			ll.nodeTask, _ = e.db.GetChangeoverNodeTaskByNode(co.ID, ll.node.ID)
		}
		s.ClaimResolved = ll.toClaim != nil
		s.Produce = ll.toClaim != nil && ll.toClaim.Role == protocol.ClaimRoleProduce
	case release.NeedSupply:
		s.IsSupply, s.SupplyErr = e.isSupplyLeg(act, ll.order, ll.node, ll.toClaim)
	case release.NeedDeparts:
		known := ll.toClaim
		if s.Drop {
			known = nil
		}
		s.Departs, s.DepartErr = e.departingProduceLeg(act, ll.order, ll.node, ll.runtime, known)
	case release.NeedFlip:
		s.Flip, ll.partner = e.loadFlip(ll.node)
	case release.NeedOffer:
		s.Offer, s.OfferErr = e.offerFacts(act, ll)
	}
	s.Loaded |= need
}

// loadCancelling is the act's changeover group (release.NeedChangeover): each
// leg's node (its NeedNode, read once for both), and once per node its
// process's open changeover and its task there (positionTask), kept on the leg
// for NeedKind. Cancelling is domain.Changeover.CancellingAt over them; a row
// that cannot be read is ChangeoverErr, never "not cancelling".
func (e *Engine) loadCancelling(act *releaseAct, lls []*legLoad) {
	type rows struct {
		co   *processes.Changeover
		task *processes.NodeTask
	}
	byNode := map[int64]rows{}
	for _, ll := range lls {
		s := &ll.snap
		if s.ReadErr != nil || !s.HasProcessNode {
			continue
		}
		if !s.Loaded.Has(release.NeedNode) {
			e.loadLeg(act, ll, release.NeedNode)
		}
		if ll.node == nil {
			continue // the trunk refuses it (G4)
		}
		r, read := byNode[ll.node.ID]
		if !read {
			var err error
			if r.co, r.task, err = e.positionTask(ll.node); err != nil {
				act.actFacts.ChangeoverErr = err
				return
			}
			byNode[ll.node.ID] = r
		}
		ll.coTask, ll.coRead = r.task, true
		act.actFacts.Cancelling = act.actFacts.Cancelling || r.co.CancellingAt(r.task)
	}
}

// positionTask is node's process's open changeover and node's task in it,
// each nil when there is none, and an error when either cannot be read.
func (e *Engine) positionTask(node *processes.Node) (*processes.Changeover, *processes.NodeTask, error) {
	co, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("node %s: read its process's changeover: %w", node.Name, err)
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return co, nil, nil
	}
	if err != nil {
		return co, nil, fmt.Errorf("node %s: read its changeover task: %w", node.Name, err)
	}
	return co, task, nil
}

// takeOrder is the order group (release.NeedOrder) from the leg's row: what
// the plan reads of it, and the point it is at. loadLeg reads the row first; a
// door that already read it (the intent worker, heldIntentLegs) hands it to
// runAct, which takes it here without a second read.
func (e *Engine) takeOrder(act *releaseAct, ll *legLoad, order *storeorders.Order) {
	s := &ll.snap
	ll.order = order
	s.Status, s.QueueReason, s.QueueCode = order.Status, order.QueueReason, order.QueueCode
	if order.ProcessNodeID != nil {
		s.HasProcessNode, s.ProcessNodeID = true, *order.ProcessNodeID
	}
	in, ierr := release.DecodeIntent(order.ReleaseIntent)
	if ierr != nil {
		e.logRelease("order=%d: release intent unreadable (%v) — read as none", order.ID, ierr)
	}
	s.Intent = in
	ll.point = release.PointOf(order.Status, order.StationWait, order.WaitKind, in, e.legFactsOf(act, order).facts.Purposes)
}

// loadFlip reads the sequential partner a release on the feeding side moves
// the line to. It re-derives sequential + paired + own-bit rather than trusting
// the caller: a parked-side release (own bit false) must not rewrite the pair,
// and nor must a position that merely shares the trunk.
func (e *Engine) loadFlip(node *processes.Node) (release.Flip, *processes.Node) {
	claim := e.claimAtNode(node)
	if claim.ABPartner() == "" {
		return release.Flip{}, nil
	}
	f := release.Flip{Applies: true, Node: node.CoreNodeName}
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		f.RuntimeErr = err
		if err == nil {
			f.RuntimeErr = release.ErrRuntimeMissing
		}
		return f, nil
	}
	f.OwnPull = rt.ActivePull
	if !f.OwnPull {
		return f, nil
	}
	partner, err := e.pairedNodeOf(node)
	if err != nil {
		f.PartnerErr = err
		return f, nil
	}
	f.Partner = partner.CoreNodeName
	// A partner with no bin yet takes the line and its count waits. The one
	// shape hold-and-replay cannot carry is a partner not ready with a carrier
	// still BOUND: mid-changeover, its outgoing carrier.
	if f.NotReady = e.flipTargetReady(partner); f.NotReady != "" {
		prt, perr := e.db.GetProcessNodeRuntime(partner.ID)
		f.Blocked = perr != nil || prt == nil || prt.ActiveBinID != nil
	}
	return f, partner
}

// isSupplyLeg reports whether the given order is the supply leg of a two-robot
// swap pair: a durable sibling link, a two-robot mode, and a leg that LEAVES A
// BIN at this node (release.Facts.PlacesBinAt), the bin's resting place, not
// the robot's, and never order.DeliveryNode (press-index R1 stored the press
// there; R2, auto-confirmed, stores nothing).
// PIN: TestIsSupplyOrderInTwoRobotSwap_ClassifiesByPlacedBin
//
// An unreadable leg is an error, not a guess: false means EVAC, the branch
// that wipes the manifest.
// PIN: TestIsSupplyOrderInTwoRobotSwap_UnreadableStepsError
func (e *Engine) isSupplyLeg(act *releaseAct, order *storeorders.Order, node *processes.Node, claim *processes.NodeClaim) (bool, error) {
	if order == nil || node == nil || claim == nil {
		return false, nil
	}
	if !claim.SwapMode.IsTwoRobot() || order.SiblingOrderID == nil {
		return false, nil
	}
	return e.legFactsOf(act, order).placesBinAt(order.ID, node.CoreNodeName)
}

// departingProduceLeg reports whether releasing this order takes a produce
// bin off the node: the segment after the leg's first station wait lifts a
// bin at the node (release.Facts.DepartsFrom), and the bin standing there was
// filled for a produce claim (residentClaim). It reads neither SwapMode nor
// SiblingOrderID, so every mode and every door answers it the same way. An
// unreadable answer is an error: the caller refuses rather than ship or skip a
// bin's count on a guess.
//
// Once per leg per act. known is the claim the caller already resolved; it
// answers for the resident when it is the runtime's active claim.
func (e *Engine) departingProduceLeg(act *releaseAct, order *storeorders.Order, node *processes.Node, runtime *processes.RuntimeState, known *processes.NodeClaim) (bool, error) {
	if node == nil || runtime == nil {
		return false, nil
	}
	if d, ok := act.departs[order.ID]; ok {
		return d, nil
	}
	resident := known
	if resident == nil || runtime.ActiveClaimID == nil || resident.ID != *runtime.ActiveClaimID {
		var err error
		if resident, err = e.residentClaim(node, runtime); err != nil {
			return false, fmt.Errorf("departing-bin check: node %s: %w", node.Name, err)
		}
	}
	departs := false
	if resident != nil && resident.Role == protocol.ClaimRoleProduce {
		lf := e.legFactsOf(act, order)
		switch {
		case lf.readErr != nil:
			return false, fmt.Errorf("departing-bin check: order %d: load steps: %w", order.ID, lf.readErr)
		case lf.undecodable != nil:
			return false, fmt.Errorf("departing-bin check: %w", stepsUndecodable{fmt.Errorf("order %d: %w", order.ID, lf.undecodable)})
		}
		departs = lf.facts.DepartsFrom(node.CoreNodeName)
	}
	if act.departs == nil {
		act.departs = map[int64]bool{}
	}
	act.departs[order.ID] = departs
	return departs, nil
}

// stepsUndecodable is a leg whose stored steps did not decode, as opposed to a
// leg whose steps could not be read or has none.
type stepsUndecodable struct{ error }

// residentClaim is the claim the bin standing on the node was filled for: the
// runtime's active claim, which a changeover does not move until the incoming
// material lands, or — on a node's first cycle, before one was stamped — the
// node's current claim. nil when neither resolves.
func (e *Engine) residentClaim(node *processes.Node, runtime *processes.RuntimeState) (*processes.NodeClaim, error) {
	if runtime != nil && runtime.ActiveClaimID != nil {
		c, err := e.db.GetStyleNodeClaim(*runtime.ActiveClaimID)
		if err != nil {
			return nil, fmt.Errorf("read claim %d: %w", *runtime.ActiveClaimID, err)
		}
		return c, nil
	}
	return e.claimAtNode(node), nil
}

// linePullsFrom reports whether a node is one half of a SEQUENTIAL A/B pair
// that the line is currently drawing from, and names its partner. That is the
// physical reason a robot must not strip a position. Two_robot and press-index
// release at the active pull point by design (the index motion swaps the
// position the press runs from), so sequential, whose premise is that the
// other position takes over first, is the mode that answers yes: the one whose
// flowspec.Facts.ABPartner is set.
func (e *Engine) linePullsFrom(nodeID int64) (pulling bool, own, partner string, err error) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return false, "", "", fmt.Errorf("read process node %d: %w", nodeID, err)
	}
	claim := e.claimAtNode(node)
	if claim == nil || claim.PairedCoreNode == "" {
		return false, node.CoreNodeName, "", nil
	}
	if claim.ABPartner() == "" {
		return false, node.CoreNodeName, claim.PairedCoreNode, nil
	}
	rt, err := e.db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		return false, node.CoreNodeName, claim.PairedCoreNode,
			fmt.Errorf("read runtime for node %d: %w", nodeID, err)
	}
	return rt.ActivePull, node.CoreNodeName, claim.PairedCoreNode, nil
}

// ── The curtain's reads ───────────────────────────────────────────────────

// curtainedNodes loads the Edge's curtained nodes once per act, keyed by core
// node name. A core node claimed by two processes is curtained if either row
// says so: the curtain is a fact about the place.
func (e *Engine) curtainedNodes(act *releaseAct) (map[string]*processes.Node, error) {
	if act.curtainedLoaded {
		return act.curtained, act.curtainedErr
	}
	act.curtainedLoaded = true
	nodes, err := e.db.ListCurtainedProcessNodes()
	if err != nil {
		act.curtainedErr = fmt.Errorf("the light-curtain interlock's configuration could not be read (%w) - release held", err)
		return nil, act.curtainedErr
	}
	act.curtained = make(map[string]*processes.Node, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		if _, seen := act.curtained[n.CoreNodeName]; !seen {
			act.curtained[n.CoreNodeName] = n
		}
	}
	return act.curtained, nil
}

// curtainForLeg checks, in step order, every curtained node the leg's next
// move crosses (release.Facts.Touches: each pickup and dropoff after the leg's
// first station wait, a superset for a leg already at a later wait); loadLeg
// calls it when Core's point is not found, and curtainForNodes otherwise. The
// bin trips the curtain, not the robot: a node's enable says the curtain is
// there, and the crossing bin's claim says whether this trip waits for it
// (curtainRequiredAt). The reads stop at the first node that is not safe. An
// order with no steps (a plain retrieve or move) is judged on its own process
// node (legTouches).
func (e *Engine) curtainForLeg(act *releaseAct, order *storeorders.Order) error {
	curtained, err := e.curtainedNodes(act)
	if err != nil {
		return &CurtainHeldError{Sentence: err.Error()}
	}
	if len(curtained) == 0 {
		return nil
	}
	touch, err := e.legTouches(act, order)
	if err != nil {
		return err
	}
	lf := e.legFactsOf(act, order)
	for _, name := range touch {
		n := curtained[name]
		if n == nil {
			continue
		}
		required, rerr := e.curtainRequiredAt(act, n, order, lf)
		if rerr != nil {
			return rerr
		}
		if !required {
			continue
		}
		if err := e.curtainClear(act, n); err != nil {
			return err
		}
	}
	return nil
}

// curtainRequiredAt resolves whether the bin crossing node requires the
// curtain, from the leg's facts and the claim that bin carries:
//
//   - the leg LIFTS a bin here (the segment's pickup): the claim that filled
//     the standing bin (residentClaim) decides. A full bin leaving is the trip
//     the bypass exists for, and its own style's flag gates it even mid-
//     changeover, when the line is becoming a style that does not require it.
//   - the leg PLACES a full bin here (a Places dropoff, a payload on the
//     order): the node's current claim decides, the style the placed bin
//     joins. An empty placement carries no claim and does not gate: the
//     curtain guards full bins leaving, and an empty that crosses one anyway
//     is the operator's fault, not the robot's.
//   - any other touch (a pickup past the segment, a drop the leg lifts again)
//     does not gate.
//
// An unreadable runtime or resident claim is an error, not a no: the caller
// holds the release (fail-closed), and the sentence says which read failed.
func (e *Engine) curtainRequiredAt(act *releaseAct, node *processes.Node, order *storeorders.Order, lf legFacts) (bool, error) {
	if act.required == nil {
		act.required = map[string]bool{}
	}
	key := fmt.Sprintf("%d|%d", node.ID, order.ID)
	if v, ok := act.required[key]; ok {
		return v, nil
	}
	lifts := false
	if lf.facts.Departs != nil {
		_, lifts = lf.facts.Departs[node.CoreNodeName]
	}
	places := slices.Contains(lf.facts.Places, node.CoreNodeName)
	var required bool
	switch {
	case lifts:
		runtime, rerr := e.db.GetProcessNodeRuntime(node.ID)
		if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
			// A runtime read that failed is a question the gate cannot answer;
			// fail closed with the reason.
			return false, &CurtainHeldError{Node: node.CoreNodeName, Sentence: fmt.Sprintf(
				"the light-curtain check at %s could not read the node's runtime (%v) - release held",
				node.CoreNodeName, rerr)}
		}
		resident, cerr := e.residentClaim(node, runtime)
		if cerr != nil {
			return false, &CurtainHeldError{Node: node.CoreNodeName, Sentence: fmt.Sprintf(
				"the light-curtain check at %s could not read the standing bin's claim (%v) - release held",
				node.CoreNodeName, cerr)}
		}
		required = resident != nil && resident.CurtainRequired
	case places && order.PayloadCode != "":
		claim := e.claimAtNode(node)
		required = claim != nil && claim.CurtainRequired
	}
	act.required[key] = required
	return required, nil
}

// curtainForNodes checks the nodes Core says the leg's next segment enters, in
// that order, under the same bin-dictates rule curtainForLeg applies.
func (e *Engine) curtainForNodes(act *releaseAct, order *storeorders.Order, nodes []string) error {
	curtained, err := e.curtainedNodes(act)
	if err != nil {
		return &CurtainHeldError{Sentence: err.Error()}
	}
	lf := e.legFactsOf(act, order)
	for _, name := range nodes {
		n := curtained[name]
		if n == nil {
			continue
		}
		required, rerr := e.curtainRequiredAt(act, n, order, lf)
		if rerr != nil {
			return rerr
		}
		if !required {
			continue
		}
		if err := e.curtainClear(act, n); err != nil {
			return err
		}
	}
	return nil
}

// legTouches is the nodes a leg's release lets a bin cross. Undecodable steps
// hold the release; steps absent or unreadable fall back to the order's own
// process node, and to no node without one.
func (e *Engine) legTouches(act *releaseAct, order *storeorders.Order) ([]string, error) {
	lf := e.legFactsOf(act, order)
	switch {
	case lf.undecodable != nil:
		return nil, &CurtainHeldError{Sentence: fmt.Sprintf(
			"order %d's steps could not be read to check the light curtain (%v) - release held", order.ID,
			fmt.Errorf("order %d: %w", order.ID, lf.undecodable))}
	case lf.readErr != nil, lf.none:
		if order.ProcessNodeID != nil {
			if n, nerr := e.db.GetProcessNode(*order.ProcessNodeID); nerr == nil && n != nil {
				return []string{n.CoreNodeName}, nil
			}
		}
		return nil, nil
	}
	return lf.facts.Touches, nil
}

// curtainForNode checks one node by core name: the node a door lifts a bin
// from directly (the Material page).
func (e *Engine) curtainForNode(act *releaseAct, coreNodeName string) error {
	curtained, err := e.curtainedNodes(act)
	if err != nil {
		return &CurtainHeldError{Sentence: err.Error()}
	}
	if n := curtained[coreNodeName]; n != nil {
		return e.curtainClear(act, n)
	}
	return nil
}

// curtainClear reads one curtained node's tag (readCurtain) once per act, one
// click or one automatic re-fire, and returns nil when the release may proceed
// or the refusal when it may not; so a pair click cannot pass the check for one
// leg and fail it for the other.
// PIN: TestCurtainGate
func (e *Engine) curtainClear(act *releaseAct, node *processes.Node) error {
	if act.verdict == nil {
		act.verdict = map[int64]error{}
	}
	if v, done := act.verdict[node.ID]; done {
		return v
	}
	v := e.readCurtain(node)
	act.verdict[node.ID] = v
	return v
}

// readCurtain reads one curtained node's tag and returns nil when the release
// may proceed. A physical bypass button at the cell writes the BOOL tag that
// mutes the curtain; the release goes on the node's configured safe value,
// read directly through WarLink (plc.Manager.ReadTagDirect) and never from the
// poll cache, because a safety decision must not be older than the request
// that made it. It fails closed: missing PLC/tag pointers, an unchosen
// polarity, an unreadable tag, a value that is not a BOOL, or the wrong value
// each holds the release with a sentence the operator can act on. The gate is
// per node, not per role: a changeover robot crosses the same curtain.
// PIN: TestCurtainGate
func (e *Engine) readCurtain(node *processes.Node) error {
	held := func(format string, args ...any) error {
		return &CurtainHeldError{Node: node.CoreNodeName, Sentence: fmt.Sprintf(format, args...)}
	}
	if node.CurtainPLCName == "" || node.CurtainTagName == "" {
		return held("The light curtain at %s is enabled but its PLC/tag are not set - release held; fix the node's curtain settings",
			node.CoreNodeName)
	}
	if node.CurtainSafeValue == nil {
		return held("The light curtain at %s is enabled but nobody has chosen which tag value allows the release - release held; set it in the node's curtain settings",
			node.CoreNodeName)
	}
	plcName, tagName, safe := node.CurtainPLCName, node.CurtainTagName, *node.CurtainSafeValue
	ctx, cancel := context.WithTimeout(context.Background(), curtainReadTimeout)
	defer cancel()
	raw, err := e.plcMgr.ReadTagDirect(ctx, plcName, tagName)
	if err != nil {
		return held("The light curtain at %s could not be read (%s/%s: %s) - release held until it reads",
			node.CoreNodeName, plcName, tagName, err)
	}
	val, ok := plc.CurtainBool(raw)
	if !ok {
		return held("The light curtain at %s read %v, which is not a BOOL - release held",
			node.CoreNodeName, raw)
	}
	if val != safe {
		return held("Release the light curtain at %s, then press RELEASE again.", node.CoreNodeName)
	}
	return nil
}

// ── Door 1's loads ────────────────────────────────────────────────────────

// pairLoad is the pair click's load.
type pairLoad struct {
	snap release.Pair
	// routeProcess / routeName: the node's process and name, read with its
	// changeover task, for the hand-off to the changeover act.
	routeProcess int64
	routeName    string
	node         *processes.Node
	runtime      *processes.RuntimeState
	claim        *processes.NodeClaim
	task         *processes.NodeTask
	taskRead     bool
	evac         *storeorders.Order
	supply       *storeorders.Order
	evacErr      error
	supplyErr    error
}

func (e *Engine) loadPair(act *releaseAct, pl *pairLoad, need release.Need) {
	s := &pl.snap
	switch need {
	case release.NeedRoute:
		// A changeover node whose work is not a coordinated two-robot swap is
		// the changeover act's (doors 5 and 6).
		if node, err := e.db.GetProcessNode(s.NodeID); err == nil && node != nil {
			pl.routeProcess, pl.routeName = node.ProcessID, node.Name
			if co, err := e.db.GetActiveProcessChangeover(node.ProcessID); err == nil && co != nil {
				if task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, s.NodeID); err == nil && task != nil {
					pl.task, pl.taskRead = task, true
					s.TaskEvac = task.OldMaterialReleaseOrderID != nil
					s.TaskSupply = task.NextMaterialOrderID != nil
				}
			}
		}
	case release.NeedActive:
		node, runtime, claim, err := loadActiveNode(e.db, s.NodeID)
		if err != nil {
			s.LoadErr = err
			break
		}
		pl.node, pl.runtime, pl.claim = node, runtime, claim
		s.NodeName = node.Name
		s.ClaimResolved = claim != nil
		if claim != nil {
			s.Mode = claim.SwapMode
		}
	case release.NeedPair:
		e.loadPairLegs(act, pl)
	case release.NeedDeparts:
		// Asked of the leg's steps by id: an evac row that could not be read
		// is refused here if its bin departs (the read of the departing order
		// the finalize needs), and otherwise by the trunk when it releases it.
		evac := pl.evac
		if pl.evacErr != nil {
			evac = &storeorders.Order{ID: *s.Evac}
			s.DepartingReadErr = pl.evacErr
		}
		s.Departs, s.DepartErr = e.departingProduceLeg(act, evac, pl.node, pl.runtime, pl.claim)
	}
	s.Loaded |= need
}

// loadPairLegs resolves the pair through ResolveSwapPair (the runtime pointers,
// else the staged legs' sibling link, else the changeover task's release leg,
// the missing half found by its sibling pointer), then re-labels it from the
// legs' steps — ResolveSwapPair's positional labels
// (staged→evac, active→supply) are a two_robot assumption, inverted for
// press-index, and the label decides which leg carries the operator's
// disposition.
func (e *Engine) loadPairLegs(act *releaseAct, pl *pairLoad) {
	s := &pl.snap
	if !pl.taskRead {
		pl.task = loadReleaseSwapNodeTask(e.db, pl.node)
	}
	s.HasTask = pl.task != nil
	if pl.runtime != nil {
		s.StagedPtr, s.ActivePtr = pl.runtime.StagedOrderID, pl.runtime.ActiveOrderID
	}
	evacID, supplyID, err := store.ResolveSwapPair(e.db, pl.runtime, pl.task)
	if err != nil {
		s.ResolveErr = err
		return
	}
	if evacID != nil {
		pl.evac, pl.evacErr = e.db.GetOrder(*evacID)
	}
	if supplyID != nil {
		pl.supply, pl.supplyErr = e.db.GetOrder(*supplyID)
	}
	if evacID != nil && supplyID != nil {
		if inverted, ok := e.classifyLegs(pl.claim.CoreNodeName, *evacID, *supplyID, pl.evac, pl.supply, pl.evacErr, pl.supplyErr); ok && inverted {
			s.Relabelled, s.SlotEvac, s.SlotSupply = true, *evacID, *supplyID
			evacID, supplyID = supplyID, evacID
			pl.evac, pl.supply = pl.supply, pl.evac
			pl.evacErr, pl.supplyErr = pl.supplyErr, pl.evacErr
		}
	}
	s.Evac, s.Supply = evacID, supplyID
}

// loadReleaseSwapNodeTask fetches the active changeover node task for this
// node, ResolveSwapPair's last rung. Best-effort: nil on any miss.
func loadReleaseSwapNodeTask(db *store.DB, node *processes.Node) *processes.NodeTask {
	co, err := db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil || co == nil {
		return nil
	}
	task, err := db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	if err != nil {
		return nil
	}
	return task
}

// classifyLegs re-derives which of a resolved pair is the SUPPLY (the leg that
// leaves a bin on the process node) and which the EVAC, from the legs' release
// facts rather than the runtime slot each sits in: inverted says the evac slot
// holds the supply. Exactly one leg of a well-formed pair places a bin at the
// process node; if both do, neither does, or a leg cannot be read, ok is false
// and the caller keeps the positional labels (refusing would take away the
// operator's only button over a classification detail), with what it saw
// logged.
func (e *Engine) classifyLegs(processNode string, posEvacID, posSupplyID int64, a, b *storeorders.Order, aErr, bErr error) (inverted, ok bool) {
	if processNode == "" {
		return false, false
	}
	if aErr != nil || bErr != nil {
		e.logFn("swap-leg classify node=%s: cannot read steps (evac-slot %d: %v, supply-slot %d: %v) - keeping positional labels",
			processNode, posEvacID, aErr, posSupplyID, bErr)
		return false, false
	}
	af, bf := e.readLegFacts(a), e.readLegFacts(b)
	if af.readErr != nil || bf.readErr != nil {
		e.logFn("swap-leg classify node=%s: cannot read steps (evac-slot %d: %v, supply-slot %d: %v) - keeping positional labels",
			processNode, posEvacID, af.readErr, posSupplyID, bf.readErr)
		return false, false
	}
	aPlaces, aDecodeErr := af.placesBinAtQuiet(processNode)
	bPlaces, bDecodeErr := bf.placesBinAtQuiet(processNode)
	if aDecodeErr != nil || bDecodeErr != nil {
		e.logFn("swap-leg classify node=%s: cannot decode steps (%d: %v, %d: %v) - keeping positional labels",
			processNode, posEvacID, aDecodeErr, posSupplyID, bDecodeErr)
		return false, false
	}
	if aPlaces == bPlaces {
		e.logFn("swap-leg classify node=%s: BOTH legs place=%v (orders %d, %d) - not a supply/evac pair, keeping positional labels",
			processNode, aPlaces, posEvacID, posSupplyID)
		return false, false
	}
	return aPlaces, true // aPlaces: the "evac" slot holds the supply
}

// placesBinAtQuiet is placesBinAt with the decode error bare, as the
// classifier logs it.
func (lf legFacts) placesBinAtQuiet(node string) (bool, error) {
	switch {
	case lf.fromSteps && lf.raw == "":
		return false, errors.New("no steps stored")
	case lf.undecodable != nil:
		return false, lf.undecodable
	}
	return lf.facts.PlacesBinAt(node), nil
}

// ── Doors 5 and 6's loads ─────────────────────────────────────────────────

// changeoverLoad is the changeover release's load.
type changeoverLoad struct {
	snap      release.Changeover
	processID int64
	coID      int64
	tasks     []processes.NodeTask
	countDisp []ReleaseDisposition // the disposition a task's count-carrying legs carry, by task index
}

// loadChangeover reads the changeover, its tasks, and each in-scope task's
// facts: the pull state (on a sweep), and for a task the act may release,
// what its count rule reads (changeoverCountFacts) and the count from the
// line's runtime cache (evacDispositionForTask).
func (e *Engine) loadChangeover(act *releaseAct, processID, onlyNodeID int64, disp ReleaseDisposition) *changeoverLoad {
	cl := &changeoverLoad{processID: processID, snap: release.Changeover{Sweep: onlyNodeID == 0}}
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		cl.snap.ReadErr = err
		return cl
	}
	cl.coID = changeover.ID
	// The act's G10 fact, off this row: the act is the changeover's own
	// release, so it is being cancelled wherever the act releases.
	act.actFacts.Cancelling = changeover.State == domain.ChangeoverCancelling
	act.actFacts.Loaded |= release.NeedChangeover
	tasks, err := e.db.ListChangeoverNodeTasks(changeover.ID)
	if err != nil {
		cl.snap.ReadErr = err
		return cl
	}
	cl.tasks = tasks
	cl.countDisp = make([]ReleaseDisposition, len(tasks))
	for i, task := range tasks {
		t := release.Task{
			NodeID: task.ProcessNodeID, NodeName: task.NodeName, Situation: task.Situation,
			InScope: task.Situation != "unchanged" && task.State != domain.NodeTaskWaiting &&
				(onlyNodeID == 0 || task.ProcessNodeID == onlyNodeID),
			Evac: task.OldMaterialReleaseOrderID, Supply: task.NextMaterialOrderID,
		}
		if t.InScope {
			if onlyNodeID == 0 {
				t.Pulling, t.PullNode, _, t.PullErr = e.linePullsFrom(task.ProcessNodeID)
				if t.PullErr != nil || t.Pulling {
					t.CoreName = coreNameOf(e, task)
				}
			}
			if onlyNodeID != 0 || (t.PullErr == nil && !t.Pulling) {
				if cl.countDisp[i], err = evacDispositionForTask(e, task, disp); err != nil {
					cl.snap.ReadErr = err
					return cl
				}
				if t.Lifts, t.Produce, err = changeoverCountFacts(e, act, changeover.ToStyleID, task); err != nil {
					cl.snap.ReadErr = err
					return cl
				}
			}
		}
		cl.snap.Tasks = append(cl.snap.Tasks, t)
	}
	return cl
}

// coreNameOf is the node's CORE name — what the board keys on — falling back
// to the display name if the row cannot be read.
func coreNameOf(e *Engine, task processes.NodeTask) string {
	if n, err := e.db.GetProcessNode(task.ProcessNodeID); err == nil && n != nil && n.CoreNodeName != "" {
		return n.CoreNodeName
	}
	return task.NodeName
}

// evacDispositionForTask picks the disposition of the legs that carry a task's
// count (release.PlanChangeover, Slot.Count). The operator's override wins;
// otherwise the seat's cached count decides the mode: parts left →
// send_partial_back, drained → capture_lineside with nothing captured (the
// wire's release_empty), so a bin does not land at its outbound destination
// tagged with a stale payload. The mode, not the count: send_partial_back
// carries none, and the release declares the seat's count at the commit, in
// the fence's instant (writeReleaseCount). A failed runtime read refuses the
// release, which can be retried: the count is unknown, and release_empty would
// clear a carrier that may be full.
// PIN: TestChangeoverEvac_TheCountIsTheSeatsOrTheReleaseIsRefused
func evacDispositionForTask(e *Engine, task processes.NodeTask, override ReleaseDisposition) (ReleaseDisposition, error) {
	if override.Mode != "" {
		return override, nil
	}
	runtime, err := e.db.GetProcessNodeRuntime(task.ProcessNodeID)
	if err != nil {
		return ReleaseDisposition{}, fmt.Errorf("node %s: read its count: %w", task.NodeName, err)
	}
	if runtime != nil && runtime.RemainingUOPCached > 0 {
		return ReleaseDisposition{Mode: DispositionSendPartialBack, CalledBy: override.CalledBy}, nil
	}
	return ReleaseDisposition{Mode: DispositionCaptureLineside, CalledBy: override.CalledBy}, nil
}

// changeoverCountFacts reads what a changeover task's count rule decides from
// (release.PlanChangeover): which of its legs lift the cart standing on its
// node (liftsCartAt, asked of each), and whether its releases go through the
// produce arm, which ships no count: the to-style's claim at the node, the one
// service.OfferClaim gives first while a changeover is active, is produce
// (none, or unreadable, is no produce arm). A leg that cannot be read refuses
// the release: its count would be shipped or skipped on a guess.
// PIN: TestChangeoverLift_EachModesLifterIsToldFromItsSteps
func changeoverCountFacts(e *Engine, act *releaseAct, toStyle int64, task processes.NodeTask) ([]int64, bool, error) {
	node, err := e.db.GetProcessNode(task.ProcessNodeID)
	if err != nil || node == nil {
		return nil, false, fmt.Errorf("node %s: read process node %d: %w", task.NodeName, task.ProcessNodeID, err)
	}
	to, cerr := e.db.GetStyleNodeClaimByNode(toStyle, node.CoreNodeName)
	produce := cerr == nil && to != nil && to.Role == protocol.ClaimRoleProduce
	var lifts []int64
	for _, id := range []*int64{task.OldMaterialReleaseOrderID, task.NextMaterialOrderID} {
		if id == nil {
			continue
		}
		order, err := e.db.GetOrder(*id)
		if err != nil {
			return nil, false, fmt.Errorf("node %s: read order %d: %w", task.NodeName, *id, err)
		}
		lifted, err := e.liftsCartAt(act, order, node)
		if err != nil {
			return nil, false, fmt.Errorf("node %s: order %d: read its steps: %w", task.NodeName, *id, err)
		}
		if lifted {
			lifts = append(lifts, *id)
		}
	}
	return lifts, produce, nil
}

// liftsCartAt is the changeover's lift, asked of one leg: whether the release
// it is at or heading to lifts the cart standing on node (lineRelease). A leg
// with two station waits answers for each: a one-robot part change held for
// the tooling lifts at its READY, and its Tooling done lifts nothing. Steps
// decide the lift, never the pointer a leg is under or the mode. Its readers
// are the count (changeoverCountFacts) and the offer (offerFacts).
// PIN: TestChangeoverLift_EachModesLifterIsToldFromItsSteps
// PIN: TestReleaseMatrix (the held part change's cells)
func (e *Engine) liftsCartAt(act *releaseAct, order *storeorders.Order, node *processes.Node) (bool, error) {
	lifts, _, err := e.lineRelease(act, order, node)
	return lifts, err
}

// lineRelease is what the release a leg is at or heading to (release.PointOf's
// ordinal, as the trunk locates it) does at node: whether it lifts the cart
// standing there (release.Facts.LiftsAt), and whether it sets a bin down there
// and leaves it (SetsDownAt). Steps that cannot be read are an error; an
// intent that cannot be read is none, as takeOrder reads it.
func (e *Engine) lineRelease(act *releaseAct, order *storeorders.Order, node *processes.Node) (lifts, setsDown bool, err error) {
	lf := e.legFactsOf(act, order)
	if err := errors.Join(lf.readErr, lf.undecodable); err != nil {
		return false, false, err
	}
	in, _ := release.DecodeIntent(order.ReleaseIntent)
	at := release.PointOf(order.Status, order.StationWait, order.WaitKind, in, lf.facts.Purposes)
	return lf.facts.LiftsAt(at.Ordinal, node.CoreNodeName), lf.facts.SetsDownAt(at.Ordinal, node.CoreNodeName), nil
}

// offerFacts is what the door decides a leg's offer from (release.OfferFor,
// in PlanLeg's G9 and count check): the seat's facts against the claim the
// release resets against, NeedKind's (service.OfferClaimAt, the view's too),
// then the changeover task that names the leg, and for a changeover's leg
// only, what its release does at the line. A steady release's offer reads
// neither, so its steps are not read here. A claim, task or steps that cannot
// be read are an error, and PlanLeg refuses on it under G4.
// PIN: TestReleaseMatrix
// PIN: TestPlanGolden
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func (e *Engine) offerFacts(act *releaseAct, ll *legLoad) (release.OfferFacts, error) {
	if !ll.snap.Loaded.Has(release.NeedKind) {
		return release.OfferFacts{}, fmt.Errorf("order %d: its offer read before its claim", ll.order.ID)
	}
	if ll.claimErr != nil {
		return release.OfferFacts{}, ll.claimErr
	}
	f := service.SeatOfferFacts(ll.toClaim, ll.runtime)
	co, err := e.changeoverLeg(ll)
	if err != nil || !co {
		return f, err
	}
	f.Changeover = true
	if f.Lifts, f.SetsDown, err = e.lineRelease(act, ll.order, ll.node); err != nil {
		return f, fmt.Errorf("order %d: read its steps: %w", ll.order.ID, err)
	}
	return f, nil
}

// changeoverLeg is the offer's changeover fact (offerFacts): an active
// changeover's task names the order, under either pointer, in any situation
// but unchanged. A task that cannot be read is returned as an error.
func (e *Engine) changeoverLeg(ll *legLoad) (bool, error) {
	task, state, err := e.db.FindChangeoverNodeTaskByOrderID(ll.order.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("order %d: read its changeover task: %w", ll.order.ID, err)
	}
	return !state.IsTerminal() && task.Situation != string(SituationUnchanged), nil
}

// ── Door 3's load ─────────────────────────────────────────────────────────

// materialLoad is the Material page's load.
type materialLoad struct {
	snap    release.Material
	nodeID  int64
	node    *processes.Node
	runtime *processes.RuntimeState
	claim   *processes.NodeClaim
}

func (e *Engine) loadMaterial(act *releaseAct, ml *materialLoad, need release.Need) {
	s := &ml.snap
	switch need {
	case release.NeedActive:
		node, runtime, claim, err := loadActiveNode(e.db, ml.nodeID)
		if err != nil {
			s.LoadErr = err
			break
		}
		ml.node, ml.runtime = node, runtime
		s.NodeName = node.Name
		ml.claim = claim
		if claim != nil {
			s.ClaimResolved, s.OutboundDest = true, claim.OutboundDestination
		}
	case release.NeedCurtain:
		// THE BIN DICTATES: this door lifts the bin the claim filled, so the
		// claim's own flag decides - no claim (nothing to lift against) means
		// no requirement, exactly as the leg path reads it.
		if ml.claim == nil || !ml.claim.CurtainRequired {
			s.Curtain = nil
		} else {
			s.Curtain = e.curtainForNode(act, ml.claim.CoreNodeName)
		}
	case release.NeedInFlight:
		if ml.runtime == nil || ml.runtime.ActiveOrderID == nil {
			break
		}
		prior, err := e.db.GetOrder(*ml.runtime.ActiveOrderID)
		if err != nil {
			s.InFlightErr = err
			break
		}
		s.InFlightOrder, s.InFlightStatus = prior.ID, prior.Status
		s.InFlight = prior.OrderType == orders.TypeMove && prior.SourceNode == ml.claim.CoreNodeName && !orders.IsTerminal(prior.Status)
	}
	s.Loaded |= need
}

// loadWaitsOnCore is the core node name of process node nodeID when it is a
// position of an open changeover still waiting (changingTask's task in
// NodeTaskWaiting) while a changeover act naming it is out (actOutAt), the
// station's RELEASE window (StationService.waitsOnCore); "" otherwise or when
// the node cannot be read (the door's own reads say what is wrong with it).
// PIN: TestChangeoverStart_ARefusedActOffersTheStagedRobotsReleaseAgain
func (e *Engine) loadWaitsOnCore(nodeID int64) string {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil || !e.actOutAt(node.CoreNodeName) {
		return ""
	}
	if task, _ := e.changingTask(node); task == nil || task.State != domain.NodeTaskWaiting {
		return ""
	}
	return node.CoreNodeName
}

// loadOrderWaitsOnCore is loadWaitsOnCore for the process node of order
// orderID, "" when it has none or cannot be read.
func (e *Engine) loadOrderWaitsOnCore(orderID int64) string {
	o, err := e.db.GetOrder(orderID)
	if err != nil || o == nil || o.ProcessNodeID == nil {
		return ""
	}
	return e.loadWaitsOnCore(*o.ProcessNodeID)
}
