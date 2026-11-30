package nodes

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
	"shingocore/store/internal/nodetree"
	"shingocore/store/reservations"
)

// ListLaneSlots returns all child nodes of a lane, ordered by depth (ascending).
func ListLaneSlots(db *sql.DB, laneID int64) ([]*Node, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s
		WHERE n.parent_id=$1
		ORDER BY COALESCE(n.depth, 0) ASC`, SelectCols, FromClause), laneID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanNodes(rows)
}

// GetSlotDepth returns the depth for a node, or 0 if not set.
func GetSlotDepth(db *sql.DB, nodeID int64) (int, error) {
	var depth *int
	err := db.QueryRow(`SELECT depth FROM nodes WHERE id=$1`, nodeID).Scan(&depth)
	if err != nil {
		return 0, err
	}
	if depth == nil {
		return 0, nil
	}
	return *depth, nil
}

// BlockersInFrontOf returns every occupied slot strictly shallower than
// slotNodeID in the same lane, shallowest first: the set whose emptiness is
// reachability, by helpers.LaneBlockerPredicate (which says why it lives in
// store/internal). IsSlotAccessible is its emptiness, and dispatch's
// findBuriedBlockers reads it.
//
// A slot with no parent or no depth has nothing in front of it: (nil, nil). A
// slot that cannot be read is an error, not an empty list, and a caller should
// treat it as blocked: refusing to move is recoverable, moving into a lane
// whose state could not be read is not.
func BlockersInFrontOf(db *sql.DB, slotNodeID int64) ([]*Node, error) {
	slot, err := Get(db, slotNodeID)
	if err != nil {
		return nil, err
	}
	if slot.ParentID == nil || slot.Depth == nil {
		return nil, nil
	}

	rows, err := db.Query(fmt.Sprintf(`WITH lane_target AS (
			SELECT id, parent_id, depth FROM nodes WHERE id = $1
		)
		SELECT %s %s
		CROSS JOIN lane_target
		WHERE %s
		ORDER BY n.depth ASC`, SelectCols, FromClause, helpers.LaneBlockerPredicate("n", "lane_target")), slotNodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanNodes(rows)
}

// IsSlotAccessible reports whether no occupied slot sits shallower in the same
// lane: the emptiness of BlockersInFrontOf, for callers that want only the
// boolean. An unreadable lane returns false with the error, and a caller should
// not read that false as "nothing in the way": "could not tell" is not an
// answer to drive a robot on.
func IsSlotAccessible(db *sql.DB, slotNodeID int64) (bool, error) {
	blockers, err := BlockersInFrontOf(db, slotNodeID)
	if err != nil {
		return false, err
	}
	return len(blockers) == 0, nil
}

// FindStoreSlotInLane finds the deepest slot in a lane a store may put a bin on,
// for back-to-front packing: takeable (SlotTakeableSQL, so two stores pack into
// distinct slots), reachable from the mouth, and not in front of a bin a live
// order is coming for (findStoreSlot). It returns *Node though its WHERE reads
// bins, reservations and orders. It is FindStoreSlotInLaneExcluding for nobody.
func FindStoreSlotInLane(db *sql.DB, laneID int64) (*Node, error) {
	return FindStoreSlotInLaneExcluding(db, laneID, 0)
}

// FindStoreSlotInLaneExcluding is FindStoreSlotInLane made owner-aware: every
// "someone else holds this" clause and the burial guard skip excludeOrderID's
// own holds, so an order that already holds a slot in the lane can re-resolve
// and see it. The lane gate's re-bind at release needs this: the owner-blind
// form counts the order's own claim, reservation and delivery_node against its
// slot, returns a shallower one, and re-binding there undoes back-to-front
// packing. Owner-aware, the order's own slot comes back while it is still the
// best reachable pick, and a deeper slot freed meanwhile wins. excludeOrderID 0
// is the blind form: order ids are positive and claimed_by is NULL or a real id.
// PIN: TestBurialGuard_OrderPlacesRelativeToItsOwnClaim
func FindStoreSlotInLaneExcluding(db *sql.DB, laneID, excludeOrderID int64) (*Node, error) {
	n, err := findStoreSlot(db, laneID, excludeOrderID, true)
	if err == nil {
		return n, nil
	}
	// Why the miss, asked only on a miss: callers report a full lane (routine)
	// and a claim-closed one (rare, watched) differently and cannot tell them
	// apart from an empty result. A slot that appears with the burial clause off
	// and not with it was refused by the clause alone.
	// PIN: TestBurialGuard_AFullLaneIsNotReportedAsClosed
	if open, oErr := findStoreSlot(db, laneID, excludeOrderID, false); oErr == nil && open != nil {
		return nil, fmt.Errorf("no empty slot in lane %d: %w", laneID, ErrLaneClosedByClaim)
	}
	return nil, err
}

// ErrLaneClosedByClaim reports that a lane had a usable slot and the burial
// guard refused it: an order is coming for a bin deeper in the lane. It lets a
// caller tell "this lane is full" (routine) from "closed to stores right now"
// (rare, watchable, self-clearing); both try the next lane, so it changes
// reporting, not control flow. Callers match it with errors.Is. Its text names
// every arm of helpers.ComingForBinSQL, so a reader who meets an unclaimed bin
// does not go looking for a claim.
// PIN: TestErrLaneClosedByClaim_NamesEveryArm
var ErrLaneClosedByClaim = errors.New(
	"lane closed to stores: an order is coming for a bin deeper in this lane (claimed, aimed at by an order that lifts it there, or soft-held by a demand that dug for it)")

// findStoreSlot is the selector body. guard toggles the burial clause
// (storeBurialSQL); the off form only attributes a miss
// (FindStoreSlotInLaneExcluding), and nothing takes a slot with it off.
//
// The burial clause refuses a slot in front of a bin a live order other than
// the requester is coming for (helpers.ComingForBinSQL's arms); a plain soft
// hold is not one, being a plan re-resolved into a dig. Burying a hard-claimed
// bin has no cure: nothing re-plans a job the fleet already owns. A reshuffle's
// shuffle walk does not call this selector: it shares SlotTakeableSQL and asks
// its own burial set over the same arms (store.DB.SlotsBlockedByHardClaims).
// PIN: TestBurialGuard_RefusesInFrontOfAHardClaim, TestBurialGuard_SoftHoldIsBuriable
func findStoreSlot(db *sql.DB, laneID, excludeOrderID int64, guard bool) (*Node, error) {
	burial := "true"
	if guard {
		// Coming for a bin has three spellings (the claim, the aim at the bin's
		// slot, a dug-for demand's pending hold), and a committed requester reads
		// only parties already moving: storeBurialSQL composes both.
		// PIN: TestBurialGuard_RefusesInFrontOfABinAnOrderHasResolvedOnto
		// PIN: TestStoreBurst_DivertedOntoAMarkedLane_StagesInsteadOfParking
		burial = storeBurialSQL("n", "$1", "$2")
	}
	row := db.QueryRow(fmt.Sprintf(`SELECT %s %s
		WHERE n.parent_id = $1
		  AND n.is_synthetic = false
		  AND `+helpers.NodeEnabledSQL+`
		  AND `+SlotTakeableSQL("n", "$2")+`
		  -- THE MIRROR OF ALL THREE IS DELIBERATELY *NOT* ASKED HERE, and that
		  -- is a decision rather than an omission. The clauses above refuse to
		  -- PICK a slot somebody else holds and say nothing about the slots in
		  -- front of it, so a store can seal a deeper slot somebody is driving to
		  -- — which is how LSD_010 became a permanent bubble on the lane-stress
		  -- rig 2026-08-13.
		  --
		  -- Refusing it here breaks the thing that makes stores work. A burst of
		  -- five stores into one lane packs back-to-front, so every one of them
		  -- is by construction aimed in front of a deeper sibling's target; a
		  -- guard on that shape refuses all five and the lane sits empty
		  -- (TestStoreBurst_FiveAtOneDugLane, TestGateRelease_DeepestFirstAndTier1,
		  -- eight more).
		  --
		  -- SEQUENCING IS THE ANSWER ON A GATED LANE, AND ON NO OTHER. This
		  -- paragraph used to say that laneEntryCause's tiers hold a shallower
		  -- store until the deeper one has PLACED, so the ordinary burst never
		  -- entombs anything, flat. That is true only where the tiers RUN.
		  -- laneEntryCause has one production caller — gateEntryVerdict, inside
		  -- the gated release path — and a lane is gated only when there is
		  -- somewhere for its robots to stand. NO PLANT SPEC IN THIS REPO CARRIES
		  -- A PER-LANE gate_point ANY MORE: the waiting spots moved to the group
		  -- (wait_points on the NGRP — plants/master.yaml [demo] lists fifteen
		  -- for SYN_MARKET), and the per-lane key survives in Go only as the
		  -- documented legacy fallback that still wins the resolution where a
		  -- human sets it through the API. Springfield and Hopkinsville were
		  -- queried on 2026-08-31 (WALL) and carry zero lane_gate_point rows. So
		  -- the demo loop IS gated today, by the group key rather than the lane one;
		  -- the two real plants are not gated at all.
		  --
		  -- The pre-dispatch tiered park was deleted, so on an ungated lane nothing
		  -- sequences a burst at all: three stores select the three deepest
		  -- slots correctly and then ARRIVE in whatever order the fleet gives
		  -- them, and a mouth-first arrival seals the two behind it.
		  --
		  -- So the omission is still a decision — refusing the mirror here
		  -- refuses the legitimate five-store burst, and that is not negotiable
		  -- — but the mitigation is NOT plant-wide today. Entombment on an
		  -- ungated lane is arrival-order, and no clause in this query can see
		  -- it coming. A deeper order dying mid-sequence (the rig's order 7,
		  -- cancelled by the claim-wipe defect) is a second way to the same
		  -- bubble, not the only one.
		  --
		  -- The dig's shuffle search has no tiers and no sequencing either,
		  -- which is why it carries the guard: see
		  -- SlotsThatWouldEntombASpokenForSlot.
		  -- Accessibility guard: a slot is only a valid pick if no OCCUPIED slot
		  -- sits shallower in the same lane. The deepest-empty slot can otherwise
		  -- be stranded behind a shallow bubble (an occupied slot with empties
		  -- behind it), and a robot entering at the mouth could never reach it.
		  --
		  -- NOT owner-aware, unlike the three guards above it, and that asymmetry
		  -- is correct: occupancy is occupancy regardless of whose order put the
		  -- bin there. excludeOrderID exempts an order from its OWN holds; it can
		  -- never exempt it from a physical bin.
		  AND %s
		  -- The burial guard. Owner-aware through the SAME excludeOrderID
		  -- convention as the three clauses above: an order may always place
		  -- relative to its OWN claim, which is what lets the gate re-bind
		  -- re-resolve a slot behind a bin it is itself coming for.
		  AND %s
		ORDER BY COALESCE(n.depth, 0) DESC
		LIMIT 1`, SelectCols, FromClause,
		helpers.ReachableSQL("n"), burial), laneID, excludeOrderID)
	n, err := ScanNode(row)
	if err != nil {
		return nil, fmt.Errorf("no empty slot in lane %d", laneID)
	}
	return n, nil
}

// storeBurialSQL is findStoreSlot's burial clause for the candidate slot at
// alias, in the lane at laneExpr, asked for the order at ownerExpr: not in front
// of a bin a live party other than the owner is coming for (ComingForBinSQL). A
// committed requester, one the fleet has holding a slot row in the lane's group
// (reservations.SlotInGroupOfLaneSQL), counts only parties already moving
// (ComingForBinCommittedSQL): a plan never blocks a committed robot. The holder
// must not be terminal, since a finished order's cart rows can outlive it.
// PaperSlotsInGroup asks the same clause of a slot it offers, so paper is fenced
// exactly as a free slot is.
// PIN: TestBurialGuard_APlanNeverBlocksACommittedRobot, TestBurialGuard_AnUnsentOrdersAimIsAPlan
func storeBurialSQL(alias, laneExpr, ownerExpr string) string {
	committed := fmt.Sprintf(`EXISTS (SELECT 1 FROM orders req WHERE req.id = %s AND NOT (%s) AND %s)`,
		ownerExpr, helpers.AwaitingFleetSQL("req"), reservations.SlotInGroupOfLaneSQL("req.id", laneExpr))
	return fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM nodes held
			JOIN bins held_bin ON held_bin.node_id = held.id
			JOIN orders holder ON CASE WHEN %s THEN %s ELSE %s END
			WHERE holder.id <> %s
			  AND holder.status NOT IN (%s)
			  AND %s
		  )`, committed, helpers.ComingForBinCommittedSQL("holder", "held_bin", "held"),
		helpers.ComingForBinSQL("holder", "held_bin", "held"), ownerExpr, protocol.TerminalStatusSQLList(),
		helpers.ShallowerInSameLane(alias, "held"))
}

