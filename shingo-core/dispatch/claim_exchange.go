package dispatch

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/scenerow"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The claim exchange at a dig. A dispatched complex order hard-claims every
// pickup bin at dispatch, so a holder parked at a station wait before a later
// pickup claims a lane's mouth bin with no robot moving toward it, and a
// digger after the same part's bin behind it would wait on a station act. The
// exchange gives the digger the mouth bin with no dig and re-points the
// holder's unsent pickup to the bin behind it, the mouth by the time the
// holder's robot arrives. Its caller is handleComplexBurial, where the digger
// is not yet sent, so a bin moves one way; the gate's acceptance dig (a robot
// at the mark) does not exchange, or a re-pointed holder refused at the same
// lane would swap back. PIN: TestABStrand_ADiggerWithNoStationWaitTakesTheMouth

// claimExchangeRefusal names why an exchange was not made, for the log line.
type claimExchangeRefusal string

// exchangeRead is what the decision reads about the holder: its stored plan,
// the step that picks the mouth bin, and where that step stands against the
// fleet.
type exchangeRead struct {
	steps []resolvedStep
	// k is the index of the holder's pickup of the mouth bin, -1 when no step
	// is found.
	k int
	// unsent: step k is after the wait at wait_index, so the fleet has not
	// received it (SplitAtWait sends only the prefix up to a wait; each later
	// segment goes out on that wait's release).
	unsent bool
	// atStation: unsent, and that wait is a station wait.
	atStation bool
	// atLaneMark: the holder's current wait is a lane wait on laneID.
	atLaneMark bool
}

// readHolder reads the holder's plan against the mouth bin (at mouthNode) and
// the dug lane: k is the holder's row lifting the mouth bin at mouthNode. It
// reads nothing; the holder's rows came with it.
func (d *Dispatcher) readHolder(holder *orders.Order, mouthBin int64, mouthNode string, laneID int64) exchangeRead {
	r := exchangeRead{k: -1}
	steps, ok := decodeSteps(holder.StepsJSON)
	if !ok {
		return r
	}
	r.steps = steps
	for _, c := range holder.Carts {
		if c.BinID == mouthBin && c.PickStep != nil && *c.PickStep >= 0 && *c.PickStep < len(steps) &&
			domain.StepNode(holder, *c.PickStep) == mouthNode {
			r.k = *c.PickStep
		}
	}
	waitPos, seen := -1, 0
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if seen == holder.WaitIndex {
			waitPos = i
			break
		}
		seen++
	}
	if waitPos < 0 || r.k < 0 || steps[r.k].Action != protocol.ActionPickup {
		return r
	}
	w := steps[waitPos]
	r.unsent = r.k > waitPos
	r.atStation = r.unsent && protocol.IsStationWaitKind(w.WaitKind)
	r.atLaneMark = w.WaitKind == WaitKindLane && w.WaitLane == laneID
	return r
}

// diggerPickup is the index of the digger's pickup the burial was found on:
// the step naming the buried slot, else its pickup from the lane's group. -1
// when none.
func diggerPickup(steps []resolvedStep, buriedSlot, group string) int {
	for i, s := range steps {
		if s.Action == protocol.ActionPickup && s.Node == buriedSlot {
			return i
		}
	}
	for i, s := range steps {
		if s.Action == protocol.ActionPickup && !s.Empty && (s.Node == group || s.Group == group) {
			return i
		}
	}
	return -1
}

// stationWaitBefore reports whether a station wait precedes step j. A spliced
// lane wait does not count: it releases when the lane clears.
func stationWaitBefore(steps []resolvedStep, j int) bool {
	for _, s := range steps[:j] {
		if s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) {
			return true
		}
	}
	return false
}

// exchangeCase is everything the decision reads, each fact once: the two
// orders, the two bins and their slots, the lane's group, the holder's plan
// against the fleet and the digger's pickup in its plan.
type exchangeCase struct {
	digger, holder      *orders.Order
	lane                *nodes.Node
	mouth, deep         *bins.Bin
	mouthNode, deepNode *nodes.Node
	group               string
	hr                  exchangeRead
	gSteps              []resolvedStep
	j                   int
}

