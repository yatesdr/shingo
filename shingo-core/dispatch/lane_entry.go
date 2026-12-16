package dispatch

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"shingo/protocol/clock"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// motionlessWitnessBound is how long a never-dispatched witness may sit without
// a status change and still hold a shallower store parked behind it. An order
// queued behind a dead consumer never dispatches or transitions, so without a
// bound it parks an entrant for good. 15 minutes on Core's injected clock (the
// one that stamps order_history, so it scales with sim speed): a park is
// expected to be long, but an order motionless that long is stuck. It releases
// a wedged dweller about 15 minutes late rather than never.
// PIN: TestLaneEntry_MotionlessWitnessStopsBlocking
const motionlessWitnessBound = 15 * time.Minute

// Tiered, depth-ordered lane entry: the ordering classifier. A store is held
// until it is safe to enter deepest first, so a shallower bin is never dropped
// in front of a deeper target. It reads resolved depths and origin labels and
// decides; a held order re-evaluates on the next pass, and a blocker clears
// when its order leaves the active set. The three tiers (same-origin sharers
// together; a deeper cross-origin store first; an active cross-origin group
// first): docs/lanes.md, "The entry tiers".

// laneEntryOrder is the classifier's view of one store targeting a lane: its slot
// depth, its origin key, and whether it belongs to an active same-origin group in
// this lane (a Tier-3 group member).
type laneEntryOrder struct {
	id      int64
	depth   int
	origin  string // canonical origin key; "" = unclassified (treated as unique — never same-origin)
	grouped bool
}

// classifyLaneEntry decides whether `self` may enter now or must park. Pure: every
// liveness fact is already resolved into `others` (the active, not-completed stores
// targeting the SAME lane). Returns a park cause, or "" to admit.
func classifyLaneEntry(self laneEntryOrder, others []laneEntryOrder) QueueCause {
	c, _ := laneEntryRefusal(self, others)
	return c
}

// laneEntryRefusal is classifyLaneEntry with the order the refusal waits behind:
// the deeper store, or the order of the active group, whose own event is this
// order's releaser. 0 when admitted. The classification is this loop alone;
// classifyLaneEntry is its cause.
func laneEntryRefusal(self laneEntryOrder, others []laneEntryOrder) (QueueCause, int64) {
	for _, o := range others {
		if o.id == self.id {
			continue
		}
		if sameOrigin(self.origin, o.origin) {
			continue // Tier 1: same-origin partner — co-dispatch, never gate
		}
		if o.depth > self.depth {
			return CauseLaneDeeperPending, o.id // Tier 2: a deeper cross-origin store is still pending
		}
		if o.grouped {
			return CauseLaneGroupActive, o.id // Tier 3: an active cross-origin group holds the lane
		}
	}
	return "", 0
}

// sameOrigin reports whether two origin keys denote the same origin. Empty keys are
// unclassified and never match (conservative: an order we can't place is treated as
// its own origin, so it is depth-gated rather than wrongly co-dispatched).
func sameOrigin(a, b string) bool {
	return a != "" && a == b
}

// originKeyForStyles builds a canonical origin key from a node's (process, style)
// claim set (sorted + joined), so two nodes under the same set compare equal. Empty
// set → "" (unclassified).
func originKeyForStyles(pairs []string) string {
	if len(pairs) == 0 {
		return ""
	}
	sorted := append([]string(nil), pairs...)
	sort.Strings(sorted)
	return "style:" + strings.Join(sorted, ",")
}

// laneEntryOriginFor resolves an order's origin key. A compound child keys on its
// parent (siblings share it); otherwise the demand node (process_node) resolves to
// its (process, style) set via the plant-claims mirror. A node absent from the
// mirror (loaders/unloaders are structurally excluded) yields "" — unclassified,
// hence its own origin and depth-gated. ◆ tracked in the phase log.
func (d *Dispatcher) laneEntryOriginFor(order *orders.Order) (string, error) {
	if order.ParentOrderID != nil {
		return fmt.Sprintf("compound:%d", *order.ParentOrderID), nil
	}
	if order.ProcessNode == "" {
		return "", nil
	}
	pairs, err := d.db.NodeStyleOrigins(order.ProcessNode)
	if err != nil {
		return "", err
	}
	return originKeyForStyles(pairs), nil
}

