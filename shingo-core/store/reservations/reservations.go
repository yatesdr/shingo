// Package reservations holds the reservations table: bin and slot holds
// (Acquire → Confirm → Release per dispatch), lane mouth holds and occupancy
// (mouth.go), and the predicates other packages compose into SQL (blocking.go,
// dig_exclusion.go). docs/reservations.md is the model.
//
// A release is a hard DELETE: a row never reaches a terminal state, so every row
// is 'pending' or 'confirmed' (a CHECK, PIN: TestV44_CheckRejectsMalformedRows),
// and the partial unique indexes on those states give Acquire one winner.
// ReapOrphaned reclaims a hold when its owning order is terminal or gone, never
// on age: an order may wait days for a source with its holds in place.
// PIN: TestReapOrphaned_OwnerLiveness
package reservations

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// Execer is the write handle this package's functions take. *sql.DB and *sql.Tx
// satisfy it, as does any store interface that exposes Exec (e.g.
// service.BinManifestStore), so a caller passes whatever handle it holds.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Queryer is the read counterpart of Execer, for the SELECT-returning helpers.
// Both *sql.DB and *sql.Tx satisfy it.
type Queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowExecer is what acquire needs: a write that reads its outcome back in one
// statement, so the dig-exclusion arm is evaluated on the insert's own snapshot
// and each refusal comes back distinguishable. *sql.DB, *sql.Tx and
// service.BinManifestStore satisfy it.
type RowExecer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// Compile-time proof that the concrete DB handles satisfy Execer and Queryer.
var (
	_ Execer  = (*sql.DB)(nil)
	_ Execer  = (*sql.Tx)(nil)
	_ Queryer = (*sql.DB)(nil)
	_ Queryer = (*sql.Tx)(nil)
)

// State is a reservation's lifecycle state. A CHECK holds the column to these
// values, so a typo cannot escape the partial unique indexes.
type State string

const (
	StatePending   State = "pending"
	StateConfirmed State = "confirmed"
)

// Kind is the resource a reservation covers, the resource_kind column's domain.
type Kind string

const (
	KindBin  Kind = "bin"
	KindSlot Kind = "slot"
	// KindMouth is a lane-mouth hold: one row per (lane, order), node_id the
	// lane node, carrying a mode (mouth.go). It has no unique index: same-mode
	// holders share a lane. Its owner releases it. A steal must not select one;
	// a query about a hold's strength composes BinAndSlotKindsSQL.
	KindMouth Kind = "mouth"
	// KindOccupancy records a robot inside a corridor (AcquireOccupancy). It
	// reports, it does not promise: it is no hold's strength and no sweep's
	// scope, and lives in this table only for storage. A row under a misspelled
	// kind would be a robot no admission query sees, so writers compose
	// OccupancyKindSQL rather than typing the literal.
	KindOccupancy Kind = "occupancy"
)

// OccupancyKindSQL renders KindOccupancy as a quoted SQL literal, for
// `resource_kind = ` + OccupancyKindSQL(): a query composes the value from the
// constant, in the shape of ActiveStateSQL and OnTheBooksSQL.
func OccupancyKindSQL() string { return "'" + string(KindOccupancy) + "'" }

// BinAndSlotKindsSQL returns 'bin','slot', the two kinds on which a hold has a
// strength, for `resource_kind IN (` + BinAndSlotKindsSQL() + `)`. A mouth row
// is inserted 'confirmed' with no pending phase, so it has nothing to demote; an
// occupancy row reports where a robot is, so changing its state would edit a
// measurement. DemoteConfirmedByOrder composes it.
func BinAndSlotKindsSQL() string { return "'" + string(KindBin) + "','" + string(KindSlot) + "'" }

// Ref is the kind-agnostic identity of a reserved resource: a bin (Kind=bin,
// ID=bins.id) or a slot (Kind=slot, ID=nodes.id). The exactly-one-of CHECK and
// the per-kind partial indexes make (Kind, ID) a row's identity. Callers build
// one with BinRef/SlotRef so a call site reads its kind at a glance.
type Ref struct {
	Kind Kind
	ID   int64
}

