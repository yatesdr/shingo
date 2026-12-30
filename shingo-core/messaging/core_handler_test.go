//go:build docker

package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"shingo/protocol"
	"shingo/protocol/router"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/messaging/middleware"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// TestCoreHandler_TheAckAndTheRegisteredReplyNameTheirAsk: Core's heartbeat
// ack names the heartbeat it answers, and its registered reply the register,
// by envelope id (CorID), as they reach the outbox; the Edge takes either
// only as the answer to an ask of its own process (shingo-edge engine
// TakeCoreAnswer), so an answer naming nothing would be refused.
func TestCoreHandler_TheAckAndTheRegisteredReplyNameTheirAsk(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewCoreDataService(db, NewCoreHandler(db, nil, "core", "dispatch", nil), service.EpochAnnounce{})
	src, dst := protocol.Address{Role: protocol.RoleEdge, Station: "edge.cor"}, protocol.Address{Role: protocol.RoleCore}
	register, err := protocol.NewDataEnvelope(protocol.SubjectEdgeRegister, src, dst, &protocol.EdgeRegister{})
	testutil.MustNoErr(t, err, "register")
	heartbeat, err := protocol.NewDataEnvelope(protocol.SubjectEdgeHeartbeat, src, dst, &protocol.EdgeHeartbeat{})
	testutil.MustNoErr(t, err, "heartbeat")

	svc.HandleEdgeRegister(register, &protocol.EdgeRegister{})
	svc.HandleEdgeHeartbeat(heartbeat, &protocol.EdgeHeartbeat{})

	want := map[string]string{protocol.SubjectEdgeRegistered: register.ID, protocol.SubjectEdgeHeartbeatAck: heartbeat.ID}
	rows, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "outbox")
	got := map[string]string{}
	for _, row := range rows {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(row.Payload, &env), "decode envelope")
		var d protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&d), "decode data")
		if _, answer := want[d.Subject]; answer {
			got[d.Subject] = env.CorID
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Core's answers name %v, want the ids of the asks they answer, %v", got, want)
	}
}

type countingBackend struct {
	cancels int
	creates int
}

func (m *countingBackend) CreateOrder(req fleet.CreateOrderRequest) (fleet.TransportOrderResult, error) {
	m.creates++
	return fleet.TransportOrderResult{}, fmt.Errorf("mock: not connected")
}
func (m *countingBackend) CancelOrder(vendorOrderID string) error {
	m.cancels++
	return nil
}
func (m *countingBackend) SetOrderPriority(vendorOrderID string, priority int) error {
	return nil
}
func (m *countingBackend) Ping() error                             { return nil }
func (m *countingBackend) Name() string                            { return "counting" }
func (m *countingBackend) MapState(vendorState string) string      { return vendorState }
func (m *countingBackend) IsTerminalState(vendorState string) bool { return false }
func (m *countingBackend) Reconfigure(cfg fleet.ReconfigureParams) {}
func (m *countingBackend) ReleaseOrder(vendorOrderID string, blocks []fleet.OrderBlock, complete bool) error {
	return nil
}

type noopEmitter struct{}

func (noopEmitter) EmitOrderReceived(orderID int64, edgeUUID, stationID string, orderType protocol.OrderType, payloadCode, deliveryNode string) {
}
func (noopEmitter) EmitOrderDispatched(orderID int64, vendorOrderID, sourceNode, destNode string) {}
func (noopEmitter) EmitOrderFailed(orderID int64, edgeUUID, stationID, errorCode, detail string, recovers *int64) {
}
func (noopEmitter) EmitOrderSkipped(orderID int64, edgeUUID, stationID, errorCode, detail string) {}
func (noopEmitter) EmitOrderCancelled(orderID int64, edgeUUID, stationID, reason, previousStatus string, code protocol.TermCode, byPerson bool, recovers *int64) {
}
func (noopEmitter) EmitOrderCompleted(orderID int64, edgeUUID, stationID string, recovers *int64) {}
func (noopEmitter) EmitOrderResumed(orderID int64, edgeUUID, stationID string)                    {}
func (noopEmitter) ProjectOrder(stationID string, projection protocol.OrderProjection)            {}

