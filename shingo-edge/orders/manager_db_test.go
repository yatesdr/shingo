package orders

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/messaging"
	"shingoedge/store/processes"
)

// ═══════════════════════════════════════════════════════════════════════
// Coverage additions for orders.Manager.
//
// PR 3.1 — order creation family (CreateRetrieveOrder, CreateMoveOrder,
//   CreateMoveOrderWithUOP, CreateComplexOrder). Every
//   happy path is asserted
//   against both DB state AND the outbox envelope that was queued, since
//   the whole reason createAndQueue is non-trivial is that the two
//   must stay consistent.
//
// PR 3.2 — HandleDispatchReply's 8-way switch (ack/waybill/queued/update/
//   delivered/error/staged/cancelled) plus the unknown-type and missing-
//   order error paths. Delivered has two sub-cases (auto-confirm on/off)
//   because the auto-confirm branch is the only thing exercising
//   ConfirmDelivery's happy path.
//
// PR 3.3 — lifecycle helpers: ApplyCoreStatusSnapshot across all forced-
//   transition branches, lookupPayloadMeta via CreateMoveOrder (nil node,
//   active-style-only, target-style overrides active during changeover),
//   ReleaseOrder and CancelOrder happy paths plus their
//   terminal-rejection guards, TransitionOrder delegation, and
//   HandleDeliveredNotice on an order it cannot find.
// ═══════════════════════════════════════════════════════════════════════

// ───────────────────────────────────────────────────────────────────────
// Shared helpers.
// ───────────────────────────────────────────────────────────────────────

// capturingEmitter records every event so tests can assert on emitter
// calls without printing or losing arg detail. Pointer receivers so
// appends are visible to the caller.
type capturedFallback struct {
	binID int64
	node  string
}

type capturingEmitter struct {
	created   []string
	status    []string // "oldStatus→newStatus"
	completed []string
	failed    []string
	// cancelledByCore records "orderType:reason" for each cancel Core sent for
	// an order that was still live here.
	cancelledByCore []string
	// fallbacks records what the no-Edge-row delivery path named.
	fallbacks []capturedFallback
	// delivered records "uuid:bin" for each delivered event (the follow-ons).
	delivered []string
}

func (e *capturingEmitter) EmitOrderCreated(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64) {
	e.created = append(e.created, string(orderType)+":"+orderUUID)
}

func (e *capturingEmitter) EmitOrderStatusChanged(orderID int64, orderUUID string, orderType protocol.OrderType, oldStatus, newStatus, eta string, payloadID, processNodeID *int64) {
	e.status = append(e.status, oldStatus+"→"+newStatus)
}

func (e *capturingEmitter) EmitOrderCompleted(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64, cancelBy string) {
	e.completed = append(e.completed, string(orderType)+":"+orderUUID)
}

func (e *capturingEmitter) EmitOrderDelivered(orderID int64, orderUUID string, orderType protocol.OrderType, processNodeID, binID *int64, binDestNode, deliveryNode string, fromNotice bool) {
	bin := "none"
	if binID != nil {
		bin = fmt.Sprint(*binID)
	}
	e.delivered = append(e.delivered, orderUUID+":"+bin)
}

func (e *capturingEmitter) EmitOrderDeliveredFallback(binID int64, deliveryNode string) {
	e.fallbacks = append(e.fallbacks, capturedFallback{binID, deliveryNode})
}

func (e *capturingEmitter) EmitOrderFailed(orderID int64, orderUUID string, orderType protocol.OrderType, code, reason string) {
	e.failed = append(e.failed, string(orderType)+":"+reason)
}
func (e *capturingEmitter) EmitOrderCancelledByCore(orderID int64, orderUUID string, orderType protocol.OrderType, reason string) {
	e.cancelledByCore = append(e.cancelledByCore, string(orderType)+":"+reason)
}
func (e *capturingEmitter) EmitOrderFaulted(orderID int64, orderUUID, reason string) {
}
func (e *capturingEmitter) EmitOrderTouched(int64, string, *int64) {}

// seedProcessStyleNode seeds a process, a style on it, and a process_node
// for the given core node name. Returns the ids needed for wiring.
func seedProcessStyleNode(t *testing.T, db *store.DB, procName, styleName, coreNode string) (processID, styleID, nodeID int64) {
	t.Helper()
	pid, err := db.CreateProcess(procName, "", "", "", false)
	if err != nil {
		t.Fatalf("CreateProcess: %v", err)
	}
	sid, err := db.CreateStyle(styleName, "", pid)
	if err != nil {
		t.Fatalf("CreateStyle: %v", err)
	}
	nid, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    pid,
		CoreNodeName: coreNode,
		Name:         coreNode,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateProcessNode: %v", err)
	}
	return pid, sid, nid
}

// seedClaim upserts a style_node_claim for a (style, coreNode) pair.
func seedClaim(t *testing.T, db *store.DB, styleID int64, coreNode, payloadCode string) int64 {
	t.Helper()
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        coreNode,
		Role:                "consume",
		SwapMode:            "single_robot",
		InboundStaging:      "STG-IN",
		OutboundStaging:     "STG-OUT",
		OutboundDestination: "STG-DEST",
		PayloadCode:         payloadCode,
	})
	if err != nil {
		t.Fatalf("UpsertStyleNodeClaim: %v", err)
	}
	return id
}

// decodeOnlyOutboxPayload pulls exactly one pending outbox message of the
// given msg type, unmarshals its envelope, decodes the payload into target,
// and returns the envelope for further assertions. Fails if the count
// doesn't match exactly one.
func decodeOnlyOutboxPayload(t *testing.T, db *store.DB, msgType string, target any) protocol.Envelope {
	t.Helper()
	msgs, err := db.ListPendingOutbox(100)
	if err != nil {
		t.Fatalf("ListPendingOutbox: %v", err)
	}
	var matches []messaging.Message
	for _, m := range msgs {
		if m.MsgType == msgType {
			matches = append(matches, m)
		}
	}
	if len(matches) != 1 {
		types := make([]string, 0, len(msgs))
		for _, m := range msgs {
			types = append(types, m.MsgType)
		}
		t.Fatalf("outbox: got %d %s messages, want 1 (all types: %v)", len(matches), msgType, types)
	}
	var env protocol.Envelope
	testutil.MustNoErr(t, json.Unmarshal(matches[0].Payload, &env), "unmarshal envelope")
	if env.Type != msgType {
		t.Fatalf("envelope.Type: got %q, want %q", env.Type, msgType)
	}
	testutil.MustNoErr(t, env.DecodePayload(target), "decode payload")
	return env
}

// ═══════════════════════════════════════════════════════════════════════
// PR 3.1 — Order creation family.
// ═══════════════════════════════════════════════════════════════════════

// TestCreateComplexOrderSibling_CarriesSiblingUUID verifies the removal leg
// of a two-robot swap ships its supply sibling's UUID on the
// ComplexOrderRequest, so Core can pair the legs at intake — the wire half
// of the ALN_003 swap-starvation fix (task 0).
func TestCreateComplexOrderSibling_CarriesSiblingUUID(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, &capturingEmitter{}, "edge.station")

	const supplyUUID = "supply-uuid-abc123"
	evac, err := mgr.CreateComplexOrderSibling(nil, 1, "AMR Supermarket", "ALN_003",
		[]protocol.ComplexOrderStep{{Action: "pickup", Node: "ALN_003"}, {Action: "dropoff", Node: "AMR Supermarket"}},
		true, "", supplyUUID, NoDemand())
	testutil.MustNoErr(t, err, "create evac leg")

	var req protocol.ComplexOrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeComplexOrderRequest, &req)
	if req.OrderUUID != evac.UUID {
		t.Errorf("OrderUUID: got %s, want %s", req.OrderUUID, evac.UUID)
	}
	if req.SiblingOrderUUID != supplyUUID {
		t.Errorf("SiblingOrderUUID: got %q, want %q", req.SiblingOrderUUID, supplyUUID)
	}
}

