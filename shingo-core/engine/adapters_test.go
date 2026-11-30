//go:build docker

package engine

import (
	"sync"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// adapters_test.go — coverage tests for adapters.go.
//
// adapters.go holds two EventBus-bridging emitter structs
// (dispatchEmitter, pollerEmitter), the two Engine methods main hands the
// messaging layer as its emitters (EmitBinRowChanged, EmitCellTick), and one
// fleet.OrderIDResolver adapter (orderResolver). Each emitter has no
// state of its own — it just repackages its arguments into an Event
// and forwards to the bus. These tests assert every emitter method:
//
//   - fires an Event with the expected EventType,
//   - wraps a payload of the expected struct type,
//   - copies every input argument through to the payload unchanged.
//
// The orderResolver test exercises both the happy path (found) and
// the error path (unknown vendor ID) using a real store.DB.

// captureBus returns a fresh EventBus wired to a subscriber that
// records every event keyed by EventType. The last emit for a given
// type wins, which is fine: every emitter test fires each event once.
func captureBus() (*EventBus, *sync.Mutex, map[EventType]Event) {
	bus := NewEventBus()
	mu := &sync.Mutex{}
	received := map[EventType]Event{}
	bus.Subscribe(func(evt Event) {
		mu.Lock()
		defer mu.Unlock()
		received[evt.Type] = evt
	})
	return bus, mu, received
}

// ── dispatchEmitter ─────────────────────────────────────────────────

func TestDispatchEmitter_EmitOrderReceived(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	em.EmitOrderReceived(42, "edge-uuid", "line-1", "retrieve", "PART-A", "LINE1-IN")

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderReceived]
	if !ok {
		t.Fatal("EventOrderReceived not emitted")
	}
	p, ok := evt.Payload.(OrderReceivedEvent)
	if !ok {
		t.Fatalf("payload type = %T, want OrderReceivedEvent", evt.Payload)
	}
	if p.OrderID != 42 || p.EdgeUUID != "edge-uuid" || p.StationID != "line-1" ||
		p.OrderType != "retrieve" || p.PayloadCode != "PART-A" || p.DeliveryNode != "LINE1-IN" {
		t.Errorf("OrderReceivedEvent fields = %+v", p)
	}
}

func TestDispatchEmitter_EmitOrderDispatched(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	em.EmitOrderDispatched(7, "V-100", "STORAGE-A1", "LINE1-IN")

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderDispatched]
	if !ok {
		t.Fatal("EventOrderDispatched not emitted")
	}
	p := evt.Payload.(OrderDispatchedEvent)
	if p.OrderID != 7 || p.VendorOrderID != "V-100" ||
		p.SourceNode != "STORAGE-A1" || p.DestNode != "LINE1-IN" {
		t.Errorf("OrderDispatchedEvent fields = %+v", p)
	}
}

func TestDispatchEmitter_EmitOrderFailed(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	rec := int64(40)
	em.EmitOrderFailed(11, "euid", "st", "ERR_TIMEOUT", "vendor timed out", &rec)

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderFailed]
	if !ok {
		t.Fatal("EventOrderFailed not emitted")
	}
	p := evt.Payload.(OrderFailedEvent)
	if p.OrderID != 11 || p.EdgeUUID != "euid" || p.StationID != "st" ||
		p.ErrorCode != "ERR_TIMEOUT" || p.Detail != "vendor timed out" ||
		p.RecoversOrderID == nil || *p.RecoversOrderID != 40 {
		t.Errorf("OrderFailedEvent fields = %+v", p)
	}
}

func TestDispatchEmitter_EmitOrderCancelled(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	rec := int64(41)
	em.EmitOrderCancelled(12, "euid", "st", "user_request", "dispatched", &rec)

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderCancelled]
	if !ok {
		t.Fatal("EventOrderCancelled not emitted")
	}
	p := evt.Payload.(OrderCancelledEvent)
	if p.OrderID != 12 || p.Reason != "user_request" || p.PreviousStatus != "dispatched" ||
		p.RecoversOrderID == nil || *p.RecoversOrderID != 41 {
		t.Errorf("OrderCancelledEvent fields = %+v", p)
	}
}

func TestDispatchEmitter_EmitOrderCompleted(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	rec := int64(42)
	em.EmitOrderCompleted(13, "euid-c", "st-c", &rec)

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderCompleted]
	if !ok {
		t.Fatal("EventOrderCompleted not emitted")
	}
	p := evt.Payload.(OrderCompletedEvent)
	if p.OrderID != 13 || p.EdgeUUID != "euid-c" || p.StationID != "st-c" ||
		p.RecoversOrderID == nil || *p.RecoversOrderID != 42 {
		t.Errorf("OrderCompletedEvent fields = %+v", p)
	}
}

// TestDispatchEmitter_AllMethodsCovered is a belt-and-suspenders check
// that emitting every method of the dispatchEmitter fires exactly one
// matching event type and doesn't leak crosstalk.
func TestDispatchEmitter_AllMethodsCovered(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &dispatchEmitter{bus: bus}
	em.EmitOrderReceived(1, "", "", "", "", "")
	em.EmitOrderDispatched(1, "", "", "")
	em.EmitOrderFailed(1, "", "", "", "", nil)
	em.EmitOrderCancelled(1, "", "", "", "", nil)
	em.EmitOrderCompleted(1, "", "", nil)

	mu.Lock()
	defer mu.Unlock()
	want := []EventType{
		EventOrderReceived, EventOrderDispatched, EventOrderFailed,
		EventOrderCancelled, EventOrderCompleted,
	}
	for _, tp := range want {
		if _, ok := got[tp]; !ok {
			t.Errorf("missing event type %v", tp)
		}
	}
	if len(got) != len(want) {
		t.Errorf("received %d event types, want %d", len(got), len(want))
	}
}

