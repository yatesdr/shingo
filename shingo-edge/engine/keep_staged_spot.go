package engine

import (
	"fmt"
	"slices"
	"strconv"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// What a keep-staged spot needs, decided in one place. A keep-staged claim
// keeps one spare on its spot: a REQUEST's swap fetches from there when a right
// spare stands on it (refillPickup), else from the inbound source (requestClaim),
// and orders nothing while the bins table cannot answer for it (readSpotAtRequest).
// What stands there is Core's answer and what is coming is the Edge's own order
// rows; nothing about the spot is stored. Every arrival is a plain retrieve the
// keeper decides (decideSpot), and a REQUEST makes none. A bin that is not the
// spare is taken home where Core chooses (takeSpotBinHome), and the refill
// comes once it is lifted and no leg of the line is still to set a carrier
// down there.
// PIN: TestKeepStagedRequest_AsksOnlyForTheLine, TestArch_RefillSpotHasOneCaller, TestKeepStagedKeeper_AWrongBinIsTakenHome

// spotNode is the claim's keep-staged node (its spot), blank when it keeps no
// spare. Nil-safe, for the callers that hold an optional claim.
func spotNode(c *processes.NodeClaim) string {
	if c == nil {
		return ""
	}
	return c.KeepStagedNode
}

// carriesEmpty reports whether the claim's carrier travels empty: a produce
// line is fed empties to fill, a consume line fulls of its part. It is the one
// thing about the role the spot asks, so what the spare carries is taken from
// the claim in one place: an unstamped empty, or the claim's part.
func carriesEmpty(c *processes.NodeClaim) bool {
	return c.Role == protocol.ClaimRoleProduce
}

// spareCarries is what the right spare on a claim's spot carries: blank for an
// empty, the claim's part for a full.
func spareCarries(c *processes.NodeClaim) string {
	if carriesEmpty(c) {
		return ""
	}
	return c.PayloadCode
}

// spotRead is Core's answer for a keep-staged claim's spot: its row in the
// bins table (readOfBinsRow).
type spotRead struct {
	// known is false when the table did not answer for the spot, or answers a
	// node Core does not have. The keeper decides nothing on an unknown: ordering
	// on one is how a spot gets two spares. A REQUEST orders nothing while the
	// table cannot answer (readSpotAtRequest), and builds as a line without a
	// spot on Core's answer that it has no such node.
	known    bool
	occupied bool
	// payload is what the bin standing there carries; blank for an empty.
	payload string
	bare    bool
	// binType is the carrier type of the bin standing there, as Core names it.
	binType string
	// binID is Core's id for the bin standing there; 0 when none was named. A
	// return of the spare names it, so the return lifts that bin or nothing.
	binID int64
	// binLabel is Core's label for the bin standing there, blank for none; the
	// board names the bin by it, else by binID (binName).
	binLabel string
	// catalog is the part-to-carrier list Core sent with the node list, in
	// force when the spot was read; nil before the first one arrives. A spare's
	// carrier is judged against it (spareIsRight).
	catalog []protocol.PayloadBinTypeInfo
	// partial is the bin holding parts, fewer than its part's capacity: a
	// partial of the claim's own part, on a carrier it may ride, is a produce
	// spare (spareIsRight). The row's Partial, which carries no count.
	partial bool
	// inbound is the orders Core counts as on their way to the spot in the
	// same read (the row's Inbound, by Edge order UUID): an order the line's
	// rows show ended is still coming while the read predates its landing
	// (spotComing).
	inbound map[string]bool
}

// readOfBinsRow is a spot's read from its row in the bins table, with the
// catalog a spare's carrier is judged against. known is the row's state: a
// name Core has no node for (unknown) is not a bare spot, and a group is no
// spot at all.
func readOfBinsRow(r protocol.NodeBinsRow, catalog []protocol.PayloadBinTypeInfo) spotRead {
	known := r.State == protocol.BinsStateEmpty || r.State == protocol.BinsStateOccupied
	var inbound map[string]bool
	if len(r.Inbound) > 0 {
		inbound = make(map[string]bool, len(r.Inbound))
		for _, in := range r.Inbound {
			inbound[in.OrderUUID] = true
		}
	}
	return spotRead{known: known, occupied: r.Occupied, payload: r.PayloadCode, bare: r.Bare,
		binType: r.BinTypeCode, binID: r.BinID, binLabel: r.BinLabel, catalog: catalog, partial: r.Partial,
		inbound: inbound}
}

// binName is the bin standing on the spot as the board names it: Core's label,
// else Core's id.
func (r spotRead) binName() string {
	if r.binLabel != "" {
		return r.binLabel
	}
	return strconv.FormatInt(r.binID, 10)
}

// spotFacts is everything the keeper decides a spot from, read before deciding
// so the decision itself is pure (decideSpot).
type spotFacts struct {
	// read is Core's answer for the spot.
	read spotRead
	// leaving is true when a live order of the line takes a bin off the spot
	// to anywhere but the line (spotLeaving): the bin standing there is going.
	leaving bool
	// refused is the newest take-home of the bin standing there, when it ended
	// without taking the bin (refusedHome); nil for none.
	refused *domain.Order
	// coming is the line's live refills to the spot (spotComing).
	coming int
	// drops is true when a live leg of the line holds a carrier on the spot, or
	// will still set one down there and is past Core's queue or lifts there
	// first (spotLegs): a robot may be on its way, or holding the bin standing
	// there.
	drops bool
	// queued is true when a live leg of the line that Core holds queued will
	// set its carrier down on the spot before it lifts anything there: a swap
	// staging on the spot, held while a bin stands on it (spotLegs). It holds
	// back the refill, not the take-home.
	queued bool
	// held is what holds the keeper's ask (domain.KeepStagedHeld): its row at
	// the position, or the line's switch. Every hold stops refills; only a
	// person's stop (domain.HoldPerson) also stops a take-home.
	held domain.KeeperHeld
}

// decideSpot is the decision for a keep-staged spot at each of the keeper's
// decision points (keepSpotLocked); c is the claim keeping it, nil for none any
// more. It returns the orders to make and the board's sentence, blank for none.
// The rule: one right spare standing or on its way, at most one refill in
// flight, onto a bare spot, nothing ahead of a lift (keepSpotOnPickup); any
// other bin Core names goes home where Core chooses (takeSpotBinHome), even
// past a leg of the line Core holds queued to set down there (spotFacts.queued),
// which Core sends once the bin is lifted and the refill waits for. A leg on its
// way there or holding a bin there, or a person's stop, holds the take-home; a
// bin Core does not name or did not take stays for a person to move.
// PIN: TestDecideSpot_TheRule, TestKeepStagedKeeper_AWrongBinIsTakenHome, TestKeepStagedKeeper_NothingAheadOfALift, TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap, TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome, TestKeepStagedKeeper_APersonsStopNamesTheBinTheLinesSwapWaitsFor
func decideSpot(spot string, c *processes.NodeClaim, f spotFacts) (spotPlan, string) {
	if spot == "" || !f.read.known {
		return spotPlan{}, ""
	}
	right := c != nil && spareIsRight(c, f.read)
	var home spotPlan
	var stays string
	if f.read.occupied && !right {
		home, stays = spotBinHome(spot, f)
	}
	if f.held.Hold == domain.HoldPerson {
		if home.home != 0 && f.queued && !f.drops {
			// The stop keeps the bin standing, and the line's swap waits for it.
			return spotPlan{}, fmt.Sprintf("Keep-staged is stopped and bin %s blocks %s. Move it, or restart keep-staged.",
				f.read.binName(), spot)
		}
		return spotPlan{}, f.held.Sentence
	}
	if f.drops {
		return spotPlan{}, spotWaitsSentence(spot)
	}
	if f.read.occupied && !right {
		return home, stays
	}
	if c == nil {
		return spotPlan{}, ""
	}
	if f.queued {
		return spotPlan{}, spotWaitsSentence(spot)
	}
	if f.held.Holds() {
		return spotPlan{}, f.held.Sentence
	}
	if f.read.occupied && f.leaving {
		return spotPlan{}, ""
	}
	return reconcileSpot(c, f.read.occupied, right, f.coming), ""
}

// spotBinHome is the take-home of the bin on the spot that is not its spare:
// the plan naming it, or, when it stays, the board's sentence saying why
// (blank while an order of the line takes it off).
func spotBinHome(spot string, f spotFacts) (spotPlan, string) {
	switch {
	case f.leaving:
		return spotPlan{}, ""
	case f.read.binID == 0:
		return spotPlan{}, fmt.Sprintf("Keep-staged waits: Core does not name the bin on %s. Move it by hand.", spot)
	case f.refused != nil:
		return spotPlan{}, fmt.Sprintf("Keep-staged waits: Core did not take the bin on %s home (order %d %s). "+
			"Move it by hand.", spot, f.refused.ID, f.refused.Status)
	}
	return spotPlan{home: f.read.binID, homeCarries: f.read.payload}, ""
}

// spotWaitsSentence is the board's sentence while a leg of the line is still
// to set a carrier down on the spot.
func spotWaitsSentence(spot string) string {
	return "Keep-staged waits: an order of this line is still bringing a bin to " + spot + "."
}

// spotPlan is the orders the keeper makes for the spot.
type spotPlan struct {
	// refills is how many plain retrieves to the spot to create.
	refills int
	// home is Core's id for the bin to take home off the spot, 0 for none, and
	// homeCarries what it carries (blank for an empty).
	home        int64
	homeCarries string
}

// reconcileSpot is the arithmetic of what the spot needs: one spare, standing or
// on its way. It is pure, and its one caller is the keeper's decision
// (decideSpot), under the cell's prime lock:
//
//   - present: a bin stands on the spot (spotRead.occupied, known);
//   - right:   that bin suits this claim (spareIsRight): what it carries and
//     its carrier, asked as Core asks it at the pickup;
//   - coming:  this line's non-terminal plain orders bound for the spot, for the
//     claim's part and role (spotComing).
//
// A spare a leg is about to take counts as standing, and the refill behind it
// comes at the lift (keepSpotOnPickup); a changeover's start orders no refill
// behind its own legs' lift either.
// PIN: TestKeepStagedKeeper_NothingAheadOfALift, TestKeepStagedChangeover_PartChangeSendsTheSpareBack
func reconcileSpot(c *processes.NodeClaim, present, right bool, coming int) spotPlan {
	if spotNode(c) == "" {
		return spotPlan{}
	}
	standing := 0
	if present && right {
		standing = 1
	}
	if n := 1 - coming - standing; n > 0 {
		return spotPlan{refills: n}
	}
	return spotPlan{}
}

// spareIsRight reports whether the bin on the spot suits the claim: a carrier
// that is there, carries what the claim's spare carries (spareCarries), and is
// one the claim's part may ride, by Core's own rule over the catalog Core sent
// (partPermitsCarrier). A full, a partial and an empty are judged alike, so the
// Edge counts no spare Core's pickup would refuse. The one judgement for every
// decision point: the request, the level keeper's sweep, a changeover's start
// and its cancel. Nothing about who left the bin there, or when, is asked.
// PIN: TestKeepStagedCarrier_AFullOrPartialOnAWrongCarrierIsNotASpare, TestKeepStagedCarrier_AWrongCarrierAtEveryDecision, TestProducePartialsPin_KeeperReadsAPartialOnTheSpot
func spareIsRight(c *processes.NodeClaim, read spotRead) bool {
	if !read.occupied || read.bare {
		return false
	}
	carries := read.payload == spareCarries(c)
	// A produce spare is a carrier to fill, and a partial of the claim's own
	// part is one: finishing it is what a partial home calls it back for. Core
	// brings one when the part has a home, and it is the spare once it stands
	// here. A partial of any other part is not.
	if carriesEmpty(c) && read.payload != "" {
		carries = read.payload == c.PayloadCode && read.partial
	}
	return carries && partPermitsCarrier(read.catalog, c.PayloadCode, read.binType)
}

// isSpotRefill reports whether a line's order is a keep-staged refill: a plain
// order bound for the claim's spot whose source is not the line. It does not
// work the cell, so it neither refuses the line's REQUEST nor silences the
// level keeper; everything else bound anywhere near the line still does.
func isSpotRefill(o *domain.Order, c *processes.NodeClaim) bool {
	spot := spotNode(c)
	return spot != "" && o.DeliveryNode == spot && o.SourceNode != c.CoreNodeName &&
		(isRetrieve(o.OrderType) || o.OrderType == protocol.OrderTypeMove)
}

// isRetrieve is either spelling of a retrieve. Edge writes an empty-in (a
// produce refill) as retrieve with retrieve_empty set; Core promotes it to
// retrieve_empty, and its projection overwrites the row's order_type.
func isRetrieve(t protocol.OrderType) bool {
	return t == protocol.OrderTypeRetrieve || t == protocol.OrderTypeRetrieveEmpty
}

// worksTheCell is orderWorksTheCell for the line a claim governs, with a
// carrier coming to one of its other positions excused (comingToAnotherPosition).
// Its two readers are the line's REQUEST gate (positionWorkedBy) and the level
// sweep (sweepNodeLevel), so they excuse the same rows.
func worksTheCell(o *domain.Order, c *processes.NodeClaim) bool {
	return orderWorksTheCell(o) && !comingToAnotherPosition(o, c)
}

// comingToAnotherPosition reports whether o is a carrier coming to one of the
// claim's positions other than its line: a plain order (a retrieve or a move)
// bound for its keep-staged spot (isSpotRefill) or, on an index press, for a
// position behind the front (a prime), that does not lift from the line. It
// brings the line no bin, so it neither refuses the line's REQUEST nor
// silences its level sweep.
// PIN: TestWorksTheCell_APrimeToAPositionBehindTheFrontDoesNot
func comingToAnotherPosition(o *domain.Order, c *processes.NodeClaim) bool {
	if isSpotRefill(o, c) {
		return true
	}
	return c != nil && o.SourceNode != c.CoreNodeName && o.DeliveryNode != "" &&
		(isRetrieve(o.OrderType) || o.OrderType == protocol.OrderTypeMove) &&
		slices.Contains(c.DependentPositions(), o.DeliveryNode)
}

// spotComing counts what is on its way to the spot from the line's rows: plain
// orders bound for the spot, for the claim's part, in the claim's role, so a
// refill for the outgoing style does not count for the incoming one. A refill
// the rows show ended still counts while Core's read has it inbound (the spot
// row's Inbound, from the same bins read): the table is pushed a moment after
// an order ends, and Core reads a row's inbound orders and its bins in one
// snapshot, so the refill counts until the copy shows its bin. That holds while
// the copy is not older than one the Edge was sent before, and the inbound list
// names the order this Edge made (a dig's parent for its leg).
// PIN: TestBinsPush_AnEdgeIsSentItsSnapshotsInTheOrderTheyWereRead, TestListInFlightByDeliveryNodes_ADigLegIsNamedByItsStationsOrder
func spotComing(rows []domain.Order, c *processes.NodeClaim, inbound map[string]bool) int {
	n := 0
	for i := range rows {
		o := &rows[i]
		if !isSpotRefill(o, c) || (ordermgr.IsTerminal(o.Status) && !inbound[o.UUID]) {
			continue
		}
		if o.PayloadCode == c.PayloadCode && o.RetrieveEmpty == carriesEmpty(c) {
			n++
		}
	}
	return n
}

// spotLeaving counts the line's live returns from a spot: plain moves off the
// spot to anywhere but the line. A spare with one of those is already going.
func spotLeaving(rows []domain.Order, spot, line string) int {
	n := 0
	for i := range rows {
		o := &rows[i]
		if o.OrderType == protocol.OrderTypeMove && o.SourceNode == spot && o.DeliveryNode != line &&
			!ordermgr.IsTerminal(o.Status) {
			n++
		}
	}
	return n
}

// refusedHome is the newest of rows' moves off spot to anywhere but line for
// bin binID, when it ended without taking the bin: failed or skipped (Core
// refused the take-home, or could not carry it out). The bin then stays for a
// person to move, and the keeper does not ask again while it stands there. A
// cancelled one is no refusal: a person's cancel stops the keeper
// (domain.HoldPerson), and a changeover act's end leaves the bin to decide
// again. The keeper's rows hold the newest such move in any status
// (ListKeptSpotRows).
func refusedHome(rows []domain.Order, spot, line string, binID int64) *domain.Order {
	var newest *domain.Order
	for i := range rows {
		o := &rows[i]
		if binID == 0 || o.BinID == nil || *o.BinID != binID || o.OrderType != protocol.OrderTypeMove ||
			o.SourceNode != spot || o.DeliveryNode == line {
			continue
		}
		if newest == nil || o.ID > newest.ID {
			newest = o
		}
	}
	if newest != nil && (newest.Status == protocol.StatusFailed || newest.Status == protocol.StatusSkipped) {
		return newest
	}
	return nil
}

// lessLeaving is the read with a spare that is already going taken off it: a
// spot whose bin has a live return is decided as bare. Counted as standing, the
// spare would be kept and nothing ordered behind it, and the return would leave
// the spot empty; judged again, it would be sent back a second time.
func (r spotRead) lessLeaving(leaving int) spotRead {
	if leaving > 0 && r.known {
		return spotRead{known: true}
	}
	return r
}

// spotAtRequest is what a REQUEST knows about a keep-staged claim's spot: Core's
// read of it, and from the line's rows whether its spare is leaving and how many
// refills are on their way to it.
type spotAtRequest struct {
	read    spotRead
	leaving bool
	coming  int
}

// takesSpare says the request takes the spare standing on the spot: Core says a
// right one stands there (spareIsRight) and no return of the line is taking it.
func (s spotAtRequest) takesSpare(c *processes.NodeClaim) bool {
	return s.read.known && spareIsRight(c, s.read) && !s.leaving
}

// readSpotAtRequest reads the line's rows for a keep-staged claim whose spot Core
// answered for; nothing for any other claim. It fails closed: a request that
// cannot tell what is leaving or coming takes neither the spare nor a market
// carrier, and the next request re-asks. A spot the table cannot answer for
// (cell.spotWhy) is refused as spotUnread before any read: read bare, the
// market swap would stage on it past a refill already on its way, and each
// would hold the other.
// PIN: TestKeepStagedUnread_TheSweepBuildsNoSwapOnASpotItCannotRead
func (e *Engine) readSpotAtRequest(node *processes.Node, claim *processes.NodeClaim, cell cellRead) (spotAtRequest, error) {
	read := cell.spot
	s := spotAtRequest{read: read}
	if spotNode(claim) == "" {
		return s, nil
	}
	if cell.spotWhy != "" {
		return s, &spotUnread{node: node.Name, spot: spotNode(claim), why: cell.spotWhy}
	}
	if !read.known {
		return s, nil
	}
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		return s, fmt.Errorf("node %s: cannot tell what is leaving or coming to %s (%w) — the next request will re-ask",
			node.Name, spotNode(claim), err)
	}
	s.leaving = spotLeaving(rows, spotNode(claim), claim.CoreNodeName) > 0
	s.coming = spotComing(rows, claim, read.inbound)
	return s, nil
}

