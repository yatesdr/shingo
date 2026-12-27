// carried_bin_recovery.go: asking the robot to put it down. Branch B of
// stranded_transit.go parks a bin on the robot's carrier node while the deck
// reads loaded, and sweepCarriedBins places it when the deck reads empty: a
// watch, which waits for the robot to set the bin down on its own. With the
// carrying order ended, nothing tells the robot to unload, so this file is
// the third exit beside an operator and luck: a real order, pinned to that
// robot, whose whole content is "set the bin down at X". It guesses nothing
// about where the bin is (on that deck); it decides where the bin should go,
// and the ordinary order lifecycle observes where it went.

package engine

import (
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// CarriedBinNotRecoverable explains why no recovery order was created. It is
// returned rather than logged-and-swallowed because the caller is a person: the
// operator who pressed Recover on the bins page is owed the reason, and "ok, no"
// is not one.
//
// Two callers reach it through one door (orderCarriedBinDown): the operator,
// through www/handlers_diagnostics.go's recover_carried_bin action, and the
// watch, whose loaded arm asks the cancel-return policy (cancel_return.go) to
// order a bin down after its order was cancelled or failed; the watch turns a
// refusal into a carried_bin_return_held row.
type CarriedBinNotRecoverable struct {
	BinID  int64
	Reason string
}

func (e *CarriedBinNotRecoverable) Error() string {
	return fmt.Sprintf("bin %d cannot be recovered by order right now: %s", e.BinID, e.Reason)
}

// RecoverCarriedBin is the operator-triggered surface, alongside the other
// recovery actions. The body lives on Engine because it needs the bin service,
// the node service and the robot cache; this is the door.
func (s *RecoveryService) RecoverCarriedBin(binID int64, actor string) (*orders.Order, string, error) {
	return s.engine.RecoverCarriedBin(binID, actor)
}

// RecoverCarriedBin is the bins page's Return button: the person's trigger of
// the chooser the cancel-return watch uses (dispatch.Dispatcher.BinHome). The
// bin goes home, or stays on the deck and the person is told why; an engineer
// who wants it at a specific node has the bin move. It does not ask what the
// watch asks first (maybeReturnCarriedBin): how the bin's order ended, one try
// an episode, the only bin on the deck. The return links to the bin's last
// order when that order is over (recoversTerminalCarrier). The detail is
// returned, naming the robot, the node and the declaration that chose it.
// Every refusal is a *CarriedBinNotRecoverable, a "not now" the caller can retry;
// a home that did not read is none (dispatch.ErrHomeUnread).
func (e *Engine) RecoverCarriedBin(binID int64, actor string) (*orders.Order, string, error) {
	if actor == "" {
		return nil, "", fmt.Errorf("actor is required for a recovery order")
	}
	return e.orderCarriedBinDown(binID, "", onDeckRequest{
		actor:                   actor,
		by:                      dispatch.Person(actor),
		action:                  "carried_bin_recovery_ordered",
		choose:                  e.dispatcher.BinHome,
		recoversTerminalCarrier: true,
	})
}

// onDeckRequest is what differs between the doors that ask a robot to put down
// the bin it is holding. Everything else — the deck check, the stand-down, the
// claim, the robot gate, the uuid, the pin, the dispatch and the audit row — is
// one sequence in orderCarriedBinDown, so the policies cannot drift apart on
// any of it.
//
//	actor     who the audit row names: the operator, for the button;
//	          system:cancel-return for the cancel-return policy.
//	by        who asked (dispatch.Need.By): a person, for the button; Core's own
//	          errand (the zero value) for the cancel-return policy.
//	action    the recovery_actions verb, which says WHICH policy chose the
//	          destination.
//	recovers  the cancelled or failed order this one returns the bin of
//	          (orders.recovers_order_id), when the caller already knows it.
//	recoversTerminalCarrier  link to the carrier the door reads when that
//	          order is over — the button's case, which is handed only a bin.
//	choose    the policy: where this bin goes. It is handed the CARRIER — the
//	          newest order that named the bin and was not itself an on-deck
//	          order — from the read the door makes anyway, so no policy re-reads
//	          it and none can mistake a dead recovery order for the bin's job.
type onDeckRequest struct {
	actor, action           string
	by                      dispatch.Actor
	recovers                *int64
	recoversTerminalCarrier bool
	choose                  func(bin *bins.Bin, carrier *orders.Order) (*nodes.Node, string, error)
}

// orderCarriedBinDown is the door: a vehicle-pinned unload-only order for a bin
// riding a robot's deck, to wherever req.choose says. robotID is the deck the
// caller saw the bin on, or "" for whichever deck it is on now (the button); a
// bin found on another deck is refused. One call at a time across every
// caller (onDeckMu): the policy chooses a slot before the order exists and
// the slot is reserved only further down, so two callers (the button, the
// watch on the robot poll and on the sweep) could choose one slot and the
// second lose its reservation and its bin's one attempt. Nothing inside the
// door calls back into it, and attempts are rare.
// PIN: TestCancelReturn_TwoHostsOnTwoBinsNeverChooseOneSlot
func (e *Engine) orderCarriedBinDown(binID int64, robotID string, req onDeckRequest) (*orders.Order, string, error) {
	e.onDeckMu.Lock()
	defer e.onDeckMu.Unlock()
	bin, err := e.BinService().GetBin(binID)
	if err != nil {
		return nil, "", fmt.Errorf("read bin %d: %w", binID, err)
	}
	// A nil bin with a nil error is "no such row", not a failure to read: it
	// must not reach %w on an operator-facing door.
	if bin == nil {
		return nil, "", fmt.Errorf("bin %d does not exist", binID)
	}
	// Only a bin on a deck: a bin at _TRANSIT is one nobody knows the location
	// of, and an unload pinned to the robot that last carried it would be a
	// guess wearing an order's clothes. That population is the A/B/C
	// inference's.
	if !strings.HasPrefix(bin.NodeName, bins.CarrierNodePrefix) {
		return nil, "", &CarriedBinNotRecoverable{BinID: binID,
			Reason: fmt.Sprintf("it is at %s, not on a robot's deck — a recovery order can only "+
				"ask a robot to put down what it is holding", bin.NodeName)}
	}
	onDeck := strings.TrimPrefix(bin.NodeName, bins.CarrierNodePrefix)
	if onDeck == "" || onDeck == bin.NodeName {
		return nil, "", &CarriedBinNotRecoverable{BinID: binID,
			Reason: fmt.Sprintf("carrier node %q names no robot", bin.NodeName)}
	}
	if robotID != "" && robotID != onDeck {
		return nil, "", &CarriedBinNotRecoverable{BinID: binID,
			Reason: fmt.Sprintf("it is on %s's deck now, not %s's", onDeck, robotID)}
	}
	robotID = onDeck
	// Idempotence first, because it is the more useful sentence: a dispatched
	// recovery order has already claimed the bin, so the claim check below would
	// also refuse a second press, but as a conflict with someone else's work.
	// The same read names the carrier for the policy (onDeckHistory).
	live, carrier, lerr := e.onDeckHistory(binID)
	if lerr != nil {
		return nil, "", fmt.Errorf("read orders for bin %d: %w", binID, lerr)
	}
	if live != nil {
		if !isParkedOnDeckOrder(live) {
			return nil, "", &CarriedBinNotRecoverable{BinID: binID,
				Reason: fmt.Sprintf("recovery order %d is already in flight (%s)", live.ID, live.Status)}
		}
		// A parked one is superseded, not deferred to: an on-deck order
		// waiting before dispatch never ends on its own, and a press is the
		// releaser that wait was promised. Cancelled before the policy runs,
		// because every tier refuses a slot another live order is aimed at;
		// a press that then finds nowhere leaves the bin riding, and says so.
		if cerr := e.cancelParkedOnDeckOrder(live, req.actor); cerr != nil {
			return nil, "", &CarriedBinNotRecoverable{BinID: binID, Reason: cerr.Error()}
		}
		// Re-read: the cancel released the parked order's hold on the bin, and
		// the claim check below must see the bin as it is now.
		if bin, err = e.BinService().GetBin(binID); err != nil || bin == nil {
			return nil, "", fmt.Errorf("re-read bin %d after cancelling parked order %d: %v", binID, live.ID, err)
		}
	}
	if bin.ClaimedBy != nil {
		// Something else owns this bin: two orders moving one bin make a
		// phantom, and the live order has a robot en route.
		return nil, "", &CarriedBinNotRecoverable{BinID: binID,
			Reason: fmt.Sprintf("order %d already holds it", *bin.ClaimedBy)}
	}

	robot, haveRobot := e.GetCachedRobotStatus(robotID)
	if err := robotCanTakeARecoveryOrder(robotID, robot, haveRobot); err != nil {
		return nil, "", &CarriedBinNotRecoverable{BinID: binID, Reason: err.Error()}
	}

	dest, tier, err := req.choose(bin, carrier)
	switch {
	case errors.Is(err, dispatch.ErrHomeUnread):
		return nil, "", err
	case err != nil:
		return nil, "", &CarriedBinNotRecoverable{BinID: binID, Reason: err.Error()}
	}

	carrierNode, err := e.db.GetNodeByName(bin.NodeName)
	if err != nil {
		return nil, "", fmt.Errorf("read carrier node %s: %w", bin.NodeName, err)
	}
	if carrierNode == nil {
		return nil, "", fmt.Errorf("carrier node %s does not exist", bin.NodeName)
	}

	// Station-less: no Edge asked for this order, so no station has a row for
	// it and Build writes it station-unaware (pending -> dispatched). A bin
	// landing at a line is that line's to bind, so its material notices
	// (order.delivered) go to the station whose position it lands on
	// (recoveryStation); a recovery to storage tells nobody.
	need := dispatch.Need{
		Type:     dispatch.OrderTypeMove,
		Quantity: 1,
		// The order is for the bin: its issue holds it softly, and the row's
		// source is the carrier node it sits on, recorded because it is true and
		// the lane and slot machinery take a source, not because a robot goes
		// there: the on-deck plan has no pickup step (plan.UnloadOnlyLegs).
		Cart:        bin.ID,
		By:          req.by,
		PayloadCode: bin.PayloadCode,
		// Pinned to this robot and no other, in the INSERT
		// (dispatch.pinnedVehicleFor says why the intent makes it a pin).
		Robot:        robotID,
		SourceIntent: dispatch.SourceIntentOnDeck,
		// NO_DEMAND: a recovery is Core reconciling its own books with the
		// floor, not a place asking for material, so there is no episode and its
		// absence is not a finding (a blank class is counted by neither surface).
		OriginClass: protocol.OriginClassNoDemand,
		// One uuid for both doors, per (bin, robot): it refuses the second of two
		// concurrent creates at the unique index and makes the button's
		// "already in flight" true of an automatic return too.
		Ref:      recoveryEdgeUUID(binID, robotID),
		Projects: e.recoveryStation(dest),
		Recovers: req.recovers,
	}
	if need.Recovers == nil && req.recoversTerminalCarrier &&
		carrier != nil && protocol.IsTerminal(carrier.Status) {
		need.Recovers = &carrier.ID
	}
	// And its drop, when the policy chose a position one carrier's at a time
	// (dispatch.OneCarrierAt): the drop is then the recovery's window, held
	// from its issue (Need.Window). Another order holding it refuses the
	// recovery with nothing written.
	if held, _ := dispatch.OneCarrierAt(e.db, dest); held {
		need.Window = dest
	}
	// Free the uuid a dead attempt holds. recoveryEdgeUUID is deterministic per
	// (bin, robot), so a terminal order still holding it would make the bin
	// unrecoverable by order for good, and the refusals that end one are the
	// ordinary "not now". Only terminal rows are released, and only their index
	// entry: the row stays as the record of the failed attempt.
	if freed, cerr := e.db.ReleaseTerminalEdgeUUID(need.Ref); cerr != nil {
		// Not fatal: the create below succeeds, or fails on the constraint
		// and names the problem.
		e.dbg("engine: carried bin recovery: release terminal uuid %q for bin %d: %v",
			need.Ref, binID, cerr)
	} else if freed > 0 {
		e.logFn("engine: carried bin recovery: bin %d — freed %d terminal order(s) holding %q "+
			"so this attempt can be created; the earlier attempt(s) failed and their rows are kept",
			binID, freed, need.Ref)
	}
	// The issue is whole at its INSERT, the pin in the row (need.Robot), so it
	// needs no scan lock: a pass that reaches the pending order before its
	// dispatch takes it to the robot it names.
	order, unitErr := e.issueAndDispatchRecovery(need, bin, carrierNode, dest)
	if unitErr != nil {
		return nil, "", unitErr
	}
	// A real order now owns the question: whatever the jack watch froze about
	// where this bin was set down is superseded, and would compete with the
	// order's answer if the order later fails.
	e.forgetDrop(binID)

	// The audit row is part of the unit: its verb says commanded, not deduced
	// (transit_bin_on_robot is the inference's), and which *_ordered verb says
	// which policy chose. The actor is the request's, and the detail carries the
	// robot, the destination and the tier: "why did it go there" is the
	// question a misplaced bin raises.
	detail := fmt.Sprintf("order %d: %s unloads at %s (%s)", order.ID, robotID, dest.Name, tier)
	if aerr := e.db.RecordRecoveryAction(req.action, "bin", binID, detail, req.actor); aerr != nil {
		// Logged, not fatal: the order exists and the robot is about to move,
		// and a live order with no record is worse than a record-less log line.
		e.logFn("engine: carried bin recovery: audit row for bin %d: %v", binID, aerr)
	}
	e.logFn("engine: carried bin recovery: %s", detail)
	return order, detail, nil
}

// issueAndDispatchRecovery is the recovery door's unit: the issue, whole at its
// INSERT (the cart held softly, the robot named in the row: need.Robot), then
// the dispatch in its own call.
func (e *Engine) issueAndDispatchRecovery(need dispatch.Need, bin *bins.Bin, carrierNode, dest *nodes.Node) (*orders.Order, error) {
	binID := bin.ID
	order, _, err := e.dispatcher.IssueOrder(need, plan.Plan{Outcome: plan.OutcomeFound, Bin: bin, Node: carrierNode, Dest: dest})
	if errors.Is(err, reservations.ErrReservationConflict) {
		// Another order holds the bin: nothing was written.
		return nil, &CarriedBinNotRecoverable{BinID: binID, Reason: fmt.Sprintf("bin %d was taken by another order", binID)}
	}
	if errors.Is(err, dispatch.ErrWindowTaken) {
		// Another order holds the drop the policy chose: nothing was written.
		return nil, &CarriedBinNotRecoverable{BinID: binID, Reason: err.Error()}
	}
	if err != nil {
		return nil, fmt.Errorf("create recovery order for bin %d: %w", binID, err)
	}

	// Dispatched here with its own disposition. A scanner pass that reaches the
	// pending order first takes it into the held-bin arm and this call yields;
	// the door dispatches at once all the same, because a person is waiting,
	// and a fleet refusal of a recovery stays terminal where the arm parks.
	if derr := e.dispatchRecoveryOrder(order, bin.ID, carrierNode); derr != nil {
		return nil, derr
	}
	return order, nil
}

// isParkedOnDeckOrder: waiting (`queued`), never handed to the fleet, and with
// no fleet ask open (AwaitingFleet), so no robot is acting on it. A `pending`
// one is mid-door and about to be asked; one with an ask open is a create in
// flight, and cancelling it as parked would cancel that create.
func isParkedOnDeckOrder(o *orders.Order) bool {
	return protocol.IsWaiting(o.Status) && o.AwaitingFleet()
}

// cancelParkedOnDeckOrder cancels a parked on-deck order on the caller's behalf
// and confirms it went terminal. CancelOrder logs a refused transition rather
// than returning it, so the re-read is the only way to know the bin is free.
func (e *Engine) cancelParkedOnDeckOrder(o *orders.Order, actor string) error {
	e.dispatcher.Lifecycle().CancelOrder(o, o.Requester(), "superseded by a new recovery request",
		dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: actor})
	after, err := e.db.GetOrder(o.ID)
	if err != nil || after == nil || !protocol.IsTerminal(after.Status) {
		return fmt.Errorf("parked recovery order %d could not be cancelled (%v)", o.ID, err)
	}
	e.logFn("engine: carried bin recovery: parked order %d cancelled by %s to try again", o.ID, actor)
	return nil
}