func TestCoreHandlerDeduplicatesRedirectByEnvelopeID(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	line := &nodes.Node{Name: "LINE-1", Enabled: true}
	dest := &nodes.Node{Name: "LINE-2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "create line node")
	testutil.MustNoErr(t, db.CreateNode(dest), "create destination node")

	// PRE-DISPATCH, and that is now the only redirectable state — mid-transit
	// redirect is circuit-broken at the handler (dispatch/dispatcher.go), so a
	// dispatched order would be refused and this test would be measuring the
	// refusal rather than the dedup it is named for.
	order := &orders.Order{
		EdgeUUID:     "uuid-redir",
		StationUID:   "edge.1",
		OrderType:    dispatch.OrderTypeMove,
		Status:       dispatch.StatusQueued,
		Quantity:     1,
		SourceNode:   line.Name,
		DeliveryNode: line.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	backend := &countingBackend{}
	dispatcher := dispatch.NewDispatcher(db, backend, noopEmitter{}, "core", "dispatch", nil)
	handler := NewCoreHandler(db, nil, "core", "dispatch", dispatcher)
	dedupMW := middleware.NewInboxDedup(db, nil, nil)

	env := &protocol.Envelope{
		ID:   "msg-redirect-1",
		Type: protocol.TypeOrderRedirect,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
		Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
	}
	req := &protocol.OrderRedirect{OrderUUID: order.EdgeUUID, NewDeliveryNode: dest.Name}

	dispatchOnce := func() {
		dedupMW(env, env.Type, func() { handler.HandleOrderRedirect(env, req) })
	}
	dispatchOnce()
	dispatchOnce()

	// The observable is the fleet CREATE, not a cancel: a pre-dispatch redirect has
	// no live vendor order to terminate. Two identical envelopes, one create.
	if backend.creates != 1 {
		t.Fatalf("expected the redirect to reach the fleet once, got %d creates", backend.creates)
	}
	if backend.cancels != 0 {
		t.Fatalf("a pre-dispatch redirect must terminate nothing, got %d cancels", backend.cancels)
	}
	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "get order")
	if got.DeliveryNode != dest.Name {
		t.Fatalf("expected delivery node %q, got %q", dest.Name, got.DeliveryNode)
	}
}

func TestCoreHandlerDeduplicatesOrderRequestByEnvelopeID(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	dest := &nodes.Node{Name: "LINE-REQ", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create destination node")
	payload := &payloads.Payload{Code: "PART-A", Description: "Part A", UOPCapacity: 10}
	testutil.MustNoErr(t, db.CreatePayload(payload), "create payload")

	backend := &countingBackend{}
	dispatcher := dispatch.NewDispatcher(db, backend, noopEmitter{}, "core", "dispatch", nil)
	handler := NewCoreHandler(db, nil, "core", "dispatch", dispatcher)
	dedupMW := middleware.NewInboxDedup(db, nil, nil)

	env := &protocol.Envelope{
		ID:   "msg-request-1",
		Type: protocol.TypeOrderRequest,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
		Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
	}
	req := &protocol.OrderRequest{
		OrderUUID:    "uuid-request-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  payload.Code,
		DeliveryNode: dest.Name,
		Quantity:     1,
	}

	dispatchOnce := func() {
		dedupMW(env, env.Type, func() { handler.HandleOrderRequest(env, req) })
	}
	dispatchOnce()
	dispatchOnce()

	orders, err := db.ListOrders("", 10)
	testutil.MustNoErr(t, err, "list orders")
	if len(orders) != 1 {
		t.Fatalf("expected 1 order after duplicate request replay, got %d", len(orders))
	}
}

func TestCoreHandlerDeduplicationPersistsAcrossHandlerRestart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	dest := &nodes.Node{Name: "LINE-RESTART", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create destination node")
	payload := &payloads.Payload{Code: "PART-R", Description: "Part R", UOPCapacity: 10}
	testutil.MustNoErr(t, db.CreatePayload(payload), "create payload")

	env := &protocol.Envelope{
		ID:   "msg-restart-1",
		Type: protocol.TypeOrderRequest,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
		Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
	}
	req := &protocol.OrderRequest{
		OrderUUID:    "uuid-request-restart",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  payload.Code,
		DeliveryNode: dest.Name,
		Quantity:     1,
	}

	dedupMW := middleware.NewInboxDedup(db, nil, nil)

	first := NewCoreHandler(db, nil, "core", "dispatch", dispatch.NewDispatcher(db, &countingBackend{}, noopEmitter{}, "core", "dispatch", nil))
	dedupMW(env, env.Type, func() { first.HandleOrderRequest(env, req) })

	second := NewCoreHandler(db, nil, "core", "dispatch", dispatch.NewDispatcher(db, &countingBackend{}, noopEmitter{}, "core", "dispatch", nil))
	dedupMW(env, env.Type, func() { second.HandleOrderRequest(env, req) })

	orders, err := db.ListOrders("", 10)
	testutil.MustNoErr(t, err, "list orders")
	if len(orders) != 1 {
		t.Fatalf("expected 1 order after handler restart replay, got %d", len(orders))
	}
}

func TestCoreHandlerDeduplicatesReceiptAcrossHandlerRestart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	order := &orders.Order{
		EdgeUUID:     "uuid-receipt-restart",
		StationUID:   "edge.1",
		OrderType:    dispatch.OrderTypeRetrieve,
		Status:       dispatch.StatusDelivered,
		DeliveryNode: "LINE-1",
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	env := &protocol.Envelope{
		ID:   "msg-receipt-restart-1",
		Type: protocol.TypeOrderReceipt,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
		Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
	}
	req := &protocol.OrderReceipt{OrderUUID: order.EdgeUUID, ReceiptType: "delivered", FinalCount: 1}

	dedupMW := middleware.NewInboxDedup(db, nil, nil)

	first := NewCoreHandler(db, nil, "core", "dispatch", dispatch.NewDispatcher(db, &countingBackend{}, noopEmitter{}, "core", "dispatch", nil))
	dedupMW(env, env.Type, func() { first.HandleOrderReceipt(env, req) })

	second := NewCoreHandler(db, nil, "core", "dispatch", dispatch.NewDispatcher(db, &countingBackend{}, noopEmitter{}, "core", "dispatch", nil))
	dedupMW(env, env.Type, func() { second.HandleOrderReceipt(env, req) })

	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "get order")
	if got.CompletedAt == nil {
		t.Fatalf("expected completed_at to be set")
	}
	// One completion row, not one row: the claim is that a replayed receipt
	// does not complete the order twice, and orders.Create writes a birth row
	// (born delivered) before the completion.
	history, err := db.ListOrderHistory(order.ID)
	testutil.MustNoErr(t, err, "list order history")
	completions := 0
	for _, h := range history {
		if h.Status == dispatch.StatusConfirmed {
			completions++
		}
	}
	if completions != 1 {
		var got []string
		for _, h := range history {
			got = append(got, string(h.Status))
		}
		t.Fatalf("expected 1 completion row after the replayed receipt (deduped), got %d; history is %v",
			completions, got)
	}
}
func (noopEmitter) EmitOrderFaulted(orderID int64, edgeUUID, stationID, reason string)           {}
func (noopEmitter) EmitOrderFaultedRecovered(orderID int64, edgeUUID, stationID, robotID string) {}
func (noopEmitter) EmitBinHeld(int64)                                                            {}

// TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery pins that Core
// reads an inbound message's inbox row, runs its handler, writes the row, then
// commits its offset (middleware.NewInboxDedup, Client.readLoop), so a message
// cut inside the handler is delivered again and handled. Each case cuts a
// first Core there, then hands a second Core (the restart) what the first did
// not commit:
//
//   - a stop with the message in hand: the consumer's Close waits for the
//     handler before main closes the database;
//   - a crash before the order's INSERT: the cut run leaves no inbox row. A
//     crash after it is the order request's own repeat (dispatch's
//     TestRunTwice_OrderRequest).
//
// Scar: the row was written before the handler, so the dedup dropped the
// redelivery of a message a stop or a crash had cut as a duplicate, and the
// order the station sent never existed at Core. Close also waited for no
// handler, and main closed the database under it.
func TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// cut runs the message through the first Core and cuts it there, and
		// reports whether the first Core committed the message's offset.
		cut func(t *testing.T, first *store.DB, deliver func(on *store.DB, work func())) bool
	}{
		{name: "a stop with the message in hand", cut: cutByAStop},
		{name: "a crash before the order's INSERT", cut: cutByACrash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, cfg := testdb.OpenWithConfig(t)
			dest := &nodes.Node{Name: "LINE-CUT", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(dest), "create destination node")
			payload := &payloads.Payload{Code: "PART-C", Description: "Part C", UOPCapacity: 10}
			testutil.MustNoErr(t, db.CreatePayload(payload), "create payload")
			env := &protocol.Envelope{
				ID:   "msg-cut-1",
				Type: protocol.TypeOrderRequest,
				Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
				Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
			}
			req := &protocol.OrderRequest{
				OrderUUID:    "uuid-cut-1",
				OrderType:    dispatch.OrderTypeRetrieve,
				PayloadCode:  payload.Code,
				DeliveryNode: dest.Name,
				Quantity:     1,
			}
			// deliver is one Core's inbound path for this message, on that Core's
			// pool: the dedup, then the order request's handler. work runs between
			// the two, where the handler's own work begins.
			deliver := func(on *store.DB, work func()) {
				h := NewCoreHandler(on, nil, "core", "dispatch",
					dispatch.NewDispatcher(on, &countingBackend{}, noopEmitter{}, "core", "dispatch", nil))
				middleware.NewInboxDedup(on, nil, nil)(env, env.Type, func() {
					work()
					h.HandleOrderRequest(env, req)
				})
			}
			// The first Core's own pool on the same database, closed at its stop
			// as main closes Core's.
			first, err := store.OpenWithoutMigrate(cfg)
			testutil.MustNoErr(t, err, "open the first Core's pool")
			t.Cleanup(func() { first.Close() })

			if committed := tc.cut(t, first, deliver); !committed {
				// The restart: Kafka delivers again what was not committed.
				deliver(db, func() {})
			}

			got, err := db.ListOrders("", 10)
			testutil.MustNoErr(t, err, "list orders")
			if len(got) != 1 {
				t.Fatalf("%d order(s) for the station's request %s after the cut and the redelivery, want 1",
					len(got), req.OrderUUID)
			}
		})
	}
}

