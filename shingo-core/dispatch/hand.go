package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// Acquiring is one act in one transaction: an order about to go to the fleet
// takes everything it will hold hard (its destination slot, its bins, its lane
// mouths, the occupancy of the lanes it enters first, and its ask) together, or
// none of it, so a refusal never leaves an order waiting on hard holds; it
// keeps its soft reservations, taken before the hand, and parks under the
// failing leg's cause (PIN: TestConfirmPartialFailureConverges). An ended order
// or a gone named bin is not a wait: reservations.ErrOwnerEnded or
// ErrNotTheNamedBin comes back as itself and the caller stops or skips. The
// decisions (which slot, bins and lanes, and the admission verdict) are
// settled before a hand is built; a hand only makes them hard.

// Hand is what one order takes hard at dispatch.
type Hand struct {
	Slots []HandSlot
	Bins  []HandBin
	Lanes []laneHold
	// DropGroup is a plain group drop's group (plainGroupDrop): its slot is not in
	// Slots, it stays paper until the release takes it, and the plan's drop is
	// stamped with the group so the release asks the group. "" for every other
	// order.
	DropGroup string
	// AfterCommit runs once the hand has committed — audit lines that must not
	// claim a hold the rollback took back.
	AfterCommit []func()
	// reads is the read of its plan's nodes a complex attempt built this hand
	// over (attemptNodes), for the commit's walks over the same plan: the splice,
	// the nodes the create enters and the seam assertion. nil for every other
	// hand, which those walks read from the store (nodeReads). Dropped with the
	// hand; nothing takes a hold from it.
	reads nodeReads
}

// nodeReads is what the commit's walks read a node through: the attempt's read
// the hand was built over, else the store.
func (h Hand) nodeReads(db nodeReads) nodeReads {
	if h.reads != nil {
		return h.reads
	}
	return db
}

// HandSlot is one storage slot to hard-claim. TakenFirst is the bins at the
// node this order's own earlier pickups take before it drops there (see
// store.ConfirmSlotClaim); nil for every plain dropoff. Partner and PartnerTaken
// are a drop the vacated-slot rule admitted on the partner's lift (the step's
// partner stamp): the claim credits that bin only while the partner still holds
// it (store.ConfirmSlotClaimWithPartner). Partner 0 is a plain slot.
type HandSlot struct {
	Node         *nodes.Node
	TakenFirst   []int64
	Partner      int64
	PartnerTaken []int64
}

// HandBin is one soft-held bin to hard-claim. RemainingUOP is the operator's
// release-correction count, as ConfirmClaim takes it (nil = a plain claim).
//
// DigLeg marks a dig leg's bin, which has no pending row behind it: a leg is issued
// holding nothing and its blocker is the dig's because the parent holds the lane
// (store.OpenCompoundTx). It is claimed by store.ClaimCompoundLegBinTx,
// the compound's sibling-scoped claim, and its refusal is a blocker wait.
type HandBin struct {
	BinID        int64
	RemainingUOP *int
	DigLeg       bool
}

// HandLeg names the part of a hand that refused.
type HandLeg string

const (
	HandLegSlot HandLeg = "slot"
	HandLegBin  HandLeg = "bin"
	HandLegLane HandLeg = "lane"
)

// HandRefusal is a hand that could not be taken. Nothing of it is held: the
// transaction rolled back. It is a WAIT, never a failure — the caller parks the
// order under Code/Cause and the next pass asks again.
type HandRefusal struct {
	OrderID int64
	Leg     HandLeg
	Code    protocol.QueueCode
	Cause   QueueCause
	Lane    string // the contended lane's name, for a lane refusal
	Err     error
}

func (r *HandRefusal) Error() string {
	return fmt.Sprintf("order %d: hand refused at the %s leg (%s): %v", r.OrderID, r.Leg, r.Cause, r.Err)
}

func (r *HandRefusal) Unwrap() error { return r.Err }