// dispatchRecoveryOrder hands one recovery order to the fleet through the
// held-bin body the scanner's arm uses (dispatch.HandHeld: the destination
// secured and settled, the lanes asked, then the hand and the fleet), and
// disposes of each refusal the door's own way, cleaning up after itself: a
// person is waiting on the answer. The bin is held from the order's issue
// (dispatch.Need.Cart), in the INSERT's own transaction, so a bin another order
// holds refused the issue before anything was written.
func (e *Engine) dispatchRecoveryOrder(order *orders.Order, binID int64, sourceNode *nodes.Node) error {
	fail := func(code, detail string, err error) error {
		e.failOrderAndEmit(order.ID, code, detail)
		if rerr := e.db.ReleaseReservation(order.ID, binID); rerr != nil {
			e.dbg("engine: carried bin recovery: release reservation for bin %d: %v", binID, rerr)
		}
		if cerr := e.db.ReleaseClaimForBin(binID, order.ID); cerr != nil {
			e.dbg("engine: carried bin recovery: release claim for bin %d: %v", binID, cerr)
		}
		return &CarriedBinNotRecoverable{BinID: binID, Reason: detail}
	}
	h, err := dispatch.HandHeld(e.dispatcher, order, binID, sourceNode)
	// The destination refusal, operator-facing: the verdict names the cause and
	// recoveryDropoffRefusal maps it to the code and the sentence.
	if dest := h.Dropoff; dest.Refused() {
		code, sentence := recoveryDropoffRefusal(dest.Cause, order.DeliveryNode)
		return fail(code, fmt.Sprintf("%s: %v", sentence, dest.Err), dest.Err)
	}
	// The lane: the source is synthetic and has no lane, and the destination's
	// lane is marked, so the robot stops at the mark and the gate decides its
	// entry. What is left is a lane that could not be read, which parks.
	if h.Lanes != nil {
		return e.queueRecoveryForUnreadableLane(order, h.Dropoff.Node, h.Lanes)
	}
	// The hand: slot, bin, occupancy and status in one transaction, then the
	// fleet. It takes no lane hold (the source has no lane), so a refusal is a
	// slot or bin refusal, an ended order or a gone named bin, and held nothing.
	if dispatch.IsConcurrentTransition(err) {
		// Another dispatcher took the order first (a scanner pass, with the pin
		// in the row) and the hand held nothing: the loser yields, and the order
		// is returned as it now stands.
		e.logFn("engine: recovery order %d was dispatched by another caller first — yielding", order.ID)
		if fresh, rerr := e.db.GetOrder(order.ID); rerr == nil {
			*order = *fresh
		}
		return nil
	}
	if _, refused := dispatch.AsHandRefusal(err); refused || dispatch.NotAWait(err) {
		return fail("claim_failed", fmt.Sprintf("could not claim bin %d and slot %s: %v", binID, h.Dropoff.Node.Name, err), err)
	}
	if err != nil {
		// A fleet refusal stays terminal: engineers handle it, and it is usually
		// for a good reason. The person who pressed Recover is waiting, and the
		// fleet's no is an answer; the lane arm parks because a corridor clears
		// on its own, but nothing re-drives a plant whose fleet is down.
		// PIN: TestRecoveryFleetRefusalStaysTerminal
		return fail("fleet_failed", fmt.Sprintf("the fleet did not accept the order: %v", err), err)
	}
	return nil
}

