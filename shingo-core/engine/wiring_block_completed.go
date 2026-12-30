// wiring_block_completed.go: the EventBlockCompleted handler. The poller and
// the simulator fire it when one block of a running order finishes. What a
// block was is read from Core's own record (finishedAction). A pickup moves its
// row's cart to _TRANSIT, freeing the source slot; a dropoff mid-order, or into
// a lane, lands its cart at the slot and gives the lane back
// (handleStoreBlockCompleted); a final delivery anywhere else waits for the
// whole order (handleOrderDelivered); a wait counts its step. Replays are safe:
// BinService.Lift moves nothing for a bin already at _TRANSIT, and the tote hook
// runs only on a lift that moved one.

package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/telemetry"
)

// handleBlockCompleted is called from wiring.go's EventBlockCompleted
// subscription. Routes the block by what Core sent it to do (finishedAction)
// and drives the corresponding bin lifecycle transition: pickups free the
// source slot (→ _TRANSIT), dropoffs mid-order or into a lane record the bin at
// its slot immediately.
func (e *Engine) handleBlockCompleted(ev BlockCompletedEvent) {
	// The order, read once for the leg, the count and the record below. nil
	// when it cannot be read: the leg is still recorded, without its robot.
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		order = nil
	}
	action := e.finishedAction(ev, order)
	// Record the leg before routing it. A block already recorded is a replay
	// (a restarted poller reports every finished block again) and is counted
	// once; the bin handlers below see it again and are idempotent on the
	// bin's own state.
	fresh := e.recordBlockLeg(ev, order, action)
	if action == protocol.ActionDropoff {
		e.handleStoreBlockCompleted(ev, fresh)
		return
	}
	if fresh {
		e.countStepDone(ev, order, action)
	}
	if action == protocol.ActionPickup {
		e.handlePickupBlockCompletedFor(ev, order, fresh)
	}
}

// finishedAction is what a finished block was sent to do: the action the
// order's record (orders.block_actions) names for its block id. No statement:
// the record rides the order's own read.
//
//   - An order whose record is NULL was sent before the record existed, so its
//     blocks are read by their binTask names, the rule every block was read by
//     until then (legacyBlockAction), for the order's whole life. So is an
//     order that could not be read: there is no record to read.
//   - A block the record does not name is no step's: it moves nothing and
//     counts nothing, its leg row is still written, and it says so.
func (e *Engine) finishedAction(ev BlockCompletedEvent, order *orders.Order) string {
	if order == nil || order.BlockActions == nil {
		return legacyBlockAction(ev.BinTask)
	}
	action, ok := order.BlockActions[ev.BlockID]
	if !ok {
		e.logFn("block: order %d block %s @ %s (binTask=%s) finished and the order's record of what it sent does not name it; nothing moved, nothing counted",
			order.ID, ev.BlockID, ev.Location, ev.BinTask)
	}
	return action
}

// BlockLegState is the mission_events.new_state marker for a per-block
// completion. It is not a vendor OrderState value: these rows are a finer
// grain than the order transitions beside them, so a reader filtering on
// vendor states skips them and one that wants legs selects exactly this.
// Exported so the mission page recognises a leg row (is_leg on the event
// view) without spelling the string: put through seerrds.MapState, a leg's
// new_state would take the unrecognised-value arm, read as "dispatched" and
// log a line.
const BlockLegState = "BLOCK_FINISHED"

// blockLeg is the per-block record stored in mission_events.blocks_json.
// Epoch seconds, verbatim from the vendor; DurationSeconds is derived and 0
// when either endpoint is missing. Action is what the handler read the block as
// (finishedAction); nil on a leg written before legs carried it, which its
// readers read by the block's name (LegBlocks).
type blockLeg struct {
	BlockID         string  `json:"blockId"`
	Location        string  `json:"location"`
	BinTask         string  `json:"binTask"`
	Action          *string `json:"action,omitempty"`
	StartTime       int64   `json:"startTime"`
	TerminateTime   int64   `json:"terminateTime"`
	DurationSeconds int64   `json:"durationSeconds"`
}