// spotUnread is a REQUEST refused because the bins table cannot answer for its
// line's kept spot (why: Actable's reason, or NotActableUnwatched). The sweep
// logs it and asks again on its next pass; a person's press is held until a
// keeper pass reads the spot (answerLocked, fireHeldLocked).
type spotUnread struct{ node, spot, why string }

func (err *spotUnread) Error() string {
	return fmt.Sprintf("node %s: keep-staged spot %s cannot be read (%s) — nothing is ordered until Core says what stands there",
		err.node, err.spot, err.why)
}

// requestClaim is the claim a REQUEST builds its plan from, for both roles, and
// whether that plan takes the spare. claim is the one the request would build
// from (its evac destination already adjusted). The spare when it stands, the
// market when it does not: when the request takes the spare (takesSpare) the
// swap is built from claim, so every leg that fetches a carrier fetches it from
// the spot (refillPickup); otherwise from claim without its spot (withoutSpot),
// the swap a line with no spot runs. A REQUEST orders nothing for the spot
// either way; the keeper refills it when it reads it bare (decideSpot).
// takesComingSpare then asks whether that market swap should wait for a spare
// already on its way instead.
func requestClaim(claim *processes.NodeClaim, s spotAtRequest) (*processes.NodeClaim, bool) {
	if spotNode(claim) == "" {
		return claim, false
	}
	if s.takesSpare(claim) {
		return claim, true
	}
	return withoutSpot(claim), false
}

