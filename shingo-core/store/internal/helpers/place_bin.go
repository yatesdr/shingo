package helpers

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol/clock"
	"shingocore/store/reservations"
)

// place_bin.go holds the one placement. Every writer that puts a bin down goes
// through PlaceBinTx, so ghost eviction, the node_id write, the owner-scoped
// unclaim, the bin reservation that lives exactly as long as that claim, the
// destination slot's release and the staging state are one decision in one
// transaction; split, they drift (PIN: TestPlacement_HasOneWriter). It owns
// where a bin is and nothing else: the burial-shadow instrument and the
// order-side bookkeeping (completion stamps, junction rows, history) stay with
// the callers.

// BinPlacement is one bin going down at one node. It is a struct rather than
// positional parameters so two bools cannot be swapped silently.
type BinPlacement struct {
	BinID    int64
	ToNodeID int64

	// PlacedByOrder is the order whose placement this is, and it scopes the
	// unclaim. It cannot be read off the bin's claim: each compound leg claims its
	// bin at its handover (store.ClaimCompoundLegBinTx), so a leg can find a
	// sibling's id there.
	PlacedByOrder int64

	// ReleaseClaim is true for a handoff (the order gives the bin up) and false
	// for a mid-plan set-down, where the claim and its reservation survive: a
	// store is not a handoff (service.BinService.ApplyIntermediateStore).
	// PIN: TestBinRoundTrip_IntermediateStoreThenFinalDelivery
	ReleaseClaim bool

	// ReleaseDestinationSlot releases the destination node's dispatch-time claim
	// and slot reservation. True for the arrival writers, which took them; the
	// repair path passes false, since a repaired completion already happened and
	// the slot's claim, if any, belongs to whatever is driving there now.
	ReleaseDestinationSlot bool

	// Staged and ExpiresAt are the arriving bin's staging state. A nil ExpiresAt
	// with Staged means staged with no countdown.
	Staged    bool
	ExpiresAt *time.Time

	// Source is the writer the placement row names (a PlacedBy name);
	// PlacedByArrival when empty.
	Source string

	// Moves is the caller's locks (LockMovesTx) when it places several bins in
	// one transaction and took them all first, the bins pinned (Moves.PinTx);
	// nil and PlaceBinTx locks and pins this bin's alone.
	Moves *Moves
}

// ArrivalReturningSQL is the RETURNING list of every UPDATE that puts a bin at a
// node: what the landing announces, read from the statement that moves the bin,
// so it costs no extra statement and cannot carry a mismatched pair. In
// ScanPlaced's order: the placement stamp (nextval of bin_placement_seq, so
// every placement has one, and a stamp drawn at nodes no station claims has no
// bin_placements row: the rows' stamps have gaps,
// PIN: TestPlacement_AMoveBetweenUnclaimedNodesDrawsAStampAndWritesNoRow); the
// bin's count, generation and part as the
// statement leaves them; the node's name; and NodeNotASeatSQL. Not-a-seat is
// neither dispatch's isStorageDropoff (every NGRP child is storage for the slot
// claim) nor service.IsStorageSlot (a loader home is storage for the staging
// state): a loader home or window is a seat of the station that publishes it
// (plantclaims.ResolveLandingAddress). A var because NodeNotASeatSQL is one.
var ArrivalReturningSQL = `RETURNING nextval('bin_placement_seq'), uop_remaining, delta_epoch, payload_code,
	COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''),
	` + NodeNotASeatSQL

// NodeNotASeatSQL is the not-a-seat judgement on the node bins.node_id names, as
// one boolean over the row: true for a synthetic node, a name starting '_', a
// STOR, LANE or NGRP node, a direct child of a LANE, a direct child of an NGRP
// that no station claims or publishes (ClaimingStationsSQL, the rows the
// landing's address reads), or no node. In a RETURNING it reads the row as the
// statement left it (the arrival's destination); the lift reads the node it
// left through NodeNotASeatAtSQL (bins.LiftToTransitTx). The landing, the lift
// and bins.LifecycleAddressSQL all read this one spelling. The claims read runs only
// for an NGRP child and scans style_claims (no index on core_node_name).
// PIN: TestPinH3_ALandingInAGroupGoesToTheStationPublishingTheChild
// PIN: TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt
// PIN: TestLifecycleAnnounce_ACountInAGroupGoesToTheStationPublishingTheChild
var NodeNotASeatSQL = NodeNotASeatAtSQL("bins.node_id")

