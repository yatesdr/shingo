package helpers

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol/clock"
	"shingocore/store/plantclaims"
	"shingocore/store/reservations"
)

// place_bin.go — THE ONE PLACEMENT.
//
// ── WHY THIS EXISTS ───────────────────────────────────────────────────────
//
// Where a bin IS has exactly one home already: bins.node_id. This was never a
// homeless-fact problem, it was a WRITER problem — three code paths put a bin
// down, each doing the same five things in its own words, and the words drifted:
//
//	service.BinService.applyArrival          the single-bin arrival + the mid-plan set-down
//	store.ApplyMultiBinArrival               the multi-bin settle
//	recovery.RepairConfirmedOrderCompletion  the operator's completion repair
//
// Every defect this batch opened with lived in that drift. 445f79eb scoped
// applyArrival's unclaim to the placing order and coupled the bin reservation to
// it — and the other two writers did not get the fix, so a dig leg setting a
// blocker down still cleared whoever's claim it found. Before that, fe252c57
// made intermediate stores actually record and every stored bin came back
// unclaimed, because the only placement primitive available unclaimed
// unconditionally: 13 stranded bins against 1 on the lane-stress rig.
//
// EvictStaleGhostBinsTx is the precedent, one file over: it was extracted for
// exactly this reason ("so the paths cannot drift and no caller can forget the
// synthetic exemption") and it worked. This is the rest of the placement.
//
// ── WHAT IT OWNS, AND WHY EACH PIECE IS INSIDE RATHER THAN BESIDE ─────────
//
//  1. GHOST EVICTION, first. A completed delivery is physical proof the slot was
//     empty, so a different bin still recorded there is stale. Outside the
//     primitive it is a step a writer can forget — and the repair path did
//     forget it, until it was added there by hand.
//  2. THE node_id WRITE. The fact itself.
//  3. THE OWNER-SCOPED UNCLAIM. A handoff gives up THIS ORDER'S claim, not
//     whoever's is on the bin. Compound siblings stay exempt, deliberately.
//  4. THE BIN RESERVATION, coupled to (3): released only when the claim actually
//     ended here. Releasing it unconditionally strips the reservation off a bin
//     whose claim was correctly left standing — the same defect one layer down.
//  5. THE DESTINATION SLOT's claim and reservation. A bin has arrived, so the
//     dropoff claim is fulfilled.
//  6. THE STAGING STATE.
//
// Splitting 3 from 4, or 5 from 2, is what produced every bug above. They are
// one transaction's worth of one decision.
//
// ── WHAT IT DOES NOT OWN ──────────────────────────────────────────────────
//
// The burial-shadow instrument, which is post-commit and result-free and belongs
// to the callers that have an opinion about what a placement MEANT. And the
// order-side bookkeeping (completion stamps, junction rows, history) — this
// primitive is about where a bin is, and nothing else.

// BinPlacement is one bin going down at one node.
//
// It is a struct rather than eight positional parameters because the last three
// are two bools and a pointer, and a caller swapping `staged` for `releaseClaim`
// would compile silently and produce the fe252c57 regression exactly.
type BinPlacement struct {
	BinID    int64
	ToNodeID int64

	// PlacedByOrder is the order whose placement this is. It SCOPES THE UNCLAIM
	// and it cannot be inferred from the bin's own claim: a compound child's
	// placement can read claimed_by as a SIBLING's id: each leg claims its bin at
	// its handover (store.ClaimCompoundLegBinTx), sibling-scoped, so for a bin
	// appearing in several legs the latest leg's claim stands. Every production
	// caller has its own order in hand.
	PlacedByOrder int64

	// ReleaseClaim distinguishes a HANDOFF (true — the order is done with the
	// bin and gives it up) from a MID-PLAN SET-DOWN (false — the order will come
	// back for it, so the claim and the reservation that tracks it must survive).
	//
	// A store is not a handoff. Calling a handoff primitive for something that is
	// not a handoff is precisely the fe252c57 regression: every stored bin came
	// back unclaimed, the delivery path's teleport guard then refused it — rightly,
	// since unclaimed means no order vouches for where it is — and the bin stranded
	// at _TRANSIT with a carrier inside it while the cell it belonged to read empty.
	ReleaseClaim bool

	// ReleaseDestinationSlot releases the destination node's dispatch-time claim
	// and its slot reservation — the slot dual of the two bin releases above.
	//
	// True for the arrival writers, which is where the dispatch-time ClaimSlot is
	// taken. The repair path passes false, because an operator repair is
	// reconstructing a completion that already happened and the slot's claim, if
	// any, belongs to whatever is actually driving there now.
	ReleaseDestinationSlot bool

	// Staged and ExpiresAt are the arriving bin's staging state. A nil ExpiresAt
	// with Staged means staged with no countdown.
	Staged    bool
	ExpiresAt *time.Time
}