// withoutSpot is a copy of a claim that keeps no spare: the claim a REQUEST
// builds from when it does not take one (requestClaim).
func withoutSpot(c *processes.NodeClaim) *processes.NodeClaim {
	cp := *c
	cp.KeepStagedNode = ""
	return &cp
}

// takesComingSpare says a swap built without the spare should take the spare
// that is coming instead. A keep-staged claim may name its spot as its inbound
// staging, and the market swap stages its carrier there: with a refill about to
// land on it, the two could not both be set down, and the keeper waits for a
// leg that drops on the spot, so they would hold each other. Taking the coming
// spare orders nothing new; Core holds the pickup until it lands. A swap that
// does not stage on the spot fetches from the market. A bin standing on the
// spot is no refusal: Core holds a market swap staging there queued (dropoff
// occupied) until the bin is lifted, and a bin that is not the spare the
// keeper takes home past it (decideSpot).
// PIN: TestKeepStagedRequest_ASpareOnItsWayIsWaitedFor, TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap
func takesComingSpare(claim *processes.NodeClaim, s spotAtRequest, d *SwapDispatch) bool {
	if d == nil || spotNode(claim) == "" || !s.read.known || s.coming == 0 {
		return false
	}
	for _, o := range d.Orders {
		if drops, _ := spotSteps(o.Steps, spotNode(claim)); drops {
			return true
		}
	}
	return false
}