func TestCreateRetrieveOrder_HappyPath(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge.station")

	order, err := mgr.CreateRetrieveOrder(RetrieveSpec{Quantity: 7, Delivery: "LINE-1", Source: "SRC-A",
		Staging: "STAGE-1", Payload: "PL-42", AutoConfirm: true, SkipAutoConfirm: true, Origin: NoDemand()})
	if err != nil {
		t.Fatalf("CreateRetrieveOrder: %v", err)
	}
	if order.OrderType != TypeRetrieve {
		t.Errorf("OrderType: got %q, want %q", order.OrderType, TypeRetrieve)
	}
	if order.Status != StatusSubmitted {
		t.Errorf("Status: got %q, want %q (auto-submit)", order.Status, StatusSubmitted)
	}
	if order.Quantity != 7 || order.DeliveryNode != "LINE-1" || order.SourceNode != "SRC-A" || order.StagingNode != "STAGE-1" ||
		!order.AutoConfirm || order.RetrieveEmpty {
		t.Errorf("order fields wrong: %+v", order)
	}
	if order.PayloadCode != "PL-42" {
		t.Errorf("PayloadCode: got %q, want PL-42", order.PayloadCode)
	}

	var req protocol.OrderRequest
	env := decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if env.Src.Station != "edge.station" {
		t.Errorf("envelope Src.Station: got %q, want edge.station", env.Src.Station)
	}
	if req.OrderUUID != order.UUID || req.OrderType != TypeRetrieve || req.Quantity != 7 {
		t.Errorf("OrderRequest fields wrong: %+v", req)
	}
	if req.DeliveryNode != "LINE-1" || req.SourceNode != "SRC-A" || req.Want != (protocol.Height{}) ||
		!req.SkipAutoConfirm || req.RetrieveEmpty || req.OriginClass != protocol.OriginClassNoDemand {
		t.Errorf("OrderRequest routing fields wrong: %+v", req)
	}

	if len(emitter.created) != 1 || !strings.HasPrefix(emitter.created[0], "retrieve:") {
		t.Errorf("created events: %v", emitter.created)
	}
	if len(emitter.status) == 0 || emitter.status[0] != string(StatusPending)+"→"+string(StatusSubmitted) {
		t.Errorf("status events: %v (want pending→submitted first)", emitter.status)
	}
}

// TestCreateRetrieveOrder_AStatedWantRidesTheRowAndTheWire: SEND BACK's pull
// is a plain empty retrieve through the one body, its want (tops & bottoms
// only) on the row and on the wire and named in the create line, with the
// retrieve's own type on the created event, quantity 1, auto-confirmed.
func TestCreateRetrieveOrder_AStatedWantRidesTheRowAndTheWire(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge.station")
	var logged []string
	mgr.DebugLog = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	order, err := mgr.CreateRetrieveOrder(RetrieveSpec{Delivery: "PRESS-OUT", Source: "SUPER-A", Payload: "PL-TOTE",
		Quantity: 1, Empty: true, Want: protocol.TopsAndBottomsOnly, AutoConfirm: true, Origin: NoDemand()})
	testutil.MustNoErr(t, err, "the pull")
	if order.OrderType != TypeRetrieve || !order.RetrieveEmpty || order.Want != protocol.TopsAndBottomsOnly ||
		!order.AutoConfirm || order.Quantity != 1 || order.DeliveryNode != "PRESS-OUT" || order.SourceNode != "SUPER-A" {
		t.Errorf("the row: %+v", order)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.OrderType != protocol.OrderTypeRetrieve || !req.RetrieveEmpty || req.Want != protocol.TopsAndBottomsOnly ||
		req.PayloadCode != "PL-TOTE" {
		t.Errorf("the wire: %+v", req)
	}
	if len(emitter.created) != 1 || emitter.created[0] != "retrieve:"+order.UUID {
		t.Errorf("created events: %v", emitter.created)
	}
	found := false
	for _, l := range logged {
		found = found || (strings.HasPrefix(l, "create: type=retrieve ") && strings.HasSuffix(l, `want="tops_bottoms"`))
	}
	if !found {
		t.Errorf("no create line names the want: %v", logged)
	}
}

func TestCreateRetrieveOrder_PayloadMetaFromStyleClaim(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	pid, sid, nid := seedProcessStyleNode(t, db, "P1", "S1", "CN-A")
	_ = seedClaim(t, db, sid, "CN-A", "PL-AUTO")
	active := sid
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &active), "SetActiveStyle")

	// Seed a catalog entry so lookupPayloadMeta can resolve the description.
	testutil.MustNoErr(t, catalog.UpsertCatalog(db.DB, &catalog.CatalogEntry{
		Name:        "Auto Test Payload",
		Code:        "PL-AUTO",
		Description: "Auto Test Payload",
	}), "UpsertCatalog")

	order, err := mgr.CreateRetrieveOrder(RetrieveSpec{Process: &nid, Quantity: 1, Delivery: "LINE-1",
		Origin: NoDemand()})
	if err != nil {
		t.Fatalf("CreateRetrieveOrder: %v", err)
	}
	if order.PayloadCode != "PL-AUTO" {
		t.Errorf("PayloadCode should be derived from style claim: got %q, want PL-AUTO", order.PayloadCode)
	}

	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.PayloadCode != "PL-AUTO" {
		t.Errorf("envelope PayloadCode: got %q, want PL-AUTO", req.PayloadCode)
	}
	if req.PayloadDesc != "Auto Test Payload" {
		t.Errorf("envelope PayloadDesc: got %q, want %q", req.PayloadDesc, "Auto Test Payload")
	}
}

func TestCreateMoveOrder_HappyPath(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	order, err := mgr.CreateMoveOrder(nil, 3, "SRC-M", "DST-M", false, NoDemand())
	if err != nil {
		t.Fatalf("CreateMoveOrder: %v", err)
	}
	if order.OrderType != TypeMove || order.Status != StatusSubmitted {
		t.Errorf("order: type=%q status=%q", order.OrderType, order.Status)
	}
	if order.SourceNode != "SRC-M" || order.DeliveryNode != "DST-M" {
		t.Errorf("nodes: source=%q delivery=%q", order.SourceNode, order.DeliveryNode)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.OrderType != TypeMove || req.SourceNode != "SRC-M" || req.DeliveryNode != "DST-M" {
		t.Errorf("envelope: %+v", req)
	}
	if req.RemainingUOP != nil {
		t.Errorf("RemainingUOP: got %v, want nil (plain CreateMoveOrder)", req.RemainingUOP)
	}
}

func TestCreateMoveOrderWithUOP_ThreadsRemainingUOP(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	remaining := 5
	if _, err := mgr.CreateMoveOrderWithUOP(nil, 1, "SRC", "DST", "", &remaining, false, NoDemand()); err != nil {
		t.Fatalf("CreateMoveOrderWithUOP: %v", err)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.RemainingUOP == nil || *req.RemainingUOP != 5 {
		t.Errorf("RemainingUOP: %v, want *5", req.RemainingUOP)
	}
}

func TestCreateComplexOrder_PersistsStepsAndQueuesEnvelope(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	steps := []protocol.ComplexOrderStep{
		{Action: "pickup", Node: "A"},
		{Action: "dropoff", Node: "B"},
	}
	order, err := mgr.CreateComplexOrder(nil, 2, "DEL-C", "", steps, NoDemand())
	if err != nil {
		t.Fatalf("CreateComplexOrder: %v", err)
	}
	if order.OrderType != TypeComplex || order.Status != StatusSubmitted {
		t.Errorf("order: type=%q status=%q", order.OrderType, order.Status)
	}

	var req protocol.ComplexOrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeComplexOrderRequest, &req)
	if len(req.Steps) != 2 || req.Steps[0].Action != "pickup" || req.Steps[1].Node != "B" {
		t.Errorf("complex request steps: %+v", req.Steps)
	}
	if req.Quantity != 2 || req.OrderUUID != order.UUID {
		t.Errorf("complex request header: %+v", req)
	}
}

// TestCreate_ARefusedMessageLeavesNoOrderCoreNeverHearsOf: an order's row and
// its message to Core are written together or not at all. With the outbox
// refusing the create's message (a trigger raises on its insert), each create
// body answers an error and leaves no order row. Docket B12: the row was
// written, then the outbox, then the status, each on its own, so the row stood
// pending with nothing sent and the create answered as if it had worked.
func TestCreate_ARefusedMessageLeavesNoOrderCoreNeverHearsOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		create func(*Manager) error
	}{
		{"retrieve", func(m *Manager) error {
			_, err := m.CreateRetrieveOrder(RetrieveSpec{Quantity: 1, Delivery: "LINE-1", Origin: NoDemand()})
			return err
		}},
		{"move", func(m *Manager) error {
			_, err := m.CreateMoveOrder(nil, 1, "SRC-1", "LINE-1", false, NoDemand())
			return err
		}},
		{"complex", func(m *Manager) error {
			_, err := m.CreateComplexOrder(nil, 1, "LINE-1", "", []protocol.ComplexOrderStep{
				{Action: "pickup", Node: "SRC-1"}, {Action: "dropoff", Node: "LINE-1"}}, NoDemand())
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge.station")
			_, err := db.DB.Exec(`CREATE TRIGGER outbox_refuses BEFORE INSERT ON outbox
				BEGIN SELECT RAISE(ABORT, 'the outbox refuses'); END`)
			testutil.MustNoErr(t, err, "the outbox's refusal")
			err = c.create(mgr)
			var rows int
			testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&rows), "count the orders")
			if rows != 0 {
				t.Errorf("%d order row(s) stand with no message to Core: the row and its message commit together", rows)
			}
			if err == nil {
				t.Error("the create answered no error with its message refused")
			}
		})
	}
}