// laneEntryCause runs the tiered classifier for `order` entering `lane` at
// destNode and returns its verdict: admitted, or the cause and the order it
// waits behind. It is the POLICY half; its one caller, the group's pass
// (gateEntryVerdict), turns a refusal into "dwell at the wait point".
//
// Callers must have already established that Core owns this lane's mouth.
func (d *Dispatcher) laneEntryCause(lane *nodes.Node, order *orders.Order, destNode *nodes.Node) (GateVerdict, error) {
	slots, err := d.db.ListLaneSlots(lane.ID)
	if err != nil {
		return GateVerdict{}, err // unreadable lane — undetermined, never an admit
	}
	if len(slots) < 2 {
		return Admitted(), nil // depth-1 lane: one slot, nothing to order
	}
	// delivery_node can be written bare ("SMN_001", a node's Name) or
	// dot-qualified ("LANE.SMN_001", GetByDotName on the complex path); match
	// both, so a dotted row is not invisible to the gate, which would admit.
	lanePrefix := lane.Name + "."
	slotNames := make([]string, 0, 2*len(slots))
	depthByName := make(map[string]int, 2*len(slots))
	for _, s := range slots {
		dep, dErr := d.db.GetSlotDepth(s.ID)
		if dErr != nil {
			return GateVerdict{}, dErr
		}
		slotNames = append(slotNames, s.Name, lanePrefix+s.Name)
		depthByName[s.Name] = dep
		depthByName[lanePrefix+s.Name] = dep
	}

	active, err := d.db.ActiveLaneStores(slotNames)
	if err != nil {
		return GateVerdict{}, err
	}

	self, others, err := d.buildLaneEntryView(order, destNode, lane.ID, active, depthByName)
	if err != nil {
		return GateVerdict{}, err
	}
	if c, by := laneEntryRefusal(self, others); c != "" {
		return RefusedBy(c, by), nil
	}
	return Admitted(), nil
}

// stillComingToLane filters the active-store set to the orders that can still
// block an entrant: placement derived from facts other code maintains, since
// the active set (ActiveByDeliveryNodes) keeps a store until its whole order
// ends. An order is kept when it is
//   - not dispatched and holding a slot row in this lane (still coming);
//   - holding lane occupancy (inside the corridor);
//   - holding an inbound mouth row on this lane (not placed yet);
//   - gate-staged at a wait on this lane (IsGateStaged, WaitLane).
//
// Anything else has placed or is elsewhere. Keeping more parks an entrant it
// need not; keeping fewer walks it into a lane someone is still in. An order
// the lane's dig row excludes is not kept: it cannot enter while the row stands
// (one already inside holds an entrant by its occupancy row, which admission
// reads before the tiers).
// PIN: TestLaneEntry_DwellingCandidateStillBlocks
// PIN: TestOwnDig_TheDiggerIsNotHeldBehindAStoreItsRowExcludes
// PIN: TestOwnDig_ThePassReleasesTheDiggerIntoTheChoosersSlot
func (d *Dispatcher) stillComingToLane(laneID int64, active []*orders.Order) ([]*orders.Order, error) {
	digOwner := d.laneLock.LockedBy(laneID)
	occupied, err := reservations.OccupantsOf(d.db.DB, laneID)
	if err != nil {
		return nil, err
	}
	inCorridor := make(map[int64]bool, len(occupied))
	for _, id := range occupied {
		inCorridor[id] = true
	}
	holds, err := reservations.ActiveMouthRows(d.db.DB, laneID)
	if err != nil {
		return nil, err
	}
	inbound := make(map[int64]bool, len(holds))
	for _, h := range holds {
		if h.Mode == reservations.ModeInbound {
			inbound[h.OrderID] = true
		}
	}

	// The motionless read narrows the never-dispatched arm only: the other
	// arms are physical facts age cannot retire. One batch, only when the arm
	// has candidates; an unreadable answer keeps every witness.
	planned, motionless, err := d.neverDispatchedWitnesses(laneID, active)
	if err != nil {
		return nil, err
	}

	kept := make([]*orders.Order, 0, len(active))
	for _, o := range active {
		// The narrowings, before the keep-arms: an order the lane's dig row keeps
		// out, and a never-dispatched witness that is a plan or past the bound.
		// Logged here, since a drop causes the admission and no refusal line runs.
		if digAskerFor(o).ExcludedBy(digOwner) {
			d.dbg("lane entry: order %d is not a witness in lane %d — the lane's dig row, held by order %d, "+
				"keeps it out", o.ID, laneID, digOwner)
			continue
		}
		if o.VendorOrderID == "" && planned[o.ID] {
			d.dbg("lane entry: order %d is not a witness in lane %d — never dispatched and holding no slot "+
				"there: it names one, which is a plan, not a presence", o.ID, laneID)
			continue
		}
		if o.VendorOrderID == "" && motionless[o.ID] {
			d.dbg("lane entry: order %d dropped as a witness in lane %d — never dispatched and no status "+
				"change for over %s", o.ID, laneID, motionlessWitnessBound)
			continue
		}
		switch {
		case o.VendorOrderID == "": // not dispatched, holding its slot here — still coming
		case inCorridor[o.ID]: // physically inside the lane
		case inbound[o.ID]: // an unmarked lane's destination hold: not placed yet
		case IsGateStaged(o) && gateWaitLane(o) == laneID: // standing at THIS lane's mark
		default:
			continue
		}
		kept = append(kept, o)
	}
	return kept, nil
}

