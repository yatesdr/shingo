package fulfillment

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/stationlog"
)

// These tests drive the scanner's control flow, the branches of Scanner.fulfill
// up to and including dispatch. Source finding is dispatch.SourceFinder's
// (dispatch/source_finder_test.go pins the tier cascade): the scanner holds the
// finder behind BinFinder, so these tests drive a fakeFinder returning a canned
// outcome and assert what the scanner does around it: the hold, the wait, the
// dispatch and the held-bin short-circuit.

// stubLifecycle implements the narrow Lifecycle interface for tests by writing
// the park through to the fake store's UpdateOrderStatus (kept on the fake though
// it's no longer a Store method), so tests assert against statusUpdates.
type stubLifecycle struct {
	db *fakeStore
}

func (s stubLifecycle) Park(ord *orders.Order, _ string) error {
	if err := s.db.UpdateOrderStatus(ord.ID, string(protocol.StatusQueued), ord.QueueReason); err != nil {
		return err
	}
	ord.Status = protocol.StatusQueued
	return nil
}

// fakeFinder stubs BinFinder: it records each call and returns a canned outcome.
type fakeFinder struct {
	result dispatch.SourceResult
	calls  []fakeFinderCall
}

type fakeFinderCall struct {
	orderID int64
	intent  dispatch.Intent
}

func (f *fakeFinder) FindSource(order *orders.Order, intent dispatch.Intent) dispatch.SourceResult {
	f.calls = append(f.calls, fakeFinderCall{orderID: order.ID, intent: intent})
	return f.result
}

// waitFinder returns a finder whose FindSource reports a wait under the given
// queue code and params, which the sentence is generated from.
func waitFinder(code protocol.QueueCode, params dispatch.QueueParams) *fakeFinder {
	return &fakeFinder{result: dispatch.SourceResult{
		Outcome:     dispatch.OutcomeWait,
		QueueCode:   code,
		QueueCause:  "finder-test",
		QueueParams: params,
	}}
}

func foundFinder(binID int64, nodeName string) *fakeFinder {
	return &fakeFinder{result: dispatch.SourceResult{
		Outcome: dispatch.OutcomeFound,
		Bin:     &bins.Bin{ID: binID},
		Node:    &nodes.Node{ID: 900 + binID, Name: nodeName},
	}}
}

// recordingDispatcher records what the scanner asks of dispatch, and refuses on
// the toggles below.
type recordingDispatcher struct {
	directCalls []directCall
	directErr   error

	// reserveErr, when set, makes ReserveStorageDropoff fail — drives the slot-
	// reserve conflict requeue on both the plain and held-bin paths.
	reserveErr error

	// confirmCalls records each hand's confirm (DispatchHand's slot and bin legs);
	// confirmErr makes the hand refuse at its bin leg — the confirm-failure park.
	confirmCalls []confirmCall
	confirmErr   error

	// reshuffleCalls records orders the scanner asked to reshuffle on replay;
	// reshuffleErr drives the transient-vs-structural disposition.
	reshuffleCalls []int64
	reshuffleErr   error

	// laneConflict makes the hand refuse at its lane leg (a mouth conflict);
	// releaseLaneCalls counts ReleaseLanesForOrder calls, which the scanner makes none of.
	laneConflict     bool
	releaseLaneCalls int
	entryKinds       []dispatch.EntryKind

	// demoteCalls records each trip through the one fleet-refusal door.
	demoteCalls []demoteCall

	// skipCalls records each order the scanner ended as skipped.
	skipCalls []int64
	// skipDetails is what each was ended with.
	skipDetails []string

	// backToGroup names the group BackToGroupOnSlotBlock re-aims an order at, by
	// id; an order not named stays parked. backCalls records each ask's cause.
	backToGroup map[int64]string
	backCalls   []dispatch.QueueCause
}

func (d *recordingDispatcher) BackToGroupOnSlotBlock(o *orders.Order, block dispatch.CapacityBlock) string {
	d.backCalls = append(d.backCalls, block.Cause)
	group := d.backToGroup[o.ID]
	if group != "" {
		o.DeliveryNode = group
	}
	return group
}

// demoteCall records one fleet refusal reaching the door: whose, and under what
// name it was parked.
type demoteCall struct {
	orderID int64
	code    string
	cause   string
}

// confirmCall records one Rule-1 confirm-at-dispatch: the order, the bin, and the
// resolved source/dest nodes (so tests can assert slot-vs-line dest routing).
type confirmCall struct {
	orderID int64
	binID   int64
	source  string
	dest    string
}

type directCall struct {
	orderID    int64
	sourceNode string
	destNode   string
}

func (d *recordingDispatcher) SkipOrder(o *orders.Order, code, detail string) {
	d.skipCalls = append(d.skipCalls, o.ID)
	d.skipDetails = append(d.skipDetails, detail)
}

func (d *recordingDispatcher) DispatchDirect(o *orders.Order, src, dst *nodes.Node) (string, error) {
	d.directCalls = append(d.directCalls, directCall{orderID: o.ID, sourceNode: src.Name, destNode: dst.Name})
	if d.directErr != nil {
		return "", d.directErr
	}
	return "V-1", nil
}

func (d *recordingDispatcher) DispatchPreparedComplex(*orders.Order) error {
	panic("recordingDispatcher: complex path not expected in this test")
}
func (d *recordingDispatcher) WaitLines() *dispatch.WaitLines { return nil }

// ReserveStorageDropoff honors reserveErr so the reserve-refusal requeue is
// exercisable here; the node-driven reserve is also covered end-to-end in the
// dispatch package's docker tests. On success it returns the destination the
// order names, which is the real contract: not refused ⇒ non-nil settled node.
//
// THE SEAM CLASSIFIES reserveErr THROUGH THE REAL MAPPER rather than picking a
// cause of its own. A stub that returned a hardcoded cause could not tell a test
// anything about which cause a given failure earns — which is exactly what a
// hard DB error getting parked as "slot contended" was.
func (d *recordingDispatcher) ReserveStorageDropoff(o *orders.Order) dispatch.StorageDropoff {
	if d.reserveErr != nil {
		return dispatch.RefuseStorageDropoffForTest(d.reserveErr)
	}
	return dispatch.StorageDropoff{Node: &nodes.Node{Name: o.DeliveryNode}}
}