// NodeNotASeatAtSQL is NodeNotASeatSQL on the node the SQL expression node
// names, for a statement whose row no longer holds that node in node_id: the
// lift's RETURNING judges the node it took the carrier from
// (bins.LiftToTransitTx). One spelling, so the two cannot drift.
// PIN: TestLift_ThePickupReachesEveryStationClaimingTheSeat
func NodeNotASeatAtSQL(node string) string {
	return `COALESCE((SELECT n.is_synthetic OR left(n.name, 1) = '_'
	                 OR COALESCE(nt.code, '') IN ('STOR', 'LANE', 'NGRP')
	                 OR COALESCE(pt.code, '') = 'LANE'
	                 OR (COALESCE(pt.code, '') = 'NGRP'
	                     AND NOT EXISTS (` + ClaimingStationsSQL("n.name") + `))
	            FROM nodes n
	            LEFT JOIN node_types nt ON nt.id = n.node_type_id
	            LEFT JOIN nodes p ON p.id = n.parent_id
	            LEFT JOIN node_types pt ON pt.id = p.node_type_id
	           WHERE n.id = ` + node + `), true)`
}

// Placed is one placement as its UPDATE left it: what the landing verb
// (service.BinService.announceLanding) announces. NotASeat is true for a
// place no station binds at, where no landing is sent.
type Placed struct {
	BinID       int64
	NodeName    string
	NotASeat    bool
	PlacedSeq   int64
	Count       int
	Epoch       int64
	PayloadCode string
	// Evicted are the stale ghosts PlaceBinTx moved off the node first.
	Evicted []int64
	// FromNode is the name of the node the bin left, as the move read it in
	// its transaction ("" for none).
	FromNode string
}

// ScanPlaced reads ArrivalReturningSQL's columns into p, then into then, the
// columns a statement returns after them (an INSERT's id).
func ScanPlaced(row interface{ Scan(...any) error }, p *Placed, then ...any) error {
	return row.Scan(append([]any{&p.PlacedSeq, &p.Count, &p.Epoch, &p.PayloadCode, &p.NodeName, &p.NotASeat}, then...)...)
}

// OnPlaced is the landing verb as a hook, for the store-level writers that own
// their transaction (the multi-bin settle, the completion repair, the hand
// move, the recovery, the create): each calls it in its own transaction with
// what its statement returned. Nil means nobody announces (a test, or a
// writer whose caller has no announcer).
type OnPlaced func(tx *sql.Tx, p Placed) error

// Left is one carrier leaving a node, as the statement that moved it read it:
// what the cart word tells that node (service.BinService.sendCartWord).
// NotASeat is NodeNotASeatSQL's judgement of the node left, PlacedSeq the
// placement stamp the moving statement drew.
type Left struct {
	BinID     int64
	NodeName  string
	NotASeat  bool
	PlacedSeq int64
}

// OnLeft is OnPlaced for a carrier leaving a node, for a store writer that
// owns its transaction (the retire). Nil means nobody is told.
type OnLeft func(tx *sql.Tx, l Left) error

// foundSQL is true, in PlaceBinTx's UPDATE, of a bin that comes off a synthetic
// node (_TRANSIT, a robot's deck) onto a physical one, $1. Its note, and a stamp
// put on it since its lift, said nobody could locate it. A stamp from before the
// lift says its count is in doubt, and stays, as any stamp does on a move from
// one physical node to another.
// PIN: TestLanding_ABinBroughtBackIsNoLongerLost
const foundSQL = `(SELECT o.is_synthetic AND NOT t.is_synthetic FROM nodes o, nodes t WHERE o.id=bins.node_id AND t.id=$1)`

