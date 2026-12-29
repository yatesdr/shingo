//go:build docker

package messaging_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/engine"
	"shingocore/internal/testdb"
	"shingocore/messaging"
	"shingocore/messaging/middleware"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/testharness"
)

// wokenCore is a whole Core over a database another left behind: its engine
// started and its reader wired as main wires them, the topic given a message at a
// time.
type wokenCore struct {
	t      *testing.T
	db     *store.DB
	cfg    *config.DatabaseConfig
	std    *testdb.StandardData
	eng    *engine.Engine
	client *messaging.Client
	reader *topicReader
	sent   int64 // messages put on the topic
}

// topicReader is one topic, given a message at a time.
type topicReader struct {
	feed   chan kafka.Message
	asked  chan struct{} // the loop is back for the next message
	closed chan struct{}
	ahead  atomic.Int64 // messages the reader has fetched and not given yet
}

func (r *topicReader) FetchMessage(context.Context) (kafka.Message, error) {
	r.asked <- struct{}{}
	select {
	case m := <-r.feed:
		return m, nil
	case <-r.closed:
		return kafka.Message{}, io.EOF
	}
}

func (r *topicReader) CommitMessages(context.Context, ...kafka.Message) error { return nil }
func (r *topicReader) Close() error                                           { return nil }
func (r *topicReader) Stats() kafka.ReaderStats {
	return kafka.ReaderStats{QueueLength: r.ahead.Load(), QueueCapacity: 100}
}

// wake starts a Core over what left puts in its database.
func wake(t *testing.T, left func(w *wokenCore)) *wokenCore {
	t.Helper()
	db, dbCfg := testdb.OpenWithConfig(t)
	w := &wokenCore{t: t, db: db, cfg: dbCfg, std: testdb.SetupStandardData(t, db),
		reader: &topicReader{feed: make(chan kafka.Message), asked: make(chan struct{}, 8), closed: make(chan struct{})}}
	_, err := db.Exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ('line-1', 0)`)
	testutil.MustNoErr(t, err, "the station")
	_, err = db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ('line-1', 1, 0)`)
	testutil.MustNoErr(t, err, "its log")
	left(w)

	cfg := config.Defaults()
	cfg.Messaging.StationID, cfg.Messaging.DispatchTopic = "core", "shingo.dispatch"
	w.client = messaging.NewClient(&cfg.Messaging)
	w.eng = engine.New(engine.Config{AppConfig: cfg, DB: db, Fleet: testdb.NewTrackingBackend(), MsgClient: w.client, LogFunc: t.Logf})
	w.client.ExpectBacklog()
	w.eng.Start()
	t.Cleanup(w.eng.Stop)
	core := testharness.NewCore(t, w.eng, testharness.NoInboxDedup())
	core.Acts.HoldWhile(w.client.Reading)
	w.client.PressesFirst(func(tried func()) {
		w.pass() // one beside the presses
		core.Acts.CaughtUp(tried)
	})
	dedup := middleware.NewInboxDedup(db, w.client.Hold, nil)
	dispatch := core.Ingestor.Dispatch
	core.Ingestor.Dispatch = func(env *protocol.Envelope) {
		if env.Type == protocol.TypeOrderCancel {
			dedup(env, env.Type, func() { dispatch(env) })
			return
		}
		dispatch(env)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.client.ReadLoop("shingo.orders", w.reader, func(_ string, data []byte) { core.Ingestor.HandleRaw(data) })
	}()
	<-w.reader.asked
	t.Cleanup(func() { w.client.Close(); close(w.reader.closed); <-done })
	return w
}

// comes gives the reader msg, of end messages the broker held as it gave it;
// handled waits until it is.
func (w *wokenCore) comes(env *protocol.Envelope, behind int64) (handled func()) {
	w.t.Helper()
	raw, err := env.Encode()
	testutil.MustNoErr(w.t, err, "encode")
	w.sent++
	w.reader.feed <- kafka.Message{Topic: "shingo.orders", Offset: w.sent, HighWaterMark: w.sent + 1 + behind, Value: raw}
	return func() {
		select {
		case <-w.reader.asked:
		case <-time.After(20 * time.Second):
			w.t.Fatal("the message is not handled")
		}
	}
}

// envelope is the station's, of a message of kind.
func envelope(t *testing.T, kind string, body any) *protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(kind, protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}, protocol.Address{Role: protocol.RoleCore}, body)
	testutil.MustNoErr(t, err, kind)
	return env
}

// pass is a pass of the scanner, as its timer runs one.
func (w *wokenCore) pass() { w.eng.RunFulfillmentScan() }

// robots is the orders the fleet was sent.
func (w *wokenCore) robots() (sent string) {
	w.t.Helper()
	testutil.MustNoErr(w.t, w.db.QueryRow(`SELECT COALESCE(string_agg(edge_uuid || ' ' || order_type || ' ' || source_node || '>' || delivery_node, ', '), '')
		FROM orders WHERE vendor_order_id <> ''`).Scan(&sent), "robots sent")
	return sent
}

// caughtUp waits until robots may go, and runs a pass.
func (w *wokenCore) caughtUp() {
	w.t.Helper()
	testutil.Eventually(w.t, 10*time.Second, func() bool { return !w.client.CatchingUp() })
	w.pass()
}

// waiting leaves an order of kind for PART-A at the line.
func (w *wokenCore) waiting(uuid string, kind protocol.OrderType) {
	testdb.CreateOrder(w.t, w.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType = uuid, "line-1", kind
		o.PayloadCode, o.DeliveryNode, o.SourceIntent = w.std.Payload.Code, w.std.LineNode.Name, dispatch.SourceIntentForType(kind)
	})
}