// LegBlock is one block of a BLOCK_FINISHED leg row as its readers outside
// the handler need it: where it finished and what it did.
type LegBlock struct {
	Location string
	Action   string
}

// LegBlocks reads a leg row's blocks_json: each block's location and the
// action recorded with it, or, for a leg written before legs carried one, the
// action legacyBlockAction reads its binTask as. Its readers: the stranded
// sweep's pickup leg (pickupAt), soakstat's bin residence check and the
// mission page.
func LegBlocks(blocksJSON string) ([]LegBlock, error) {
	var legs []blockLeg
	if err := json.Unmarshal([]byte(blocksJSON), &legs); err != nil {
		return nil, err
	}
	out := make([]LegBlock, 0, len(legs))
	for _, l := range legs {
		action := legacyBlockAction(l.BinTask)
		if l.Action != nil {
			action = *l.Action
		}
		out = append(out, LegBlock{Location: l.Location, Action: action})
	}
	return out, nil
}

// countStepDone advances the order's steps_done when the block finished the
// plan's next open step (domain.StepsDoneAfter), the block's action being what
// finishedAction read it as: one write for such a block, none for any other. The
// route strip reads where the robot is from it, and
// TestBlockFinished_EveryBlockSentReachesTheSubscriber is why it can: every
// block the dispatcher sends reaches this handler as FINISHED. Best-effort,
// like the leg: a lost count draws the robot a stop behind until its next
// block, and must never stop a bin from moving.
func (e *Engine) countStepDone(ev BlockCompletedEvent, order *orders.Order, action string) {
	if order == nil {
		return
	}
	n, ok := domain.StepsDoneAfter(order, ev.Location, action)
	if !ok || n <= order.StepsDone {
		return
	}
	if err := e.db.AdvanceOrderStepsDone(order.ID, n); err != nil {
		e.logFn("route: count %d steps done for order %d: %v", n, order.ID, err)
	}
}

// recordBlockLeg writes one mission_events row per completed block, with the
// action the handler read the block as, so its readers do not read the
// block's name for it (LegBlocks). It reports whether the block is new: false
// only when the order already has the block's row (a replay of a block
// counted before). A row that cannot be written counts as new, so a lost
// telemetry row does not stop a step from counting, and a failure logs and
// returns, so it does not stop the bin from moving.
func (e *Engine) recordBlockLeg(ev BlockCompletedEvent, order *orders.Order, action string) bool {
	leg := blockLeg{
		BlockID:       ev.BlockID,
		Location:      ev.Location,
		BinTask:       ev.BinTask,
		Action:        &action,
		StartTime:     ev.StartTime,
		TerminateTime: ev.TerminateTime,
	}
	// Only derive a duration from two real endpoints. A vendor that reports
	// neither leaves this 0, which reads as "unknown" — not as "instant".
	if ev.StartTime > 0 && ev.TerminateTime >= ev.StartTime {
		leg.DurationSeconds = ev.TerminateTime - ev.StartTime
	}

	blocks, err := json.Marshal([]blockLeg{leg})
	if err != nil {
		e.logFn("telemetry: marshal block leg for order %d: %v", ev.OrderID, err)
		return true
	}

	// The robot comes from the order: block events carry no vehicle
	// (BlockCompletedEvent), so without it every leg row would have a blank
	// robot_id and the per-robot leg breakdown would be empty.
	robotID := ""
	if order != nil {
		robotID = order.RobotID
	}

	detail := fmt.Sprintf("block %s @ %s (binTask=%s)", ev.BlockID, ev.Location, ev.BinTask)
	if leg.DurationSeconds > 0 {
		detail += fmt.Sprintf(" took %ds", leg.DurationSeconds)
	}

	fresh, err := e.db.InsertBlockLeg(&telemetry.Event{
		OrderID:       ev.OrderID,
		VendorOrderID: ev.VendorOrderID,
		RobotID:       robotID,
		BlocksJSON:    string(blocks),
		ErrorsJSON:    "[]",
		Detail:        detail,
	}, BlockLegState, ev.BlockID)
	if err != nil {
		e.logFn("telemetry: record block leg for order %d: %v", ev.OrderID, err)
		return true
	}
	return fresh
}