// spotSteps reports whether a leg's steps drop onto the spot, and whether they
// pick up from it.
func spotSteps(steps []protocol.ComplexOrderStep, spot string) (drops, lifts bool) {
	for _, s := range steps {
		if s.Node != spot {
			continue
		}
		switch s.Action {
		case protocol.ActionDropoff:
			drops = true
		case protocol.ActionPickup:
			lifts = true
		}
	}
	return drops, lifts
}

// legAtSpot is what one live leg says about the spot, by its steps and its
// status: drops when it holds a carrier there (holdsOnSpot), or sets one down
// there and either is past Core's queue or lifts there first (a robot may be
// on its way, or the plan may hold the bin standing there); queued when it
// sets its carrier down there before lifting anything there and Core holds it
// queued (protocol.IsWaiting), which leaves the standing bin to the keeper:
// Core keeps the leg's drop there blocked while the bin stands, and plans no
// lift of it.
// PIN: TestLegAtSpot, TestScenario_KeepStagedWrongSpare_TakenHomePastTheLinesQueuedSwap (integration, Core's take-home)
func legAtSpot(status protocol.Status, steps []protocol.ComplexOrderStep, spot string) (drops, queued bool) {
	if holdsOnSpot(steps, spot) {
		return true, false
	}
	setsDown, liftsFirst := false, false
	for _, s := range steps {
		if s.Node != spot {
			continue
		}
		switch s.Action {
		case protocol.ActionDropoff:
			setsDown = true
		case protocol.ActionPickup:
			liftsFirst = liftsFirst || !setsDown
		}
	}
	switch {
	case !setsDown:
		return false, false
	case liftsFirst || !protocol.IsWaiting(status):
		return true, false
	}
	return false, true
}

