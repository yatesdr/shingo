package fulfillment

import (
	"database/sql"
	"errors"
	"shingocore/store/reservations"
	"time"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/stationlog"
)

// fakeStore is an in-memory Store used by the fulfillment scanner unit tests. It
// models only the surface the scanner exercises before dispatch. Source finding
// is not modeled here: it is dispatch.SourceFinder's, which the scanner holds
// behind the BinFinder interface (tests inject a fakeFinder).
//
// Mirrors the material package's fakeStore pattern: map-backed reads, a call-log
// for mutations, per-method error toggles. If a new test needs behaviour the fake
// doesn't model, extend the struct rather than reaching past it.
type fakeStore struct {
	kanbanLevels map[int64][]nodes.KanbanLevel
	emptyInGroup map[int64]int
	// Per-node Allowed Bin Types: what each node declares, and what carrier the
	// asking order is placing. Both empty by default = the fence is inert.
	effBinTypes   map[int64][]*bins.BinType
	orderBinTypes map[int64]int64
	// Seed data.
	queued     []*orders.Order
	ordersByID map[int64]*orders.Order
	nodesByDot map[string]*nodes.Node
	inFlightAt map[string]int
	binsAtNode map[int64]int

	// Error toggles.
	errListQueued      error
	errGetOrder        error
	errCountInFlight   error
	errCountBinsByNode error
	errReserveBin      error // soft-acquire (ReserveForDispatch) failure
	errHoldsTrip       error

	// tripHold is the press every cart's trip waits for; nil, none.
	tripHold *stationlog.TripHold

	// getNodeByDotNameFn, when non-nil, replaces the default map lookup for
	// GetNodeByDotName — lets a test make specific names resolve or fail.
	getNodeByDotNameFn func(name string) (*nodes.Node, error)

	// onListQueuedOrders, when non-nil, is invoked on every ListAcquiringOrders
	// call before results are returned: the worker and sweep tests count or hold
	// a pass with it.
	onListQueuedOrders func()

	// Recorded mutations — every test asserts on these.
	reservedBins         [][2]int64 // (binID, orderID) — soft pending reservations (ReserveForDispatch)
	releasedReservations []int64    // orderIDs whose soft bin reservation was released
	clearedBinIDs        []int64    // orderIDs that FORGOT a stale held-bin pointer
	errListReservations  error      // inject to make the reservations read fail
	binIDUpdates         [][2]int64 // (orderID, binID)
	statusUpdates        []statusUpdate
	queueReasons         []queueReasonUpdate
	capacityExcludeIDs   []int64 // excludeID passed to each capacity-gate in-flight count
	tripsAsked           []int64 // the carts a press was asked of (HoldsTrip)
	childrenByParent     map[int64][]*nodes.Node
}

type queueReasonUpdate struct {
	OrderID int64
	Reason  string
	Code    string
	Cause   string
}

type statusUpdate struct {
	OrderID int64
	Status  string
	Detail  string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		ordersByID: map[int64]*orders.Order{},
		nodesByDot: map[string]*nodes.Node{},
		inFlightAt: map[string]int{},
		binsAtNode: map[int64]int{},
	}
}

// --- Store interface ---------------------------------------------

func (f *fakeStore) ListAcquiringOrders() ([]*orders.Order, error) {
	if f.onListQueuedOrders != nil {
		f.onListQueuedOrders()
	}
	if f.errListQueued != nil {
		return nil, f.errListQueued
	}
	return f.queued, nil
}

// OrderOwnsNoCargo: the fake has no child rows, so every order in it is an
// ordinary one. False is the honest answer for this fixture and it is also the
// value that preserves every existing guard's behaviour.
func (f *fakeStore) OrderOwnsNoCargo(int64) (bool, error) { return false, nil }

func (f *fakeStore) OverflowNameOf(string) string { return "" }

// PlannedPickStands: the fake keeps no bins, so no birth pick stands and every
// order picks.
func (f *fakeStore) PlannedPickStands(*domain.PlannedPick, domain.DigAsker) (*nodes.Node, error) {
	return nil, nil
}

func (f *fakeStore) GetOrderByUUID(uuid string) (*orders.Order, error) {
	for _, o := range f.ordersByID {
		if o.EdgeUUID == uuid {
			return o, nil
		}
	}
	return nil, errors.New("order not found")
}

// GetBin has no bin to read: an order whose cart cannot be read goes on to the
// hand, which asks again (waitsForItsLock).
func (f *fakeStore) GetBin(int64) (*bins.Bin, error) { return nil, errors.New("bin not found") }

// HoldsTrip records the cart asked of and answers tripHold, or errHoldsTrip.
func (f *fakeStore) HoldsTrip(bin int64, _ time.Duration) (*stationlog.TripHold, error) {
	f.tripsAsked = append(f.tripsAsked, bin)
	return f.tripHold, f.errHoldsTrip
}

func (f *fakeStore) GetOrder(id int64) (*orders.Order, error) {
	if f.errGetOrder != nil {
		return nil, f.errGetOrder
	}
	o, ok := f.ordersByID[id]
	if !ok {
		return nil, errors.New("order not found")
	}
	return o, nil
}

func (f *fakeStore) CountInFlightOrdersByDeliveryNodeExcluding(deliveryNode string, excludeID int64) (int, error) {
	// Record the excludeID so a test can assert the caller excludes itself
	// (passes order.ID, not 0). The fake doesn't model per-order in-flight, so
	// the count itself ignores excludeID — real *store.DB does the SQL exclusion
	// via WHERE id != $excludeID.
	f.capacityExcludeIDs = append(f.capacityExcludeIDs, excludeID)
	if f.errCountInFlight != nil {
		return 0, f.errCountInFlight
	}
	return f.inFlightAt[deliveryNode], nil
}