// DispatchHand models the real one's outcomes in the order the hand takes its
// legs: it records the confirm (slot and bin), refuses at the bin leg on
// confirmErr, refuses at the lane leg on laneConflict (a mouth conflict inside
// the hand), and otherwise dispatches through DispatchDirect's recorder. A
// refusal is a *dispatch.HandRefusal carrying the cause the real hand uses for
// that leg, so the scanner's park is exercised against production vocabulary.
func (d *recordingDispatcher) DispatchHand(o *orders.Order, binID int64, src, dst *nodes.Node) (string, error) {
	d.confirmCalls = append(d.confirmCalls, confirmCall{orderID: o.ID, binID: binID, source: src.Name, dest: dst.Name})
	if d.confirmErr != nil {
		return "", &dispatch.HandRefusal{OrderID: o.ID, Leg: dispatch.HandLegBin,
			Code: protocol.QueueWaitingForMaterial, Cause: dispatch.CauseClaimFailed, Err: d.confirmErr}
	}
	if d.laneConflict {
		return "", &dispatch.HandRefusal{OrderID: o.ID, Leg: dispatch.HandLegLane,
			Code: protocol.QueueStorageRearranging, Cause: dispatch.CauseLaneHeldTraffic, Lane: "LANE-X",
			Err: errors.New("mouth conflict")}
	}
	return d.DispatchDirect(o, src, dst)
}

func (d *recordingDispatcher) DropStoredPlan(*orders.Order) error { return nil }

// AdmitLanesForOrder / ReleaseLanesForOrder: lane admission admits every lane at
// dispatch (the gate owns the entry), so the fake admits. A mouth conflict is the
// hand's (above).
func (d *recordingDispatcher) AdmitLanesForOrder(_ *orders.Order, _, _ *nodes.Node, kind dispatch.EntryKind) (bool, dispatch.QueueCause, string, error) {
	d.entryKinds = append(d.entryKinds, kind)
	return true, "", "", nil
}
func (d *recordingDispatcher) ReleaseLanesForOrder(int64) error { d.releaseLaneCalls++; return nil }

// DemoteAfterFleetRefusal records the one door a fleet refusal goes through. The
// scanner releases nothing of its own, so what these tests can assert about a
// refusal is that the door was called, with which cause.
func (d *recordingDispatcher) DemoteAfterFleetRefusal(o *orders.Order, _ error, code protocol.QueueCode, cause dispatch.QueueCause, _ dispatch.QueueParams) {
	d.demoteCalls = append(d.demoteCalls, demoteCall{orderID: o.ID, code: string(code), cause: string(cause)})
	o.Status = protocol.StatusQueued
	o.QueueCode, o.QueueCause = string(code), string(cause)
}
func (d *recordingDispatcher) PostFindHook() {}

func (d *recordingDispatcher) PlanBuriedReshuffle(o *orders.Order, _ *dispatch.BuriedError) error {
	d.reshuffleCalls = append(d.reshuffleCalls, o.ID)
	return d.reshuffleErr
}

// newTestScanner wires a scanner whose finder always waits and whose dispatcher
// is nil — for the pre-finder branches (cancelled, in-flight, dest occupied,
// empty-payload guard) that never reach dispatch. failFn t.Errorf's on any call
// so a guard regression fails the test automatically.
func newTestScanner(t *testing.T, f *fakeStore) *Scanner {
	t.Helper()
	return newScannerWith(t, f, waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"}), nil,
		func(orderID int64, code, detail string) {
			t.Errorf("unexpected failFn call: order=%d code=%s detail=%s", orderID, code, detail)
		})
}

func newScannerWith(t *testing.T, f *fakeStore, finder BinFinder, dispatcher Dispatcher, failFn func(int64, string, string)) *Scanner {
	t.Helper()
	return NewScanner(
		f,
		dispatcher,
		stubLifecycle{db: f},
		finder,
		f, // claimer
		func(string, string, any) error { return nil },
		failFn,
		t.Logf,
		nil,
	)
}

// seedQueuedRetrieve installs a simple retrieve order and its delivery node.
func seedQueuedRetrieve(f *fakeStore, orderID int64, deliveryNode string) *orders.Order {
	order := &orders.Order{
		ID:           orderID,
		Status:       protocol.StatusQueued,
		PayloadCode:  "PN-123",
		DeliveryNode: deliveryNode,
	}
	f.queued = append(f.queued, order)
	f.ordersByID[orderID] = order
	f.nodesByDot[deliveryNode] = &nodes.Node{ID: 100, Name: deliveryNode, Zone: "ZONE-A"}
	return order
}

// ── scan() branches ─────────────────────────────────────────────────

func TestScanner_RunOnce_NoQueuedOrders(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	s := newTestScanner(t, f)

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce with no queued orders: got %d, want 0", got)
	}
}

func TestScanner_ListQueuedOrders_ErrorReturnsZero(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	f.errListQueued = errors.New("db down")
	s := newTestScanner(t, f)

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce when ListQueuedOrders errors: got %d, want 0", got)
	}
}

// ── tryFulfill() pre-finder branches ─────────────────────────────────

func TestScanner_TryFulfill_OrderCancelledBetweenListAndFetch(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 1, "dest-01")
	f.ordersByID[order.ID] = &orders.Order{ID: order.ID, Status: protocol.StatusCancelled}
	s := newTestScanner(t, f)

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (order cancelled mid-scan)", got)
	}
}

func TestScanner_TryFulfill_InFlightDeliveryNode_Skipped(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	seedQueuedRetrieve(f, 2, "dest-02")
	f.inFlightAt["dest-02"] = 1 // another order already heading there
	s := newTestScanner(t, f)

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (in-flight delivery blocks)", got)
	}
}

func TestScanner_TryFulfill_DestNodeHasBin_Skipped(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	seedQueuedRetrieve(f, 3, "dest-03")
	f.binsAtNode[100] = 1
	s := newTestScanner(t, f)

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (dest node occupied)", got)
	}
}

// A blank payload on a plain retrieve is a construction bug — route through failFn.
func TestScannerScanForRetrieve_FailsCleanlyOnEmptyPayload(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 4, "dest-04")
	order.PayloadCode = "" // no payload = nothing to source

	var failCalls []struct {
		orderID int64
		code    string
		detail  string
	}
	s := newScannerWith(t, f, waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"}), nil, func(orderID int64, code, detail string) {
		failCalls = append(failCalls, struct {
			orderID int64
			code    string
			detail  string
		}{orderID, code, detail})
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (empty payload)", got)
	}
	if len(failCalls) != 1 {
		t.Fatalf("failFn should be called exactly once for empty payload, got %d", len(failCalls))
	}
	if fc := failCalls[0]; fc.orderID != order.ID || fc.code != "structural" || !strings.Contains(fc.detail, "empty payload_code") {
		t.Errorf("failFn call = %+v, want order %d code=structural detail~empty payload_code", fc, order.ID)
	}
}