// cutByAStop runs the message through the first Core's consumer and stops that
// Core while the handler is at work: the stop comes once the inbox row is
// written, and the handler's work outlasts it by a moment. The stop is main's
// order for these two: the consumer's Close, then the pool's.
func cutByAStop(t *testing.T, first *store.DB, deliver func(on *store.DB, work func())) bool {
	const topic = "shingo.orders"
	part := &partition{msgs: []kafka.Message{{Topic: topic, Value: []byte("msg-cut-1")}}}
	r := part.reader()
	c := NewClient(&config.MessagingConfig{})
	c.kafka = &kafkaState{readers: map[string]kafkaReader{topic: r}}

	inHand, stopping, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		c.readLoop(topic, r, func(string, []byte) {
			deliver(first, func() {
				close(inHand)
				<-stopping
				time.Sleep(50 * time.Millisecond) // the rest of the handler's work
			})
		})
	}()
	select {
	case <-inHand:
	case <-time.After(5 * time.Second):
		t.Fatal("the first Core's consumer never handed the message to its handler")
	}
	close(stopping)
	c.Close()
	first.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the first Core's read loop did not end after its Close")
	}
	return part.committed() > 0
}

// cutByACrash ends the first Core inside the handler, before the order's
// INSERT: the goroutine ends there, as the process would, and nothing is
// committed.
func cutByACrash(t *testing.T, first *store.DB, deliver func(on *store.DB, work func())) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		deliver(first, runtime.Goexit)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the first Core did not end inside its handler")
	}
	return false
}