// AsHandRefusal reports whether err is a hand refusal, and returns it.
func AsHandRefusal(err error) (*HandRefusal, bool) {
	var r *HandRefusal
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// ParkParams is the QueueParams a refusal parks under, filled from the order.
// A lane conflict is another order's hold on the lane (laneRefusal), so its
// wait says the lane is in use.
// PIN: TestHandRefusal_ALaneConflictSaysTheLaneIsInUse
func (r *HandRefusal) ParkParams(order *orders.Order) QueueParams {
	if r.Leg == HandLegLane && r.Cause != CauseLaneAcquireError {
		return QueueParams{Lane: r.Lane, LaneInUse: true}
	}
	if r.Code == protocol.QueueWaitingForSlot {
		return QueueParams{Destination: order.DeliveryNode}
	}
	return QueueParams{Payload: order.PayloadCode}
}

// heldHand is the three Dispatcher verbs HandHeld takes in sequence. The scanner
// passes its narrow Dispatcher, the carried-bin recovery the Dispatcher itself.
type heldHand interface {
	ReserveStorageDropoff(order *orders.Order) StorageDropoff
	AdmitLanesForOrder(order *orders.Order, sourceNode, destNode *nodes.Node, kind EntryKind) (bool, QueueCause, string, error)
	DispatchHand(order *orders.Order, binID int64, sourceNode, destNode *nodes.Node) (string, error)
}

// HeldHand is how far HandHeld got, leg by leg. Each caller disposes of it its
// own way: fulfillment's dispatchHeldBin parks, the carried-bin recovery ends
// its order with the engineer's sentence.
type HeldHand struct {
	// Dropoff is the destination as ReserveStorageDropoff secured and settled
	// it. When it is Refused, nothing after it ran.
	Dropoff StorageDropoff
	// Lanes is the lane admission's error: the lanes could not be read, and the
	// hand was not asked.
	Lanes error
	// Vendor is the fleet's id for the order, once the hand is taken and the
	// fleet has accepted it.
	Vendor string
}

// Unread is the error of a hand that a failed read or write of Core's own stopped,
// at whichever leg, before the fleet was asked; nil for every other answer. err is
// HandHeld's.
func (h HeldHand) Unread(err error) error {
	r, refused := AsHandRefusal(err)
	switch {
	case h.Dropoff.Cause.Unread():
		return h.Dropoff.Err
	case h.Lanes != nil:
		return h.Lanes
	case IsStatusWriteFailed(err), refused && r.Cause.Unread():
		return err
	}
	return nil
}

// HandHeld hands a plain order that already holds its bin (its row), in
// the one sequence both such doors use: secure and settle the destination slot
// (ReserveStorageDropoff, owner-idempotent: a slot the order reserved earlier
// passes through, a lost or filled one refuses and the order keeps its bin);
// ask the lanes (AdmitLanesForOrder, EntryHeldBin: no finder ran, so there is
// no reachability answer to skip on; a lane buried after the hold was taken is
// the gate's to serve at the mark); then the hand: slot, bin, lane mouths,
// occupancy and status in one transaction, and the fleet (DispatchHand). It
// stops at the first leg that refuses; the error is DispatchHand's.
func HandHeld(d heldHand, order *orders.Order, binID int64, sourceNode *nodes.Node) (HeldHand, error) {
	h := HeldHand{Dropoff: d.ReserveStorageDropoff(order)}
	if h.Dropoff.Refused() {
		return h, nil
	}
	if _, _, _, err := d.AdmitLanesForOrder(order, sourceNode, h.Dropoff.Node, EntryHeldBin); err != nil {
		h.Lanes = err
		return h, nil
	}
	var err error
	h.Vendor, err = d.DispatchHand(order, binID, sourceNode, h.Dropoff.Node)
	return h, err
}

// acquireHand takes the hand, the occupancy of every lane `entering` lies in,
// and the order's ask (the vendor order id it is about to ask the fleet for), in
// one transaction. The order keeps its status: `dispatched` is the fleet's yes
// (LifecycleService.Dispatch).
//
// Returns:
//   - nil: everything is held and the ask is open (in memory too);
//   - *HandRefusal: a leg refused; nothing is held;
//   - reservations.ErrOwnerEnded or ErrNotTheNamedBin (wrapped): the order ended,
//     or the one bin it names has left its source; nothing is held; not a wait;
//   - ConcurrentTransition: the order moved under us, or another caller is
//     asking for it; nothing is held; yield;
//   - *StatusWriteFailed: a database fault; nothing is held, and the fleet was
//     not asked. PIN: TestHand_ADatabaseFaultIsNotTheFleetsRefusal
func (d *Dispatcher) acquireHand(order *orders.Order, h Hand, entering []*nodes.Node, ask string) error {
	_, err := d.acquireHands([]handTake{{order: order, hand: h, entering: entering, ask: ask}})
	return err
}

// handTake is one order's part of a hand transaction: its hand, the nodes its
// first segment enters (their lanes' occupancy), and the vendor order id it is
// about to ask the fleet for (its ask, orders.TakeAskTx).
type handTake struct {
	order    *orders.Order
	hand     Hand
	entering []*nodes.Node
	ask      string
}

// acquireHands takes several orders' hands in one transaction, in the order
// given, and returns -1 and nil, or the index of the take that refused and its
// error (acquireHand's returns, for that order): a pair's legs are held
// together or not at all. The lock order: every lane any take holds is
// advisory-locked first, sorted by id, before any order row, as
// store.OpenCompoundTx locks a dig's lanes before its parent's row; then each
// take's ask CAS (its first row lock), slots before bins (docs/reservations.md,
// "Slots before bins"), lane mouths, occupancy. Each take's later statements
// test only its own row (OwnerLiveSQL), and the partner cascade runs after a
// terminalize commits.
func (d *Dispatcher) acquireHands(takes []handTake) (int, error) {
	// The lanes each take enters, before the transaction opens: a read past an
	// open one waits for a second connection.
	// PIN: TestHand_ReadsNothingPastItsTransaction
	inside := make([][]int64, len(takes))
	for i, t := range takes {
		var err error
		if inside[i], err = d.lanesFor(t.entering...); err != nil {
			return i, &StatusWriteFailed{OrderID: t.order.ID, Err: err}
		}
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, &StatusWriteFailed{OrderID: takes[0].order.ID, Err: fmt.Errorf("begin the hand: %w", err)}
	}
	defer tx.Rollback() // no-op once committed

	// The lanes' advisory locks go before any order row (acquireHands' lock
	// order); the lane step below does not take them again.
	var laneIDs []int64
	lockFor := -1
	for i, t := range takes {
		if len(t.hand.Lanes) > 0 {
			laneIDs = append(laneIDs, handLaneIDs(t.hand.Lanes)...)
			if lockFor < 0 {
				lockFor = i
			}
		}
	}
	if len(laneIDs) > 0 {
		if err := reservations.LockLanesTx(tx, laneIDs...); err != nil {
			return lockFor, legStopped(takes[lockFor].order.ID, HandLegLane, CauseLaneAcquireError, err)
		}
	}
	finishes := make([]func(), 0, len(takes))
	for i, t := range takes {
		finish, err := d.takeHandTx(tx, t, inside[i])
		if err != nil {
			return i, err
		}
		finishes = append(finishes, finish)
	}
	if err := tx.Commit(); err != nil {
		return 0, &StatusWriteFailed{OrderID: takes[0].order.ID, Err: fmt.Errorf("commit the hand: %w", err)}
	}
	for _, finish := range finishes {
		finish()
	}
	for _, t := range takes {
		for _, f := range t.hand.AfterCommit {
			f()
		}
	}
	return -1, nil
}

// takeHandTx is one take on the hand's transaction, after its lanes' advisory
// locks: the ask's compare-and-swap, the stations of its counted bins, slots,
// bins, lane mouths, the occupancy of inside, the lanes it enters. It returns
// what to do to the order in hand after the commit.
func (d *Dispatcher) takeHandTx(tx *sql.Tx, t handTake, inside []int64) (func(), error) {
	order := t.order
	if t.ask == "" {
		return nil, &StatusWriteFailed{OrderID: order.ID, Err: errors.New("the hand names no vendor order id to ask for")}
	}
	if !protocol.IsValidTransition(order.Status, StatusDispatched) {
		return nil, &StatusWriteFailed{OrderID: order.ID, Err: IllegalTransition{From: order.Status, To: StatusDispatched}}
	}
	// The ask's compare-and-swap is the first row lock, so of two dispatchers
	// reaching one order (a hand door, and a scanner pass's held-bin arm) the
	// loser gets ConcurrentTransition and yields, writing nothing, rather than
	// meeting the winner's bin claim and parking a dispatched order.
	// PIN: TestCreateWindow_StaleMovesAndARivalHandLose
	asked, err := d.db.TakeOrderAskTx(tx, order.ID, order.Status, t.ask)
	if err != nil {
		return nil, &StatusWriteFailed{OrderID: order.ID, Err: fmt.Errorf("open the ask %s: %w", t.ask, err)}
	}
	if !asked {
		cerr := ConcurrentTransition{OrderID: order.ID, Expected: order.Status, To: StatusDispatched}
		log.Printf("dispatch: order %d moved under us, or another caller is asking for it, before the fleet "+
			"order was created — NOT dispatching (another caller owns it now): %v", order.ID, cerr)
		return nil, cerr
	}
	// A bin claimed with a count declares it, at the order's count row or at
	// Core (ConfirmClaimAtLogRowTx), so its stations are locked before any bins
	// row, the house order (audit.LockAnchorsTx). A complex hand carries no
	// count (handFromComplexPlan): a pair's second take locks none after its
	// first's.
	// PIN: TestDeclaration_AHandWaitsForTheStationBeforeItHoldsTheCart
	var counted []int64
	for _, b := range t.hand.Bins {
		if !b.DigLeg && b.RemainingUOP != nil {
			counted = append(counted, b.BinID)
		}
	}
	if err := audit.LockAnchorsTx(tx, counted...); err != nil {
		return nil, &StatusWriteFailed{OrderID: order.ID, Err: err}
	}
	for _, s := range t.hand.Slots {
		if err := store.ConfirmSlotClaimWithPartnerTx(tx, s.Node.ID, order.ID, s.TakenFirst, s.Partner, s.PartnerTaken); err != nil {
			return nil, legStopped(order.ID, HandLegSlot, CauseClaimFailed, fmt.Errorf("confirm slot %s for order %d: %w", s.Node.Name, order.ID, err))
		}
	}
	for _, b := range t.hand.Bins {
		if b.DigLeg {
			var parentID int64
			if order.ParentOrderID != nil {
				parentID = *order.ParentOrderID
			}
			if err := store.ClaimCompoundLegBinTx(tx, b.BinID, order.ID, parentID); err != nil {
				var blocked *store.BlockerClaimedError
				if errors.As(err, &blocked) {
					return nil, &HandRefusal{OrderID: order.ID, Leg: HandLegBin, Code: protocol.QueueStorageRearranging,
						Cause: digBlockerCause(err), Err: err}
				}
				return nil, &StatusWriteFailed{OrderID: order.ID, Err: err}
			}
			continue
		}
		if err := d.binManifest.ConfirmClaimAtLogRowTx(tx, b.BinID, order.ID, b.RemainingUOP, countRowOf(order)); err != nil {
			return nil, legStopped(order.ID, HandLegBin, CauseClaimFailed, fmt.Errorf("confirm bin %d for order %d: %w", b.BinID, order.ID, err))
		}
	}
	if len(t.hand.Lanes) > 0 {
		conflict, lerr := d.acquireLanesTx(tx, order, t.hand.Lanes)
		if lerr != nil {
			return nil, legStopped(order.ID, HandLegLane, CauseLaneAcquireError, fmt.Errorf("lanes for order %d: %w", order.ID, lerr))
		}
		if conflict {
			// Named after the rollback, so the refusal describes the lane as it
			// stands without this order's half-taken rows in it (laneRefusal).
			_ = tx.Rollback()
			cause, lane := d.laneRefusal(order.ID, t.hand.Lanes)
			return nil, &HandRefusal{OrderID: order.ID, Leg: HandLegLane, Code: protocol.QueueStorageRearranging,
				Cause: cause, Lane: lane, Err: reservations.ErrReservationConflict}
		}
	}
	for _, laneID := range inside {
		if _, err := reservations.AcquireOccupancy(tx, order.ID, laneID); err != nil {
			return nil, &StatusWriteFailed{OrderID: order.ID, Err: fmt.Errorf("take occupancy of lane %d: %w", laneID, err)}
		}
	}
	return func() { order.AskedVendorOrderID = t.ask }, nil
}

// legStopped is the hand's answer to a leg whose statement answered err: the
// database's fault, an order that is over (NotAWait), or the leg's refusal.
func legStopped(orderID int64, leg HandLeg, cause QueueCause, err error) error {
	switch {
	case databaseFault(err):
		return &StatusWriteFailed{OrderID: orderID, Err: err}
	case NotAWait(err):
		return fmt.Errorf("hand: %w", err)
	}
	return &HandRefusal{OrderID: orderID, Leg: leg, Code: protocol.QueueWaitingForMaterial, Cause: cause, Err: err}
}

// countRowOf is the row of the order's station's log its count stands at
// (RemainingUOPLogEra and LogID, kept from the request at intake), nil for
// none: no count, or a request that named no row (an older Edge's, or a door
// other than the Material page's). takeHandTx claims with it
// (service.BinManifestService.ConfirmClaimAtLogRowTx).
// PIN: TestCountRow_TheRequestsRowUnderItsStation
// PIN: TestMaterialMove_ALogStationsCountIsClaimedAtItsRow
func countRowOf(order *orders.Order) *audit.LogAnchor {
	if order.RemainingUOP == nil || (order.RemainingUOPLogEra == 0 && order.RemainingUOPLogID == 0) {
		return nil
	}
	return &audit.LogAnchor{Station: order.StationUID, Era: order.RemainingUOPLogEra, ID: order.RemainingUOPLogID}
}

// StatusWriteFailed is an order not sent because the database failed before the
// fleet's ask: a write of its plan or its carts (planNotWritten), a statement of
// its hand, a read of the lanes it enters; or because its ask could not be opened
// (no vendor order id, a status that may not go to dispatched). Nothing was taken
// and the fleet was never asked: it is not a fleet refusal, and a caller that took
// anything before the hand releases it — the rule is "release on every failure
// except a lost CAS" (commitToFleet).
type StatusWriteFailed struct {
	OrderID int64
	Err     error
}

func (e *StatusWriteFailed) Error() string {
	return fmt.Sprintf("order %d not sent, Core failed before the fleet's ask: %v", e.OrderID, e.Err)
}

func (e *StatusWriteFailed) Unwrap() error { return e.Err }

// planNotWritten is err, the failed write of the plan or the carts a create is
// built from, as the refusal it is: the database's (StatusWriteFailed), or the
// door's own when the plan changed since the pass read it, which every caller
// yields to (MovedUnderThePass).
// PIN: TestPlanWrite_AFailureIsNotAFleetRefusal (engine)
func planNotWritten(orderID int64, err error) error {
	if errors.Is(err, orders.ErrPlanChangeRefused) {
		return err
	}
	return &StatusWriteFailed{OrderID: orderID, Err: err}
}

// NotAWait reports a hand refused because the order has ended or the bin it names
// has gone: the hand returns it as itself, not as a HandRefusal (see the header).
// Like a refusal it held nothing; unlike one, the order is not parked to wait.
func NotAWait(err error) bool {
	return errors.Is(err, reservations.ErrOwnerEnded) || errors.Is(err, reservations.ErrNotTheNamedBin)
}

// handLaneIDs is every lane the hand holds, in any mode: the locks the hand
// takes before its order row. LockLanesTx sorts them and drops duplicates.
func handLaneIDs(holds []laneHold) []int64 {
	ids := make([]int64, 0, len(holds))
	for _, h := range holds {
		ids = append(ids, h.laneID)
	}
	return ids
}

// acquireLanesTx is acquireOrderLanes on the hand's transaction, for lanes whose
// advisory locks the hand already holds (handLaneIDs, taken first). A conflict is
// reported, not released: the caller's rollback releases every lane this call
// took, where acquireOrderLanes releases them itself.
func (d *Dispatcher) acquireLanesTx(tx *sql.Tx, order *orders.Order, holds []laneHold) (conflict bool, err error) {
	byMode := map[reservations.Mode][]int64{}
	var modes []reservations.Mode
	for _, h := range holds {
		if _, ok := byMode[h.mode]; !ok {
			modes = append(modes, h.mode)
		}
		byMode[h.mode] = append(byMode[h.mode], h.laneID)
	}
	asker := digAskerFor(order)
	for _, mode := range modes {
		// No staged set, as in acquireOrderLanes: the order's own hold is the
		// shared outbound row, which a holder at the spot shares.
		// PIN: TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd
		lanes := byMode[mode]
		if aErr := reservations.AdmitLockedLanesTx(tx, order.ID, mode, asker, nil, laneGateReservedBy, lanes...); aErr != nil {
			if errors.Is(aErr, reservations.ErrReservationConflict) {
				return true, nil
			}
			return false, aErr
		}
	}
	return false, nil
}