// ── tryFulfill() finder-driven branches ──────────────────────────────

// retrieve_empty routes to the finder with IntentEmpty; a Wait leaves the order
// queued (no claim, no failFn).
func TestScanner_TryFulfill_RetrieveEmpty_FinderWaits_StaysQueued(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 5, "dest-05")
	order.OrderType = protocol.OrderTypeRetrieveEmpty
	order.SourceIntent = dispatch.SourceIntentEmpty // intent is data, set at intake
	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Kind: "empty", Payload: "PN-123"})
	s := newTestScanner(t, f)
	s.finder = finder // finder is white-box accessible in-package

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (no empty bin)", got)
	}
	if len(finder.calls) != 1 || finder.calls[0].intent != dispatch.IntentEmpty {
		t.Fatalf("finder should be called once with IntentEmpty, got %+v", finder.calls)
	}
}

// TestScanner_AFinderWaitSaysItsLineOncePerWait: the scanner asks a waiting
// order's source again on every pass, and says the finder's wait once per wait
// (dispatch.WaitLines), not once per pass: five passes on one wait say one line,
// and a new wait says one more. The finder says nothing of its own
// (dispatch's TestFindSource_AGroupWithNoEmptyIsNotSaidOnEveryPass).
func TestScanner_AFinderWaitSaysItsLineOncePerWait(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 5, "dest-05")
	order.OrderType = protocol.OrderTypeRetrieveEmpty
	order.SourceIntent = dispatch.SourceIntentEmpty
	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Kind: "empty", Group: "GRP-A"})
	said := 0
	s := NewScanner(f, &waitLinesDispatcher{}, stubLifecycle{db: f}, finder, f,
		func(string, string, any) error { return nil }, func(int64, string, string) {}, t.Logf,
		func(format string, args ...any) {
			if strings.Contains(fmt.Sprintf(format, args...), "order 5 waits for its source") {
				said++
			}
		})
	passes := func(n, want int, when string) {
		t.Helper()
		for i := 0; i < n; i++ {
			s.RunOnce()
		}
		if said != want {
			t.Fatalf("%s: the wait was said %d times in all, want %d", when, said, want)
		}
	}
	passes(5, 1, "five passes on one wait")
	finder.result.QueueCause = "finder-test-2"
	passes(3, 2, "a new wait, then three passes on it")
}

// waitLinesDispatcher is recordingDispatcher with a WaitLines that remembers.
type waitLinesDispatcher struct {
	recordingDispatcher
	lines dispatch.WaitLines
}

func (d *waitLinesDispatcher) WaitLines() *dispatch.WaitLines { return &d.lines }

// A retrieve_empty carries a blank payload legitimately (agnostic empty request);
// the empty-payload guard must NOT fire — the order must reach the finder.
func TestScanner_TryFulfill_RetrieveEmpty_BlankPayload_ReachesFinder(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 9, "dest-09")
	order.OrderType = protocol.OrderTypeRetrieveEmpty
	order.SourceIntent = dispatch.SourceIntentEmpty // intent is data, set at intake
	order.PayloadCode = ""                          // blank is legitimate here
	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Kind: "empty", Payload: "PN-123"})
	s := newTestScanner(t, f)
	s.finder = finder

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (no empty → stays queued)", got)
	}
	if len(finder.calls) != 1 || finder.calls[0].intent != dispatch.IntentEmpty {
		t.Fatalf("blank retrieve_empty must reach the finder with IntentEmpty (guard must not fire), got %+v", finder.calls)
	}
}

// TestScanner_TryFulfill_PayloadlessMove_ReachesFinder pins that a payload-less
// move does not trip the empty-payload guard: it reaches the finder (IntentFull)
// and no failFn fires.
//
// Scar: the guard once fired for an empty or a move, failing as "cannot match a
// source bin" an order that had only to wait for its bin.
func TestScanner_TryFulfill_PayloadlessMove_ReachesFinder(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 15, "dest-15")
	order.OrderType = protocol.OrderTypeMove
	order.SourceIntent = dispatch.SourceIntentLocal // intent is data, set at intake
	order.PayloadCode = ""
	order.SourceNode = "MOVE-SRC"
	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123", Destination: "MOVE-SRC"})
	s := newTestScanner(t, f) // its failFn t.Errorf's on any call
	s.finder = finder

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (finder waits)", got)
	}
	if len(finder.calls) != 1 || finder.calls[0].intent != dispatch.IntentFull {
		t.Fatalf("payload-less move must reach the finder with IntentFull (guard exempt), got %+v", finder.calls)
	}
}

func TestScanner_TryFulfill_Retrieve_FinderWaits_Skipped(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	seedQueuedRetrieve(f, 6, "dest-06")
	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"})
	s := newTestScanner(t, f)
	s.finder = finder

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (no source bin)", got)
	}
	if len(f.queueReasons) != 1 {
		t.Fatalf("queue_reason should record the finder's wait, got %v", f.queueReasons)
	}
	qr := f.queueReasons[0]
	if qr.Code != string(protocol.QueueWaitingForMaterial) {
		t.Errorf("queue_code = %q, want waiting_for_material", qr.Code)
	}
	if qr.Reason != "Waiting for material: PN-123" {
		t.Errorf("queue_reason sentence = %q, want the generated material sentence", qr.Reason)
	}
}

