package helpers

import (
	"fmt"

	"shingo/protocol"
	"shingocore/store/reservations"
)

// Reachability has one definition (docs/lanes.md, "Reachability — one
// definition"): a slot is reachable iff no occupied slot sits strictly shallower
// in the same lane. It lives in store/internal because store/nodes and store/bins
// both compose it, and the store-sub-pkg-isolation depguard rule denies a store
// sub-package its sibling aggregates but not store/internal.
//
// ShallowerInSameLane settles three choices: the sibling scope is correlated
// (the target's parent_id, not a lane parameter); self-exclusion is explicit, so
// widening `<` to `<=` stays correct; a NULL depth on either side is in front of
// nothing (a physical slot always has one: v215's nodes_parented_has_depth).

// ShallowerInSameLane is the geometry alone: `shallow` sits strictly in front of
// `deep` in the same lane, with no occupancy term. Both arguments name `nodes`
// rows in scope: a table alias, or a derived table exposing id/parent_id/depth
// (nodes.BlockersInFrontOf). It is separate from LaneBlockerPredicate because
// the burial guards ask the mirror question of an EMPTY candidate, which
// LaneBlockerPredicate's EXISTS(bins) term would refuse; every predicate here
// composes this one literal, so the depth comparison has one spelling.
// PIN: TestReachabilityHasExactlyOneSpelling
func ShallowerInSameLane(shallow, deep string) string {
	return fmt.Sprintf(`%[1]s.parent_id = %[2]s.parent_id
			  AND %[1]s.id != %[2]s.id
			  AND %[1]s.depth IS NOT NULL
			  AND %[2]s.depth IS NOT NULL
			  AND %[1]s.depth < %[2]s.depth`, shallow, deep)
}

// ComingForBinSQL is the burial guards' holder arm: the order at alias `holder`
// is coming for the bin at alias `bin`, which stands in the slot at alias
// `slot`. Every burial guard joins its holder through it (nodes.findStoreSlot,
// store.SlotsBlockedByHardClaims, nodes.ReadGroupSlotState); liveness is the
// caller's. The arms: the bin's hard claim; the aim (the holder's order_bins row
// lifting the bin at its slot); and the bin's pending reservation (one per bin,
// uq_reservations_bin_active, so a scalar subquery) whose holder is not yet with
// the fleet and has dig legs: a complex demand has no aim until its confirm, so
// its dig soft-reserves the bin it uncovers (digLaneTake.aim) and this arm keeps
// the slots the dig emptied from re-burying it.
func ComingForBinSQL(holder, bin, slot string) string {
	// The reservation arm is scoped twice. A sent order takes its bins by claim, so
	// a pending row it still carries is no robot coming
	// (PIN: TestStoreBurst_DivertedOntoAMarkedLane_StagesInsteadOfParking). A plain
	// soft hold has no time bound, so two movers parked on each other's holds would
	// refuse each other for ever (PIN: TestBurialGuard_SoftHoldIsBuriable).
	return fmt.Sprintf(`(%[1]s.id = %[2]s.claimed_by
			   OR EXISTS (SELECT 1 FROM order_bins aim WHERE aim.order_id = %[1]s.id AND aim.bin_id = %[2]s.id
			                AND %[6]s = %[3]s.name)
			   OR (%[1]s.id = (SELECT coming_r.order_id FROM reservations coming_r
			                    WHERE coming_r.bin_id = %[2]s.id AND coming_r.resource_kind = 'bin'
			                      AND %[4]s)
			       AND %[5]s
			       AND EXISTS (SELECT 1 FROM orders coming_dig WHERE coming_dig.parent_order_id = %[1]s.id)))`,
		holder, bin, slot, reservations.BlockingStateSQL("coming_r."), AwaitingFleetSQL(holder),
		StepNodeSQL(holder, "aim.pick_step"))
}

// ComingForBinCommittedSQL is ComingForBinSQL as a committed robot reads it:
// only parties already moving. The hard claim counts, and the aim counts only
// for a holder the fleet has; a pending row and an unsent order's aim are plans,
// and a plan never blocks a committed robot (nodes.storeBurialSQL says when a
// requester is one).
func ComingForBinCommittedSQL(holder, bin, slot string) string {
	return fmt.Sprintf(`(%[1]s.id = %[2]s.claimed_by
			   OR (EXISTS (SELECT 1 FROM order_bins aim WHERE aim.order_id = %[1]s.id AND aim.bin_id = %[2]s.id
			                AND %[5]s = %[3]s.name) AND NOT (%[4]s)))`,
		holder, bin, slot, AwaitingFleetSQL(holder), StepNodeSQL(holder, "aim.pick_step"))
}

