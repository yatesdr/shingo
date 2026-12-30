package store

// orders.go is the store's door onto store/orders, where order CRUD and history
// live. The cross-aggregate methods (a dig leg's steal and pencil, HoldLegTx;
// TerminalizeOrder; FailOrderAtomic) live here because they write orders and
// bins in one transaction.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// CreateOrder is the store's own door onto orders.Create, in a transaction of
// its own, for test fixtures: every order a door creates is issued (dispatch).
//
// IT OPENS A TRANSACTION BECAUSE Create WRITES TWO ROWS: the order and its birth
// history row. Handed a *sql.DB those are separate autocommits, so a failure
// between them leaves either an order with no birth certificate — nowhere for
// SetQueueDetail to stamp a cause — or a committed order the caller was told did
// not get created. Both rows, or neither.
func (db *DB) CreateOrder(o *orders.Order) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := orders.Create(tx, o); err != nil {
		return err
	}
	return tx.Commit()
}

// CompoundChild is a dig leg as its compound's transaction holds it (HoldLegTx):
// the leg's issued row and its parking pencil. Declared here (not in the
// orders sub-package) because the steal and the pencil are cross-aggregate.
type CompoundChild struct {
	Order *orders.Order // the leg, issued: its bin_id is the bin it moves
	// Park is the parking slot this leg pencils at its issue (a pending slot
	// reservation in its name), 0 for none. ParkByRank: the dig's walk offered
	// it by rank, so a stranger's pending promise on it is taken
	// (takeSlotByRankTx) under ParkNamed's demand, the holder told ParkNote.
	Park       int64
	ParkByRank bool
	ParkNamed  int64
	ParkNote   HolderNote
}

// ErrParkingTaken is a dig's issue refused because the parking slot the walk found
// for one of its blockers was taken between the walk and the issue: another
// order's reservation is on it, and the dig cannot take it by rank. Nothing was
// written. Dispatch reads it as a short walk (no-shuffle-slot).
var ErrParkingTaken = errors.New("a dig's parking slot was taken before its issue")

// ParkingTakenError names the slot. It unwraps to ErrParkingTaken.
type ParkingTakenError struct {
	SlotID int64
	LegSeq int
}

func (e *ParkingTakenError) Error() string {
	return fmt.Sprintf("%s: slot %d for the leg at sequence %d", ErrParkingTaken, e.SlotID, e.LegSeq)
}

func (e *ParkingTakenError) Unwrap() error { return ErrParkingTaken }

// MarkCompoundLegsWaiting writes the turn wait on every pending leg of parentID
// after sequence first: one UPDATE (dispatch markLegsWaitingTheirTurn).
func (db *DB) MarkCompoundLegsWaiting(parentID int64, first int, reason, code, cause string) error {
	_, err := db.Exec(`UPDATE orders SET queue_reason=$3, queue_code=$4, queue_cause=$5, updated_at=$6
		WHERE parent_order_id=$1 AND sequence>$2 AND status=$7`,
		parentID, first, reason, code, cause, clock.Now().UTC(), string(protocol.StatusPending))
	if err != nil {
		return fmt.Errorf("mark dig %d's later legs waiting: %w", parentID, err)
	}
	return nil
}

// pencilParkingTx is a leg's parking pencil at its dig's issue: a pending slot
// reservation in the leg's name on c.Park, taken from a stranger's pending
// promise by rank when the walk offered it so. A slot already on someone's paper
// that the dig cannot take refuses the issue (*ParkingTakenError).
func pencilParkingTx(tx *sql.Tx, legID int64, c CompoundChild) error {
	err := reservations.AcquireSlot(tx, legID, c.Park, reservations.ByDigParking)
	if err == nil {
		return nil
	}
	if !errors.Is(err, reservations.ErrReservationConflict) {
		return fmt.Errorf("pencil parking slot %d for leg %d: %w", c.Park, legID, err)
	}
	if c.ParkByRank {
		_, _, tErr := takeSlotByRankTx(tx, c.Park, legID, c.ParkNamed, c.ParkNote)
		if tErr == nil {
			return nil
		}
		if !errors.Is(tErr, ErrNoSlotTake) {
			return tErr
		}
	}
	return &ParkingTakenError{SlotID: c.Park, LegSeq: c.Order.Sequence}
}

// CompoundLanes is a dig's lane step in the transaction that writes its legs:
// LaneIDs are locked (reservations.LockLanesTx) before the parent's row, and
// Admit writes the mouth rows for those lanes after it, taking no lock of its own
// (reservations.AdmitLockedLanesTx).
type CompoundLanes struct {
	LaneIDs []int64
	Admit   func(*sql.Tx) error
}

// ErrBlockerClaimed is the sentinel behind BlockerClaimedError, for callers that
// only need to know WHICH refusal this was.
var ErrBlockerClaimed = errors.New("bin held by an order outside the compound")

// BlockerClaimedError is a dig's issue refused because a bin a leg needs is held
// by an order outside the compound. Unlike the other errors of an issue
// (OpenCompoundTx, HoldLegTx), which are faults, this is congestion: the holder
// is a live order that will drop the claim, most often a retrieve whose robot is
// driving the blocker out. So the dig waits rather than fails: the dispatch
// callers map it to a transient planning error and park (dispatch's
// planBuriedReshuffle). HolderID is 0 when the holder could not be read back.
// PIN: TestBlockerClaimedError_CarriesTheHolder
type BlockerClaimedError struct {
	BinID    int64 // the bin the leg wanted
	ChildID  int64 // the leg that wanted it
	ParentID int64 // the compound the leg belongs to
	HolderID int64 // the order actually holding the claim, or 0 if unreadable
	// Promised names the releaser. False: the holder has a hard claim, a robot is
	// committed, and the wait ends when its drive does. True: the holder has a
	// promise (a pending reservation, no robot) that outranked this dig, and the
	// wait ends when that demand takes its bin or ends. The dispatch caller picks
	// its queue cause by it, so an operator is not told to wait for a drive that
	// has not started.
	Promised bool
}

func (e *BlockerClaimedError) Error() string {
	if e.Promised {
		return fmt.Sprintf("claim bin %d for child %d: promised to order %d, whose demand outranks "+
			"compound %d", e.BinID, e.ChildID, e.HolderID, e.ParentID)
	}
	if e.HolderID != 0 {
		return fmt.Sprintf("claim bin %d for child %d: held by order %d, outside compound %d",
			e.BinID, e.ChildID, e.HolderID, e.ParentID)
	}
	return fmt.Sprintf("claim bin %d for child %d: held by an order outside compound %d",
		e.BinID, e.ChildID, e.ParentID)
}

func (e *BlockerClaimedError) Unwrap() error { return ErrBlockerClaimed }

// ErrParentGone is OpenCompoundTx refusing a compound whose parent is
// already terminal.
var ErrParentGone = errors.New("compound parent is terminal")

// ParentGoneError is the typed form of ErrParentGone. Its disposition is unlike
// every other error out of a compound's issue: nothing failed and nothing
// waits. The order the dig was for has ended (a cancel landed between the
// planner's read of it and this write), so the caller stops: it fails nothing,
// parks nothing, and releases the lane it took in the parent's name.
type ParentGoneError struct {
	ParentID int64
	Status   protocol.Status
}

func (e *ParentGoneError) Error() string {
	return fmt.Sprintf("compound parent %d is %s: no dig is written under it", e.ParentID, e.Status)
}

func (e *ParentGoneError) Unwrap() error { return ErrParentGone }

// DisplacedForCart names an order the steal took a bin from and did not repair:
// an order for that one cart (forThisCart: orders.named_bin_id), a person's
// move or a station's among them. Un-pointing it would hand it to the finder,
// which for a node-local move substitutes whatever bin stands there now. So the
// store leaves it pointed and reports it, and the dispatch caller ends it out
// loud once the steal has committed (the terminal chokepoint opens its own
// transaction). PIN: TestDigSteal_LeavesAHandPlacedOrderPointedAndReportsIt
type DisplacedForCart struct {
	OrderID  int64  // the order for the cart that lost it
	BinID    int64  // the bin the dig took
	DigID    int64  // the compound whose dig took it
	ParkedAt string // where that dig is putting the bin; "" if the leg named nowhere
}

// Steals is what an issue took from foreign soft holders, for LogSteals once
// it has committed.
type Steals []stolenBin

// LogSteals logs a committed issue's steals, after the commit and only after
// it: a steal reported from inside a transaction that then rolls back is a
// theft a later leg's refusal un-did, and soakstat counts those lines.
func LogSteals(s Steals) { logSteals(s) }

// OpenCompoundTx opens the writing of a compound's children on the caller's
// transaction: the lanes' locks, the parent's row read under lock and found
// live, then the lanes' mouth rows. The children are issued after it on the
// same transaction (dispatch's issue), and each dig leg's own acts follow its
// row (HoldLegTx).
//
// lanes, when not nil, is the parent's lane step: the dig's mouth hold, taken in
// this transaction so the dig is started whole or not at all. Its errors return
// as they are (reservations.ErrReservationConflict when another holder owns the
// lane).
func OpenCompoundTx(tx *sql.Tx, parentID int64, lanes *CompoundLanes) error {
	// THE LANES' ADVISORY LOCKS COME FIRST, then the parent's row: the order every
	// transaction that takes a lane and an order row keeps (the hand;
	// reservations.OwnerLiveSQL's comment). The parent's FOR UPDATE below stays
	// the first ROW lock.
	if lanes != nil {
		if err := reservations.LockLanesTx(tx, lanes.LaneIDs...); err != nil {
			return err
		}
	}
	// The parent is read under lock, first, so a cancel's status write serialises
	// with this: the cancel's cascade lists these children, or nothing is written.
	// "Live" is non-terminal, not "reshuffling": a gate-staged parent stays
	// `staged` and takes its dig as it stands (dispatch CreateCompoundOrder).
	var status protocol.Status
	if err := tx.QueryRow(`SELECT status FROM orders WHERE id=$1 FOR UPDATE`, parentID).Scan(&status); err != nil {
		return fmt.Errorf("read compound parent %d: %w", parentID, err)
	}
	if protocol.IsTerminal(status) {
		return &ParentGoneError{ParentID: parentID, Status: status}
	}
	if lanes != nil {
		return lanes.Admit(tx)
	}
	return nil
}

// HoldLegTx is a dig leg's own acts once its row is issued, on its compound's
// transaction: the ranked steal of the foreign soft holds on the bin it moves,
// and its parking pencil. A leg has no bin row of its own until its handover
// takes its claim and ledger row (ClaimCompoundLegBinTx); in between, the
// parent's dig hold on the lane keeps everyone else out (the finders and the bin
// acquire ask reservations.DigExclusionSQL). Returns the orders whose cart it
// took (DisplacedForCart) and the steals, for the caller to end and log once
// the transaction has committed.
func HoldLegTx(tx *sql.Tx, c CompoundChild) ([]DisplacedForCart, Steals, error) {
	o := c.Order
	var displaced []DisplacedForCart
	var stolen Steals
	// The steal happens at the issue, while the dig can still back out whole: a
	// holder that outranks it refuses the issue and the lane stays free. At a
	// later handover the parent would already hold the lane. The holder loses its
	// row and its bin_id together, so it re-resolves through the finder.
	// PIN: TestDigLegs_OutrankedPendingHoldIsStolenAtIssue
	blocker, err := o.OnlyBin()
	if err != nil {
		return nil, nil, err
	}
	if blocker != nil {
		parentID := int64(0)
		if o.ParentOrderID != nil {
			parentID = *o.ParentOrderID
		}
		byHand, took, err := stealSoftHolds(tx, *blocker, o.ID, parentID, o.DeliveryNode)
		if err != nil {
			return nil, nil, err
		}
		displaced, stolen = byHand, took
	}
	// The leg pencils its parking in the dig's transaction: one pending slot
	// reservation per blocker, so the dig's room is held from its issue.
	// uq_reservations_slot_active keeps two digs from booking one slot; the
	// loser's issue rolls back whole.
	if c.Park != 0 {
		if err := pencilParkingTx(tx, o.ID, c); err != nil {
			return nil, nil, err
		}
	}
	return displaced, stolen, nil
}