// handlePickupBlockCompleted drives the cart a pickup block lifted onto the
// synthetic _TRANSIT node so the source slot frees immediately — the
// slot-vacancy signal queued orders need to unblock.
func (e *Engine) handlePickupBlockCompleted(ev BlockCompletedEvent) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		order = nil
	}
	e.handlePickupBlockCompletedFor(ev, order, true)
}

// handlePickupBlockCompletedFor is handlePickupBlockCompleted with the order
// already read (handleBlockCompleted reads it once for the leg, the count and
// this). An order that could not be read lifts nothing: its carts are not
// known, and a wrong cart on _TRANSIT is worse than a late one. fresh: the block
// is no replay, so it can find a cart a person's set-down left lost.
func (e *Engine) handlePickupBlockCompletedFor(ev BlockCompletedEvent, order *orders.Order, fresh bool) {
	if order == nil {
		e.logFn("transit: order %d block %s @ %s — the order could not be read; nothing lifted",
			ev.OrderID, ev.BlockID, ev.Location)
		return
	}
	bin, stepIndex, fromNodeID, ok := e.resolvePickupBinRow(order, ev.Location)
	if !ok && fresh {
		bin, stepIndex, ok = e.foundByItsLift(order, ev.Location)
	}
	if !ok {
		e.logFn("transit: order %d block %s @ %s — no cart of this order stands here to lift; it moves to its drop at delivery",
			ev.OrderID, ev.BlockID, ev.Location)
		return
	}

	// Tell the Edge of every pickup; it no-ops on an order it does not track.
	// The lift and its notice are one transaction (BinService.Lift). The
	// order's station is materialNotice's; the lift adds the stations claiming
	// the seat left (service.pickupStations).
	notice := service.PickupNotice{OrderID: ev.OrderID, Location: ev.Location}
	notice.Station, notice.OrderUUID, _ = e.materialNotice(order)
	binID := bin.ID
	lift, err := e.binService.Lift(binID, notice)
	if err != nil {
		e.logFn("transit: lift bin %d for order %d: %v", binID, ev.OrderID, err)
		return
	}
	if lift.Moved {
		e.deriveTotesAtLift(bin, order, ev.OrderID)
	}

	e.dbg("transit: bin %d entered _TRANSIT (order %d, block %s @ %s, step %d)",
		binID, ev.OrderID, ev.BlockID, ev.Location, stepIndex)

	e.Events.Emit(Event{Type: EventBinEnteredTransit, Payload: BinEnteredTransitEvent{
		BinID:      binID,
		OrderID:    ev.OrderID,
		FromNodeID: fromNodeID,
		StepIndex:  stepIndex,
	}})
}

// deriveTotesAtLift writes what a tote press build drew from the cart outside
// it, when that cart has just been lifted (store.DB.DeriveTotesAtLift). It acts
// only on a cart with no part and a count of totes, judged on the row the lift
// already read, so any other lift (every lift at a plant that sets no tote
// numbers) costs no statement. It runs after the lift has committed, in its
// own transaction: a failure is logged and never fails the lift, its notice or
// the transit event. Pins: TestToteLift_* (tote_lift_docker_test.go).
func (e *Engine) deriveTotesAtLift(bin *bins.Bin, order *orders.Order, orderID int64) {
	if bin.PayloadCode != "" || bin.TotesOnCart == nil || bin.NodeName == "" {
		return
	}
	sibling := ""
	if order != nil {
		sibling = order.SiblingOrderUUID
	}
	if err := e.db.DeriveTotesAtLift(bin.ID, orderID, bin.NodeName, *bin.TotesOnCart, sibling); err != nil {
		e.logFn("totes: derive at the lift of bin %d off %s for order %d: %v", bin.ID, bin.NodeName, orderID, err)
	}
}

