//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// --- Mock emitter ---

type mockEmitter struct {
	received         []emitReceived
	dispatched       []emitDispatched
	failed           []emitFailed
	skipped          []emitSkipped
	cancelled        []emitCancelled
	completed        []emitCompleted
	resumed          []int64
	faulted          []emitFaulted
	faultedRecovered []emitFaultedRecovered
	projected        []emitProjected
}

type emitReceived struct {
	orderID     int64
	payloadCode string
}
type emitDispatched struct {
	orderID       int64
	vendorOrderID string
}
type emitFailed struct {
	orderID   int64
	errorCode string
}
type emitSkipped struct {
	orderID   int64
	errorCode string
}
type emitCancelled struct {
	orderID int64
	reason  string
}
type emitCompleted struct {
	orderID int64
}
type emitFaulted struct {
	orderID   int64
	stationID string
	reason    string
}
type emitFaultedRecovered struct {
	orderID   int64
	stationID string
	robotID   string
}
type emitProjected struct {
	stationID  string
	projection protocol.OrderProjection
}

func (m *mockEmitter) EmitOrderReceived(orderID int64, _, _ string, _ protocol.OrderType, payloadCode, _ string) {
	m.received = append(m.received, emitReceived{orderID, payloadCode})
}
func (m *mockEmitter) EmitOrderDispatched(orderID int64, vendorOrderID, _, _ string) {
	m.dispatched = append(m.dispatched, emitDispatched{orderID, vendorOrderID})
}
func (m *mockEmitter) EmitOrderFailed(orderID int64, _, _, errorCode, _ string, _ *int64) {
	m.failed = append(m.failed, emitFailed{orderID, errorCode})
}
func (m *mockEmitter) EmitOrderSkipped(orderID int64, _, _, errorCode, _ string) {
	m.skipped = append(m.skipped, emitSkipped{orderID, errorCode})
}
func (m *mockEmitter) EmitOrderCancelled(orderID int64, _, _, reason, _ string, _ *int64) {
	m.cancelled = append(m.cancelled, emitCancelled{orderID, reason})
}
func (m *mockEmitter) EmitOrderCompleted(orderID int64, _, _ string, _ *int64) {
	m.completed = append(m.completed, emitCompleted{orderID})
}
func (m *mockEmitter) EmitOrderResumed(orderID int64, _, _ string) {
	m.resumed = append(m.resumed, orderID)
}
func (m *mockEmitter) EmitOrderFaulted(orderID int64, _, stationID, reason string) {
	m.faulted = append(m.faulted, emitFaulted{orderID, stationID, reason})
}
func (m *mockEmitter) EmitOrderFaultedRecovered(orderID int64, _, stationID, robotID string) {
	m.faultedRecovered = append(m.faultedRecovered, emitFaultedRecovered{orderID, stationID, robotID})
}
func (m *mockEmitter) EmitBinHeld(int64) {}
func (m *mockEmitter) ProjectOrder(stationID string, p protocol.OrderProjection) {
	m.projected = append(m.projected, emitProjected{stationID, p})
}

// --- Test helpers (thin wrappers delegating to internal/testdb) ---

func testDB(t *testing.T) *store.DB {
	return testdb.Open(t)
}

// testDBShared is testDB for files whose tests may share ONE database per
// file: the first test in the file clones, the rest reuse it, and the last
// one out drops it. Files using it MUST NOT alter schema (ALTER/RENAME),
// close the DB mid-test, or assert over global unscoped state — the
// shared_open_shared_test lint guard enforces the first two by refusing
// OpenShared in a file that carries those shapes.
func testDBShared(t *testing.T) *store.DB {
	t.Helper()
	return testdb.OpenShared(t, testdb.FileKey(t))
}

func TestHandleOrderReceipt_DuplicateCompletedOrderIgnored(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	order := &orders.Order{
		EdgeUUID:     "dup-receipt",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusDelivered,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testutil.MustNoErr(t, db.CompleteOrder(order.ID), "complete order")

	emitter := &mockEmitter{}
	d := NewDispatcher(db, testdb.NewFailingBackend(), emitter, "core", "dispatch", nil)
	env := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: order.StationUID}}

	d.HandleOrderReceipt(env, &protocol.OrderReceipt{
		OrderUUID:   order.EdgeUUID,
		ReceiptType: "confirmed",
		FinalCount:  1,
	})

	if len(emitter.completed) != 0 {
		t.Fatalf("expected no completion event for duplicate receipt, got %d", len(emitter.completed))
	}
}

func newTestDispatcher(t *testing.T, db *store.DB, backend fleet.Backend) (*Dispatcher, *mockEmitter) {
	t.Helper()
	emitter := &mockEmitter{}
	d := NewDispatcher(db, backend, emitter, "core", "shingo.dispatch", nil)
	d.DebugLog = testDebugLog(t)
	return d, emitter
}

// stationTellsOf lists the order.update tells queued for the order with edge
// uuid uuid, oldest first, as "status vN". The store queues a tell only once the
// station tells are named (SetStationTells), as the engine names them; a test
// that reads them names them first, with tellToStations.
func stationTellsOf(t *testing.T, db *store.DB, uuid string) []string {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "list outbox")
	var out []string
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderUpdate {
			continue
		}
		var env protocol.Envelope
		var u protocol.OrderUpdate
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &u) != nil || u.OrderUUID != uuid {
			continue
		}
		out = append(out, fmt.Sprintf("%s v%d", u.Status, u.Version))
	}
	return out
}

// tellToStations names the station tells as the engine does, so the store
// queues an order.update with every write a station is told about.
func tellToStations(db *store.DB) { db.SetStationTells("shingo.dispatch", "core") }

// testDebugLog routes the dispatcher's dbg lines into the test log.
//
// A RESERVE OR ADMISSION MISS NAMES ITS REASON ONLY THROUGH dbg, and this
// helper left DebugLog nil — so a failure driven through it arrives as a
// verdict with no cause. On 2026-09-11 CI failed
// TestCollision_PlainStoreIsRefusedFromACorridorAComplexOrderOccupies with
// "complex order 3 reserve incomplete" and nothing about WHICH miss it was.
// The allocator distinguishes two that want different fixes — "bins present but
// none available (claimed/reserved/locked elsewhere)" is contention, "no bins at
// node" is the node reading empty — and neither reached the log. The run did not
// reproduce in 63 local attempts, so the next occurrence is the evidence, and it
// has to carry its own reason.
//
// t.Logf and not log.Printf: go test prints a PASSING test's log only under -v,
// so a green run stays exactly as quiet as it is today while a red one explains
// itself. log.Printf would add the dbg volume of every dispatcher test to every
// run's output.
//
// The done guard is load-bearing, not decoration: a dispatcher's work can
// outlive the test body (scanner goroutines, fleet callbacks), and t.Logf after
// the test has completed panics rather than logging.
func testDebugLog(t *testing.T) func(string, ...any) {
	t.Helper()
	var mu sync.Mutex
	done := false
	t.Cleanup(func() {
		mu.Lock()
		done = true
		mu.Unlock()
	})
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		t.Logf(format, args...)
	}
}