// victim is one foreign soft holder of a dig's blocker.
type victim struct {
	orderID    int64
	forCart    bool
	pointsHere bool
}

// stealSoftHolds releases every foreign soft hold on a bin a dig is about to
// claim and clears each holder's pointer, so the holders recalculate. Foreign
// means not this compound's: the parent's or a sibling's row is the same demand
// holding its own bin across steps, which the leg's handover moves
// (supersedeBinLedger). A pending row is a victim; a confirmed one has a robot
// on its way and is not (the handover's claim refuses that bin). An order for
// that one cart keeps its pointer and comes back as DisplacedForCart, as
// redirectStoreOffDugLane keeps a person's order at the destination end. Each
// victim is logged by name (LogSteals).
// PIN: TestDigSteal_RepairsEveryHolderNotOne
func stealSoftHolds(tx *sql.Tx, binID, childID, parentID int64, parkedAt string) ([]DisplacedForCart, []stolenBin, error) {
	// One read: the bin's claim and its foreign soft holds. The bin row leads, so
	// the claim is read even with no soft holder (r.order_id NULL then). The
	// claim refuses a dig over a bin a robot outside the compound is carrying;
	// the leg's own claim waits for its handover (ClaimCompoundLegBinTx).
	rows, err := tx.Query(`SELECT b.claimed_by,
		       (b.claimed_by = $2 OR b.claimed_by = $3
		        OR b.claimed_by IN (SELECT id FROM orders WHERE parent_order_id = $3)),
		       r.order_id, COALESCE(o.named_bin_id,0),
		       EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id AND ob.bin_id = b.id)
		FROM bins b
		LEFT JOIN reservations r ON r.bin_id = b.id AND r.resource_kind='bin'
		  AND `+reservations.BlockingStateSQL("r.")+`
		  AND r.order_id <> $2
		  AND r.order_id <> $3
		  AND r.order_id NOT IN (SELECT id FROM orders WHERE parent_order_id = $3)
		LEFT JOIN orders o ON o.id = r.order_id
		WHERE b.id = $1
		ORDER BY r.order_id`, binID, childID, parentID)
	if err != nil {
		return nil, nil, fmt.Errorf("read soft holds on bin %d: %w", binID, err)
	}
	// READ THE WHOLE SET BEFORE WRITING ANY OF IT. A transaction runs one
	// statement at a time, so an UPDATE issued while these rows are open kills
	// the query it is iterating.
	var victims []victim
	var claimedBy sql.NullInt64
	var claimOurs sql.NullBool
	found := false
	for rows.Next() {
		found = true
		var holder sql.NullInt64
		var namedBin int64
		var pointsAt bool
		if err := rows.Scan(&claimedBy, &claimOurs, &holder, &namedBin, &pointsAt); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan soft hold on bin %d: %w", binID, err)
		}
		if !holder.Valid {
			continue
		}
		victims = append(victims, victim{
			orderID:    holder.Int64,
			forCart:    forThisCart(namedBin, binID),
			pointsHere: pointsAt,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("read soft holds on bin %d: %w", binID, err)
	}
	rows.Close()
	if !found {
		return nil, nil, &BlockerClaimedError{BinID: binID, ChildID: childID, ParentID: parentID}
	}

	// The take goes by the demand ranking (LoadDemandRank, so a leg presents its
	// parent's demand), for every dig, gate-staged included. A refusal is an
	// error, not a skip: a promise-holder has no claimed_by for the handover's
	// claim to refuse, so a skip would let supersedeBinLedger evict the winner's
	// row and leave its pointer stamped.
	// PIN: TestRankedTake_AnOutrankedDigBacksOutWhole
	if err := yieldToOutrankingHolder(tx, victims, binID, childID, parentID); err != nil {
		return nil, nil, err
	}

	// A HARD CLAIM OUTSIDE THE COMPOUND REFUSES THE DIG, after the ranked take
	// and before any write. The holder is a live order whose robot is carrying
	// the blocker out; the dig backs out whole and waits for it, as it always
	// has. Asked here because the leg no longer claims at birth.
	if claimedBy.Valid && !claimOurs.Bool {
		return nil, nil, &BlockerClaimedError{BinID: binID, ChildID: childID, ParentID: parentID,
			HolderID: claimedBy.Int64}
	}

	var displaced []DisplacedForCart
	var stolen []stolenBin
	for _, v := range victims {
		if v.forCart && v.pointsHere {
			// The person's order keeps its pointer and loses its row, as below,
			// and only a pending row is taken.
			res, err := tx.Exec(`DELETE FROM reservations WHERE bin_id=$1 AND order_id=$2 AND resource_kind='bin' AND state=$3`,
				binID, v.orderID, string(reservations.StatePending))
			if err != nil {
				return nil, nil, fmt.Errorf("release bin %d from holder %d, an order for it: %w", binID, v.orderID, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				if err := refuseIfConfirmed(tx, binID, childID, parentID, v.orderID); err != nil {
					return nil, nil, err
				}
				continue // the holder let go first: nothing of its was taken
			}
			stolen = append(stolen, stolenBin{
				binID: binID, holderID: v.orderID, digID: parentID, forCart: true,
			})
			displaced = append(displaced, DisplacedForCart{
				OrderID: v.orderID, BinID: binID, DigID: parentID, ParkedAt: parkedAt,
			})
			continue
		}
		// The row and the pointer go in one statement, and the pointer only of a
		// holder still pointing at this bin. updated_at comes from the app clock,
		// which ListAnomalies' stuck detector and the stale-dig liveness test read.
		// A pending row is taken and nothing else; the count tells whether one was.
		// PIN: TestDigSteal_ReleasesTheHolderAndClearsItsPointer
		var taken int
		if err := tx.QueryRow(
			`WITH released AS (DELETE FROM reservations WHERE bin_id=$2 AND order_id=$1 AND resource_kind='bin' AND state=$4 RETURNING 1),
			 touched AS (UPDATE orders SET updated_at=$3 WHERE id=$1 AND EXISTS (SELECT 1 FROM released)),
			 unrowed AS (DELETE FROM order_bins WHERE order_id=$1 AND bin_id=$2 AND EXISTS (SELECT 1 FROM released))
			 SELECT COUNT(*) FROM released`,
			v.orderID, binID, clock.Now().UTC(), string(reservations.StatePending)).Scan(&taken); err != nil {
			return nil, nil, fmt.Errorf("clear bin %d off holder %d: %w", binID, v.orderID, err)
		}
		if taken == 0 {
			if err := refuseIfConfirmed(tx, binID, childID, parentID, v.orderID); err != nil {
				return nil, nil, err
			}
			continue // the holder let go first (ended, released): nothing was taken
		}
		stolen = append(stolen, stolenBin{binID: binID, holderID: v.orderID, digID: parentID})
	}
	return displaced, stolen, nil
}

// yieldToOutrankingHolder is stealSoftHolds' ranked take: a holder whose demand
// the dig does not outrank keeps the bin, and the dig is refused naming it.
func yieldToOutrankingHolder(tx *sql.Tx, victims []victim, binID, childID, parentID int64) error {
	digRank, err := orders.LoadDemandRank(tx, childID)
	if err != nil {
		return err
	}
	for _, v := range victims {
		// The holder's order row is locked in this read, as the hand claiming the
		// bin for it locks it first, so the second to arrive sees what the first
		// did. No bin row is locked here: the hand takes order then bin.
		holderRank, rerr := orders.LoadDemandRankLocked(tx, v.orderID)
		if rerr != nil {
			return rerr
		}
		if digRank.Outranks(holderRank) {
			continue
		}
		// Outranked, or tied and younger: the incumbent keeps the bin. A tie going
		// to the challenger would let two demands at one priority take the bin from
		// each other on alternate passes.
		log.Printf("dispatch: dig %d YIELDED bin %d to order %d — the holder's demand outranks it "+
			"(holder priority %d since %s, dig priority %d since %s). Digs are not special: the dig "+
			"backs out whole and waits, and the holder taking that bin out is what clears the lane "+
			"for it", parentID, binID, v.orderID,
			holderRank.Priority, holderRank.CreatedAt.Format(time.RFC3339),
			digRank.Priority, digRank.CreatedAt.Format(time.RFC3339))
		return &BlockerClaimedError{
			BinID:    binID,
			ChildID:  childID,
			ParentID: parentID,
			HolderID: v.orderID,
			Promised: true,
		}
	}
	return nil
}

// refuseIfConfirmed is the steal's answer when the holder's pending row was not
// there to take. Read after the holder's order row is held, so it is settled:
// a confirmed row is a hand's claim (a robot is coming for the bin) and the dig
// backs out naming the holder; no row at all is a holder that let go first,
// and there is nothing to take. One read, on that path only.
func refuseIfConfirmed(tx *sql.Tx, binID, childID, parentID, holderID int64) error {
	var confirmed bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM reservations
		WHERE bin_id=$1 AND order_id=$2 AND resource_kind='bin' AND state=$3)`,
		binID, holderID, string(reservations.StateConfirmed)).Scan(&confirmed); err != nil {
		return fmt.Errorf("read holder %d's row on bin %d: %w", holderID, binID, err)
	}
	if confirmed {
		return &BlockerClaimedError{BinID: binID, ChildID: childID, ParentID: parentID, HolderID: holderID}
	}
	return nil
}

// HolderNote is what a taken holder's row says afterwards: the queue detail
// (formatted by the caller, which owns the sentence vocabulary) and the actor the
// history row records.
type HolderNote struct {
	Reason string
	Code   protocol.QueueCode
	Cause  string
	Actor  string
}

// TakeSoftHolds is a person's explicit take of a bin other orders have only
// promised themselves, in the transaction that births the person's move, so the
// take and the taker's hold land together. Pending rows only, and no rank: the
// person is authoritative over soft holds. Each holder's row is deleted; one
// carrying the bin is un-pointed and told why (queue detail, and a bin-taken
// history row that outlives its next wait), so it re-finds next pass. An order
// for this cart (forThisCart) keeps its pointer and is returned in named for the
// caller to end after commit. unpointed counts the holders un-pointed.
// PIN: TestTakeSoftHolds_UnpointsTheHolderAndLeavesTheTrail
// PIN: TestTakeSoftHolds_NeverTakesARobotsBin
func TakeSoftHolds(tx *sql.Tx, binID, takerID int64, note HolderNote) (named []int64, unpointed int, err error) {
	type holder struct {
		orderID    int64
		status     string
		forCart    bool
		pointsHere bool
	}
	// The holders' order rows are locked before their promises are deleted, the
	// order a terminalize takes (order row, then reservations), and by id so two
	// takes agree. PIN: TestLockOrderPin_ASoftHoldTakeAndATerminalizeDoNotDeadlock
	rows, err := tx.Query(`SELECT r.order_id, o.status, COALESCE(o.named_bin_id,0),
		EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id AND ob.bin_id = $1)
		FROM reservations r
		JOIN orders o ON o.id = r.order_id
		WHERE r.bin_id=$1 AND r.resource_kind='bin' AND r.state=$2 AND r.order_id <> $3
		ORDER BY r.order_id
		FOR UPDATE OF o`, binID, string(reservations.StatePending), takerID)
	if err != nil {
		return nil, 0, fmt.Errorf("read soft holds on bin %d: %w", binID, err)
	}
	var holders []holder
	for rows.Next() {
		var h holder
		var namedBin int64
		var pointsAt bool
		if err := rows.Scan(&h.orderID, &h.status, &namedBin, &pointsAt); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("scan soft hold on bin %d: %w", binID, err)
		}
		h.forCart = forThisCart(namedBin, binID)
		h.pointsHere = pointsAt
		holders = append(holders, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("read soft holds on bin %d: %w", binID, err)
	}
	rows.Close()

	now := clock.Now().UTC()
	ref, _ := json.Marshal(map[string]int64{"taken_by": takerID})
	for _, h := range holders {
		// COUNTED. The holder's row was read pending, but its hand may have
		// confirmed while this take waited on the holder's order row: a confirmed
		// row is a robot coming for the bin, and the take is refused. A row gone
		// is a holder that let go: nothing taken, nobody un-pointed or told.
		res, err := tx.Exec(`DELETE FROM reservations
			WHERE order_id=$1 AND bin_id=$2 AND resource_kind='bin' AND state=$3`,
			h.orderID, binID, string(reservations.StatePending))
		if err != nil {
			return nil, 0, fmt.Errorf("release order %d's hold on bin %d: %w", h.orderID, binID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var confirmed bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM reservations
				WHERE order_id=$1 AND bin_id=$2 AND resource_kind='bin' AND state=$3)`,
				h.orderID, binID, string(reservations.StateConfirmed)).Scan(&confirmed); err != nil {
				return nil, 0, fmt.Errorf("read order %d's row on bin %d: %w", h.orderID, binID, err)
			}
			if confirmed {
				return nil, 0, fmt.Errorf("bin %d: order %d's claim was confirmed first: %w", binID, h.orderID, reservations.ErrReservationConflict)
			}
			continue
		}
		if !h.pointsHere {
			continue
		}
		if h.forCart {
			named = append(named, h.orderID)
			continue
		}
		if _, err := tx.Exec(`WITH unrowed AS (DELETE FROM order_bins WHERE order_id=$1 AND bin_id=$2)
			UPDATE orders SET queue_reason=$3, queue_code=$4, queue_cause=$5, updated_at=$6
			WHERE id=$1`,
			h.orderID, binID, note.Reason, string(note.Code), note.Cause, now); err != nil {
			return nil, 0, fmt.Errorf("un-point order %d from bin %d: %w", h.orderID, binID, err)
		}
		if _, err := tx.Exec(
			`INSERT INTO order_history (order_id, status, detail, code, actor, ref, created_at)
			 VALUES ($1, $2, $3, 'bin-taken', NULLIF($4,''), $5, $6)`,
			h.orderID, h.status, note.Reason, note.Actor, ref, now); err != nil {
			return nil, 0, fmt.Errorf("record the take on order %d: %w", h.orderID, err)
		}
		unpointed++
	}
	return named, unpointed, nil
}