// resolvePickupBin is resolvePickupBinRow for an order by id, answering with
// the bin's id. It reads the order; the block handler passes the one it read.
func (e *Engine) resolvePickupBin(orderID int64, location string) (binID int64, stepIndex int, fromNodeID int64, ok bool) {
	order, err := e.db.GetOrder(orderID)
	if err != nil || order == nil {
		return 0, 0, 0, false
	}
	bin, stepIndex, fromNodeID, ok := e.resolvePickupBinRow(order, location)
	if !ok {
		return 0, 0, 0, false
	}
	return bin.ID, stepIndex, fromNodeID, true
}

// resolvePickupBinRow is the cart a pickup block at location lifts (its row as
// it stood before the lift), the plan step that lifts it, and the node it
// leaves: of the rows whose pick step is at location (domain.StepNode), the
// earliest whose cart is still recorded there, in one statement. A cart
// recorded elsewhere (a replayed pickup) is not lifted: a lift writes
// last_lift_at, which releases a vacate hold (bins.LeftSince). An ended order
// still lifts, since the poller diffs blocks before it checks the order
// (rds/poller.go), and the cart lands on _TRANSIT for the stranded sweep. A
// pickup with no row here lifts the one cart claimed here (appendedLift).
// PIN: TestPickupBlock_FallbackDoesNotLiftABinRecordedElsewhere
func (e *Engine) resolvePickupBinRow(order *orders.Order, location string) (bin *bins.Bin, stepIndex int, fromNodeID int64, ok bool) {
	// Trim only — NOT case-fold; case mismatch is a real config error. The
	// location is an un-normalized RDS vendor string (same contract as
	// shingo-edge/engine/handler_bin_picked_up.go).
	loc := strings.TrimSpace(location)
	if loc == "" {
		return nil, 0, 0, false
	}
	var ids []int64
	pickOf := map[int64]int{}
	for _, c := range order.Carts {
		if c.PickStep == nil || *c.PickStep < 0 || strings.TrimSpace(domain.StepNode(order, *c.PickStep)) != loc {
			continue
		}
		if _, seen := pickOf[c.BinID]; !seen {
			ids = append(ids, c.BinID)
			pickOf[c.BinID] = *c.PickStep
		}
	}
	standing, err := e.db.BinsStandingAt(ids, order.ID, loc)
	if err != nil {
		e.logFn("transit: order %d pickup @ %s — read its carts there: %v", order.ID, loc, err)
		return nil, 0, 0, false
	}
	if len(ids) == 0 {
		return e.appendedLift(order, loc, standing)
	}
	if len(standing) == 0 {
		e.logCartsElsewhere(order, loc, ids)
		return nil, 0, 0, false
	}
	b := standing[0]
	from := int64(0)
	if b.NodeID != nil {
		from = *b.NodeID
	}
	return b, pickOf[b.ID], from, true
}

// logCartsElsewhere names, for a pickup its rows place at loc, where each of
// those carts is recorded instead: a replayed pickup, or a cart moved by hand
// since the plan was made. One read, on this failure path only.
func (e *Engine) logCartsElsewhere(order *orders.Order, loc string, ids []int64) {
	for _, id := range ids {
		b, err := e.db.GetBin(id)
		if err != nil || b == nil {
			e.logFn("transit: order %d pickup @ %s — its row lifts bin %d here and the bin could not be read (%v); nothing lifted",
				order.ID, loc, id, err)
			continue
		}
		e.logFn("transit: order %d pickup @ %s — its row lifts %s here, and %s is recorded on %s; nothing lifted",
			order.ID, loc, b.Label, b.Label, b.NodeName)
	}
}