// ═══════════════════════════════════════════════════════════════════════
// PR 3.2 — HandleDispatchReply 8-way switch + unknown + missing-order.
// ═══════════════════════════════════════════════════════════════════════

func TestHandleDispatchReply_Ack(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, err := db.CreateOrder("uuid-ack", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(StatusSubmitted)), "set submitted")

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-ack", ReplyAck, "", "", "core ack"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusAcknowledged {
		t.Errorf("Status: got %q, want %q", o.Status, StatusAcknowledged)
	}
}

func TestHandleDispatchReply_Waybill_PersistsIDAndETA(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-wb", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-wb", ReplyWaybill, "WB-123", "2026-01-01T00:00:00Z", "dispatched"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusInTransit {
		t.Errorf("Status: got %q, want %q", o.Status, StatusInTransit)
	}
	if o.WaybillID == nil || *o.WaybillID != "WB-123" {
		t.Errorf("WaybillID: %v, want WB-123", o.WaybillID)
	}
	if o.ETA == nil || *o.ETA != "2026-01-01T00:00:00Z" {
		t.Errorf("ETA: %v, want 2026-01-01T00:00:00Z", o.ETA)
	}
}

func TestHandleDispatchReply_Queued(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-q", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-q", ReplyQueued, "", "", "awaiting inventory"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusQueued {
		t.Errorf("Status: got %q, want %q", o.Status, StatusQueued)
	}
}

func TestHandleDispatchReply_Update_ETAOnlyDoesNotTouchWaybill(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-upd", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
	_ = db.UpdateOrderWaybill(oid, "WB-old", "", "OLD-ETA")
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	// waybillID arg is IGNORED on update — this confirms the non-touch.
	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-upd", ReplyUpdate, "IGNORED-WB", "NEW-ETA", "status"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusInTransit {
		t.Errorf("Status should be unchanged on update: got %q", o.Status)
	}
	if o.WaybillID == nil || *o.WaybillID != "WB-old" {
		t.Errorf("WaybillID should not be touched by update: %v", o.WaybillID)
	}
	if o.ETA == nil || *o.ETA != "NEW-ETA" {
		t.Errorf("ETA: %v, want NEW-ETA", o.ETA)
	}
}

func TestHandleDispatchReply_Update_EmptyETAIsNoop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-upd2", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderWaybill(oid, "WB-stay", "", "ETA-stay")

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-upd2", ReplyUpdate, "", "", ""), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.ETA == nil || *o.ETA != "ETA-stay" {
		t.Errorf("ETA should remain: got %v", o.ETA)
	}
}

func TestHandleDispatchReply_Delivered_NoAutoConfirm(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-del", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-del", ReplyDelivered, "", "", "delivered to line"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusDelivered {
		t.Errorf("Status: got %q, want delivered", o.Status)
	}
	// No auto_confirm → no receipt enqueued.
	msgs, _ := db.ListPendingOutbox(10)
	for _, m := range msgs {
		if m.MsgType == protocol.TypeOrderReceipt {
			t.Errorf("unexpected receipt without auto_confirm")
		}
	}
}

func TestHandleDispatchReply_Delivered_AutoConfirmsAndQueuesReceipt(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	// auto_confirm=true.
	oid, _ := db.CreateOrder("uuid-ac", TypeRetrieve, nil, false, 2, "X", "", "", protocol.Height{}, true, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-ac", ReplyDelivered, "", "", "delivered"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusConfirmed {
		t.Errorf("Status: got %q, want confirmed (auto_confirm=true)", o.Status)
	}
	if o.FinalCount == nil || *o.FinalCount != 2 {
		t.Errorf("FinalCount: %v, want 2 (from order.Quantity)", o.FinalCount)
	}

	var r protocol.OrderReceipt
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderReceipt, &r)
	if r.OrderUUID != "uuid-ac" || r.ReceiptType != "confirmed" || r.FinalCount != 2 {
		t.Errorf("OrderReceipt: %+v", r)
	}
}

func TestHandleDispatchReply_Error_FailsAndEmits(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")

	oid, _ := db.CreateOrder("uuid-err", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-err", ReplyError, "", "", "rack offline"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusFailed {
		t.Errorf("Status: got %q, want failed", o.Status)
	}
	if len(emitter.completed) == 0 {
		t.Error("expected completed event on terminal transition")
	}
	if len(emitter.failed) == 0 || !strings.Contains(emitter.failed[0], "rack offline") {
		t.Errorf("expected failed event carrying detail, got %v", emitter.failed)
	}
}

func TestHandleDispatchReply_Staged(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-stg", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-stg", ReplyStaged, "", "", "dwell"), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusStaged {
		t.Errorf("Status: got %q, want staged", o.Status)
	}
}

func TestHandleDispatchReply_Cancelled(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")

	oid, _ := db.CreateOrder("uuid-can", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	const reason = "fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"
	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-can", ReplyCancelled, "", "", reason), "HandleDispatchReply")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusCancelled {
		t.Errorf("Status: got %q, want cancelled", o.Status)
	}
	// Core cancelled an order still live here: the station is told, in Core's
	// words (the board toasts it — SSE order-cancelled).
	if want := []string{"retrieve:" + reason}; fmt.Sprint(emitter.cancelledByCore) != fmt.Sprint(want) {
		t.Errorf("cancelled-by-Core emits = %q, want %q", emitter.cancelledByCore, want)
	}
}

// TestHandleDispatchReply_OneToastPerDeadSwap pins that a swap partner cancelled
// after its sibling died is not toasted a second time: the dead leg's cancel
// announces, the partner's (its sibling already terminal) does not.
func TestHandleDispatchReply_OneToastPerDeadSwap(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")
	evac, err := db.CreateOrder("uuid-evac", TypeComplex, nil, false, 1, "PLN_04", "", "", protocol.Height{}, false, "", "", "")
	evac = testutil.Must(t, evac, err, "create evac")
	supply, err := db.CreateOrder("uuid-supply", TypeComplex, nil, false, 1, "PLN_04", "", "", protocol.Height{}, false, "", "", "")
	supply = testutil.Must(t, supply, err, "create supply")
	testutil.MustNoErr(t, db.LinkOrderSiblings(evac, supply), "link siblings")
	testutil.MustNoErr(t, db.UpdateOrderStatus(evac, string(StatusInTransit)), "evac in transit")
	testutil.MustNoErr(t, db.UpdateOrderStatus(supply, string(StatusInTransit)), "supply in transit")

	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-evac", ReplyCancelled, "", "",
		"fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"), "evac cancel")
	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-supply", ReplyCancelled, "", "",
		"coordinated swap evac (order 3166) cancelled (RDS error 60009: …); cancelling supply"), "supply cancel")

	if len(emitter.cancelledByCore) != 1 || !strings.Contains(emitter.cancelledByCore[0], "60009") {
		t.Errorf("cancelled-by-Core emits = %q, want exactly the dead leg's one", emitter.cancelledByCore)
	}
}

// TestHandleDispatchReply_CancelledEchoOfOwnAbort pins the other half: a cancel
// this station sent is already terminal here when Core echoes it, so the
// operator who pressed it is not toasted back. CancelOrder is the real door.
func TestHandleDispatchReply_CancelledEchoOfOwnAbort(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")

	oid, err := db.CreateOrder("uuid-own", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	oid = testutil.Must(t, oid, err, "CreateOrder")
	testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(StatusSubmitted)), "UpdateOrderStatus")
	testutil.MustNoErr(t, mgr.CancelOrder(oid), "CancelOrder")

	_ = mgr.HandleDispatchReply("uuid-own", ReplyCancelled, "", "", "cancelled by operator")
	if len(emitter.cancelledByCore) != 0 {
		t.Errorf("cancelled-by-Core emits = %q, want none for the echo of this station's own abort",
			emitter.cancelledByCore)
	}
}

func TestHandleDispatchReply_UnknownType(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	if _, err := db.CreateOrder("uuid-unk", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", ""); err != nil {
		t.Fatalf("create: %v", err)
	}

	err := mgr.HandleDispatchReply("uuid-unk", "mystery", "", "", "")
	if err == nil {
		t.Fatal("expected error for unknown reply type")
	}
	if !strings.Contains(err.Error(), "unknown reply type") {
		t.Errorf("error message: %v", err)
	}
}

func TestHandleDispatchReply_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	err := mgr.HandleDispatchReply("nonexistent", ReplyAck, "", "", "")
	if err == nil {
		t.Fatal("expected error for missing order")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should mention not found: %v", err)
	}
}

