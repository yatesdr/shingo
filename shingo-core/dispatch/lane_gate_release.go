package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The lane-gate release evaluator: Core releasing robots that dwell at a
// group's waiting spots. A pass is a group's (EvaluateGroupReleases), its
// waiters taken in DemandRank.Precedes order. A store's drop is asked of the
// one chooser (plan.Planner.ChooseDrop) with every lane whose admission refused
// it set aside, until a lane admits it or none is left; a retrieve's pickup is
// re-bound to where its bin sits. The tail goes out through
// appendSegmentAndAdvance. A candidate is evaluated against a freshly read
// view, since a release mid-pass takes a slot and a lane's occupancy. The gate
// as a whole: docs/lanes.md, "The gate — where an order waits".

// laneGateRetryQueueThreshold is how many consecutive append failures on one
// order are tolerated before the wait becomes operator-visible. Below it a
// failure is a transient fleet blip and the next firing retries silently; at it,
// the order carries a structured queue code so the floor can see a robot is
// holding at a gate for a fleet reason rather than a traffic one.
const laneGateRetryQueueThreshold = 3

// laneGateSerializer serializes evaluator passes per group key (the valve and
// the pass take the same key). The event bus dispatches on the emitting
// goroutine, so two emitters can run a pass for one group at once, and two
// passes over one staged set would append the same tail; SEER rejects a
// duplicate blockId. In-process rather than a Postgres advisory lock: Core is
// one process, and a database lock would be held across the RDS append. The
// durable half of the guard is the reload-and-recheck inside the critical
// section (releaseStoreCandidate).
type laneGateSerializer struct {
	mu    lockcheck.Mutex[lockorder.LaneGateMap]
	locks map[int64]*lockcheck.Mutex[lockorder.LaneGate]
}

func newLaneGateSerializer() *laneGateSerializer {
	return &laneGateSerializer{locks: make(map[int64]*lockcheck.Mutex[lockorder.LaneGate])}
}

// lock takes the per-lane mutex and returns its release func.
func (s *laneGateSerializer) lock(laneID int64) func() {
	s.mu.Lock()
	m, ok := s.locks[laneID]
	if !ok {
		m = &lockcheck.Mutex[lockorder.LaneGate]{}
		s.locks[laneID] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// RedriveHeldCompoundLegs re-drives every compound parent holding a pending leg
// in this lane, on the same lane-clearing events as EvaluateLaneReleases. A
// separate pass because the population differs: the evaluator's candidates are
// gate-staged orders with a vendor order, released by appending a tail; a held
// leg is `pending` and released by dispatching it. Level-triggered, so a
// duplicate firing is a no-op (AdvanceCompoundOrder re-reads and re-admits) and
// a dropped one costs latency. No per-lane mutex: the status CAS claims the
// child and the occupancy row claims the lane.
func (d *Dispatcher) RedriveHeldCompoundLegs(laneID int64) {
	d.redriveHeldCompoundLegs(laneID)
}

// redriveHeldCompoundLegs is RedriveHeldCompoundLegs reporting the compounds
// this call advanced, for the floor: a parent whose advance handed a leg to the
// fleet, not every parent it tried (a lost dispatch CAS is another caller's
// dispatch).
// PIN: TestF2Pin_TheFloorRecordsACompoundItAdvancedNotOneItTried
func (d *Dispatcher) redriveHeldCompoundLegs(laneID int64) []int64 {
	parents, err := d.db.ListHeldLegParentsInLane(laneID)
	if err != nil {
		log.Printf("lanegate: list held legs in lane %d: %v", laneID, err)
		return nil
	}
	var advanced []int64
	for _, parentID := range parents {
		dispatched := false
		if err := d.advanceCompound(parentID, &dispatched); err != nil {
			log.Printf("lanegate: re-drive compound %d after lane %d cleared: %v", parentID, laneID, err)
		}
		if dispatched {
			advanced = append(advanced, parentID)
		}
	}
	return advanced
}

// EvaluateLaneReleases runs one release pass over the group the lane stands
// in. EvaluateGroupReleases is the same pass for a caller holding the group.
// Idempotent and level-triggered: it derives everything from live state, so a
// firing with nothing to do is a no-op and a dropped event costs latency.
//
// It does not consult the lane's mark: a robot already dwelling when a mark is
// cleared is unsealed at the fleet and only Core can append its tail, so the
// candidate set is derived from durable order state (gate-staged, a lane wait in
// this group). An idle lane costs one ActiveGateCandidates query per event.
func (d *Dispatcher) EvaluateLaneReleases(laneID int64) {
	d.evaluateLaneReleases(laneID)
}

// evaluateLaneReleases is EvaluateLaneReleases reporting the orders this call
// released. The floor reads it to record only what its own call changed.
func (d *Dispatcher) evaluateLaneReleases(laneID int64) []int64 {
	lane, err := d.db.GetNode(laneID)
	if err != nil || lane == nil || lane.ParentID == nil {
		return nil
	}
	return d.evaluateGroupReleases(*lane.ParentID)
}

// EvaluateGroupReleases runs one release pass over a node group's waiters: every
// gate-staged order waiting at one of the group's lanes (a waiter is keyed by
// its group, not its lane).
func (d *Dispatcher) EvaluateGroupReleases(groupID int64) {
	d.evaluateGroupReleases(groupID)
}

// evaluateGroupReleases is EvaluateGroupReleases reporting the orders this call
// released, the groups its appends left orders waiting at included.
func (d *Dispatcher) evaluateGroupReleases(groupID int64) []int64 {
	if groupID == 0 {
		return nil
	}
	// The pass runs under the group's mutex and the heal after it: a dig's
	// birth dispatches, emits, and the bus calls back into this evaluator on
	// this goroutine for this group, and the mutex is not reentrant. Outside
	// it the nested pass finds the dig lock held and returns.
	res := d.evaluateGroupReleasesPass(groupID)
	// The dwell's exit wakes outside the mutex too, through
	// RedriveHeldCompoundLegs: what queues behind a dwelling dig leg is its own
	// `pending` siblings, which the evaluator cannot see.
	for _, laneID := range res.freed {
		// FLIP 2 RIDES THE SAME DEFERRAL. A released dweller driving out of the dug
		// lane can be the last thing that dig had in it, and the claim should go with
		// it — but releasing a lane wakes it, and waking it from inside the pass is
		// the self-deadlock above. Same split, same reason.
		d.maybeReleaseDigOnLastBlockerOut(laneID)
		d.RedriveHeldCompoundLegs(laneID)
	}
	if res.digWanted {
		d.summonOwnDigs(res.digLane, res.acceptance)
	}
	// And the lanes an append left an order waiting at: a robot sent on to its
	// next wait is that wait's group's waiter now, and its event already
	// happened. Evaluated once per group.
	done := map[int64]bool{}
	released := res.released
	for _, laneID := range res.next {
		g := d.groupOfLane(laneID)
		if g == 0 || done[g] {
			continue
		}
		done[g] = true
		released = append(released, d.evaluateGroupReleases(g)...)
	}
	return released
}

// groupOfLane is the group a lane stands in, or 0.
func (d *Dispatcher) groupOfLane(laneID int64) int64 {
	lane, err := d.db.GetNode(laneID)
	if err != nil || lane == nil || lane.ParentID == nil {
		return 0
	}
	return *lane.ParentID
}

// groupPass is what one group pass decided that has to happen after its mutex:
// the one heal (and the lane it digs), the lanes a dweller drove out of, the
// lanes an append left an order waiting at, and the orders it released.
type groupPass struct {
	acceptance acceptanceRequest
	digLane    *nodes.Node
	digWanted  bool
	freed      []int64
	next       []int64
	released   []int64
}

// evaluateGroupReleasesPass is the pass proper: everything under the group's
// mutex. One heal per pass: a dig is a fact about the lane, so one excavation
// frees every store walled behind it. The mutex is the group's because one
// group's waiters compete for one group's room; the cost is that the RDS
// append runs under it, so a large group's lanes serialize behind one append.
func (d *Dispatcher) evaluateGroupReleasesPass(groupID int64) groupPass {
	unlock := d.laneGates.lock(groupID)
	defer unlock()

	var out groupPass
	candidates, lanes, err := d.gateStagedForGroup(groupID)
	if err != nil {
		log.Printf("lane gate: list staged orders for group %d: %v", groupID, err)
		return out
	}
	if len(candidates) == 0 {
		return out
	}

	// The one comparator: DemandRank.Precedes (priority, oldest, id), the
	// scan's own order. Tier 1 and Tier 2 stay lane facts, asked after the
	// choice as refusals that send a store to the group's next lane.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].rank.Precedes(candidates[j].rank)
	})

	var group *nodes.Node // read once, on the first store candidate that needs it
	groupNode := func() *nodes.Node {
		if group == nil {
			if g, gErr := d.db.GetNode(groupID); gErr == nil {
				group = g
			}
		}
		return group
	}
	// The pass asks the chooser through one read of the group
	// (store.GroupPassReads): read once, every later waiter answered from it.
	var reads *store.GroupPassReads

	// The heal's prompt: a dig is summoned only for bins physically in the
	// corridor nobody live is coming for (acceptanceDigNeeded). A store asks
	// only when its group offered it no lane; a retrieve on any refusal. Not
	// for a candidate Core could not judge: digging on no evidence is not
	// failing closed.
	propose := func(c gateCandidate, lane *nodes.Node, cause QueueCause) {
		if out.digWanted || cause == "" {
			return // one dig per pass; and an admitted candidate never reaches here
		}
		// One summon at a time per dweller: the summon runs after this pass
		// releases the lock, so a second pass could decide the same one. The
		// claim is taken here, under the lock; summonOwnDigs gives it back.
		if d.summonInFlight(c.order.ID) {
			d.dbg("lane gate: order %d already has a dig being summoned for it — not deciding it twice",
				c.order.ID)
			return
		}
		if req, ok := d.acceptanceDigNeeded(lane, c); ok && d.beginSummon(req.order.ID) {
			out.acceptance, out.digLane, out.digWanted = req, lane, true
		}
	}
	released := 0
	for _, c := range candidates {
		// Nothing is appended mid-excavation: a candidate with an open dig
		// chapter stands at its mark while its own children work the lane
		// (lock, dig chapter, append). Its releaser is the chapter closing, and
		// it is kept out of every other proposal on this pass.
		if d.hasOpenDigChapter(c.order.ID) {
			d.dbg("lane gate: order %d is digging %s open with its own children — not released, and "+
				"not a candidate for anything else, until its chapter closes", c.order.ID, c.lane.Name)
			continue
		}
		if c.dwell {
			freedD, next := d.releaseDweller(c, c.lane)
			if freedD {
				released++
				out.freed = append(out.freed, c.lane.ID)
				out.released = append(out.released, c.order.ID)
			}
			// The dweller's tail may enter a marked lane: its wait there is that
			// group's event, evaluated after this group's mutex.
			if next != 0 {
				out.next = append(out.next, next)
			}
			continue
		}
		var (
			in, failed bool
			next       int64
		)
		if c.retrieve {
			in, next, failed = d.releaseRetrieveCandidate(c, propose)
		} else {
			g := groupNode()
			if g == nil {
				continue
			}
			if reads == nil {
				reads = d.db.GroupPassReads(groupID)
			}
			in, next, failed = d.releaseStoreCandidate(c, g, lanes, propose, 0, reads, "lane gate release")
		}
		// An append that left the order at another wait is that wait's group's
		// event, evaluated after the unlock.
		if next != 0 {
			out.next = append(out.next, next)
		}
		if failed || !in {
			continue
		}
		released++
		out.released = append(out.released, c.order.ID)
	}

	if released > 0 {
		log.Printf("lane gate: released %d order(s) into group %d", released, groupID)
	}
	return out
}