// ArrivalReturningSQL is the RETURNING list of every UPDATE that puts a bin
// at a node (Lane H, H.2): what the landing announces, read from the same
// statement that moves the bin, so the move costs no extra statement and the
// announcement cannot carry a mismatched pair.
//
//   - the placement stamp, nextval of bin_placement_seq (DECISIONS D10), taken
//     here so every placement Core records has one;
//   - the bin's count, generation and part as the statement leaves them;
//   - the node's name, and whether it is a place a station never binds at
//     (NodeNotASeatSQL: H.3, storage class, not sent). It is NOT
//     dispatch.isStorageDropoff, which counts every direct child of an NGRP
//     as storage for the slot claim, published or not; and NOT
//     service.IsStorageSlot, which counts a loader home as storage for the
//     staging state. A loader home or window is a node an Edge binds at
//     wherever it stands, and its landing goes to the station that publishes
//     it (D9; plantclaims.ResolveLandingAddress).
//
// Scanned by ScanPlaced, in this order. A var, not a const, because
// NodeNotASeatSQL is built by a function.
var ArrivalReturningSQL = `RETURNING nextval('bin_placement_seq'), uop_remaining, delta_epoch, payload_code,
	COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''),
	` + NodeNotASeatSQL

// NodeNotASeatSQL is the not-a-seat judgement on the node bins.node_id names,
// as one boolean expression over the row: true for a synthetic node, a node
// whose name starts with '_', a STOR, LANE or NGRP node, a direct child of a
// LANE, a direct child of an NGRP that no station claims or publishes, or no
// node at all.
//
// THE GROUP ARM ASKS WHO BINDS THERE, NOT WHERE IT STANDS (brief M eighth
// answers, step 3, the owner's Q3). A group's child is storage unless a
// station claims it or publishes it as a position: the rows
// plantclaims.ClaimingStationsSQL reads, which are exactly the rows the
// landing's own address read (plantclaims.ResolveLandingAddress) reads. So a
// loader window or home standing in a group is still a seat of the station
// that publishes it, and a storage slot nobody claims sends nothing and never
// falls to the last arm. It used to rule out every NGRP child, so a published
// window in a group heard no landing, ended no generation on its lift and had
// its counts told to nobody. Pins:
// TestPinH3_ALandingInAGroupGoesToTheStationPublishingTheChild,
// TestLift_OffAGroupsChildEndsTheGenerationOnlyWhereAStationPublishesIt,
// TestLifecycleAnnounce_ACountInAGroupGoesToTheStationPublishingTheChild
// (service) and TestPinH_EpochRefreshInAGroupGoesOnlyWhereAStationPublishesTheChild
// (uop). Cost: +0 statements; the claims read runs only for an NGRP child,
// and it scans style_claims (no index on core_node_name).
//
// In a RETURNING it reads the row as the statement left it (the arrival's
// destination); in a SET it reads the row as it was (the lift's source:
// bins.LiftToTransitTx, Lane H D11 (i), which bumps only a lift from a seat
// or of a streamed bin). One spelling, read by the landing, the lift, the
// lifecycle address (bins.LifecycleAddressSQL) and uop's epoch refresh
// (through bins.NodeNotASeatSQL), so none of them can disagree about what a
// seat is. A var, not a const, because ClaimingStationsSQL is a function.
var NodeNotASeatSQL = `COALESCE((SELECT n.is_synthetic OR left(n.name, 1) = '_'
	                 OR COALESCE(nt.code, '') IN ('STOR', 'LANE', 'NGRP')
	                 OR COALESCE(pt.code, '') = 'LANE'
	                 OR (COALESCE(pt.code, '') = 'NGRP'
	                     AND NOT EXISTS (` + plantclaims.ClaimingStationsSQL("n.name") + `))
	            FROM nodes n
	            LEFT JOIN node_types nt ON nt.id = n.node_type_id
	            LEFT JOIN nodes p ON p.id = n.parent_id
	            LEFT JOIN node_types pt ON pt.id = p.node_type_id
	           WHERE n.id = bins.node_id), true)`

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
}

// ScanPlaced reads ArrivalReturningSQL's columns into p.
func ScanPlaced(row interface{ Scan(...any) error }, p *Placed) error {
	return row.Scan(&p.PlacedSeq, &p.Count, &p.Epoch, &p.PayloadCode, &p.NodeName, &p.NotASeat)
}

// OnPlaced is the landing verb as a hook, for the store-level writers that own
// their transaction (the multi-bin settle, the completion repair, the hand
// move, the recovery): each calls it in its own transaction with what its
// UPDATE returned. Nil means nobody announces (a test, or a writer whose
// caller has no announcer).
type OnPlaced func(tx *sql.Tx, p Placed) error