func (f *fakeStore) ListChildNodes(parentID int64) ([]*nodes.Node, error) {
	return f.childrenByParent[parentID], nil
}

// GetNodeByDotName mirrors the real store, including HOW it says "no such node":
// sql.ErrNoRows, because the real one bottoms out in row.Scan. That is not a
// detail — the capacity gate now tells a missing node (pass through, let dispatch
// produce the real error) from a failed read (fail closed), and it tells them
// apart with errors.Is(err, sql.ErrNoRows). A fake returning a generic error here
// makes every not-found look like a database failure, which is a green suite
// disagreeing with production about a decision that routes real orders.
func (f *fakeStore) GetNodeByDotName(name string) (*nodes.Node, error) {
	if f.getNodeByDotNameFn != nil {
		return f.getNodeByDotNameFn(name)
	}
	n, ok := f.nodesByDot[name]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return n, nil
}

func (f *fakeStore) CountBinsByNode(nodeID int64) (int, error) {
	if f.errCountBinsByNode != nil {
		return 0, f.errCountBinsByNode
	}
	return f.binsAtNode[nodeID], nil
}

// ReserveForDispatchAndPoint is the soft-acquire path: a pending reservation (no
// hard claimed_by) and the order's pointer to the bin. The plain path calls it
// once it has found a bin and secured the slot, before dispatch. Records to reservedBins and honors
// errReserveBin (inject ErrReservationConflict to simulate a lost race).
func (f *fakeStore) ReserveForDispatchAndPoint(binID, orderID int64) error {
	if f.errReserveBin != nil {
		return f.errReserveBin
	}
	f.reservedBins = append(f.reservedBins, [2]int64{binID, orderID})
	f.binIDUpdates = append(f.binIDUpdates, [2]int64{orderID, binID})
	return nil
}

// ReleaseReservation records a release of the order's soft bin reservation; no
// scanner path calls it.
func (f *fakeStore) ReleaseReservation(orderID, _ int64) error {
	f.releasedReservations = append(f.releasedReservations, orderID)
	return nil
}

// ForgetHeldCart records the order's id in clearedBinIDs: a forgotten held-bin
// pointer.
func (f *fakeStore) ForgetHeldCart(orderID int64) error {
	f.clearedBinIDs = append(f.clearedBinIDs, orderID)
	return nil
}

// ListReservationsByOrder answers the held-bin arm's "do I still hold this bin".
// Derived from the SAME reservedBins the soft-acquire path writes, so a fake that
// has reserved a bin reports holding it and one that has not does not — the
// alternative, a second field the tests must remember to set, is how a fixture
// starts disagreeing with itself.
func (f *fakeStore) ListReservationsByOrder(orderID int64) ([]reservations.Reservation, error) {
	if f.errListReservations != nil {
		return nil, f.errListReservations
	}
	var out []reservations.Reservation
	for _, rb := range f.reservedBins {
		if rb[1] == orderID {
			out = append(out, reservations.Reservation{
				Kind: reservations.KindBin, BinID: rb[0], State: reservations.StatePending,
			})
		}
	}
	return out, nil
}

// UpdateOrderStatus is not a Store method (the scanner transitions via
// Lifecycle); it's kept for the stubLifecycle test shim, which writes
// transitions through to statusUpdates.
func (f *fakeStore) UpdateOrderStatus(id int64, status, detail string) error {
	f.statusUpdates = append(f.statusUpdates, statusUpdate{
		OrderID: id, Status: status, Detail: detail,
	})
	return nil
}

func (f *fakeStore) SetOrderQueueDetail(id int64, reason string, code protocol.QueueCode, cause string) error {
	f.queueReasons = append(f.queueReasons, queueReasonUpdate{OrderID: id, Reason: reason, Code: string(code), Cause: cause})
	return nil
}

// ── The kanban level ─────────────────────────────────────────────
//
// Both default to "no level declared", so the level gate is a no-op for every
// group here and every case keeps its behaviour.

func (f *fakeStore) ListKanbanLevels(groupNodeID int64) ([]nodes.KanbanLevel, error) {
	return f.kanbanLevels[groupNodeID], nil
}

func (f *fakeStore) CountEmptyBinsOfTypeInGroup(binTypeCode string, groupNodeID int64, _ domain.Height) (int, error) {
	return f.emptyInGroup[groupNodeID], nil
}

// ── The per-node Allowed Bin Types fence ────────────────────────────────────
//
// "Nothing declared, carrier unknown" by default, so the fence is inert and every
// scanner case keeps its behaviour.

func (f *fakeStore) GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error) {
	return f.effBinTypes[nodeID], nil
}

// BinTypeBareOf: every type is a real one here.
func (f *fakeStore) BinTypeBareOf(int64) (*int64, error) { return nil, nil }

func (f *fakeStore) BinTypeForOrder(orderID int64, group string) (*int64, protocol.CarrierState, error) {
	if id, ok := f.orderBinTypes[orderID]; ok {
		return &id, "", nil
	}
	return nil, "", nil
}

// TopsAndBottomsWant: no group here keeps a tops & bottoms row.
func (f *fakeStore) TopsAndBottomsWant(int64, int64) (int, bool, error) { return 0, false, nil }