// releaseRetrieveCandidate is a gate-staged RETRIEVE's turn in its group's pass:
// its lane is the lane its bin stands in, which no choice changes, so it asks
// its own lane's admission and nothing else — the per-lane evaluator's arm.
func (d *Dispatcher) releaseRetrieveCandidate(c gateCandidate,
	propose func(gateCandidate, *nodes.Node, QueueCause)) (in bool, next int64, failed bool) {
	v, cErr := d.gateEntryVerdict(c.lane, c.order, c.node, true)
	if cErr != nil {
		// The cause goes on the row (CauseAdmissionError): a robot dwelling
		// because Core could not read the lane must not read like one nobody
		// evaluated. It stays a candidate.
		log.Printf("lane gate: classifier error for order %d on lane %s: %v", c.order.ID, c.lane.Name, cErr)
		d.setQueueReason(c.order, protocol.QueueWaitingForSlot, CauseAdmissionError,
			QueueParams{Lane: c.lane.Name})
		return false, 0, false
	}
	if !v.Admitted() {
		// STAYS A CANDIDATE, AND IT SAYS WHY ON THE ROW: the same code and cause
		// vocabulary as the pre-dispatch park, so a lane-occupied wait reads the
		// same whether the robot is parked before dispatch or at a mark.
		d.recordLaneWait(c.order, c.lane, v)
		d.dbg("lane gate: order %d still held at %s (%s)", c.order.ID, c.lane.Name, v.Cause())
		propose(c, c.lane, v.Cause())
		return false, 0, false
	}
	in, next, failed = d.releaseAdmittedCandidate(c, c.lane)
	if failed {
		// A FAILED RELEASE IS NOT A WALL — the classifier admitted it — but the
		// physics is still the question, so it is still a prompt.
		propose(c, c.lane, CauseGateReleaseFailed)
	}
	return in, next, failed
}

// wakeLanesOfSlots evaluates the group of each slot an order just stopped
// holding: a hold dropped changes the group's room. A never-dispatched deeper
// store walls a lane only through its slot row (stillComingToLane), so giving
// the row up ends the wall as placing would, and nothing else wakes the group.
// Never under a gate mutex: both callers run in the scanner's acquisition.
// One pass per group.
func (d *Dispatcher) wakeLanesOfSlots(nodeIDs ...int64) {
	woken := map[int64]bool{}
	for _, id := range nodeIDs {
		g := d.groupOfNode(id)
		if g == 0 || woken[g] {
			continue
		}
		woken[g] = true
		d.EvaluateGroupReleases(g)
	}
}