// ═══════════════════════════════════════════════════════════════════════
// PR 3.3 — ApplyCoreStatusSnapshot, lookupPayloadMeta, Release/Abort/
// Redirect, TransitionOrder, HandleDeliveredNotice.
// ═══════════════════════════════════════════════════════════════════════

func TestApplyCoreStatusSnapshot_NotFoundIsNoop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-nf", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-nf", Found: false,
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusPending {
		t.Errorf("Status should be unchanged: got %q", o.Status)
	}
}

func TestApplyCoreStatusSnapshot_SameStatusIsNoop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-same", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-same", Found: true, Status: string(StatusSubmitted),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
}

func TestApplyCoreStatusSnapshot_DeliveredToConfirmed_UsesNormalTransition(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-d2c", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
	_ = db.UpdateOrderStatus(oid, string(StatusDelivered))

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-d2c", Found: true, Status: string(StatusConfirmed),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusConfirmed {
		t.Errorf("Status: got %q, want confirmed", o.Status)
	}
}

func TestApplyCoreStatusSnapshot_ForceConfirmedFromNonDelivered(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-fcc", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	// submitted → confirmed is normally invalid; ForceTransition allows it.

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-fcc", Found: true, Status: string(StatusConfirmed),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusConfirmed {
		t.Errorf("Status: got %q, want confirmed (forced)", o.Status)
	}
}

func TestApplyCoreStatusSnapshot_AllForcedStatusPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		target string
	}{
		{"cancelled", string(StatusCancelled)},
		{"failed", string(StatusFailed)},
		{"delivered", string(StatusDelivered)},
		{"staged", string(StatusStaged)},
		{"in_transit", string(StatusInTransit)},
		{"acknowledged", string(StatusAcknowledged)},
		{"queued", string(StatusQueued)},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge")
			orderUUID := fmt.Sprintf("uuid-forced-%d", i)
			oid, err := db.CreateOrder(orderUUID, TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
				OrderUUID: orderUUID, Found: true, Status: tc.target,
			}); err != nil {
				t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
			}
			o, _ := db.GetOrder(oid)
			if string(o.Status) != tc.target {
				t.Errorf("Status: got %q, want %q", o.Status, tc.target)
			}
		})
	}
}

// TestApplyCoreStatusSnapshot_AnEndingCarriesCoresReason pins that a boot
// reconcile's ending records the reason Core sent (ErrorDetail) — the failed
// toast and the history row both — rather than "startup reconciliation with
// core", which said nothing about why in exactly the case the live message was
// missed (2026-11-05).
func TestApplyCoreStatusSnapshot_AnEndingCarriesCoresReason(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")
	oid, err := db.CreateOrder("uuid-boot-fail", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	oid = testutil.Must(t, oid, err, "CreateOrder")

	const why = "Gave up after 45m · Cannot find path to new block target [PLN_05] (60009)"
	testutil.MustNoErr(t, mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-boot-fail", Found: true, Status: string(StatusFailed), ErrorDetail: why,
	}), "ApplyCoreStatusSnapshot")

	if want := []string{"retrieve:" + why}; fmt.Sprint(emitter.failed) != fmt.Sprint(want) {
		t.Errorf("failed emits = %q, want %q", emitter.failed, want)
	}
	hist, err := db.ListOrderHistory(oid)
	hist = testutil.Must(t, hist, err, "ListOrderHistory")
	if len(hist) == 0 || hist[len(hist)-1].Detail != why {
		t.Errorf("last history row = %+v, want detail %q", hist, why)
	}
}

func TestApplyCoreStatusSnapshot_UnknownStatusIsNoop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-weird", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-weird", Found: true, Status: "something_weird",
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusPending {
		t.Errorf("Status should be unchanged: got %q", o.Status)
	}
}

// TestApplyCoreStatusSnapshot_Reshuffling exercises the explicit
// Reshuffling arm added alongside the complex-order buried-reshuffle
// fix. Pre-fix, the snapshot switch's `default: return nil` silently
// dropped a Reshuffling status on edge reconciliation (e.g., after an
// edge restart while a compound was in flight), leaving the edge
// mirror stuck on a stale status.
func TestApplyCoreStatusSnapshot_Reshuffling(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-resh", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-resh", Found: true, Status: string(StatusReshuffling),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusReshuffling {
		t.Errorf("Status: got %q, want reshuffling", o.Status)
	}
}

// TestApplyCoreStatusSnapshot_SimpleRetrieveReshuffleSurfaces is the
// pre-existing-bug regression test that lands alongside the new
// feature: a simple-retrieve order driven into Reshuffling on the
// core side must surface on the edge mirror after snapshot
// reconciliation.
func TestApplyCoreStatusSnapshot_SimpleRetrieveReshuffleSurfaces(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-simple-resh", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-simple-resh", Found: true, Status: string(StatusReshuffling),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot: %v", err)
	}
	o, _ := db.GetOrder(oid)
	if o.Status != StatusReshuffling {
		t.Errorf("Status: got %q, want reshuffling", o.Status)
	}
}

func TestApplyCoreStatusSnapshot_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "no-such-order", Found: true, Status: string(StatusConfirmed),
	})
	if err == nil {
		t.Fatal("expected error for missing order")
	}
}

// ═══════════════════════════════════════════════════════════════════════
// The Core→Edge status mapping (orders.ApplyCoreStatus).
//
// ApplyCoreStatus is the live-push path's mapping (HandleOrderUpdate); the
// reconcile snapshot is a second function, ApplyCoreStatusSnapshot, that shares
// its terminal guard. It maps Core's pushed status vocabulary fully onto Edge —
// closing the gap where Edge previously discarded sourcing/dispatched/faulted
// and only branched on queued. These tests pin each arm.
// ═══════════════════════════════════════════════════════════════════════

// TestApplyCoreStatus_Faulted_TransitionsRow asserts that a faulted push sets
// StatusFaulted on Edge. Previously Edge had no writer for faulted and discarded
// it, leaving the amber UI affordances unreachable.
func TestApplyCoreStatus_Faulted_TransitionsRow(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-flt", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, StatusFaulted, "RDS FAILED"), "ApplyCoreStatus faulted")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusFaulted {
		t.Errorf("faulted push: status got %q, want %q", got.Status, StatusFaulted)
	}
}

// TestApplyCoreStatus_Dispatched_TransitionsRow covers the dispatched arm.
// acknowledged → dispatched is a valid shared-table edge.
func TestApplyCoreStatus_Dispatched_TransitionsRow(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-disp", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, StatusDispatched, "fleet created"), "ApplyCoreStatus dispatched")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusDispatched {
		t.Errorf("dispatched push: status got %q, want %q", got.Status, StatusDispatched)
	}
}

// TestApplyCoreStatus_Queued_TransitionsRow pins that the queued arm keeps
// its existing behavior under the new mapping (the one status Edge branched on
// before this mapping existed).
func TestApplyCoreStatus_Queued_TransitionsRow(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-q2", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, StatusQueued, "awaiting inventory"), "ApplyCoreStatus queued")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusQueued {
		t.Errorf("queued push: status got %q, want %q", got.Status, StatusQueued)
	}
}

// TestApplyCoreStatus_StagedDeliveredTerminal_Noop pins that statuses OWNED BY A
// DEDICATED ENVELOPE are NO-OPs in this mapping — order.staged, order.delivered,
// order.error, order.cancelled and order.skipped each carry fields this generic
// update does not have (bin snapshots, expiry, reason), and the mapping must NOT
// double-handle them. A staged push via the generic update path leaves the row
// alone; the dedicated OrderStaged envelope does the real write.
//
// `confirmed` USED TO BE IN THIS LIST AND DOES NOT BELONG. The invariant is
// "there is a dedicated envelope for this", and confirmation is the one terminal
// state with none — the fleet never reports it, because it is paperwork rather
// than movement, so nothing ever needed to carry it until Core started deciding
// it alone (the stuck-delivered sweep, the compound-child auto-confirm, the
// force-confirm button). Listing it here generalised from five statuses that do
// have an envelope to a sixth that never did, and pinned the silence: Core
// completed 115 of 331 Springfield swap legs over 14 days and the Edge rows sat
// at `delivered` until the next restart. Adoption is now asserted in
// core_confirm_adoption_test.go. Do not re-add it here without adding the
// envelope this list is about.
func TestApplyCoreStatus_StagedDeliveredTerminal_Noop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	for _, tc := range []struct {
		name string
		to   protocol.Status
	}{
		{"staged", StatusStaged},
		{"delivered", StatusDelivered},
		{"failed", StatusFailed},
		{"cancelled", StatusCancelled},
		{"skipped", StatusSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oid, _ := db.CreateOrder("uuid-noop-"+tc.name, TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
			_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
			_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
			_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

			order, _ := db.GetOrder(oid)
			// These are intentionally no-op in the generic mapping (must not error).
			testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, tc.to, "should noop"), "ApplyCoreStatus "+tc.name)

			got, _ := db.GetOrder(oid)
			if got.Status != StatusInTransit {
				t.Errorf("%s push via the generic mapping should be a no-op: got %q, want in_transit", tc.name, got.Status)
			}
		})
	}
}