// readExchange reads the case for a digger and the holder of the mouth bin.
// ok=false when a bin, a slot or the digger's plan cannot be read. At most five
// statements: the two bins, their slots and the group; the holder and its
// rows are the caller's read (readHolder reads nothing).
func (d *Dispatcher) readExchange(digger, holder *orders.Order, lane *nodes.Node, mouthBin, deepBin int64) (exchangeCase, bool) {
	c := exchangeCase{digger: digger, holder: holder, lane: lane, j: -1, hr: exchangeRead{k: -1}}
	m, err1 := d.db.GetBin(mouthBin)
	dp, err2 := d.db.GetBin(deepBin)
	if err1 != nil || err2 != nil || m == nil || dp == nil || m.NodeID == nil || dp.NodeID == nil {
		return c, false
	}
	mn, err1 := d.db.GetNode(*m.NodeID)
	dn, err2 := d.db.GetNode(*dp.NodeID)
	if err1 != nil || err2 != nil || mn == nil || dn == nil {
		return c, false
	}
	c.mouth, c.deep, c.mouthNode, c.deepNode = m, dp, mn, dn
	if lane.ParentID != nil {
		if g, err := d.db.GetNode(*lane.ParentID); err == nil && g != nil {
			c.group = g.Name
		}
	}
	c.hr = d.readHolder(holder, mouthBin, mn.Name, lane.ID)
	steps, ok := decodeSteps(digger.StepsJSON)
	if !ok {
		return c, false
	}
	c.gSteps, c.j = steps, diggerPickup(steps, dn.Name, c.group)
	return c, true
}

// exchange builds the exchange's writes from the case: the holder's step k
// re-pointed to the deep bin's slot, the digger's pickup to the mouth slot
// (keeping its group, so the next pass keeps the choice its hold now names),
// and the ledger notes. ok=false when a plan cannot be rewritten. It decides
// nothing (refusal does); the store transaction re-checks what was read.
func (c exchangeCase) exchange() (store.HeldPickupExchange, bool) {
	var ex store.HeldPickupExchange
	if c.hr.k < 0 || c.j < 0 {
		return ex, false
	}
	hNow := append([]resolvedStep(nil), c.hr.steps...)
	hNow[c.hr.k].Node = c.deepNode.Name
	gNow := append([]resolvedStep(nil), c.gSteps...)
	gNow[c.j].Node = c.mouthNode.Name
	if gNow[c.j].Group == "" {
		gNow[c.j].Group = c.group
	}
	hRaw, hErr := json.Marshal(hNow)
	gRaw, gErr := json.Marshal(gNow)
	if hErr != nil || gErr != nil {
		return ex, false
	}
	h, g, k := c.holder, c.digger, c.hr.k
	return store.HeldPickupExchange{
		HolderID: h.ID, DiggerID: g.ID,
		MouthBin: c.mouth.ID, DeepBin: c.deep.ID,
		MouthNodeID: c.mouthNode.ID, DeepNodeID: c.deepNode.ID,
		HolderWaitIndex: h.WaitIndex, HolderUpdatedAt: h.UpdatedAt,
		HolderStepsWas: h.StepsJSON, HolderStepsNow: string(hRaw),
		DiggerStepsWas: g.StepsJSON, DiggerStepsNow: string(gRaw),
		HolderNote: fmt.Sprintf("pickup at step %d re-pointed from bin %s at %s to bin %s at %s, exchanged with "+
			"order %d, which takes the mouth bin with no dig; this order's robot had not reached the pickup",
			k, c.mouth.Label, c.mouthNode.Name, c.deep.Label, c.deepNode.Name, g.ID),
		DiggerNote: fmt.Sprintf("takes bin %s at the mouth %s from order %d with no dig, exchanged for bin %s at %s",
			c.mouth.Label, c.mouthNode.Name, h.ID, c.deep.Label, c.deepNode.Name),
		MouthNote: fmt.Sprintf("claim exchanged: order %d to order %d", h.ID, g.ID),
		DeepNote:  fmt.Sprintf("claim exchanged: claimed by order %d for its pickup at step %d", h.ID, k),
	}, true
}