// errOwnDigNotACandidate: the order whose own dig just closed is not a gate
// candidate at the lane it waits for, so there is nothing to release it as.
var errOwnDigNotACandidate = errors.New("not a gate candidate at its lane")

// releaseAfterOwnDig is the own-dig resume's release: the robot that summoned
// the dig stands at its mark, and its tail goes out through the gate's own
// release (a store's drop chosen by releaseStoreCandidate, a retrieve's pickup
// re-bound by releaseGatedRetrieve). The dig having opened its lane is that
// lane's admission. nil when it went in; ErrAppendNotOwed when another pass
// appended it; errOwnDigNotACandidate when the evaluator cannot see it; any
// other error is a failed release whose cause is already on the row.
func (d *Dispatcher) releaseAfterOwnDig(order *orders.Order) error {
	fresh, err := d.db.GetOrder(order.ID)
	if err != nil || fresh == nil {
		return fmt.Errorf("own-dig release: reload order %d: %v", order.ID, err)
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(fresh.StepsJSON), &steps); err != nil {
		return fmt.Errorf("own-dig release: parse steps for order %d: %w", order.ID, err)
	}
	w, ok := waitAt(steps, fresh.WaitIndex)
	if !ok || w.WaitKind != WaitKindLane {
		return fmt.Errorf("%w: order %d waits at no lane", errOwnDigNotACandidate, order.ID)
	}
	groupID := w.WaitGroup
	if groupID == 0 {
		groupID = d.groupOfLane(w.WaitLane)
	}
	cands, lanes, err := d.gateStagedForGroup(groupID)
	if err != nil {
		return fmt.Errorf("own-dig release: candidates at group %d: %w", groupID, err)
	}
	for _, c := range cands {
		if c.order.ID != order.ID {
			continue
		}
		var in, failed bool
		if c.retrieve {
			in, _, failed = d.releaseAdmittedCandidate(c, c.lane)
		} else {
			group, gErr := d.db.GetNode(groupID)
			if gErr != nil || group == nil {
				return fmt.Errorf("own-dig release: group %d for order %d: %v", groupID, order.ID, gErr)
			}
			in, _, failed = d.releaseStoreCandidate(c, group, lanes, nil, c.lane.ID, nil, "lane gate release")
		}
		switch {
		case in:
			return nil
		case failed:
			return fmt.Errorf("own-dig release: order %d was not released from lane %s", order.ID, c.lane.Name)
		}
		return ErrAppendNotOwed
	}
	return fmt.Errorf("%w: order %d at lane %d", errOwnDigNotACandidate, order.ID, w.WaitLane)
}

// releaseAdmittedCandidate releases c, a retrieve the classifier admitted, into
// lane: its pickup re-bound to where its bin sits now, then the tail. A store's
// release is releaseStoreCandidate's. It returns whether the order went in, the
// lane its append left it waiting at (0 for none), and whether the release
// failed; the pass proposes on a failure.
func (d *Dispatcher) releaseAdmittedCandidate(c gateCandidate, lane *nodes.Node) (in bool, next int64, failed bool) {
	next, rErr := d.releaseGatedRetrieve(c.order, lane, c.entryIndex)
	if errors.Is(rErr, ErrAppendNotOwed) {
		// The leg ended while it waited (or another pass appended it). It owes
		// the lane nothing: no wait is written on it, nothing is proposed, and
		// the next candidate behind it is still asked.
		return false, next, false
	}
	if rErr != nil {
		// The cause goes on the row: this arm runs after the verdict admitted,
		// so the previous cause is already cleared. It stays a candidate, and
		// the next pass retries. Scar: dispatch-gate-release-failed-blank-row
		log.Printf("lane gate: release order %d into lane %s: %v", c.order.ID, lane.Name, rErr)
		d.setGateReleaseFailed(c.order, lane.Name, rErr)
		return false, next, true
	}
	// CLEARED ON ENTRY. The cause described a wait that is over; leaving it
	// would put a stale "waiting for a slot" on a robot that is now driving,
	// which is the same lie as the blank was, told the other way round.
	d.setQueueReason(c.order, "", "", QueueParams{})
	return true, next, false
}

// gateCandidate is one gate-staged order with what the ordering and the
// classifier need.
type gateCandidate struct {
	order *orders.Order
	// node is the LANE-RELEVANT node: the slot the order's next step works —
	// its dropoff target for a store, its pickup slot for a retrieve. It was
	// called `dest` when two queries produced it and the retrieve query had to
	// explain that it carried the source there instead. For a gated group drop it
	// is the pencil: the slot its paper sits on, which the release re-chooses.
	node *nodes.Node
	// lane is the lane the wait names (WaitLane): the retrieve's lane, the
	// dweller's, the pencilled lane of a store.
	lane *nodes.Node
	// rank is the demand the order presents: the group pass's one comparator
	// (DemandRank.Precedes).
	rank orders.DemandRank
	// retrieve is the direction, read off the plan (a pickup after the wait)
	// rather than inferred from which query found the order.
	retrieve bool
	// dwell marks the OUTBOUND candidate: a dig leg standing INSIDE this lane
	// holding a blocker, waiting for Core to choose where it goes. It gates an
	// APPEND rather than an entry, so it takes neither of the two release paths
	// below and asks none of the entry questions — the robot is already in.
	//
	// Mutually exclusive with `retrieve` by construction: the direction walk only
	// runs when there IS a step after the wait, and a dweller is defined by there
	// not being one (waitGatesAnAppend).
	dwell bool
	// entryIndex is the steps_json index of THAT lane-entry step — the same walk
	// that produced `node` and `retrieve` already knew it. The release needs it to
	// patch the step it is actually speaking for: a swap has two dropoffs and a
	// spliced plan two pickups, so "the last dropoff" and "the first pickup" name
	// the wrong leg (see repoint).
	//
	// -1 for a dweller, and nothing reads it: there is no entry step to patch,
	// which is the whole of what makes it a dweller. The release-time resolver
	// APPENDS its step rather than re-binding one.
	entryIndex int
}

// waitingAtLane is the one answer to "is this order waiting at a lane wait
// now", read by everything that releases or counts lane waiters: the lane and
// group evaluators (gateStagedForLane, gateStagedForGroup), the periodic lane
// check (laneWaiters) and stagedAtMarkByLane; DwellerLanesSharingGroupWith,
// which only tests call, reads it too. It returns the order's plan and the
// wait it is parked at.
//
// Gate-staged and not faulted, as before, and one thing more: a dig leg is not
// waiting until it has lifted its blocker (digLegNotYetLifted). Two readers
// with two answers found two different sets, and the event path released a dig
// leg before its lift that the periodic check had learned to leave alone.
func waitingAtLane(c *orders.GateCandidate) ([]resolvedStep, resolvedStep, bool) {
	o := c.Order
	if !IsGateStaged(o) || o.Status == StatusFaulted {
		return nil, resolvedStep{}, false
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(o.StepsJSON), &steps) != nil {
		// IsGateStaged already parsed this and logged; it cannot be true here
		// on an unparseable plan. Defensive only.
		return nil, resolvedStep{}, false
	}
	w, ok := waitAt(steps, o.WaitIndex)
	if !ok || w.WaitKind != WaitKindLane || w.WaitLane == 0 {
		return nil, resolvedStep{}, false
	}
	if digLegNotYetLifted(c, steps) {
		return nil, resolvedStep{}, false
	}
	return steps, w, true
}