// Under Rule 1 (soft until complete), a simple order whose bin SOFT-ACQUIRE fails
// (a lost reservation race) waits and records NO hard claim. Status trail: none
// (the order was queued and stays queued). The queue code is waiting_for_material
// (lock-race).
func TestScannerSimpleSoftReserveFailStaysQueued(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	seedQueuedRetrieve(f, 7, "dest-07")
	f.errReserveBin = errors.New("reservation conflict: bin held by another order")
	dispatcher := &recordingDispatcher{}
	s := newScannerWith(t, f, foundFinder(42, "src-07"), dispatcher, func(int64, string, string) {})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (soft-reserve race)", got)
	}
	if len(dispatcher.confirmCalls) != 0 {
		t.Errorf("confirm-at-dispatch must not run when the soft reserve failed: %+v", dispatcher.confirmCalls)
	}
	if len(f.queueReasons) == 0 || f.queueReasons[len(f.queueReasons)-1].Code != string(protocol.QueueWaitingForMaterial) {
		t.Fatalf("queue_code on soft-reserve fail = %v, want waiting_for_material (lock-race)", f.queueReasons)
	}
	for _, u := range f.statusUpdates {
		if u.Status != string(protocol.StatusQueued) {
			t.Fatalf("status trail on soft-reserve fail must stay in queued, got %v", f.statusUpdates)
		}
	}
}

// TestScanner_TryFulfill_DestNodeLookupFails_RequeuesNoBinAcquired: the
// destination is settled before the bin is acquired (slot first), so one that
// names no node waits holding no bin, under waiting_for_slot with a
// sentence that names the destination. Status trail: none (it stays queued).
//
// Scar: this failure once parked under waiting_for_material only to refresh the
// row, which pointed the operator at inventory for a delivery-node lookup.
func TestScanner_TryFulfill_DestNodeLookupFails_RequeuesNoBinAcquired(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	// dest-09 is intentionally NOT registered: the capacity gate treats the lookup
	// miss as "not blocked" (passes), then the settle refuses it and the scanner
	// requeues BEFORE acquiring a bin.
	order := &orders.Order{ID: 9, Status: protocol.StatusQueued, PayloadCode: "PN-123", DeliveryNode: "dest-09"}
	f.queued = append(f.queued, order)
	f.ordersByID[9] = order
	dispatcher := &recordingDispatcher{reserveErr: dispatch.ErrNoSuchDrop}
	s := newScannerWith(t, f, foundFinder(44, "src-09"), dispatcher, func(int64, string, string) {})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (dest lookup failed before acquire)", got)
	}
	if len(f.reservedBins) != 0 {
		t.Errorf("dest-fail must happen BEFORE any bin acquire: reservedBins=%v", f.reservedBins)
	}
	if len(dispatcher.confirmCalls) != 0 {
		t.Errorf("dest-fail must not reach the hand, which takes the hard claim: %+v", dispatcher.confirmCalls)
	}
	// A destination failure: waiting_for_slot, with the "cannot be resolved" sentence.
	if len(f.queueReasons) == 0 {
		t.Fatalf("dest-fail must record a queue reason; got none")
	}
	last := f.queueReasons[len(f.queueReasons)-1]
	if last.Code != string(protocol.QueueWaitingForSlot) {
		t.Fatalf("queue_code on dest-fail = %q, want waiting_for_slot", last.Code)
	}
	if !strings.Contains(last.Reason, "cannot be resolved") {
		t.Errorf("dest-fail sentence must say the destination cannot be resolved, got %q", last.Reason)
	}
	if strings.Contains(last.Reason, "material") {
		t.Errorf("dest-fail sentence must not point the operator at material, got %q", last.Reason)
	}
	for _, u := range f.statusUpdates {
		if u.Status != string(protocol.StatusQueued) {
			t.Fatalf("status trail on dest-fail must stay in queued, got %v", f.statusUpdates)
		}
	}
}

// A queued store dispatches the bin it already holds — no finder call, no second
// claim.
func TestStoreReplayDispatchesOwnClaimedBin(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	binID := int64(77)
	order := &orders.Order{
		ID:     4,
		Status: protocol.StatusQueued,
		// The type is incidental: the branch under test keys on the held cart,
		// not on the order type. Kept as the literal because "store" is no
		// longer a kind of order — it was the resolver direction, and it now
		// has its own type.
		OrderType:    protocol.OrderType("store"),
		SourceNode:   "STORE-SRC",
		DeliveryNode: "STORE-DEST",
	}
	order.HoldFromBirth(binID)
	f.queued = append(f.queued, order)
	f.ordersByID[4] = order
	f.nodesByDot["STORE-SRC"] = &nodes.Node{ID: 500, Name: "STORE-SRC"}
	f.nodesByDot["STORE-DEST"] = &nodes.Node{ID: 501, Name: "STORE-DEST"} // empty → gate passes

	finder := waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"})
	dispatcher := &recordingDispatcher{}
	s := newScannerWith(t, f, finder, dispatcher, func(int64, string, string) {})

	if got := s.RunOnce(); got != 1 {
		t.Fatalf("RunOnce: got %d, want 1 (store dispatched)", got)
	}
	if len(finder.calls) != 0 {
		t.Errorf("store must NOT consult the finder (it owns its bin): %+v", finder.calls)
	}
	if len(dispatcher.confirmCalls) != 1 || dispatcher.confirmCalls[0].binID != binID {
		t.Errorf("the hand must claim the store's own bin %d and no other: %+v", binID, dispatcher.confirmCalls)
	}
	if len(dispatcher.directCalls) != 1 || dispatcher.directCalls[0].orderID != 4 ||
		dispatcher.directCalls[0].sourceNode != "STORE-SRC" || dispatcher.directCalls[0].destNode != "STORE-DEST" {
		t.Errorf("store dispatch: got %+v, want one DispatchDirect(order 4, STORE-SRC → STORE-DEST)", dispatcher.directCalls)
	}
}

// ── the scan set {pending, queued} ──────────────────