// TestApplyCoreStatus_BackwardPushMirrorsCore pins that a Core-pushed status
// the shared table calls unreachable is still MIRRORED onto the Edge row.
//
// This REVERSES what this test previously asserted. The old behavior — return
// the error, leave the row untouched, "matching the old discard behavior" —
// meant every BACKWARD move Core makes was silently dropped: `in_transit ->
// queued` and `acknowledged -> queued` are not table edges, so a swap-hold or a
// waiting_for_material re-queue never reached the board. Springfield 2026-07-31
// measured 10 refusals in one day; one ALN_003 pair read "acknowledged" on the
// operator screen for 38 minutes while Core held it queued with no bin in the
// pool, and the refusal surfaced only as a swallowed journald line.
//
// The table itself is UNCHANGED — no edges added. What changed is that the
// Core->Edge mirror no longer consults it: Core owns order status and the Edge
// reflects it, which is what ApplyCoreStatusSnapshot has always done on the
// boot path ("Core is authoritative at boot"). The live path disagreeing with
// the boot path is why an edge restart appeared to fix this.
func TestApplyCoreStatus_BackwardPushMirrorsCore(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	for _, tc := range []struct {
		name string
		from protocol.Status
	}{
		{"from_in_transit", StatusInTransit},
		{"from_acknowledged", StatusAcknowledged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oid, _ := db.CreateOrder("uuid-back-"+tc.name, TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
			_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
			_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
			if tc.from == StatusInTransit {
				_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
			}

			order, _ := db.GetOrder(oid)
			testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, StatusQueued, "waiting for material"),
				"ApplyCoreStatus queued from "+string(tc.from))

			got, _ := db.GetOrder(oid)
			if got.Status != StatusQueued {
				t.Errorf("Core's queued push must be mirrored from %s: got %q, want queued", tc.from, got.Status)
			}
		})
	}
}

// TestApplyCoreStatus_TerminalIsNeverResurrected pins the one guard the mirror
// keeps: Core's terminal envelopes own the terminal edge, so a late non-terminal
// push must not raise an order from the dead.
func TestApplyCoreStatus_TerminalIsNeverResurrected(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-term", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusCancelled))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, StatusQueued, "late push"), "ApplyCoreStatus")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusCancelled {
		t.Errorf("terminal order must not be resurrected: got %q, want cancelled", got.Status)
	}
}

// TestApplyCoreStatusSnapshot_Faulted exercises the snapshot path: after an
// Edge restart, a snapshot carrying faulted reconciles the row (previously the
// default arm returned nil and the row was untouched).
func TestApplyCoreStatusSnapshot_Faulted(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-snap-faulted", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusAcknowledged))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))

	if err := mgr.ApplyCoreStatusSnapshot(protocol.OrderStatusSnapshot{
		OrderUUID: "uuid-snap-faulted", Found: true, Status: string(StatusFaulted),
	}); err != nil {
		t.Fatalf("ApplyCoreStatusSnapshot faulted: %v", err)
	}
	got, _ := db.GetOrder(oid)
	if got.Status != StatusFaulted {
		t.Errorf("snapshot faulted: got %q, want %q", got.Status, StatusFaulted)
	}
}

// TestApplyCoreStatus_ForcesFleetStatusOverSkippedIntermediate pins the SPR 2399
// fix: a live fleet-status push force-adopts even when Core coalesced the burst
// and dropped the intermediate steps. The edge, still at `pending`, must adopt
// in_transit — pending→in_transit is not a legal validated edge, and the old
// validated path rejected it and silently froze the mirror behind a stale status
// (which then hid the two-robot RELEASE, since swap_ready reads the stale status).
func TestApplyCoreStatus_ForcesFleetStatusOverSkippedIntermediate(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	// Born pending. (C1: queued→in_transit is a legal edge, so a row at queued
	// would pass through the validated path too and prove nothing.)
	oid, _ := db.CreateOrder("uuid-2399", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")

	// Core dropped `dispatched` and pushes in_transit straight from pending.
	if err := mgr.HandleCoreStatusPush("uuid-2399", StatusInTransit, "fleet state: RUNNING"); err != nil {
		t.Fatalf("HandleCoreStatusPush in_transit: %v", err)
	}
	got, err := db.GetOrder(oid)
	testutil.MustNoErr(t, err, "get order")
	if got.Status != StatusInTransit {
		t.Fatalf("edge status = %q, want in_transit — the fleet arm must force-adopt over the dropped `dispatched` step, not reject and freeze", got.Status)
	}
}

// TestApplyCoreStatus_TerminalNotResurrected: a stale/out-of-order fleet push
// after the edge already reached a terminal state must be ignored — forcing it
// would resurrect a finished order.
func TestApplyCoreStatus_TerminalNotResurrected(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-term", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	if err := db.UpdateOrderStatus(oid, string(StatusCancelled)); err != nil {
		t.Fatalf("seed terminal: %v", err)
	}

	if err := mgr.HandleCoreStatusPush("uuid-term", StatusInTransit, "stale fleet push"); err != nil {
		t.Fatalf("HandleCoreStatusPush: %v", err)
	}
	got, err := db.GetOrder(oid)
	testutil.MustNoErr(t, err, "get order")
	if got.Status != StatusCancelled {
		t.Fatalf("terminal edge order moved to %q by a stale fleet push — must stay cancelled", got.Status)
	}
}

// ───────────────────────────────────────────────────────────────────────
// lookupPayloadMeta — exercised via CreateMoveOrder, which threads the
// (desc, code) pair into the OrderRequest envelope.
// ───────────────────────────────────────────────────────────────────────

func TestLookupPayloadMeta_NilProcessNode_NoLookup(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	if _, err := mgr.CreateMoveOrder(nil, 1, "S", "D", false, NoDemand()); err != nil {
		t.Fatalf("CreateMoveOrder: %v", err)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.PayloadCode != "" || req.PayloadDesc != "" {
		t.Errorf("expected empty payload meta with nil node, got code=%q desc=%q",
			req.PayloadCode, req.PayloadDesc)
	}
}

func TestLookupPayloadMeta_ActiveStyleOnly(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	pid, sid, nid := seedProcessStyleNode(t, db, "P-LM", "S-LM", "CN-LM")
	_ = seedClaim(t, db, sid, "CN-LM", "PL-ACTIVE")
	active := sid
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &active), "SetActiveStyle")

	if _, err := mgr.CreateMoveOrder(&nid, 1, "S", "D", false, NoDemand()); err != nil {
		t.Fatalf("CreateMoveOrder: %v", err)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.PayloadCode != "PL-ACTIVE" {
		t.Errorf("PayloadCode: got %q, want PL-ACTIVE", req.PayloadCode)
	}
}

func TestLookupPayloadMeta_TargetStyleOverridesActiveDuringChangeover(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	pid, activeSid, nid := seedProcessStyleNode(t, db, "P-TS", "S-active", "CN-TS")
	_ = seedClaim(t, db, activeSid, "CN-TS", "PL-OLD")

	targetSid, err := db.CreateStyle("S-target", "", pid)
	if err != nil {
		t.Fatalf("CreateStyle target: %v", err)
	}
	_ = seedClaim(t, db, targetSid, "CN-TS", "PL-NEW")

	active := activeSid
	target := targetSid
	_ = db.SetActiveStyle(pid, &active)
	_ = db.SetTargetStyle(pid, &target)

	if _, err := mgr.CreateMoveOrder(&nid, 1, "S", "D", false, NoDemand()); err != nil {
		t.Fatalf("CreateMoveOrder: %v", err)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.PayloadCode != "PL-NEW" {
		t.Errorf("PayloadCode should prefer target style during changeover: got %q, want PL-NEW", req.PayloadCode)
	}
}

func TestLookupPayloadMeta_NoActiveStyleFallsThrough(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	_, _, nid := seedProcessStyleNode(t, db, "P-NA", "S-NA", "CN-NA")
	// Don't set ActiveStyleID — lookup should early-return empty.

	if _, err := mgr.CreateMoveOrder(&nid, 1, "S", "D", false, NoDemand()); err != nil {
		t.Fatalf("CreateMoveOrder: %v", err)
	}
	var req protocol.OrderRequest
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRequest, &req)
	if req.PayloadCode != "" {
		t.Errorf("PayloadCode: got %q, want empty (no active style)", req.PayloadCode)
	}
}

// ───────────────────────────────────────────────────────────────────────
// Release / Abort / Redirect / Transition / Confirm happy paths + guards.
// ───────────────────────────────────────────────────────────────────────