// appendedLift is a pickup at a node where the order has no row: exactly one of
// its claimed carts stands there, and its lift's row is written now. Zero or
// several is not a lift this handler can name.
func (e *Engine) appendedLift(order *orders.Order, loc string, claimed []*bins.Bin) (*bins.Bin, int, int64, bool) {
	if len(claimed) != 1 {
		if len(claimed) > 1 {
			e.logFn("transit: order %d pickup @ %s — no row lifts here and %d of its claimed carts stand here; nothing lifted",
				order.ID, loc, len(claimed))
		}
		return nil, 0, 0, false
	}
	b := claimed[0]
	steps := domain.OrderPlan(order)
	rowed := map[int]bool{}
	for _, c := range order.Carts {
		if c.PickStep != nil {
			rowed[*c.PickStep] = true
		}
	}
	pick := -1
	for i, s := range steps {
		if s.Action == protocol.ActionPickup && !rowed[i] && strings.TrimSpace(s.Node) == loc {
			pick = i
			break
		}
	}
	if pick < 0 {
		e.logFn("transit: order %d pickup @ %s — its plan has no pickup here without a row; cart %d not lifted",
			order.ID, loc, b.ID)
		return nil, 0, 0, false
	}
	if err := e.db.RecordAppendedLift(order, b.ID, pick); err != nil {
		e.logFn("transit: order %d pickup @ %s — record the lift of cart %d: %v", order.ID, loc, b.ID, err)
		return nil, 0, 0, false
	}
	from := int64(0)
	if b.NodeID != nil {
		from = *b.NodeID
	}
	return b, pick, from, true
}

// handleStoreBlockCompleted is a finished dropoff block: it records the cart
// where it was set down, counts the step when the block is fresh, then gives
// back the lane. In that order: a step counted with its cart unrecorded reads as
// nothing there and nothing coming (settingDownSQL), and a lane freed with its
// cart unrecorded reads empty at that slot, so the pass that follows this event
// would let a pull in for a cart behind it. The release keeps the
// lane when the cart could not be recorded here (Dispatcher.ReleaseLaneOccupancy),
// and the order's settle records it and asks again (applyBinArrivalForOrder).
// PIN: TestStoreBlock_TheLaneIsFreedOnceItsCartIsRecorded
// PIN: TestStoreBlock_ACartItCouldNotRecordKeepsTheLaneUntilTheSettle
func (e *Engine) handleStoreBlockCompleted(ev BlockCompletedEvent, fresh bool) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil || order == nil {
		return
	}
	location := strings.TrimSpace(ev.Location)
	e.recordSetDown(order, ev, location)
	if fresh {
		e.countStepDone(ev, order, protocol.ActionDropoff)
	}
	// Release the order's inbound hold on the drop lane as soon as the dropoff
	// completes: a simple store's final drop has no later block to release it
	// at. A no-op when the gate is off or the drop is not into a lane.
	e.dispatcher.ReleaseInboundLaneForOrder(ev.OrderID, location)
	// The robot has set its cart down, so it is out of the lane it was working.
	// The exit release rides the pickup (HandleTransitForLaneGate); this one is
	// for an order that places into a lane, which never takes the pickup path
	// for it.
	e.dispatcher.ReleaseLaneOccupancy(ev.OrderID)
	// The lane just freed, so re-drive the parent now: a leg's occupancy ends
	// at its dropoff but the order ends later, and this is what puts a second
	// leg into the lane while the first drives back. Safe to call spuriously:
	// AdvanceCompoundOrder refuses a child whose lane is occupied or that
	// already carries a VendorOrderID.
	if order.ParentOrderID != nil {
		if err := e.dispatcher.AdvanceCompoundOrder(*order.ParentOrderID); err != nil {
			e.logFn("engine: advance compound %d after a leg cleared its lane: %v", *order.ParentOrderID, err)
		}
	}
}