// The scan set is the acquiring set, {pending, queued}. A complex order born
// `pending` is asked — DispatchPreparedComplex's entry guard accepts IsAcquiring —
// and a simple order waiting in `queued` with a held bin reuses it.
func TestScannerRetriesAnAcquiringOrder(t *testing.T) {
	t.Parallel()

	t.Run("complex pending order is asked", func(t *testing.T) {
		f := newFakeStore()
		dispatcher := &stubDispatcher{}
		s := newTestScannerWithDispatcher(t, f, dispatcher)
		f.nodesByDot["LINE_01"] = &nodes.Node{ID: 7, Name: "LINE_01"}
		order := &orders.Order{
			ID: 42, Status: protocol.StatusPending, OrderType: protocol.OrderTypeComplex,
			// Production complex orders are stamped coordinated at intake (IsCoordinated
			// reads the Coordinated column, not StepsJSON).
			Coordinated:  true,
			StepsJSON:    `[{"action":"pickup","node":"SRC"},{"action":"dropoff","node":"LINE_01"}]`,
			DeliveryNode: "LINE_01", PayloadCode: "PN-X",
		}
		f.queued = append(f.queued, order)
		f.ordersByID[42] = order

		if got := s.RunOnce(); got != 1 {
			t.Fatalf("RunOnce: got %d, want 1 (pending complex order asked)", got)
		}
		if len(dispatcher.preparedCalls) != 1 || dispatcher.preparedCalls[0] != 42 {
			t.Errorf("DispatchPreparedComplex calls = %v, want [42]", dispatcher.preparedCalls)
		}
	})

	// A simple order re-entered while holding its bin reuses it: the finder is not
	// consulted and no second bin is claimed (the length-1 idempotency).
	t.Run("simple queued order with a held bin reuses it (idempotent, no re-find)", func(t *testing.T) {
		f := newFakeStore()
		finder := foundFinder(88, "src-x") // must NOT be consulted — the bin is already held
		dispatcher := &recordingDispatcher{}
		s := newScannerWith(t, f, finder, dispatcher, nil)
		f.nodesByDot["dest-x"] = &nodes.Node{ID: 100, Name: "dest-x"}
		f.nodesByDot["src-held"] = &nodes.Node{ID: 101, Name: "src-held"}
		heldBin := int64(55)
		order := &orders.Order{
			ID: 43, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeRetrieve,
			SourceNode: "src-held", DeliveryNode: "dest-x", PayloadCode: "PN-X",
		}
		order.HoldFromBirth(heldBin)
		f.queued = append(f.queued, order)
		f.ordersByID[43] = order

		if got := s.RunOnce(); got != 1 {
			t.Fatalf("RunOnce: got %d, want 1 (held-bin queued order dispatches, no re-find)", got)
		}
		if len(finder.calls) != 0 {
			t.Errorf("a held-bin order must NOT consult the finder (length-1 idempotency): %+v", finder.calls)
		}
		if len(dispatcher.confirmCalls) != 1 || dispatcher.confirmCalls[0].binID != heldBin {
			t.Errorf("the hand must claim the held bin %d and no second bin: %+v", heldBin, dispatcher.confirmCalls)
		}
		if len(dispatcher.directCalls) != 1 || dispatcher.directCalls[0].orderID != 43 {
			t.Errorf("DispatchDirect calls = %+v, want one for order 43", dispatcher.directCalls)
		}
	})
}

// TestScanner_AParkedStoreWhoseChosenSlotFilledChoosesAgain: a plain move its
// gate parks on the slot it names, now holding a bin, is asked of the dispatcher
// (BackToGroupOnSlotBlock); re-aimed, the scanner gates the group it names, which
// has room, and the order leaves the slot's wait. Declined, it stays parked on
// the slot, as before.
func TestScanner_AParkedStoreWhoseChosenSlotFilledChoosesAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		reaim     bool
		wantNode  string
		wantCause dispatch.QueueCause
	}{
		{"the slot Core chose goes back to its group", true, "GRP", ""},
		{"a slot nobody may re-choose keeps the order parked", false, "SLOT_A", dispatch.CauseDropoffOccupied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeStore()
			grpID := int64(500)
			f.nodesByDot["GRP"] = &nodes.Node{ID: grpID, Name: "GRP", IsSynthetic: true, NodeTypeCode: protocol.NodeClassNGRP, Enabled: true}
			slotA := &nodes.Node{ID: 501, Name: "SLOT_A", ParentID: &grpID, Enabled: true}
			slotB := &nodes.Node{ID: 502, Name: "SLOT_B", ParentID: &grpID, Enabled: true}
			f.nodesByDot["SLOT_A"], f.nodesByDot["SLOT_B"] = slotA, slotB
			f.childrenByParent = map[int64][]*nodes.Node{grpID: {slotA, slotB}}
			f.binsAtNode[slotA.ID] = 1 // another order's empty landed on the slot this one names
			order := &orders.Order{ID: 77, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeMove,
				PayloadCode: "PN-123", SourceNode: "LOADER_A", DeliveryNode: "SLOT_A",
				SourceIntent: dispatch.SourceIntentLocal, QueueCode: string(protocol.QueueWaitingForSlot),
				QueueCause: string(dispatch.CauseDropoffOccupied)}
			f.queued = append(f.queued, order)
			f.ordersByID[order.ID] = order
			d := &recordingDispatcher{}
			if tc.reaim {
				d.backToGroup = map[int64]string{order.ID: "GRP"}
			}
			s := newScannerWith(t, f, waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"}), d,
				func(id int64, code, detail string) { t.Errorf("unexpected fail: order=%d %s %s", id, code, detail) })

			s.RunOnce()

			if len(d.backCalls) != 1 || d.backCalls[0] != dispatch.CauseDropoffOccupied {
				t.Fatalf("the dispatcher was asked %v, want once with %s", d.backCalls, dispatch.CauseDropoffOccupied)
			}
			got := f.ordersByID[order.ID]
			if got.DeliveryNode != tc.wantNode {
				t.Errorf("order names %q, want %q", got.DeliveryNode, tc.wantNode)
			}
			if tc.wantCause != "" && got.QueueCause != string(tc.wantCause) {
				t.Errorf("order waits %q, want %q", got.QueueCause, tc.wantCause)
			}
			if tc.wantCause == "" && got.QueueCause == string(dispatch.CauseDropoffOccupied) {
				t.Errorf("order still waits %s on %s after going back to its group", got.QueueCause, got.DeliveryNode)
			}
		})
	}
}

// TestScannerCapacityGatePassesOrderID: the scanner's capacity gate excludes
// the order itself (it passes order.ID, not 0), so the in-flight count (orders
// holding a claimed bin) does not count the order's own row once it has
// claimed, as a waiting order holding its bin has when it reaches the gate.
func TestScannerCapacityGatePassesOrderID(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 55, "dest-55") // concrete dest, 0 bins, 0 in-flight
	s := newTestScanner(t, f)
	s.finder = waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"}) // stop after the gate

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0", got)
	}
	if len(f.capacityExcludeIDs) == 0 {
		t.Fatalf("capacity gate in-flight count was never called")
	}
	for _, id := range f.capacityExcludeIDs {
		if id != order.ID {
			t.Errorf("capacity gate excludeID = %d, want order.ID %d (A7: scanner must self-exclude)", id, order.ID)
		}
	}
}