func TestReleaseOrder_HappyPath(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-rel", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
	_ = db.UpdateOrderStatus(oid, string(StatusStaged))

	testutil.MustNoErr(t, mgr.ReleaseOrder(oid, nil, "", nil), "ReleaseOrder")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusInTransit {
		t.Errorf("Status: got %q, want in_transit", o.Status)
	}

	var rel protocol.OrderRelease
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRelease, &rel)
	if rel.OrderUUID != "uuid-rel" {
		t.Errorf("OrderRelease.OrderUUID: got %q", rel.OrderUUID)
	}
	if rel.RemainingUOP != nil {
		t.Errorf("OrderRelease.RemainingUOP: got %v, want nil (plain ReleaseOrder call)", rel.RemainingUOP)
	}
	if rel.CalledBy != "" {
		t.Errorf("OrderRelease.CalledBy: got %q, want empty (system caller)", rel.CalledBy)
	}
}

// TestReleaseOrder_ThreadsCalledBy verifies that calledBy lands on the
// envelope so Core's bin audit can record operator identity instead of
// always writing actor=system.
func TestReleaseOrder_ThreadsCalledBy(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-cb", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
	_ = db.UpdateOrderStatus(oid, string(StatusStaged))

	testutil.MustNoErr(t, mgr.ReleaseOrder(oid, nil, "stephen-station-7", nil), "ReleaseOrder")
	var rel protocol.OrderRelease
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRelease, &rel)
	if rel.CalledBy != "stephen-station-7" {
		t.Errorf("OrderRelease.CalledBy: got %q, want %q", rel.CalledBy, "stephen-station-7")
	}
}

// TestReleaseOrder_ThreadsRemainingUOP verifies that a non-nil remainingUOP
// passed to ReleaseOrder lands on the OrderRelease envelope. Asserted at three
// values to cover Core's nil/zero/positive routing semantics in
// BinManifestService.SyncOrClearForReleased.
func TestReleaseOrder_ThreadsRemainingUOP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		uop  *int
	}{
		{"nil_unchanged", nil},
		{"zero_clears", func() *int { z := 0; return &z }()},
		{"positive_syncs", func() *int { v := 800; return &v }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge")

			oid, _ := db.CreateOrder("uuid-uop-"+tc.name, TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
			_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
			_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
			_ = db.UpdateOrderStatus(oid, string(StatusStaged))

			testutil.MustNoErr(t, mgr.ReleaseOrder(oid, tc.uop, "", nil), "ReleaseOrder")
			var rel protocol.OrderRelease
			decodeOnlyOutboxPayload(t, db, protocol.TypeOrderRelease, &rel)
			switch {
			case tc.uop == nil && rel.RemainingUOP != nil:
				t.Errorf("RemainingUOP: got %v, want nil", *rel.RemainingUOP)
			case tc.uop != nil && rel.RemainingUOP == nil:
				t.Errorf("RemainingUOP: got nil, want *%d", *tc.uop)
			case tc.uop != nil && rel.RemainingUOP != nil && *rel.RemainingUOP != *tc.uop:
				t.Errorf("RemainingUOP: got %d, want %d", *rel.RemainingUOP, *tc.uop)
			}
		})
	}
}

func TestReleaseOrder_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	err := mgr.ReleaseOrder(99999, nil, "", nil)
	if err == nil {
		t.Fatal("expected error for missing order")
	}
}

func TestAbortOrder_HappyPath_QueuesCancelAndTransitions(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge")

	oid, _ := db.CreateOrder("uuid-abrt", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	testutil.MustNoErr(t, mgr.CancelOrder(oid), "CancelOrder")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusCancelled {
		t.Errorf("Status: got %q, want cancelled", o.Status)
	}

	var cancel protocol.OrderCancel
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderCancel, &cancel)
	if cancel.OrderUUID != "uuid-abrt" || cancel.Reason == "" {
		t.Errorf("OrderCancel: %+v", cancel)
	}
	if len(emitter.completed) == 0 {
		t.Error("expected completed event on terminal transition")
	}
}

func TestAbortOrder_RejectsTerminal(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-abrt-t", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusCancelled))

	err := mgr.CancelOrder(oid)
	if err == nil {
		t.Fatal("expected error aborting terminal order")
	}
	if !strings.Contains(err.Error(), "terminal") {
		t.Errorf("error should mention terminal state: %v", err)
	}
}

// TestAbortOrder_RefusesADeliveredOrder: no cancel on a delivered order, or past
// it (the owner's ruling of 2026-11-25, final brief 1e). A delivered order's cart
// is set down. Every abort door refuses it, in the words a plant person reads
// on the Orders page's toast (it is delivered: confirm it), and nothing changes:
// the row stays delivered and no order.cancel is queued. The refusal is
// ErrDelivered, which the changeover CANCEL reads. RED at 37146992, where the
// abort guarded only an order that had ended.
func TestAbortOrder_RefusesADeliveredOrder(t *testing.T) {
	t.Parallel()
	for _, door := range []struct {
		name  string
		abort func(m *Manager, id int64) error
	}{
		{"CancelOrder", func(m *Manager, id int64) error { return m.CancelOrder(id) }},
		{"CancelOrderWithReason", func(m *Manager, id int64) error { return m.CancelOrderWithReason(id, "changeover cancelled") }},
		{"CancelOrderAsEdge", func(m *Manager, id int64) error { return m.CancelOrderAsEdge(id, protocol.CancelReasonLineIdle) }},
		{"CancelOrderByPerson", func(m *Manager, id int64) error { return m.CancelOrderByPerson(id) }},
	} {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge")
			oid, err := db.CreateOrder("uuid-abrt-d", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
			oid = testutil.Must(t, oid, err, "CreateOrder")
			testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(StatusDelivered)), "delivered")

			err = door.abort(mgr, oid)
			if err == nil {
				t.Fatal("the abort of a delivered order was taken, want it refused")
			}
			if !errors.Is(err, ErrDelivered) {
				t.Errorf("the refusal %v is not ErrDelivered, which its callers read", err)
			}
			if words := err.Error(); !strings.Contains(words, "delivered") || !strings.Contains(words, "Confirm it") {
				t.Errorf("the refusal says %q, want that the order is delivered and to confirm it", words)
			}
			o, err := db.GetOrder(oid)
			o = testutil.Must(t, o, err, "GetOrder")
			if o.Status != StatusDelivered {
				t.Errorf("after the refusal the row reads %q, want delivered", o.Status)
			}
			msgs, err := db.ListPendingOutbox(100)
			msgs = testutil.Must(t, msgs, err, "ListPendingOutbox")
			for _, m := range msgs {
				if m.MsgType == protocol.TypeOrderCancel {
					t.Errorf("an order.cancel was queued for the refused abort")
				}
			}
		})
	}
}

func TestAbortOrder_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	err := mgr.CancelOrder(99999)
	if err == nil {
		t.Fatal("expected error for missing order")
	}
}

func TestTransitionOrder_DelegatesToLifecycle(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-t", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, mgr.TransitionOrder(oid, StatusSubmitted, "test"), "TransitionOrder")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusSubmitted {
		t.Errorf("Status: got %q, want submitted", o.Status)
	}
}

func TestHandleDeliveredNotice_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	err := mgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: "missing-uuid"})
	if err == nil {
		t.Fatal("expected error for missing order")
	}
}