// refusal is the policy: "" when the exchange may run, else why not. Asked
// cheapest first: the holder's pickup is unsent; the holder is not parked at
// the dug lane's mark (it is the nearer robot); the digger has no station wait
// before its pickup (with one, the exchange can build the mirror deadlock, and
// Core cannot see which side the Edge's gate holds); one part across both
// bins, the digger's need and the holder's step, neither step naming a bin or
// fetching an empty; last, the one read (onlyBinInFront, three statements),
// no other bin in front of the deep bin. No other order's hold on either bin,
// and both orders live, are the store transaction's re-checks
// (store.DB.ExchangeHeldPickup).
func (d *Dispatcher) refusal(c exchangeCase) claimExchangeRefusal {
	hr := c.hr
	switch {
	case hr.k < 0:
		return "the holder's pickup of the mouth bin is not in its plan"
	case !hr.unsent:
		return "the holder's pickup is already with the fleet"
	case hr.atLaneMark:
		return "the holder is parked at this lane's mark"
	case c.j < 0:
		return "the digger's pickup is not in its plan"
	case stationWaitBefore(c.gSteps, c.j):
		return "the digger has a station wait before its pickup"
	}
	hs, gs := hr.steps[hr.k], c.gSteps[c.j]
	need := func(s resolvedStep, o *orders.Order) string {
		if s.PayloadCode != "" {
			return s.PayloadCode
		}
		return o.PayloadCode
	}
	part := c.mouth.PayloadCode
	switch {
	case part == "" || c.deep.PayloadCode != part || need(hs, c.holder) != part || need(gs, c.digger) != part:
		return "the parts differ"
	case hs.BinID != 0 || gs.BinID != 0 || hs.Empty || gs.Empty:
		return "a step names its bin or fetches an empty"
	case !d.onlyBinInFront(c.lane, c.deepNode.ID, c.mouth.ID):
		return "another bin stands between the mouth bin and the digger's"
	}
	return ""
}

// onlyBinInFront reports whether the mouth bin is the one bin standing in a
// slot of the lane shallower than the deep bin's.
func (d *Dispatcher) onlyBinInFront(lane *nodes.Node, deepNodeID, mouthBin int64) bool {
	depth, err := d.db.GetSlotDepth(deepNodeID)
	if err != nil {
		return false
	}
	slots, err := d.db.ListLaneSlots(lane.ID)
	if err != nil {
		return false
	}
	var front []int64
	for _, s := range slots {
		if s.Depth != nil && *s.Depth < depth {
			front = append(front, s.ID)
		}
	}
	inFront, err := d.db.ListBinsByNodes(front)
	if err != nil {
		return false
	}
	return len(inFront) == 1 && inFront[0].ID == mouthBin
}

// tryClaimExchange is handleComplexBurial's arm for a dig refused by a hard
// claim. exchanged: the exchange was written, and the digger is acquired again
// (DispatchPreparedComplex re-runs it once). Otherwise cause and params are
// the digger's wait: dig-blocker-held-at-station naming the holder when the
// holder's next wait before its pickup is a station wait, else the proposer's
// cause, unchanged. Reads: the holder, then readExchange's five, then the
// refusal's three when it gets that far.
func (d *Dispatcher) tryClaimExchange(digger *orders.Order, lane *nodes.Node, buried *BuriedError, res laneClearResult, params QueueParams) (exchanged bool, cause QueueCause, out QueueParams) {
	cause, out = res.blockerCause, params
	holder, err := d.db.GetOrder(res.blockerClaimant)
	if err != nil || holder == nil || protocol.IsTerminal(holder.Status) {
		return false, cause, out
	}
	c, ok := d.readExchange(digger, holder, lane, res.blockerBin, buried.Bin.ID)
	if c.hr.atStation {
		cause, out = CauseDigBlockerHeldAtStation, params.withStationHolder(holder.ID)
	}
	why := claimExchangeRefusal("a bin, its slot or the digger's plan cannot be read")
	if ok {
		why = d.refusal(c)
	}
	if why == "" {
		ex, built := c.exchange()
		if !built {
			why = "the plans cannot be rewritten"
		} else if done, xErr := d.db.ExchangeHeldPickup(ex); !done {
			why = claimExchangeRefusal(fmt.Sprint(xErr))
		} else {
			log.Printf("dispatch: claim exchange: order %d takes bin %d at the mouth of %s from order %d, whose pickup "+
				"at step %d is re-pointed to bin %d — no dig", digger.ID, res.blockerBin, lane.Name, holder.ID, c.hr.k,
				buried.Bin.ID)
			return true, cause, out
		}
	}
	d.dbg("dispatch: no claim exchange for order %d with order %d on %s: %s", digger.ID, holder.ID, lane.Name, why)
	return false, cause, out
}