// queueRecoveryForUnreadableLane parks a recovery order whose lane could not be
// read, instead of killing it: Core declining to answer is a wait, not a fault.
// The scanner re-drives it: born holding its cart, it goes to dispatchHeldBin
// (fulfillment/scanner.go), which reuses the cart and consults no finder.
// ListAcquiring selects {pending, queued}; with no StepsJSON and no parent it
// takes the plain path; the carrier node `_ROBOT:<id>` has no dot, so
// GetNodeByDotName finds it by name; the arm re-reserves the destination
// (owner-idempotent), re-asks the lane and calls the same DispatchDirect.
func (e *Engine) queueRecoveryForUnreadableLane(order *orders.Order, destNode *nodes.Node, aerr error) error {
	code := protocol.QueueStorageRearranging
	e.logFn("engine: carried bin recovery %d — lane admission could not be read: %v (holding)", order.ID, aerr)
	cause := dispatch.CauseLaneAcquireError
	params := dispatch.QueueParams{Lane: destNode.Name, Payload: order.PayloadCode}
	if lerr := e.dispatcher.ReleaseLanesForOrder(order.ID); lerr != nil {
		e.logFn("engine: release lanes for parked recovery order %d: %v", order.ID, lerr)
	}
	// Through the dispatcher's helper so the sentence and the history row's code
	// come from one computation: a direct store write would set the code without
	// the history row that says why.
	e.dispatcher.SetQueueReason(order, code, cause, params)
	if err := e.dispatcher.Lifecycle().Park(order, "carried-bin-recovery"); err != nil {
		// The park was refused (the order moved under us, or the cause did not
		// land). Say so loudly and fail it rather than hand back a row whose wait
		// nobody can read.
		e.logFn("engine: parked recovery order %d could not be queued: %v", order.ID, err)
		e.failOrderAndEmit(order.ID, "lane_park_failed", "the route was not clear and the order could not be queued")
		cart := int64(0)
		if held, _ := order.OnlyBin(); held != nil {
			cart = *held
			if rerr := e.db.ReleaseReservation(order.ID, cart); rerr != nil {
				e.dbg("engine: carried bin recovery: release reservation for bin %d: %v", cart, rerr)
			}
		}
		return &CarriedBinNotRecoverable{BinID: cart,
			Reason: fmt.Sprintf("the route to %s was not clear and the order could not be queued: %v", destNode.Name, err)}
	}
	// No scan trigger: the periodic pass re-asks it.
	return nil
}