// TestHandleDeliveredNotice_FactsNoDeliveredWordCanMeetAreNotKept — a versioned
// order's order.delivered writes its facts on the row and holds them for Core's
// delivered word, which runs the follow-ons (deliveredFactsIn, coreDelivered). A
// dug refill never gets that word: Core confirms the station's order when its
// dig's last leg confirms (CompleteCompound), and since the seventh answers (A4)
// the dig's retrieve leg's delivered names that order. Core does not move an
// ended order, so facts still held when it ends, or arriving after it ended,
// can meet nothing and are not kept (they were held in memory until the Edge
// restarted, one per dug refill). The bin id is on the row either way.
//
// Core's confirm is the dug refill's delivery, so facts held when it comes run
// the delivered follow-ons, once, and the confirm is Core's own: an
// auto-confirmed order sends no receipt of its own. Facts that land after the
// end run nothing (Core queues them before its status word, so that order is
// not Core's).
func TestHandleDeliveredNotice_FactsNoDeliveredWordCanMeetAreNotKept(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		confirmFirst  bool
		wantDelivered []string
	}{
		{name: "the delivered, then Core's confirm", wantDelivered: []string{"uuid-dug:7"}},
		{name: "Core's confirm, then the delivered", confirmFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			em := &capturingEmitter{}
			mgr := NewManager(db, em, "edge")
			oid, err := db.CreateOrder("uuid-dug", TypeRetrieve, nil, false, 1, "LINE-1", "", "", protocol.Height{}, true, "", "", "")
			testutil.MustNoErr(t, err, "create order")
			word := func(s protocol.Status, v int64) {
				testutil.MustNoErr(t, mgr.ApplyCoreUpdate(&protocol.OrderUpdate{OrderUUID: "uuid-dug", Status: string(s), Version: v}),
					"Core's word "+string(s))
			}
			bin := int64(7)
			delivered := func() {
				testutil.MustNoErr(t, mgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: "uuid-dug", BinID: &bin,
					DeliveredAt: time.Now()}), "order.delivered")
			}
			word(StatusReshuffling, 2)
			if tc.confirmFirst {
				word(StatusConfirmed, 3)
				delivered()
			} else {
				delivered()
				word(StatusConfirmed, 3)
			}
			if _, kept := mgr.deliveredFacts.Load(oid); kept {
				t.Errorf("order %d ended and its delivered facts are still held for a word Core will not send", oid)
			}
			row, err := db.GetOrder(oid)
			testutil.MustNoErr(t, err, "read the order")
			if row.Status != StatusConfirmed || row.BinID == nil || *row.BinID != bin {
				t.Errorf("order is %s with bin %v, want confirmed with bin %d", row.Status, row.BinID, bin)
			}
			word(StatusConfirmed, 3) // a repeat of Core's word runs nothing again
			if !slices.Equal(em.delivered, tc.wantDelivered) {
				t.Errorf("delivered follow-ons ran for %v, want %v", em.delivered, tc.wantDelivered)
			}
			msgs, err := db.ListPendingOutbox(100)
			testutil.MustNoErr(t, err, "read the outbox")
			for _, m := range msgs {
				if m.MsgType == protocol.TypeOrderReceipt {
					t.Errorf("the auto-confirmed dug order sent a receipt: Core's confirm is the confirm")
				}
			}
		})
	}
}

func TestConfirmDelivery_RequiresDelivered(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-cr", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))

	err := mgr.ConfirmDelivery(oid, 5)
	if err == nil {
		t.Fatal("expected error confirming non-delivered order")
	}
	if !strings.Contains(err.Error(), "delivered") {
		t.Errorf("error should mention delivered status: %v", err)
	}
}

func TestConfirmDelivery_HappyPath(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-ch", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusSubmitted))
	_ = db.UpdateOrderStatus(oid, string(StatusInTransit))
	_ = db.UpdateOrderStatus(oid, string(StatusDelivered))

	testutil.MustNoErr(t, mgr.ConfirmDelivery(oid, 9), "ConfirmDelivery")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusConfirmed {
		t.Errorf("Status: got %q, want confirmed", o.Status)
	}
	if o.FinalCount == nil || *o.FinalCount != 9 {
		t.Errorf("FinalCount: %v, want 9", o.FinalCount)
	}

	var r protocol.OrderReceipt
	decodeOnlyOutboxPayload(t, db, protocol.TypeOrderReceipt, &r)
	if r.FinalCount != 9 || r.ReceiptType != "confirmed" {
		t.Errorf("OrderReceipt: %+v", r)
	}
}

func TestSubmitOrder_RetrieveDoesNotBuildWaybill(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-so", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, mgr.SubmitOrder(oid), "SubmitOrder")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusSubmitted {
		t.Errorf("Status: got %q, want submitted", o.Status)
	}
}

func TestSubmitOrder_MissingOrder(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	if err := mgr.SubmitOrder(99999); err == nil {
		t.Fatal("expected error for missing order")
	}
}

// TestCreateComplexOrder_AutoConfirmSplit covers the Bug 2a fix
// (plant-test 2026-04-27 SMN_001 / SMN_002 teleport): Order B (evac) on
// a two-robot swap ends at the supermarket / outbound staging where no
// operator is present to press CONFIRM. Pre-fix, both legs were created
// with AutoConfirm=false, so Order B sat in `delivered` until something
// (admin page, global flag) advanced it — leaving a window during which
// the fulfillment scanner could re-claim the bin and have the late
// CONFIRMED clobber state.
//
// CreateComplexOrderWithAutoConfirm sets the flag to true so handleDelivered
// instantly transitions delivered → confirmed via Manager.ConfirmDelivery,
// closing the race window. CreateComplexOrder retains the manual-confirm
// default for lineside deliveries.
func TestCreateComplexOrder_AutoConfirmSplit(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	steps := []protocol.ComplexOrderStep{
		{Action: "pickup", Node: "LINE1"},
		{Action: "dropoff", Node: "AMRSM"},
	}

	manual, err := mgr.CreateComplexOrder(nil, 1, "LINE1", "LINE1", steps, NoDemand())
	if err != nil {
		t.Fatalf("CreateComplexOrder: %v", err)
	}
	if manual.AutoConfirm {
		t.Errorf("CreateComplexOrder: AutoConfirm=true, want false (lineside delivery requires operator press)")
	}

	auto, err := mgr.CreateComplexOrderWithAutoConfirm(nil, 1, "", "LINE1", steps, NoDemand())
	if err != nil {
		t.Fatalf("CreateComplexOrderWithAutoConfirm: %v", err)
	}
	if !auto.AutoConfirm {
		t.Errorf("CreateComplexOrderWithAutoConfirm: AutoConfirm=false, want true. " +
			"Bug 2a regression: evac legs to the supermarket would sit in delivered until " +
			"manually confirmed, re-opening the FINISHED→CONFIRMED race window where " +
			"the fulfillment scanner re-claims the bin and the late confirm teleports it back.")
	}
}

// TestMirrorFollowsCore_ForwardJumpLandsAndAlarms is W2, and it reproduces the
// three-robot wedge by doing what the wire did: skipping a notification.
//
// Core walked reshuffling → queued → … → staged. The Edge was told only about
// the last step. reshuffling → staged is not a legal STEP, so the validated path
// refused it and the mirror stayed at `reshuffling` forever — rejecting every
// later push, showing a board that could not offer Release, and holding a robot
// for the length of the soak (§12.49).
//
// It is a legal DESTINATION, though: every state between exists and Core has
// already passed through them. So the mirror catches up in one move and says so.
func TestMirrorFollowsCore_ForwardJumpLandsAndAlarms(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, err := db.CreateOrder("uuid-jump", TypeComplex, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// The dig: Core put the parent in `reshuffling` and told the Edge that much.
	testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(StatusReshuffling)), "set reshuffling")

	// THE SUPPRESSED NOTIFICATION: nothing tells the Edge about `queued`. The
	// next thing it hears is Core reporting the order staged.
	testutil.MustNoErr(t, mgr.HandleDispatchReply("uuid-jump", ReplyStaged, "", "", "dwelling at staging"),
		"staged reply after a skipped notification must not error")

	// (a) THE JUMP LANDS — no wedge.
	o, err := db.GetOrder(oid)
	testutil.MustNoErr(t, err, "reload")
	if o.Status != StatusStaged {
		t.Fatalf("status = %q, want %q. The mirror refused to follow the authority, which is the "+
			"wedge: it stays behind Core forever, rejects every later push, and the board never "+
			"offers Release", o.Status, StatusStaged)
	}

	// (b) AND THE ALARM FIRES, naming the transition well enough to find the
	// missing notification.
	hist, err := db.ListOrderHistory(oid)
	testutil.MustNoErr(t, err, "history")
	var jump string
	for _, h := range hist {
		if strings.Contains(h.Detail, mirrorJumpDetail) {
			jump = h.Detail
		}
	}
	if jump == "" {
		t.Fatalf("no %q history row. A silent catch-up is worse than the refusal: the mirror is "+
			"correct and nobody learns that a transition somewhere stopped notifying", mirrorJumpDetail)
	}
	if !strings.Contains(jump, string(StatusReshuffling)) || !strings.Contains(jump, string(StatusStaged)) {
		t.Errorf("alarm detail %q does not name both ends of the jump — it has to say which "+
			"transition to go looking for", jump)
	}
}

// TestMirrorFollowsCore_BackwardAndImpossibleStayRefused keeps the strictness
// where it still means something. A forward jump is "I missed a message"; these
// are not, and accepting them would let a terminal be resurrected or a bogus
// status be written because the sender was wrong.
func TestMirrorFollowsCore_BackwardAndImpossibleStayRefused(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-term", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(StatusConfirmed)), "set confirmed")

	// Confirmed is terminal: nothing is reachable from it, so this is not a
	// forward jump and must not resurrect the order. Transition's terminal arm
	// absorbs it idempotently rather than erroring — what matters is the status.
	_ = mgr.HandleDispatchReply("uuid-term", ReplyStaged, "", "", "late staged push")
	o, _ := db.GetOrder(oid)
	if o.Status != StatusConfirmed {
		t.Errorf("status = %q, want %q — a terminal order was moved by a late push. Nothing is "+
			"reachable from a terminal, so this can never be a missed notification", o.Status, StatusConfirmed)
	}

	// And the predicate itself, stated directly.
	if protocol.IsForwardJump(StatusConfirmed, StatusStaged) {
		t.Error("IsForwardJump(confirmed, staged) = true — a terminal has no outgoing edges")
	}
	if !protocol.IsForwardJump(StatusReshuffling, StatusStaged) {
		t.Error("IsForwardJump(reshuffling, staged) = false — staged IS reachable from reshuffling " +
			"via queued, which is exactly the gap the wedge fell into")
	}
	if protocol.IsForwardJump(StatusQueued, StatusDispatched) {
		t.Error("IsForwardJump(queued, dispatched) = true — that is a legal single step, not a jump")
	}
}