// reaimAtFront re-aims a waiting pull, on the pass's lane-target-buried
// refusal and under its wait claim, at the shallowest unclaimed cart in front
// when nobody collects that cart. A pull of an empty (liftsAnEmpty) takes it
// when it is the same kind (sameKindOfCart) and the empty finders take it at
// the pull's height (finderTakesFront); a full pull when fullPullTakes says
// so; else it digs. store.ReaimHeldPickup swaps the claims in one transaction,
// re-checked under locks; rebindGatedPickup then points the pickup.
// PIN: TestReaim_CancellingTheFrontOrderReaimsTheWaitingPullAtTheFrontCart
// PIN: TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup
// PIN: TestReaim_AnEmptyPullTakesTheFrontCartOnlyAtTheHeightTheFinderTakes
// PIN: TestComplexReaim_CancellingTheLeftBringReaimsTheRightAtTheFrontCart (engine)
func (d *Dispatcher) reaimAtFront(claim *waitClaim, lane *nodes.Node) bool {
	o := claim.order
	want := wantedBin(o)
	if !want.known || o.NamedBinID != nil {
		return false // a station's named carrier is the one it is for
	}
	held, err := d.db.GetBin(want.binID)
	if err != nil || held == nil || held.NodeID == nil {
		return false
	}
	blockers, err := findBuriedBlockers(d.db, *held.NodeID)
	if err != nil {
		return false
	}
	i := slices.IndexFunc(blockers, func(b reshuffleBlocker) bool { return b.bin.ClaimedBy == nil })
	if i < 0 {
		return false
	}
	front := blockers[i]
	if liftsAnEmpty(o) {
		if !sameKindOfCart(front.bin, held) || !d.finderTakesFront(o, front.bin, held) {
			return false
		}
	} else if !d.fullPullTakes(o, lane, held, front.bin) {
		return false
	}
	r := store.HeldPickupReaim{
		OrderID: o.ID, LaneOwner: digAskerFor(o).LaneOwner, WaitIndex: o.WaitIndex, UpdatedAt: o.UpdatedAt,
		From: held.ID, To: front.bin.ID, FromNodeID: *held.NodeID, ToNodeID: front.slot.ID,
		OrderNote: fmt.Sprintf("re-aimed from bin %s to bin %s at %s in lane %s: nobody collects the cart in front",
			held.Label, front.bin.Label, front.slot.Name, lane.Name),
		FromNote: fmt.Sprintf("pickup re-aimed: order %d gave it up for bin %s in front", o.ID, front.bin.Label),
		ToNote:   fmt.Sprintf("pickup re-aimed: claimed by order %d in place of bin %s behind it", o.ID, held.Label),
	}
	if _, err := d.db.ReaimHeldPickup(r); err != nil {
		d.waitLines.Say(d.dbg, o.ID, WaitOf(o), "lane gate: retrieve %d not re-aimed at bin %s in lane %s: %v",
			o.ID, front.bin.Label, lane.Name, err)
		return false
	}
	log.Printf("lane gate: retrieve %d re-aimed from bin %s to bin %s at %s (lane %s): nobody collects the cart in front",
		o.ID, held.Label, front.bin.Label, front.slot.Name, lane.Name)
	fresh, err := d.db.GetOrder(o.ID)
	if err != nil || fresh == nil {
		return false // the next pass reads the cart where it now stands
	}
	claim.order = fresh
	return true
}

// fullPullTakes reports whether a waiting full pull takes front in place of
// held, its cart behind it. In a group whose only storage is the lane it takes
// front when front carries held's part and a fresh pull of its demand would
// get it (freshPullGets), a partial too, however front came there. In any
// other group it takes front only when front's order ended without it
// (endedWithoutIt), front is the same kind of cart, and the group's retrieve
// rule would not dig for held (DigsForBuried: under FIFO the front is no newer).
// PIN: TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup
func (d *Dispatcher) fullPullTakes(o *orders.Order, lane *nodes.Node, held, front *bins.Bin) bool {
	if group := d.oneLaneGroupOf(lane); group != nil {
		return front.PayloadCode == held.PayloadCode && d.freshPullGets(o, group, front.ID)
	}
	return sameKindOfCart(front, held) && d.endedWithoutIt(front.ID) && !d.ruleDigsFor(lane, held, front)
}