// holdsOnSpot reports whether a leg lifts a carrier at the spot and then waits
// there with it: a tool change taking the kept spare as its incoming bin holds
// it on the spot until Tooling done (toolChangeTrip.bringAndHold where it
// clears the position, holdSpareInbound where it adds one). The spot reads
// empty from the lift on, and the robot still stands on it with the bin.
func holdsOnSpot(steps []protocol.ComplexOrderStep, spot string) bool {
	lifted := false
	for _, s := range steps {
		if s.Node != spot {
			if s.Action == protocol.ActionDropoff {
				lifted = false
			}
			continue
		}
		switch s.Action {
		case protocol.ActionPickup:
			lifted = true
		case protocol.ActionWait:
			if lifted {
				return true
			}
		}
	}
	return false
}

// applySpotPlan makes the keeper's orders for spot: the take-home of a bin
// that is not its spare (takeSpotBinHome), and the refills of claim c (nil
// for a spot no claim keeps, which is refilled by nothing). Each refill is
// attributed to the line (process_node_id), written into no runtime slot and
// linked to no changeover task, and auto-confirms, because nobody receives a
// carrier onto a staging node.
//
// A failure here is logged, and the next decision point — the sweep's keeper,
// a lift at the spot, the next order of the line to end, or the spot's row
// changing in the bins copy — re-reads the spot and asks again.
func (e *Engine) applySpotPlan(node *processes.Node, spot string, c *processes.NodeClaim, plan spotPlan, origin ordermgr.Origin) {
	if plan.home != 0 {
		e.takeSpotBinHome(node, spot, plan.homeCarries, plan.home, origin)
	}
	if c == nil {
		return
	}
	e.refillSpot(node, c, plan.refills, origin)
	if plan.refills > 0 {
		e.logFn("keep-staged: node %s spot %s: refills=%d", node.Name, spotNode(c), plan.refills)
	}
}