// TestCoreHandler_AMessageOutlastsAFailedDedupRead: Core reads the inbox to see
// whether a RELEASE or a CANCEL is a repeat, and the database fails that read
// (the table locked past the pool's lock_timeout): once, then it is free again,
// or until this Core is stopped. The message is handled all the same, once: by
// this Core, or by the next, whom the broker offers it again. The message
// behind it is an ordinary cancel, which a commit must not carry the group past
// while the first is not handled.
// cost: 6 leaves, each its own cloned database, each waiting out the pool's lock_timeout: the failed read is
// the database's own.
func TestCoreHandler_AMessageOutlastsAFailedDedupRead(t *testing.T) {
	t.Parallel()
	const topic, station = "shingo.orders", "edge.1"
	for _, tc := range []struct {
		msgType string
		payload any
		want    protocol.Status // the order's status once the message is handled
	}{
		{protocol.TypeOrderRelease, &protocol.OrderRelease{OrderUUID: "uuid-leg"}, dispatch.StatusInTransit},
		{protocol.TypeOrderCancel, &protocol.OrderCancel{OrderUUID: "uuid-leg", Reason: "cancelled by operator"},
			dispatch.StatusCancelled},
	} {
		for _, reads := range []string{"answers", "fails once", "fails until Core is stopped"} {
			t.Run(tc.msgType+"/the read "+reads, func(t *testing.T) {
				t.Parallel()
				db, cfg := testdb.OpenWithConfig(t)
				testdb.SetupStandardData(t, db)
				staged := testdb.CreateOrder(t, db, func(o *orders.Order) {
					o.EdgeUUID, o.StationUID, o.OrderType = "uuid-leg", station, dispatch.OrderTypeComplex
					o.Status, o.DeliveryNode = dispatch.StatusStaged, "STORAGE-A1"
					o.StepsJSON = `[{"action":"wait","node":"LINE1-IN","wait_kind":"station"},` +
						`{"action":"pickup","node":"LINE1-IN"},{"action":"dropoff","node":"STORAGE-A1"}]`
				})
				testutil.MustNoErr(t, db.UpdateOrderVendor(staged.ID, "job-leg", "WAITING", ""), "the fleet's job")
				testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID, o.StationUID = "uuid-behind", station })

				part := &partition{}
				for _, m := range []struct {
					msgType string
					payload any
				}{{tc.msgType, tc.payload}, {protocol.TypeOrderCancel, &protocol.OrderCancel{OrderUUID: "uuid-behind"}}} {
					env, err := protocol.NewEnvelope(m.msgType, protocol.Address{Role: protocol.RoleEdge, Station: station},
						protocol.Address{Role: protocol.RoleCore}, m.payload)
					testutil.MustNoErr(t, err, "envelope")
					raw, err := env.Encode()
					testutil.MustNoErr(t, err, "encode")
					part.msgs = append(part.msgs, kafka.Message{Topic: topic, Value: raw})
				}
				backend := testdb.NewTrackingBackend()
				handled := func() bool {
					return testdb.RequireOrder(t, db, "uuid-leg").Status == tc.want &&
						testdb.RequireOrder(t, db, "uuid-behind").Status == dispatch.StatusCancelled
				}
				// core runs one Core on the partition from its committed offset, on
				// a pool of its own, until both messages are handled or committed,
				// and stops it as main does.
				core := func(meanwhile func(pool *store.DB) (stop bool)) {
					pool, err := store.OpenWithoutMigrate(cfg)
					testutil.MustNoErr(t, err, "open a Core's pool")
					defer pool.Close()
					h := NewCoreHandler(pool, nil, "core", "dispatch",
						dispatch.NewDispatcher(pool, backend, noopEmitter{}, "core", "dispatch", nil))
					reader := part.reader()
					c := NewClient(&config.MessagingConfig{})
					c.kafka = &kafkaState{readers: map[string]kafkaReader{topic: reader}}
					r := router.New[string]()
					r.UseFor(middleware.NewInboxDedup(pool, c.Hold, nil), protocol.TypeOrderRelease, protocol.TypeOrderCancel)
					router.Register(r, protocol.TypeOrderRelease, h.HandleOrderRelease)
					router.Register(r, protocol.TypeOrderCancel, h.HandleOrderCancel)
					in := protocol.NewIngestor(nil)
					in.Dispatch = func(env *protocol.Envelope) { r.Dispatch(env, env.Type) }

					done := make(chan struct{})
					go func() {
						defer close(done)
						c.readLoop(topic, reader, func(_ string, data []byte) { in.HandleRaw(data) })
					}()
					stop := meanwhile(pool)
					for deadline := time.Now().Add(10 * time.Second); !stop && time.Now().Before(deadline); {
						if handled() || part.committed() == int64(len(part.msgs)) {
							break
						}
						time.Sleep(20 * time.Millisecond)
					}
					c.Close()
					<-done
				}

				answers := func(*store.DB) (stop bool) { return false }
				switch reads {
				case "answers":
					core(answers)
				case "fails once":
					failed, letGo := lockInbox(t, db)
					core(func(pool *store.DB) bool { failed(pool); letGo(); return false })
				default:
					failed, letGo := lockInbox(t, db)
					core(func(pool *store.DB) bool { failed(pool); return true })
					if n := part.committed(); n != 0 {
						t.Errorf("the stopped Core committed to offset %d with neither message handled", n)
					}
					letGo()
				}
				if part.committed() < int64(len(part.msgs)) {
					core(answers) // the restart: the broker offers what was not committed
				}

				leg := testdb.RequireOrder(t, db, "uuid-leg")
				if leg.Status != tc.want {
					t.Errorf("the station's %s was never handled: its order is %q, want %q, and the group is committed "+
						"to offset %d of %d, so it is not offered again", tc.msgType, leg.Status, tc.want,
						part.committed(), len(part.msgs))
				}
				told := len(backend.ReleaseCalls())
				if tc.msgType == protocol.TypeOrderCancel {
					told = len(backend.CancelRequests())
				}
				if told != 1 {
					t.Errorf("the fleet was told of the %s %d time(s), want once", tc.msgType, told)
				}
				testdb.AssertOrderStatus(t, db, "uuid-behind", dispatch.StatusCancelled)
			})
		}
	}
}