// TestScanner_OnlyACartsTripOutWaitsForAPress: a trip out of a loader's window
// whose cart a press names waits, its cause and sentence the press's, before it
// asks the finder for anything; one whose presses cannot be read waits as well.
// Any other order of the cart asks of no press.
func TestScanner_OnlyACartsTripOutWaitsForAPress(t *testing.T) {
	t.Parallel()
	const trip = dispatch.SendOutEdgeUUIDPrefix + "1"
	held := func(gaveUp bool, kind string) *stationlog.TripHold {
		return &stationlog.TripHold{Kind: kind, Bin: "CART-7", GaveUp: gaveUp}
	}
	for _, c := range []struct {
		name, uuid    string
		hold          *stationlog.TripHold
		err           error
		cause, reason string // finder-test: the order went on to the finder
	}{
		{"a LOAD waits", trip, held(false, protocol.AskBinLoad), nil, "press-waits", "Bin CART-7 goes once Core has done its LOAD"},
		{"a CLEAR waits", trip, held(false, protocol.AskBinClear), nil, "press-waits", "Bin CART-7 goes once Core has done the press on it"},
		{"a LOAD given up", trip, held(true, protocol.AskBinLoad), nil, "press-waits", "Core could not load bin CART-7: press LOAD again"},
		{"not read", trip, nil, errors.New("the database is away"), "read-failed", ""},
		{"no press", trip, nil, nil, "finder-test", ""},
		{"another order", "an-edge-order", held(false, protocol.AskBinLoad), nil, "finder-test", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeStore()
			order := seedQueuedRetrieve(f, 56, "dest-56")
			cart := int64(7)
			order.EdgeUUID, order.NamedBinID = c.uuid, &cart
			f.tripHold, f.errHoldsTrip = c.hold, c.err
			s := newTestScanner(t, f)
			s.finder = waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{Payload: "PN-123"})
			s.RunOnce()
			if want := map[bool]int{true: 1}[c.uuid == trip]; len(f.tripsAsked) != want {
				t.Errorf("a press was asked of %v, want %d ask", f.tripsAsked, want)
			}
			if w := f.queueReasons; len(w) != 1 || w[0].Cause != c.cause || c.reason != "" && w[0].Reason != c.reason {
				t.Errorf("it waits under %+v, want one wait under %q, %q", w, c.cause, c.reason)
			}
		})
	}
}

// ── RunOnce coalescing + periodic sweep ─────────────────────────────

// TestScanner_TriggerDuringAScan_IsOneMorePassByTheWorker: RunOnce is one scan,
// whatever triggers during it; the triggers wait in the one slot, and the
// worker makes one more pass of them.
func TestScanner_TriggerDuringAScan_IsOneMorePassByTheWorker(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	s := newTestScanner(t, f)

	var scans atomic.Int32
	f.onListQueuedOrders = func() {
		if scans.Add(1) == 1 {
			s.Trigger()
			s.Trigger()
		}
	}

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce fulfilled unexpectedly: got %d, want 0", got)
	}
	if n := scans.Load(); n != 1 {
		t.Fatalf("RunOnce made %d scans, want 1: a trigger during it is the next pass", n)
	}
	s.StartPeriodicSweep(time.Hour)
	t.Cleanup(s.Stop)
	testutil.Eventually(t, 2*time.Second, func() bool { return scans.Load() >= 2 })
	time.Sleep(20 * time.Millisecond) // negative assertion: no pass after that one
	if n := scans.Load(); n != 2 {
		t.Errorf("two triggers during a scan made %d scans in all, want 2", n)
	}
}

// TestScanner_ATriggerAfterTheLastScanBeganIsNeverLost: Trigger asks for a
// pass, and one always starts after it, on a started scanner, with nobody
// calling RunOnce for it.
//
// Scar: a trigger once only set a flag, which a pass read once, before its last
// scan, and which an idle scanner did not read.
func TestScanner_ATriggerAfterTheLastScanBeganIsNeverLost(t *testing.T) {
	t.Parallel()
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		f := newFakeStore()
		var scans atomic.Int32
		f.onListQueuedOrders = func() { scans.Add(1) }
		s := newTestScanner(t, f)
		s.StartPeriodicSweep(time.Hour)
		t.Cleanup(s.Stop)

		s.Trigger()
		for deadline := time.Now().Add(2 * time.Second); scans.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		if scans.Load() == 0 {
			t.Fatal("a trigger on an idle scanner ran no scan in 2 s: it waits for the 60 s sweep")
		}
	})
	t.Run("during the last scan", func(t *testing.T) {
		t.Parallel()
		f := newFakeStore()
		var scans atomic.Int32
		first, second, goOn, last := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		f.onListQueuedOrders = func() {
			switch scans.Add(1) {
			case 1:
				close(first)
				<-goOn
			case 2:
				close(second)
				<-last
			}
		}
		s := newTestScanner(t, f)
		s.StartPeriodicSweep(time.Hour)
		t.Cleanup(s.Stop)
		go s.RunOnce()
		<-first
		s.Trigger() // asks for the second scan, the last one asked for so far
		close(goOn)
		select {
		case <-second:
		case <-time.After(5 * time.Second):
			t.Fatal("a trigger during a scan ran no second scan in 5 s")
		}
		s.Trigger() // after the last scan began
		close(last)
		for deadline := time.Now().Add(2 * time.Second); scans.Load() < 3 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		if n := scans.Load(); n < 3 {
			t.Fatalf("a trigger after the last scan began was lost: %d scans, and none started after it in 2 s", n)
		}
	})
}

func TestScanner_StartPeriodicSweep_StopHaltsLoop(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	s := newTestScanner(t, f)

	var scanCount int32
	f.onListQueuedOrders = func() { atomic.AddInt32(&scanCount, 1) }

	s.StartPeriodicSweep(5 * time.Millisecond)
	testutil.Eventually(t, 2*time.Second, func() bool {
		return atomic.LoadInt32(&scanCount) >= 1
	})
	s.Stop()

	afterStop := atomic.LoadInt32(&scanCount)
	if afterStop == 0 {
		t.Fatalf("sweep should have fired at least once before Stop")
	}

	time.Sleep(40 * time.Millisecond) // negative assertion: verify no further sweeps
	final := atomic.LoadInt32(&scanCount)
	if final > afterStop+1 {
		t.Errorf("sweep ran %d extra times after Stop (%d → %d), want ≤ 1",
			final-afterStop, afterStop, final)
	}
}