// recordSetDown lands a cart at its slot the moment its dropoff block finishes,
// the store dual of the pickup's _TRANSIT move. Without it a cart stays on
// _TRANSIT until the whole order finishes: the slot reads empty, a mid-flight
// cancel strands the cart, and another order can store into the occupied slot
// or be sent past it. Two kinds of set-down land here:
//
//   - a final drop into a lane's slot (landFinalInLane), because other robots
//     read that lane: the order's delivery, its claim handed off with it;
//   - a drop the order is not finished at, its claim kept
//     (ApplyIntermediateStore), and only a set-down a row names with its cart in
//     hand (resolveDropoffBin).
//
// A final delivery anywhere else is left to handleOrderDelivered, whose settle
// announces it to the Edge with the order's end. A replay is a no-op: a cart
// already set down is at its slot, or not in hand.
// PIN: TestHandleStoreBlockCompleted_RecordsIntermediateStore
// PIN: TestHandleStoreBlockCompleted_SkipsFinalDelivery
func (e *Engine) recordSetDown(order *orders.Order, ev BlockCompletedEvent, location string) {
	if location == "" {
		return
	}
	if location == strings.TrimSpace(order.DeliveryNode) && e.landFinalInLane(order, location) {
		return
	}

	binID, ok := e.resolveDropoffBin(order, location)
	if !ok {
		e.dbg("transit: order %d dropoff block %s @ %s — no in-flight claimed bin matched; store recorded at order FINISHED instead",
			ev.OrderID, ev.BlockID, ev.Location)
		e.noteUnannouncedLineRebind(order, location)
		return
	}

	destNode, err := e.db.GetNodeByDotName(location)
	if err != nil || destNode == nil {
		e.logFn("transit: order %d store dropoff @ %s — dest node lookup failed: %v", ev.OrderID, ev.Location, err)
		return
	}

	staged := e.resolveNodeStaging(destNode)
	// The cart leaves _TRANSIT, a real node, so the event says so: _TRANSIT
	// resolves to no CMS boundary (material.FindCMSBoundary) and no lane
	// (LaneForNode), and the other subscribers read PayloadCode or nothing.
	// PIN: TestHandleStoreBlockCompleted_IntermediateDropoffCarriesRealFromNode
	transit, terr := e.db.GetNodeByDotName(domain.TransitNodeName)
	if terr != nil || transit == nil {
		e.logFn("transit: order %d dropoff @ %s — cannot resolve %s for the From side: %v",
			order.ID, location, domain.TransitNodeName, terr)
		return
	}
	// Not the delivery: landFinalInLane or the order's FINISHED settle has every
	// drop at the delivery node. So the order may come back for this bin and
	// keeps its claim; handing it off here is what stranded these bins at
	// _TRANSIT (see ApplyIntermediateStore).
	evicted, err := e.binService.ApplyIntermediateStore(binID, destNode.ID, staged, nil, order.ID)
	if err != nil {
		e.logFn("transit: order %d intermediate store arrival bin %d -> %s: %v", order.ID, binID, ev.Location, err)
		return
	}
	e.noteEvictedGhosts(evicted, "intermediate store", binID, ev.Location)

	e.dbg("transit: bin %d stored at %s on dropoff (order %d, block %s) — slot now reflects the physical bin",
		binID, ev.Location, order.ID, ev.BlockID)

	updated, uerr := e.db.GetBin(binID)
	if uerr != nil {
		e.logFn("transit: get bin %d after intermediate store arrival: %v", binID, uerr)
	}
	if updated != nil {
		// A contained part diverted at an interior drop lands here, not on the
		// finished path: it is held where it lands (containment_arrival.go).
		e.stampContainmentArrival(binID, destNode, updated.PayloadCode, "intermediate store")
		e.Events.Emit(Event{Type: EventBinUpdated, Payload: BinUpdatedEvent{
			Action:      BinActionMoved,
			BinID:       updated.ID,
			PayloadCode: updated.PayloadCode,
			FromNodeID:  transit.ID,
			ToNodeID:    destNode.ID,
			NodeID:      destNode.ID,
			RobotID:     order.RobotID,
			OrderID:     order.ID,
		}})

		// The Edge hears of this placement from the landing
		// ApplyIntermediateStore wrote in the move's transaction
		// (service.announceLanding), addressed to the node's station or the
		// order's: for a single_robot swap's fresh carrier on the line it is
		// the only bind (docs/order-lifecycle.md, "Departed legs and cell-done").
	}
}