// TestCatchUp_NoRobotGoesBeforeTheCancelThatWaited: an order waits, its bin is
// there, and what the station sent about it is still to be read: because Core was
// stopped, or because its database went away under another message. No robot goes
// for it before that is read. Cancelled, none ever does; not cancelled, one goes
// then.
func TestCatchUp_NoRobotGoesBeforeTheCancelThatWaited(t *testing.T) {
	t.Parallel()
	for _, cancelled := range []bool{true, false} {
		which := map[bool]string{true: "th-order", false: "th-other"}[cancelled]
		cancel := func(t *testing.T, uuid string) *protocol.Envelope {
			return envelope(t, protocol.TypeOrderCancel, &protocol.OrderCancel{OrderUUID: uuid, Reason: "cancelled by operator"})
		}
		left := func(w *wokenCore) {
			w.waiting("th-order", protocol.OrderTypeRetrieve)
			testdb.CreateOrder(w.t, w.db, func(o *orders.Order) {
				o.EdgeUUID, o.StationUID, o.Status = "th-other", "line-1", protocol.StatusStaged
			})
		}
		ends := func(t *testing.T, w *wokenCore) {
			w.caughtUp()
			if sent := w.robots(); strings.HasPrefix(sent, "th-order ") == cancelled {
				t.Errorf("once Core had read the cancel of %s, robots were sent for %q", which, sent)
			}
		}
		t.Run(fmt.Sprintf("Core stopped, cancelled=%t", cancelled), func(t *testing.T) {
			t.Parallel()
			w := wake(t, func(w *wokenCore) {
				left(w)
				testdb.CreateBinAtNode(w.t, w.db, w.std.Payload.Code, w.std.StorageNode.ID, "WAITS-1")
			})
			w.pass()
			if sent := w.robots(); sent != "" {
				t.Errorf("robots were sent for %q before Core had read anything", sent)
			}
			w.comes(cancel(t, which), 0)()
			ends(t, w)
		})
		t.Run(fmt.Sprintf("the database away, cancelled=%t", cancelled), func(t *testing.T) {
			t.Parallel()
			w := wake(t, left)
			w.comes(cancel(t, "of an order nobody has"), 0)()
			w.caughtUp()

			back := testdb.Outage(t, w.cfg)
			handled := w.comes(cancel(t, "of another"), 0)
			testutil.Eventually(t, 10*time.Second, w.client.Reading)
			w.reader.ahead.Store(1) // the station's word on the order comes meanwhile
			back()
			w.db.SetMaxIdleConns(0) // the pool's connections are dead
			w.db.SetMaxIdleConns(4)
			testdb.CreateBinAtNode(t, w.db, w.std.Payload.Code, w.std.StorageNode.ID, "WAITS-2")
			w.pass()
			handled()
			w.pass()
			if sent := w.robots(); sent != "" {
				t.Errorf("robots were sent for %q with a message still to read", sent)
			}
			w.comes(cancel(t, which), 0)()
			ends(t, w)
		})
	}
}

// TestCatchUp_APressThatWaitedIsTriedBeforeARobotGoes: the line waits for an empty
// and one stands at the window, which a person loaded while Core was down. Once
// Core has read the LOAD the bin is loaded, and no robot takes it as an empty,
// though a pass runs beside the presses.
func TestCatchUp_APressThatWaitedIsTriedBeforeARobotGoes(t *testing.T) {
	t.Parallel()
	var bin, epoch int64
	w := wake(t, func(w *wokenCore) {
		w.waiting("th-empty", protocol.OrderTypeRetrieveEmpty)
		b := testdb.CreateBinAtNode(w.t, w.db, "", w.std.StorageNode.ID, "LOADED-1")
		bin, epoch = b.ID, b.DeltaEpoch
	})
	count, at := int64(40), w.std.StorageNode.Name
	ask, err := json.Marshal(protocol.BinLoadRequest{NodeName: at, BinID: bin, Epoch: epoch, Expect: protocol.LoadExpectBare,
		PayloadCode: w.std.Payload.Code, UOPCount: &count})
	testutil.MustNoErr(t, err, "the LOAD")
	act, err := json.Marshal(protocol.LogAct{Act: "a-load", Kind: protocol.AskBinLoad, Node: at, Bin: bin, At: time.Now().UTC().Format(protocol.LogTimeLayout), Ask: ask})
	testutil.MustNoErr(t, err, "its act")
	row, err := json.Marshal(protocol.LogRow{ID: 1, Kind: protocol.LogKindAct, Body: act})
	testutil.MustNoErr(t, err, "its row")
	page, err := protocol.NewDataEnvelope(protocol.SubjectLogPage, protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}, protocol.Address{Role: protocol.RoleCore},
		&protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{row}, Acts: &protocol.LogActs{Era: 1, Row: 1,
			Acts: []protocol.LogActWait{{Act: "a-load", Kind: protocol.AskBinLoad, Era: 1, Row: 1, Bin: bin}}}})
	testutil.MustNoErr(t, err, "the page")
	w.comes(page, 0)()
	w.caughtUp()

	b, err := w.db.GetBin(bin)
	testutil.MustNoErr(t, err, "the bin")
	if sent := w.robots(); b.PayloadCode != w.std.Payload.Code || b.UOPRemaining != 40 || sent != "" {
		a, _, err := w.db.ReadAct("line-1", "a-load")
		t.Errorf("the bin holds %d of %q and robots were sent for %q, want 40 of %s and none; the LOAD was answered %d %s (%v)",
			b.UOPRemaining, b.PayloadCode, sent, w.std.Payload.Code, a.Answer.Status, a.Answer.Sentence, err)
	}
}