// forThisCart is both takers' victim rule (TakeSoftHolds, the dig's
// stealSoftHolds): a holder that is itself an order for the one cart taken
// (orders.named_bin_id, stamped by every order issued for one carrier) keeps its
// pointer and is handed back to be ended by name, since re-finding it at its
// node would carry whatever bin stands there now and not the one it was for.
// PIN: TestTakeSoftHolds_AnOrderForTheCartIsHandedBackNotReaimed
func forThisCart(namedBinID, binID int64) bool { return namedBinID == binID }

// ErrReleaseSlotMoved is ConfirmReleaseDrop refusing a slot that is no longer
// where the release chose it. Nothing was written.
var ErrReleaseSlotMoved = errors.New("the chosen slot is no longer where the release chose it")

// slotStillUnder refuses, with ErrReleaseSlotMoved, a slot whose parent is not
// the one it was read under. The row stays locked for the claim that follows.
func slotStillUnder(tx *sql.Tx, slot *nodes.Node) error {
	var parent sql.NullInt64
	if err := tx.QueryRow(`SELECT parent_id FROM nodes WHERE id = $1 FOR NO KEY UPDATE`, slot.ID).Scan(&parent); err != nil {
		return fmt.Errorf("read slot %s's parent: %w", slot.Name, err)
	}
	if slot.ParentID == nil || !parent.Valid || parent.Int64 != *slot.ParentID {
		return fmt.Errorf("%w: slot %s has left the lane or group it was chosen in", ErrReleaseSlotMoved, slot.Name)
	}
	return nil
}

// ErrNoSlotTake is TakeSlotByRank declining: no stranger holds the slot by a
// pending reservation, or the taker's demand does not outrank the holder's.
// Nothing was written.
var ErrNoSlotTake = errors.New("no slot to take by rank")

// TakeSlotByRank is a dig leg's take of a slot another order has only promised
// itself, in one transaction: the slot's pending holder read under lock (a
// confirmed row, or a holder already sent to the fleet, is not taken) and both
// demands' ranks compared under that lock (orders.DemandRank.Outranks; a leg
// presents its parent's demand); the holder's row deleted, its wait set to the
// note and a slot-taken history row written, as TakeSoftHolds does; the slot
// reserved for the taker. Returns the holder, or ErrNoSlotTake when there is no
// pending holder or the taker does not outrank it (a tie keeps the incumbent).
// PIN: TestTakeSlotByRank
func (db *DB) TakeSlotByRank(nodeID, takerID, named int64, note HolderNote) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	holder, ht, err := takeSlotByRankTx(tx, nodeID, takerID, named, note)
	if err != nil {
		return 0, err
	}
	if err := db.QueueHolderTellTx(tx, ht); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return holder, nil
}

// HolderTell is a slot take's tell for the order it took the slot from: its row
// as the take wrote it, and whether that write is one its station is told. The
// take's caller queues it on the take's transaction (QueueHolderTellTx).
type HolderTell struct {
	told  orders.Told
	tells bool
}

// QueueHolderTellTx queues a slot take's tell for its holder on tx, when the
// take wrote one the holder's station is told.
func (db *DB) QueueHolderTellTx(tx *sql.Tx, ht HolderTell) error {
	if !ht.tells {
		return nil
	}
	return db.queueTellTx(tx, ht.told, protocol.OrderUpdate{}, "")
}

// takeSlotByRankTx is TakeSlotByRank on the caller's transaction: a dig leg's
// release (TakeSlotByRank) or its birth's parking pencil (pencilParkingTx).
func takeSlotByRankTx(tx *sql.Tx, nodeID, takerID, named int64, note HolderNote) (int64, HolderTell, error) {
	return takeSlotTx(tx, nodeID, takerID, named, note, SlotTakeByRank, "", "reserveSlot")
}

// SlotTakeMode is the right a take of a stranger's pending slot is made under:
// paper is taken by rank, yields to a committed robot, or yields to a person.
type SlotTakeMode int

const (
	// SlotTakeByRank: the taker's demand outranks the holder's, compared under
	// the lock (a tie keeps the incumbent). A dig leg's take, and any chooser's.
	SlotTakeByRank SlotTakeMode = iota
	// SlotTakeByCommitment: the taker is a committed robot at the group's
	// waiting spot and the holder was never sent. No rank is asked: a plan does
	// not block a committed robot. The caller vouches for the commitment; the
	// holder's unsent state is re-read under the lock.
	SlotTakeByCommitment
	// SlotTakeByPerson: a person's order takes a position another order has only
	// promised itself, as it takes such a cart (TakeSoftHolds). No rank is asked:
	// the person is authoritative over soft holds. A holder sent to the fleet is
	// a robot coming, and is not taken.
	SlotTakeByPerson
)

// TakeSlotForPersonTx is a person's take of the slot nodeID at the issue of
// their order takerID, on the issue's transaction (SlotTakeByPerson): the
// pending holder's row deleted, its wait set to the note and a history row
// written (code slot-taken, naming the taker), the slot reserved for the taker.
// Returns the holder; ErrNoSlotTake when no order holds the slot by a pending row
// it has not yet handed to the fleet (a robot's hold, which nobody takes).
//
// The holder's tell is returned for the issue's owner to queue on tx
// (QueueHolderTellTx) before it commits.
func TakeSlotForPersonTx(tx *sql.Tx, nodeID, takerID int64, note HolderNote) (int64, HolderTell, error) {
	return takeSlotTx(tx, nodeID, takerID, takerID, note, SlotTakeByPerson, "", "reserveSlot")
}

// SlotHolderTx is the order other than except holding an active slot row on
// nodeID (0 for none): the holder a refused take names.
func SlotHolderTx(tx *sql.Tx, nodeID, except int64) (int64, error) {
	var holder int64
	err := tx.QueryRow(`SELECT order_id FROM reservations
		WHERE node_id = $1 AND resource_kind = 'slot' AND `+reservations.ActiveStateSQL("")+` AND order_id <> $2
		ORDER BY order_id LIMIT 1`, nodeID, except).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the holder of slot %d: %w", nodeID, err)
	}
	return holder, nil
}

// TakeGroupRoomByRank is TakeSlotByRank for a planned group drop's paper at
// acquiring: the same door, the slot reserved for the taker as paper
// (reservations.GroupRoomTag) rather than as a dig leg's parking.
func (db *DB) TakeGroupRoomByRank(nodeID, takerID, named int64, note HolderNote) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	holder, ht, err := takeSlotTx(tx, nodeID, takerID, named, note, SlotTakeByRank, reservations.GroupRoomTag,
		reservations.GroupRoomTag)
	if err != nil {
		return 0, err
	}
	if err := db.QueueHolderTellTx(tx, ht); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return holder, nil
}

// SlotTake asks ConfirmReleaseDrop to take the chosen slot from the stranger
// whose paper is on it, under mode, naming named in the holder's wait.
type SlotTake struct {
	Mode  SlotTakeMode
	Named int64
	Note  HolderNote
}

// heldBy is ": slot S is held by order N" when err refused the slot because
// another order holds it (SlotHolderTx names it): a slot row refused, or a take
// that found no paper to take (the holder's row is armor, or its robot was
// sent). It is "" otherwise.
// PIN: TestConfirmReleaseDrop_ASlotAnotherOrderHoldsNamesTheHolder
// PIN: TestHardRelease_ATakeTheHandRefusesNamesTheHolder
func heldBy(tx *sql.Tx, slotID, orderID int64, err error) string {
	if !errors.Is(err, reservations.ErrReservationConflict) && !errors.Is(err, ErrNoSlotTake) {
		return ""
	}
	if holder, hErr := SlotHolderTx(tx, slotID, orderID); hErr == nil && holder != 0 {
		return fmt.Sprintf(": slot %d is held by order %d", slotID, holder)
	}
	return ""
}