// BinRef / SlotRef construct the two Refs in use (bin and slot).
func BinRef(binID int64) Ref   { return Ref{Kind: KindBin, ID: binID} }
func SlotRef(nodeID int64) Ref { return Ref{Kind: KindSlot, ID: nodeID} }

// Reservation is one row of the order's held reservations, as returned by
// ListByOrder. Exactly one of BinID/NodeID is set, per Kind (the other is 0).
type Reservation struct {
	Kind   Kind
	BinID  int64 // bins.id for a bin reservation; 0 for slot/mouth
	NodeID int64 // nodes.id for a slot/mouth reservation; 0 for bin
	State  State
	// NodeName is NodeID's name, read with the row (ListByOrder); "" for a bin
	// row. Its reader is the plan-time reconcile, which matches a held slot to a
	// need by name (dispatch.Allocator.resolveHeldReservations).
	NodeName string
}

// ErrReservationConflict is returned by Acquire/AcquireSlot when another order
// already holds an active (pending or confirmed) reservation on the requested
// bin or slot, and by the mouth acquires (mouth.go) when the lane refuses the
// mode. Callers should treat this as a transient race: the losing order
// requeues and the scanner retries on the next tick.
var ErrReservationConflict = fmt.Errorf("reservations: resource already reserved (race)")

// ErrLaneDugByAnother is returned when the bin being claimed stands in a lane a
// foreign dig holds. It is not ErrReservationConflict because the releaser
// differs: a conflict ends when the winning order lets go of the bin, this when
// the dig lets go of the lane, and "already reserved" about a bin nobody holds
// sends a reader looking for an owner that does not exist. Transient: it retries
// on the next tick.
var ErrLaneDugByAnother = fmt.Errorf("reservations: bin stands in a lane held by another order's dig")

// ErrOwnerEnded is an insert refused because the owning order is terminal. It is
// neither a lost race nor a wait: the order ended after its caller read it, and
// nothing is to be held for it. Callers stop: no queue reason, no fail, no retry.
// ErrReservationConflict and ErrLaneDugByAnother are lost races, retried next
// tick; this is not.
var ErrOwnerEnded = fmt.Errorf("reservations: the owning order has ended")

// ErrNotTheNamedBin is a hold or claim refused because the order names one bin
// (orders.named_bin_id) and this is not it, or that bin no longer stands on the
// order's source node. Like ErrOwnerEnded it is neither a lost race nor a wait:
// the bin the order was for has gone, and it will not come back to be lifted.
// The caller ends the order as skipped.
var ErrNotTheNamedBin = fmt.Errorf("reservations: the order names another bin, or its bin has left the source")

