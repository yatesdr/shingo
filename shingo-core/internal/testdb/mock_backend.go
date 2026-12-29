package testdb

import (
	"fmt"
	"sync"

	"shingocore/fleet"
)

// MockBackend is a configurable mock implementation of fleet.Backend.
// Use NewFailingBackend() for tests that expect fleet errors, or
// NewSuccessBackend() for tests that need successful fleet operations.
type MockBackend struct {
	fail        bool
	orders      map[string]fleet.TransportOrderResult
	createReqs  []fleet.CreateOrderRequest
	cancelled   []string
	onCreate    func()
	onRelease   func()
	releaseErr  error
	releaseReqs []ReleaseCall
	// held is every block each vendor order holds, as a fleet's order detail
	// lists them: the create's, each release's, and any a test seeded. A
	// release naming one of them is refused through fleet.RefuseHeld. heldMu
	// guards it: two releases of one order can reach the mock at once.
	heldMu sync.Mutex
	held   map[string][]fleet.HeldBlock
	// takeThenFail makes ReleaseOrder take the blocks (hold and record them)
	// and then return it: a fleet call that errored after the fleet took the
	// segment, a timeout's shape. heldReadErr makes HeldBlocks fail. takeFirst
	// and takeFirstErr: SetTakeFirstThenFail.
	takeThenFail error
	heldReadErr  error
	takeFirst    int
	takeFirstErr error
	// turns and vehicles are the table turner (fleet.TableTurner): every
	// TurnTable call, and the robot OrderVehicle names per vendor order.
	turns    []TurnCall
	vehicles map[string]string
	// armed is every ExpectNextWait call (fleet.NextWaitArmer), as
	// "vendorOrderID/lastBlockID".
	armed []string
}

// TurnCall is one TurnTable the mock took.
type TurnCall struct {
	Vehicle string
	Rad     float64
}

var (
	_ fleet.TableTurner   = (*MockBackend)(nil)
	_ fleet.SegmentReader = (*MockBackend)(nil)
	_ fleet.NextWaitArmer = (*MockBackend)(nil)
)

// ExpectNextWait records the arm (fleet.NextWaitArmer).
func (m *MockBackend) ExpectNextWait(vendorOrderID, lastBlockID string) {
	m.armed = append(m.armed, vendorOrderID+"/"+lastBlockID)
}

// Armed returns the ExpectNextWait calls the mock took, in call order, as
// "vendorOrderID/lastBlockID".
func (m *MockBackend) Armed() []string { return append([]string(nil), m.armed...) }

// SeedHeldBlocks adds blocks the fleet already holds for a vendor order, as if
// an earlier append had landed: a test standing in for a segment the fleet took
// while Core's record of it was lost.
func (m *MockBackend) SeedHeldBlocks(vendorOrderID string, blocks ...fleet.OrderBlock) {
	m.hold(vendorOrderID, blocks)
}

// SetTakeThenFail makes every ReleaseOrder take the segment (it is held and
// recorded, and SetOnRelease's hook runs) and then return err: the fleet call
// that errored after the fleet took the blocks. nil turns it off.
func (m *MockBackend) SetTakeThenFail(err error) { m.takeThenFail = err }

// SetTakeFirstThenFail makes every ReleaseOrder hold only the segment's first n
// blocks, record the call and return err: a call that timed out while the
// fleet was still applying the segment (n = 0: none of it yet). The test seeds
// the rest (SeedHeldBlocks) when the fleet catches up. A nil err turns it off.
func (m *MockBackend) SetTakeFirstThenFail(n int, err error) { m.takeFirst, m.takeFirstErr = n, err }

// SetHeldReadError makes HeldBlocks fail with err: a fleet read that does not
// answer. nil answers again.
func (m *MockBackend) SetHeldReadError(err error) { m.heldReadErr = err }

// HeldBlocks is fleet.SegmentReader: every block the vendor order holds.
func (m *MockBackend) HeldBlocks(vendorOrderID string) ([]fleet.HeldBlock, error) {
	if m.heldReadErr != nil {
		return nil, m.heldReadErr
	}
	if m.fail {
		return nil, fmt.Errorf("mock: not connected")
	}
	m.heldMu.Lock()
	defer m.heldMu.Unlock()
	return append([]fleet.HeldBlock(nil), m.held[vendorOrderID]...), nil
}