// ConfirmReleaseDrop is the release hand of a gate-staged drop, which takes the
// chosen slot as armor, in one transaction:
//
//   - the lane's advisory lock first, the hand's lock order (dispatch/hand.go);
//   - take, when the chooser answered a stranger's paper: the holder's pending
//     row deleted and its wait written, re-checked under lock (takeSlotTx);
//   - the slot still where the choice read it (slot.ParentID), under the lane's
//     lock or, for a flat child, the slot's row lock: a layout write in another
//     group may have adopted it since (the pass holds only its own group's lane
//     gate; the write takes the lanes its nodes stand in), and a moved slot is
//     ErrReleaseSlotMoved;
//   - the chosen slot's row for the order (its paper moves with the choice, so
//     the row is acquired when it does not already hold one), then the hard
//     claim and the confirm — paper to armor;
//   - the slot the order leaves, if any and if different: its claim cleared and
//     its row released, take-before-release as the in-lane re-bind did.
//
// Returns the holder taken from, or 0. A refusal anywhere rolls the whole hand
// back, so the order keeps exactly the paper it had; a refusal at the slot,
// taken or not, names the order that holds it (heldBy). The lane's OCCUPANCY row is
// not taken here: the tail append takes it immediately before the fleet call
// and gives back only what it took when the append fails (appendGateTail), and
// taking it here would hand that rollback a row it did not take.
// PIN: TestConfirmReleaseDrop_ASlotAnotherGroupTookIsRefused
func (db *DB) ConfirmReleaseDrop(laneID int64, slot *nodes.Node, orderID, leaveID int64, take *SlotTake) (int64, error) {
	slotID := slot.ID
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	// laneID 0 is a group's flat child: there is no corridor to lock, and the
	// slot claim below is what keeps two releases off one child.
	if laneID != 0 {
		if err := reservations.LockLanesTx(tx, laneID); err != nil {
			return 0, fmt.Errorf("lock lane %d for order %d's release: %w", laneID, orderID, err)
		}
	}
	var holder int64
	if take != nil {
		var ht HolderTell
		if holder, ht, err = takeSlotTx(tx, slotID, orderID, take.Named, take.Note, take.Mode,
			reservations.GroupRoomTag, reservations.GroupRoomTag); err != nil {
			return 0, fmt.Errorf("take slot %d for order %d%s: %w", slotID, orderID, heldBy(tx, slotID, orderID, err), err)
		}
		if err := db.QueueHolderTellTx(tx, ht); err != nil {
			return 0, err
		}
	} else {
		var held bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM reservations
			WHERE order_id = $1 AND node_id = $2 AND resource_kind = 'slot')`, orderID, slotID).Scan(&held); err != nil {
			return 0, fmt.Errorf("read order %d's row on slot %d: %w", orderID, slotID, err)
		}
		if !held {
			if err := reservations.AcquireSlot(tx, orderID, slotID, reservations.GroupRoomTag); err != nil {
				return 0, fmt.Errorf("reserve slot %d for order %d%s: %w", slotID, orderID, heldBy(tx, slotID, orderID, err), err)
			}
		}
	}
	if err := slotStillUnder(tx, slot); err != nil {
		return 0, err
	}
	if err := ConfirmSlotClaimTx(tx, slotID, orderID, nil); err != nil {
		return 0, fmt.Errorf("confirm slot %d for order %d: %w", slotID, orderID, err)
	}
	if leaveID != 0 && leaveID != slotID {
		if _, err := tx.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE id=$1 AND claimed_by=$2`,
			leaveID, orderID); err != nil {
			return 0, fmt.Errorf("clear order %d's claim on slot %d: %w", orderID, leaveID, err)
		}
		if err := reservations.ReleaseSlot(tx, orderID, leaveID); err != nil {
			return 0, fmt.Errorf("release order %d's row on slot %d: %w", orderID, leaveID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return holder, nil
}

// GiveBackReleaseDrop undoes ConfirmReleaseDrop's armor when the release's tail
// never reached the fleet: the lane's occupancy is taken at the tail append,
// after the release transaction, and an append refused there leaves the robot at
// the group's spot. Its claim on the slot is cleared and its row is paper again,
// in one transaction, so it waits holding what it held before the release and
// the next pass chooses afresh. A stranger whose paper the release took keeps
// its re-plan: the take is not undone.
func (db *DB) GiveBackReleaseDrop(slotID, orderID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if _, err := tx.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE id=$1 AND claimed_by=$2`,
		slotID, orderID); err != nil {
		return fmt.Errorf("clear order %d's claim on slot %d: %w", orderID, slotID, err)
	}
	if err := reservations.DemoteSlot(tx, orderID, slotID); err != nil {
		return fmt.Errorf("give order %d's slot %d back as paper: %w", orderID, slotID, err)
	}
	return tx.Commit()
}

// takeSlotTx is the one take of a stranger's pending slot, under mode; the slot
// is reserved for the taker tagged reservedBy. onlyTag, when set, takes only a
// row of that tag: a group drop's paper (GroupRoomTag) is taken by a chooser,
// never another kind of pending row; the dig leg's take passes "" as before.
func takeSlotTx(tx *sql.Tx, nodeID, takerID, named int64, note HolderNote, mode SlotTakeMode,
	onlyTag, reservedBy string) (int64, HolderTell, error) {
	var holder int64
	var status string
	var holderIsLeg bool
	// The holder's order row is locked before its slot row (FOR UPDATE OF o, r),
	// the order a terminalize takes them in (TerminalizeOrderWithReason, then
	// ReleaseByOrder); the other way round, the two deadlock.
	// PIN: TestLockOrderPin_ASlotTakeAndATerminalizeDoNotDeadlock
	err := tx.QueryRow(`SELECT r.order_id, o.status, o.parent_order_id IS NOT NULL FROM reservations r JOIN orders o ON o.id = r.order_id
		WHERE r.node_id = $1 AND r.resource_kind = 'slot' AND r.state = $2 AND r.order_id <> $3
		  AND `+orders.AwaitingFleetSQL("o")+`
		  AND ($4::text = '' OR COALESCE(r.reserved_by, '') = $4::text)
		FOR UPDATE OF o, r`, nodeID, string(reservations.StatePending), takerID, onlyTag).Scan(&holder, &status, &holderIsLeg)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, HolderTell{}, ErrNoSlotTake
	}
	if err != nil {
		return 0, HolderTell{}, fmt.Errorf("read the pending holder of slot %d: %w", nodeID, err)
	}
	if mode == SlotTakeByRank {
		takerRank, err := orders.LoadDemandRank(tx, takerID)
		if err != nil {
			return 0, HolderTell{}, err
		}
		holderRank, err := orders.LoadDemandRank(tx, holder)
		if err != nil {
			return 0, HolderTell{}, err
		}
		if !takerRank.Outranks(holderRank) {
			return 0, HolderTell{}, fmt.Errorf("%w: order %d's demand does not outrank holder %d's", ErrNoSlotTake, takerID, holder)
		}
	}
	if _, err := tx.Exec(`DELETE FROM reservations
		WHERE node_id = $1 AND order_id = $2 AND resource_kind = 'slot' AND state = $3`,
		nodeID, holder, string(reservations.StatePending)); err != nil {
		return 0, HolderTell{}, fmt.Errorf("release order %d's hold on slot %d: %w", holder, nodeID, err)
	}
	now := clock.Now().UTC()
	// The holder is told its new wait when it is waiting and not a leg, and
	// the write that tells it bumps its version (orders.WaitTells's rule; a
	// take always changes the wait).
	tells := !holderIsLeg && protocol.IsWaiting(protocol.Status(status))
	told, err := orders.ScanTold(tx.QueryRow(`UPDATE orders SET queue_reason=$2, queue_code=$3, queue_cause=$4, updated_at=$5,
		version=version+CASE WHEN $6 THEN 1 ELSE 0 END
		WHERE id=$1`+orders.ToldReturning, holder, note.Reason, string(note.Code), note.Cause, now, tells))
	if err != nil {
		return 0, HolderTell{}, fmt.Errorf("tell order %d its slot was taken: %w", holder, err)
	}
	ref, _ := json.Marshal(map[string]int64{"taken_by": named})
	if _, err := tx.Exec(
		`INSERT INTO order_history (order_id, status, detail, code, actor, ref, created_at)
		 VALUES ($1, $2, $3, 'slot-taken', NULLIF($4,''), $5, $6)`,
		holder, status, note.Reason, note.Actor, ref, now); err != nil {
		return 0, HolderTell{}, fmt.Errorf("record the take on order %d: %w", holder, err)
	}
	if err := reservations.AcquireSlot(tx, takerID, nodeID, reservedBy); err != nil {
		return 0, HolderTell{}, fmt.Errorf("reserve slot %d for order %d: %w", nodeID, takerID, err)
	}
	return holder, HolderTell{told: told, tells: tells}, nil
}

// stolenBin is one steal, held back for the log that runs after the commit: a
// steal a later leg's refusal rolled back did not happen, and soakstat counts
// one line per steal.
type stolenBin struct {
	binID    int64
	holderID int64
	digID    int64
	forCart  bool
}

// logSteals emits the steal lines once the transaction they describe has
// committed. soakstat matches "outranked the holder on a positional blocker",
// one line per event.
func logSteals(stolen []stolenBin) {
	for _, s := range stolen {
		if s.forCart {
			log.Printf("dispatch: dig %d took bin %d from order %d, AN ORDER FOR THAT BIN — the dig outranked "+
				"the holder on a positional blocker, but the order names this bin, so it keeps its "+
				"pointer and is failed by name rather than re-aimed at whatever is standing there "+
				"next", s.digID, s.binID, s.holderID)
			continue
		}
		log.Printf("dispatch: dig %d took bin %d from order %d — the dig outranked the holder on a "+
			"positional blocker; order %d keeps its demand and re-resolves (the bin is findable at "+
			"its new home)",
			s.digID, s.binID, s.holderID, s.holderID)
	}
}

// ClaimCompoundLegBinTx is a dig leg's bin claim, taken at its handover in the
// leg's own hand (dispatch's acquireHand): a leg waiting its turn holds nothing.
// It is a compare-and-set scoped to the compound, parent included, not
// bins.Claim's: a plan touches one bin more than once (an unbury, then a
// retrieve of it), each leg claims it in turn, and the parent may hold the
// buried target by the time a re-planned dig runs. A refusal is a
// *BlockerClaimedError naming a holder outside the compound; the issue already
// refused such a bin, so this is the backstop. The ledger row follows the claim
// (supersedeBinLedger). PIN: TestCompoundClaim_RefusesABinHeldOutsideTheCompound
// PIN: TestCompoundClaim_AllowsTheOverlapsItsOwnPlanCreates
func ClaimCompoundLegBinTx(tx *sql.Tx, binID, legID, parentID int64) error {
	// The strangers' order rows first: a hold that landed on this bin after the
	// dig's birth is taken by supersedeBinLedger below. The subquery in this
	// WHERE locks those rows before the bin row, the hand's order (order rows,
	// the bin, then reservations).
	res, err := tx.Exec(`WITH strangers AS (
		    SELECT o.id FROM orders o JOIN reservations r ON r.order_id = o.id
		     WHERE r.bin_id = $2 AND r.resource_kind = 'bin'
		       AND o.id <> $3 AND o.parent_order_id IS DISTINCT FROM $3
		     ORDER BY o.id FOR UPDATE OF o)
		UPDATE bins SET claimed_by=$1
		WHERE id=$2
		  AND (SELECT COUNT(*) FROM strangers) >= 0
		  AND (claimed_by IS NULL
		       OR claimed_by = $3
		       OR claimed_by IN (SELECT id FROM orders WHERE parent_order_id = $3))`,
		legID, binID, parentID)
	if err != nil {
		return fmt.Errorf("claim bin %d for leg %d: %w", binID, legID, err)
	}
	if n, rErr := res.RowsAffected(); rErr == nil && n == 0 {
		var holder sql.NullInt64
		if qErr := tx.QueryRow(`SELECT claimed_by FROM bins WHERE id=$1`, binID).Scan(&holder); qErr != nil {
			holder = sql.NullInt64{}
		}
		return &BlockerClaimedError{BinID: binID, ChildID: legID, ParentID: parentID, HolderID: holder.Int64}
	}
	return supersedeBinLedger(tx, binID, legID, parentID)
}

// supersedeBinLedger makes the reservation books say what the claim says: one
// active row on this bin, confirmed, owned by the child that now holds it.
// Delete-then-insert, since the row may be a sibling's or the parent's and
// uq_reservations_bin_active keys on the bin alone. A stranger whose row goes
// (a hold that landed after the dig's birth) is un-pointed in the same
// statement, so it does not confirm a bin it holds no row on; its order row is
// already locked (ClaimCompoundLegBinTx).
// PIN: TestDigSteal_LedgerRowFollowsTheClaim
func supersedeBinLedger(tx *sql.Tx, binID, childID, parentID int64) error {
	if _, err := tx.Exec(
		`WITH gone AS (DELETE FROM reservations WHERE bin_id=$1 AND resource_kind='bin' RETURNING order_id),
		 unrowed AS (DELETE FROM order_bins ob USING orders o
		  WHERE ob.bin_id = $1 AND o.id = ob.order_id AND o.id IN (SELECT order_id FROM gone)
		    AND o.id <> $2 AND o.parent_order_id IS DISTINCT FROM $2)
		 UPDATE orders SET updated_at = $3
		  WHERE id IN (SELECT order_id FROM gone)
		    AND EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id AND ob.bin_id = $1)
		    AND id <> $2 AND parent_order_id IS DISTINCT FROM $2`,
		binID, parentID, clock.Now().UTC()); err != nil {
		return fmt.Errorf("clear bin ledger for bin %d: %w", binID, err)
	}
	if _, err := tx.Exec(
		`INSERT INTO reservations (order_id, resource_kind, bin_id, state, reserved_by, created_at)
		 SELECT $1, 'bin', $2, 'confirmed', 'compound-child', $3 WHERE `+reservations.OwnerLiveSQL(1),
		childID, binID, clock.Now().UTC()); err != nil {
		return fmt.Errorf("write bin ledger for bin %d child %d: %w", binID, childID, err)
	}
	return nil
}

// ListChildOrders returns all child orders for a parent order.
func (db *DB) ListChildOrders(parentOrderID int64) ([]*orders.Order, error) {
	return orders.ListChildren(db.DB, parentOrderID)
}

// RetireReshuffleRestoreOrders cancels any non-terminal reshuffle_restore
// housekeeping orders (and their non-terminal children) left over from the
// retired restore-blockers subsystem. One-shot and idempotent: a clean DB — or a
// second run — finds none and returns 0. Cancellation goes through the terminal
// chokepoint (TerminalizeOrder) so any holds are released the same way a normal
// cancel releases them; a raw status write would trip the state-machine guard.
// Returns the number of orders cancelled. Called once at boot.
func (db *DB) RetireReshuffleRestoreOrders() (int, error) {
	rows, err := db.Query(fmt.Sprintf(
		`SELECT id FROM orders WHERE order_type=$1 AND status IN (%s) ORDER BY id`,
		protocol.NonTerminalStatusSQLList()), string(protocol.OrderTypeReshuffleRestore))
	if err != nil {
		return 0, fmt.Errorf("retire reshuffle_restore: list: %w", err)
	}
	var parents []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("retire reshuffle_restore: scan: %w", err)
		}
		parents = append(parents, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	const detail = "retired: restore-blockers subsystem removed"
	cancelled := 0
	for _, pid := range parents {
		children, cErr := db.ListChildOrders(pid)
		if cErr != nil {
			return cancelled, fmt.Errorf("retire reshuffle_restore: children of %d: %w", pid, cErr)
		}
		for _, c := range children {
			if protocol.IsTerminal(c.Status) {
				continue
			}
			// A declined swap (the order went terminal under the snapshot, a
			// concurrent cancel) is neither an error nor this sweep's cancel, so it
			// is not counted: the tally is the orders this sweep terminated.
			swapped, tErr := db.TerminalizeOrder(c.ID, protocol.StatusCancelled, detail)
			if tErr != nil {
				return cancelled, fmt.Errorf("retire reshuffle_restore: cancel child %d: %w", c.ID, tErr)
			}
			if swapped {
				cancelled++
			}
		}
		swapped, tErr := db.TerminalizeOrder(pid, protocol.StatusCancelled, detail)
		if tErr != nil {
			return cancelled, fmt.Errorf("retire reshuffle_restore: cancel parent %d: %w", pid, tErr)
		}
		if swapped {
			cancelled++
		}
	}
	return cancelled, nil
}

// GetNextChildOrder returns the next child a compound has not yet handed to the
// fleet (orders.AwaitingFleetSQL, which is not the same as `pending`).
func (db *DB) GetNextChildOrder(parentOrderID int64) (*orders.Order, error) {
	return orders.GetNextChild(db.DB, parentOrderID)
}

// SetCompoundOpen is the one writer of a compound parent's sealedness — see
// orders.SetCompoundOpen. Sealed is !open; nothing derives it.
func (db *DB) SetCompoundOpen(parentOrderID int64, open bool) error {
	return orders.SetCompoundOpen(db.DB, parentOrderID, open)
}

// UpdateOrderStatusFromWithReason is the CAS status write plus the typed
// reason for the history row. The →queued row is the important
// caller: orders.queue_code is overwritten in place, so the history row is the
// only place a queue reason becomes a time series.
//
// The station is told in the same transaction (queueTellTx): tell is what the
// row does not hold (the sentence, the ETA, the fault clock, the fleet's
// robot). It returns the row as written (orders.Told).
func (db *DB) UpdateOrderStatusFromWithReason(id int64, from, to, detail string, reason HistoryReason, tell protocol.OrderUpdate) (orders.Told, bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return orders.Told{}, false, err
	}
	defer tx.Rollback()
	told, moved, err := db.UpdateOrderStatusFromWithReasonTx(tx, id, from, to, detail, reason, tell)
	if err != nil || !moved {
		return orders.Told{}, moved, err
	}
	return told, true, tx.Commit()
}

// ClaimAppend is orders.ClaimAppend: the compare-and-set a fleet append is made
// under, recording the segment's blocks.
func (db *DB) ClaimAppend(id int64, waitIndex int, stepsJSON string, actions map[string]string) (bool, error) {
	return orders.ClaimAppend(db.DB, id, waitIndex, stepsJSON, actions)
}

// UpdateOrderStatusFromWithReasonTx is UpdateOrderStatusFromWithReason on the
// caller's transaction (dispatch.acquireHand's status CAS).
// The station's tell rides tx too: it commits with the status or not at all.
func (db *DB) UpdateOrderStatusFromWithReasonTx(tx *sql.Tx, id int64, from, to, detail string, reason HistoryReason, tell protocol.OrderUpdate) (orders.Told, bool, error) {
	told, moved, err := orders.UpdateStatusFromWithReasonTx(tx, id, from, to, detail, reason.Code, reason.Actor, reason.refJSON(), tell.RobotID)
	if err != nil || !moved {
		return orders.Told{}, moved, err
	}
	return told, true, db.queueTellTx(tx, told, tell, detail)
}

// TakeOrderAskTx is the hand's first row lock: the compare-and-swap that opens
// the order's ask. See orders.TakeAskTx.
func (db *DB) TakeOrderAskTx(tx *sql.Tx, id int64, from protocol.Status, askedVendorOrderID string) (bool, error) {
	return orders.TakeAskTx(tx, id, from, askedVendorOrderID)
}

// FleetYes is the fleet's yes (orders.FleetYesTx) on a transaction of its own,
// with the station's tell queued on it: `dispatched`, the job, the robot the
// create named, the spot it was sent to lift at and the version in one
// statement, its history row and its tell commit together or not at all. False
// means the order ended during the create.
func (db *DB) FleetYes(id int64, from protocol.Status, askedVendorOrderID, robotID, source string, actions map[string]string, detail string, reason HistoryReason, tell protocol.OrderUpdate) (orders.Told, bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return orders.Told{}, false, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	told, moved, err := orders.FleetYesTx(tx, id, from, askedVendorOrderID, robotID, source, actions, detail, reason.Code, reason.Actor, reason.refJSON())
	if err != nil || !moved {
		return orders.Told{}, moved, err
	}
	if err := db.queueTellTx(tx, told, tell, detail); err != nil {
		return orders.Told{}, false, err
	}
	return told, true, tx.Commit()
}

// RefuseOrderAsk is the fleet's no: the order's ask closes and its hard holds
// are demoted (DemoteHoldsAfterFleetRefusal's), in ONE transaction. Closing the
// ask makes the order acquiring again; holds demoted after that, in a write of
// their own, could be the holds a second pass had just taken for its own ask.
// An ask already closed (the order ended, and its ending released the holds)
// leaves nothing to demote that the ending did not.
func (db *DB) RefuseOrderAsk(orderID int64, askedVendorOrderID string, releaseLanes bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if _, err := orders.ClearAskTx(tx, orderID, askedVendorOrderID); err != nil {
		return fmt.Errorf("refuse: close the ask %s of order %d: %w", askedVendorOrderID, orderID, err)
	}
	if err := demoteHoldsTx(tx, orderID, releaseLanes); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearOrderAsk closes the ask of an order that ended during its create, once
// the fleet took the cancel of its job: see orders.ClearAsk.
func (db *DB) ClearOrderAsk(id int64, askedVendorOrderID string) (bool, error) {
	return orders.ClearAsk(db.DB, id, askedVendorOrderID)
}

// ListOpenAsks is every order with an ask open, live or ended: see
// orders.ListOpenAsks.
func (db *DB) ListOpenAsks() ([]orders.OpenAsk, error) {
	return orders.ListOpenAsks(db.DB)
}

// ChaseEndedOrderAsk names an ended order's asked job for the terminate chase:
// see orders.ChaseEndedAsk.
func (db *DB) ChaseEndedOrderAsk(id int64, askedVendorOrderID string) (bool, error) {
	return orders.ChaseEndedAsk(db.DB, id, askedVendorOrderID)
}

// AdvanceOrderStepsDone raises the order's steps_done to n — see
// orders.AdvanceStepsDone.
func (db *DB) AdvanceOrderStepsDone(id int64, n int) error {
	return orders.AdvanceStepsDone(db.DB, id, n)
}

// UpdateOrderWaitIndex is orders.UpdateWaitIndex: a complex order's wait_index
// moved from `from` to `to`, compare-and-set, after one wait segment is released.
func (db *DB) UpdateOrderWaitIndex(id int64, from, to int) error {
	return orders.UpdateWaitIndex(db.DB, id, from, to)
}

// SetOrderQueueDetail stores the blocking reason on a queued order — the
// generated sentence, its structured queue code, and the engineer-only cause —
// in one write. code is typed (protocol.QueueCode) so a caller cannot pass free
// text: the dispatch formatter generates the sentence and is the sole caller.
// Pass "" / empty code to clear (on successful dispatch).
//
// A change of wait the station is told (orders.WaitTells) queues its tell in
// the same transaction; any other write here tells nothing.
func (db *DB) SetOrderQueueDetail(id int64, reason string, code protocol.QueueCode, cause string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	told, tells, err := orders.SetQueueDetailTx(tx, id, reason, string(code), cause)
	if err != nil {
		return err
	}
	if tells {
		if err := db.queueTellTx(tx, told, protocol.OrderUpdate{}, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LinkOrderSiblingsByEdgeUUID records a two-robot swap pairing keyed on
// edge UUID — see orders.LinkSiblingsByEdgeUUID. Returns rows updated.
func (db *DB) LinkOrderSiblingsByEdgeUUID(uuidA, uuidB string) (int64, error) {
	return orders.LinkSiblingsByEdgeUUID(db.DB, uuidA, uuidB)
}

// ReleaseTerminalEdgeUUID frees a deterministic edge_uuid held by a terminal
// order so it can be minted again. See orders.ReleaseTerminalEdgeUUID.
func (db *DB) ReleaseTerminalEdgeUUID(uuid string) (int64, error) {
	return orders.ReleaseTerminalEdgeUUID(db.DB, uuid)
}

// OrderSiblingUUID returns the order's two-robot swap sibling edge UUID, or "".
func (db *DB) OrderSiblingUUID(id int64) (string, error) {
	return orders.SiblingUUID(db.DB, id)
}

// UpdateOrderVendor stores the fleet's identifiers on an order. A robot it
// changes to a named one is told to the station in the same transaction.
func (db *DB) UpdateOrderVendor(id int64, vendorOrderID, vendorState, robotID string) error {
	// The common write keeps the robot (or names none): one statement, nothing
	// told. Only a change to a named robot takes a transaction and a tell.
	if kept, err := orders.UpdateVendorKeepingRobot(db.DB, id, vendorOrderID, vendorState, robotID); err != nil || kept {
		return err
	}
	return db.robotWrite(func(tx *sql.Tx) (orders.Told, bool, error) {
		return orders.UpdateVendorTx(tx, id, vendorOrderID, vendorState, robotID)
	})
}

// robotWrite runs a robot write on its own transaction and, when it changed the
// robot to a named one, queues the station's tell on it.
func (db *DB) robotWrite(write func(*sql.Tx) (orders.Told, bool, error)) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	told, changed, err := write(tx)
	if err != nil {
		return err
	}
	if changed {
		if err := db.queueTellTx(tx, told, protocol.OrderUpdate{}, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ChangePlan is the plan-change door's one transaction (orders.ChangePlanTx):
// the plan, its columns and its bin rows, compare-and-set on what the writer
// read, and the station's tell, queued when what the station sees of the plan
// changed, carrying the plan as it sees it (protocol.OrderUpdate.Steps). A
// refused change (orders.ErrPlanChangeRefused) writes nothing. Its one caller
// is dispatch.storePlanText.
// PIN: TestChangePlan_TellsTheStationOnceWhenItsStepsChange
// PIN: TestChangePlan_AnOrdersFirstPlanTellsNothing
func (db *DB) ChangePlan(c orders.PlanChange) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	told, view, err := orders.ChangePlanTx(tx, c)
	if err != nil {
		return err
	}
	if view != nil {
		if err := db.queueTellTx(tx, told, protocol.OrderUpdate{Steps: view}, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// OrderRobotsByUUID is orders.RobotsByUUID: the station and robot of each
// order among uuids the fleet holds on a robot, for the live robot feed.
func (db *DB) OrderRobotsByUUID(uuids []string) ([]orders.OrderRobot, error) {
	return orders.RobotsByUUID(db.DB, uuids)
}

func (db *DB) UpdateOrderDeliveryNode(id int64, deliveryNode string) error {
	return orders.UpdateDeliveryNode(db.DB, id, deliveryNode)
}

func (db *DB) UpdateOrderRemainingUOP(id int64, remainingUOP *int, logEra, logID int64) error {
	return orders.UpdateRemainingUOP(db.DB, id, remainingUOP, logEra, logID)
}

func (db *DB) CompleteOrder(id int64) error             { return orders.Complete(db.DB, id) }
func (db *DB) GetOrder(id int64) (*orders.Order, error) { return orders.Get(db.DB, id) }

// LiveNamedMoveOff reports whether a live station's move for one carrier lifts it from
// node, the asker aside. See orders.LiveNamedMoveOff.
func (db *DB) LiveNamedMoveOff(node string, askerID int64) (bool, error) {
	return orders.LiveNamedMoveOff(db.DB, node, askerID)
}

// CarrierComingTo reports whether a live order other than the asker and its
// partner leaves a carrier at node, in one statement. See orders.CarrierComingTo.
func (db *DB) CarrierComingTo(node string, asker *orders.Order) (bool, error) {
	return orders.CarrierComingTo(db.DB, node, asker)
}

// ListLiveOrdersNaming is the live orders that lift from node, go to it or work
// there on the way. See orders.ListLiveNaming.
func (db *DB) ListLiveOrdersNaming(node string) ([]*orders.Order, error) {
	return orders.ListLiveNaming(db.DB, node)
}

// OrderStationUnaware reports orders.station_unaware for one order: whether its
// station has no row for it, so a notice about it goes nowhere. One read, for
// the notice paths that do not already hold the order.
func (db *DB) OrderStationUnaware(id int64) (bool, error) {
	var unaware bool
	err := db.QueryRow(`SELECT station_unaware FROM orders WHERE id=$1`, id).Scan(&unaware)
	return unaware, err
}
func (db *DB) GetOrderByUUID(uuid string) (*orders.Order, error) {
	return orders.GetByUUID(db.DB, uuid)
}

// RecordIntakeRefusal stores Core's refusal of one leg of a pair at intake. See
// orders.IntakeRefusal.
func (db *DB) RecordIntakeRefusal(edgeUUID, code, detail string) error {
	return orders.RecordIntakeRefusal(db.DB, edgeUUID, code, detail)
}

// GetIntakeRefusal returns the refusal on record for a uuid, or nil.
func (db *DB) GetIntakeRefusal(edgeUUID string) (*orders.IntakeRefusal, error) {
	return orders.GetIntakeRefusal(db.DB, edgeUUID)
}

// GetOrderRecovering returns the newest return order that recovers the
// cancelled or failed order cancelledID, or (nil, nil) when none does. See
// orders.GetRecovering.
func (db *DB) GetOrderRecovering(cancelledID int64) (*orders.Order, error) {
	return orders.GetRecovering(db.DB, cancelledID)
}

func (db *DB) GetOrderByVendorID(vendorOrderID string) (*orders.Order, error) {
	return orders.GetByVendorID(db.DB, vendorOrderID)
}

func (db *DB) ListOrders(status string, limit int) ([]*orders.Order, error) {
	return orders.List(db.DB, status, limit)
}

// ListOrdersFiltered is the orders board's read: status view, ids, search and
// page, in one query.
func (db *DB) ListOrdersFiltered(f orders.Filter) ([]*orders.Order, error) {
	return orders.ListFiltered(db.DB, f)
}

// CountOrdersFiltered is the total the same filter matches with no page applied.
func (db *DB) CountOrdersFiltered(f orders.Filter) (int, error) {
	return orders.CountFiltered(db.DB, f)
}

func (db *DB) ListActiveOrders() ([]*orders.Order, error) { return orders.ListActive(db.DB) }

// ListActiveBoardOrdersFiltered scopes the board to a set of station IDs.
// Empty stations = plant-wide (same as ListActiveBoardOrders).
func (db *DB) ListActiveBoardOrdersFiltered(stations []string) ([]*orders.Order, error) {
	return orders.ListActiveBoardFiltered(db.DB, stations)
}

// ListOrderStations returns the distinct station IDs seen on orders.
func (db *DB) ListOrderStations() ([]string, error) {
	return orders.ListDistinctStations(db.DB)
}

func (db *DB) ListOrderHistory(orderID int64) ([]*orders.History, error) {
	return orders.ListHistory(db.DB, orderID)
}

// GetFaultStats computes the /missions Faults card — see orders.GetFaultStats.
func (db *DB) GetFaultStats(r orders.LeadTimeRange, noticeAfter time.Duration, loc *time.Location) (*orders.FaultStats, error) {
	return orders.GetFaultStats(db.DB, r, noticeAfter, loc)
}

// LatestOrderHistoryForStatus returns the order's most recent row for a status,
// or nil if it never recorded one — see orders.LatestHistoryForStatus.
func (db *DB) LatestOrderHistoryForStatus(orderID int64, status protocol.Status) (*orders.History, error) {
	return orders.LatestHistoryForStatus(db.DB, orderID, status)
}

// LatestOrderHistoryTimesForStatus is the batch form: order id -> when each of
// those orders most recently reached the status, in one round trip. See
// orders.LatestHistoryTimesForStatus.
func (db *DB) LatestOrderHistoryTimesForStatus(orderIDs []int64, status protocol.Status) (map[int64]time.Time, error) {
	return orders.LatestHistoryTimesForStatus(db.DB, orderIDs, status)
}

// LatestOrderHistoryTimes is the status-less form: order id -> the instant of
// each order's most recent transition of ANY status. See
// orders.LatestHistoryTimes.
func (db *DB) LatestOrderHistoryTimes(orderIDs []int64) (map[int64]time.Time, error) {
	return orders.LatestHistoryTimes(db.DB, orderIDs)
}

// LaneWitnesses is orders.LaneWitnesses: Tier 2's read of never-dispatched
// orders against one lane.
func (db *DB) LaneWitnesses(laneID int64, orderIDs []int64) (map[int64]orders.LaneWitness, error) {
	return orders.LaneWitnesses(db.DB, laneID, orderIDs)
}

// OrderEverReachedStatus reports whether the order ever recorded the status —
// see orders.EverReachedStatus.
func (db *DB) OrderEverReachedStatus(orderID int64, status string) (bool, error) {
	return orders.EverReachedStatus(db.DB, orderID, status)
}

func (db *DB) UpdateOrderPriority(id int64, priority int) error {
	return orders.UpdatePriority(db.DB, id, priority)
}

func (db *DB) ListOrdersByStation(stationID string, limit int) ([]*orders.Order, error) {
	return orders.ListByStation(db.DB, stationID, limit)
}

// ListActiveOrdersByStation returns the non-terminal orders for one station —
// the set the order reconcile compares an Edge's own list against.
func (db *DB) ListActiveOrdersByStation(stationID string) ([]*orders.Order, error) {
	return orders.ListActiveByStation(db.DB, stationID)
}

func (db *DB) CountActiveOrdersByDeliveryNodeExcluding(nodeName string, excludeID int64) (int, error) {
	return orders.CountActiveByDeliveryNodeExcluding(db.DB, nodeName, excludeID)
}

// ActiveLaneStores returns non-terminal orders whose delivery_node is one of the
// given slot names — the active stores targeting a lane (tiered-entry gate input).
func (db *DB) ActiveLaneStores(slotNames []string) ([]*orders.Order, error) {
	return orders.ActiveByDeliveryNodes(db.DB, slotNames)
}

// ActiveGateCandidates returns non-terminal orders carrying a plan and a vendor
// order — the set the lane-gate evaluator filters down to its candidates by
// reading the wait step, which sees an order whose lane entry is interior to its
// plan. See orders.ActiveGateCandidates for why the lane is not part of the
// query.
func (db *DB) ActiveGateCandidates() ([]*orders.GateCandidate, error) {
	return orders.ActiveGateCandidates(db.DB)
}

// WaitSpotsBound is how many live fleet orders are bound for each of spots.
// See orders.WaitSpotsBound.
func (db *DB) WaitSpotsBound(spots []string, exceptOrderID int64) (map[string]int, error) {
	return orders.WaitSpotsBound(db.DB, spots, exceptOrderID)
}

// CountActiveOrders returns the number of non-terminal orders (dashboard
// "in flight" KPI).
func (db *DB) CountActiveOrders() (int, error) {
	return orders.CountActive(db.DB)
}

// ListStalledChapters returns reshuffling parents with an open leg whose whole
// family has been quiet since the cutoff — see orders.ListStalledChapters.
func (db *DB) ListStalledChapters(since time.Time, limit int) ([]int64, error) {
	return orders.ListStalledChapters(db.DB, since, limit)
}

// ListOpenPlannedOrderIDs is orders.ListOpenPlannedOrderIDs.
func (db *DB) ListOpenPlannedOrderIDs() ([]int64, error) {
	return orders.ListOpenPlannedOrderIDs(db.DB)
}

// ListReleasedOpenVendorOrderIDs is orders.ListReleasedOpenVendorOrderIDs.
func (db *DB) ListReleasedOpenVendorOrderIDs() ([]string, error) {
	return orders.ListReleasedOpenVendorOrderIDs(db.DB)
}

// ListEndedWithLiveVendorState is orders.ListEndedWithLiveVendorState.
func (db *DB) ListEndedWithLiveVendorState(since, settled time.Time, limit int) ([]*orders.Order, error) {
	return orders.ListEndedWithLiveVendorState(db.DB, since, settled, limit)
}

// ListTrackedVendorOrderIDs returns the vendor order IDs Core must keep
// watching. See orders.ListTrackedVendorOrderIDs.
func (db *DB) ListTrackedVendorOrderIDs() ([]string, error) {
	return orders.ListTrackedVendorOrderIDs(db.DB)
}

// ListActiveOrdersBySourceRef returns orders in pre-dispatch states (pending,
// queued) that lift from one of the names, or asked for it as their source.
func (db *DB) ListActiveOrdersBySourceRef(names []string) ([]*orders.Order, error) {
	return orders.ListActiveBySourceRef(db.DB, names)
}

// ListAcquiringOrders returns all orders in an acquiring status (queued or
// sourcing) — the fulfillment scanner's retry set — priority then FIFO.
func (db *DB) ListAcquiringOrders() ([]*orders.Order, error) { return orders.ListAcquiring(db.DB) }

// UpdateOrderPayloadCode sets the payload_code on an order.
func (db *DB) UpdateOrderPayloadCode(orderID int64, payloadCode string) error {
	return orders.UpdatePayloadCode(db.DB, orderID, payloadCode)
}

// ForgetHeldCart forgets the cart a plain order was going to take (its row), so
// the scanner routes it back through the finder instead of the held-bin arm.
func (db *DB) ForgetHeldCart(orderID int64) error {
	return orders.ForgetHeldCart(db.DB, orderID)
}

// ListOrdersByBin returns recent orders involving a specific bin.
// Cross-aggregate entry point: the query lives in orders/ (returns *orders.Order)
// but callers reach it via the bins-side delegate name.
func (db *DB) ListOrdersByBin(binID int64, limit int) ([]*orders.Order, error) {
	return orders.ListByBinID(db.DB, binID, limit)
}

// ActiveOrdersByBin returns the live orders carrying a bin (a row for it).
// Cross-aggregate delegate for BinService's orphan-order guard on retire/move.
func (db *DB) ActiveOrdersByBin(binID int64) ([]*orders.Order, error) {
	return orders.ActiveByBinID(db.DB, binID)
}

// HistoryReason is the typed reason recorded on an order_history row:
// order_history.code, actor and ref. The zero value means "uncoded", which is
// right for most transitions; a code should not be invented to fill it.
type HistoryReason struct {
	Code  string           // protocol.TermCode on a terminal, protocol.QueueCode on a →queued row
	Actor string           // who caused it
	Ref   protocol.TermRef // what it concerns: node / payload / peer
}

// refJSON renders Ref for the JSONB column, or nil when it carries nothing —
// so an empty reference is SQL NULL rather than the string "{}", and the
// partial indexes stay small.
func (r HistoryReason) refJSON() any {
	if r.Ref.Empty() {
		return nil
	}
	b, err := json.Marshal(r.Ref)
	if err != nil {
		return nil
	}
	return string(b)
}

// TerminalizeOrder moves an order to a terminal status and releases all its
// holds (bin claims, destination-slot claims, reservations pending and
// confirmed) in one transaction; its carts (order_bins rows) are kept as its
// record. It is the one chokepoint that makes "reaching a terminal releases
// everything" structural: transition() routes every terminal target here,
// 'confirmed' included. A bin still claimed by the order at _TRANSIT never
// arrived, so it is stamped anomalous whichever terminal; error_detail is
// written for every terminal but a clean 'confirmed'. Reports whether this call
// landed the terminal. PIN: TestTerminalizeOrder_AnomalyAndDetailByStatus
func (db *DB) TerminalizeOrder(orderID int64, status protocol.Status, detail string) (bool, error) {
	_, _, won, err := db.TerminalizeOrderWithReason(orderID, status, detail, HistoryReason{}, protocol.OrderUpdate{})
	return won, err
}

// Ended is what the write that ended an order found on its rows.
type Ended struct {
	// Job is the fleet job the order's row named, "" for none.
	Job string
	// HeldAgain is the bin whose quality hold came back with the end
	// (holdAgainTx), 0 for none. LifecycleService pushes the containment
	// snapshot for it.
	HeldAgain int64
}

// TerminalizeOrderWithReason is TerminalizeOrder plus the typed reason for the
// history row. The winner's write tells the order's station in the same
// transaction (queueTellTx), whoever called. It returns the winner's row as
// written (orders.Told) and what the end found (Ended), its job read back by the
// same statement; a loser gets zero values and tells nothing. The job
// is the row's, not the caller's copy's, so a fleet yes that landed after the
// caller read the order is still stopped by the cancel.
// PIN: TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob
func (db *DB) TerminalizeOrderWithReason(orderID int64, status protocol.Status, detail string, reason HistoryReason, tell protocol.OrderUpdate) (orders.Told, Ended, bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return orders.Told{}, Ended{}, false, err
	}
	defer tx.Rollback()
	told, ended, won, err := db.TerminalizeOrderTx(tx, orderID, status, detail, reason, tell)
	if err != nil {
		return orders.Told{}, Ended{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return orders.Told{}, Ended{}, false, err
	}
	return told, ended, won, nil
}

// TerminalizeOrderTx is TerminalizeOrderWithReason on the caller's transaction,
// for an ending that commits with the act that made the order needless (a tap
// at a loader's window ends the trip its cart no longer owes). An ending may
// lock the cart's row, by the claim it releases or the quality hold it puts back
// (holdAgainTx); an order with neither locks none.
func (db *DB) TerminalizeOrderTx(tx *sql.Tx, orderID int64, status protocol.Status, detail string, reason HistoryReason, tell protocol.OrderUpdate) (orders.Told, Ended, bool, error) {
	// error_detail is suppressed only for the clean success 'confirmed' (which
	// would otherwise surface receipt text as an "error").
	errDetail := detail
	if status == protocol.StatusConfirmed {
		errDetail = ""
	}
	// A compare-and-swap on "not terminal" (from protocol.TerminalStatuses), not
	// on the caller's from: a cancel lands from any live state, and a second
	// terminalizer loses rather than flipping one terminal to another.
	// PIN: TestTerminalizeOrder_ConcurrentTerminalizers
	terminals := protocol.TerminalStatuses()
	terminalNames := make([]string, len(terminals))
	for i, t := range terminals {
		terminalNames[i] = string(t)
	}
	// updated_at comes from the app clock (the terminal-volume histogram reads
	// it). The queue columns are cleared: the wait goes with the order, and the
	// history row keeps the reason. The spot a waiting order had picked goes on
	// its row before its bin's row is released: the lane is asked again
	// (dispatch's GateKeysForOrder).
	// PIN: TestTerminalizeOrder_TheWaitGoesWithTheOrder
	// PIN: TestWaitingPick_ReadersSeeWhereItsBinStands
	var ended Ended
	var released int64
	told, err := orders.ScanTold(tx.QueryRow(`UPDATE orders SET status=$1, error_detail=$2, updated_at=$5, version=version+1,
		queue_reason='', queue_code=NULL, queue_cause=NULL, source_node=`+orders.SourceNodeSQL("orders")+`
		WHERE id=$3 AND status <> ALL($4)`+orders.ToldReturning+`, vendor_order_id, `+releasedBinSQL,
		string(status), errDetail, orderID, terminalNames, clock.Now().UTC()), &ended.Job, &released)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return orders.Told{}, Ended{}, false, err
	}
	won := err == nil
	// History only for the winner — a losing terminalize must not add a second
	// terminal row to the order's audit trail.
	if won {
		if _, err := tx.Exec(
			`INSERT INTO order_history (order_id, status, detail, code, actor, ref, created_at)
			 VALUES ($1, $2, $3, NULLIF($4,''), NULLIF($5,''), $6, $7)`,
			orderID, string(status), detail,
			reason.Code, reason.Actor, reason.refJSON(), clock.Now().UTC()); err != nil {
			return orders.Told{}, Ended{}, false, err
		}
		if err := db.queueTellTx(tx, told, tell, detail); err != nil {
			return orders.Told{}, Ended{}, false, err
		}
		// The winner's alone: by a repeat, a later release may have the bin.
		if released != 0 {
			held, err := holdAgainTx(tx, released, orderID)
			if err != nil {
				return orders.Told{}, Ended{}, false, err
			}
			if held {
				ended.HeldAgain = released
			}
		}
	}
	// Everything below runs for the loser too: each release is keyed on the
	// order id and idempotent, and skipping it would strand a claim. The anomaly
	// mark runs first, as its WHERE reads the claim the release clears; COALESCE
	// keeps an earlier stamp. Its time is the lift's clock, which a landing sets
	// it against (helpers.PlaceBinTx). Zero rows on the happy path.
	// PIN: TestTerminalizeOrder_ConcurrentTerminalizers
	if _, err := tx.Exec(`
		UPDATE bins SET anomaly_at=COALESCE(anomaly_at, $2), updated_at=NOW()
		WHERE claimed_by=$1
		  AND node_id IN (SELECT id FROM nodes WHERE name='_TRANSIT')`, orderID, clock.Now().UTC()); err != nil {
		return orders.Told{}, Ended{}, false, err
	}
	if err := releaseOrderHoldingsTx(tx, orderID); err != nil {
		return orders.Told{}, Ended{}, false, err
	}
	if !won {
		return orders.Told{}, Ended{}, false, nil
	}
	return told, ended, true, nil
}

// releaseOrderHoldingsTx gives an order's acquisitions back: its hard bin
// claims, destination-slot claims and reservations (pending and confirmed, lane
// mouth rows included), idempotently, keyed on the order id. It has two callers,
// the terminal path and a parked pair leg's release (ReleaseOrderHoldings), so a
// new class of holding is added once. It does not stamp the _TRANSIT anomaly: a
// parked order flew nothing, and the terminal path stamps before calling this.
// An order that must keep its lane should not come through here
// (dispatchPairInOnePass keeps a digging pivot away from releaseLegHoldings).
// PIN: TestPairRule_ASupplyDiggingForItsBinHoldsItsEvac
func releaseOrderHoldingsTx(tx *sql.Tx, orderID int64) error {
	if _, err := tx.Exec(`UPDATE bins SET claimed_by=NULL, updated_at=NOW() WHERE claimed_by=$1`, orderID); err != nil {
		return err
	}
	// Release this order's destination-slot claims too (store dual of the bin
	// release above); ReleaseOrphanedClaims is the defense-in-depth backstop.
	if _, err := tx.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE claimed_by=$1`, orderID); err != nil {
		return err
	}
	// Release any reservations this order holds (pending or confirmed). Must run
	// in the same tx so no window exists where the order is terminal but its
	// reservation still blocks the bin. The owner-liveness reaper is the
	// defense-in-depth backstop for any row that leaks past this path.
	return reservations.ReleaseByOrder(tx, orderID)
}