// OwnerLiveSQL is the liveness test every reservation INSERT makes inside the
// statement itself: the owning order (bind parameter param) exists and is not
// terminal. FOR SHARE makes the insert wait out an open terminalize and insert
// nothing. PIN: TestReservations_NoneWrittenAlongsideAnOpenTerminalize
//
// Deadlock rule: in every transaction that uses it, the owner test (a CTE) is in
// the first statement that takes a row lock, but for a count's share locks on
// its stations' station_log_applied rows (audit.LockAnchorsTx), which no
// terminalize takes. The writers, first lock marked *; why none closes a cycle
// is docs/reservations.md, "The owner test and lock order":
//
//	acquire (bin, slot)        *INSERT reservations
//	AcquireOccupancy           *INSERT reservations
//	AcquireLanesFor            per lane: advisory lane lock; a plain read, then
//	                           *UPDATE (promote/upgrade) or *INSERT
//	claimAndConfirm            with a count, its stations FOR SHARE
//	                           (audit.LockAnchorsTx); a plain read; *UPDATE
//	                           bins (claim); epoch, audit, confirm
//	ConfirmSlotClaimWithPartner *UPDATE nodes (ClaimSlotTx); confirm. The partner
//	                           arm reads the partner's rows without locking them.
//	ReplaceOrderBins           *DELETE order_bins (test in the same statement);
//	                           INSERTs
//	InsertOrderBin             *INSERT order_bins
//	dispatch.issueLegsTx       a dig's lane advisory lock; *SELECT the parent FOR
//	                           UPDATE; the dig's mouth write and, for a
//	                           coordinated demand's own dig, its soft hold on
//	                           the target bin (both tests read the row this
//	                           transaction holds) (store.OpenCompoundTx); then
//	                           each leg's row (the issue) and its steal
//	                           (store.HoldLegTx). A leg's claim and ledger row
//	                           are its hand's.
//	ClaimCompoundLegBinTx      inside the leg's hand, after its CAS: *UPDATE bins
//	                           (claim); the ledger INSERT tests the leg's row.
//	dispatch.acquireHand       advisory locks on all its lanes (sorted); then
//	                           *UPDATE orders (the status CAS); then its
//	                           counted bins' stations FOR SHARE
//	                           (audit.LockAnchorsTx), the slot claims, the bin
//	                           claims, the mouth writers and
//	                           AcquireOccupancy, whose tests read the row the CAS
//	                           holds. Lane lock, then order row: the same order
//	                           as dispatch.issueLegsTx, so a hand and a dig's
//	                           issue on one lane and one order should wait for
//	                           each other rather than close a cycle. A pair's hand
//	                           (dispatch.acquireHands) is one transaction for both
//	                           legs: every lane's lock first, then each leg's CAS
//	                           and its statements in turn, each testing only its
//	                           own row.
//	dispatch.TapWindow         a LOAD, a CLEAR or a PUSH at a loader's window: its
//	                           stations FOR SHARE (audit.LockAnchorsTx); *SELECT
//	                           the cart's trips out and the orders that softly
//	                           hold it, by id, FOR UPDATE (orders.LockTripsOutTx);
//	                           the ended trips' terminalize; the new trip's row,
//	                           slot and hold (the issue, testing the row it wrote);
//	                           then the cart's row and the tap's own write.
func OwnerLiveSQL(param int) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM orders o WHERE o.id = $%d AND o.status NOT IN (%s) FOR SHARE OF o)`,
		param, protocol.TerminalStatusSQLList())
}

// NamedBinSQL is the named-bin test a bin hold or claim makes inside the
// statement that writes it, as OwnerLiveSQL is: true unless the order (bind
// parameter orderParam) names one bin and the bin taken (binParam) is not it, or
// that bin no longer stands on the order's source node. An order that names no
// bin passes. An order issued for one carrier names it (orders.named_bin_id), a
// station's move among them (protocol.OrderRequest.BinID). The source node is
// matched by name as the dispatcher resolves it (plain, or PARENT.CHILD as
// nodes.GetByDotName reads it). Plain reads, no lock: OwnerLiveSQL's deadlock
// rule is unchanged.
func NamedBinSQL(orderParam, binParam int) string {
	return fmt.Sprintf(`NOT EXISTS (
	  SELECT 1 FROM orders nb_o
	   WHERE nb_o.id = $%d AND nb_o.named_bin_id IS NOT NULL
	     AND (nb_o.named_bin_id <> $%d OR NOT EXISTS (
	       SELECT 1 FROM bins nb_b
	         JOIN nodes nb_n ON nb_n.id = nb_b.node_id
	         LEFT JOIN nodes nb_p ON nb_p.id = nb_n.parent_id
	        WHERE nb_b.id = nb_o.named_bin_id
	          AND (nb_n.name = nb_o.source_node OR nb_p.name || '.' || nb_n.name = nb_o.source_node))))`,
		orderParam, binParam)
}

// Acquire inserts a pending bin reservation for (orderID, binID); reservedBy is
// the actor tag. ErrReservationConflict when an active row already exists on
// binID, this order's own included (uq_reservations_bin_active is keyed on the
// bin alone): a caller that retries across ticks loads its held rows first
// (ListByOrder) and skips the bins it holds. Any other error is transient.
//
// laneOwner is the order that would hold a lane row on orderID's behalf (its
// compound parent, or orderID itself), as laneOwnerFor resolves it. It is
// required, not derived: it lets a dig's own child legs claim inside the lane
// their parent dug. PIN: TestAcquire_ADigsOwnChildMayClaimInsideItsParentsLane
func Acquire(db RowExecer, orderID, laneOwner, binID int64, reservedBy string) error {
	return acquire(db, orderID, laneOwner, BinRef(binID), reservedBy, false)
}

// AcquireAndPoint is Acquire that also points the order at the bin: it writes
// the order's cart row (order_bins, the implied plan's lift: pick 0, drop 1) in
// the same statement, only when the reservation was inserted, so no steal can
// land between the hold and the pointer.
func AcquireAndPoint(db RowExecer, orderID, laneOwner, binID int64, reservedBy string) error {
	return acquire(db, orderID, laneOwner, BinRef(binID), reservedBy, true)
}

// AcquireSlot is Acquire for a destination slot: a pending slot reservation on
// nodeID (uq_reservations_slot_active, one active slot row per node). A slot
// that holds a bin is still reservable; that check is at confirm/claim time.
//
// It does not ask the dig arm, unlike a bin: a bin claim inside a dug lane owns
// a bin the dig may have to move and cannot enter to move, a cycle with no
// releaser; a slot reserves future space, and the dig finishing releases it.
// PIN: TestStoreBurst_FiveAtOneDugLane_DivertToDistinctSlots
// PIN: TestSplice_ComplexStoreDoesItsPreLaneWorkThenDwells
func AcquireSlot(db RowExecer, orderID, nodeID int64, reservedBy string) error {
	return acquire(db, orderID, orderID, SlotRef(nodeID), reservedBy, false)
}

// GroupRoomTag is the reserved_by of a planned group drop's paper: one pending
// slot row on the slot the group's algorithm chose, standing for one unit of
// room in the group (anchored on a slot, the tag saying what it is). The slot is
// not binding: the drop is chosen across the group again at release. It is
// taken by rank or by a committed robot (nodes.PaperSlotsInGroup offers it; the
// store's take re-checks under lock), which no other pending slot row is.
const GroupRoomTag = "groupRoom"

// acquire inserts a pending reservation for ref, the target column routed by
// kind in SQL. The bare ON CONFLICT DO NOTHING catches either per-kind partial
// unique index, the only unique constraints that can fire here, so zero rows is
// ErrReservationConflict; a new unique constraint must be handled deliberately.
//
// A bin claim asks the dig-exclusion question (DigExclusionSQL) in its own
// statement: a find-time filter cannot hold, since a dig can take the lane
// between the find and the claim.
// PIN: TestAcquire_RefusesABinInsideAForeignDugLane
// A dig lock and a foreign claim committing at once can still miss each other;
// reconciliation counts that state (listClaimsInsideForeignDugLanes).
func acquire(db RowExecer, orderID, laneOwner int64, ref Ref, reservedBy string, point bool) error {
	var ownerLive, named, dugByAnother bool
	var inserted int
	err := db.QueryRow(
		// Bins only (`$2 = 'bin'`); AcquireSlot says why a slot does not ask.
		`WITH dug AS (
		   SELECT EXISTS (
		     SELECT 1
		       FROM bins b
		       JOIN nodes n ON n.id = b.node_id
		       JOIN reservations dig_hold
		         ON dig_hold.resource_kind = 'mouth'
		        AND dig_hold.node_id = n.parent_id
		      WHERE $2 = 'bin' AND b.id = $3
		        AND `+ActiveStateSQL("dig_hold.")+`
		        AND dig_hold.mode = $6
		        AND `+DigExclusionSQL("dig_hold.order_id", 1, 7)+`
		   ) AS blocked
		 ),
		 live AS (SELECT `+OwnerLiveSQL(1)+` AS ok),
		 named AS (SELECT ($2 <> 'bin' OR `+NamedBinSQL(1, 3)+`) AS ok),
		 ins AS (
		   INSERT INTO reservations (order_id, resource_kind, bin_id, node_id, state, reserved_by, created_at)
		   SELECT $1, $2,
		     CASE WHEN $2 = 'bin' THEN $3::bigint END,
		     CASE WHEN $2 <> 'bin' THEN $3::bigint END,
		     'pending', $4, $5
		   FROM dug, live, named WHERE NOT dug.blocked AND live.ok AND named.ok
		   ON CONFLICT DO NOTHING
		   RETURNING 1
		 ),
		 touched AS (
		   UPDATE orders SET updated_at = $5
		    WHERE $8 AND $2 = 'bin' AND id = $1 AND EXISTS (SELECT 1 FROM ins)
		 ),
		 -- The plain order's cart row: the implied plan's lift at source_node
		 -- (step 0) and drop at delivery_node (step 1).
		 cart AS (
		   INSERT INTO order_bins (order_id, bin_id, pick_step, drop_step)
		   SELECT o.id, $3, 0, 1
		     FROM orders o WHERE $8 AND $2 = 'bin' AND o.id = $1 AND EXISTS (SELECT 1 FROM ins)
		   ON CONFLICT (order_id, pick_step) DO UPDATE
		      SET bin_id = EXCLUDED.bin_id, drop_step = EXCLUDED.drop_step
		 )
		 SELECT (SELECT ok FROM live), (SELECT ok FROM named), (SELECT blocked FROM dug), (SELECT count(*) FROM ins)`,
		orderID, string(ref.Kind), ref.ID, reservedBy, clock.Now().UTC(),
		string(ModeDig), laneOwner, point,
	).Scan(&ownerLive, &named, &dugByAnother, &inserted)
	if err != nil {
		return fmt.Errorf("reservations acquire: %w", err)
	}
	if !ownerLive {
		return ErrOwnerEnded
	}
	if !named {
		return ErrNotTheNamedBin
	}
	if dugByAnother {
		return ErrLaneDugByAnother
	}
	if inserted == 0 {
		// Another order holds an active row on this resource (its per-kind
		// index). The other refusals are reported above, and no other unique
		// constraint can fire here (acquire's doc).
		return ErrReservationConflict
	}
	return nil
}

// Confirm transitions the (orderID, binID) bin reservation from "pending" to
// "confirmed", recording that the physical bin claim succeeded. A no-op if the
// row is already confirmed (idempotent for retry safety).
//
// A bin row that is neither pending nor confirmed is gone (a dig's steal took
// it), and confirming nothing would leave a hard claim standing on no
// reservation: ErrReservationGone, and the caller's transaction rolls the claim
// back. The same statement; only the row count is read.
func Confirm(db Execer, orderID, binID int64) error {
	res, err := db.Exec(
		`UPDATE reservations SET state='confirmed'
		 WHERE order_id=$1 AND resource_kind=$2 AND state IN ('pending', 'confirmed')
		   AND bin_id=$3`,
		orderID, string(KindBin), binID,
	)
	if err != nil {
		return fmt.Errorf("reservations confirm: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("confirm bin %d for order %d: %w", binID, orderID, ErrReservationGone)
	}
	return nil
}

// ErrReservationGone is a confirm that found the order's row for the resource
// neither pending nor confirmed: taken by someone else before the confirm.
var ErrReservationGone = errors.New("reservation gone")

// ConfirmSlot is Confirm for a slot reservation (pending → confirmed on nodeID).
func ConfirmSlot(db Execer, orderID, nodeID int64) error {
	return confirm(db, orderID, SlotRef(nodeID))
}

// confirm flips ref's pending row to confirmed. resource_kind=$2 scopes the match
// to one kind, so COALESCE(bin_id, node_id)=$3 reads the correct target column
// (the other is NULL for that kind) — kind-agnostic, no branching.
func confirm(db Execer, orderID int64, ref Ref) error {
	_, err := db.Exec(
		`UPDATE reservations SET state='confirmed'
		 WHERE order_id=$1 AND resource_kind=$2 AND state='pending'
		   AND COALESCE(bin_id, node_id)=$3`,
		orderID, string(ref.Kind), ref.ID,
	)
	if err != nil {
		return fmt.Errorf("reservations confirm: %w", err)
	}
	return nil
}

// DemoteConfirmedByOrder flips every one of an order's confirmed bin and slot
// rows back to pending: the paper half of a fleet refusal. It lives beside
// confirm so a reservation's state should be spelled in this package only. Bin
// and slot only (BinAndSlotKindsSQL): a mouth row has no pending phase, an
// occupancy row is a measurement. The row is demoted, not deleted: the bin stays
// spoken for, the re-dispatch's confirm finds the pending row it requires, and
// nothing else takes the resource without outranking the order. Idempotent.
func DemoteConfirmedByOrder(db Execer, orderID int64) error {
	_, err := db.Exec(
		`UPDATE reservations SET state=$2
		 WHERE order_id=$1 AND state=$3
		   AND resource_kind IN (`+BinAndSlotKindsSQL()+`)`,
		orderID, string(StatePending), string(StateConfirmed))
	if err != nil {
		return fmt.Errorf("reservations demote-confirmed-by-order: %w", err)
	}
	return nil
}

// DemoteSlot is DemoteConfirmedByOrder for one slot: orderID's confirmed row on
// nodeID goes back to pending, its paper again. The release hand's give-back
// (store.DB.GiveBackReleaseDrop): a release that took the slot and whose tail
// never reached the fleet. Idempotent.
func DemoteSlot(db Execer, orderID, nodeID int64) error {
	_, err := db.Exec(
		`UPDATE reservations SET state=$3
		 WHERE order_id=$1 AND node_id=$2 AND resource_kind=$4 AND state=$5`,
		orderID, nodeID, string(StatePending), string(KindSlot), string(StateConfirmed))
	if err != nil {
		return fmt.Errorf("reservations demote-slot: %w", err)
	}
	return nil
}

// Release deletes the (orderID, binID) bin reservation, freeing the bin for future
// reservations. Safe to call even when no row exists (idempotent).
func Release(db Execer, orderID, binID int64) error {
	return release(db, orderID, BinRef(binID))
}

// ReleaseSlot is Release for a slot reservation (deletes the order's row on nodeID).
func ReleaseSlot(db Execer, orderID, nodeID int64) error {
	return release(db, orderID, SlotRef(nodeID))
}

// release deletes ref's row for the order. Same kind-scoped COALESCE match as confirm.
func release(db Execer, orderID int64, ref Ref) error {
	_, err := db.Exec(
		`DELETE FROM reservations
		 WHERE order_id=$1 AND resource_kind=$2 AND COALESCE(bin_id, node_id)=$3`,
		orderID, string(ref.Kind), ref.ID,
	)
	if err != nil {
		return fmt.Errorf("reservations release: %w", err)
	}
	return nil
}

// ReleaseOtherPendingSlots deletes orderID's PENDING slot rows on every node but
// keepNodeID: a dig leg that bound its destination gives back the parking it
// pencilled at birth and did not use (dispatch bindChosenDestination). A
// confirmed row is a slot the leg's hand acted on and is not touched.
func ReleaseOtherPendingSlots(db Execer, orderID, keepNodeID int64) error {
	_, err := db.Exec(`DELETE FROM reservations
		WHERE order_id=$1 AND resource_kind=$2 AND state=$3 AND node_id<>$4`,
		orderID, string(KindSlot), string(StatePending), keepNodeID)
	if err != nil {
		return fmt.Errorf("reservations release other pending slots: %w", err)
	}
	return nil
}

// ReleaseByOrder deletes all reservations for the given order, both pending
// and confirmed. Used by teardown paths (TerminalizeOrder) to ensure no holds
// outlive the order that owns them.
func ReleaseByOrder(db Execer, orderID int64) error {
	_, err := db.Exec(`DELETE FROM reservations WHERE order_id=$1`, orderID)
	if err != nil {
		return fmt.Errorf("reservations release-by-order: %w", err)
	}
	return nil
}

// ReleaseByBin deletes any reservation on binID, in whatever state. The bin
// placement on an arrival (store/internal/helpers) calls it in the transaction
// that clears bins.claimed_by, when the claim ended there, so a bin's
// reservation lives as long as its claim. uq_reservations_bin_active allows one
// active row per bin, so it deletes the delivering order's hold.
func ReleaseByBin(db Execer, binID int64) error {
	_, err := db.Exec(`DELETE FROM reservations WHERE bin_id=$1`, binID)
	if err != nil {
		return fmt.Errorf("reservations release-by-bin: %w", err)
	}
	return nil
}

// ReleaseByBinForOrder deletes orderID's reservation on binID, and no other
// order's. The scoped twin of ReleaseByBin, for a caller that is releasing ONE
// ORDER's hold rather than recording a delivery: the bin may have been released
// already and reserved by somebody else since, and a bin-keyed delete would take
// that reservation too.
func ReleaseByBinForOrder(db Execer, binID, orderID int64) error {
	_, err := db.Exec(`DELETE FROM reservations WHERE bin_id=$1 AND order_id=$2`, binID, orderID)
	if err != nil {
		return fmt.Errorf("reservations release-by-bin-for-order: %w", err)
	}
	return nil
}

// ReleaseByNode deletes any reservation on nodeID, the slot dual of ReleaseByBin.
// No product code calls it (shared/scripts/repolint/test-only-doors.txt).
func ReleaseByNode(db Execer, nodeID int64) error {
	_, err := db.Exec(`DELETE FROM reservations WHERE node_id=$1`, nodeID)
	if err != nil {
		return fmt.Errorf("reservations release-by-node: %w", err)
	}
	return nil
}

// ListByOrder returns every reservation orderID holds, every kind and state, in
// row order. The plan-time reconcile loads its own holds with this before
// deciding what to keep, release or acquire, which avoids the self-conflict on
// Acquire. Each row carries its Kind and one of BinID/NodeID (the other 0); a
// node row carries its node's name, read in the same statement
// (reservations_node_id_fkey keeps node_id naming a row).
func ListByOrder(db Queryer, orderID int64) ([]Reservation, error) {
	rows, err := db.Query(
		`SELECT r.resource_kind, r.bin_id, r.node_id, r.state, COALESCE(n.name, '')
		   FROM reservations r LEFT JOIN nodes n ON n.id = r.node_id
		  WHERE r.order_id=$1 ORDER BY r.id`,
		orderID,
	)
	if err != nil {
		return nil, fmt.Errorf("reservations list-by-order: %w", err)
	}
	defer rows.Close()
	var out []Reservation
	for rows.Next() {
		var r Reservation
		var binID, nodeID sql.NullInt64
		if err := rows.Scan(&r.Kind, &binID, &nodeID, &r.State, &r.NodeName); err != nil {
			return nil, fmt.Errorf("reservations list-by-order scan: %w", err)
		}
		r.BinID = binID.Int64   // 0 when NULL (slot/mouth rows)
		r.NodeID = nodeID.Int64 // 0 when NULL (bin rows)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReapOrphaned deletes reservation rows, in both states, whose owning order is
// terminal or no longer exists, and returns how many. It keys on the owner, never
// on the hold's age: an order in sourcing may wait days for its source.
// PIN: TestReapOrphaned_OwnerLiveness
// It backs up TerminalizeOrder, which releases an order's reservations in the
// transaction that ends it, so normally it finds nothing: it catches a crash
// between the status write and the release, or a raw status write. The
// missing-order arm cannot match while reservations_order_id_fkey holds and
// orders are not deleted. Its caller (engine reconciliation) logs an error and
// carries on.
func ReapOrphaned(db Execer) (int, error) {
	result, err := db.Exec(fmt.Sprintf(
		`DELETE FROM reservations
		 WHERE order_id IN (SELECT id FROM orders WHERE status IN (%s))
		    OR order_id NOT IN (SELECT id FROM orders)`,
		protocol.TerminalStatusSQLList()))
	if err != nil {
		return 0, fmt.Errorf("reservations reap-orphaned: %w", err)
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}