// neverDispatchedWitnesses reads in one statement (orders.LaneWitnesses) which
// never-dispatched orders in the active set are only a plan in this lane
// (naming a slot here and holding no row: planned) and which of those holding a
// slot here have gone motionless (no order_history transition for longer than
// motionlessWitnessBound). Before dispatch an order's delivery_node is a choice
// it may make again, so it counts only through the rows it holds, as the take
// does (nodes.SlotTakeableSQL). An order absent from the history read is not
// motionless. Arm 1 cannot tell dead from fleet-blocked: a long-queued order
// also drops, and dispatches later into a lane that may have changed.
// PIN: TestLaneEntry_ADeeperStoreThatHoldsNothingIsAPlanNotAPresence
func (d *Dispatcher) neverDispatchedWitnesses(laneID int64, active []*orders.Order) (planned, motionless map[int64]bool, err error) {
	var pending []int64
	for _, o := range active {
		if o.VendorOrderID == "" {
			pending = append(pending, o.ID)
		}
	}
	if len(pending) == 0 {
		return nil, nil, nil
	}
	facts, err := d.db.LaneWitnesses(laneID, pending)
	if err != nil {
		return nil, nil, err
	}
	now := clock.Now().UTC()
	planned = make(map[int64]bool, len(pending))
	motionless = make(map[int64]bool, len(pending))
	for _, id := range pending {
		w, ok := facts[id]
		if !ok {
			continue // unread: keep the witness, never drop it
		}
		if !w.HoldsSlot {
			planned[id] = true
			continue
		}
		if !w.LastMoved.IsZero() && now.Sub(w.LastMoved) > motionlessWitnessBound {
			motionless[id] = true
		}
	}
	return planned, motionless, nil
}

// gateWaitLane names the lane the order's current wait gates, or 0.
//
// Same walk laneOfGateWait does in lane_floor.go, and the duplication is worth
// the note: that one is keyed to the floor's needs and this one to the witness's,
// and collapsing them would give a widely-used predicate a second return value
// almost every caller discards. The parse is over a string already in memory.
func gateWaitLane(o *orders.Order) int64 {
	if o == nil || o.StepsJSON == "" {
		return 0
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(o.StepsJSON), &steps); err != nil {
		return 0
	}
	w, ok := waitAt(steps, o.WaitIndex)
	if !ok {
		return 0
	}
	return w.WaitLane
}

// buildLaneEntryView resolves the classifier inputs: the self order and every other
// active store in the lane, each with its slot depth, origin key, and whether it is
// a member of an active same-origin group (≥2 same-origin stores in the lane).
//
// The active set is first narrowed by stillComingToLane, so an order that has
// already PLACED its bin is neither a blocker nor a group member — the release
// signal is placement, not completion.
func (d *Dispatcher) buildLaneEntryView(order *orders.Order, destNode *nodes.Node, laneID int64, active []*orders.Order, depthByName map[string]int) (self laneEntryOrder, others []laneEntryOrder, err error) {
	selfOrigin, err := d.laneEntryOriginFor(order)
	if err != nil {
		return self, nil, err
	}
	self = laneEntryOrder{id: order.ID, depth: depthByName[destNode.Name], origin: selfOrigin}

	active, err = d.stillComingToLane(laneID, active)
	if err != nil {
		return self, nil, err
	}

	// First pass: resolve origin for each active store and tally origins, so we can
	// mark grouped members (a non-empty origin held by ≥2 active stores in the lane).
	type entry struct {
		id     int64
		depth  int
		origin string
	}
	var entries []entry
	originCount := map[string]int{}
	for _, o := range active {
		origin, oErr := d.laneEntryOriginFor(o)
		if oErr != nil {
			return self, nil, oErr
		}
		entries = append(entries, entry{id: o.ID, depth: depthByName[o.DeliveryNode], origin: origin})
		if origin != "" {
			originCount[origin]++
		}
	}
	for _, e := range entries {
		others = append(others, laneEntryOrder{
			id:      e.id,
			depth:   e.depth,
			origin:  e.origin,
			grouped: e.origin != "" && originCount[e.origin] >= 2,
		})
	}
	return self, others, nil
}