// ReleaseOrderHoldings hands back everything an order acquired without moving
// its status: the non-terminal twin of TerminalizeOrder's release. Its caller is
// the pair rule (a coordinated swap dispatches both legs in one pass or neither,
// and an incomplete pair holds nothing); the order stays pending or queued and
// the scanner replays it. Its carts go with the holds, so a parked order names
// no bin it no longer holds; the next allocation writes them again. The
// terminal path keeps them as the record of what the order carried.
func (db *DB) ReleaseOrderHoldings(orderID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := releaseOrderHoldingsTx(tx, orderID); err != nil {
		return err
	}
	// The carts go: the leg lifted none of them (it was never sent), so it no
	// longer carries them. The next allocation writes the set it claims.
	if _, err := tx.Exec(`DELETE FROM order_bins WHERE order_id=$1`, orderID); err != nil {
		return err
	}
	return tx.Commit()
}

// FailOrderAtomic transitions an order to "failed" and releases all its holds.
// A failure marks _TRANSIT bins anomalous (a claim released mid-flight is a leak
// to investigate). Thin wrapper over TerminalizeOrder.
func (db *DB) FailOrderAtomic(orderID int64, detail string) error {
	_, err := db.TerminalizeOrder(orderID, protocol.StatusFailed, detail)
	return err
}