// LaneBlockerPredicate is the definition: `blocker` is an occupied slot sitting
// strictly shallower than `target` in the same lane, as a bare boolean
// expression over two `nodes` rows in scope. It is the occupancy term plus
// ShallowerInSameLane. Occupancy reads `bins` alone: a shallower slot another
// order has only reserved or is inbound to is the mouth gate's question
// (dispatch's classifyLaneEntry), not this one.
func LaneBlockerPredicate(blocker, target string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM bins lane_blocker_bin WHERE lane_blocker_bin.node_id = %s.id)
			  AND %s`, blocker, ShallowerInSameLane(blocker, target))
}

// laneBlockerScan is the sibling scan wrapped by ReachableSQL and BuriedSQL:
// one row per occupied slot in front of `target`.
func laneBlockerScan(target string) string {
	return fmt.Sprintf(`SELECT 1 FROM nodes lane_blocker
			WHERE %s`, LaneBlockerPredicate("lane_blocker", target))
}

// ReachableSQL returns a boolean SQL expression, true iff the slot at alias
// `target` is reachable. Interpolate it into a WHERE clause or an ORDER BY key
// (store/bins ranks by it, accessibleEmptyTerms). It references only the
// target's own node columns, so it never shifts a caller's placeholder
// numbering. It takes no mouth argument: "in front of" derives from `depth`, and
// a lane has one mouth.
func ReachableSQL(target string) string {
	return "NOT " + BuriedSQL(target)
}

// BuriedSQL is the negation of ReachableSQL: true iff something occupied sits
// in front of `target`. The buried-bin readers want it in this direction.
func BuriedSQL(target string) string {
	return fmt.Sprintf("EXISTS (\n\t\t\t%s\n\t\t  )", laneBlockerScan(target))
}

// InTurnSQL is the predicate beside reachability: true iff the slot at alias
// `target` is IN TURN, every cart in front of it being collected: hard-claimed
// by a live order sent to the fleet whose pickup of that cart, at that slot,
// is with the fleet (PickupWithFleetSQL) or waits only on the order's own wait
// at this lane's spot (WaitsOnlyAtLaneSQL). A claimant held at a station, or
// behind any other wait, is not collecting the cart. A reachable slot is in
// turn. The finders ask it: a pull may claim an in-turn cart and its robot is
// sent to wait at the lane's waiting spot. It decides no entry: reachability is
// still the only question asked before a robot is let into the lane (dispatch's
// admit). Like ReachableSQL it reads only the target's own node columns.
// PIN: TestInTurn_ACartBehindCartsBeingCollectedIsInTurn
func InTurnSQL(target string) string {
	return fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM nodes turn_front
			  JOIN bins turn_bin ON turn_bin.node_id = turn_front.id
			 WHERE %[1]s
			   AND NOT EXISTS (SELECT 1 FROM orders turn_holder
			                     JOIN order_bins turn_aim ON turn_aim.order_id = turn_holder.id
			                                             AND turn_aim.bin_id = turn_bin.id
			                    WHERE turn_holder.id = turn_bin.claimed_by
			                      AND turn_holder.status NOT IN (%[2]s)
			                      AND NOT (%[3]s)
			                      AND %[4]s = turn_front.name
			                      AND %[5]s)
		  )`, ShallowerInSameLane("turn_front", target), protocol.TerminalStatusSQLList(),
		AwaitingFleetSQL("turn_holder"), StepNodeSQL("turn_holder", "turn_aim.pick_step"),
		"("+PickupWithFleetSQL("turn_holder", "turn_aim.pick_step")+" OR "+
			WaitsOnlyAtLaneSQL("turn_holder", "turn_aim.pick_step", "turn_front.parent_id")+")")
}

// PickupWithFleetSQL is true iff the step at plan position `step` of the order
// at alias `o` is already with the fleet: no wait it has not passed stands
// before it, so the waits ahead of the step number at most its wait_index (the
// fleet is sent the plan up to a wait, each later segment on that wait's
// release). It is dispatch's readHolder `unsent`, negated, in SQL. A plan that
// is not a JSON list has no wait. The order being with the fleet at all is the
// caller's (AwaitingFleetSQL).
func PickupWithFleetSQL(o, step string) string {
	return fmt.Sprintf(`(SELECT count(*) FROM jsonb_array_elements(
			CASE WHEN left(COALESCE(%[1]s.steps_json, ''), 1) = '[' THEN %[1]s.steps_json::jsonb ELSE '[]'::jsonb END
		  ) WITH ORDINALITY AS turn_step(step, pos)
		 WHERE turn_step.pos <= (%[2]s) AND turn_step.step->>'action' = '%[3]s') <= %[1]s.wait_index`,
		o, step, protocol.ActionWait)
}