// landFinalInLane settles, at its dropoff block, the cart an order set down at
// its delivery node when that node is a lane's slot: the settle FINISHED runs
// (settleCarts), for that cart, so the slot's record, the order's claim on the
// cart and its hold on the slot change together and before the lane is given
// back. The order's own FINISHED then finds the cart at its drop. It reports
// whether the set-down is dealt with: recorded here, refused or failed here, or
// left to FINISHED because the delivery node is not in a lane. false is a
// set-down in a lane that is not the cart's last (finalCartAt), which the caller
// records as one the order may come back from.
func (e *Engine) landFinalInLane(order *orders.Order, location string) bool {
	node, err := e.db.GetNodeByDotName(location)
	if err != nil || node == nil {
		e.logFn("transit: order %d final dropoff @ %s — node lookup failed: %v", order.ID, location, err)
		return true
	}
	lane, err := e.db.LaneOf(node)
	if err != nil {
		e.logFn("transit: order %d final dropoff @ %s — its lane could not be read: %v", order.ID, location, err)
		return true
	}
	if lane == nil {
		return true
	}
	cart, ok := e.finalCartAt(order, location)
	if !ok {
		return false
	}
	e.settleCarts(order, []domain.Cart{cart})
	return true
}

// finalCartAt is the cart the order leaves at location, when the finished block
// there can only be that set-down: the one row dropping there is a cart's last
// drop, wherever Core's record has the cart (its lift may have gone unseen, and
// FINISHED would place it from there too). With several rows dropping there the
// cart in hand says which (resolveDropoffBin), and a cart that drops there twice
// is not named.
func (e *Engine) finalCartAt(order *orders.Order, location string) (domain.Cart, bool) {
	rows := order.CartsSettingDownAt(location)
	if len(rows) == 0 {
		return domain.Cart{}, false
	}
	bin := rows[0].BinID
	if len(rows) > 1 {
		var ok bool
		if bin, ok = e.resolveDropoffBin(order, location); !ok {
			return domain.Cart{}, false
		}
	}
	times := 0
	for _, r := range rows {
		if r.BinID == bin {
			times++
		}
	}
	for _, f := range order.FinalDrops() {
		if times == 1 && f.BinID == bin && strings.TrimSpace(domain.StepNode(order, *f.DropStep)) == location {
			return f, true
		}
	}
	return domain.Cart{}, false
}

// lineRebindUnannouncedAction is the recovery_actions verb for a line placement
// whose rebind announcement Core could not send.
const lineRebindUnannouncedAction = "line_rebind_unannounced"