// ReleasedHoldEndsSQL is, in an UPDATE of bins, a robot's lift of a bin a release
// took off quality hold (store.MarkHoldTx): who held it and since when leave the
// row, so no order's end puts the hold back. A held bin keeps both. A landing
// says it too, for a lift Core read nothing of.
// PIN: TestQualityHold_AReleaseThatEndsBeforeItsLiftIsHeldAgain
const ReleasedHoldEndsSQL = `hold_by=CASE WHEN quality_hold THEN hold_by ELSE '' END,
	hold_at=CASE WHEN quality_hold THEN hold_at END`

// PlaceBinTx puts one bin down, inside the caller's transaction, and returns
// the placement: what the landing announces, and the ids of any stale ghosts it
// evicted at the destination, for callers to surface as operator alerts. The
// transaction is the caller's because every writer places a bin as part of
// something larger (a completion, a multi-bin settle, a repair stamping
// completed_at) that must commit whole or not at all. It locks the stations
// first unless the caller did (BinPlacement.Moves), moves the bin off the node
// that read found, and writes its placement row (WritePlacementTx).
// PIN: TestMultiBinSettle_RefusalWritesNothing
func PlaceBinTx(tx *sql.Tx, p BinPlacement) (Placed, error) {
	// 0. The stations of both nodes, locked before any bins write (LockMovesTx),
	//    then the bin's own row (PinTx), before the eviction writes the others.
	m := p.Moves
	if m == nil {
		var err error
		if m, err = LockMovesTx(tx, MoveIntent{BinID: p.BinID, To: p.ToNodeID}); err != nil {
			return Placed{}, fmt.Errorf("move bin %d: %w", p.BinID, err)
		}
	}
	if !m.Pinned(p.BinID) {
		if err := m.PinTx(tx, p.BinID); err != nil {
			return Placed{}, fmt.Errorf("move bin %d: %w", p.BinID, err)
		}
	}
	// 1. Reconcile occupancy BEFORE placing the newcomer. Synthetic nodes are
	//    exempt, handled inside the helper.
	evicted, err := EvictStaleGhostBinsTx(tx, p.ToNodeID, p.BinID)
	if err != nil {
		return Placed{}, fmt.Errorf("reconcile stale ghost at node %d: %w", p.ToNodeID, err)
	}

	// 2. The fact, with what the landing announces (ArrivalReturningSQL), off
	//    the node the pin found (re-checked: a settle's earlier eviction may
	//    have taken it to _TRANSIT, Moves.PinTx), and its placement row. A bin
	//    that was lost is found (foundSQL).
	placed := Placed{BinID: p.BinID, Evicted: evicted}
	from, err := m.Rechecked(tx, p.BinID, func(from FromNode) error {
		return ScanPlaced(tx.QueryRow(`UPDATE bins SET node_id=$1, updated_at=NOW(), `+ReleasedHoldEndsSQL+`,
			anomaly_note=CASE WHEN `+foundSQL+` THEN '' ELSE anomaly_note END,
			anomaly_at=CASE WHEN `+foundSQL+` AND (last_lift_at IS NULL OR anomaly_at >= last_lift_at)
				THEN NULL ELSE anomaly_at END
			WHERE id=$2 AND `+NodeIsSQL("$3")+` `+ArrivalReturningSQL,
			p.ToNodeID, p.BinID, NullNode(from.ID)), &placed)
	})
	if err != nil {
		return Placed{}, fmt.Errorf("move bin %d: %w", p.BinID, err)
	}
	placed.FromNode = from.Name
	source := p.Source
	if source == "" {
		source = PlacedByArrival
	}
	if err := WritePlacementTx(tx, m, Placement{Seq: placed.PlacedSeq, BinID: p.BinID, Source: source,
		From: from.ID, To: p.ToNodeID}); err != nil {
		return Placed{}, err
	}

	if p.ReleaseClaim {
		// 3. A handoff gives up this order's claim, or a compound sibling's (same
		//    compound, same owner, or bins the dig is done with stay claimed),
		//    never a stranger's.
		//    PIN: TestApplyArrival_DoesNotClearAnotherOrdersClaim
		//    PIN: TestMultiBinSettle_CompoundChildScopesItsUnclaim
		res, err := tx.Exec(`
			UPDATE bins SET claimed_by=NULL, updated_at=NOW()
			 WHERE id=$1
			   AND (claimed_by IS NULL
			        OR claimed_by = $2
			        OR EXISTS (
			             SELECT 1 FROM orders placer, orders holder
			              WHERE placer.id = $2
			                AND holder.id = bins.claimed_by
			                AND placer.parent_order_id IS NOT NULL
			                AND holder.parent_order_id = placer.parent_order_id))`,
			p.BinID, p.PlacedByOrder)
		if err != nil {
			return Placed{}, fmt.Errorf("unclaim bin %d: %w", p.BinID, err)
		}
		// 4. The reservation lives exactly as long as the claim — released only
		//    when the claim actually ended HERE.
		if n, _ := res.RowsAffected(); n > 0 {
			if err := reservations.ReleaseByBin(tx, p.BinID); err != nil {
				return Placed{}, fmt.Errorf("release reservation on bin %d: %w", p.BinID, err)
			}
		}
	}

	if p.ReleaseDestinationSlot {
		// 5. The bin has arrived, so the dropoff claim is fulfilled and the slot
		//    frees now, not at the order's terminal transition. Only the placer's
		//    own or its compound family's (familyOfSQL); a stranger's claim and
		//    row stand. PIN: TestPlaceBin_AnArrivalLeavesAStrangersSlotAlone
		//    PIN: TestPlaceBin_AnArrivalFreesItsOwnAndItsFamilysSlot
		if _, err := tx.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW()
			 WHERE id=$1 AND (claimed_by IS NULL OR `+familyOfSQL("nodes.claimed_by", "$2")+`)`,
			p.ToNodeID, p.PlacedByOrder); err != nil {
			return Placed{}, fmt.Errorf("release destination slot claim node %d: %w", p.ToNodeID, err)
		}
		if _, err := tx.Exec(`DELETE FROM reservations
			 WHERE node_id=$1 AND `+familyOfSQL("reservations.order_id", "$2"),
			p.ToNodeID, p.PlacedByOrder); err != nil {
			return Placed{}, fmt.Errorf("release slot reservation on node %d: %w", p.ToNodeID, err)
		}
	}

	// 6. Staging state, from the app clock in one statement (staging.go spells
	//    it). Only from available or staged: a flagged, maintenance or retired
	//    bin keeps its status and staging columns, though node_id above always
	//    lands. PIN: TestPlaceBinTx_ArrivalStatusOnlyFromAvailableOrStaged
	now := clock.Now().UTC()
	if p.Staged {
		if _, err := tx.Exec(`UPDATE bins SET `+StagedSetSQL+`
			WHERE id=$3 AND `+StagingOwnsStatusSQL, now, NullableTime(p.ExpiresAt), p.BinID); err != nil {
			return Placed{}, fmt.Errorf("stage bin %d: %w", p.BinID, err)
		}
	} else {
		if _, err := tx.Exec(`UPDATE bins SET `+AvailableSetSQL+`
			WHERE id=$2 AND `+StagingOwnsStatusSQL, now, p.BinID); err != nil {
			return Placed{}, fmt.Errorf("set available bin %d: %w", p.BinID, err)
		}
	}
	// Where it now stands decides whether it is held: an unfinished carrier
	// landing in a partial home of its part is held from now; any other landing
	// is not held.
	if err := StampHeldSinceTx(tx, p.BinID); err != nil {
		return Placed{}, fmt.Errorf("held-since bin %d: %w", p.BinID, err)
	}

	return placed, nil
}

// familyOfSQL is the predicate "holder is placer, the placer's parent, or a
// sibling under the same parent", for a holder column and the placer's
// parameter. Parenthesised whole, so it can stand beside AND.
func familyOfSQL(holder, placer string) string {
	return `(` + holder + ` = ` + placer + ` OR EXISTS (
			SELECT 1 FROM orders pl, orders h
			 WHERE pl.id = ` + placer + ` AND h.id = ` + holder + `
			   AND pl.parent_order_id IS NOT NULL
			   AND (h.id = pl.parent_order_id OR h.parent_order_id = pl.parent_order_id)))`
}