// robotCanTakeARecoveryOrder is the dispatchable-robots-only gate. A pinned
// order goes to one robot or nowhere: pinned to a robot the fleet will not
// dispatch, it sits in the fleet's queue holding the bin's claim and hiding
// the bin from every finder. So it checks dispatchability, not health: a low
// battery is fine, a robot taken out of the pool is not.
func robotCanTakeARecoveryOrder(robotID string, robot fleet.RobotStatus, haveRobot bool) error {
	if !haveRobot {
		return fmt.Errorf("no telemetry for %s", robotID)
	}
	if !robot.Connected {
		return fmt.Errorf("%s is offline", robotID)
	}
	if !robot.Available {
		// fleet.RobotStatus.Available is mapped from the vendor's
		// `dispatchable` flag — the plant's own switch for taking a robot out
		// of service. Honouring it is the difference between a recovery order
		// and an order that fights the floor's decision.
		return fmt.Errorf("%s is not dispatchable — the plant has taken it out of the pool", robotID)
	}
	if robot.Emergency {
		return fmt.Errorf("%s is in emergency stop", robotID)
	}
	if robot.IsError {
		return fmt.Errorf("%s is in an error state", robotID)
	}
	return nil
}

// liveRecoveryOrderForBin returns an unfinished recovery order for this bin, if
// one exists. Keyed on the ON-DECK INTENT rather than on the bin's claim: the
// order is created `pending` and claims the bin only at dispatch, so there is a
// window in which a claim check would say "free" about a bin an order is
// already about to move.
func (e *Engine) liveRecoveryOrderForBin(binID int64) (*orders.Order, error) {
	live, _, err := e.onDeckHistory(binID)
	return live, err
}