// digLegNotYetLifted reports whether c is a dig leg whose blocker is still in
// the slot it is to be lifted from. A dig leg's plan is parked at its lane
// wait from dispatch, but until the lift its robot is driving to the blocker,
// and the lift is that leg's releaser. A lifted blocker has left its slot
// (handlePickupBlockCompleted); the bin's node rides on the candidate row, so
// this reads nothing. A leg with no cart, or a cart on no node, answers false.
func digLegNotYetLifted(c *orders.GateCandidate, steps []resolvedStep) bool {
	o := c.Order
	if o.ParentOrderID == nil || len(o.Carts) == 0 || o.SourceNode == "" {
		return false
	}
	if !waitGatesAnAppend(steps, o.WaitIndex) {
		return false
	}
	return c.BinNode == o.SourceNode
}

// stagedAtMarkOnLane is the set of orders parked at laneID's mark: the rows a
// dig may ignore, because their robots stand outside the corridor. Unlike
// gateStagedForLane it keeps an order whose tail cannot be built: that robot
// stands outside all the same. Faulted orders are excluded, so their rows keep
// refusing. A read error returns nothing, which exempts nobody. One
// ActiveGateCandidates scan per dig-lock decision.
func stagedAtMarkOnLane(db *store.DB, laneID int64) reservations.StagedOutside {
	return stagedAtMarkByLane(db, laneID).On(laneID)
}

// stagedAtMarkByLane answers, for each named lane, which orders stand at its
// group's wait points. A wait point is staging for the node group, not a
// doorway onto the lane its name carries (reservations.StagedOutside), so a
// robot there is exempt on all of that group's lanes. One scan, bucketed; each
// lane is resolved against its own group, so a plan spanning two groups
// exempts no order across the boundary.
func stagedAtMarkByLane(db *store.DB, laneIDs ...int64) reservations.StagedOutsideByLane {
	if len(laneIDs) == 0 {
		return nil
	}
	// groupOfLane, and the reverse index the match actually uses: for each lane
	// asked about, every lane sharing its group. A dweller's wait names SOME lane
	// in the group; the question is whether that lane and the one being dug are
	// siblings.
	siblings := make(map[int64]map[int64]bool, len(laneIDs)) // laneID -> set of lanes in its group
	for _, id := range laneIDs {
		if _, done := siblings[id]; done {
			continue
		}
		lane, err := db.GetNode(id)
		if err != nil || lane == nil || lane.ParentID == nil {
			// Unreadable, or a lane with no group. Exempt nobody for it: a doubt
			// here must refuse the dig, never wave it through.
			siblings[id] = nil
			continue
		}
		kin, kErr := db.ListChildNodes(*lane.ParentID)
		if kErr != nil {
			log.Printf("lane gate: could not list the group of lane %d (%v) — exempting nobody there, "+
				"so a dig-mode acquire is refused on any ordinary row exactly as before", id, kErr)
			siblings[id] = nil
			continue
		}
		set := make(map[int64]bool, len(kin))
		for _, k := range kin {
			set[k.ID] = true
		}
		siblings[id] = set
	}

	active, err := db.ActiveGateCandidates()
	if err != nil {
		log.Printf("lane gate: could not read who is standing at the marks for %v (%v) — exempting "+
			"nobody, so a dig-mode acquire is refused on any ordinary row exactly as before",
			laneIDs, err)
		return nil
	}
	out := reservations.StagedOutsideByLane{}
	for _, c := range active {
		// One spelling of "standing outside": waitingAtLane's, which leaves out
		// a dig leg that has not lifted its blocker; its robot is inside.
		_, w, ok := waitingAtLane(c)
		if !ok {
			continue
		}
		o := c.Order
		for laneID, kin := range siblings {
			if kin == nil || !kin[w.WaitLane] {
				continue // staged in a different group, or this lane is unreadable
			}
			set := out[laneID]
			if set == nil {
				set = reservations.StagedOutside{}
				out[laneID] = set
			}
			set[o.ID] = true
		}
	}
	return out
}

// gateStagedForLane returns every order dwelling at this lane's gate, keyed on
// the wait step (WaitKind/WaitLane, stamped when the wait is minted), not on an
// endpoint column, so an order whose lane entry is interior to its plan is
// seen. Direction comes from the first actionable step after the wait: a pickup
// is a retrieve, a dropoff a store. Faulted orders are excluded: appending to
// one would race its recovery (complex_release.go refuses the same).
func (d *Dispatcher) gateStagedForLane(lane *nodes.Node) ([]gateCandidate, error) {
	active, err := d.db.ActiveGateCandidates()
	if err != nil {
		return nil, err
	}
	var out []gateCandidate
	for _, c := range active {
		steps, w, ok := waitingAtLane(c)
		if !ok || w.WaitLane != lane.ID {
			continue // not waiting at a lane yet, or at somebody else's
		}
		cand, ok, cErr := d.gateCandidateAt(c, steps, w, lane)
		if cErr != nil {
			return nil, cErr
		}
		if ok {
			out = append(out, cand)
		}
	}
	return out, nil
}

// gateCandidateAt builds one waiter's candidate against the lane its wait names:
// the per-lane derivation's body, shared with the group's (gateStagedForGroup)
// so the two cannot disagree about who is releasable. ok=false drops a waiter
// whose tail cannot be built, loudly.
func (d *Dispatcher) gateCandidateAt(c *orders.GateCandidate, steps []resolvedStep, w resolvedStep,
	lane *nodes.Node) (gateCandidate, bool, error) {
	o := c.Order
	entry, entryIdx, isRetrieve, ok := laneEntryAfterWait(steps, o.WaitIndex)
	if !ok {
		// A lane wait with nothing actionable after it is a dig leg dwelling in
		// the lane it digs: its tail is appended by the release-time resolver.
		// Any other wait not followed by its entry is a mis-splice, reported.
		if !waitGatesAnAppend(steps, o.WaitIndex) {
			log.Printf("lane gate: order %d is parked at a wait for lane %s with no actionable step "+
				"after it and no destination to choose — its tail cannot be built", o.ID, lane.Name)
			return gateCandidate{}, false, nil
		}
		// The node the dweller stands in, the wait's own; resolving it asserts
		// the dweller is inside the lane its wait names.
		at, aErr := d.db.GetNodeByDotName(w.Node)
		if aErr != nil || at == nil {
			log.Printf("lane gate: dwelling leg %d waits at %q, which does not resolve: %v",
				o.ID, w.Node, aErr)
			return gateCandidate{}, false, nil
		}
		if at.ParentID == nil || *at.ParentID != lane.ID {
			log.Printf("lane gate: dwelling leg %d names lane %s but stands at %q (parent %q) — "+
				"mis-spliced plan, refusing to release it here", o.ID, lane.Name, w.Node, at.ParentName)
			return gateCandidate{}, false, nil
		}
		return gateCandidate{order: o, node: at, lane: lane, rank: c.Rank, dwell: true, entryIndex: -1}, true, nil
	}
	node, nErr := d.db.GetNodeByDotName(entry.Node)
	if nErr != nil || node == nil {
		log.Printf("lane gate: order %d's lane entry %q does not resolve: %v", o.ID, entry.Node, nErr)
		return gateCandidate{}, false, nil
	}
	// The wait says which lane owns it; this checks the PLAN agrees. A
	// disagreement is a mis-spliced plan, and it is loud rather than skipped
	// quietly, because the order would otherwise dwell with no diagnosis. A lane
	// slot's lane is its parent, read off the row already in hand.
	if node.ParentID == nil || *node.ParentID != lane.ID {
		log.Printf("lane gate: order %d waits for lane %s but its next step %q is in %q — "+
			"mis-spliced plan, refusing to release it here", o.ID, lane.Name, entry.Node, node.ParentName)
		return gateCandidate{}, false, nil
	}
	return gateCandidate{order: o, node: node, lane: lane, rank: c.Rank, retrieve: isRetrieve, entryIndex: entryIdx},
		true, nil
}