// submitComplexAndDispatch is the dispatcher-only test harness's
// stand-in for the production scanner. Phase 4b of bin-transit-state
// moved complex-order dispatch off the synchronous HandleComplexOrderRequest
// path: orders are now created in `queued` state and the fulfillment
// scanner picks them up. Tests that don't wire an
// engine (i.e., newTestDispatcher) need to drive the dispatch step
// manually; this helper does both submit and dispatch so test bodies
// stay focused on what they're asserting.
//
// Returns the order after the synchronous dispatch transition. If the
// order is still queued (capacity blocked), the caller can choose to
// fail or continue depending on what they're testing.
func submitComplexAndDispatch(t *testing.T, d *Dispatcher, db *store.DB, env *protocol.Envelope, p *protocol.ComplexOrderRequest) *orders.Order {
	t.Helper()
	d.HandleComplexOrderRequest(env, p)
	o, err := db.GetOrderByUUID(p.OrderUUID)
	if err != nil {
		t.Fatalf("get order %s: %v", p.OrderUUID, err)
	}
	// IsAcquiring, NOT StatusQueued. This helper stands in for the scanner, and
	// the scanner's own gate is the acquiring set — so gating on one rung of it
	// made the fixture encode a birth rung rather than the rule. A complex order
	// is born `sourcing` now, and every test using this helper stopped
	// dispatching the moment it was.
	if protocol.IsAcquiring(o.Status) {
		if err := d.DispatchPreparedComplex(o); err != nil {
			t.Fatalf("dispatch prepared complex %s: %v", p.OrderUUID, err)
		}
		o, err = db.GetOrderByUUID(p.OrderUUID)
		if err != nil {
			t.Fatalf("re-get order after dispatch: %v", err)
		}
	}
	return o
}

// dispatchSimpleViaScanner is the dispatcher-only harness's stand-in for the
// fulfillment scanner's PLAIN path — the simple-order twin of
// submitComplexAndDispatch above. The claim-move made the scanner the single
// claimer for simple orders (as Phase 4b did for complex): intake now only queues,
// and the claim + reserve + dispatch happen in fulfillment.Scanner.tryFulfill. That
// scanner lives in the fulfillment package, which imports dispatch, so
// newTestDispatcher (no engine bus) cannot wire one. This mirrors the scanner's
// plain branch — find → claim with the order's persisted RemainingUOP → node-driven
// reserve → DispatchDirect — so dispatch-package tests can still assert the
// end-to-end simple dispatch the scanner performs in production.
//
// It is a NO-OP replay when the order is not a fresh, bin-less, pre-dispatch simple
// order (already dispatched, terminal, or a reshuffle parent), and it returns the
// order untouched when the source is not yet available (wait/reshuffle/structural),
// so a caller testing the wait disposition sees the order still acquiring.
func dispatchSimpleViaScanner(t *testing.T, d *Dispatcher, db *store.DB, orderUUID string) *orders.Order {
	t.Helper()
	o, err := db.GetOrderByUUID(orderUUID)
	if err != nil {
		t.Fatalf("get order %s: %v", orderUUID, err)
	}
	if !protocol.IsAcquiring(o.Status) && o.Status != protocol.StatusPending {
		return o // already dispatched / terminal / handled — nothing to replay
	}
	if testdb.OnlyCart(t, o) != nil {
		return o // already holds its bin (a prior replay) — the scanner would dispatchHeldBin
	}
	// Mirror the scanner's full occupancy gate: a capacity-blocked order stays
	// queued (the scanner returns false without claiming), so this is a no-op for
	// an order whose dropoff is occupied/in-flight — exactly what the caller of a
	// capacity-gate test expects.
	if blocked, _ := CheckDropoffCapacity(d.db, o.DeliveryNode, o.ID); blocked {
		return o
	}
	intent := IntentFull
	if o.SourceIntent == SourceIntentEmpty {
		intent = IntentEmpty
	}
	res := d.planner.finder.FindSource(o, intent)
	if res.Outcome != OutcomeFound {
		return o // wait / reshuffle / structural — leave acquiring for the caller to assert
	}
	bin, sourceNode := res.Bin, res.Node
	// Acquiring writes no status (C1): the scanner goes from the find to the
	// claim, and the hand writes `dispatched`.
	d.PostFindHook() // fire the claim-race seam at the same point the scanner does
	o, err = db.GetOrderByUUID(orderUUID)
	if err != nil {
		t.Fatalf("scanner-mirror re-get after find %s: %v", orderUUID, err)
	}
	// Claim with the persisted RemainingUOP — the operator's release-correction
	// count the scanner seeds the manifest sync from (nil for retrieve/empty).
	if err := d.binManifest.ClaimForDispatch(bin.ID, o.ID, o.RemainingUOP); err != nil {
		t.Fatalf("scanner-mirror claim %s: %v", orderUUID, err)
	}
	testdb.HoldCart(t, db, o.ID, bin.ID)
	if err := db.UpdateOrderSourceNode(o.ID, sourceNode.Name); err != nil {
		t.Fatalf("scanner-mirror update source_node %s: %v", orderUUID, err)
	}
	o, err = db.GetOrderByUUID(orderUUID)
	if err != nil {
		t.Fatalf("scanner-mirror re-get %s: %v", orderUUID, err)
	}
	destNode, err := db.GetNodeByDotName(o.DeliveryNode)
	if err != nil {
		t.Fatalf("scanner-mirror dest node %q: %v", o.DeliveryNode, err)
	}
	if dest := d.ReserveStorageDropoff(o); dest.Refused() {
		t.Fatalf("scanner-mirror reserve dropoff %s: %v (%s)", orderUUID, dest.Err, dest.Cause)
	}
	if _, err := d.DispatchDirect(o, sourceNode, destNode); err != nil {
		// Mirror the scanner's fleet-failure disposition (fulfillment/scanner.go),
		// not a shortcut: a fleet refusal is a real disposition, and the scanner's
		// is to name the wait and hand it to the one door.
		//
		// It used to spell the rollback out here — release the claim, release the
		// lanes, write the cause, move to sourcing — which was a fourth copy of a
		// policy that existed in three versions. The copy is what let it drift:
		// the helper leaned on DispatchDirect terminalizing, and when that stopped
		// being the contract the mirror stopped mirroring and three tests were
		// asserting a disposition production no longer produced. Calling the door
		// means it cannot drift again.
		code, cause, params := FleetRefusalCause(err, o.DeliveryNode)
		d.DemoteAfterFleetRefusal(o, err, code, cause, params)
		o, _ = db.GetOrderByUUID(orderUUID)
		return o
	}
	o, err = db.GetOrderByUUID(orderUUID)
	if err != nil {
		t.Fatalf("scanner-mirror re-get after dispatch %s: %v", orderUUID, err)
	}
	return o
}

func testEnvelope() *protocol.Envelope {
	return testdb.Envelope()
}

// --- Tests ---

func TestHandleOrderRequest_Retrieve_NoSource(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	tellToStations(db)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	// No fleet backend needed since it should fail before dispatch
	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-1",
		OrderType:    OrderTypeRetrieve,
		PayloadCode:  "PART-A",
		DeliveryNode: lineNode.Name,
		Quantity:     1.0,
	})

	// Should emit received
	if len(emitter.received) != 1 {
		t.Fatalf("received events = %d, want 1", len(emitter.received))
	}

	// Should park because no available payloads exist: `queued` with its cause,
	// and its station told once, by the park's own write (C1: the door parks).
	if o := testdb.AssertOrderStatus(t, db, "uuid-1", StatusQueued); o != nil && o.QueueCode == "" {
		t.Errorf("parked with no cause on the row")
	}
	if got := stationTellsOf(t, db, "uuid-1"); len(got) != 1 || !strings.HasPrefix(got[0], "queued ") {
		t.Fatalf("station tells = %v, want one queued", got)
	}
}