// ── The held-bin reachability gap ───────────────────────────────────────────

// TestHeldBin_DeclaresItselfAsHeldBinEntry pins the audit rule at the call site.
//
// The reachability skip survives on ONE justification — the finder answered it —
// and that is true of exactly one of the two plain-entry callers. If the held-bin
// path declared itself EntryFreshBin it would inherit a skip whose reason does
// not apply to it, which is the drift the convergence removed and would be
// invisible: everything still dispatches, just without ever looking.
func TestHeldBin_DeclaresItselfAsHeldBinEntry(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	binID := int64(77)
	order := &orders.Order{
		ID: 4, Status: protocol.StatusQueued, OrderType: protocol.OrderType("store"),
		SourceNode: "HB-SRC", DeliveryNode: "HB-DEST",
	}
	order.HoldFromBirth(binID)
	f.queued = append(f.queued, order)
	f.ordersByID[4] = order
	f.nodesByDot["HB-SRC"] = &nodes.Node{ID: 500, Name: "HB-SRC"}
	f.nodesByDot["HB-DEST"] = &nodes.Node{ID: 501, Name: "HB-DEST"}

	d := &recordingDispatcher{}
	s := newScannerWith(t, f, waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{}), d,
		func(int64, string, string) {})
	s.RunOnce()

	if len(d.entryKinds) != 1 || d.entryKinds[0] != dispatch.EntryHeldBin {
		t.Fatalf("entry kinds = %v, want [EntryHeldBin]. This caller never called the finder, so it "+
			"has no answer to the reachability question and must not inherit the skip that assumes one",
			d.entryKinds)
	}
}

// triggeringFinder waits like waitFinder, counts what it is asked, and on its
// first call triggers the scanner the way an event in mid-pass does
// (engine.triggerFulfillment).
type triggeringFinder struct {
	fakeFinder
	s     *Scanner
	asked atomic.Int32
}

func (f *triggeringFinder) FindSource(order *orders.Order, intent dispatch.Intent) dispatch.SourceResult {
	if f.asked.Add(1) == 1 {
		f.s.Trigger()
	}
	return f.fakeFinder.FindSource(order, intent)
}

// TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne: an order a
// pass asked and parked is not asked again in that pass, whatever triggered
// during it, and the pass that trigger asked for asks it once more, against
// what moved.
//
// Scar: a pair was re-parked 43 times in 3 s under one cause, a pass asking
// again what it had parked.
func TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 7, "dest-07")
	s := newTestScanner(t, f)
	finder := &triggeringFinder{fakeFinder: *waitFinder(protocol.QueueWaitingForMaterial, dispatch.QueueParams{}), s: s}
	s.finder = finder

	s.RunOnce()
	if n := finder.asked.Load(); n != 1 {
		t.Fatalf("order %d was asked %d times in one pass, want 1", order.ID, n)
	}
	s.StartPeriodicSweep(time.Hour)
	t.Cleanup(s.Stop)
	testutil.Eventually(t, 2*time.Second, func() bool { return finder.asked.Load() >= 2 })
	time.Sleep(20 * time.Millisecond) // negative assertion: once, in that pass
	if n := finder.asked.Load(); n != 2 {
		t.Errorf("order %d was asked %d times over the pass and the one it triggered, want 2", order.ID, n)
	}
}

// ChooseWindowPush answers no window's push: the arm's reads are the store's, and
// these fakes model the cap's path.
func (d *recordingDispatcher) ChooseWindowPush(*orders.Order, *nodes.Node, plan.PushRefusals) (plan.PushChoice, binresolver.BinTypeStatement) {
	return plan.PushChoice{}, binresolver.BinTypeStatement{}
}
func (d *recordingDispatcher) ReserveChosenPush(o *orders.Order, _ *nodes.Node) dispatch.StorageDropoff {
	return d.ReserveStorageDropoff(o)
}

// pairActDispatcher's one dispatch call is the whole act of a pair: two writes,
// with a wait between them that the test holds open.
type pairActDispatcher struct {
	*stubDispatcher
	calls, writes atomic.Int32
	betweenLegs   chan struct{}
	goOn          chan struct{}
}

func (d *pairActDispatcher) DispatchPreparedComplex(*orders.Order) error {
	first := d.calls.Add(1) == 1
	d.writes.Add(1)
	if first {
		close(d.betweenLegs)
		<-d.goOn
	}
	d.writes.Add(1)
	return nil
}

// TestScanner_StopEndsAPassBetweenOrdersNeverBetweenAPairsLegs: Stop during a
// pass lets the order in hand finish whole (both legs of a pair are the act of
// one order: the pair leader dispatches them in one call), waits for it, and
// asks no order after it.
//
// Scar: Stop once returned at once while the pass asked every order left.
func TestScanner_StopEndsAPassBetweenOrdersNeverBetweenAPairsLegs(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	for id := int64(1); id <= 3; id++ {
		o := seedQueuedRetrieve(f, id, "dest-stop")
		o.OrderType, o.Coordinated = protocol.OrderTypeComplex, true
		o.StepsJSON = `[{"action":"pickup","node":"SRC"},{"action":"dropoff","node":"dest-stop"}]`
	}
	d := &pairActDispatcher{stubDispatcher: &stubDispatcher{}, betweenLegs: make(chan struct{}), goOn: make(chan struct{})}
	s := newTestScannerWithDispatcher(t, f, d)
	s.logFn = func(string, ...any) {}
	s.StartPeriodicSweep(10 * time.Millisecond)
	select {
	case <-d.betweenLegs:
	case <-time.After(5 * time.Second):
		t.Fatal("no pass reached the first order in 5 s")
	}

	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Error("Stop returned between the legs of the pair in hand")
	case <-time.After(100 * time.Millisecond):
	}
	close(d.goOn)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the order in hand finished")
	}
	time.Sleep(50 * time.Millisecond) // negative assertion: nothing more is asked
	if c, w := d.calls.Load(), d.writes.Load(); c != 1 || w != 2 {
		t.Errorf("after Stop the pass had asked %d order(s) with %d leg writes, want the one in hand with both its legs (1, 2)", c, w)
	}
}