// gateEntryVerdict is the one question asked before a gate-staged order is let
// into its lane: at the valve's check at create time and on every evaluator
// pass. A retrieve asks the physical questions only (laneGateRetrieveCause):
// retrieves free each other rather than wall. A store asks the physical
// questions, then the ordering tiers (laneEntryCause): a lane that is open can
// still be one this order should not enter before a deeper cross-origin store
// places. skipsForGatedStoreEntry skips nothing, so a partner released earlier
// in the pass is seen through its occupancy row.
func (d *Dispatcher) gateEntryVerdict(lane *nodes.Node, order *orders.Order, entry *nodes.Node, isRetrieve bool) (GateVerdict, error) {
	if isRetrieve {
		return d.laneGateRetrieveCause(entry, order)
	}
	v, err := d.admit(admissionSituation{
		order:    order,
		destNode: entry,
		skip:     skipsForGatedStoreEntry,
	})
	if err != nil || !v.Admitted() {
		return v, err
	}
	return d.laneEntryCause(lane, order, entry)
}

// laneEntryAfterWait returns the first actionable step after the wait at
// waitIndex, and whether it is a PICKUP (the retrieve direction).
//
// It is the same enumeration waitAt and splitSegment use — every ActionWait
// counts, bare or not — walked one step further to the work the wait is gating.
// It also returns the entry step's INDEX into the full step list. That index is
// the key to order_bins.step_index, which is how the gate finds out WHICH BIN the
// entry is for on an order that has several — the walk already computed it and
// used to throw it away, and a second walk to recover it would be two spellings
// of one traversal.
func laneEntryAfterWait(steps []resolvedStep, waitIndex int) (resolvedStep, int, bool, bool) {
	seen, start := 0, -1
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if seen == waitIndex {
			start = i + 1
			break
		}
		seen++
	}
	if start < 0 {
		return resolvedStep{}, -1, false, false
	}
	for off, s := range steps[start:] {
		switch s.Action {
		case protocol.ActionPickup:
			return s, start + off, true, true
		case protocol.ActionDropoff:
			return s, start + off, false, true
		}
	}
	return resolvedStep{}, -1, false, false
}

// laneGateRetrieveCause is the outbound mirror of laneEntryCause: admission at
// the source end, skipping nothing. A dwelling retrieve is held while a foreign
// dig holds the lane, a robot is inside, or the bin it wants is buried, judged
// at the slot the bin sits in now (pickupSlotNow), since a dig can move it
// while the order dwells. No depth ordering: a retrieve removes a bin, and the
// mouth (admitMouth) serializes same-mode sharers. It cannot block itself: its
// own occupancy row is taken when its tail is appended, after this verdict.
func (d *Dispatcher) laneGateRetrieveCause(sourceNode *nodes.Node, order *orders.Order) (GateVerdict, error) {
	return d.admit(admissionSituation{
		order:      order,
		sourceNode: sourceNode,
	})
}

// pickupSlotNow answers which slot this retrieve's wanted bin sits in now, for
// the classifier's burial bound and the release-time rebind; moved reports
// whether it differs from the slot the order names. It reads; rebindGatedPickup
// is the only writer of the answer. Resolution is by cart, the thing the order
// is owed; an order whose entry step names no cart of its own falls back to its
// source node. A bin that has left the lane is ErrPickupNotInLane, a refusal:
// there is no slot here to bind to.
func (d *Dispatcher) pickupSlotNow(order *orders.Order, lane *nodes.Node) (slot *nodes.Node, moved bool, err error) {
	named, err := d.db.GetNodeByDotName(order.SourceNode)
	if err != nil {
		return nil, false, err
	}

	// WHICH CART, ASKED PER STEP: the row of the step the order's lane entry
	// is for (wantedBin). A swap parked at a lane's mark to fetch a FRESH cart
	// is asked about that cart, not the one at the machine. See binForStep.
	want := wantedBin(order)
	if !want.known {
		if named == nil {
			return nil, false, fmt.Errorf("pickup slot: source node %q not found", order.SourceNode)
		}
		return named, false, nil
	}

	bin, err := d.db.GetBin(want.binID)
	if err != nil {
		return nil, false, err
	}
	if bin == nil || bin.NodeID == nil {
		return nil, false, fmt.Errorf("pickup slot: bin %d for order %d is gone or has no node",
			want.binID, order.ID)
	}
	if named != nil && *bin.NodeID == named.ID {
		return named, false, nil // the common case: nothing moved, nothing to write
	}
	at, err := d.db.GetNode(*bin.NodeID)
	if err != nil {
		return nil, false, err
	}
	if at == nil || at.ParentID == nil || *at.ParentID != lane.ID {
		// A DEFINITE ANSWER, NOT AN UNREADABLE ONE — hence the sentinel. The bin
		// is somewhere and it is not here; that is a fact the caller can refuse
		// on, with a cause and a releaser. Returning it as a bare error made it
		// indistinguishable from a failed read, so the gate treated a knowable
		// "no" as "I could not tell" and wedged instead of waiting.
		return nil, false, fmt.Errorf("%w: bin %d for order %d is at %s, outside lane %s",
			ErrPickupNotInLane, want.binID, order.ID, nodeName(at), lane.Name)
	}
	return at, true, nil
}

// releaseGatedRetrieve is the retrieve's release (a store's is releaseStoreCandidate): re-bind the
// pickup against where the bin actually sits NOW, append the [pickup, dropoff]
// tail, and seal. Same double-append guard (re-read + IsGateStaged re-check under
// the per-lane mutex) — wait_index is the witness either way.
//
// The pickup re-bind is the retrieve's reason to bind at release: a dig may have
// moved the wanted bin while this order dwelled at the gate, so the slot the order
// was born wanting is not necessarily the slot the bin occupies when the lane opens.
func (d *Dispatcher) releaseGatedRetrieve(order *orders.Order, lane *nodes.Node, entryIndex int) (int64, error) {
	fresh, err := d.db.GetOrder(order.ID)
	if err != nil || fresh == nil {
		return 0, err
	}
	if !IsGateStaged(fresh) {
		d.dbg("lane gate: retrieve %d no longer gate-staged (wait_index=%d status=%s) — another pass released it",
			fresh.ID, fresh.WaitIndex, fresh.Status)
		return 0, ErrAppendNotOwed
	}

	src, cause, err := d.rebindGatedPickup(fresh, lane, entryIndex)
	if err != nil {
		// The bin moved (a dig relocated it) and its current location is not the lane
		// slot the order holds, or the slot is no longer reachable. Refusing is safe:
		// appending a pickup against a slot the bin left would pick the wrong bin (or
		// none). The order stays staged; the dig/reshuffle machinery updates the bin's
		// location and the next firing re-tries once the lane is consistent.
		d.setQueueReason(fresh, protocol.QueueWaitingForSlot, cause,
			QueueParams{Destination: lane.Name})
		return 0, err
	}

	if err := d.appendGateTail(fresh, "lane gate release (retrieve)"); err != nil {
		if !errors.Is(err, ErrAppendNotOwed) {
			d.noteGateAppendFailure(fresh, lane, err)
		}
		return 0, err
	}
	d.clearGateAppendFailures(fresh.ID)
	d.setQueueReason(fresh, "", "", QueueParams{})
	d.dbg("lane gate: retrieve %d released into lane %s from %s", fresh.ID, lane.Name, src.Name)
	return laneWaitAfterAppend(fresh), nil
}