func TestHandleOrderRequest_Retrieve_InvalidDeliveryNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-2",
		OrderType:    OrderTypeRetrieve,
		PayloadCode:  "PART-A",
		DeliveryNode: "NONEXISTENT",
		Quantity:     1.0,
	})

	// Should get an error reply enqueued (delivery node not found)
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0 (should fail before order creation)", len(emitter.received))
	}
}

func TestHandleOrderRequest_Move_MissingPickup(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-3",
		OrderType:    OrderTypeMove,
		PayloadCode:  "PART-A",
		DeliveryNode: lineNode.Name,
		SourceNode:   "",
		Quantity:     1.0,
	})

	if len(emitter.failed) != 1 {
		t.Fatalf("failed events = %d, want 1", len(emitter.failed))
	}
	if emitter.failed[0].errorCode != "missing_source" {
		t.Errorf("error code = %q, want %q", emitter.failed[0].errorCode, "missing_source")
	}
}

func TestHandleOrderRequest_Move_NoPayloadAtPickup(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	tellToStations(db)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-4",
		OrderType:    OrderTypeMove,
		PayloadCode:  "PART-A",
		DeliveryNode: lineNode.Name,
		SourceNode:   storageNode.Name,
		Quantity:     1.0,
	})

	// Behavior change: a move whose concrete source node has no
	// available matching bin now QUEUES for scanner retry instead of terminally
	// failing with no_payload. planMove routes through the shared SourceFinder,
	// whose "no candidate at the node" is an OutcomeWait — hold-and-retry, per the
	// move-no-source fix direction and the operator-driven give-up rule (a move
	// sources the same node on replay; the bin may simply not have arrived yet).
	// Was: failed=1, code=no_payload.
	if len(emitter.failed) != 0 {
		t.Fatalf("failed events = %d, want 0 (a move with no source bin now queues, not fails)", len(emitter.failed))
	}
	// (C1: the door parks it `queued` with its cause; the park's write tells its
	// station once.)
	if o := testdb.AssertOrderStatus(t, db, "uuid-4", StatusQueued); o != nil && o.QueueCode == "" {
		t.Errorf("parked with no cause on the row")
	}
	if got := stationTellsOf(t, db, "uuid-4"); len(got) != 1 || !strings.HasPrefix(got[0], "queued ") {
		t.Fatalf("station tells = %v, want one queued (move held for scanner retry)", got)
	}
}

// TestHandleOrderRequest_UnknownType pins that a kind of order Core cannot
// carry out is refused at the door, leaving nothing behind.
//
// It used to be admitted. The type was taken verbatim into the INSERT, and
// nothing looked at it until the planner went to pick a handler, found none and
// failed the order. By then the row existed, its history had two entries, and
// order.received had been announced for an order that was never going to move.
// Springfield still has one: a `store` order from June, a word that was never a
// kind of order at all, sitting in the table as a failure that reads like
// something was attempted.
//
// The shape of the assertions is deliberately the same as the unknown-payload
// test below it — that refusal has always happened before the row, and this one
// now matches it.
func TestHandleOrderRequest_UnknownType(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-5",
		OrderType:    "bogus",
		PayloadCode:  "PART-A",
		DeliveryNode: lineNode.Name,
	})

	if _, err := db.GetOrderByUUID("uuid-5"); err == nil {
		t.Error("an order Core has no way to carry out was written to the table anyway")
	}
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0 — nothing was received that could be acted on", len(emitter.received))
	}
	// Nothing to fail, because nothing was created. lifecycle.Fail needs a
	// persisted row, so a failed event here would mean the row is back.
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0 — an order refused at the door has nothing to fail", len(emitter.failed))
	}
}

// TestHandleOrderRequest_StoreIsNotAKindOfOrder is the same refusal, named
// after the one that actually happened.
//
// "store" was never a kind of order. It was the argument the bin resolver takes
// to mean "I am putting a bin INTO this group" — a direction, not an order —
// and it has its own type now. No Edge in this tree mints one, but Springfield
// has a failed `store` row from June and 23 cancelled ones from April, so
// something did, and every one of them got a row and an announcement before
// anybody checked whether Core could carry it out.
func TestHandleOrderRequest_StoreIsNotAKindOfOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID:    "uuid-store",
		OrderType:    "store",
		PayloadCode:  "PART-A",
		DeliveryNode: lineNode.Name,
	})

	if _, err := db.GetOrderByUUID("uuid-store"); err == nil {
		t.Error("a store order was written to the table; that is the row Springfield is still carrying")
	}
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0", len(emitter.received))
	}
}

func TestHandleOrderRequest_UsesRegisteredPlanner(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())
	d.RegisterPlanner("custom_transfer", func(order *orders.Order, env *protocol.Envelope, payloadCode string) (*PlanningResult, *planningError) {
		testutil.MustNoErr(t, db.UpdateOrderSourceNode(order.ID, storageNode.Name), "update source node")
		order.SourceNode = storageNode.Name
		return &PlanningResult{
			SourceNode: storageNode,
			DestNode:   lineNode,
		}, nil
	})

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-custom",
		OrderType:    "custom_transfer",
		DeliveryNode: lineNode.Name,
		Quantity:     1.0,
	})

	if len(emitter.received) != 1 {
		t.Fatalf("received events = %d, want 1", len(emitter.received))
	}
	// The registered custom planner ran — its side effect (source_node → storage)
	// proves HandleOrderRequest routed to it. The scanner is the single dispatch
	// point: with no acquirer wired the door leaves the found order `pending` (C1),
	// so there is no inline fleet dispatch and thus no fleet_failed here.
	order, err := db.GetOrderByUUID("uuid-custom")
	if err != nil {
		t.Fatalf("get order: %v", err)
	}
	if order.SourceNode != storageNode.Name {
		t.Fatalf("custom planner did not run: source_node = %q, want %q", order.SourceNode, storageNode.Name)
	}
	if order.Status != StatusPending {
		t.Fatalf("status = %q, want %q (intake leaves it for the scanner; scanner dispatches)", order.Status, StatusPending)
	}
	if len(emitter.failed) != 0 {
		t.Fatalf("failed events = %d, want 0 (no inline dispatch at intake post claim-move)", len(emitter.failed))
	}
}

func TestHandleOrderRequest_UnknownStyle(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "uuid-pt",
		OrderType:    OrderTypeRetrieve,
		PayloadCode:  "NONEXISTENT",
		DeliveryNode: lineNode.Name,
	})

	// Payload not found: should fail before order creation.
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0 (order should not be created)", len(emitter.received))
	}
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0 (lifecycle Fail is not reached)", len(emitter.failed))
	}

	// Error reply should be enqueued in the outbox.
	msgs, err := db.ListPendingOutbox(10)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("outbox messages = %d, want 1 (error reply for unknown payload)", len(msgs))
	}
}