// takeUnlessHeld refuses a segment the order holds any of, else holds its first
// n blocks: one step under heldMu, so two releases of one segment cannot both
// take it.
func (m *MockBackend) takeUnlessHeld(vendorOrderID string, blocks []fleet.OrderBlock, n int) error {
	m.heldMu.Lock()
	defer m.heldMu.Unlock()
	if err := fleet.RefuseHeld(vendorOrderID, m.held[vendorOrderID], blocks); err != nil {
		return err
	}
	m.holdLocked(vendorOrderID, blocks[:n])
	return nil
}

func (m *MockBackend) hold(vendorOrderID string, blocks []fleet.OrderBlock) {
	m.heldMu.Lock()
	defer m.heldMu.Unlock()
	m.holdLocked(vendorOrderID, blocks)
}

func (m *MockBackend) holdLocked(vendorOrderID string, blocks []fleet.OrderBlock) {
	if m.held == nil {
		m.held = map[string][]fleet.HeldBlock{}
	}
	for _, b := range blocks {
		m.held[vendorOrderID] = append(m.held[vendorOrderID], fleet.HeldBlock{ID: b.BlockID, Location: b.Location, BinTask: b.BinTask})
	}
}

// SetOrderVehicle names the robot OrderVehicle answers for a vendor order.
func (m *MockBackend) SetOrderVehicle(vendorOrderID, vehicle string) {
	if m.vehicles == nil {
		m.vehicles = map[string]string{}
	}
	m.vehicles[vendorOrderID] = vehicle
}

// OrderVehicle is fleet.TableTurner's vehicle read: the robot SetOrderVehicle
// named, else "".
func (m *MockBackend) OrderVehicle(vendorOrderID string) (string, error) {
	if m.fail {
		return "", fmt.Errorf("mock: not connected")
	}
	return m.vehicles[vendorOrderID], nil
}

// TurnTable records the turn; it refuses while the mock fails.
func (m *MockBackend) TurnTable(vehicleID string, rad float64) error {
	m.turns = append(m.turns, TurnCall{Vehicle: vehicleID, Rad: rad})
	if m.fail {
		return fmt.Errorf("mock: not connected")
	}
	return nil
}

// TurnCalls returns the TurnTable calls the mock took, in call order.
func (m *MockBackend) TurnCalls() []TurnCall { return m.turns }

// ReleaseCall is one captured append against a live (unsealed) order — the
// /addBlocks half of the staged lifecycle. Complete records whether the append
// SEALED the order.
type ReleaseCall struct {
	VendorOrderID string
	Blocks        []fleet.OrderBlock
	Complete      bool
}

// CancelRequests returns the vendor order ids passed to CancelOrder, in call
// order. Needed to assert the orphan-mission guard actually cancels the fleet
// order it just created when the status write is refused
// (Dispatcher.handoverToFleet, cancelEndedAsk in dispatch/fleet_handover.go).
func (m *MockBackend) CancelRequests() []string { return m.cancelled }

// SetFail flips the backend between refusing and accepting, mid-test.
//
// NewFailingBackend / NewSuccessBackend fix the answer at construction, which is
// enough for a test that asserts a refusal. It is not enough for one that
// asserts RECOVERY from a refusal — "the fleet was busy and then it was not" is
// a sequence, and a backend that can only hold one answer can only prove half of
// it. A refusal test that stops at the refusal stays green while the demand is
// dead.
func (m *MockBackend) SetFail(fail bool) { m.fail = fail }

// SetOnCreate installs a hook that runs INSIDE CreateOrder, after the request
// is recorded and before it returns. The fleet call is where real time passes
// in a dispatch, so it is the only faithful place to inject a concurrent
// mutation — e.g. an operator cancel landing while the robot is being
// committed. Tests for the post-create orphan guard need exactly that window:
// the pre-dispatch status re-read must still see a live order, and the status
// write afterwards must not.
func (m *MockBackend) SetOnCreate(fn func()) { m.onCreate = fn }

// SetOnRelease installs a hook run inside ReleaseOrder after the append is
// recorded: a write that lands while the fleet holds the segment and before
// Core's own write after it.
func (m *MockBackend) SetOnRelease(fn func()) { m.onRelease = fn }

// SetReleaseError makes ReleaseOrder refuse every append with err, recording
// nothing: a fleet that answered (pass a fleet.VendorError), where SetFail is
// one that did not. nil accepts again. A release naming a block id the order
// already holds is refused on its own, through fleet.RefuseHeld, also
// recording nothing. PIN: TestMockBackend_ARepeatedBlockIDIsRefused
func (m *MockBackend) SetReleaseError(err error) { m.releaseErr = err }