// takeSpotBinHome asks Core to take the bin binID, standing on spot, home where
// Core chooses (orders.Manager.CreateTakeHomeOrder), saying what it carries
// (blank for an empty). Core takes that bin or none, and refuses one another
// order holds or one with no home; the refusal ends the row, which the keeper
// reads (refusedHome). Attributed to node, the line whose spot it was.
func (e *Engine) takeSpotBinHome(node *processes.Node, spot, carried string, binID int64, origin ordermgr.Origin) {
	nodeID := node.ID
	if _, err := e.orderMgr.CreateTakeHomeOrder(&nodeID, spot, carried, binID, origin); err != nil {
		e.logFn("keep-staged: node %s: take bin %d on %s home: %v", node.Name, binID, spot, err)
		return
	}
	e.logFn("keep-staged: node %s: bin %d on %s is not its spare — Core takes it home", node.Name, binID, spot)
}

// refillSpot sends n plain retrieves from the claim's inbound source to its
// spot, for what the claim's carrier carries (carriesEmpty). Attributed to the
// claim's line and auto-confirmed.
func (e *Engine) refillSpot(node *processes.Node, c *processes.NodeClaim, n int, origin ordermgr.Origin) {
	nodeID := node.ID
	for i := 0; i < n; i++ {
		if _, err := e.carrierToPosition(nodeID, c, spotNode(c), 1, origin); err != nil {
			e.logFn("keep-staged: node %s: refill %d/%d for %s: %v", node.Name, i+1, n, spotNode(c), err)
		}
	}
}