// rebindGatedPickup re-resolves the order's pickup against where its bin sits
// at the moment of append, through pickupSlotNow, and returns the node the tail
// will pick from: the bin still at the order's slot keeps it (no writes); a bin
// moved within this lane re-points the order; a bin gone or out of the lane is
// an error, and the caller refuses to release.
func (d *Dispatcher) rebindGatedPickup(order *orders.Order, lane *nodes.Node, entryIndex int) (*nodes.Node, QueueCause, error) {
	at, moved, err := d.pickupSlotNow(order, lane)
	if err != nil {
		return nil, causeForGateRebind(err), err
	}
	if !moved {
		// Unchanged. The emptiness check survives for an entry that names no cart
		// of the order's, where pickupSlotNow can only report the slot the order
		// names and cannot tell whether anything is still in it — refusing beats
		// picking nothing.
		bins, bErr := d.db.ListBinsByNode(at.ID)
		if bErr != nil {
			return nil, causeForGateRebind(bErr), bErr
		}
		if len(bins) == 0 {
			return nil, CauseGateRebindUnavailable,
				fmt.Errorf("rebind pickup: source slot %s is empty — the bin moved; refusing to release", at.Name)
		}
		return at, "", nil
	}

	// repoint, not a raw source_node write: it moves the deferred pickup step
	// with the column. The index is this order's lane entry, carried from the
	// candidate walk; a spliced plan has an earlier pickup of another leg.
	was := order.SourceNode
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		err := fmt.Errorf("rebind pickup: order %d's plan does not read", order.ID)
		return nil, causeForGateRebind(err), err
	}
	if entryIndex < 0 || entryIndex >= len(steps) {
		err := fmt.Errorf("rebind pickup: order %d's entry step %d is outside its plan", order.ID, entryIndex)
		return nil, causeForGateRebind(err), err
	}
	// THE RE-PLAN STARTS AFTER THE LANE WAIT THE ROBOT STANDS AT, which is the
	// entry itself on a plain retrieve. A pickup a station wait holds the robot
	// under has that wait between the two, which the fleet does not have yet:
	// it moves with the pickup (moveStepAndItsWait).
	from := entryIndex
	if w := waitPosition(steps, order.WaitIndex); w >= 0 && w < entryIndex {
		from = w + 1
	}
	if _, err := d.repoint(order, steps, stepMove{at: entryIndex, action: protocol.ActionPickup, node: at.Name,
		group: steps[entryIndex].Group}, &spliceFrom{at: from, inside: lane.ID}); err != nil {
		return nil, causeForGateRebind(err), err
	}
	log.Printf("lane gate: retrieve %d re-bound at release %s → %s (lane %s, bin %d)",
		order.ID, was, at.Name, lane.Name, wantedBin(order).binID)
	return at, "", nil
}

func nodeName(n *nodes.Node) string {
	if n == nil {
		return "(unbound)"
	}
	return n.Name
}

// noteGateAppendFailure counts consecutive append failures for an order and
// makes the wait operator-visible once they stop looking transient; below the
// threshold the next firing retries. The counter is in-process and lost on
// restart on purpose: a debounce, not a fact. err is the append's own error,
// so the sentence carries the fleet's refusal when it answered with one.
func (d *Dispatcher) noteGateAppendFailure(order *orders.Order, lane *nodes.Node, err error) {
	d.gateFailMu.Lock()
	d.gateAppendFails[order.ID]++
	n := d.gateAppendFails[order.ID]
	d.gateFailMu.Unlock()
	if n < laneGateRetryQueueThreshold {
		return
	}
	d.setQueueReason(order, protocol.QueueFleetUnavailable, CauseGateAppendFailed,
		QueueParams{Destination: lane.Name, FleetReason: FleetAnswer(err)})
}

// setGateReleaseFailed is the wait a failed gate release is left under. A
// failure the fleet answered is a fleet wait in the fleet's words ("Fleet
// refused: RDS error N: … — retrying"): the slot was found and the robot system
// said no. Anything else (a re-bind with no room, a segment that could not be
// built) keeps the slot sentence. The cause on the row is display only: the
// heal proposal is handed CauseGateReleaseFailed by its caller.
func (d *Dispatcher) setGateReleaseFailed(order *orders.Order, lane string, err error) {
	if ans := FleetAnswer(err); ans != "" {
		d.setQueueReason(order, protocol.QueueFleetUnavailable, CauseGateAppendFailed,
			QueueParams{FleetReason: ans})
		return
	}
	d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseGateReleaseFailed, QueueParams{Lane: lane})
}

func (d *Dispatcher) clearGateAppendFailures(orderID int64) {
	d.gateFailMu.Lock()
	delete(d.gateAppendFails, orderID)
	d.gateFailMu.Unlock()
}

// LaneIDsForGateEvent maps a node the caller just saw change to the lane whose
// gate should be re-evaluated, or 0 when the node is not a lane slot. The engine
// subscribers use it to turn an occupancy event into a lane without knowing
// anything about lane geometry.
func (d *Dispatcher) LaneIDsForGateEvent(nodeID int64) int64 {
	if nodeID == 0 {
		return 0
	}
	lane, err := d.db.LaneForNode(nodeID)
	if err != nil || lane == nil {
		return 0
	}
	return lane.ID
}

// LaneIDForNodeName is LaneIDsForGateEvent for a node addressed by name (block
// locations arrive as vendor strings, not ids). Returns 0 when it is not a lane
// slot.
func (d *Dispatcher) LaneIDForNodeName(name string) int64 {
	if name == "" {
		return 0
	}
	node, err := d.db.GetNodeByDotName(name)
	if err != nil || node == nil {
		return 0
	}
	lane, err := d.db.LaneOf(node)
	if err != nil || lane == nil {
		return 0
	}
	return lane.ID
}