// onDeckHistory is the one read the door makes about a bin's orders, and both
// answers it needs come out of it (onDeckSplit).
//
// The last ten rows: a bin's on-deck orders are its own recovery attempts, and a
// carrier buried under ten of them belongs to a bin whose problem is not where
// to send it.
func (e *Engine) onDeckHistory(binID int64) (live, carrier *orders.Order, err error) {
	ords, err := e.db.ListOrdersByBin(binID, 10)
	if err != nil {
		return nil, nil, err
	}
	live, carrier = onDeckSplit(ords)
	return live, carrier, nil
}

// onDeckSplit reads a bin's orders, newest first, for the LIVE on-deck order, if
// any, and the CARRIER — the newest order that named the bin and was not an
// on-deck order, which is the job the bin was on when it ended up riding the
// deck.
func onDeckSplit(ords []*orders.Order) (live, carrier *orders.Order) {
	for _, o := range ords {
		if o.SourceIntent == dispatch.SourceIntentOnDeck {
			if live == nil && !protocol.IsTerminal(o.Status) {
				live = o
			}
			continue
		}
		if carrier == nil {
			carrier = o
		}
	}
	return live, carrier
}

// recoveryEdgeUUID is the order's external id. Deterministic per (bin, robot)
// so a duplicate create is refused by the edge_uuid unique index even if the
// in-flight check above raced — the index is the backstop, the check is the
// good error message.
func recoveryEdgeUUID(binID int64, robotID string) string {
	return fmt.Sprintf("recovery-bin-%d-%s", binID, robotID)
}