// PaperSlot is one lane slot of a group that is free but for one stranger's
// paper: a pending slot row tagged reservations.GroupRoomTag. HolderSent says
// the fleet has the holder, a committed robot; the chooser decides from it who
// may take the paper. The Holder* rank fields are the demand the holder presents
// at a rank comparison (orders.LoadDemandRank's columns); this read does not rank.
type PaperSlot struct {
	Slot            *Node
	LaneID          int64
	Holder          int64
	HolderSent      bool
	HolderPriority  int
	HolderCreatedAt time.Time
	HolderDemand    int64
}

// PaperSlotsInGroup returns every lane slot of the group the store selector
// would offer owner but for one stranger's groupRoom paper on it: enabled, not
// synthetic, takeable once that holder's pending row is set aside, reachable,
// and not in front of a bin a live party is coming for (findStoreSlot's
// predicate, the holder's promise lifted). Deepest first within each lane, one
// statement for the group. Lane slots only: a flat group's paper is a plain
// pending row, and nothing here offers one. The chooser (plan.Planner.ChooseDrop)
// asks it when the group has no free slot and decides who may take a row; the
// take is the store's (DB.ConfirmReleaseDrop, DB.TakeSlotByRank), re-checked
// under lock.
func PaperSlotsInGroup(db *sql.DB, groupID, owner int64) ([]PaperSlot, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s, n.parent_id, hr.order_id, NOT (%s), %s
		%s
		JOIN reservations hr ON hr.node_id = n.id AND hr.resource_kind = 'slot'
		     AND %s AND hr.reserved_by = '%s' AND hr.order_id <> $2
		JOIN orders ho ON ho.id = hr.order_id
		LEFT JOIN orders hp ON hp.id = ho.parent_order_id
		WHERE pn.parent_id = $1
		  AND n.is_synthetic = false
		  AND `+helpers.NodeEnabledSQL+`
		  AND %s
		  AND %s
		  AND %s
		ORDER BY n.parent_id, COALESCE(n.depth, 0) DESC`,
		SelectCols, helpers.AwaitingFleetSQL("ho"), helpers.DemandRankColumnsSQL("ho", "hp"), FromClause,
		reservations.BlockingStateSQL("hr."), reservations.GroupRoomTag,
		slotTakeable("n", "$2", "hr.order_id"), helpers.ReachableSQL("n"),
		storeBurialSQL("n", "n.parent_id", "$2")), groupID, owner)
	if err != nil {
		return nil, fmt.Errorf("paper slots in group %d: %w", groupID, err)
	}
	defer rows.Close()
	var out []PaperSlot
	for rows.Next() {
		var p PaperSlot
		var priority sql.NullInt64
		var createdAt sql.NullTime
		var demand sql.NullInt64
		n, err := ScanNode(withTrailingCols{rows, []any{&p.LaneID, &p.Holder, &p.HolderSent,
			&priority, &createdAt, &demand}})
		if err != nil {
			return nil, fmt.Errorf("scan paper slot in group %d: %w", groupID, err)
		}
		p.Slot = n
		p.HolderPriority, p.HolderCreatedAt, p.HolderDemand = int(priority.Int64), createdAt.Time, demand.Int64
		out = append(out, p)
	}
	return out, rows.Err()
}

// withTrailingCols scans a node row followed by extra columns.
type withTrailingCols struct {
	row   interface{ Scan(...any) error }
	extra []any
}

func (w withTrailingCols) Scan(dest ...any) error {
	return w.row.Scan(append(dest, w.extra...)...)
}

// SlotTakeableSQL is the one spelling of "may this order put a bin on this
// slot": no stranger's hard claim, no bin, no stranger's active slot reservation
// (the claim door's own test, exclusive per node, so a chooser that skips it
// offers a slot whose claim is refused while the holder holds it), and no other
// live order past pre-dispatch naming it as delivery_node. A pre-dispatch order
// counts only through the rows it holds: it chooses again when acquired.
// alias is the candidate node's alias; ownerExpr is the asking order's id (a
// placeholder such as "$2"), exempt from every clause; 0 exempts nobody. The
// store selector and the dig's shuffle walk (TakeableSlotsInGroup) both ask it.
// PIN: TestSlotSpokenFor_AParkedOrderThatOnlyNamesASlotDoesNotHoldIt
func SlotTakeableSQL(alias, ownerExpr string) string {
	return slotTakeable(alias, ownerExpr, "")
}

// slotTakeable is SlotTakeableSQL with one stranger's promise set aside:
// pendingHolderExpr's pending slot reservation, and that holder naming the slot
// as its delivery_node, do not count. "" sets nothing aside. TakeableSlotsInGroup
// asks it for a slot a ranked take could have, PaperSlotsInGroup for a paper slot.
func slotTakeable(alias, ownerExpr, pendingHolderExpr string) string {
	exceptHolder := ""
	if pendingHolderExpr != "" {
		exceptHolder = "\n\t\t\t  AND tk_ord.id <> " + pendingHolderExpr
	}
	return fmt.Sprintf(`%[5]s
		  AND NOT EXISTS (SELECT 1 FROM bins tk_bin WHERE tk_bin.node_id = %[1]s.id)
		  AND NOT %[3]s
		  AND NOT EXISTS (
			SELECT 1 FROM orders tk_ord
			WHERE tk_ord.delivery_node = %[1]s.name
			  AND tk_ord.status NOT IN (%[4]s) AND %[7]s
			  AND tk_ord.id <> %[2]s%[6]s
		  )`, alias, ownerExpr,
		reservations.SlotSpokenForByStrangerExceptSQL("tk_res", alias+".id", ownerExpr, pendingHolderExpr),
		protocol.TerminalStatusSQLList(),
		slotNotHardClaimedSQL(alias, ownerExpr), exceptHolder, helpers.PastPreDispatchSQL("tk_ord"))
}

// slotNotHardClaimedSQL is SlotTakeableSQL's hard-claim clause: nobody holds the
// slot's hard claim, or the owner does.
func slotNotHardClaimedSQL(alias, ownerExpr string) string {
	return fmt.Sprintf(`(%[1]s.claimed_by IS NULL OR %[1]s.claimed_by = %[2]s)`, alias, ownerExpr)
}

// SlotHeldByStrangerSQL is the part of SlotTakeableSQL that says another order
// holds the slot: a stranger's hard claim or active slot reservation, built from
// the same two clauses. It leaves out the bin and delivery_node clauses for a
// chooser with its own answer to them: loader placement judges a bin on the node
// by who is lifting it, and for a loader a live order that only names the node
// does not hold it (the first to claim goes, CheckDropoffCapacity). alias and
// ownerExpr are as SlotTakeableSQL's; an owner of 0 exempts nobody.
func SlotHeldByStrangerSQL(alias, ownerExpr string) string {
	return fmt.Sprintf(`(NOT %s OR %s)`,
		slotNotHardClaimedSQL(alias, ownerExpr),
		reservations.SlotSpokenForByStrangerSQL("hs_res", alias+".id", ownerExpr))
}

// SlotHeldByStranger asks SlotHeldByStrangerSQL of one node: whether an order
// other than owner holds a hard claim or an active slot reservation on it.
func SlotHeldByStranger(db *sql.DB, nodeID, owner int64) (bool, error) {
	var held bool
	err := db.QueryRow(`SELECT `+SlotHeldByStrangerSQL("n", "$2")+` FROM nodes n WHERE n.id = $1`,
		nodeID, owner).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("slot held on node %d: %w", nodeID, err)
	}
	return held, nil
}

// SlotSpokenForByStranger reports whether another order (anyone but owner) holds
// an active slot reservation on nodeID — the claim door's refusal, asked before
// the claim. For choosers that test a candidate's other holds in Go and need
// only this clause added; a chooser written in SQL composes SlotTakeableSQL
// instead. owner 0 exempts nobody.
func SlotSpokenForByStranger(db *sql.DB, nodeID, owner int64) (bool, error) {
	var spoken bool
	err := db.QueryRow(`SELECT `+reservations.SlotSpokenForByStrangerSQL("r", "$1", "$2"),
		nodeID, owner).Scan(&spoken)
	if err != nil {
		return false, fmt.Errorf("slot reservation on node %d: %w", nodeID, err)
	}
	return spoken, nil
}

// TakeableSlotsInGroup returns, by node id, every node of a group's shuffle pool
// (its direct children and the slots of its lanes) that SlotTakeableSQL admits
// for owner, in one statement for the group. It answers availability only:
// enabled, synthetic, lane-being-dug, burial, entombing and accessibility are
// the caller's rules. A slot takeable but for one stranger's pending slot
// reservation, held by an order not yet sent to the fleet, comes back with Free
// false, its Holder and the holder's demand rank (orders.LoadDemandRank's
// columns); the caller decides with DemandRank.Outranks whether it may take it.
// A slot neither free nor held only by such a promise is absent.
func TakeableSlotsInGroup(db *sql.DB, groupID, owner int64) (map[int64]SlotTake, error) {
	rows, err := db.Query(`
		SELECT n.id, (`+SlotTakeableSQL("n", "$2")+`),
		       ho.id, `+helpers.DemandRankColumnsSQL("ho", "hp")+`
		FROM nodes n
		LEFT JOIN reservations hr ON hr.node_id = n.id AND hr.resource_kind = 'slot'
		     AND `+reservations.BlockingStateSQL("hr.")+` AND hr.order_id <> $2
		LEFT JOIN orders ho ON ho.id = hr.order_id AND `+helpers.AwaitingFleetSQL("ho")+`
		LEFT JOIN orders hp ON hp.id = ho.parent_order_id
		WHERE (n.parent_id = $1
		       OR n.parent_id IN (SELECT lane.id FROM nodes lane WHERE lane.parent_id = $1))
		  AND ((`+SlotTakeableSQL("n", "$2")+`)
		       OR (ho.id IS NOT NULL AND `+slotTakeable("n", "$2", "hr.order_id")+`))`, groupID, owner)
	if err != nil {
		return nil, fmt.Errorf("takeable slots in group %d: %w", groupID, err)
	}
	defer rows.Close()
	out := map[int64]SlotTake{}
	for rows.Next() {
		var (
			id        int64
			t         SlotTake
			holder    sql.NullInt64
			priority  sql.NullInt64
			createdAt sql.NullTime
			demand    sql.NullInt64
		)
		if err := rows.Scan(&id, &t.Free, &holder, &priority, &createdAt, &demand); err != nil {
			return nil, fmt.Errorf("scan takeable slot in group %d: %w", groupID, err)
		}
		if !t.Free && demand.Valid {
			t.Holder = holder.Int64
			t.HolderPriority, t.HolderCreatedAt, t.HolderDemand = int(priority.Int64), createdAt.Time, demand.Int64
		}
		out[id] = t
	}
	return out, rows.Err()
}

// SlotTake is one slot as the dig walk's read sees it: free to the asker, or
// held only by Holder's pending slot reservation, whose demand ranks by
// HolderPriority, HolderCreatedAt and HolderDemand (orders.DemandRank's fields).
type SlotTake struct {
	Free            bool
	Holder          int64
	HolderPriority  int
	HolderCreatedAt time.Time
	HolderDemand    int64
}

// LaneForNode returns the LANE node that directly parents nodeID, or (nil, nil)
// if nodeID is not a direct child slot of a lane: a lane is a LANE-class node
// whose direct children are its depth-ordered slots, so the walk is one hop.
// Group-direct nodes, staging and a lane node itself return (nil, nil) and take
// no mouth exclusion. AuditLaneGeometry flags single-file geometry this walk
// cannot see.
func LaneForNode(db *sql.DB, nodeID int64) (*Node, error) {
	n, err := Get(db, nodeID)
	if err != nil {
		return nil, err
	}
	if n.ParentID == nil {
		return nil, nil
	}
	parent, err := Get(db, *n.ParentID)
	if err != nil {
		return nil, err
	}
	if parent.NodeTypeCode != protocol.NodeClassLANE {
		return nil, nil
	}
	return parent, nil
}

// LaneOf is LaneForNode for a node the caller already holds: the same walk from
// n's own ParentID, so one read (the parent's) where LaneForNode makes two, and
// none for a node with no parent. n should be a whole row as the doors read it
// (Get, GetByName, GetByDotName, ListChildren: every scan of SelectCols), not a
// node built by hand, which carries no ParentID and would read as no lane.
// LaneForNode keeps its own two reads, so the agreement test compares two walks.
// PIN: TestLaneOf_AgreesWithLaneForNode
func LaneOf(db *sql.DB, n *Node) (*Node, error) {
	return LaneOfWith(n, func(id int64) (*Node, error) { return Get(db, id) })
}

// LaneOfWith is LaneOf's walk with the parent read by get: a read view that
// keeps the nodes it has read (dispatch's attemptNodes) asks it with its own
// door, so the walk has one definition.
func LaneOfWith(n *Node, get func(id int64) (*Node, error)) (*Node, error) {
	if n.ParentID == nil {
		return nil, nil
	}
	parent, err := get(*n.ParentID)
	if err != nil {
		return nil, err
	}
	if parent.NodeTypeCode != protocol.NodeClassLANE {
		return nil, nil
	}
	return parent, nil
}

// GroupOf returns the node group nodeID is a member of: its nearest NGRP
// ancestor, so a lane slot's is its lane's group. nil when no ancestor is one.
// The node itself is not asked: a group is not a member of itself.
func GroupOf(db *sql.DB, nodeID int64) (*Node, error) {
	row := db.QueryRow(nodetree.AncestorsOf(1)+`
		SELECT `+SelectCols+` `+FromClause+`
		JOIN ancestors a ON a.id = n.id
		WHERE n.id <> $1 AND nt.code = $2
		ORDER BY a.depth LIMIT 1`, nodeID, protocol.NodeClassNGRP)
	n, err := ScanNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

// AuditLaneGeometry returns warnings about single-file lane geometry that
// LaneForNode's one-hop walk cannot see, so a misconfigured scene is loud at
// boot rather than silently ungated. Two smells: a real node with a depth other
// than 1 under a parent that is not a LANE, tiered like a lane slot but with no
// mouth exclusion (depth 1 is a flat position, plantspec's rule, and every node
// write keeps a depth directly under a group at 1, flattenOffLaneSQL); and a
// LANE nested directly under a LANE, whose slots the walk does not reach. It
// changes nothing, and an empty result means the scene is fully walkable. The
// boot logs each line.
func AuditLaneGeometry(db *sql.DB) ([]string, error) {
	var warnings []string

	tiered, err := db.Query(`
		SELECT n.name, COALESCE(pnt.code, ''), pn.name
		FROM nodes n
		JOIN nodes pn ON pn.id = n.parent_id
		LEFT JOIN node_types pnt ON pnt.id = pn.node_type_id
		WHERE n.depth IS NOT NULL AND n.depth IS DISTINCT FROM 1
		  AND n.is_synthetic = false
		  AND COALESCE(pnt.code, '') <> $1
		ORDER BY n.name`, protocol.NodeClassLANE)
	if err != nil {
		return nil, fmt.Errorf("audit lane geometry (tiered non-lane children): %w", err)
	}
	defer tiered.Close()
	for tiered.Next() {
		var name, parentClass, parentName string
		if err := tiered.Scan(&name, &parentClass, &parentName); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf(
			"node %q has a depth but its parent %q is %s, not a LANE — single-file geometry the mouth gate cannot see",
			name, parentName, classOrUntyped(parentClass)))
	}
	if err := tiered.Err(); err != nil {
		return nil, err
	}

	nested, err := db.Query(`
		SELECT n.name, pn.name
		FROM nodes n
		JOIN node_types nt ON nt.id = n.node_type_id
		JOIN nodes pn ON pn.id = n.parent_id
		JOIN node_types pnt ON pnt.id = pn.node_type_id
		WHERE nt.code = $1 AND pnt.code = $1
		ORDER BY n.name`, protocol.NodeClassLANE)
	if err != nil {
		return nil, fmt.Errorf("audit lane geometry (nested lanes): %w", err)
	}
	defer nested.Close()
	for nested.Next() {
		var name, parentName string
		if err := nested.Scan(&name, &parentName); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf(
			"lane %q is nested under lane %q — the one-hop walk cannot reach its slots",
			name, parentName))
	}
	return warnings, nested.Err()
}

// AuditLaneDepths returns boot warnings about lane children that hold a bin but
// have no depth. Nothing in the runtime path forbids one: plantspec refuses a
// spec'd slot's depth <= 0 (plantspec.Plant.Validate), but a scene can be edited
// outside the spec. Reachability ignores a depth-less sibling
// (helpers.LaneBlockerPredicate), so such a bin stands in a lane and nothing
// treats it as in the way; this makes that geometry loud. It filters neither
// is_synthetic nor enabled, as the reachability predicate filters neither, so
// it has the same reach as what it audits. It changes nothing, and the boot
// logs each line.
func AuditLaneDepths(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`
		SELECT n.name, ln.name, COUNT(b.id)
		FROM nodes n
		JOIN nodes ln ON ln.id = n.parent_id
		JOIN node_types lnt ON lnt.id = ln.node_type_id
		JOIN bins b ON b.node_id = n.id
		WHERE lnt.code = $1
		  AND n.depth IS NULL
		GROUP BY n.name, ln.name
		ORDER BY n.name`, protocol.NodeClassLANE)
	if err != nil {
		return nil, fmt.Errorf("audit lane depths: %w", err)
	}
	defer rows.Close()

	var warnings []string
	for rows.Next() {
		var name, laneName string
		var count int
		if err := rows.Scan(&name, &laneName, &count); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf(
			"node %q in lane %q holds %d bin(s) but has NO depth — reachability ignores depth-less siblings, "+
				"so nothing in that lane will ever treat those bins as being in the way",
			name, laneName, count))
	}
	return warnings, rows.Err()
}

func classOrUntyped(code string) string {
	if code == "" {
		return "untyped"
	}
	return code
}

// CountBinsInLane counts total bins across all slots in a lane.
// Lives here for convenience (single-table-coupled lane query) even though the
// COUNT runs over the bins table.
func CountBinsInLane(db *sql.DB, laneID int64) (int, error) {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM bins b
		JOIN nodes slot ON slot.id = b.node_id
		WHERE slot.parent_id = $1
	`, laneID).Scan(&count)
	return count, err
}