// noteUnannouncedLineRebind makes resolveDropoffBin's decline audible when the
// declined dropoff is the order's own process node. A single_robot consume
// swap places the fresh carrier on the line as an intermediate dropoff, and
// the rebind rides the landing ApplyIntermediateStore writes, so a decline
// (the cart's lift never recorded, or it was set down already) leaves the cell
// with a full carrier and nothing bound, with only a debug line. The alarm is a
// recovery_actions row, Core's durable "should have happened and did not"
// surface, carrying the Edge's DeliveredNotBound instruction: no Core-to-Edge
// alarm subject exists to carry that family. A decline at a staging or market
// slot is ordinary (the order comes back for that cart) and stays at debug.
// PIN: TestSingleRobotSwap_UnresolvedLineRebindRaisesAnAlarm
// PIN: TestStoreBlockDecline_AtAStagingSlotStaysQuiet
func (e *Engine) noteUnannouncedLineRebind(order *orders.Order, location string) {
	if order == nil || order.ProcessNode == "" || location != order.ProcessNode {
		return
	}
	detail := fmt.Sprintf(
		"order %d placed a bin at %s but Core could not resolve WHICH bin it set down "+
			"(no single claimed bin at _TRANSIT), so no rebind was announced to the edge. "+
			"The cell may now hold a carrier with nothing bound to it. "+
			"Record Count on the bin tab to bind it",
		order.ID, location)
	e.logFn("transit: REBIND NOT ANNOUNCED — %s", detail)
	if err := e.db.RecordRecoveryAction(lineRebindUnannouncedAction, "order", order.ID, detail, "system"); err != nil {
		e.logFn("transit: record unannounced-rebind alarm for order %d: %v", order.ID, err)
	}
}

// resolveDropoffBin finds the cart this order just set down at location: the
// cart of the order's row whose drop step happens there, claimed by the order
// and in the robot's hands (on _TRANSIT or a robot's carrier node). Which cart
// is in the forks is a fact about the plant (bins.InHandAmong), not stamped
// on the row: of two candidates in hand, the one lifted last is being set
// down. One statement, none when the plan sets nothing down here. It fails
// closed: no candidate in hand places nothing, and the order-FINISHED path
// still catches the honest case. A cart already set down is not in hand, so
// the caller is idempotent against replayed block events.
// PIN: TestHandleStoreBlockCompleted_StagingDropResolvesThroughItsRow
func (e *Engine) resolveDropoffBin(order *orders.Order, location string) (int64, bool) {
	loc := strings.TrimSpace(location)
	var ids []int64
	for _, c := range order.CartsSettingDownAt(loc) {
		ids = append(ids, c.BinID)
	}
	if len(ids) == 0 {
		e.dbg("transit: order %d dropoff @ %s — no row of this order sets a cart down here", order.ID, loc)
		return 0, false
	}
	bin, ok, err := e.db.CartInHandAmong(ids, order.ID)
	if err != nil {
		e.logFn("transit: order %d dropoff @ %s — read which of its carts is in hand: %v", order.ID, loc, err)
		return 0, false
	}
	if !ok {
		e.dbg("transit: order %d dropoff @ %s — none of carts %v is in hand under this order", order.ID, loc, ids)
	}
	return bin, ok
}

// legacyBlockAction is the action a block of binTask did, read from its name:
// the rule finished blocks were read by before Core recorded what it sent
// (orders.block_actions). Its readers: finishedAction, for an order whose
// block_actions is NULL (sent before v179, or unreadable), for that order's
// life; and LegBlocks, for a leg row written before legs carried their action.
// Pickup: one of the exact names, or a name holding "load" or "pick" and none
// of "unload", "drop", "release"; dropoff: an exact name or one holding one of
// those three; wait: Wait, ignoring case; "" otherwise.
// PIN: TestLegacyBlockAction
func legacyBlockAction(binTask string) string {
	if binTask == "" {
		return ""
	}
	t := strings.ToLower(binTask)
	switch t {
	case "load", "pickup", "pick", "jackload", "jack_load", "fork_load", "rollerload":
		return protocol.ActionPickup
	case "unload", "dropoff", "drop", "jackunload", "jack_unload", "fork_unload", "rollerunload", "release":
		return protocol.ActionDropoff
	case "wait":
		return protocol.ActionWait
	}
	if strings.Contains(t, "unload") || strings.Contains(t, "drop") || strings.Contains(t, "release") {
		return protocol.ActionDropoff
	}
	if strings.Contains(t, "load") || strings.Contains(t, "pick") {
		return protocol.ActionPickup
	}
	return ""
}