// TestScanner_StopOfANeverStartedScannerReturnsAtOnce: with no worker there is
// nothing to join, and Stop does not wait for the scan lock, whoever holds it.
func TestScanner_StopOfANeverStartedScannerReturnsAtOnce(t *testing.T) {
	t.Parallel()
	s := newTestScanner(t, newFakeStore())
	held, letGo := make(chan struct{}), make(chan struct{})
	defer close(letGo)
	go s.Door(func() { close(held); <-letGo })
	<-held
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop of a never-started scanner waited a second")
	}
}

// TestScanner_StopGivesUpAtItsBound: a pass hung in a call, or a worker behind
// a holder of the scan lock that never lets go, cannot hang shutdown: Stop
// returns at the bound with one line, and a worker that gets the lock after
// that starts no pass. The bound is just past the fleet client's default
// timeout, so one fleet call in hand can finish.
func TestScanner_StopGivesUpAtItsBound(t *testing.T) {
	t.Parallel()
	if d, rds := StopJoinLimit, config.Defaults().RDS.Timeout; d <= rds || d > rds+5*time.Second {
		t.Errorf("StopJoinLimit = %v, want just past the fleet client's default timeout %v", d, rds)
	}
	for _, hungPass := range []bool{true, false} {
		name := "a holder of the scan lock never lets go"
		if hungPass {
			name = "the pass is hung in a call"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeStore()
			s := newTestScanner(t, f)
			s.stopWait = 100 * time.Millisecond
			var lines atomic.Int32
			s.logFn = func(format string, _ ...any) {
				if strings.Contains(format, "stop gave up") {
					lines.Add(1)
				}
			}
			in, out := make(chan struct{}), make(chan struct{})
			var once, outOnce sync.Once
			letGo := func() { outOnce.Do(func() { close(out) }) }
			t.Cleanup(letGo)
			var scans atomic.Int32
			hold := func() { once.Do(func() { close(in) }); <-out }
			f.onListQueuedOrders = func() {
				scans.Add(1)
				if hungPass {
					hold()
				}
			}
			if !hungPass {
				go s.Door(hold)
				<-in
			}
			s.StartPeriodicSweep(time.Hour)
			s.Trigger()
			if hungPass {
				<-in
			} else {
				testutil.Eventually(t, 2*time.Second, func() bool { return len(s.wake) == 0 })
			}

			began := time.Now()
			s.Stop()
			if d := time.Since(began); d > 2*time.Second {
				t.Errorf("Stop took %v with a bound of 100 ms", d)
			}
			if n := lines.Load(); n != 1 {
				t.Errorf("Stop said it gave up %d times, want one line", n)
			}
			at := scans.Load()
			letGo()
			<-s.workerDone
			if n := scans.Load(); n != at {
				t.Errorf("%d pass(es) started after Stop gave up", n-at)
			}
		})
	}
}

// markedScanner is a scanner whose timer interval is a minute and whose worker
// is the test: it takes the wake, and runs workerPass, when the test says.
func markedScanner(t *testing.T, f *fakeStore) *Scanner {
	t.Helper()
	s := newTestScanner(t, f)
	s.interval.Store(int64(time.Minute))
	return s
}

// TestScanner_AWorkerWedgedOutsideTheLockReadsStopped: a worker that took the
// wake and went no further, with the scan lock turning over, reads as stopped
// once a trigger has gone unanswered for the interval, and never as running
// long.
func TestScanner_AWorkerWedgedOutsideTheLockReadsStopped(t *testing.T) {
	t.Parallel()
	s := markedScanner(t, newFakeStore())
	s.Trigger()
	<-s.wake // the worker took it, and is wedged before the lock
	s.Door(func() {})
	now := time.Now()
	if d := s.WorkerStopped(now.Add(59 * time.Second)); d != 0 {
		t.Errorf("stopped after 59 s (%v), inside the interval", d)
	}
	if d := s.WorkerStopped(now.Add(61 * time.Second)); d < time.Minute {
		t.Errorf("stopped for %v at 61 s, want over a minute", d)
	}
	if d := s.RunningLong(now.Add(time.Hour)); d != 0 {
		t.Errorf("a wedged worker read as a pass running long (%v)", d)
	}
}

// TestScanner_AGoexitInsideAPassReadsStoppedNotRunningLong: the running mark
// clears by defer, whatever ends the pass.
func TestScanner_AGoexitInsideAPassReadsStoppedNotRunningLong(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	s := markedScanner(t, f)
	f.onListQueuedOrders = func() {
		s.Trigger() // waiting behind the pass
		runtime.Goexit()
	}
	died := make(chan struct{})
	go func() {
		defer close(died)
		s.workerPass()
	}()
	<-died
	later := time.Now().Add(61 * time.Second)
	if d := s.RunningLong(later); d != 0 {
		t.Errorf("a pass that ended in Goexit still reads as running long (%v)", d)
	}
	if d := s.WorkerStopped(later); d == 0 {
		t.Error("a worker dead of a Goexit inside its pass does not read as stopped")
	}
}

// TestScanner_AWorkerBusyIsNotStopped: waiting for the scan lock is neither
// sentence, a pass running is only the long one, and a trigger that waited
// behind a long pass starts waiting when the pass ends.
func TestScanner_AWorkerBusyIsNotStopped(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	s := markedScanner(t, f)
	inPass, endPass := make(chan struct{}), make(chan struct{})
	f.onListQueuedOrders = func() { close(inPass); <-endPass }
	held, letGo := make(chan struct{}), make(chan struct{})
	go s.Door(func() { close(held); <-letGo })
	<-held

	s.Trigger()
	<-s.wake
	done := make(chan struct{})
	go func() { defer close(done); s.workerPass() }()
	testutil.Eventually(t, 2*time.Second, s.lockWait.Load)
	later := time.Now().Add(time.Hour)
	if a, b := s.WorkerStopped(later), s.RunningLong(later); a != 0 || b != 0 {
		t.Errorf("waiting for the lock read stopped %v, long %v; want neither", a, b)
	}

	close(letGo)
	<-inPass
	s.Trigger()
	later = time.Now().Add(time.Hour)
	if a, b := s.WorkerStopped(later), s.RunningLong(later); a != 0 || b == 0 {
		t.Errorf("a long pass read stopped %v, long %v; want only long", a, b)
	}

	// The trigger behind the pass is made old: the pass ran for an hour.
	s.askedAt.Store(s.mono(time.Now().Add(-time.Hour)))
	close(endPass)
	<-done
	if d := s.WorkerStopped(time.Now()); d != 0 {
		t.Errorf("the wait behind a long pass counted as stopped (%v)", d)
	}
}