// ReleaseClaimForBin is the inverse of one ClaimForDispatch: the bin's claim and
// its reservation, in one transaction, so a dispatch-failure rollback leaves no
// confirmed row to block the bin (uq_reservations_bin_active). Both halves are
// scoped to this order: the reservation goes only when the claim clear matched,
// as in PlaceBinTx's handoff, since a caller running after a terminalize may
// find the bin already reserved by another order. Idempotent.
// PIN: TestReleaseClaimForBin_SparesAnotherOrdersReservation
func (db *DB) ReleaseClaimForBin(binID, orderID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE bins SET claimed_by=NULL, updated_at=NOW() WHERE id=$1 AND claimed_by=$2`, binID, orderID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := reservations.ReleaseByBinForOrder(tx, binID, orderID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DemoteHoldsAfterFleetRefusal takes the armor off an order and leaves its paper
// standing, in one transaction: the store half of the one fleet-refusal door
// (dispatch.Dispatcher.DemoteAfterFleetRefusal). A refusal abandons nothing, so
// the hard claims go (a claim says a robot is committed), confirmed bin and slot
// rows go back to pending (what the re-dispatch's confirm needs; deleting them
// under a standing cart row would wedge the order), and the order_bins rows
// stay. releaseLanes is the caller's answer to whose lane rows these are: a
// compound leg's are its parent's (dispatch's laneOwnerFor). Occupancy is not
// touched. Idempotent, and returns the first error.
// PIN: TestFleetRefusal_TheOrderKeepsItsPaperAndRetries
// PIN: TestFleetRefusal_ACompoundLegLeavesItsParentsCorridorAlone
func (db *DB) DemoteHoldsAfterFleetRefusal(orderID int64, releaseLanes bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := demoteHoldsTx(tx, orderID, releaseLanes); err != nil {
		return err
	}
	return tx.Commit()
}

// demoteHoldsTx is the demotion on the caller's transaction: claims released,
// confirmed paper back to pending, and the order's lane mouths when it owns them.
func demoteHoldsTx(tx *sql.Tx, orderID int64, releaseLanes bool) error {
	if _, err := tx.Exec(`UPDATE bins SET claimed_by=NULL, updated_at=NOW() WHERE claimed_by=$1`, orderID); err != nil {
		return fmt.Errorf("demote: release bin claims for order %d: %w", orderID, err)
	}
	if _, err := tx.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE claimed_by=$1`, orderID); err != nil {
		return fmt.Errorf("demote: release slot claims for order %d: %w", orderID, err)
	}
	if err := reservations.DemoteConfirmedByOrder(tx, orderID); err != nil {
		return fmt.Errorf("demote: demote paper for order %d: %w", orderID, err)
	}
	if releaseLanes {
		if _, err := tx.Exec(
			`DELETE FROM reservations WHERE order_id=$1 AND resource_kind=$2`,
			orderID, string(reservations.KindMouth)); err != nil {
			return fmt.Errorf("demote: release lane holds for order %d: %w", orderID, err)
		}
	}
	return nil
}

