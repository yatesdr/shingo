package fulfillment

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// stubDispatcher records DispatchPreparedComplex calls and lets tests
// drive return values per-call. DispatchDirect is a panic-on-call stub
// since the complex-order branch never reaches it.
type stubDispatcher struct {
	preparedCalls []int64 // order IDs DispatchPreparedComplex was called with
	preparedErr   error   // returned from every DispatchPreparedComplex call
	waitLines     dispatch.WaitLines
}

func (s *stubDispatcher) DispatchDirect(*orders.Order, *nodes.Node, *nodes.Node) (string, error) {
	panic("scanner complex-order branch should not call DispatchDirect")
}
func (s *stubDispatcher) DispatchPreparedComplex(o *orders.Order) error {
	s.preparedCalls = append(s.preparedCalls, o.ID)
	return s.preparedErr
}
func (s *stubDispatcher) WaitLines() *dispatch.WaitLines { return &s.waitLines }
func (s *stubDispatcher) ReserveStorageDropoff(o *orders.Order) dispatch.StorageDropoff {
	return dispatch.StorageDropoff{Node: &nodes.Node{Name: o.DeliveryNode}}
}
func (s *stubDispatcher) DispatchHand(*orders.Order, int64, *nodes.Node, *nodes.Node) (string, error) {
	panic("scanner complex-order branch should not call DispatchHand")
}
func (s *stubDispatcher) AdmitLanesForOrder(*orders.Order, *nodes.Node, *nodes.Node, dispatch.EntryKind) (bool, dispatch.QueueCause, string, error) {
	return true, "", "", nil // gate off — the complex branch does not gate lanes here
}
func (s *stubDispatcher) ReleaseLanesForOrder(int64) error        { return nil }
func (s *stubDispatcher) SkipOrder(*orders.Order, string, string) {}
func (s *stubDispatcher) DemoteAfterFleetRefusal(*orders.Order, error, protocol.QueueCode, dispatch.QueueCause, dispatch.QueueParams) {
	panic("scanner complex-order branch never reaches the fleet, so it never demotes")
}
func (s *stubDispatcher) PostFindHook() {}

func (s *stubDispatcher) PlanBuriedReshuffle(*orders.Order, *dispatch.BuriedError) error {
	panic("scanner complex-order branch should not plan a reshuffle")
}

func newTestScannerWithDispatcher(t *testing.T, f *fakeStore, d Dispatcher) *Scanner {
	t.Helper()
	// finder is nil: the complex branch dispatches via DispatchPreparedComplex
	// and returns before the source finder is consulted.
	return NewScanner(
		f, d, stubLifecycle{db: f}, nil, f,
		func(string, string, any) error { return nil },
		func(int64, string, string) {},
		t.Logf, nil,
	)
}

// TestScanner_ComplexOrder_DispatchedWhenCapacityGreen locks down the
// happy-path Phase 4 wiring: a queued complex order with an empty
// dropoff node hits the type-switch, calls
// dispatcher.DispatchPreparedComplex exactly once, and returns true.
func TestScanner_ComplexOrder_DispatchedWhenCapacityGreen(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	dispatcher := &stubDispatcher{}
	s := newTestScannerWithDispatcher(t, f, dispatcher)

	// Concrete delivery node, empty (zero bins, zero in-flight).
	dest := &nodes.Node{ID: 7, Name: "LINE_01"}
	f.nodesByDot["LINE_01"] = dest

	order := &orders.Order{
		ID:        42,
		Status:    protocol.StatusQueued,
		OrderType: protocol.OrderTypeComplex,
		// Production complex orders are stamped coordinated at intake; the Stage-3
		// discriminator (IsCoordinated) reads the Coordinated column, not StepsJSON.
		Coordinated:  true,
		StepsJSON:    `[{"action":"pickup","node":"SRC"},{"action":"dropoff","node":"LINE_01"}]`,
		DeliveryNode: "LINE_01",
		PayloadCode:  "PN-X",
	}
	f.queued = append(f.queued, order)
	f.ordersByID[42] = order

	got := s.RunOnce()

	if got != 1 {
		t.Errorf("RunOnce returned %d, want 1 (one complex order dispatched)", got)
	}
	if len(dispatcher.preparedCalls) != 1 || dispatcher.preparedCalls[0] != 42 {
		t.Errorf("DispatchPreparedComplex calls = %v, want [42]", dispatcher.preparedCalls)
	}
}