// OutOfTurnSQL is InTurnSQL's negation: some cart in front of `target` is not
// being collected by a sent order. It implies BuriedSQL. The dig readers want
// it in this direction: a cart in turn waits for the carts in front to leave,
// and is not dug for.
func OutOfTurnSQL(target string) string {
	return "NOT " + InTurnSQL(target)
}

// EntombsASpokenForSlotSQL is true iff placing a bin at `candidate` would seal
// an empty slot deeper in the same lane that a live order is coming to fill: a
// stranger's hard claim or slot reservation on it, or a stranger past
// pre-dispatch naming it as delivery_node (one at rest that only names it holds
// nothing, nodes.SlotTakeableSQL). It is the burial guard's mirror, built on
// ShallowerInSameLane: the slot choosers refuse a spoken-for slot itself and say
// nothing of the slots in front of it. ownerParam is the placeholder for the
// asking order's id, or a literal 0 for an owner-blind reader: a dig is one,
// since a leg that entombs its own compound's next slot costs it that slot too.
// PIN: TestCreateWindow_SpokenForSlotReadersCountTheOrder
func EntombsASpokenForSlotSQL(candidate, ownerParam, terminalStatusList string) string {
	return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM nodes spoken
			 WHERE %s
			   AND NOT EXISTS (SELECT 1 FROM bins spoken_bin WHERE spoken_bin.node_id = spoken.id)
			   AND (
			        (spoken.claimed_by IS NOT NULL AND spoken.claimed_by <> %[2]s)
			     OR %[4]s
			     OR EXISTS (SELECT 1 FROM orders spoken_ord
			                 WHERE spoken_ord.delivery_node = spoken.name
			                   AND spoken_ord.status NOT IN (%[3]s) AND %[5]s
			                   AND spoken_ord.id <> %[2]s)
			   )
		  )`, ShallowerInSameLane(candidate, "spoken"), ownerParam, terminalStatusList,
		reservations.SlotSpokenForByStrangerSQL("spoken_res", "spoken.id", ownerParam),
		PastPreDispatchSQL("spoken_ord"))
}

// OwnsNoCargoSQL is the one SQL spelling of "this order moves no bin of its
// own": `alias` names an `orders` row in scope, and the bare boolean fragment is
// true when that order owns legs (a compound coordinator). Carrying no cart is
// true of a coordinator and of a defective order whose cart was never recorded,
// so the child rows decide, not bin_id, the order type or a flag; they are
// committed before the parent's transition (dispatch's createCompoundOrder runs
// writeCompoundChildren before BeginReshuffle). Go callers ask
// db.OrderOwnsNoCargo.
// PIN: TestCompletionAnomalies_ACompoundParentIsNotAMissingBin
// PIN: TestFolderPredicate_HasExactlyOneSpelling
func OwnsNoCargoSQL(alias string) string {
	return fmt.Sprintf(
		`EXISTS (SELECT 1 FROM orders leg WHERE leg.parent_order_id = %s.id)`, alias)
}

// WaitsOnlyAtLaneSQL is true iff exactly one wait of the order at alias `o`
// stands unpassed before its plan step `step` (the waits up to the step number
// wait_index + 1), and that wait is the order's current one, a lane wait on the
// lane whose id is the SQL expression `lane`: the robot is sent to that lane's
// spot, and its pickup is appended when the lane lets it in. A station wait
// before the pickup never satisfies it: the station, not the lane, releases it.
func WaitsOnlyAtLaneSQL(o, step, lane string) string {
	plan := fmt.Sprintf(`jsonb_array_elements(CASE WHEN left(COALESCE(%[1]s.steps_json, ''), 1) = '['
		THEN %[1]s.steps_json::jsonb ELSE '[]'::jsonb END)`, o)
	return fmt.Sprintf(`((SELECT count(*) FROM %[1]s WITH ORDINALITY AS lw_all(step, pos)
		  WHERE lw_all.pos <= (%[2]s) AND lw_all.step->>'action' = '%[5]s') = %[3]s.wait_index + 1
		AND EXISTS (SELECT 1 FROM %[1]s WITH ORDINALITY AS lw_here(step, pos)
		  WHERE lw_here.pos <= (%[2]s) AND lw_here.step->>'action' = '%[5]s'
		    AND lw_here.step->>'wait_kind' = '%[6]s' AND (lw_here.step->>'wait_lane')::bigint = %[4]s
		    AND (SELECT count(*) FROM %[1]s WITH ORDINALITY AS lw_before(step, pos)
		          WHERE lw_before.pos < lw_here.pos AND lw_before.step->>'action' = '%[5]s') = %[3]s.wait_index))`,
		plan, step, o, lane, protocol.ActionWait, protocol.WaitKindLane)
}