// PlaceBinTx puts one bin down, inside the caller's transaction.
//
// Returns the placement (Placed), carrying the ids of any stale ghosts evicted
// at the destination, so callers can surface them as operator alerts, and what
// the landing announces. A normal arrival onto an empty slot evicts nothing and
// does no extra work.
//
// THE TRANSACTION IS THE CALLER'S, deliberately: every one of the three writers
// is placing a bin as part of something larger (an order completion, a multi-bin
// settle, a repair that also stamps completed_at), and a primitive that opened
// its own transaction would make those non-atomic — which is the partial-write
// class the R.26 assert exists to refuse.
func PlaceBinTx(tx *sql.Tx, p BinPlacement) (Placed, error) {
	// 1. Reconcile occupancy BEFORE placing the newcomer. Synthetic nodes are
	//    exempt, handled inside the helper.
	evicted, err := EvictStaleGhostBinsTx(tx, p.ToNodeID, p.BinID)
	if err != nil {
		return Placed{}, fmt.Errorf("reconcile stale ghost at node %d: %w", p.ToNodeID, err)
	}

	// 2. The fact, and what the landing announces about it (ArrivalReturningSQL:
	//    the placement stamp rides this statement, +0). An arrival leaves
	//    lifted_at alone (decision 44b): the stamp is the close of the
	//    generation the lift ended, and a window of that generation that
	//    started before the lift is the lifted cart's whenever it reaches Core
	//    (Lane H, D11 (ii)). Only the next bump clears it (bumpEpochRaw).
	placed := Placed{BinID: p.BinID, Evicted: evicted}
	if err := ScanPlaced(tx.QueryRow(
		`UPDATE bins SET node_id=$1, updated_at=NOW() WHERE id=$2 `+ArrivalReturningSQL, p.ToNodeID, p.BinID), &placed); err != nil {
		return Placed{}, fmt.Errorf("move bin %d: %w", p.BinID, err)
	}

	if p.ReleaseClaim {
		// 3. A HANDOFF GIVES UP THIS ORDER'S CLAIM, NOT WHOEVER'S IS THERE.
		//
		// This was `WHERE id=$1` and nothing else at all three writers, so a
		// placement cleared the claim on the bin regardless of who held it. The
		// bin usually IS the placer's, which is why it stood; the case it breaks
		// is the one this plant makes constantly. Lane-stress rig 2026-08-13: dig
		// leg order 9 set blocker bin 6 down at LSD_010 and wiped order 1's claim
		// on it; order 1 then picked up its OWN bin with no claim, its
		// intermediate set-down found "0 bins in transit under this claim", and
		// final delivery refused a robot carrying a bin nobody owned. Twice in one
		// 17-minute window.
		//
		// COMPOUND SIBLINGS STAY EXEMPT, deliberately. A leg's placement routinely
		// finds a SIBLING's id on the bin it is putting down; scoping strictly to
		// the placer would leave those claimed until the compound terminalized and
		// stall re-reservation of bins the dig has finished with. Same compound is
		// the same owner for this purpose.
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
		// 5. The slot dual: the bin has arrived, so the dropoff claim is
		//    fulfilled and the slot frees for re-reservation now rather than at
		//    the owning order's terminal transition. Both are no-ops for a LINE
		//    delivery, which is never slot-claimed or slot-reserved.
		//
		//    THE PLACER'S OWN, OR ITS COMPOUND FAMILY'S, as the bin's claim above:
		//    a leg's arrival frees a slot its parent or a sibling took for it.
		//    Another order's claim and row stand. Whether a bin can be set down
		//    at a slot a stranger holds rests on every storage drop holding its
		//    own slot row first, which no one place enforces; this does not
		//    depend on it.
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

	// 6. Staging state.
	//
	// ── ONE STATEMENT, ONE CLOCK (§R.98 stage D, ranked first) ────────────
	//
	// This wrote `staged_at=NOW()` — the database's clock — beside
	// `staged_expires_at=$1`, a value computed in Go from the injected clock, on
	// ONE ROW, in ONE STATEMENT. The two are the start and the end of the same
	// interval. Under any divergence between the domains the expiry could
	// precede the stamp, and the expiry sweep (since retired: staging no longer
	// expires) then freed a bin that was staged a moment ago.
	//
	// It was harmless on the rig only because the sim clock is wall-clamped, which
	// is itself a defect being fixed in this same stage — so this corner was one
	// config flag from live, and it was introduced by THIS campaign's own
	// placement primitive, into a column it did not audit for a clock.
	//
	// The triple is spelled once, in staging.go, and bins.Stage and
	// ReleaseStaged compose the same fragments: several writers of one fact, one
	// spelling.
	//
	// The `updated_at=NOW()` on the statements above is left alone deliberately —
	// bins.updated_at genuinely carries both domains across the tree, which is a
	// column-wide finding and not this statement's contradiction to fix.
	//
	// ── ONLY FROM available OR staged ─────────────────────────────────────
	//
	// Both arms are guarded by StagingOwnsStatusSQL. This wrote its status
	// unconditionally, so a flagged, maintenance or retired bin a robot put down
	// came back available — an operator's classification erased by a delivery.
	// A bin in a status the staging machine does not own keeps it, and keeps its
	// staging columns: the whole statement is a no-op for it. The node_id write
	// above is NOT conditional — where the bin is, is the fact this primitive
	// owns; its status belongs to the doors that set it.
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