// LaneIDsForOrder returns the lanes an order touches (its source and its
// destination), for the terminal-event triggers: an order that dies holding a
// mouth row frees whichever lane it was working.
func (d *Dispatcher) LaneIDsForOrder(orderID int64) []int64 {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	add := func(id int64) {
		if id != 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	// delivery_node is the order's final destination: the gate's re-bind does
	// not write a swap's interior lane slot there. An interior lane is found
	// through its wait step below.
	for _, name := range []string{order.DeliveryNode, order.SourceNode} {
		add(d.LaneIDForNodeName(name))
	}
	// And every lane the plan names a wait for, which the endpoints do not
	// cover: an order whose lane entry is interior to its plan. The endpoints
	// stay, since the order works them too.
	if order.StepsJSON != "" {
		var steps []resolvedStep
		if uErr := json.Unmarshal([]byte(order.StepsJSON), &steps); uErr == nil {
			for _, s := range steps {
				if s.Action == protocol.ActionWait && s.WaitKind == WaitKindLane {
					add(s.WaitLane)
				}
			}
		}
	}
	return out
}

// NodeIDsForOrder returns the nodes an order was working, for the triggers that
// care about a node freeing rather than a lane clearing: an order inbound to a
// node that dies without arriving frees a slot the capacity gate counted. Its
// source and destination, resolved by name (an unresolvable name contributes
// nothing), and the lanes its plan's waits name (WaitLane): a dweller that
// ends frees the queue of the lane it was parked outside, which may be neither
// endpoint.
func (d *Dispatcher) NodeIDsForOrder(orderID int64) []int64 {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	add := func(id int64) {
		if id == 0 || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	// As in LaneIDsForOrder: the endpoints are the order's first pickup and
	// final drop; an interior lane arrives through its wait step's WaitLane.
	for _, name := range []string{order.DeliveryNode, order.SourceNode} {
		if name == "" {
			continue
		}
		node, nErr := d.db.GetNodeByDotName(name)
		if nErr != nil || node == nil {
			continue
		}
		add(node.ID)
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(order.StepsJSON), &steps) == nil {
		for _, s := range steps {
			if s.Action == protocol.ActionWait && s.WaitKind == WaitKindLane {
				add(s.WaitLane)
			}
		}
	}
	return out
}

// GateKey is one key of the lane gate's event pass (engine/wiring_lane_gate.go):
// the group whose gate it evaluates and the lane whose held legs it redrives
// (0: none).
type GateKey struct {
	Lane, Group int64
}

// GateKeysForOrder is the terminal triggers' keys for orderID: lanes as
// LaneIDsForOrder lists them, each with GroupIDForLane's group, then nodes as
// NodeIDsForOrder lists them, each keyed as GateKeysForNode keys it. The order
// is read once, each end once by its name with its lane (LaneOf), and a wait's
// lane once: the two lists and their keys read the order twice, each end three
// times and its lane twice. Pinned to the keys one at a time:
// TestGateKeysForOrder_AgreesWithTheKeysOneAtATime.
func (d *Dispatcher) GateKeysForOrder(orderID int64) (lanes, nodeKeys []GateKey) {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return nil, nil
	}
	var waitLanes []int64
	var steps []resolvedStep
	if order.StepsJSON != "" && json.Unmarshal([]byte(order.StepsJSON), &steps) == nil {
		for _, s := range steps {
			if s.Action == protocol.ActionWait && s.WaitKind == WaitKindLane {
				waitLanes = append(waitLanes, s.WaitLane)
			}
		}
	}
	r := &orderGateReads{d: d, ends: map[string]gateEnd{}, waits: map[int64]*nodes.Node{}}
	ends := []gateEnd{r.end(order.DeliveryNode), r.end(order.SourceNode)}
	return r.laneKeys(ends, waitLanes), r.nodeKeys(ends, waitLanes)
}

// gateEnd is an order's end as GateKeysForOrder read it: the node by its name
// and the lane it stands in (nil for none, or for a lane that could not be
// read, which LaneIDForNodeName and GateKeysForNode both read as none).
type gateEnd struct{ node, lane *nodes.Node }

// orderGateReads is one GateKeysForOrder's reads: each end once by its name,
// each wait's lane row once. Made per call and dropped with it.
type orderGateReads struct {
	d     *Dispatcher
	ends  map[string]gateEnd
	waits map[int64]*nodes.Node
}

func (r *orderGateReads) end(name string) gateEnd {
	if e, ok := r.ends[name]; ok || name == "" {
		return e
	}
	var e gateEnd
	if n, err := r.d.db.GetNodeByDotName(name); err == nil && n != nil {
		e.node = n
		if l, lErr := r.d.db.LaneOf(n); lErr == nil {
			e.lane = l
		}
	}
	r.ends[name] = e
	return e
}

func (r *orderGateReads) waitRow(laneID int64) *nodes.Node {
	if n, ok := r.waits[laneID]; ok {
		return n
	}
	n, err := r.d.db.GetNode(laneID)
	if err != nil {
		n = nil
	}
	r.waits[laneID] = n
	return n
}

// laneKeys is LaneIDsForOrder's lanes (the ends', then the waits', each once,
// none for 0), each with GroupIDForLane's group.
func (r *orderGateReads) laneKeys(ends []gateEnd, waitLanes []int64) []GateKey {
	var out []GateKey
	seen := map[int64]bool{}
	for _, e := range ends {
		if e.lane != nil && !seen[e.lane.ID] {
			seen[e.lane.ID] = true
			out = append(out, GateKey{Lane: e.lane.ID, Group: groupIDOf(e.lane)})
		}
	}
	for _, laneID := range waitLanes {
		if laneID == 0 || seen[laneID] {
			continue // a lane already keyed is not read for its group again
		}
		seen[laneID] = true
		k := GateKey{Lane: laneID}
		if row := r.waitRow(laneID); row != nil && row.ParentID != nil {
			k.Group = *row.ParentID
		}
		out = append(out, k)
	}
	return out
}

// nodeKeys is NodeIDsForOrder's nodes (the ends' nodes, then the waits' lanes,
// each id once), each keyed as GateKeysForNode keys it.
func (r *orderGateReads) nodeKeys(ends []gateEnd, waitLanes []int64) []GateKey {
	var out []GateKey
	seen := map[int64]bool{}
	for _, e := range ends {
		if e.node == nil || seen[e.node.ID] {
			continue
		}
		seen[e.node.ID] = true
		k := GateKey{}
		switch {
		case e.lane != nil:
			k = GateKey{Lane: e.lane.ID, Group: groupIDOf(e.lane)}
		case e.node.ParentID != nil:
			k.Group = *e.node.ParentID
		}
		out = append(out, k)
	}
	for _, laneID := range waitLanes {
		if laneID == 0 || seen[laneID] {
			continue
		}
		seen[laneID] = true
		k := GateKey{}
		if row := r.waitRow(laneID); row != nil {
			k.Lane, k.Group = r.d.gateKeysOf(row)
		}
		out = append(out, k)
	}
	return out
}

// EvaluateWaitLaneForStagedOrder re-asks the gate question for the lane an
// order has just parked at: the arrival trigger. The outbound dwell chooses its
// destination when the robot stands ready, so arrival is when there is a
// question to answer; without it an open destination waits for unrelated
// traffic or the floor. An inbound order arriving at a contended mark is
// re-asked too, at one query.
func (d *Dispatcher) EvaluateWaitLaneForStagedOrder(orderID int64) {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return
	}
	if !IsGateStaged(order) {
		return // a station wait, or an order already past its lane wait
	}
	if lane := laneOfGateWait(order); lane != 0 {
		d.EvaluateLaneReleases(lane)
	}
}