func TestHandleOrderCancel(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-cancel", StationUID: "line-1", Status: StatusPending}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-cancel", Reason: "operator cancelled"})

	if len(emitter.cancelled) != 1 {
		t.Fatalf("cancelled events = %d, want 1", len(emitter.cancelled))
	}
	if emitter.cancelled[0].reason != "operator cancelled" {
		t.Errorf("reason = %q, want %q", emitter.cancelled[0].reason, "operator cancelled")
	}

	// Verify order status updated
	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusCancelled {
		t.Errorf("status = %q, want %q", got.Status, StatusCancelled)
	}
}

func TestHandleOrderCancel_UnclaimsPayloads(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, _, bp := testdb.SetupTestData(t, db)

	order := &orders.Order{EdgeUUID: "uuid-unclaim", StationUID: "line-1", Status: StatusPending}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testdb.SeedDispatched(t, db, order.ID, "sg-uuid-unclaim")

	// Create a bin at the storage node
	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-UC-1", NodeID: &storageNode.ID, Status: "available"}
	db.CreateBin(bin)

	db.SetBinManifest(bin.ID, `{"items":[]}`, bp.Code, 100)
	db.ConfirmBinManifest(bin.ID, "")
	testdb.ClaimBinForTest(t, db, bin.ID, order.ID)

	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-unclaim", Reason: "test"})

	// Verify bin unclaimed
	got, _ := db.GetBin(bin.ID)
	if got.ClaimedBy != nil {
		t.Errorf("ClaimedBy = %v, want nil", got.ClaimedBy)
	}
}

func TestHandleOrderReceipt(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-receipt", StationUID: "line-1", Status: StatusDelivered}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderReceipt(env, &protocol.OrderReceipt{OrderUUID: "uuid-receipt", ReceiptType: "confirmed", FinalCount: 50})

	if len(emitter.completed) != 1 {
		t.Fatalf("completed events = %d, want 1", len(emitter.completed))
	}

	// Verify order is completed
	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusConfirmed {
		t.Errorf("status = %q, want %q", got.Status, StatusConfirmed)
	}
}

func TestHandleOrderCancel_RejectsWrongStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-owned", StationUID: "line-1", Status: StatusPending}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	// Attempt cancel from a different station
	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-2"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-owned", Reason: "hijack"})

	if len(emitter.cancelled) != 0 {
		t.Fatalf("cancelled events = %d, want 0 (wrong station should be rejected)", len(emitter.cancelled))
	}

	// Verify order still pending
	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusPending {
		t.Errorf("status = %q, want %q (order should be unchanged)", got.Status, StatusPending)
	}
}

func TestHandleOrderCancel_AllowsCoreRole(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-core-cancel", StationUID: "line-1", Status: StatusPending}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	// Core-role sender should bypass ownership check
	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleCore, Station: "core-test"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-core-cancel", Reason: "admin cancel"})

	if len(emitter.cancelled) != 1 {
		t.Fatalf("cancelled events = %d, want 1 (core role should be allowed)", len(emitter.cancelled))
	}

	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusCancelled {
		t.Errorf("status = %q, want %q", got.Status, StatusCancelled)
	}
}

func TestHandleOrderCancel_DuplicateCancelledOrderIgnored(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-cancel-dupe", StationUID: "edge-1", Status: StatusCancelled}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge-1"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-cancel-dupe", Reason: "duplicate"})

	if len(emitter.cancelled) != 0 {
		t.Fatalf("cancelled events = %d, want 0 (duplicate cancel should be ignored)", len(emitter.cancelled))
	}

	msgs, err := db.ListPendingOutbox(10)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("outbox messages = %d, want 0 (duplicate cancel should not enqueue replies)", len(msgs))
	}
}

// TestCancelOrder_NonCompound_NoSpuriousChildCancel locks in the
// §12.2 Surface 2 invariant: dropping the StatusReshuffling guard in
// HandleOrderCancel must NOT change the behavior for non-compound
// orders. The cascade helper (cancelCompoundChildren) is already
// idempotent when ListChildOrders returns zero rows; this test
// ensures we don't fire spurious child-cancel events when the parent
// is a simple retrieve.
func TestCancelOrder_NonCompound_NoSpuriousChildCancel(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// A simple retrieve in a non-reshuffling status. Pre-fix this
	// status would have skipped cancelCompoundChildren entirely; post-
	// fix we always call it, but the call must no-op because there are
	// no child rows.
	order := &orders.Order{EdgeUUID: "uuid-nc-cancel", StationUID: "line-1", Status: StatusPending}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testdb.SeedDispatched(t, db, order.ID, "sg-uuid-nc-cancel")

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-nc-cancel", Reason: "no-children"})

	// Exactly one cancelled event — for the parent. Zero spurious
	// child-cancel events.
	if len(emitter.cancelled) != 1 {
		t.Fatalf("cancelled events = %d, want 1 (parent only)", len(emitter.cancelled))
	}
	if emitter.cancelled[0].orderID != order.ID {
		t.Errorf("cancelled event orderID = %d, want parent %d", emitter.cancelled[0].orderID, order.ID)
	}

	// Sanity: no child rows exist.
	children, err := db.ListChildOrders(order.ID)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children) != 0 {
		t.Errorf("children = %d, want 0 (non-compound order has no children)", len(children))
	}
}

// TestCancelOrder_CascadesAfterResume is the regression Step 2.5
// exists to prevent. Pre-fix the cancel cascade was gated on
// StatusReshuffling. Once Step 5 lets a complex parent resume from
// Reshuffling back to Queued (with children still in non-terminal
// states), a cancel against that Queued parent would have skipped the
// cascade entirely — leaving children's fleet orders active and bins
// claimed.
//
// This test simulates the post-resume state directly: a complex
// parent in Queued with one non-terminal child. Cancelling the parent
// MUST cancel the child.
func TestCancelOrder_CascadesAfterResume(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	parent := &orders.Order{
		EdgeUUID:   "uuid-resume-cancel",
		StationUID: "line-1",
		OrderType:  OrderTypeComplex,
		Status:     StatusQueued, // post-resume state per Step 5
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	// A still-pending compound child left over from the just-finished
	// reshuffle. In practice all children would be terminal once the
	// compound completes; the simulation guards against the case where
	// a child is in a transient state when cancel races the resume.
	child := &orders.Order{
		EdgeUUID:      "uuid-resume-cancel-step-1",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		ParentOrderID: &parent.ID,
		Sequence:      1,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create child")

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := testEnvelope()
	d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: "uuid-resume-cancel", Reason: "operator cancel post-resume"})

	// Parent cancelled.
	parentGot, _ := db.GetOrder(parent.ID)
	if parentGot.Status != StatusCancelled {
		t.Errorf("parent status = %q, want %q", parentGot.Status, StatusCancelled)
	}

	// Child also cancelled — the load-bearing assertion. Pre-fix this
	// would have stayed Pending because the guard short-circuited the
	// cascade for non-Reshuffling parents.
	childGot, _ := db.GetOrder(child.ID)
	if childGot.Status != StatusCancelled {
		t.Errorf("child status = %q, want %q (cancel cascade must run for any compound parent)", childGot.Status, StatusCancelled)
	}

	// At least two cancelled events fired (parent + child). Don't
	// pin the exact count — implementation may emit additional rows
	// for other internal bookkeeping.
	if len(emitter.cancelled) < 2 {
		t.Errorf("cancelled events = %d, want >= 2 (parent + child)", len(emitter.cancelled))
	}
}