// CountInFlightOrdersByDeliveryNodeExcluding counts the orders with a claimed bin
// that take a node: they set one down there, or their robot holds one there
// (orders.CountInFlightByDeliveryNodeExcluding), excluding a specific order ID
// (the caller's own row, so an order re-checking after it has claimed does not
// count itself).
func (db *DB) CountInFlightOrdersByDeliveryNodeExcluding(deliveryNode string, excludeID int64) (int, error) {
	return orders.CountInFlightByDeliveryNodeExcluding(db.DB, deliveryNode, excludeID)
}

// ListSettingDownAt lists the orders that hold a bin and will still set it down
// at node, on the way or at the end. See orders.ListSettingDownAt.
func (db *DB) ListSettingDownAt(node string) ([]orders.DropoffInbound, error) {
	return orders.ListSettingDownAt(db.DB, node)
}

// CountLiveOrdersByOrigin counts a demand episode's own non-terminal orders —
// by status, `queued` included, where the dropoff count above reads holders. The
// sizing half of the replenishment bound. See orders.CountLiveByOrigin.
func (db *DB) CountLiveOrdersByOrigin(originID string) (int, error) {
	return orders.CountLiveByOrigin(db.DB, originID)
}

// CountLiveRootsByOrigin counts an episode's own non-terminal ROOT orders — the
// asks it made, not the legs those asks grew. The level keeper's "asked" tally.
// See orders.CountLiveRootsByOrigin for why a dig child must not count.
func (db *DB) CountLiveRootsByOrigin(originID string) (int, error) {
	return orders.CountLiveRootsByOrigin(db.DB, originID)
}