// lockInbox takes the inbox table. failed waits for the pool's read of it to
// queue behind the lock and then past the pool's lock_timeout, so that read has
// failed; letGo frees the table.
func lockInbox(t *testing.T, db *store.DB) (failed func(pool *store.DB), letGo func()) {
	t.Helper()
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	t.Cleanup(func() { tx.Rollback() })
	_, err = tx.Exec(`LOCK TABLE inbox IN ACCESS EXCLUSIVE MODE`)
	testutil.MustNoErr(t, err, "lock the inbox")
	failed = func(pool *store.DB) {
		t.Helper()
		var ms int
		testutil.MustNoErr(t, pool.QueryRow(`SELECT setting::int FROM pg_settings WHERE name = 'lock_timeout'`).Scan(&ms),
			"the pool's lock_timeout")
		if ms <= 0 {
			t.Fatal("fixture: the pool has no lock_timeout, so its read would wait for the lock and not fail")
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var waiting bool
			testutil.MustNoErr(t, db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks
				WHERE relation = 'inbox'::regclass AND NOT granted)`).Scan(&waiting), "who waits for the inbox")
			if waiting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("fixture: Core never read the inbox")
			}
		}
		time.Sleep(time.Duration(ms)*time.Millisecond + 300*time.Millisecond)
	}
	return failed, func() { testutil.MustNoErr(t, tx.Rollback(), "let the inbox go") }
}

// partition is one Kafka partition and its consumer group's committed offset. A
// reader starts at the committed offset; a commit through a closed reader moves
// nothing, and a fetch from one ends, as kafka-go v0.4.50's Reader answers
// io.ErrClosedPipe and io.EOF after Close.
type partition struct {
	mu   sync.Mutex
	msgs []kafka.Message
	next int64 // the committed offset: the first message a new reader is given
}

func (p *partition) committed() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.next
}

func (p *partition) reader() *partitionReader {
	return &partitionReader{p: p, at: p.committed(), closed: make(chan struct{})}
}

type partitionReader struct {
	p      *partition
	at     int64
	closed chan struct{}
	once   sync.Once
}

func (r *partitionReader) FetchMessage(ctx context.Context) (kafka.Message, error) {
	r.p.mu.Lock()
	if r.at < int64(len(r.p.msgs)) {
		m := r.p.msgs[r.at]
		m.Offset = r.at
		r.at++
		r.p.mu.Unlock()
		return m, nil
	}
	r.p.mu.Unlock()
	select {
	case <-r.closed:
		return kafka.Message{}, io.EOF
	case <-ctx.Done():
		return kafka.Message{}, ctx.Err()
	}
}

func (r *partitionReader) CommitMessages(_ context.Context, msgs ...kafka.Message) error {
	select {
	case <-r.closed:
		return io.ErrClosedPipe
	default:
	}
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	for _, m := range msgs {
		if m.Offset+1 > r.p.next {
			r.p.next = m.Offset + 1
		}
	}
	return nil
}

func (r *partitionReader) Stats() kafka.ReaderStats { return kafka.ReaderStats{} }

func (r *partitionReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}