func TestHandleOrderReceipt_RejectsWrongStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	order := &orders.Order{EdgeUUID: "uuid-receipt-own", StationUID: "line-1", Status: StatusDelivered}
	db.CreateOrder(order)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-2"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderReceipt(env, &protocol.OrderReceipt{OrderUUID: "uuid-receipt-own", ReceiptType: "confirmed", FinalCount: 10})

	if len(emitter.completed) != 0 {
		t.Fatalf("completed events = %d, want 0 (wrong station should be rejected)", len(emitter.completed))
	}

	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusDelivered {
		t.Errorf("status = %q, want %q (order should be unchanged)", got.Status, StatusDelivered)
	}
}

func TestHandleOrderRedirect_RejectsWrongStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	order := &orders.Order{EdgeUUID: "uuid-redir-own", StationUID: "line-1", Status: StatusPending, SourceNode: lineNode.Name}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testdb.SeedDispatched(t, db, order.ID, "sg-uuid-redir-own")

	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-2"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderRedirect(env, &protocol.OrderRedirect{OrderUUID: "uuid-redir-own", NewDeliveryNode: lineNode.Name})

	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusDispatched {
		t.Errorf("status = %q, want %q (order should be unchanged)", got.Status, StatusDispatched)
	}
}

func TestFIFOPayloadSourceSelection(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, _, bp := testdb.SetupTestData(t, db)

	// Create another storage node
	s2 := &nodes.Node{Name: "STORAGE-B1", Enabled: true}
	db.CreateNode(s2)

	// Create bins at each storage node
	bin1 := &bins.Bin{BinTypeID: 1, Label: "BIN-FIFO-1", NodeID: &storageNode.ID, Status: "available"}
	db.CreateBin(bin1)
	bin2 := &bins.Bin{BinTypeID: 1, Label: "BIN-FIFO-2", NodeID: &s2.ID, Status: "available"}
	db.CreateBin(bin2)

	// Older available bin at storageNode
	db.SetBinManifest(bin1.ID, `{"items":[]}`, bp.Code, 100)
	db.ConfirmBinManifest(bin1.ID, "")
	// Newer available bin at s2
	db.SetBinManifest(bin2.ID, `{"items":[]}`, bp.Code, 100)
	db.ConfirmBinManifest(bin2.ID, "")

	// FIFO should select oldest (bin1) first
	source, err := db.FindSourceBinFIFO("PART-A", 0)
	if err != nil {
		t.Fatalf("FindSourceBinFIFO: %v", err)
	}
	if source.ID != bin1.ID {
		t.Errorf("source bin = %d, want %d (FIFO order)", source.ID, bin1.ID)
	}
}

func TestStatusConstants(t *testing.T) {
	t.Parallel()
	// Verify all plan-defined statuses exist
	statuses := []protocol.Status{
		StatusPending, StatusSourcing, StatusSubmitted, StatusDispatched,
		StatusAcknowledged, StatusInTransit, StatusDelivered, StatusConfirmed,
		StatusFailed, StatusCancelled,
	}
	expected := []string{
		"pending", "sourcing", "submitted", "dispatched",
		"acknowledged", "in_transit", "delivered", "confirmed",
		"failed", "cancelled",
	}
	for i, s := range statuses {
		if string(s) != expected[i] {
			t.Errorf("status[%d] = %q, want %q", i, s, expected[i])
		}
	}
}

func TestOrderTypeConstants(t *testing.T) {
	t.Parallel()
	if OrderTypeRetrieve != "retrieve" {
		t.Errorf("OrderTypeRetrieve = %q", OrderTypeRetrieve)
	}
	if OrderTypeMove != "move" {
		t.Errorf("OrderTypeMove = %q", OrderTypeMove)
	}
}