// ── pollerEmitter ───────────────────────────────────────────────────

func TestPollerEmitter_EmitOrderStatusChanged_WithSnapshot(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	em := &pollerEmitter{bus: bus}

	snap := &fleet.OrderSnapshot{
		VendorOrderID: "V-999",
		State:         "RUNNING",
		Vehicle:       "AMR-7",
	}
	em.EmitOrderStatusChanged(55, "V-999", "dispatched", "in_transit", "AMR-7", "moving", snap)

	mu.Lock()
	defer mu.Unlock()
	evt, ok := got[EventOrderStatusChanged]
	if !ok {
		t.Fatal("EventOrderStatusChanged not emitted")
	}
	p, ok := evt.Payload.(OrderStatusChangedEvent)
	if !ok {
		t.Fatalf("payload type = %T", evt.Payload)
	}
	if p.OrderID != 55 || p.VendorOrderID != "V-999" ||
		p.OldStatus != "dispatched" || p.NewStatus != "in_transit" ||
		p.RobotID != "AMR-7" || p.Detail != "moving" {
		t.Errorf("payload fields = %+v", p)
	}
	if p.Snapshot == nil || p.Snapshot.Vehicle != "AMR-7" {
		t.Errorf("snapshot = %+v", p.Snapshot)
	}
}

func TestPollerEmitter_EmitOrderStatusChanged_NilSnapshot(t *testing.T) {
	t.Parallel()
	// Nil-snapshot branch — the emitter must forward nil without panicking.
	bus, mu, got := captureBus()
	em := &pollerEmitter{bus: bus}
	em.EmitOrderStatusChanged(56, "V-000", "pending", "dispatched", "", "", nil)

	mu.Lock()
	defer mu.Unlock()
	p := got[EventOrderStatusChanged].Payload.(OrderStatusChangedEvent)
	if p.Snapshot != nil {
		t.Errorf("Snapshot should be nil, got %+v", p.Snapshot)
	}
	if p.OrderID != 56 || p.NewStatus != "dispatched" {
		t.Errorf("payload fields = %+v", p)
	}
}

// ── the engine's emitters main hands the messaging layer ────────────

func TestEngine_EmitBinRowChanged(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	(&Engine{Events: bus}).EmitBinRowChanged(17)

	mu.Lock()
	defer mu.Unlock()
	p, ok := got[EventBinRowChanged].Payload.(BinRowChangedEvent)
	if !ok {
		t.Fatalf("payload type = %T, want BinRowChangedEvent", got[EventBinRowChanged].Payload)
	}
	if p.BinID != 17 {
		t.Errorf("BinRowChangedEvent fields = %+v", p)
	}
}

func TestEngine_EmitCellTick(t *testing.T) {
	t.Parallel()
	bus, mu, got := captureBus()
	at := time.Date(2026, 11, 25, 6, 30, 0, 0, time.UTC)
	(&Engine{Events: bus}).EmitCellTick("line-1", 3, 9, at)

	mu.Lock()
	defer mu.Unlock()
	p, ok := got[EventCellTick].Payload.(CellTickEvent)
	if !ok {
		t.Fatalf("payload type = %T, want CellTickEvent", got[EventCellTick].Payload)
	}
	if p.Station != "line-1" || p.ProcessID != 3 || p.StyleID != 9 || !p.RecordedAt.Equal(at) {
		t.Errorf("CellTickEvent fields = %+v", p)
	}
}

// ── orderResolver ───────────────────────────────────────────────────

func TestOrderResolver_ResolveVendorOrderID_Found(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)

	// Seed an order the fleet has, carrying a known vendor_order_id: a
	// `dispatched` row names its job in the same write (v183).
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "resolver-uuid"
		o.StationUID = "line-1"
		o.OrderType = "retrieve"
		o.SourceNode = "STORAGE-A1"
		o.DeliveryNode = "LINE1-IN"
	}, testdb.FleetHas("V-FOUND-1"))

	r := &orderResolver{db: db}
	got, err := r.ResolveVendorOrderID("V-FOUND-1")
	testutil.MustNoErr(t, err, "ResolveVendorOrderID")
	if got != order.ID {
		t.Errorf("got id = %d, want %d", got, order.ID)
	}
}

func TestOrderResolver_ResolveVendorOrderID_NotFound(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)

	r := &orderResolver{db: db}
	id, err := r.ResolveVendorOrderID("V-DOES-NOT-EXIST")
	// Contract: on lookup failure the resolver returns 0 and a non-nil error.
	if err == nil {
		t.Fatal("expected error for unknown vendor id")
	}
	if id != 0 {
		t.Errorf("id = %d on error, want 0", id)
	}
}

// TestOrderResolver_ImplementsInterface asserts the adapter satisfies
// fleet.OrderIDResolver — a compile-time check. If the interface moves
// or gains methods, this test stops compiling, which is the point.
func TestOrderResolver_ImplementsInterface(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	var _ fleet.OrderIDResolver = &orderResolver{db: db}
}