// GateStagedCount reports how many orders are dwelling at a lane's wait point,
// for the admin surface's clear-the-mark confirmation. It answers from
// gateStagedForLane, the evaluator's own derivation, so the number shown and
// the set released are one answer. A lane nobody dwells at is zero.
func (d *Dispatcher) GateStagedCount(laneID int64) (int, error) {
	lane, err := d.db.GetNode(laneID)
	if err != nil {
		return 0, err
	}
	if lane == nil {
		return 0, nil
	}
	staged, err := d.gateStagedForLane(lane)
	if err != nil {
		return 0, err
	}
	return len(staged), nil
}

// GroupGateStagedCount is GateStagedCount for a whole node group: the waiting
// spots belong to the group, so clearing them stands down every lane in it,
// and the confirmation counts every dweller in it. The same derivation, summed
// over the group's lanes.
func (d *Dispatcher) GroupGateStagedCount(groupID int64) (int, error) {
	children, err := d.db.ListChildNodes(groupID)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, c := range children {
		if c == nil || c.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		staged, err := d.gateStagedForLane(c)
		if err != nil {
			return 0, err
		}
		total += len(staged)
	}
	return total, nil
}

// releaseDweller resolves where a dwelling dig leg's blocker goes and releases
// it, or records why it is still holding. Reports whether it drove out.
//
// A dweller asks a different question from an entrant -- it is already inside
// the lane -- so it takes neither release path and proposes no heal. That rule
// is why this is a function and not an arm of the entry classifier, and why it
// touches neither the pass's acceptance nor its dig proposal.
func (d *Dispatcher) releaseDweller(c gateCandidate, lane *nodes.Node) (freed bool, next int64) {
	// A dweller is already inside the lane, so it does not go through the
	// entry classifier: what it waits on is where its blocker goes, which the
	// resolver answers and acts on. It proposes no heal: a dig on this lane
	// gives it no slot elsewhere in the group.
	v, next, rErr := d.releaseDwellingDigLeg(c.order, lane)
	switch {
	case errors.Is(rErr, ErrAppendNotOwed):
		// The leg ended while it dwelled; nothing is written on it.
	case rErr != nil:
		log.Printf("lane gate: release dwelling leg %d in lane %s: %v", c.order.ID, lane.Name, rErr)
		d.setGateReleaseFailed(c.order, lane.Name, rErr)
	case !v.Admitted():
		// The lane that has to free, not the one the robot is in: the verdict
		// carries it, so the sentence names it (QueueWaitingForSlot renders
		// Destination, not Lane).
		where := v.Lane()
		if where == "" {
			where = lane.Name
		}
		d.setQueueReason(c.order, protocol.QueueWaitingForSlot, v.Cause(),
			QueueParams{Destination: where})
		d.dbg("lane gate: dwelling leg %d still holding its blocker in %s (%s at %s)",
			c.order.ID, lane.Name, v.Cause(), where)
	default:
		d.setQueueReason(c.order, "", "", QueueParams{})
		freed = true
	}
	return freed, next
}

// laneOfStep is the lane a step's node stands in, or nil when it is not a lane
// slot (or not a Core node, as a wait's map point is not).
func (d *Dispatcher) laneOfStep(name string) (*nodes.Node, error) {
	node, err := d.db.GetNodeByDotName(name)
	if err != nil || node == nil {
		return nil, nil
	}
	return d.db.LaneOf(node)
}

// rebindWaitLane re-points the lane wait the order is parked at, so the wait
// and the entry it gates name one corridor after the release chose a slot in
// another lane of the group. It patches the wait at the order's current
// WaitIndex, not the first lane wait. groupID, when not 0, is written as the
// wait's group (WaitGroup): a release onto a group's flat child names no lane,
// and assertEachWaitGatesItsEntry reads the child against that group.
func (d *Dispatcher) rebindWaitLane(order *orders.Order, laneID, groupID int64) error {
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		return fmt.Errorf("rebind wait lane: parse steps for order %d: %w", order.ID, err)
	}
	seen := 0
	for i := range steps {
		if steps[i].Action != protocol.ActionWait {
			continue
		}
		if seen == order.WaitIndex {
			if steps[i].WaitKind != WaitKindLane {
				return fmt.Errorf("rebind wait lane: order %d is parked at a %q wait, not a lane one",
					order.ID, steps[i].WaitKind)
			}
			steps[i].WaitLane = laneID
			if groupID != 0 {
				steps[i].WaitGroup = groupID
			}
			patched, mErr := json.Marshal(steps)
			if mErr != nil {
				return fmt.Errorf("rebind wait lane: marshal steps for order %d: %w", order.ID, mErr)
			}
			if uErr := d.db.UpdateOrderStepsJSON(order.ID, string(patched)); uErr != nil {
				return fmt.Errorf("rebind wait lane: persist steps for order %d: %w", order.ID, uErr)
			}
			order.StepsJSON = string(patched)
			return nil
		}
		seen++
	}
	return fmt.Errorf("rebind wait lane: order %d has no wait at index %d", order.ID, order.WaitIndex)
}

// recordLaneWait is the one write of a lane refusal on a gate-staged order's
// row: the cause, the lane, and the order it waits behind. The evaluator
// writes it on every refused pass, and the valve when it refuses a create at
// its lane's wait.
func (d *Dispatcher) recordLaneWait(order *orders.Order, lane *nodes.Node, v GateVerdict) {
	d.setQueueReason(order, protocol.QueueWaitingForSlot, v.Cause(),
		QueueParams{Lane: lane.Name, BehindOrderID: v.Blocker()})
}

// laneWaitAfterAppend is the lane an append left order waiting at, or 0. An
// append that advances an order onto a lane wait is that wait's own event:
// nothing else would ask the lane until unrelated traffic, the robot reaching
// the mark, or the floor. It reads the order as the append left it
// (appendSegmentAndAdvance advances wait_index in memory).
func laneWaitAfterAppend(order *orders.Order) int64 {
	if order == nil || !IsGateStaged(order) {
		return 0
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(order.StepsJSON), &steps) != nil {
		return 0
	}
	w, ok := waitAt(steps, order.WaitIndex)
	if !ok || w.WaitKind != WaitKindLane {
		return 0
	}
	return w.WaitLane
}

// evaluateLaneWaitAfterAppend evaluates the lane an append left order waiting
// at, now. For a caller holding no lane's mutex: a caller inside one (the lane
// release, the dwell) defers it through the pass's widened list, and the valve
// after its unlock.
func (d *Dispatcher) evaluateLaneWaitAfterAppend(order *orders.Order) {
	if lane := laneWaitAfterAppend(order); lane != 0 {
		d.EvaluateLaneReleases(lane)
	}
}

// stampBound records the moment the gate bound order's drop to slot, for the
// burial shadow's question "when did the selector last look"; without it a
// re-bound placement is dated by a later, unrelated in_transit row. A failed
// write costs the instrument a date, never the release.
func (d *Dispatcher) stampBound(order *orders.Order, slot *nodes.Node) {
	if err := d.db.StampDestinationBound(order.ID, clock.Now()); err != nil {
		log.Printf("lane gate: order %d bound to %s but the bind moment was not recorded: %v",
			order.ID, slot.Name, err)
	}
}