// oneLaneGroupOf is the lane's group when the lane is its only storage
// (laneIsOnlyStorage). Nil for any other group, for a lane with none, and when
// a read fails.
func (d *Dispatcher) oneLaneGroupOf(lane *nodes.Node) *nodes.Node {
	if !laneIsOnlyStorage(d.db, lane) {
		return nil
	}
	group, err := d.db.GetNode(*lane.ParentID)
	if err != nil {
		return nil
	}
	return group
}

// laneIsOnlyStorage reports whether lane is a lane and its group's only
// storage, the pop-up's oneLane over all the group's children
// (scenerow.OneLane), as the group's retrieve rule reads it
// (binresolver.GroupResolver). False when a read fails.
func laneIsOnlyStorage(db *store.DB, lane *nodes.Node) bool {
	if lane.NodeTypeCode != protocol.NodeClassLANE || lane.ParentID == nil {
		return false
	}
	children, err := db.ListChildNodes(*lane.ParentID)
	return err == nil && scenerow.OneLane(children)
}

// freshPullGets asks the finder what a fresh pull of the order's demand from
// the group would get (sourceNeedOf, its source the group, asked as the order
// so its own lane hold hides nothing) and reports whether it is the cart. The
// demand's filter rides in the finder: a window that takes only fulls is
// handed no partial.
func (d *Dispatcher) freshPullGets(o *orders.Order, group *nodes.Node, binID int64) bool {
	if d.finder == nil {
		return false
	}
	need := sourceNeedOf(o, IntentFull)
	need.SourceNode = group.Name
	res := d.finder.FindSourceForNeed(need)
	return res.Outcome == OutcomeFound && res.Bin != nil && res.Bin.ID == binID
}

// liftsAnEmpty reports whether the pickup an order's lane entry is for lifts an
// empty carrier: an empty pull's (SourcesEmpty), or a complex order's pickup
// step marked Empty, which is how a produce line's bring reaches Core in every
// swap type. An empty carries no FIFO.
func liftsAnEmpty(o *orders.Order) bool {
	if SourcesEmpty(o.SourceIntent) {
		return true
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(o.StepsJSON), &steps) != nil {
		return false
	}
	i, ok := entryStepIndex(o, steps)
	return ok && i >= 0 && i < len(steps) && steps[i].Empty
}

// endedWithoutIt reports whether the newest order with a row for the cart was
// cancelled or failed: the cart stands where that order was to collect it, and
// nobody collects it now. A cart no order ever held, or one a later order
// carried in, is read as not.
func (d *Dispatcher) endedWithoutIt(binID int64) bool {
	last, err := d.db.ListOrdersByBin(binID, 1)
	if err != nil || len(last) == 0 {
		return false
	}
	return last[0].Status == StatusCancelled || last[0].Status == StatusFailed
}

// ruleDigsFor asks the retrieve rule of the lane's group (the lane's own, with
// no group, as ResolveRetrieveInLane reads it) whether it would dig for held
// rather than take front.
func (d *Dispatcher) ruleDigsFor(lane *nodes.Node, held, front *bins.Bin) bool {
	at := lane.ID
	if lane.ParentID != nil {
		at = *lane.ParentID
	}
	return (&binresolver.GroupResolver{DB: d.db, DebugLog: d.dbg}).DigsForBuried(at, held, front)
}

// finderTakesFront reports whether the empty finders, asked the height a
// fresh pull of the order's demand is ranked by (SourceFinder.WantedHeight),
// take front ahead of held or level with it: the same rung of the height
// ladder or a better one, front being the shallower cart
// (store.DB.EmptyFinderFirst). A read that fails answers no: the pull keeps
// its cart.
func (d *Dispatcher) finderTakesFront(o *orders.Order, front, held *bins.Bin) bool {
	if d.finder == nil {
		return false
	}
	first, err := d.db.EmptyFinderFirst(d.finder.WantedHeight(sourceNeedOf(o, IntentEmpty)), front.ID, held.ID)
	return err == nil && first == front.ID
}

// sameKindOfCart reports whether the front cart a can stand in for the pull's
// cart b: the same part and bin type, the same status and manifest state, no
// lock and no anomaly, and at least as many parts left.
func sameKindOfCart(a, b *bins.Bin) bool {
	return a.PayloadCode == b.PayloadCode && a.BinTypeID == b.BinTypeID && a.Status == b.Status &&
		a.ManifestConfirmed == b.ManifestConfirmed && !a.Locked && a.AnomalyAt == nil &&
		a.UOPRemaining >= b.UOPRemaining
}
