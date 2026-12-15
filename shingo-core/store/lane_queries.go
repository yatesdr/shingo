package store

// lane_queries.go is the store's door onto the lane-scoped node queries in
// store/nodes/. The bin-returning lane searches (FindSourceBinInLane,
// FindBuriedBin, FindOldestBuriedBin) live here as cross-aggregate composition:
// they return *bins.Bin while their WHERE clause joins nodes via parent_id.

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/internal/helpers"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// ListLaneSlots returns all child nodes of a lane, ordered by depth
// (ascending).
func (db *DB) ListLaneSlots(laneID int64) ([]*nodes.Node, error) {
	return nodes.ListLaneSlots(db.DB, laneID)
}

// LaneHeldLeg is one compound leg waiting on a lane, with the state the liveness
// floor compares against afterwards to tell whether its pass moved it.
type LaneHeldLeg struct {
	OrderID    int64
	LaneID     int64
	QueueCause string
	// State mirrors dispatch.waiterState's tuple — status, wait index, vendor
	// order — assembled in SQL so the floor's before-snapshot costs one query
	// rather than one per leg.
	State string
}

// ListLaneHeldLegs returns every compound leg not yet handed to the fleet whose
// source or delivery node is a lane slot, across all lanes, with the state the
// liveness floor compares. It is ListHeldLegParentsInLane turned inside out and
// kept apart: the event path knows its lane and wants parents to re-drive, the
// floor knows nothing and wants legs with their state. They share one
// population, orders.AwaitingFleetSQL, so a leg visible to one is visible to
// the other.
func (db *DB) ListLaneHeldLegs() ([]LaneHeldLeg, error) {
	// The legs are selected first and the node graph joined to that small set,
	// rather than walking orders × slots. Both name forms match, as
	// ListHeldLegParentsInLane says: split_part(x, '.', 2) is a dotted name's
	// slot half and '' for a bare one, which matches no node.
	rows, err := db.DB.Query(fmt.Sprintf(`
		WITH legs AS (
			SELECT id, source_node, delivery_node, status, wait_index,
			       COALESCE(vendor_order_id, '') AS vendor_order_id,
			       COALESCE(queue_cause, '')     AS queue_cause
			FROM orders
			WHERE parent_order_id IS NOT NULL AND %s
		)
		SELECT DISTINCT legs.id, l.id, legs.queue_cause,
		       legs.status || '|' || legs.wait_index::text || '|' || legs.vendor_order_id
		FROM legs
		JOIN nodes n ON n.name IN (
			legs.source_node, legs.delivery_node,
			split_part(legs.source_node, '.', 2), split_part(legs.delivery_node, '.', 2)
		)
		JOIN nodes l ON l.id = n.parent_id
		JOIN node_types lt ON lt.id = l.node_type_id AND lt.code = 'LANE'`,
		orders.AwaitingFleetSQL("")))
	if err != nil {
		return nil, fmt.Errorf("list lane-held legs: %w", err)
	}
	defer rows.Close()

	var out []LaneHeldLeg
	for rows.Next() {
		var h LaneHeldLeg
		if err := rows.Scan(&h.OrderID, &h.LaneID, &h.QueueCause, &h.State); err != nil {
			return nil, fmt.Errorf("scan lane-held leg: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListHeldLegParentsInLane returns the distinct parents of compound legs that
// have not reached the fleet and whose source or delivery node is a slot of this
// lane: "who is waiting on this lane" for a leg with no other witness (a held
// leg stays `pending`, and its own path names only a sibling's dropoff as its
// releaser), so the event that frees the lane can find it. The population is
// orders.AwaitingFleetSQL, not `pending`: a leg whose fleet create was refused
// waits as `queued`. Both name forms match, bare ("SLN_002") and dotted
// ("LANE.SLN_002"), as planners write both and GetByDotName reads both.
// PIN: TestListHeldLegParentsInLane_MatchesDottedAndBareNames
// PIN: TestCompound_HeldLegResumesWhenTheLaneClears
func (db *DB) ListHeldLegParentsInLane(laneID int64) ([]int64, error) {
	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT DISTINCT o.parent_order_id
		FROM orders o
		JOIN nodes n ON n.parent_id = $1
		LEFT JOIN nodes p ON p.id = n.parent_id
		WHERE o.parent_order_id IS NOT NULL
		  AND %s
		  AND (
		        o.source_node   = n.name
		     OR o.delivery_node = n.name
		     OR o.source_node   = p.name || '.' || n.name
		     OR o.delivery_node = p.name || '.' || n.name
		  )`, orders.AwaitingFleetSQL("o")), laneID)
	if err != nil {
		return nil, fmt.Errorf("list held-leg parents in lane %d: %w", laneID, err)
	}
	defer rows.Close()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan held-leg parent: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ReleaseOccupancySetDown drops the occupancy rows of an order that has set a
// cart down, except on a lane where the order's cart is still to be recorded
// (helpers.CartOwedInLaneSQL). One statement, so the row and the record it waits
// for are read together. A row it keeps goes at the next call once the cart is
// recorded, or with the order (reservations.ReleaseByOrder).
// PIN: TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded
func (db *DB) ReleaseOccupancySetDown(orderID int64) error {
	if _, err := db.DB.Exec(`DELETE FROM reservations r
		 WHERE r.order_id = $1 AND r.resource_kind = `+reservations.OccupancyKindSQL()+`
		   AND NOT `+helpers.CartOwedInLaneSQL("r.order_id", "r.node_id"), orderID); err != nil {
		return fmt.Errorf("release occupancy of order %d at its set-down: %w", orderID, err)
	}
	return nil
}

// GetSlotDepth returns the depth for a node, or 0 if not set.
func (db *DB) GetSlotDepth(nodeID int64) (int, error) {
	return nodes.GetSlotDepth(db.DB, nodeID)
}

// IsSlotAccessible returns true if no occupied slots exist at a shallower
// depth in the same lane.
func (db *DB) IsSlotAccessible(slotNodeID int64) (bool, error) {
	return nodes.IsSlotAccessible(db.DB, slotNodeID)
}

// IsSlotInTurn reports whether every cart in front of the slot is being
// collected by a sent order. See nodes.IsSlotInTurn.
func (db *DB) IsSlotInTurn(slotNodeID int64) (bool, error) {
	return nodes.IsSlotInTurn(db.DB, slotNodeID)
}

// BlockersInFrontOf returns the occupied slots shallower than slotNodeID in its
// lane, shallowest first — the set IsSlotAccessible reports the emptiness of.
// See nodes.BlockersInFrontOf for the single definition of "in front of" and
// for why an error here must be read as blocked, not as reachable.
func (db *DB) BlockersInFrontOf(slotNodeID int64) ([]*nodes.Node, error) {
	return nodes.BlockersInFrontOf(db.DB, slotNodeID)
}

// LaneForNode returns the LANE node that directly parents nodeID, or nil if
// nodeID is not a direct child slot of a lane (the mouth-gate lane resolution).
func (db *DB) LaneForNode(nodeID int64) (*nodes.Node, error) {
	return nodes.LaneForNode(db.DB, nodeID)
}

// LaneOf is LaneForNode for a node the caller holds, read whole by a node door:
// one read, the parent's (nodes.LaneOf).
func (db *DB) LaneOf(n *nodes.Node) (*nodes.Node, error) {
	return nodes.LaneOf(db.DB, n)
}

// GroupOf returns the node group nodeID is a member of (its nearest NGRP
// ancestor; a lane slot's is its lane's group), or nil when it is in none.
func (db *DB) GroupOf(nodeID int64) (*nodes.Node, error) {
	return nodes.GroupOf(db.DB, nodeID)
}

// NodeStyleOrigins returns the (process, style) pairs that claim a node in the
// plant-claims mirror (style_claims), as canonical "process|style" strings. Empty
// when the node has no style claim — loaders/unloaders are structurally excluded
// from the mirror, so they resolve to no origin. This backs the tiered-entry
// same-origin classifier (two orders share an origin iff their demand nodes'
// pair sets are equal and non-empty).
func (db *DB) NodeStyleOrigins(nodeName string) ([]string, error) {
	rows, err := db.DB.Query(
		`SELECT DISTINCT process_id, style_id FROM style_claims WHERE core_node_name = $1`, nodeName)
	if err != nil {
		return nil, fmt.Errorf("node style origins %s: %w", nodeName, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p, s string
		if err := rows.Scan(&p, &s); err != nil {
			return nil, fmt.Errorf("node style origins %s scan: %w", nodeName, err)
		}
		out = append(out, p+"|"+s)
	}
	return out, rows.Err()
}

// ListChildNodesUnlocked is ListChildNodes with dig-held lanes filtered out in
// the query: the candidate read the group resolver scans. Each child carries its part pin in the same statement (nodes.LoaderPinJoin),
// so the group pick asks a pinned member its part from the pin (binresolver's
// payloadAllowedFor). The candidate set and the dig holds come out of one
// statement, so there is no gap between fetching a lane and deciding it is free.
// The asker is exempt from its own dig's hold: the order a dig was run for must
// see the bin it exposed (store/reservations/dig_exclusion.go tells why). Pass
// reservations.Anyone when no order is behind the scan; order ids are not zero.
// It joins nodes to reservations, so it lives at the outer store/ level.
func (db *DB) ListChildNodesUnlocked(parentID int64, asker reservations.DigAsker) ([]*nodes.Node, error) {
	args := append([]any{parentID, string(reservations.ModeDig)}, asker.Args()...)
	rows, err := db.DB.Query(fmt.Sprintf(`SELECT %s, %s %s%s
		WHERE n.parent_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM reservations dig_hold
			WHERE dig_hold.resource_kind = 'mouth'
			  AND dig_hold.node_id = n.id
			  AND `+reservations.ActiveStateSQL("dig_hold.")+`
			  AND dig_hold.mode = $2
			  AND %s
		  )
		ORDER BY n.name`, nodes.SelectCols, nodes.LoaderPinCols, nodes.FromClause, nodes.LoaderPinJoin,
		reservations.DigExclusionSQL("dig_hold.order_id", 3, 4)), args...)
	if err != nil {
		return nil, fmt.Errorf("list unlocked children of %d: %w", parentID, err)
	}
	defer rows.Close()
	var out []*nodes.Node
	for rows.Next() {
		n, err := nodes.ScanChildNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// LanesOccupiedInGroup returns the lanes of a group that a robot is inside (the
// presence row, not the dig claim). The dig's parking walk drops them from its
// pool, so it moves to a different lane rather than to a shallower slot of one
// admission would refuse (CauseLaneOccupied), which would bury the slot it
// skipped. It is not folded into ListChildNodesUnlocked, which sourcing shares:
// a robot inside a lane does not stop a bin being taken out of it.
// Scar: store-occupied-lane-leaves-the-parking-pool
func (db *DB) LanesOccupiedInGroup(groupID int64) (map[int64]bool, error) {
	rows, err := db.DB.Query(`
		SELECT DISTINCT r.node_id
		FROM reservations r
		JOIN nodes lane ON lane.id = r.node_id
		WHERE r.resource_kind = `+reservations.OccupancyKindSQL()+`
		  AND `+reservations.ActiveStateSQL("r.")+`
		  AND lane.parent_id = $1`, groupID)
	if err != nil {
		return nil, fmt.Errorf("list occupied lanes in group %d: %w", groupID, err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan occupied lane in group %d: %w", groupID, err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ListOutstandingDigClaims names the digs in a group that still owe a blocker a
// slot: a lane held under a dig claim with at least one non-terminal leg carrying
// no destination.
//
// It is the standoff tripwire's reader, which needs the identities: an edge in
// the holder-of-holder graph means something only for a dig waiting for
// parking, and a dig owing nothing cannot be a link in a cycle.
func (db *DB) ListOutstandingDigClaims(groupID int64, asker reservations.DigAsker) ([]int64, error) {
	args := append([]any{string(reservations.ModeDig), groupID}, asker.Args()...)
	rows, err := db.DB.Query(`
		SELECT DISTINCT dig_hold.order_id
		FROM reservations dig_hold
		JOIN nodes lane ON lane.id = dig_hold.node_id
		JOIN orders leg ON leg.parent_order_id = dig_hold.order_id
		WHERE `+owedDigLegWhere(), args...)
	if err != nil {
		return nil, fmt.Errorf("list outstanding dig claims in group %d: %w", groupID, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list outstanding dig claims in group %d scan: %w", groupID, err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DigFitFacts is what the plan-time dig verdict reads (plan.DigFits), in one
// statement. It counts no owed parking: running digs' parking is on paper (a
// pending slot reservation per blocker's leg), which the walk passes by.
// GrantedSlot / GrantedTo is the dug lane's shallowest slot in front of frontOf
// (the deepest blocker the dig would lift) that a live order other than the
// asker has claimed, been released into, and not yet landed on: its bin would
// land in front of the dig's legs. A claim behind the blockers is why the dig
// was asked for, and an order staged at a mark is waiting on the dig.
// PIN: TestC2aPin_ADigIsNotAdmittedOnALaneWhoseMouthIsGranted
// PIN: TestC2aPin_ARequesterWalledFromItsOwnSlotGetsItsDig
// PIN: TestC2aPin_AnOrderStagedAtItsMarkDoesNotHoldTheMouthAgainstADig
type DigFitFacts = domain.DigFitFacts

// DigFitFacts reads the verdict's facts for a dig of laneID in groupID.
func (db *DB) DigFitFacts(groupID, laneID int64, frontOf int, asker reservations.DigAsker, demandID int64) (DigFitFacts, error) {
	return digFitFacts(db.DB, groupID, laneID, frontOf, asker, demandID)
}

// DigFitFactsTx is DigFitFacts on the dig's own transaction: the verdict
// re-asked in its hand (dispatch digLaneTake).
func DigFitFactsTx(tx *sql.Tx, groupID, laneID int64, frontOf int, asker reservations.DigAsker, demandID int64) (DigFitFacts, error) {
	return digFitFacts(tx, groupID, laneID, frontOf, asker, demandID)
}

func digFitFacts(q interface {
	QueryRow(string, ...any) *sql.Row
}, groupID, laneID int64, frontOf int, asker reservations.DigAsker, demandID int64) (DigFitFacts, error) {
	args := append([]any{groupID}, asker.Args()...)
	args = append(args, laneID, frontOf, demandID)
	var f DigFitFacts
	err := q.QueryRow(fmt.Sprintf(`
		SELECT COALESCE(granted.name, ''), COALESCE(granted.claimed_by, 0),
		       COALESCE((SELECT g.name FROM nodes g WHERE g.id = $1), ''),
		       (SELECT COUNT(*) FROM reservations dr
		          JOIN nodes ds ON ds.id = dr.node_id
		          LEFT JOIN nodes dl ON dl.id = ds.parent_id
		         WHERE dr.order_id = $6 AND dr.resource_kind = '%s' AND `+reservations.ActiveStateSQL("dr.")+`
		           AND (ds.parent_id = $1 OR dl.parent_id = $1))
		FROM (SELECT 1) one
		LEFT JOIN LATERAL (
			SELECT s.name, s.claimed_by
			FROM nodes s
			JOIN orders placer ON placer.id = s.claimed_by
			WHERE s.parent_id = $4
			  AND COALESCE(s.depth, 0) < $5
			  AND placer.status NOT IN (%s)
			  AND placer.status <> '%s'
			  AND placer.id NOT IN ($2, $3)
			  AND (placer.parent_order_id IS NULL OR placer.parent_order_id NOT IN ($2, $3))
			  AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = s.id)
			ORDER BY COALESCE(s.depth, 0)
			LIMIT 1
		) granted ON true`, string(reservations.KindSlot), protocol.TerminalStatusSQLList(), protocol.StatusStaged), args...).
		Scan(&f.GrantedSlot, &f.GrantedTo, &f.GroupName, &f.DemandSlotsHeld)
	if err != nil {
		return DigFitFacts{}, fmt.Errorf("dig fit facts for lane %d in group %d: %w", laneID, groupID, err)
	}
	return f, nil
}

// owedDigLegWhere is the owed-leg predicate over dig_hold (a mouth row), lane
// and leg: the hold is a live dig on a lane of group $2, not the asker's ($3,
// $4), and the leg is non-terminal with no destination. $1 is the dig mode.
func owedDigLegWhere() string {
	return fmt.Sprintf(`dig_hold.resource_kind = 'mouth'
		  AND dig_hold.mode = $1
		  AND `+reservations.ActiveStateSQL("dig_hold.")+`
		  AND lane.parent_id = $2
		  AND %s
		  AND leg.status NOT IN (%s)
		  AND COALESCE(leg.delivery_node, '') = ''`,
		reservations.DigExclusionSQL("dig_hold.order_id", 3, 4),
		protocol.TerminalStatusSQLList())
}

// LaneAcceptsInbound reports whether a lane currently has no mouth hold that
// would block an inbound (store) share. It is compatible when every active mouth
// row is inbound — same-mode sharing is legal — and incompatible when any
// row is outbound or a dig. An empty lane is compatible. This mirrors the mouth
// gate's own admit rule (reservations/mouth.go admitMouth) for the inbound case.
// It is resolve-around's read, a ranking hint taken without the lane's advisory
// lock: the mouth gate still arbitrates admission, so a race costs one
// less-ideal lane choice.
func (db *DB) LaneAcceptsInbound(laneID int64) (bool, error) {
	holds, err := reservations.ActiveMouthRows(db.DB, laneID)
	if err != nil {
		return false, err
	}
	for _, h := range holds {
		if h.Mode != reservations.ModeInbound {
			return false, nil
		}
	}
	return true, nil
}

// FindSourceBinInLane finds the shallowest in-turn unclaimed bin in a lane
// matching the given payload code: reachable, or behind carts every one of
// which a sent order is collecting (helpers.InTurnSQL), so a pull claims it and
// its robot waits its turn at the lane's waiting spot. Cross-aggregate
// composition (bins ↔ nodes).
//
// A sourcing reader: the eligibility question is bins.BinSourceableSQLFor (the
// owner's own pending reservation does not hide a bin from it; owner 0 asks
// blind), plus the lane scope and IN TURN. Its synthetic arm keeps a synthetic
// node under a lane, should one appear, from yielding an in-flight bin.
// PIN: TestInTurn_ACartBehindCartsBeingCollectedIsInTurn
func (db *DB) FindSourceBinInLane(laneID int64, payloadCode string, owner int64) (*bins.Bin, error) {
	query := fmt.Sprintf(`%s
		WHERE b.node_id IN (SELECT id FROM nodes WHERE parent_id = $1)
		  AND `+bins.BinSourceableSQLFor("b.payload_code", "$3")+`
		  AND ($2 = '' OR b.payload_code = $2)
		  AND %s
		ORDER BY COALESCE(n.depth, 0) ASC
		LIMIT 1`, bins.BinJoinQuery, helpers.InTurnSQL("n"))
	row := db.QueryRow(query, laneID, payloadCode, owner)
	bin, err := bins.ScanBin(row)
	if err != nil {
		return nil, fmt.Errorf("no accessible bin in lane %d", laneID)
	}
	return bin, nil
}

// FindStoreSlotInLane finds the deepest empty slot in a lane for
// back-to-front packing.
func (db *DB) FindStoreSlotInLane(laneID int64) (*nodes.Node, error) {
	return nodes.FindStoreSlotInLane(db.DB, laneID)
}

// FindStoreSlotInLaneExcluding is FindStoreSlotInLane with excludeOrderID's own
// holds ignored — the owner-aware form the lane gate re-binds through, so a
// staged order can re-resolve and still see the slot it already holds. See
// nodes.FindStoreSlotInLaneExcluding for why the blind form is unusable there.
func (db *DB) FindStoreSlotInLaneExcluding(laneID, excludeOrderID int64) (*nodes.Node, error) {
	return nodes.FindStoreSlotInLaneExcluding(db.DB, laneID, excludeOrderID)
}

// TakeableSlotsInGroup is the store selector's availability question asked once
// for a whole group's shuffle pool. See nodes.TakeableSlotsInGroup.
func (db *DB) TakeableSlotsInGroup(groupID, owner int64) (map[int64]nodes.SlotTake, error) {
	return nodes.TakeableSlotsInGroup(db.DB, groupID, owner)
}

// PaperSlotsInGroup is the store selector's predicate asked once for a group's
// lane slots held only by a stranger's groupRoom paper, which a chooser takes by
// rank. See nodes.PaperSlotsInGroup.
func (db *DB) PaperSlotsInGroup(groupID, owner int64) ([]nodes.PaperSlot, error) {
	return nodes.PaperSlotsInGroup(db.DB, groupID, owner)
}

// LoadDemandRank is the demand an order presents at a rank comparison (a leg
// presents its parent's). See orders.LoadDemandRank.
func (db *DB) LoadDemandRank(orderID int64) (orders.DemandRank, error) {
	return orders.LoadDemandRank(db.DB, orderID)
}

// SlotSpokenForByStranger reports whether an order other than owner holds an
// active slot reservation on nodeID. See nodes.SlotSpokenForByStranger.
func (db *DB) SlotSpokenForByStranger(nodeID, owner int64) (bool, error) {
	return nodes.SlotSpokenForByStranger(db.DB, nodeID, owner)
}

// SlotHeldByStranger reports whether an order other than owner holds a hard
// claim or an active slot reservation on nodeID. See nodes.SlotHeldByStranger.
func (db *DB) SlotHeldByStranger(nodeID, owner int64) (bool, error) {
	return nodes.SlotHeldByStranger(db.DB, nodeID, owner)
}

// CountBinsInLane counts total bins across all slots in a lane.
func (db *DB) CountBinsInLane(laneID int64) (int, error) {
	return nodes.CountBinsInLane(db.DB, laneID)
}

// FindOldestBuriedBin finds the oldest out-of-turn bin in a lane (buried, and
// not behind carts sent orders are collecting: helpers.OutOfTurnSQL) by
// loaded_at/created_at timestamp. An in-turn bin is FindSourceBinInLane's.
// Unlike FindBuriedBin (which returns the shallowest buried bin for cheapest
// reshuffle), this returns the oldest buried bin for strict FIFO correctness.
// Cross-aggregate composition.
//
// A DIG READER, NOT A SOURCING READER — see FindBuriedBin for why the two stay
// reservation-blind, and what they compose instead of spelling.
func (db *DB) FindOldestBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error) {
	row := db.QueryRow(fmt.Sprintf(`%s
		WHERE b.node_id IN (SELECT id FROM nodes WHERE parent_id = $1)
		  AND `+bins.BinAtLiveNodeSQL+`
		  AND `+bins.BinUnclaimedSQL+`
		  AND `+bins.BinCarriesSourceableStockSQL+bins.PayloadBinTypeRuleArm("b.payload_code")+`
		  AND ($2 = '' OR b.payload_code = $2)
		  AND %s
		ORDER BY COALESCE(b.loaded_at, b.created_at) ASC, b.id ASC -- b.id breaks a load-time tie (B1)
		LIMIT 1`, bins.BinJoinQuery, helpers.OutOfTurnSQL("n")), laneID, payloadCode)
	bin, err := bins.ScanBin(row)
	if err != nil {
		return nil, nil, fmt.Errorf("no buried bin in lane %d", laneID)
	}
	slot, err := nodes.Get(db.DB, *bin.NodeID)
	if err != nil {
		return nil, nil, err
	}
	return bin, slot, nil
}

// FindBuriedBin finds a bin in a lane that is buried and out of turn
// (helpers.OutOfTurnSQL); an in-turn bin is FindSourceBinInLane's, not a
// dig's. Cross-aggregate composition (bins ↔ nodes).
//
// A dig reader, not a sourcing reader: it composes every arm of the sourcing
// predicate but the reservation (BinUnclaimedSQL, not BinNotReservedSQL), since
// a reservation on a buried bin is the reason to dig it. It keeps the live-node
// arm (a disabled node is dead to automation), the stock half, and the carrier
// rule, so a dig is not spent exposing a carrier nobody can take. Its verdicts
// are photographed in dispatch/binresolver/testdata/golden/dig_readers.json.
// PIN: TestRule6_OneAvailabilityTable
func (db *DB) FindBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error) {
	row := db.QueryRow(fmt.Sprintf(`%s
		WHERE b.node_id IN (SELECT id FROM nodes WHERE parent_id = $1)
		  AND `+bins.BinAtLiveNodeSQL+`
		  AND `+bins.BinUnclaimedSQL+`
		  AND `+bins.BinCarriesSourceableStockSQL+bins.PayloadBinTypeRuleArm("b.payload_code")+`
		  AND ($2 = '' OR b.payload_code = $2)
		  AND %s
		ORDER BY COALESCE(n.depth, 0) ASC
		LIMIT 1`, bins.BinJoinQuery, helpers.OutOfTurnSQL("n")), laneID, payloadCode)
	bin, err := bins.ScanBin(row)
	if err != nil {
		return nil, nil, fmt.Errorf("no buried bin in lane %d", laneID)
	}
	slot, err := nodes.Get(db.DB, *bin.NodeID)
	if err != nil {
		return nil, nil, err
	}
	return bin, slot, nil
}

// SpokenForBin is one bin in a lane that some live order has a hold on -- the
// shadow instrument's row (service/burial_shadow.go). It is a READ for
// measurement only.
type SpokenForBin struct {
	BinID    int64
	BinLabel string
	SlotName string
	Depth    int
	// HolderID is the live order holding the bin, resolved claim-first: a hard
	// claim names its owner directly, and a bin with only a soft reservation is
	// held by whoever reserved it.
	HolderID     int64
	HolderStatus string
	// HolderIsChild says the holder is a compound leg. It keys on the ORDER SHAPE
	// rather than on the absence of a reservation row deliberately: a leg is a leg
	// whether or not it has a ledger row.
	HolderIsChild bool
	// HardClaim is bins.claimed_by. Its absence with a live reservation present is
	// the SOFT hold -- a plan, not a robot, and the class the burial guard
	// deliberately does not respect.
	HardClaim bool
	// HeldSince is when the holder order came into existence (orders.created_at),
	// a sound lower bound for every hold class. It is compared with
	// destination_resolved_at and order_history.created_at, all app-clock
	// columns: a column is compared against the clock that wrote it.
	// Scar: store-burial-shadow-one-clock
	HeldSince time.Time
	// HeldFor is the hold's age against the caller's now (app clock): now minus
	// the reservation's created_at when one exists, else minus the order's. Both
	// are app-clock stamps (TestTimelineInsertsStampTheAppClock holds the
	// reservation's); a negative age clamps to 0.
	HeldFor time.Duration
}

// SpokenForBinsBehind returns every live-held bin sitting DEEPER in its lane than
// the slot `placedNodeID` -- the bins a placement there buries.
//
// The geometry is helpers.ShallowerInSameLane, as the burial guard composes it;
// the guard refuses on the hard-claim subset, this observes the whole set. Only
// a live holder counts: a terminal order's holds are released with its status
// write. `now` is the caller's clock.Now(), the clock that wrote the stamps.
func (db *DB) SpokenForBinsBehind(placedNodeID int64, now time.Time) ([]SpokenForBin, error) {
	rows, err := db.Query(fmt.Sprintf(`
		WITH placed AS (SELECT id, parent_id, depth FROM nodes WHERE id = $1)
		SELECT b.id, b.label, held.name, held.depth,
		       (b.claimed_by IS NOT NULL) AS hard_claim,
		       o.id, o.status, (o.parent_order_id IS NOT NULL) AS is_child,
		       o.created_at AS held_since,
		       -- ONE CLOCK FOR BOTH ARMS. These two branches produce values that
		       -- land in the same column and are compared against each other, so
		       -- measuring them against different clocks makes the column mean two
		       -- things. reservations.created_at is now stamped from the app clock
		       -- like orders.created_at, so $2 is the right reference for both;
		       -- SQL now() is the DATABASE's wall clock and is months away from it
		       -- under the sim's fast-forward.
		       EXTRACT(EPOCH FROM CASE
		           WHEN r.created_at IS NOT NULL THEN $2::timestamptz - r.created_at
		           ELSE $2::timestamptz - o.created_at
		       END) AS held_secs
		FROM nodes held
		CROSS JOIN placed
		JOIN bins b ON b.node_id = held.id AND b.status <> 'retired'
		LEFT JOIN reservations r
		       ON r.bin_id = b.id AND r.resource_kind = 'bin'
		      AND `+reservations.ActiveStateSQL("r.")+`
		JOIN orders o ON o.id = COALESCE(b.claimed_by, r.order_id)
		WHERE %s
		  AND COALESCE(held.is_synthetic, false) = false
		  AND (b.claimed_by IS NOT NULL OR r.order_id IS NOT NULL)
		  AND o.status NOT IN (%s)
		ORDER BY held.depth ASC`,
		helpers.ShallowerInSameLane("placed", "held"), protocol.TerminalStatusSQLList()), placedNodeID, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("spoken-for bins behind node %d: %w", placedNodeID, err)
	}
	defer rows.Close()
	var out []SpokenForBin
	for rows.Next() {
		var s SpokenForBin
		var heldSecs float64
		if err := rows.Scan(&s.BinID, &s.BinLabel, &s.SlotName, &s.Depth,
			&s.HardClaim, &s.HolderID, &s.HolderStatus, &s.HolderIsChild, &s.HeldSince, &heldSecs); err != nil {
			return nil, fmt.Errorf("spoken-for bins scan: %w", err)
		}
		if heldSecs < 0 {
			heldSecs = 0 // a hold stamped in the future is not a negative age
		}
		s.HeldFor = time.Duration(heldSecs * float64(time.Second))
		out = append(out, s)
	}
	return out, rows.Err()
}

// OrderCommittedToFleetAt returns the last moment this order's destination was
// committed and the robot moving toward it: the later of its in_transit (a gated
// order's release) and dispatched (the plain path's create) history rows. The
// burial shadow compares a claim's birth with it to tell a placement that
// skipped the store-slot selector from one a later claim invalidated. It errs
// late (the plain path's selector runs at sourcing), so the shadow prefers
// OrderDestinationResolvedAt and falls back to this. ok=false means no such row:
// the caller cannot compare and should take the loud arm.
func (db *DB) OrderCommittedToFleetAt(orderID int64) (time.Time, bool, error) {
	var at sql.NullTime
	err := db.QueryRow(`SELECT MAX(created_at) FROM order_history
		WHERE order_id=$1 AND status IN ('dispatched','in_transit')`, orderID).Scan(&at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("order %d fleet-commit time: %w", orderID, err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return at.Time.UTC(), true, nil
}

// StampDestinationResolved records the instant the store-slot selector chose
// `orderID`'s destination at intake.
//
// dispatch's LifecycleService.admit writes it, when resolveSyntheticDestination
// rewrote a group into a concrete slot, with the selector's own clock reading.
// COALESCE, not a bare set: a re-admitted order keeps its first stamp, since a
// retry moving it forward past claims the original resolve saw would quiet a
// real bypass.
func (db *DB) StampDestinationResolved(orderID int64, at time.Time) error {
	_, err := db.Exec(
		`UPDATE orders SET destination_resolved_at = COALESCE(destination_resolved_at, $2) WHERE id = $1`,
		orderID, at.UTC())
	if err != nil {
		return fmt.Errorf("order %d stamp destination-resolved: %w", orderID, err)
	}
	return nil
}

// StampDestinationBound records the instant the store-slot selector bound
// orderID's drop to a NEW slot after intake: the lane gate's re-bind, or its
// widen, moving the drop. A BARE SET, unlike StampDestinationResolved:
// the re-bind is a new look at a new slot, and the burial shadow asks when the
// selector last looked at the slot the bin was set down in. A later look is the
// loud direction there (more claims read as already held), so moving it forward
// cannot quiet a bypass.
func (db *DB) StampDestinationBound(orderID int64, at time.Time) error {
	if _, err := db.Exec(`UPDATE orders SET destination_resolved_at = $2 WHERE id = $1`,
		orderID, at.UTC()); err != nil {
		return fmt.Errorf("order %d stamp destination-bound: %w", orderID, err)
	}
	return nil
}

// ClearDestinationResolved forgets the selector's stamp: the destination the
// order names is no longer the selector's choice (a person's redirect, or the
// scanner sending a parked order back to its group to choose again at
// dispatch). The burial shadow then asks the fleet-commit time, as it does for
// any destination not chosen at intake (BinService.selectorLookedAt).
func (db *DB) ClearDestinationResolved(orderID int64) error {
	if _, err := db.Exec(`UPDATE orders SET destination_resolved_at = NULL WHERE id = $1`, orderID); err != nil {
		return fmt.Errorf("order %d clear destination-resolved: %w", orderID, err)
	}
	return nil
}

// OrderDestinationResolvedAt reports when intake's selector chose this order's
// destination, and whether it did at all.
//
// ok=false is the ordinary answer for an order whose destination was not chosen
// at intake (a sender named a concrete node, or a full group resolves at
// dispatch): the caller falls back to OrderCommittedToFleetAt. ok=false means
// "ask the other question"; an error means "could not ask" and takes the loud
// arm.
func (db *DB) OrderDestinationResolvedAt(orderID int64) (time.Time, bool, error) {
	var at sql.NullTime
	err := db.QueryRow(
		`SELECT destination_resolved_at FROM orders WHERE id = $1`, orderID).Scan(&at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("order %d destination-resolved time: %w", orderID, err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return at.Time.UTC(), true, nil
}

// OrderIsCompoundLeg reports whether an order is a compound (dig) child. The
// burial instrument asks it about the placing order: a dig leg picks its
// destination by the dig's walk, not the store-slot selector, so a dig burying a
// claimed bin is a known uncovered path rather than a guard bypass.
func (db *DB) OrderIsCompoundLeg(orderID int64) (bool, error) {
	var isChild bool
	err := db.QueryRow(`SELECT parent_order_id IS NOT NULL FROM orders WHERE id=$1`, orderID).Scan(&isChild)
	if err != nil {
		return false, fmt.Errorf("order %d compound-leg check: %w", orderID, err)
	}
	return isChild, nil
}

// LiveServiceDigInEpisode returns the id of a service dig running for this
// episode, or 0, and whether it asked. A dig running is a non-terminal order
// with a non-terminal child, the live question rather than a column, so it is
// true of every dig shape, a staged dweller digging from its mark included. It
// gates raising a second dig for one demand (dispatch's
// laneClearEpisodeAlreadyDigging). An empty origin is not asked (asked=false):
// the gate then sets no limit, rather than serialising every originless dig,
// and can record that its admission control did not run.
// PIN: TestAcceptance_ADiggingDwellerProposesNoSecondDig
func (db *DB) LiveServiceDigInEpisode(originID string) (digID int64, asked bool, err error) {
	if originID == "" {
		return 0, false, nil
	}
	var id int64
	qErr := db.QueryRow(fmt.Sprintf(
		`SELECT p.id FROM orders p
		  WHERE p.origin_id = $1 AND p.status NOT IN (%[1]s)
		    AND EXISTS (SELECT 1 FROM orders c
		                 WHERE c.parent_order_id = p.id AND c.status NOT IN (%[1]s))
		  ORDER BY p.id LIMIT 1`, protocol.TerminalStatusSQLList()), originID).Scan(&id)
	if qErr == sql.ErrNoRows {
		return 0, true, nil
	}
	if qErr != nil {
		return 0, false, fmt.Errorf("live service dig in episode %s: %w", originID, qErr)
	}
	return id, true, nil
}

// SlotsThatWouldEntombASpokenForSlot returns the slots in a group that a dig
// must not park a blocker in, because doing so would seal an EMPTY slot deeper
// in the same lane that a live order is coming to fill. It is the only caller
// of helpers.EntombsASpokenForSlotSQL: the store selector has no entombment term
// (docs/lanes.md, "Where a dig may park: the burial set"). Group-scoped and read
// once per pass, as the burial set is. Owner-blind: a compound that entombs a
// slot its own next leg is driving to costs the plant that slot all the same.
// PIN: TestCreateWindow_SpokenForSlotReadersCountTheOrder
func (db *DB) SlotsThatWouldEntombASpokenForSlot(groupID int64) (map[int64]bool, error) {
	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT DISTINCT n.id
		FROM nodes n
		JOIN nodes lane ON lane.id = n.parent_id
		WHERE lane.parent_id = $1
		  AND %s`, helpers.EntombsASpokenForSlotSQL("n", "0", protocol.TerminalStatusSQLList())), groupID)
	if err != nil {
		return nil, fmt.Errorf("slots that would entomb a spoken-for slot in group %d: %w", groupID, err)
	}
	defer rows.Close()

	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan entombing slot: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SlotsBlockedByHardClaims returns the slots in groupID strictly in front of a
// reachable bin a top-level order is coming for: where a dig may not park a
// blocker (docs/lanes.md, "Where a dig may park: the burial set"). claimant is
// the order that will place the bin: the dwelling dig leg at release, 0 at plan
// time. A claimant the fleet has reads only parties already moving
// (ComingForBinCommittedSQL); plan time and an unsent claimant read all three
// arms, in the same statement. PIN: TestBurialExclusionOneSpelling
// PIN: TestC2bPin_APlanNeverBlocksACommittedLegsParking
// Scar: store-burial-set-reachable-only
func (db *DB) SlotsBlockedByHardClaims(groupID, claimant int64) (map[int64]bool, error) {
	committed := fmt.Sprintf(`EXISTS (SELECT 1 FROM orders placer WHERE placer.id = $2 AND NOT (%s))`,
		helpers.AwaitingFleetSQL("placer"))
	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT DISTINCT n.id
		FROM nodes n
		JOIN nodes lane ON lane.id = n.parent_id
		WHERE lane.parent_id = $1
		  AND EXISTS (
			SELECT 1 FROM nodes held
			JOIN bins held_bin ON held_bin.node_id = held.id
			JOIN orders holder ON CASE WHEN %s THEN %s ELSE %s END
			WHERE held_bin.status <> 'retired'
			  AND holder.parent_order_id IS NULL
			  AND holder.status NOT IN (%s)
			  AND %s
			  AND %s
		  )`, committed, helpers.ComingForBinCommittedSQL("holder", "held_bin", "held"),
		helpers.ComingForBinSQL("holder", "held_bin", "held"), protocol.TerminalStatusSQLList(),
		helpers.ShallowerInSameLane("n", "held"), helpers.ReachableSQL("held")), groupID, claimant)
	if err != nil {
		return nil, fmt.Errorf("slots blocked by hard claims in group %d: %w", groupID, err)
	}
	defer rows.Close()

	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan blocked slot: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}