// --- Regression: HandleOrderReceipt returns on ConfirmReceipt error ---
// Before fix, ConfirmReceipt errors were logged but execution continued,
// leaving the order in a partially processed state. Now it returns early.
// This test sends a receipt for an order NOT in "delivered" status, which
// causes ConfirmReceipt to fail. Verifies the order status is unchanged
// (the return prevented any further processing).
func TestRegression_HandleOrderReceipt_ReturnsOnError(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	// Create order in "dispatched" status (NOT delivered).
	// ConfirmReceipt requires status == delivered, so this will fail.
	order := &orders.Order{
		EdgeUUID:     "receipt-err-1",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testdb.SeedDispatched(t, db, order.ID, "sg-receipt-err-1")

	env := testEnvelope()
	d.HandleOrderReceipt(env, &protocol.OrderReceipt{
		OrderUUID:   "receipt-err-1",
		ReceiptType: "confirmed",
		FinalCount:  1,
	})

	// Verify: order status unchanged — still dispatched
	got, err := db.GetOrderByUUID("receipt-err-1")
	if err != nil {
		t.Fatalf("get order: %v", err)
	}
	if got.Status != StatusDispatched {
		t.Errorf("order status = %q after failed receipt, want %q (should not have changed)", got.Status, StatusDispatched)
	}

	// Verify: no completion event emitted
	if len(emitter.completed) > 0 {
		t.Errorf("completed events = %d, want 0 (receipt failed, should not complete)", len(emitter.completed))
	}
}

// TestDispatchToFleet_ConcurrentTerminal_CancelsVendorOrder pins the
// orphan-mission guard.
//
// The fleet order is created BEFORE the status write (dispatchToFleetCore:
// backend.CreateOrder → UpdateOrderVendor → lifecycle.Dispatch). If another
// actor terminalizes the order in that window — an operator cancel racing a
// fulfillment tick — the status CAS refuses, and before this guard the code
// logged at debug level, emitted OrderDispatched anyway and returned success.
// Net effect: a robot physically moving for an order the database calls
// cancelled, with nothing to reconcile it. CancelOrder's own vendor leg cannot
// clean it up, because it ran before this vendor order existed.
//
// The guard must cancel the fleet order, stay silent on the dispatched event,
// and return an error naming the vendor id.
func TestDispatchToFleet_ConcurrentTerminal_CancelsVendorOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	backend := testdb.NewTrackingBackend()
	d, emitter := newTestDispatcher(t, db, backend)

	order := &orders.Order{
		EdgeUUID:     "orphan-guard-1",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusQueued,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	order.Status = StatusQueued // the caller's snapshot

	// The cancel lands DURING the fleet call — the one window the pre-dispatch
	// re-read cannot close, and the reason the post-create guard has to exist.
	// Injected inside CreateOrder so the ordering is exact: re-read sees a live
	// order, the robot gets committed, then the order goes terminal.
	backend.SetOnCreate(func() {
		_, terr := db.TerminalizeOrder(order.ID, StatusCancelled, "operator cancel")
		testutil.MustNoErr(t, terr, "concurrent cancel")
	})

	_, err := d.dispatchToFleetCore(order, storageNode, lineNode, Hand{})
	if err == nil {
		t.Fatal("expected an error: the status write was refused after a robot was committed")
	}

	// The fleet order was created (that is the premise) ...
	created := backend.CreateRequests()
	if len(created) != 1 {
		t.Fatalf("CreateOrder calls = %d, want 1", len(created))
	}
	// ... and must have been cancelled again by the guard.
	cancelled := backend.CancelRequests()
	if len(cancelled) != 1 {
		t.Fatalf("CancelOrder calls = %d, want 1 — the committed robot was left flying", len(cancelled))
	}
	if cancelled[0] != created[0].OrderID {
		t.Errorf("cancelled %q, want the vendor order just created (%q)", cancelled[0], created[0].OrderID)
	}
	// The error must name the vendor id so an operator can find it.
	if !strings.Contains(err.Error(), created[0].OrderID) {
		t.Errorf("error %q does not name vendor order %q", err.Error(), created[0].OrderID)
	}
	// No dispatch announcement for a mission that is being torn down.
	if len(emitter.dispatched) != 0 {
		t.Errorf("dispatched events = %d, want 0 (order is terminal)", len(emitter.dispatched))
	}
	// And the cancel stands.
	persisted, _ := db.GetOrder(order.ID)
	if persisted.Status != StatusCancelled {
		t.Errorf("status = %q, want %q — the refused write must not have landed", persisted.Status, StatusCancelled)
	}
}

// TestDispatchToFleet_AlreadyTerminal_NeverCreatesFleetOrder pins the
// belt-and-braces half: an order that went terminal before the fleet call must
// not commit a robot at all. The post-create guard can only tear a mission
// down after the fact; this stops it being created. One GetOrder against a
// robot that has to be chased down in the fleet manager is a trade worth
// making on every dispatch.
func TestDispatchToFleet_AlreadyTerminal_NeverCreatesFleetOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	backend := testdb.NewTrackingBackend()
	d, emitter := newTestDispatcher(t, db, backend)

	order := &orders.Order{
		EdgeUUID:     "terminal-predispatch-1",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusQueued,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	order.Status = StatusQueued // stale snapshot the caller still holds
	_, terr := db.TerminalizeOrder(order.ID, StatusCancelled, "operator cancel")
	testutil.MustNoErr(t, terr, "cancel before dispatch")

	_, err := d.dispatchToFleetCore(order, storageNode, lineNode, Hand{})
	if err == nil {
		t.Fatal("expected refusal: the order was terminal before the fleet call")
	}
	if n := len(backend.CreateRequests()); n != 0 {
		t.Errorf("CreateOrder calls = %d, want 0 — a robot was committed for a cancelled order", n)
	}
	if n := len(backend.CancelRequests()); n != 0 {
		t.Errorf("CancelOrder calls = %d, want 0 — nothing should need tearing down", n)
	}
	if len(emitter.dispatched) != 0 {
		t.Errorf("dispatched events = %d, want 0", len(emitter.dispatched))
	}
}

func TestDispatchDirect_Retrieve(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	backend := testdb.NewTrackingBackend()
	d, emitter := newTestDispatcher(t, db, backend)

	// Create order at pending (simulates direct creation from UI/scanner)
	order := &orders.Order{
		EdgeUUID:     "direct-ret-1",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	vendorID, err := d.DispatchDirect(order, storageNode, lineNode)
	if err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}
	if vendorID == "" {
		t.Fatal("vendor order ID should be returned")
	}

	// Verify status bridged pending -> queued -> dispatched
	persisted, _ := db.GetOrder(order.ID)
	if persisted.Status != StatusDispatched {
		t.Errorf("status = %q, want %q", persisted.Status, StatusDispatched)
	}
	if persisted.VendorOrderID != vendorID {
		t.Errorf("vendor order ID = %q, want %q", persisted.VendorOrderID, vendorID)
	}

	// Verify fleet received the order
	fleetOrders := backend.Orders()
	if len(fleetOrders) != 1 {
		t.Fatalf("fleet orders = %d, want 1", len(fleetOrders))
	}
	// Verify the vendor order ID matches what DispatchDirect returned
	if _, ok := fleetOrders[vendorID]; !ok {
		t.Errorf("vendor ID %q not in fleet orders (keys: %v)", vendorID, fleetOrders)
	}

	// Verify dispatched event emitted
	if len(emitter.dispatched) != 1 {
		t.Fatalf("dispatched events = %d, want 1", len(emitter.dispatched))
	}
	if emitter.dispatched[0].vendorOrderID != vendorID {
		t.Errorf("emit vendor ID = %q, want %q", emitter.dispatched[0].vendorOrderID, vendorID)
	}
}

func TestDispatchDirect_FleetFailure(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	// Use failing backend to simulate fleet error
	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	order := &orders.Order{
		EdgeUUID:     "direct-fail-1",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	vendorID, err := d.DispatchDirect(order, storageNode, lineNode)
	if err == nil {
		t.Fatal("expected error from DispatchDirect with failing backend")
	}
	if vendorID != "" {
		t.Errorf("vendor ID = %q, want empty on failure", vendorID)
	}

	// THE ORDER IS LEFT ALIVE, and that is the contract now.
	//
	// This used to assert `failed` plus a fleet_failed event, because
	// DispatchDirect terminalized here. It cannot: a fleet that will not take an
	// order right now is congestion, and `failed` has no outgoing edges — so the
	// scanner's documented rollback ("override back to sourcing since this is a
	// transient fleet issue") was an illegal transition, logged and dropped, and
	// every fleet rejection killed the order. On a compound leg it took the dig
	// and its parent with it through the sibling cascade.
	//
	// What DispatchDirect owes its caller is an error and an order in a state the
	// caller can act on. The order never left the status it rests in: the hand
	// opened its ask, the refusal closed it and demoted the hand in one
	// transaction, and `dispatched` is written only on the fleet's yes. The scanner
	// parks it under fleet_unavailable (pending → queued) and retries. The bin-move door,
	// which has a person waiting, used to fail the row itself (that pin was
	// TestSubmitSpotRetrieveSpecific_DispatchFailureRollsBackClaim); since
	// "refactor(core): every Core door births its order through the planner and
	// one builder" it waits under fleet_unavailable too — see engine.CreateBinMove,
	// TestCreateBinMove_FleetRefusalQueues and
	// TestSubmitSpotRetrieveSpecific_FleetRefusalWaits.
	persisted, _ := db.GetOrder(order.ID)
	if protocol.IsTerminal(persisted.Status) {
		t.Errorf("status = %q — DispatchDirect terminalized, so no caller can dispose of the order "+
			"and a transient fleet refusal is permanent", persisted.Status)
	}
	if persisted.Status != StatusPending || persisted.AskedVendorOrderID != "" {
		t.Errorf("status = %q, ask %q; want %q with the ask closed — the disposition is the caller's, "+
			"and the order never left the status it rests in", persisted.Status, persisted.AskedVendorOrderID, StatusPending)
	}
	if persisted.VendorOrderID != "" {
		t.Errorf("vendor order ID = %q, want empty — the fleet never accepted it", persisted.VendorOrderID)
	}
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0 — failing is the caller's decision, not this function's",
			len(emitter.failed))
	}

	// The waiting caller's disposition parks it `queued` under its cause.
	order.Status = persisted.Status
	code, cause, params := FleetRefusalCause(err, order.DeliveryNode)
	d.DemoteAfterFleetRefusal(order, err, code, cause, params)
	after, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload order")
	if after.Status != StatusQueued || after.QueueCode != string(protocol.QueueFleetUnavailable) {
		t.Errorf("after the caller's demote: status %q code %q, want %q under %q",
			after.Status, after.QueueCode, StatusQueued, protocol.QueueFleetUnavailable)
	}
}