// recoveryStation is the station a recovery's material notices go to: the one
// whose position the bin lands on, or "" when it lands in storage or on a node
// Core cannot tie to one Edge.
//
// The chooser (BinHome) puts the bin in a storage group's slot, which tells
// nobody, or on a node outside storage (a loader's position, a core node it
// was fetched from, a position it was set aside from), which asks
// stationClaiming.
func (e *Engine) recoveryStation(dest *nodes.Node) string {
	if dest == nil || dest.NodeTypeCode == protocol.NodeClassSTOR {
		return ""
	}
	return e.stationClaiming(dest)
}

// stationClaiming is the Edge that models a node no order named: the plant's
// only Edge, or, when there are several, the one station whose processes claim
// the node in the keeper's mirror (one read). Several stations, or none, and
// nobody is told: a notice to the wrong Edge binds a bin it does not hold.
//
// node_stations is not asked. It is an admin allow-list, empty on a plant that
// never set it, and says which stations may order from a node, not which one
// models it.
func (e *Engine) stationClaiming(n *nodes.Node) string {
	edges, err := e.db.ListEdges()
	if err != nil {
		e.logFn("engine: recovery to %s: list edges: %v — no station told", n.Name, err)
		return ""
	}
	switch len(edges) {
	case 0:
		return ""
	case 1:
		return edges[0].StationUID
	}
	sts, err := e.db.StationsClaimingNode(n.Name)
	if err != nil {
		e.logFn("engine: recovery to %s: read the claims mirror: %v — no station told", n.Name, err)
		return ""
	}
	if len(sts) != 1 {
		e.logFn("engine: recovery to %s: %d stations claim it (%v) — no station told", n.Name, len(sts), sts)
		return ""
	}
	return sts[0]
}

// recoveryDropoffRefusal turns a ReserveStorageDropoff cause into the code and
// the sentence the operator recovering a carried bin sees.
//
// THREE ANSWERS, THREE DIFFERENT THINGS TO DO. "No slot at X right now" is only
// true for one of them, and it was printed for all three:
//
//	contended   a carrier is in the slot. Go and look; it will clear.
//	unresolved  the destination is a GROUP and nothing in it can take the bin.
//	            Looking at any one slot tells them nothing.
//	unreadable  a read failed. Nothing about the slot is known, and telling
//	            somebody it is occupied is inventing a fact.
//
// The default is the undetermined reading rather than the contended one: an
// unrecognised cause has not earned a confident sentence.
func recoveryDropoffRefusal(cause dispatch.QueueCause, deliveryNode string) (code, sentence string) {
	switch cause {
	case dispatch.CauseStoreSlotContended:
		return "slot_unavailable", fmt.Sprintf("no slot at %s right now", deliveryNode)
	case dispatch.CauseNGRPResolve:
		return "dest_unresolved", fmt.Sprintf("%s is a set of positions and none of them can take this bin right now", deliveryNode)
	default:
		return "dest_check_failed", fmt.Sprintf("could not read whether %s can take this bin", deliveryNode)
	}
}