// TestScanner_ComplexOrder_BypassesCapacityGate is the negative twin
// of TestScanner_ComplexOrder_DispatchedWhenCapacityGreen and the
// regression that pins the 2026-05 gate-removal: complex orders now
// dispatch even when the delivery node has bins sitting on it. The
// step planner already accounts for destination state during
// resolution (two-robot supply legs deliver to nodes their evac
// siblings are about to clear; press-index, single-robot swap, etc.
// follow the same pattern), so a blanket capacity gate at the
// scanner layer wrongly blocked them.
//
// Pre-fix this test asserted the opposite: capacity blocked → queued
// with queue_reason set. The test was rewritten when the gate was
// scoped to simple orders only. See Scanner.fulfill (scanner.go): the
// capacity gate is on its PLAIN path only.
func TestScanner_ComplexOrder_BypassesCapacityGate(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	dispatcher := &stubDispatcher{}
	s := newTestScannerWithDispatcher(t, f, dispatcher)

	// Concrete delivery node OCCUPIED. A simple order would queue
	// here; a complex order must dispatch — the step planner owns
	// the choreography decision.
	dest := &nodes.Node{ID: 7, Name: "LINE_01"}
	f.nodesByDot["LINE_01"] = dest
	f.binsAtNode = map[int64]int{7: 1}

	order := &orders.Order{
		ID:        99,
		Status:    protocol.StatusQueued,
		OrderType: protocol.OrderTypeComplex,
		// Production complex orders are stamped coordinated at intake; the Stage-3
		// discriminator (IsCoordinated) reads the Coordinated column, not StepsJSON.
		Coordinated:  true,
		StepsJSON:    `[{"action":"pickup","node":"SRC"},{"action":"dropoff","node":"LINE_01"}]`,
		DeliveryNode: "LINE_01",
		PayloadCode:  "PN-X",
	}
	f.queued = append(f.queued, order)
	f.ordersByID[99] = order

	got := s.RunOnce()

	if got != 1 {
		t.Errorf("RunOnce returned %d, want 1 (complex order dispatches even with bin at dest)", got)
	}
	if len(dispatcher.preparedCalls) != 1 || dispatcher.preparedCalls[0] != 99 {
		t.Errorf("DispatchPreparedComplex calls = %v, want [99]", dispatcher.preparedCalls)
	}
	// No queue_reason write — the scanner's gate doesn't apply to
	// complex orders so it has no opinion to record. Operators don't
	// see a "destination occupied" chip on a complex order that's
	// in flight.
	if len(f.queueReasons) != 0 {
		t.Errorf("queueReasons = %v, want none (complex orders bypass the scanner's capacity gate)", f.queueReasons)
	}
}

func (s *stubDispatcher) ChooseWindowPush(*orders.Order, *nodes.Node, plan.PushRefusals) (plan.PushChoice, binresolver.BinTypeStatement) {
	return plan.PushChoice{}, binresolver.BinTypeStatement{}
}
func (s *stubDispatcher) ReserveChosenPush(o *orders.Order, _ *nodes.Node) dispatch.StorageDropoff {
	return s.ReserveStorageDropoff(o)
}

// TestScanner_ACoordinatedWaitSaysItsLineOncePerWait pins the scanner's half of
// dispatch.WaitLines: a coordinated order refused the same way on every pass
// says its line once, says it again under a new wait, and again after a pass
// that does not list it (the scanner's Keep) when it comes back.
func TestScanner_ACoordinatedWaitSaysItsLineOncePerWait(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	d := &stubDispatcher{preparedErr: errors.New("complex order 7 reserve incomplete")}
	var said int
	s := NewScanner(f, d, stubLifecycle{db: f}, nil, f, func(string, string, any) error { return nil },
		func(int64, string, string) {}, t.Logf, func(format string, args ...any) {
			if strings.Contains(fmt.Sprintf(format, args...), "coordinated order 7 dispatch failed") {
				said++
			}
		})
	order := &orders.Order{ID: 7, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeComplex,
		Coordinated: true, StepsJSON: `[{"action":"pickup","node":"SRC"},{"action":"dropoff","node":"LINE_01"}]`,
		DeliveryNode: "LINE_01", PayloadCode: "PN-X",
		QueueCode: string(protocol.QueueWaitingForMaterial), QueueCause: string(dispatch.CauseReserveHolding)}
	f.queued, f.ordersByID[7] = []*orders.Order{order}, order

	passes := func(n, want int, when string) {
		t.Helper()
		for i := 0; i < n; i++ {
			s.RunOnce()
		}
		if said != want {
			t.Fatalf("%s: the line was said %d times in all, want %d", when, said, want)
		}
	}
	passes(5, 1, "five passes on one wait")
	order.QueueCause = string(dispatch.CauseDropoffOccupied)
	passes(3, 2, "a new wait, then three passes on it")
	f.queued = nil
	passes(1, 2, "a pass that does not list it")
	f.queued = []*orders.Order{order}
	passes(3, 3, "back in the waiting set for three passes")
	if len(d.preparedCalls) != 11 {
		t.Errorf("the dispatcher was asked %d times, want 11: once per pass that listed the order", len(d.preparedCalls))
	}
}