// TestDemoteAfterFleetRefusal_OnlyTheFirstRefusalTellsThePark: a fleet that
// refuses the same order on every pass tells its station one thing for the
// whole window: the first park's `queued` with its cause. The order never
// leaves the status it rests in while Core asks (its ask is a column, not a
// status), so a refusal after the first, under the same wait, writes no status
// and tells nothing. As built before, each pass told the hand's `dispatched` and
// the park's `queued` (two tells and two station writes per scanner pass for as
// long as the fleet refused: 300 passes for one held-bin order on the C1 rig).
func TestDemoteAfterFleetRefusal_OnlyTheFirstRefusalTellsThePark(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	tellToStations(db)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	order := &orders.Order{
		EdgeUUID:     "direct-fail-repeat",
		StationUID:   "edge.line1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		Quantity:     1,
		DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	for pass := 1; pass <= 3; pass++ {
		_, err := d.DispatchDirect(order, storageNode, lineNode)
		if err == nil {
			t.Fatalf("pass %d: expected a fleet refusal", pass)
		}
		code, cause, params := FleetRefusalCause(err, order.DeliveryNode)
		d.DemoteAfterFleetRefusal(order, err, code, cause, params)
		after, err := db.GetOrder(order.ID)
		testutil.MustNoErr(t, err, "reload order")
		if after.Status != StatusQueued || after.QueueCode != string(protocol.QueueFleetUnavailable) || after.AskedVendorOrderID != "" {
			t.Fatalf("pass %d: status %q code %q ask %q, want %q under %q with the ask closed", pass,
				after.Status, after.QueueCode, after.AskedVendorOrderID, StatusQueued, protocol.QueueFleetUnavailable)
		}
	}
	// Born pending at version 1: the first park is v2, and nothing after it.
	want := []string{"queued v2"}
	if got := stationTellsOf(t, db, "direct-fail-repeat"); strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("station tells over 3 refusals = %v, want %v", got, want)
	}
}

func TestHandleOrderRedirect_NonexistentDestNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	order := &orders.Order{
		EdgeUUID:      "redir-noexist",
		StationUID:    "edge.line1",
		Status:        StatusPending,
		SourceNode:    lineNode.Name,
		DeliveryNode:  lineNode.Name,
		VendorOrderID: "sg-123-test",
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	// The INSERT does not bind the vendor id: `dispatched` and its job land together.
	testdb.SeedDispatched(t, db, order.ID, order.VendorOrderID)

	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge.line1"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderRedirect(env, &protocol.OrderRedirect{
		OrderUUID:       "redir-noexist",
		NewDeliveryNode: "NONEXISTENT_NODE",
	})

	// Should enqueue error reply — order status unchanged
	persisted, _ := db.GetOrder(order.ID)
	if persisted.Status != StatusDispatched {
		t.Errorf("status = %q, want %q (unchanged)", persisted.Status, StatusDispatched)
	}
	msgs, err := db.ListPendingOutbox(10)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("expected error reply in outbox, got 0 messages")
	}
}

func TestHandleOrderRedirect_NoSourceNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	// Order with no source node set — redirect should fail
	order := &orders.Order{
		EdgeUUID:      "redir-nosrc",
		StationUID:    "edge.line1",
		Status:        StatusPending,
		DeliveryNode:  lineNode.Name,
		VendorOrderID: "sg-456-test",
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	// The INSERT does not bind the vendor id: `dispatched` and its job land together.
	testdb.SeedDispatched(t, db, order.ID, order.VendorOrderID)

	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	env := &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge.line1"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
	d.HandleOrderRedirect(env, &protocol.OrderRedirect{
		OrderUUID:       "redir-nosrc",
		NewDeliveryNode: lineNode.Name,
	})

	// Should enqueue error reply — "no source node for redirect"
	msgs, err := db.ListPendingOutbox(10)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("expected error reply in outbox, got 0 messages")
	}
}

// TestAllocator_ConstructedAndWired is the commit-5 smoke test: NewDispatcher wires
// the extracted Allocator with the dispatcher's own store, bin-manifest service, and
// debug logger, and DispatchPreparedComplex delegates the reserve/confirm to it.
// (Behavioral delegation is covered by the full reserve/confirm suite, which now
// calls d.allocator.reserveComplexPlan / reserveComplexSlots, and the hand that
// confirms them, takeComplexHand.)
func TestAllocator_ConstructedAndWired(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	if d.allocator == nil {
		t.Fatal("NewDispatcher did not construct the allocator")
	}
	if d.allocator.db != db {
		t.Error("allocator.db is not the dispatcher's store handle")
	}
	if d.allocator.binManifest != d.binManifest {
		t.Error("allocator.binManifest is not the dispatcher's bin-manifest service")
	}
	if d.allocator.dbg == nil {
		t.Error("allocator.dbg is nil — debug logging not wired")
	}
}

// TestHandleOrderCancel_CodedByWhoDecidedIt: an Edge cancel with no actor is a
// person's (operator_cancelled, as every Edge door was before the idle rule); one
// with protocol.CancelActorEdge is the Edge's own decision (abandoned, filed by
// the station itself).
func TestHandleOrderCancel_CodedByWhoDecidedIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, actor string
		code        protocol.TermCode
	}{
		{name: "a person at the station", code: protocol.TermOperatorCancelled},
		{name: "the Edge's idle rule", actor: protocol.CancelActorEdge, code: protocol.TermAbandoned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			order := &orders.Order{EdgeUUID: "uuid-coded", StationUID: "line-1", Status: StatusPending}
			db.CreateOrder(order)
			d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())
			d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: "uuid-coded",
				Reason: protocol.CancelReasonLineIdle, Actor: tc.actor})
			h, err := db.LatestOrderHistoryForStatus(order.ID, StatusCancelled)
			testutil.MustNoErr(t, err, "the cancelled row")
			if h == nil || h.Code != string(tc.code) {
				t.Fatalf("cancelled row = %+v, want code %q", h, tc.code)
			}
		})
	}
}

// TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs pins final brief 5b, one
// row of its table each. A station's cancel that asks (OrderCancel.Intent) is
// decided by Core on the order's row and where its cart is
// (store.DB.OrderTrips, 1b): an order not lifted or carried is cancelled (a
// station may stop a carrying robot) and answered by the write's own tell
// alone; a cart set down, also before its delivered write, is "cannot"; an
// order already cancelled is done, and nothing is told again; one that ended
// another way is "cannot"; a trip that cannot be read cancels. A "cannot" is
// one order.error, its sentence for a person, and nothing is written. Beside
// each row the same cancel not asking is today's door (1f: an older Edge,
// Kafka Direct), unchanged. Each case asserts what the station is told, the
// order's status, version and history after, the fleet stops, and the
// cancelled events with the status the engine's notice carries as
// PreviousStatus.
func TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs(t *testing.T) {
	t.Parallel()
	type line func(uuid string) string
	tell := func(v int) line {
		return func(uuid string) string {
			return fmt.Sprintf(`order.update to line-1: {"detail":"cancelled by operator","order_uuid":%q,"status":"cancelled","version":%d}`, uuid, v)
		}
	}
	reply := func(uuid string) string {
		return fmt.Sprintf(`order.cancelled to line-1: {"order_uuid":%q,"reason":"cancelled by operator"}`, uuid)
	}
	refusal := func(station, code, detail string) line {
		return func(uuid string) string {
			return fmt.Sprintf(`order.error to %s: {"detail":%q,"error_code":%q,"order_uuid":%q}`, station, detail, code, uuid)
		}
	}
	notFound := func(station string) line {
		return refusal(station, "not_found", "order not found or access denied")
	}
	setDown := func(clock string) line {
		return refusal("line-1", protocol.CancelRefusedSetDown, "Not cancelled: its cart was set down at LINE1-IN on Nov 25 at "+
			clock+" CST. Confirm it at the station.")
	}
	// The ending's detail is not in the sentence (brief G D, R146a): it stays
	// on the ending's history row, which each row's ending writes.
	ended := func(status string) line {
		return refusal("line-1", protocol.CancelRefusedEnded, "Not cancelled: the order had already ended, "+status+
			" on Nov 25 at 08:35 CST.")
	}
	type answer struct {
		told  []line          // what the station is told, in order
		after protocol.Status // the order's status after; "" for no order
		stops int             // fleet jobs the cancel stops
		from  protocol.Status // the cancelled event's PreviousStatus; "" for none
	}
	for _, c := range []struct {
		row, shape string
		station    string // who sends the cancel; "" is the order's own station
		asking     answer // final brief 5b
		notAsking  answer // today's door, 1f
		// kept is an ended order's detail, which its ending's history row
		// keeps and the refusal's sentence leaves out (R146a).
		kept string
	}{
		{row: "not found",
			asking:    answer{told: []line{notFound("line-1")}},
			notAsking: answer{told: []line{notFound("line-1")}}},
		{row: "not owned", shape: "not lifted", station: "line-2",
			asking:    answer{told: []line{notFound("line-2")}, after: StatusDispatched},
			notAsking: answer{told: []line{notFound("line-2")}, after: StatusDispatched}},
		{row: "not lifted", shape: "not lifted",
			asking:    answer{told: []line{tell(2)}, after: StatusCancelled, stops: 1, from: StatusDispatched},
			notAsking: answer{told: []line{tell(2), reply}, after: StatusCancelled, stops: 1, from: StatusDispatched}},
		{row: "carried", shape: "carried",
			asking:    answer{told: []line{tell(3)}, after: StatusCancelled, stops: 1, from: StatusInTransit},
			notAsking: answer{told: []line{tell(3), reply}, after: StatusCancelled, stops: 1, from: StatusInTransit}},
		{row: "set down before its delivered write", shape: "landed",
			asking:    answer{told: []line{setDown("08:31")}, after: StatusInTransit},
			notAsking: answer{told: []line{tell(3), reply}, after: StatusCancelled, stops: 1, from: StatusInTransit}},
		{row: "set down and delivered", shape: "delivered",
			asking:    answer{told: []line{setDown("08:32")}, after: StatusDelivered},
			notAsking: answer{told: []line{tell(4), reply}, after: StatusCancelled, stops: 1, from: StatusDelivered}},
		{row: "already cancelled", shape: "cancelled",
			asking:    answer{after: StatusCancelled},
			notAsking: answer{after: StatusCancelled}},
		{row: "ended confirmed", shape: "confirmed",
			asking:    answer{told: []line{ended("confirmed")}, after: StatusConfirmed},
			notAsking: answer{told: []line{reply}, after: StatusConfirmed}, kept: "receipt: confirmed, count: 1"},
		{row: "ended failed", shape: "failed",
			asking:    answer{told: []line{ended("failed")}, after: StatusFailed},
			notAsking: answer{told: []line{reply}, after: StatusFailed}, kept: "the fleet failed the order"},
		{row: "ended skipped", shape: "skipped",
			asking:    answer{told: []line{ended("skipped")}, after: StatusSkipped},
			notAsking: answer{told: []line{reply}, after: StatusSkipped}, kept: "no bins at any pickup node"},
		{row: "trip unreadable", shape: "unreadable",
			asking:    answer{told: []line{tell(2)}, after: StatusCancelled, stops: 1, from: StatusDispatched},
			notAsking: answer{told: []line{tell(2), reply}, after: StatusCancelled, stops: 1, from: StatusDispatched}},
	} {
		for _, asking := range []bool{true, false} {
			want := c.notAsking
			name := c.row + ", not asking"
			if asking {
				want, name = c.asking, c.row+", asking"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newTwiceRig(t)
				r.d.SetPlantZone(plantZone(t))
				uuid := "hoc-" + strings.ReplaceAll(name, " ", "-")
				var before *orders.Order
				var history int
				if c.shape != "" {
					before = plainCancelOrder(t, r, uuid, c.shape)
					history = len(historyOf(t, r, before.ID))
				}
				env := testEnvelope()
				env.ID, env.Type = "env-"+uuid, protocol.TypeOrderCancel
				if c.station != "" {
					env.Src.Station = c.station
				}
				mark, stopped, events := outboxMark(t, r.db), len(r.backend.CancelRequests()), len(r.e.cancelledFrom)

				r.d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: uuid, Reason: "cancelled by operator",
					Intent: asking})

				var told []string
				for _, l := range want.told {
					told = append(told, l(uuid))
				}
				assertTold(t, "what the station is told", toldSince(t, r.db, mark), told)
				// Every order.error answers the asking envelope: its CorID is that
				// envelope's ID, by which the station knows what it answers.
				msgs, err := r.db.ListPendingOutbox(500)
				testutil.MustNoErr(t, err, "list outbox")
				for _, m := range msgs {
					var sent protocol.Envelope
					testutil.MustNoErr(t, json.Unmarshal(m.Payload, &sent), "unmarshal envelope")
					if m.ID > mark && m.MsgType == protocol.TypeOrderError && sent.CorID != env.ID {
						t.Errorf("the order.error answers %q, want the cancel's envelope %q", sent.CorID, env.ID)
					}
				}
				if n := len(r.backend.CancelRequests()) - stopped; n != want.stops {
					t.Errorf("the cancel stopped %d fleet job(s), want %d", n, want.stops)
				}
				if got := strings.Join(r.e.cancelledFrom[events:], ","); got != string(want.from) {
					t.Errorf("cancelled events from %q, want %q", got, want.from)
				}
				if before == nil {
					return
				}
				got := testdb.AssertOrderStatus(t, r.db, uuid, want.after)
				if want.after != before.Status {
					return
				}
				if got != nil && got.Version != before.Version {
					t.Errorf("the order's version moved %d -> %d: an answer that ends nothing writes nothing",
						before.Version, got.Version)
				}
				if n := len(historyOf(t, r, before.ID)); n != history {
					t.Errorf("history rows %d -> %d: an answer that ends nothing writes nothing", history, n)
				}
				if c.kept != "" {
					h, err := r.db.LatestOrderHistoryForStatus(before.ID, before.Status)
					testutil.MustNoErr(t, err, "the ending's history row")
					if h == nil || h.Detail != c.kept {
						t.Errorf("the ending's history row reads %+v, want its detail %q kept there", h, c.kept)
					}
				}
			})
		}
	}
}
