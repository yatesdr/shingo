// stranded_transit.go: where a stranded bin went. TerminalizeOrderWithReason
// releases a cancelled or failed order's claims without moving its bins
// (store/orders.go), so a bin the robot had lifted is left unclaimed at
// _TRANSIT. The robot's telemetry usually says where it went:
//
//	A: the deck is empty at a station we can name -> place the bin there
//	B: the deck is still loaded                    -> the bin rides the robot
//	C: anything else                               -> anomaly, with the robot's last position
//
// A set-down the jack watch saw is placed as an arrival (PlaceObserved, which
// evicts a stale record at the node); branch A's single reading declines a
// node Core shows occupied. A bin not placed is lost, not left on a deck.

package engine

import (
	"fmt"
	"math"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/shared/planttime"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// inferredActor is the actor on the recovery_actions row and the bin audit. It
// is deliberately distinguishable from an operator: a placement nobody walked
// out and confirmed should be readable as such afterwards.
//
// Defined in service, beside the placement that records it (PlaceObserved). One
// spelling.
const inferredActor = service.InferredActor

// inferStrandedTransitBin runs the A/B/C decision for every bin the terminating
// order left at _TRANSIT. The terminal handlers call it; the reconciliation
// sweep runs the same decision through sweepStrandedBins. Best-effort: it
// improves an operator's starting position and must not fail a terminal
// transition, so every branch logs and returns.
func (e *Engine) inferStrandedTransitBin(orderID int64) {
	order, err := e.db.GetOrder(orderID)
	if err != nil || order == nil {
		e.logFn("engine: stranded transit: order %d: %v", orderID, err)
		return
	}
	// The order's carts, not claimed_by: by the time any terminal handler runs,
	// TerminalizeOrderWithReason has cleared the claims. Its rows survive its
	// end (an order's carts are kept), so every cart it carried is asked — a
	// swap cancelled with its second cart on the robot left THAT cart there,
	// and the first may be set down at its window.
	seen := map[int64]bool{}
	for _, c := range order.Carts {
		if seen[c.BinID] {
			continue
		}
		seen[c.BinID] = true
		bin, err := e.BinService().GetBin(c.BinID)
		if err != nil || bin == nil {
			continue
		}
		// Only a cart actually stranded: on _TRANSIT with nobody holding it. A
		// cart that reached its drop, or that another order has already picked
		// up, is not this function's business. Nor is one a person's set-down
		// left lost (domain.Bin.LostByHand): the order's robot cannot say where.
		if bin.NodeName != transitNodeName || bin.LostByHand || bin.ClaimedBy != nil {
			continue
		}
		robot, haveRobot := e.GetCachedRobotStatus(order.RobotID)
		e.placeStrandedBin(bin.ID, order.RobotID, robot, haveRobot, true)
	}
}

// transitNodeName is the synthetic node a picked-up bin parks at.
const transitNodeName = "_TRANSIT"

// placeStrandedBin is the decision for one bin. atEnd says it runs at the end of
// the bin's order (the terminal handlers), not on the later sweep.
func (e *Engine) placeStrandedBin(binID int64, robotID string, robot fleet.RobotStatus, haveRobot, atEnd bool) {
	// The robot must have lifted the bin, or nothing below is about it: a hand
	// move or a ghost eviction also reaches _TRANSIT, and the robot of the
	// bin's last order never touched it. Checked before branch B too: a deck
	// loaded now holds something else if this order lifted nothing.
	// PIN: TestBranchA_MissingPickupRowFailsClosed
	ord, _, haveOrder := e.lastClaimingOrder(binID)
	var pickedUpAt time.Time
	lifted := false
	if haveOrder {
		pickedUpAt, lifted = e.pickupAt(ord, binID)
	}
	if !lifted {
		why := "no robot pickup on record"
		if haveOrder {
			why = fmt.Sprintf("no robot pickup on record for order %d", ord.ID)
		}
		e.strandedAnomaly(binID, "", fleet.RobotStatus{}, false, why+" — find it on the floor")
		return
	}

	// The set-down the watch saw while the order was live (watchOrderDeck) is
	// the answer whenever there is one: by the order's end the robot may be
	// anywhere. It goes through the carried-bin gate (placeInferred) with no
	// live robot and no Busy check: the reading was taken at rest.
	// PIN: TestStrandedTransit_ASetDownDuringTheOrderIsWhereTheBinWent
	window := e.strandedSweepWindow()
	obs, verdict, held := e.heldDrop(binID, window)

	var carrying, certain bool
	if haveRobot {
		carrying, certain = service.RobotCarryingBin(robot)
	}
	// Branch B: the bin is still on the deck. A loaded deck is this bin only
	// while the robot is on its order: at the order's end it outranks an
	// earlier set-down (the robot lifted the bin again); on the later sweep the
	// robot may be on other work, so it counts only if no set-down was seen.
	if certain && carrying && (atEnd || !held) {
		e.parkOnCarrier(binID, robotID, robot)
		return
	}
	if held {
		switch verdict {
		case dropPlaceToCome:
			// Its robot has restarted and does not know where it is yet. Nothing
			// is written: the sweep asks again (fillBlankDrops).
		case dropExpired:
			e.declineInferred(binID, robotID, obs, e.placementIntent(binID),
				"drop observed more than "+window.String()+" ago, never placed — too old to record", true)
		default:
			if e.placeInferred(binID, robotID, obs, true) {
				e.forgetDrop(binID)
			}
		}
		return
	}

	if !haveRobot {
		// No robot in the cache — an order that never dispatched, or a fleet
		// Core has not heard from. There is nothing to infer from.
		e.strandedAnomaly(binID, robotID, robot, false, "no robot telemetry")
		return
	}
	if !certain {
		// The deck is mid-travel or in an error state. A bin halfway down is
		// neither on the robot nor at the station, and either answer would be
		// a guess an operator would then have to un-do.
		e.strandedAnomaly(binID, robotID, robot, true, "jack state not at rest")
		return
	}

	// Branch A. The deck is empty; if the robot is PARKED somewhere we can
	// name, that is where it put the bin.
	if robot.Busy {
		// A weak guard: Busy is the vendor's procBusiness
		// (fleet/seerrds/mappers.go), a task flag and not a motion flag, so it
		// reads false while a cancelled order's robot drives off. It costs
		// nothing and excludes a robot driven under an order.
		// PIN: TestStrandedTransit_MovingRobotIsNotAPlacement
		e.strandedAnomaly(binID, robotID, robot, true, "robot is under way, not parked")
		return
	}
	// Pickup age is branch A's premise: one at-rest empty reading says where
	// the robot set the bin down only while the pickup is recent. Measured
	// from the pickup leg (pickupAt): on the event path the terminal row is
	// milliseconds old, so terminalWithin cannot bound it. Branch B and the
	// carried-bin watch are exempt: the jack is the jack.
	// PIN: TestBranchA_DeclinesAStalePickupThatTheTerminalWindowWouldHaveAllowed
	if clock.Now().UTC().Sub(pickedUpAt) > e.strandedSweepWindow() {
		// The episode's first note wins: anomaly_at keeps its first stamp
		// (COALESCE), so a stamp at or after the pickup is this episode's, and
		// the note written while the position still meant something is kept.
		// PIN: TestBranchA_AgeDoesNotOverwriteTheEpisodesFirstNote
		if b, err := e.BinService().GetBin(binID); err == nil && b != nil &&
			b.AnomalyNote != "" && b.AnomalyAt != nil && !b.AnomalyAt.Before(pickedUpAt) {
			return
		}
		// NO POSITION ON THIS NOTE: the robot's coordinates do not describe
		// this bin any more. It also keeps the note CONSTANT, so the log dedup
		// suppresses a decline the sweep repeats every tick.
		e.strandedAnomaly(binID, robotID, fleet.RobotStatus{}, false,
			"picked up over "+e.strandedSweepWindow().String()+" ago — too old to locate from the robot")
		return
	}
	e.placeInferred(binID, robotID, observeDrop(robotID, robot, clock.Now().UTC()), false)
}

// pickupAt reports when the order's robot lifted this cart, and whether it
// did. The lift is the pickup block completing, not the in_transit row (RDS
// reporting the order running): handleBlockCompleted records the leg in
// mission_events (BlockLegState) before it moves the cart to _TRANSIT, so a
// cart a robot put there has the row and one that got there otherwise does
// not. It is this cart's own lift (a pickup leg at its row's pick step,
// domain.StepNode), and the first: a replanned order may report more blocks
// later. A missing or unreadable leg, or a row with no pick step, reports
// false: this gates writes that move a cart.
// PIN: TestOrderCartsPin_LiftProofIsTheCartsOwnLift
// PIN: TestBranchA_AReplanDoesNotLaunderAStalePickup
func (e *Engine) pickupAt(ord *orders.Order, binID int64) (time.Time, bool) {
	if ord == nil {
		return time.Time{}, false
	}
	picks := map[string]bool{}
	for _, c := range ord.Carts {
		if c.BinID == binID && c.PickStep != nil && *c.PickStep >= 0 {
			if node := strings.TrimSpace(domain.StepNode(ord, *c.PickStep)); node != "" {
				picks[node] = true
			}
		}
	}
	if len(picks) == 0 {
		return time.Time{}, false
	}
	events, err := e.db.ListMissionEvents(ord.ID)
	if err != nil {
		e.logFn("engine: stranded transit: pickup leg for order %d: %v", ord.ID, err)
		return time.Time{}, false
	}
	for _, ev := range events {
		if ev.NewState != BlockLegState {
			continue
		}
		legs, err := LegBlocks(ev.BlocksJSON)
		if err != nil {
			continue
		}
		for _, leg := range legs {
			if leg.Action == protocol.ActionPickup && picks[strings.TrimSpace(leg.Location)] {
				return ev.CreatedAt, true
			}
		}
	}
	return time.Time{}, false
}

// placeInferred is the placement gate both inference paths share, in the
// order things can be known: the deck at rest and empty (the caller's
// precondition); the point it stands at resolved to a node, declining a miss or an
// ambiguity, and never the last point it left, for a robot on a spot names it; the node's bin-type config (binTypeRefusal); then the placement. A
// set-down the watch saw (watchedUnload, which also picks the words) is placed
// as an arrival, and PlaceObserved evicts a stale record there; a single
// reading of a parked robot, or a set-down after a long silence (Unseen),
// declines a node Core shows occupied. The order's intended drop goes into the
// log line, the note and the audit row on every outcome and gates none: an
// operator often cancels because the plan was wrong.
// PIN: TestCarriedBin_ObservationBeatsADisagreeingIntent
// PIN: TestStrandedTransit_OccupiedNodeFallsToAnomaly
// PIN: TestStrandedBin_IsNeverBookedAtTheRobotsLastStation
func (e *Engine) placeInferred(binID int64, robotID string, obs dropObservation, watchedUnload bool) bool {
	bin, err := e.BinService().GetBin(binID)
	if err != nil || bin == nil {
		e.logFn("engine: stranded transit: read bin %d for placement: %v", binID, err)
		return false
	}
	intent := e.placementIntent(binID)

	node := service.ResolveReportedPoint(e.NodeService(), obs.CurrentStation)
	if node == nil {
		lead := "robot not at a known node"
		if watchedUnload {
			lead = "at no known spot"
		}
		e.declineInferred(binID, robotID, obs, intent, lead+": "+
			service.DescribeUnresolvedPoint(e.NodeService(), obs.CurrentStation), watchedUnload)
		return false
	}
	if why := e.binTypeRefusal(node, bin); why != "" {
		e.declineInferred(binID, robotID, obs, intent, why, watchedUnload)
		return false
	}

	if !watchedUnload || obs.Unseen {
		if n, err := e.db.CountBinsByNode(node.ID); err != nil || n > 0 {
			e.declineInferred(binID, robotID, obs, intent,
				fmt.Sprintf("could not place at %s: Core shows %d bin(s) there (%v)", node.Name, n, err), watchedUnload)
			return false
		}
	}
	placedBy := int64(0)
	if ord, _, ok := e.lastClaimingOrder(binID); ok {
		placedBy = ord.ID
	}
	evidence := fmt.Sprintf("recovered to node %s — inferred from %s at %s, reported by %s; %s",
		node.Name, obs.CurrentStation, obs.At.Format(time.RFC3339), robotID, intentPhrase(intent))
	evicted, err := e.BinService().PlaceObserved(binID, node.ID, e.resolveNodeStaging(node), placedBy, evidence)
	if err != nil {
		e.declineInferred(binID, robotID, obs, intent,
			fmt.Sprintf("could not place at %s: %v", node.Name, err), watchedUnload)
		return false
	}
	e.noteEvictedGhosts(evicted, "observed set-down", binID, node.Name)
	// Forgotten on every placement, so a bin placed here and stranded again
	// the same way logs again instead of matching its own stale note.
	e.forgetStrandedNote(binID)
	e.logFn("engine: stranded transit: bin %d placed at %s (point %s; robot %s; deck read empty %s; %s)",
		binID, node.Name, obs.CurrentStation, robotID, obs.At.Format(time.RFC3339), intentPhrase(intent))
	return true
}

// declineInferred is branch C from the gate: the note says why, with what the
// gate knew. Coordinates come from the frozen sample, not the robot, so the
// note describes where the deck emptied and holds still as the robot drives
// on. The set-down and its instant are told only for a watched drop: the
// _TRANSIT path reads fresh each pass, and a note that changes every pass
// defeats both dedups (the log's, on the text, and bins.MarkAnomalyWithNote's).
// PIN: TestStrandedBin_TransitDeclineIsByteStableAcrossPasses
func (e *Engine) declineInferred(binID int64, robotID string, obs dropObservation, intent, why string, watchedUnload bool) {
	note := why + "; " + intentPhrase(intent)
	if watchedUnload {
		note = e.setDownLead(robotID, obs, intent) + "; " + why
	}
	e.strandedAnomaly(binID, robotID, obs.status(), true, note)
}

// setDownLead is the front of a set-down's note, what a person who goes for the
// bin reads first: how far the robot stood from where its order was taking it,
// which robot, and when. Only ever that distance, and only to a spot the synced
// scene holds once: the nearest spot is no evidence of where a bin belongs
// (service.DescribeUnresolvedPoint).
// PIN: TestCarriedBin_TheNoteLeadsWithHowFarFromWhereItWasGoing
func (e *Engine) setDownLead(robotID string, obs dropObservation, intent string) string {
	lead := "set down, " + intentPhrase(intent)
	if intent != "" && !placeless(obs.status()) {
		if at, err := e.db.SceneLocationsNamed([]string{intent}); err == nil && len(at) == 1 {
			lead = fmt.Sprintf("set down %.1f m from %s, where it was going",
				math.Hypot(obs.X-at[0].PosX, obs.Y-at[0].PosY), intent)
		}
	}
	return lead + "; " + robotID + ", " + planttime.InSentence(obs.At, e.plantZone)
}

// placementIntent is where the last order that carried this cart was taking IT:
// the plan step its row sets it down at last (domain.StepNode). The order's
// delivery_node is the order's last drop, which for a swap is the other cart's:
// a swap's first cart is set down at its window, not at the line. "" for a row
// with no drop step (an open lift, or one carried over from before the rows).
//
// The plan, and NOT `blocks_json`: neither call site holds the vendor block
// snapshot, and the plan is in hand with the order (no statement).
func (e *Engine) placementIntent(binID int64) string {
	ord, _, ok := e.lastClaimingOrder(binID)
	if !ok || ord == nil {
		return ""
	}
	for _, c := range ord.FinalDrops() {
		if c.BinID == binID {
			return domain.StepNode(ord, *c.DropStep)
		}
	}
	return ""
}

func intentPhrase(intent string) string {
	if intent == "" {
		return "destination unknown"
	}
	return "bound for " + intent
}

// binTypeRefusal reports why node will not accept bin, or "" when it will. It
// reads the mode, not just the list: GetEffectiveBinTypes returns nil for
// `all`, and empty both for an `inherit` node with no assigning ancestor and
// for `specific` with nothing assigned; only the last accepts nothing.
// Reading empty as refuse would fail closed on every node with no mode row.
// It gates the inference only: an operator recording where they found a bin
// (RecoverTransitAnomaly, the bins page's Move) states a physical fact and is
// believed; the inference guesses, so it is conservative.
// PIN: TestCarriedBin_AllAndEmptyInheritAreUnrestricted
// PIN: TestCarriedBin_SpecificWithNoTypesDeclinesNamingTheConfig
func (e *Engine) binTypeRefusal(node *nodes.Node, bin *bins.Bin) string {
	mode := e.NodeService().GetNodeProperty(node.ID, "bin_type_mode")
	if mode == "all" {
		return ""
	}
	types, err := e.NodeService().GetEffectiveBinTypes(node.ID)
	if err != nil {
		// FAIL CLOSED. This gate exists to stop a bin being recorded somewhere
		// it cannot be, and a list that could not be read is not an empty list.
		return fmt.Sprintf("%s's bin-type list could not be read (%v)", node.Name, err)
	}
	if len(types) == 0 {
		if mode == "specific" {
			return fmt.Sprintf("%s is set to accept specific bin types and has none assigned, "+
				"so it accepts nothing — that is a configuration gap, not a fact about the bin",
				node.Name)
		}
		return ""
	}
	codes := make([]string, 0, len(types))
	for _, t := range types {
		if t.ID == bin.BinTypeID {
			return ""
		}
		codes = append(codes, t.Code)
	}
	return fmt.Sprintf("%s does not accept bin type %s (it accepts %s)",
		node.Name, bin.BinTypeCode, strings.Join(codes, ", "))
}

// carrierNodeName is the per-robot synthetic node a bin lives on while it
// rides that robot's deck. Synthetic, so the bin finders skip it (they filter
// `claimed_by IS NULL AND is_synthetic = false`; docs/bin-transit-state.md):
// a bin here cannot be claimed or sourced, and the node is not offered as a
// destination. It is not _TRANSIT: unclaimed at _TRANSIT is the anomaly, and
// a bin known to be on a robot is not lost.
func carrierNodeName(robotID string) string { return bins.CarrierNodePrefix + robotID }

// parkOnCarrier is branch B: move the bin onto the robot's own node.
//
// Created lazily on first use. A plant's robots come and go, and a table of
// carrier nodes maintained ahead of need would be one more thing to keep in
// step with the fleet.
func (e *Engine) parkOnCarrier(binID int64, robotID string, robot fleet.RobotStatus) {
	if robotID == "" {
		e.strandedAnomaly(binID, robotID, robot, true, "bin on a deck, but the order names no robot")
		return
	}
	if err := e.rideCarrier(binID, robotID); err != nil {
		e.logFn("engine: stranded transit: park bin %d on %s: %v", binID, carrierNodeName(robotID), err)
		e.strandedAnomaly(binID, robotID, robot, true, "bin still on the robot's deck")
		return
	}
	if err := e.db.RecordRecoveryAction("transit_bin_on_robot", "bin", binID,
		"inferred: still on "+robotID+"'s deck", inferredActor); err != nil {
		e.logFn("engine: stranded transit: audit carrier park for bin %d: %v", binID, err)
	}
	// The witness starts here: this process just read the deck loaded, so the
	// next empty reading is a transition it watched. Only from a connected
	// robot: a loaded deck read from one not answering is a memory.
	if robot.Connected {
		e.markDeckLoaded(binID)
	}
	// AND ANY EARLIER SET-DOWN GOES. The order's watch may have frozen one that
	// a re-lift it never sampled has since undone; left in place, the carried
	// watch would read it as this deck's drop and place the bin where it was
	// lifted from.
	e.forgetDrop(binID)
	e.logFn("engine: stranded transit: bin %d rides %s (deck loaded)", binID, robotID)
}

// rideCarrier puts the bin on its robot's carrier node, made on first use. The
// node is empty until the move commits, and an empty carrier node is retired, so
// carrierNodesMu is read over both steps (retireEmptyCarrierNodes).
// PIN: TestSweepCarriedBins_LeavesTheNodeABinIsMovingOnto
func (e *Engine) rideCarrier(binID int64, robotID string) error {
	e.carrierNodesMu.RLock()
	defer e.carrierNodesMu.RUnlock()
	node, err := e.carrierNode(robotID)
	if err != nil {
		return err
	}
	// Through BinService.Move, not the store (forbidigo guards the store's
	// moves): the service owns the occupancy fail-close and the orphaned-order
	// guard. A synthetic destination skips the occupancy check (a carrier node
	// has no slot to contend for); the orphan guard passes, the order is ended.
	bin, err := e.BinService().GetBin(binID)
	if err != nil {
		return err
	}
	_, err = e.BinService().Move(bin, node.ID)
	return err
}

// carrierNode returns the robot's carrier node, creating it on first use. Its
// caller holds carrierNodesMu until a bin is on it (rideCarrier).
func (e *Engine) carrierNode(robotID string) (*nodes.Node, error) {
	name := carrierNodeName(robotID)
	if node, err := e.db.GetNodeByName(name); err == nil && node != nil {
		return node, nil
	}
	// No node_type_id, matching _TRANSIT's shape (name, is_synthetic,
	// enabled): every predicate that matters keys on is_synthetic. The row is
	// temporary: retireEmptyCarrierNodes takes it once the deck is clear.
	node := &nodes.Node{Name: name, IsSynthetic: true, Enabled: true}
	// The tick sweeps carrier nodes only while one may exist: from here on, one
	// does. The sweep that clears the flag holds the lock this caller reads.
	e.carriersClear.Store(false)
	if err := e.db.CreateNode(node); err != nil {
		// Another bin's park may have created it between the read and the
		// write; re-read rather than failing the placement.
		if existing, rerr := e.db.GetNodeByName(name); rerr == nil && existing != nil {
			return existing, nil
		}
		return nil, err
	}
	// A root node with no station: the plant-wide node list carries it.
	e.feedDoors.FeedsChangedPlantWide()
	return node, nil
}

// sweepCarriedBins is the watch half of branch B: a bin riding a deck is
// placed as soon as that deck reports empty. It runs on the robot poll Core
// already makes (protocol.RobotPollInterval), so it adds no RDS traffic: the
// jack is sampled state, with no unload event to subscribe to. It also
// records what a live order's robot carries (watchOrderDeck), so an order
// that ends without arriving leaves the reading of where the deck emptied.
// The carrier half runs only while a carrier node may exist (carriersClear);
// the reconciliation sweep's sweepCarriedBinsAll runs it regardless.
// PIN: TestSweepCarriedBins_TheTickStopsWhenNoCarrierNodeIsLeft
func (e *Engine) sweepCarriedBins() {
	e.fillBlankDrops()
	var carried []*bins.Bin
	if !e.carriersClear.Load() {
		e.retireEmptyCarrierNodes()
		var err error
		carried, err = e.db.ListBinsOnCarrierNodes()
		if err != nil {
			e.logFn("engine: carried bins: %v", err)
			return
		}
	}
	onNode := make(map[string]int, len(carried))
	for _, bin := range carried {
		onNode[bin.NodeName]++
	}
	for _, bin := range carried {
		robotID := strings.TrimPrefix(bin.NodeName, bins.CarrierNodePrefix)
		if robotID == "" || robotID == bin.NodeName {
			continue
		}
		robot, ok := e.GetCachedRobotStatus(robotID)
		if !ok {
			continue
		}
		e.placeCarriedBinIfSettled(bin, robotID, robot, onNode[bin.NodeName] == 1)
	}

	// A FAILED READ PRUNES NOTHING. The prune deletes what the population does
	// not name, so pruning against a list that could not be read would discard
	// the very readings this half exists to keep.
	inTransit, err := e.db.ListBinsOnTransit(transitNodeName)
	if err != nil {
		e.logFn("engine: carried bins: list bins in transit: %v", err)
		return
	}
	live := make(map[int64]bool, len(carried)+len(inTransit))
	for _, bin := range carried {
		live[bin.ID] = true
	}
	for _, tb := range inTransit {
		live[tb.BinID] = true
		if tb.RobotID != "" && !protocol.IsTerminal(protocol.Status(tb.OrderStatus)) {
			e.watchOrderDeck(tb.BinID, tb.RobotID)
		}
	}
	e.pruneDropObservations(live)
}

// sweepCarriedBinsAll is sweepCarriedBins with the carrier half forced: the
// reconciliation sweep's backstop for a carrier node this engine did not make
// (a restore, a hand edit, another path) while the tick believed there were
// none. It re-decides carriersClear from what it finds.
func (e *Engine) sweepCarriedBinsAll() {
	e.carriersClear.Store(false)
	e.sweepCarriedBins()
}

// watchOrderDeck records what one live order's robot reports about the bin it
// lifted: a loaded reading (the witness) and the first at-rest empty reading
// after it (the frozen drop). It places nothing, since the order's arrival is
// the answer; placeStrandedBin reads it if the order ends without arriving. A
// loaded reading forgets an earlier drop: a swap's supply sets its carrier
// down at staging and lifts it again. Known limit: an order carrying two bins
// in turn reads one deck for both, so the second's lift forgets the first's
// set-down and that bin falls back to the live reading at the order's end.
// PIN: TestStrandedTransit_AReliftForgetsAnEarlierSetDown
func (e *Engine) watchOrderDeck(binID int64, robotID string) {
	robot, ok := e.GetCachedRobotStatus(robotID)
	if !ok {
		return
	}
	carrying, certain := service.RobotCarryingBin(robot)
	switch {
	case !certain:
		// Mid-travel or in error: nothing this reading can say.
	case carrying:
		// Only from a live reading — see placeCarriedBinIfSettled.
		if robot.Connected {
			e.markDeckLoaded(binID)
			e.forgetDrop(binID)
		}
	default:
		e.freezeDrop(binID, observeDrop(robotID, robot, clock.Now().UTC()), e.strandedSweepWindow())
	}
}

// retireEmptyCarrierNodes removes the carrier nodes no bin rides, by shape, not by
// name: a recovery order's unload ends in the ordinary arrival handling, which
// knows nothing of carrier nodes. While a bin is being parked on one it retires
// none (rideCarrier) and leaves carriersClear false, so the next sweep does. One
// carrier node a foreign key pins (cms_transactions.node_id has no ON DELETE)
// fails the bulk delete; the per-node fallback retires the rest and logs it. The
// statement counts the nodes still ridden and so decides carriersClear.
// PIN: TestSweepCarriedBins_LeavesTheNodeABinIsMovingOnto
// Scar: engine-carrier-retire-fk-fallback
func (e *Engine) retireEmptyCarrierNodes() {
	if !e.carrierNodesMu.TryLock() {
		return
	}
	defer e.carrierNodesMu.Unlock()
	n, left, err := e.db.RetireEmptyCarrierNodes(bins.CarrierNodePrefix)
	if err == nil {
		if n > 0 {
			e.dbg("engine: carried bins: retired %d empty carrier node(s)", n)
			// The plant-wide node list carried them.
			e.feedDoors.FeedsChangedPlantWide()
		}
		e.carriersClear.Store(left == 0)
		return
	}
	// Deletes that may have removed a carrier node: the plant-wide node list
	// carried it.
	defer e.feedDoors.FeedsChangedPlantWide()
	e.carriersClear.Store(false)
	e.logFn("engine: carried bins: bulk retire of empty carrier nodes failed (%v) — "+
		"retrying one at a time, because one row pinned by a foreign key must not "+
		"leave every other carrier node on the list", err)
	all, lerr := e.db.ListNodes()
	if lerr != nil {
		e.logFn("engine: carried bins: list nodes for per-node retire: %v", lerr)
		return
	}
	for _, node := range all {
		if !node.IsSynthetic || !strings.HasPrefix(node.Name, bins.CarrierNodePrefix) {
			continue
		}
		// The query declines while any bin is still on it, so this is safe to
		// call against every carrier node including the occupied ones.
		if derr := e.db.DeleteCarrierNodeIfEmpty(node.Name); derr != nil {
			e.logFn("engine: carried bins: retire %s: %v", node.Name, derr)
		}
	}
}

// placeCarriedBinIfSettled is the per-bin body of the watch: place the bin as
// soon as the deck it is riding reports empty at rest, at the station it
// reported WHEN IT EMPTIED — and, while the deck reads loaded, ask the
// cancel-return policy whether to order it down (cancel_return.go).
//
// soleOnNode says this bin is the only one on its carrier node.
func (e *Engine) placeCarriedBinIfSettled(bin *bins.Bin, robotID string, robot fleet.RobotStatus, soleOnNode bool) {
	carrying, certain := service.RobotCarryingBin(robot)
	if !certain || carrying {
		// Still loaded, or mid-travel: leave it riding, and record that this
		// process saw the deck loaded, which makes the eventual empty reading a
		// watched transition. Only from a connected robot: robotsCache keeps a
		// robot RDS has lost, so a stale entry would re-arm the witness forever.
		// PIN: TestCarriedBin_ADisconnectedRobotDoesNotRefreshTheWitness
		if robot.Connected {
			e.markDeckLoaded(bin.ID)
			if certain && carrying {
				// Lifted again, as in watchOrderDeck: an earlier set-down is over.
				e.forgetDrop(bin.ID)
			}
		}
		// THE CANCEL-RETURN TRIGGER, on a reading that is certainly a loaded
		// deck at rest — an uncertain jack (lowering, mid-travel) is no basis
		// for an order that tells this robot to set a bin down.
		if certain && carrying {
			e.maybeReturnCarriedBin(bin, robotID, robot, soleOnNode)
		}
		return
	}

	// Frozen first, before any gate that can fail: the reading decays, the
	// gates may need another tick. From here the deck reads empty at rest, so
	// the bin is placed where it emptied or taken off the deck as lost by every
	// decline below (strandedAnomaly).
	// PIN: TestCarriedBin_AnAisleSetDownStrandsAndTheRobotsNextJobIsNotThisBin
	window := e.strandedSweepWindow()
	obs, verdict := e.freezeDrop(bin.ID, observeDrop(robotID, robot, clock.Now().UTC()), window)

	// A live recovery order (carried_bin_recovery.go) owns the bin: it chose a
	// destination and its arrival records the landing, so this watch stands
	// down rather than race it, ahead of every decline below. A failed read
	// stands down too: that costs one tick, proceeding is a double placement.
	// PIN: TestSweepCarriedBins_StandsDownForALiveRecoveryOrder
	live, err := e.liveRecoveryOrderForBin(bin.ID)
	if err != nil {
		e.logFn("engine: carried bins: bin %d — cannot tell whether a recovery order is live (%v); "+
			"standing down this tick rather than racing one", bin.ID, err)
		return
	}
	if live != nil {
		e.dbg("engine: carried bins: bin %d left to recovery order %d (%s)",
			bin.ID, live.ID, live.Status)
		return
	}
	switch verdict {
	case dropPlaceToCome:
		// Down, and the robot does not know where yet: the bin stays as it is,
		// on this watch, until fillBlankDrops has the place.
		return
	case dropUnwitnessed:
		// An empty deck this process never saw loaded is a Core that restarted
		// after the unload (freezeDrop), and no evidence. No position on the
		// note, so it stays constant and the repeat each tick logs once.
		// PIN: TestCarriedBin_UnwitnessedUnloadAfterARestartIsNeverPlaced
		e.strandedAnomaly(bin.ID, robotID, fleet.RobotStatus{}, false,
			"deck already empty when Core first looked (Core restarted) — drop not observed")
		return
	case dropGapped:
		// A different fact, so a different sentence: Core was up and heard
		// nothing about this robot for longer than a deck reading stays worth
		// anything, and the unload (or a hand lift) happened in that silence.
		// Positionless and constant, as above.
		// PIN: TestCarriedBin_ATelemetryGapIsNotAWitnessedDrop
		e.strandedAnomaly(bin.ID, robotID, fleet.RobotStatus{}, false,
			"deck last read loaded over "+e.deckWitnessRecency().String()+
				" before it read empty, nothing heard between — drop not observed")
		return
	case dropExpired:
		// The drop was watched, so the note keeps its coordinates; what has run
		// out is the right to act on them. The sample is kept so this stays the
		// answer rather than a fresh reading becoming one.
		// PIN: TestCarriedBin_AnExpiredObservationDeclinesAndIsNeverRetaken
		e.declineInferred(bin.ID, robotID, obs, e.placementIntent(bin.ID),
			"drop observed more than "+window.String()+" ago, never placed — too old to record", true)
		return
	}

	// No Busy check: the sample was frozen at rest when the deck emptied, and
	// what the robot does now says nothing about where it set the bin down.
	if !e.placeInferred(bin.ID, robotID, obs, true) {
		return
	}
	e.forgetDrop(bin.ID)
	// The bin has left the deck; if it was the last one, the carrier node has
	// served its purpose. Removed here rather than left to accumulate — a
	// lazily-created node per vehicle would otherwise be permanent furniture on
	// a table operators read. A robot carrying two keeps its node.
	e.retireEmptyCarrierNodes()
}

// sweepStrandedBins is the reconciliation half: it asks the world, not an
// event. Every bin riding a deck has its jack re-checked (sweepCarriedBinsAll),
// every unclaimed _TRANSIT bin whose order ended within the window has the
// A/B/C decision re-run against that order's robot, and every bin such an
// order set down short gets its return if it has none (sweepSetDownBins).
// Across a restart it recovers only a deck still loaded: a deck found empty
// was unloaded while Core was down, perhaps by hand (freezeDrop). It does not
// backfill: current telemetry stops describing an old bin, and an empty node
// there would take a phantom. Carrier bins are exempt from the window.
// PIN: TestStrandedSweep_DeclinesABinOlderThanTheWindow
// PIN: TestStrandedSweep_CarrierBinIsRecheckedDespiteAStaleOrder
func (e *Engine) sweepStrandedBins() {
	e.sweepCarriedBinsAll()

	stranded, err := e.BinService().ListAnomalies()
	if err != nil {
		e.logFn("engine: stranded sweep: list anomalies: %v", err)
		return
	}
	window := e.strandedSweepWindow()
	declined := 0
	for _, bin := range stranded {
		if bin.NodeName != transitNodeName || bin.LostByHand {
			// ListAnomalies also lists bins stray at other synthetic nodes (a
			// node group, a lane root); only a _TRANSIT bin has a robot to ask,
			// and not one a person's set-down left lost, whose note stands.
			continue
		}
		ord, robotID, ok := e.lastClaimingOrder(bin.ID)
		if !ok {
			// No order ever claimed it, or the order is gone. Stamp it so the
			// operator at least sees it, with the honest reason.
			e.strandedAnomaly(bin.ID, "", fleet.RobotStatus{}, false, "no claiming order on record")
			continue
		}
		if endedAt, fresh := e.terminalWithin(ord, window); !fresh {
			// Too old to infer from, or not terminal, or unreadable. Left as
			// the anomaly it already is — no stamp rewrite, because a later
			// sweep has nothing new to say about a bin it has declined.
			declined++
			e.dbg("engine: stranded sweep: bin %d declined — order %d ended %v (window %s)",
				bin.ID, ord.ID, endedAt, window)
			continue
		}
		robot, haveRobot := e.GetCachedRobotStatus(robotID)
		e.dbg("engine: stranded sweep: bin %d from order %d robot %q", bin.ID, ord.ID, robotID)
		e.placeStrandedBin(bin.ID, robotID, robot, haveRobot, false)
	}
	if declined > 0 {
		e.logFn("engine: stranded sweep: %d bin(s) left as anomalies — older than %s, "+
			"robot telemetry no longer describes where they went", declined, window)
	}
	e.sweepSetDownBins(window)
}

// sweepSetDownBins is the slow pass of the set-down bins' return
// (set_down_return.go): every order that ended within the window with a bin
// set down short has its return made, where the end's own pass made none (a
// restart in between, or a failed order's robot not yet idle). It reads one
// window further back for the failed orders whose robot never read idle in
// theirs, whose bins it holds (giveUpSetDownReturn).
// PIN: TestSetDownReturn_TheSweepMakesOnlyAMissingReturn
func (e *Engine) sweepSetDownBins(window time.Duration) {
	since := clock.Now().UTC().Add(-window)
	list, err := e.db.EndedWithARelaySince(since.Add(-window))
	if err != nil {
		e.logFn("engine: stranded sweep: %v", err)
		return
	}
	e.returnSetDownBinsOf(list, since)
}

// strandedSweepWindow is the config age limit, with the shipped default when
// config is absent (tests construct an Engine without one).
func (e *Engine) strandedSweepWindow() time.Duration {
	if e.cfg == nil || e.cfg.RDS.StrandedSweepWindow <= 0 {
		return defaultStrandedSweepWindow
	}
	return e.cfg.RDS.StrandedSweepWindow
}

// defaultStrandedSweepWindow mirrors config's shipped value for the nil-config
// path. The config comment carries the reasoning.
const defaultStrandedSweepWindow = 2 * time.Hour

// terminalWithin reports whether the order ended recently enough for its
// robot's position to still mean something, and when it ended. The end time
// is the terminal history row, not orders.updated_at: UpdateOrderVendor
// rewrites updated_at on every vendor status change, including ones the
// lifecycle refused on an ended order, so a stale order can look fresh. An
// unreadable or missing row, or a live order, reports false: this gates a
// write that moves a bin.
func (e *Engine) terminalWithin(ord *orders.Order, window time.Duration) (time.Time, bool) {
	if ord == nil || !protocol.IsTerminal(ord.Status) {
		return time.Time{}, false
	}
	h, err := e.db.LatestOrderHistoryForStatus(ord.ID, ord.Status)
	if err != nil {
		e.logFn("engine: stranded sweep: terminal row for order %d: %v", ord.ID, err)
		return time.Time{}, false
	}
	if h == nil {
		return time.Time{}, false
	}
	return h.CreatedAt, clock.Now().UTC().Sub(h.CreatedAt) <= window
}

// lastClaimingOrder finds the order that most recently owned this bin, and the
// robot it was on.
//
// A cart's orders are the orders with a row for it, kept after they end
// (bins.claimed_by is not), read newest first over order_bins_by_bin: the only
// durable link back from a stranded cart to the robot that was carrying it — for
// every cart of an order, not the one orders.bin_id named.
func (e *Engine) lastClaimingOrder(binID int64) (ord *orders.Order, robotID string, ok bool) {
	ords, err := e.db.ListOrdersByBin(binID, 1)
	if err != nil || len(ords) == 0 {
		return nil, "", false
	}
	return ords[0], ords[0].RobotID, true
}

// strandedAnomaly is branch C: leave the bin at _TRANSIT, stamp it, and record
// where the robot last was so the operator gets a map pin instead of a search.
func (e *Engine) strandedAnomaly(binID int64, robotID string, robot fleet.RobotStatus, haveRobot bool, why string) {
	// A stranded bin is not left on a deck: every caller that reaches here with
	// the bin on a carrier node has just read that deck empty at rest, so it
	// goes back to _TRANSIT as lost before it is stamped; the next sweep
	// retires the empty carrier node.
	// PIN: TestCarriedBin_AnAisleSetDownStrandsAndTheRobotsNextJobIsNotThisBin
	if _, err := e.BinService().TakeOffDeck(binID); err != nil {
		e.logFn("engine: stranded transit: bin %d: %v", binID, err)
	}
	note := strandedNote(robotID, robot, haveRobot, why)
	if err := e.BinService().MarkAnomalyWithPosition(binID, note); err != nil {
		e.logFn("engine: stranded transit: mark bin %d anomalous: %v", binID, err)
		return
	}
	// The write repeats every sweep; the log line must not. The carried-bin
	// note renders from the frozen sample, so an episode prints the same bytes
	// each tick; keyed on the note, a bin whose situation changes still says
	// so. The write is deduped one layer down (bins.MarkAnomalyWithNote).
	// PIN: TestDeclinedBin_UnchangedNoteDoesNotTouchUpdatedAt
	e.strandedNotesMu.Lock()
	if e.strandedNotes == nil {
		e.strandedNotes = map[int64]string{}
	}
	unchanged := e.strandedNotes[binID] == note
	e.strandedNotes[binID] = note
	e.strandedNotesMu.Unlock()
	if unchanged {
		return
	}
	detail := ""
	if haveRobot {
		detail = " [" + strandedDetail(robot) + "]"
	}
	e.logFn("engine: stranded transit: bin %d left at _TRANSIT — %s%s", binID, note, detail)
}

// ForgetStrandedNote re-arms the log for a bin an operator has just resolved,
// for the two doors in www: "I found it, it's at X" (apiClearTransitAnomaly)
// and the manual bin move. Both clear the anomaly in the database and cannot
// reach strandedAnomaly's map, so a bin recovered by hand and stranded again
// the same way would be re-flagged and not announced. On RecoveryService,
// which the handlers already reach, so ServiceAccess does not widen (its
// width is a tripwire, www/engine_iface_width_test.go); RecoverTransitAnomaly
// holds no Engine.
// PIN: TestStrandedBin_ReStrandAfterAnOperatorRecoveryIsStampedAndLogged
func (s *RecoveryService) ForgetStrandedNote(binID int64) { s.engine.forgetStrandedNote(binID) }

// forgetStrandedNote drops a bin's last-logged anomaly note, so the next
// stranding of that bin logs again rather than being suppressed as a repeat.
//
// Called when the bin is placed. Without it the map is a slow leak AND a
// silencer: a bin recovered and later stranded again in the same way would
// match its own stale note and say nothing.
func (e *Engine) forgetStrandedNote(binID int64) {
	e.strandedNotesMu.Lock()
	delete(e.strandedNotes, binID)
	e.strandedNotesMu.Unlock()
}

// strandedNote is the line an operator reads on the bins page: why, then the
// robot, the point it stands at and its x/y. Angle, the last point it passed,
// which may be far off, and the jack reading go to the log line (strandedDetail). The position is
// the cache's latest sample, ordered by Core's poll time; the robot's own
// clock is not consulted (robot clocks drift).
// PIN: TestStrandedNote_IsShort
func strandedNote(robotID string, robot fleet.RobotStatus, haveRobot bool, why string) string {
	if robotID == "" {
		return why
	}
	where := robotID
	if haveRobot {
		if st := robot.CurrentStation; st != "" {
			where += " at " + st
		}
		where += fmt.Sprintf(" (x=%.2f y=%.2f)", robot.X, robot.Y)
	}
	return why + "; " + where
}

// strandedDetail is the rest of the reading, for the log line only. A resting
// jack's -0.00001 prints as 0.0000, not -0.0000, so successive ticks print the
// same bytes and both dedups hold.
// PIN: TestStrandedDetail_NegativeZeroHeightPrintsAsZero
func strandedDetail(robot fleet.RobotStatus) string {
	height := fmt.Sprintf("%.4f", robot.LiftHeight)
	if height == "-0.0000" {
		height = "0.0000"
	}
	parts := []string{fmt.Sprintf("angle=%.2f", robot.Angle)}
	if robot.LastStation != "" && robot.LastStation != robot.CurrentStation {
		parts = append(parts, "last station "+robot.LastStation)
	}
	parts = append(parts, fmt.Sprintf("jack_state=%d height=%s", robot.JackState, height))
	return strings.Join(parts, "; ")
}