// CountTypedInboundToGroup counts carriers of one type already on their way into
// a group that the level keeper did not ask for. See
// orders.CountTypedInboundToGroup.
func (db *DB) CountTypedInboundToGroup(groupNodeID int64, groupNodeName, binTypeCode string) (int, error) {
	return orders.CountTypedInboundToGroup(db.DB, groupNodeID, groupNodeName, binTypeCode)
}

// ListTypedInboundToGroup is the inbound set CountTypedInboundToGroup counts,
// as rows. See orders.ListTypedInboundToGroup.
func (db *DB) ListTypedInboundToGroup(groupNodeID int64, groupNodeName, binTypeCode string) ([]orders.InboundCarrier, error) {
	return orders.ListTypedInboundToGroup(db.DB, groupNodeID, groupNodeName, binTypeCode)
}

// CountLiveCarrierRequestsByDeliveryNode counts every non-terminal order of one
// sourcing intent delivering to a node — queued included, origin-blind.
// "Has what this ask asks for already been asked for here". See
// orders.CountLiveCarrierRequestsByDeliveryNode.
func (db *DB) CountLiveCarrierRequestsByDeliveryNode(deliveryNode, intent string) (int, error) {
	return orders.CountLiveCarrierRequestsByDeliveryNode(db.DB, deliveryNode, intent)
}

// ReadPartAtLoader reads one part's live orders across a loader's windows and
// the target windows a bin of it stands on, in one statement. See
// orders.ReadPartAtLoader.
func (db *DB) ReadPartAtLoader(windows, targets []string, payloadCode, intent string) (orders.PartAtLoader, error) {
	return orders.ReadPartAtLoader(db.DB, windows, targets, payloadCode, intent)
}

// OrdersMadeForAct is the orders made for a person's act so far. See
// orders.MadeForAct.
func (db *DB) OrdersMadeForAct(prefix, act string, most int) ([]*orders.Order, error) {
	return orders.MadeForAct(db.DB, prefix, act, most)
}

// CarriersOrderedSince is the window of each carrier ordered to a loader since
// its station saw it as seen. See orders.CarriersOrderedSince.
func (db *DB) CarriersOrderedSince(windows []string, pull protocol.OrderType, payloadCode, station string, seen protocol.LoaderSeen) ([]string, error) {
	return orders.CarriersOrderedSince(db.DB, windows, pull, payloadCode, station, seen)
}

// UpdateOrderRobotID rewrites the order's robot. A change to a named robot is
// told to the station in the same transaction (a swap the fleet made without
// changing the order's state).
func (db *DB) UpdateOrderRobotID(id int64, robotID string) error {
	if kept, err := orders.RobotIDKeepingRobot(db.DB, id, robotID); err != nil || kept {
		return err
	}
	return db.robotWrite(func(tx *sql.Tx) (orders.Told, bool, error) {
		return orders.UpdateRobotIDTx(tx, id, robotID)
	})
}

func (db *DB) ActiveOrderIDsByRobot() (map[string]int64, error) {
	return orders.ActiveIDsByRobot(db.DB)
}

// ListOrdersByOrigin returns a demand episode's own orders, oldest first, with a
// truncation flag. See orders.ListByOrigin.
func (db *DB) ListOrdersByOrigin(originID string, limit int) ([]*orders.Order, bool, error) {
	return orders.ListByOrigin(db.DB, originID, limit)
}

// VacateWaitCandidates is orders.VacateWaitCandidates with no lifting order.
func (db *DB) VacateWaitCandidates(binID int64) ([]*orders.Order, error) {
	return orders.VacateWaitCandidates(db.DB, binID, 0)
}

// VacateLiftCandidates is VacateWaitCandidates for a lift: binID was lifted by
// orderID's pickup. See orders.VacateWaitCandidates.
func (db *DB) VacateLiftCandidates(binID, orderID int64) ([]*orders.Order, error) {
	return orders.VacateWaitCandidates(db.DB, binID, orderID)
}

// TurnWaitCandidates is orders.TurnWaitCandidates.
func (db *DB) TurnWaitCandidates() ([]*orders.Order, error) {
	return orders.TurnWaitCandidates(db.DB)
}

// HeldWaitCandidates is orders.HeldWaitCandidates.
func (db *DB) HeldWaitCandidates(mark string) ([]*orders.Order, error) {
	return orders.HeldWaitCandidates(db.DB, mark)
}

// LiveClearForHome is orders.LiveClearForHome.
func (db *DB) LiveClearForHome(homeName string) (bool, error) {
	return orders.LiveClearForHome(db.DB, homeName)
}

// ClearPullCandidates is orders.ClearPullCandidates.
func (db *DB) ClearPullCandidates(homeID int64, homeName string, loaderPositions []string) ([]int64, error) {
	return orders.ClearPullCandidates(db.DB, homeID, homeName, loaderPositions)
}