// A delivered with no Edge order row (a Core-admin move) can't be found by
// UUID: HandleDeliveredNotice reports that and emits one fallback naming the
// carrier and the node, for the check. The carrier's identity is its landing's
// (engine TestFallbackDelivered_RecordsTheCarrier).
func TestHandleDelivered_FallbackNamesTheCarrierAndNode(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	emitter := &capturingEmitter{}
	mgr := NewManager(db, emitter, "edge.station")

	binID := int64(7788)
	err := mgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: "uuid-core-admin-no-edge-row",
		BinID: &binID, DeliveryNode: "ALN_007"})
	if err == nil {
		t.Fatal("expected the not-found error — that is what puts this on the fallback path")
	}
	if len(emitter.fallbacks) != 1 || emitter.fallbacks[0] != (capturedFallback{binID, "ALN_007"}) {
		t.Fatalf("fallbacks = %+v, want one naming bin %d at ALN_007", emitter.fallbacks, binID)
	}
}

// askedRow is an order at status that Core has told at version 2: a row the
// one cancel door asks for.
func askedRow(t *testing.T, db *store.DB, uuid string, status protocol.Status) int64 {
	t.Helper()
	oid, err := db.CreateOrder(uuid, TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	oid = testutil.Must(t, oid, err, "CreateOrder")
	testutil.MustNoErr(t, db.UpdateOrderStatus(oid, string(status)), "put at "+string(status))
	_, err = db.DB.Exec(`UPDATE orders SET core_version = 2 WHERE id = ?`, oid)
	testutil.MustNoErr(t, err, "Core's version")
	return oid
}

// TestAskCancel_TheOneDoor: the one cancel door (final brief 5c). On a row
// whose status is Core's versioned word it asks: one order.cancel with the
// flag and the cancel on the row, in one transaction, no status and no
// history row; a second ask sends nothing. A delivered row and an ended one
// are refused, sending nothing. A row with no versioned word keeps today's
// body: ended at the tap, the cancel without the flag.
func TestAskCancel_TheOneDoor(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	asked := askedRow(t, db, "uuid-ask", StatusInTransit)
	testutil.MustNoErr(t, mgr.AskCancel(asked, CancelAsk{By: domain.CancelByPerson}), "ask")
	testutil.MustNoErr(t, mgr.AskCancel(asked, CancelAsk{By: domain.CancelByPerson}), "ask again")
	var cancel protocol.OrderCancel
	env := decodeOnlyOutboxPayload(t, db, protocol.TypeOrderCancel, &cancel)
	if cancel.OrderUUID != "uuid-ask" || cancel.Reason != operatorCancelReason || !cancel.Intent || cancel.Actor != "" {
		t.Errorf("the ask sent %+v, want the person's reason, asking", cancel)
	}
	o, err := db.GetOrder(asked)
	o = testutil.Must(t, o, err, "GetOrder")
	if o.Status != StatusInTransit || !o.CancelSent {
		t.Errorf("after the ask the row reads %s sent=%v, want in_transit and the cancel sent", o.Status, o.CancelSent)
	}
	in, err := domain.DecodeCancelIntent(o.CancelIntent)
	in = testutil.Must(t, in, err, "decode the cancel")
	if in.Env != env.ID || in.By != domain.CancelByPerson || in.Reason != operatorCancelReason {
		t.Errorf("the row's cancel is %+v, want envelope %s, by a person", in, env.ID)
	}
	hist, err := db.ListOrderHistory(asked)
	hist = testutil.Must(t, hist, err, "ListOrderHistory")
	if len(hist) != 0 {
		t.Errorf("the ask wrote history %+v, want none", hist)
	}

	for _, s := range []protocol.Status{StatusDelivered, StatusConfirmed} {
		id := askedRow(t, db, "uuid-ask-"+string(s), s)
		if err := mgr.AskCancel(id, CancelAsk{}); err == nil {
			t.Errorf("the ask of a %s row was taken, want it refused", s)
		}
	}
	if s := mgr.AskCancel(askedRow(t, db, "uuid-ask-dl", StatusDelivered), CancelAsk{}); !errors.Is(s, ErrDelivered) {
		t.Errorf("the ask of a delivered row answered %v, want ErrDelivered", s)
	}

	plain, err := db.CreateOrder("uuid-plain", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	plain = testutil.Must(t, plain, err, "CreateOrder")
	testutil.MustNoErr(t, db.UpdateOrderStatus(plain, string(StatusInTransit)), "in transit")
	testutil.MustNoErr(t, mgr.AskCancel(plain, CancelAsk{Reason: "changeover cancelled"}), "ask a row with no version")
	po, err := db.GetOrder(plain)
	po = testutil.Must(t, po, err, "GetOrder")
	if po.Status != StatusCancelled || po.CancelIntent != "" {
		t.Errorf("a row with no versioned word reads %s %q after the door, want cancelled at the tap", po.Status, po.CancelIntent)
	}
	msgs, err := db.ListPendingOutbox(100)
	msgs = testutil.Must(t, msgs, err, "ListPendingOutbox")
	if n := len(msgs); n != 2 {
		t.Errorf("the outbox holds %d messages, want the ask's and today's cancel", n)
	}
}

// TestAwaitCancel_AnswersAsTheAsksDo: the tap's wait (final brief 5d) answers
// cancelled when Core's word ends the order inside it, Core's sentence when
// Core refuses, and "sent; Core has not answered yet" when the wait runs out;
// a row ended at the tap answers at once.
func TestAwaitCancel_AnswersAsTheAsksDo(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	plain, err := db.CreateOrder("uuid-wait-plain", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	plain = testutil.Must(t, plain, err, "CreateOrder")
	testutil.MustNoErr(t, db.UpdateOrderStatus(plain, string(StatusInTransit)), "in transit")
	testutil.MustNoErr(t, mgr.AskCancel(plain, CancelAsk{}), "the tap")
	if a, err := mgr.AwaitCancel(plain, time.Hour); err != nil || !a.Cancelled {
		t.Errorf("a row ended at the tap answered %+v %v, want cancelled at once", a, err)
	}

	quiet := askedRow(t, db, "uuid-wait-quiet", StatusInTransit)
	testutil.MustNoErr(t, mgr.AskCancel(quiet, CancelAsk{}), "the tap")
	if a, err := mgr.AwaitCancel(quiet, 20*time.Millisecond); err != nil || !a.Pending || a.Sentence(quiet) != CancelPendingNotice {
		t.Errorf("a cancel Core did not answer answered %+v %v, want pending %q", a, err, CancelPendingNotice)
	}

	for _, tc := range []struct {
		name   string
		answer func(id int64, uuid, env string)
		want   CancelAnswer
	}{
		{"Core's word", func(id int64, uuid, env string) {
			testutil.MustNoErr(t, mgr.ApplyCoreWord(uuid, CoreWord{Status: StatusCancelled, Version: 3}), "Core's cancelled")
		}, CancelAnswer{Cancelled: true}},
		{"Core's refusal", func(id int64, uuid, env string) {
			mgr.RefuseCancel(env, uuid, "The cart was set down.")
		}, CancelAnswer{Refused: "The cart was set down."}},
	} {
		id := askedRow(t, db, "uuid-wait-"+tc.name, StatusInTransit)
		testutil.MustNoErr(t, mgr.AskCancel(id, CancelAsk{}), "the tap")
		o, err := db.GetOrder(id)
		o = testutil.Must(t, o, err, "GetOrder")
		in, err := domain.DecodeCancelIntent(o.CancelIntent)
		in = testutil.Must(t, in, err, "decode")
		go func() {
			time.Sleep(20 * time.Millisecond)
			tc.answer(id, o.UUID, in.Env)
		}()
		start := time.Now()
		a, err := mgr.AwaitCancel(id, 10*time.Second)
		if err != nil || a != tc.want {
			t.Errorf("%s: the tap answered %+v %v, want %+v", tc.name, a, err, tc.want)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: the tap waited %s, want it woken by the answer", tc.name, d)
		}
	}
}