// CreateRequests returns the CreateOrderRequests seen by CreateOrder, in call
// order. This is the unified capture (the single create primitive) and the one
// differential tests should assert on — it preserves the Complete value that
// distinguishes the no-wait (Complete=true) and staged (Complete=false) lifecycles.
func (m *MockBackend) CreateRequests() []fleet.CreateOrderRequest { return m.createReqs }

// ReleaseCalls returns the appends seen by ReleaseOrder, in call order. The
// create/append PAIR is what a staged lifecycle has to be asserted on: a lane-gate
// order that created unsealed but never appended is a robot dwelling forever, and
// only this capture can tell that apart from one whose tail went out.
func (m *MockBackend) ReleaseCalls() []ReleaseCall { return m.releaseReqs }

// NewFailingBackend returns a MockBackend where all operations return errors.
//
// It allocates the same recording map the success constructor does, so SetFail
// can turn it into a working backend mid-test: CreateOrder's success arm writes
// to `orders`, and a nil map panics on write.
func NewFailingBackend() *MockBackend {
	return &MockBackend{fail: true, orders: make(map[string]fleet.TransportOrderResult)}
}

// NewSuccessBackend returns a MockBackend where all operations succeed
// and record created orders in the internal map.
func NewSuccessBackend() *MockBackend {
	return &MockBackend{orders: make(map[string]fleet.TransportOrderResult)}
}

// Orders returns a copy of the orders created via CreateOrder.
func (m *MockBackend) Orders() map[string]fleet.TransportOrderResult {
	out := make(map[string]fleet.TransportOrderResult, len(m.orders))
	for k, v := range m.orders {
		out[k] = v
	}
	return out
}

func (m *MockBackend) CreateOrder(req fleet.CreateOrderRequest) (fleet.TransportOrderResult, error) {
	if m.fail {
		return fleet.TransportOrderResult{}, fmt.Errorf("mock: not connected")
	}
	result := fleet.TransportOrderResult{VendorOrderID: req.OrderID}
	m.orders[req.OrderID] = result
	m.createReqs = append(m.createReqs, req)
	m.hold(req.OrderID, req.Blocks)
	if m.onCreate != nil {
		m.onCreate()
	}
	return result, nil
}

func (m *MockBackend) CancelOrder(vendorOrderID string) error {
	m.cancelled = append(m.cancelled, vendorOrderID)
	if m.fail {
		return fmt.Errorf("mock: not connected")
	}
	return nil
}

func (m *MockBackend) SetOrderPriority(vendorOrderID string, priority int) error {
	if m.fail {
		return fmt.Errorf("mock: not connected")
	}
	return nil
}

func (m *MockBackend) Ping() error {
	if m.fail {
		return fmt.Errorf("mock: not connected")
	}
	return nil
}

func (m *MockBackend) Name() string { return "mock" }

func (m *MockBackend) MapState(vendorState string) string { return "dispatched" }

func (m *MockBackend) IsTerminalState(vendorState string) bool { return false }

func (m *MockBackend) ReleaseOrder(vendorOrderID string, blocks []fleet.OrderBlock, complete bool) error {
	if m.fail {
		return fmt.Errorf("mock: not connected")
	}
	if m.releaseErr != nil {
		return m.releaseErr
	}
	n := len(blocks)
	if m.takeFirstErr != nil {
		n = min(m.takeFirst, n)
	}
	if err := m.takeUnlessHeld(vendorOrderID, blocks, n); err != nil {
		return err
	}
	m.releaseReqs = append(m.releaseReqs, ReleaseCall{
		VendorOrderID: vendorOrderID,
		Blocks:        append([]fleet.OrderBlock(nil), blocks...),
		Complete:      complete,
	})
	if m.onRelease != nil {
		m.onRelease()
	}
	if m.takeFirstErr != nil {
		return m.takeFirstErr
	}
	return m.takeThenFail
}

func (m *MockBackend) Reconfigure(cfg fleet.ReconfigureParams) {}

// MockTrackingBackend wraps MockBackend and additionally satisfies
// the fleet.TrackingBackend interface (InitTracker + Tracker).
type MockTrackingBackend struct {
	*MockBackend
}

// NewTrackingBackend returns a MockTrackingBackend that succeeds on all
// fleet operations and satisfies fleet.TrackingBackend.
func NewTrackingBackend() *MockTrackingBackend {
	return &MockTrackingBackend{MockBackend: NewSuccessBackend()}
}

func (m *MockTrackingBackend) InitTracker(emitter fleet.TrackerEmitter, resolver fleet.OrderIDResolver) {
}

func (m *MockTrackingBackend) Tracker() fleet.OrderTracker { return nil }
