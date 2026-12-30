// Package testharness carries the Edge's test fixtures across the module
// boundary, as shingo-core/testharness carries Core's: the integration module
// builds a real Edge engine and database with it. Production code should not
// import it.
package testharness

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/router"

	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/engine/releasefake"
	"shingoedge/internal/testdb"
	"shingoedge/messaging"
	"shingoedge/plc"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// OpenDB is testdb.Open across the module boundary: a fresh copy of the
// migrated template in t.TempDir(), closed via t.Cleanup.
func OpenDB(t *testing.T) *store.DB {
	t.Helper()
	return testdb.Open(t)
}

// CountStroke counts one stroke on a process's production counter under style,
// read at at, as the poll counts it: its reading and all it draws, with no row
// of the counter's own to write.
func CountStroke(e *engine.Engine, process, style int64, at time.Time) {
	engine.NewPLCEmitter(e).CountRead(plc.CountedRead{ProcessID: process, Delta: 1, At: at,
		ID:    plc.TickIdentity{StyleID: style, Kind: plc.TickToday},
		Write: func(counters.DBTX, stationlog.Ref) (bool, error) { return true, nil }})
}

// Edge bundles a running Edge engine with the message-handler and ingestor
// layers wired as cmd/shingoedge/main.go wires them, minus the subsystems
// scenarios do not exercise (NewEdge). Use Ingestor as
// harness.EdgeSide.EdgeIngestor when building a bus, call Engine's methods to
// drive a scenario, and seed or read DB, the store the engine uses.
type Edge struct {
	Engine   *engine.Engine
	Ingestor *protocol.Ingestor
	DB       *store.DB
	station  string
}

// NewEdge builds and starts a real Edge engine with its EdgeHandler and
// Ingestor wired (WireEdge), and registers its Stop with t.Cleanup. stationID
// is the config's StationUID and the ingestor's destination filter (an
// envelope to stationID or StationBroadcast is delivered), so a Core-side
// envelope names the same station. Each configure func edits the engine's
// Config before engine.New, for what a scenario injects at construction (a
// DemandReconcileClock). The config is otherwise zero: WarLink is off. Not
// wired:
//   - Kafka and the outbox drainer: harness.Bus and its pump stand in, and
//     the engine's direct sends ride the outbox to the Bus;
//   - the heartbeater's loop and boot burst: a scenario sends the heartbeat
//     and the watch list when it chooses (Heartbeat, SendBinWatch);
//   - the inventory delta sink: HandleBinPickedUp skips its flush with none,
//     and a scenario that needs one sets it (Engine.SetInventoryDeltaSink);
//   - the backup service.
func NewEdge(t *testing.T, stationID string, configure ...func(*engine.Config)) *Edge {
	t.Helper()
	db := OpenDB(t)

	// The harness hands the station uid in; nothing derives one.
	cfg := &config.Config{StationUID: stationID}
	ec := engine.Config{
		AppConfig: cfg,
		DB:        db,
		LogFunc:   t.Logf,
	}
	for _, f := range configure {
		f(&ec)
	}
	eng := engine.New(ec)
	// No Core answers the read-asks here unless a scenario wires them, so the
	// release act's point is answered from the Edge's own rows, as Core's rule
	// reads them.
	eng.SetReleasePointSource(releasefake.DB{DB: db})
	// Nor any Core to ask the changeover preflight: every payload reads
	// stocked, as a scenario's fully stocked Core answered it over HTTP.
	eng.SetPreflightSource(stockedPreflight{})
	eng.Start()
	t.Cleanup(eng.Stop)
	return WireEdge(t, eng, db, stationID)
}

// WireEdge wires a started engine as NewEdge wires its own: the send func, the
// heartbeat, the inbound tables and the ingestor. For a scenario that builds
// the engine itself (clocks of its own, an Edge restarted on the same
// database), so its Edge is wired as every other harness Edge is.
func WireEdge(t *testing.T, eng *engine.Engine, db *store.DB, stationID string) *Edge {
	t.Helper()
	// The engine's direct sends (its bins watch list, its order reconcile)
	// through the outbox to the Bus, as main.go's data sender publishes them
	// to the broker: the Edge's own door decides when the list goes.
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		data, err := env.Encode()
		if err != nil {
			return err
		}
		_, err = db.EnqueueOutbox(data, "data.send")
		return err
	})

	// The heartbeat as the heartbeater builds it, wired as main.go wires it but
	// quoting the bins feed alone. The other feeds carry decision inputs no
	// scenario was written with (the node list's CoreNodes and node kinds) or
	// subjects this harness does not route (containment, refusals, catalog);
	// quoted, Core would send each of them.
	hb := messaging.NewHeartbeater(nil, stationID, "testharness", "testharness", "")
	hb.FeedsFn = func() map[string]string {
		return map[string]string{protocol.FeedBins: eng.FeedDigests()[protocol.FeedBins]}
	}
	hb.OwnedFn = eng.OwnedDigests
	hb.ClockOffsetFn = eng.ClockOffsetMS
	hb.CoreSpeaksFeedsFn = eng.CoreSpeaksFeeds
	hb.LogFn = eng.StationLogBeat
	eng.SetHeartbeatBodyFunc(hb.HeartbeatBody)

	edgeHandler := messaging.NewEdgeHandler(eng.OrderManager())

	// The subject handlers scenarios exercise, as cmd/shingoedge/main.go wires
	// them. The others (catalog, registered and register_request) are left out:
	// the router logs "no handler registered" for one, and a scenario that needs
	// it registers it itself.
	subjectRouter := router.NewSubject()
	// The node list as a plant applies it (cmd/shingoedge/main.go): the nodes
	// with the loaders, bin-type families, payload bin types and scene the
	// reply carries, and its digest held.
	router.RegisterSubject(subjectRouter, protocol.SubjectNodeListResponse, func(_ *protocol.Envelope, resp *protocol.NodeListResponse) {
		eng.ApplyNodeList(resp)
	})
	// Core's answer about the orders this Edge asked it for.
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderStatusResponse, func(env *protocol.Envelope, resp *protocol.OrderStatusResponse) {
		eng.HandleOrderStatusSnapshots(resp.Orders)
		eng.EndOrdersCoreDoesNotHold(env.CorID, resp.Orders)
		eng.HandleUnlistedOrders(resp.Unlisted)
	})
	// An order Core made for this station, a kept spot's among them.
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderProjected, func(_ *protocol.Envelope, p *protocol.OrderProjection) {
		if _, err := eng.ApplyOrderProjection(*p); err != nil {
			t.Logf("edge harness: order projection %s: %v", p.OrderUUID, err)
		}
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectBinPickedUp, func(_ *protocol.Envelope, bp *protocol.BinPickedUp) {
		eng.HandleBinPickedUpMessage(*bp)
	})
	// The landing: the door that binds a carrier Core placed.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinLanded, func(_ *protocol.Envelope, bl *protocol.BinLanded) {
		eng.HandleBinLanded(*bl)
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectBinReturn, func(_ *protocol.Envelope, br *protocol.BinReturn) {
		eng.HandleBinReturn(*br)
	})
	// Core's answer to the heartbeat, as main.go routes it but the plant zone's
	// adoption (adoptPlantTimezone writes the config file main serves): taken
	// only when it answers a heartbeat this Edge sent (Heartbeat).
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeHeartbeatAck, func(env *protocol.Envelope, ack *protocol.EdgeHeartbeatAck) {
		if eng.TakeCoreAnswer(protocol.SubjectEdgeHeartbeatAck, env.CorID) {
			eng.OnCoreAck(ack)
		}
	})
	// Core's node-bins feed, the answer to the watch list, as main.go routes it.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinsSnapshot, func(_ *protocol.Envelope, snap *protocol.NodeBinsSnapshot) {
		if err := eng.ApplyNodeBinsSnapshot(*snap); err != nil {
			t.Logf("edge harness: node-bins snapshot: %v", err)
		}
	})
	// Core's answers to this Edge's asks, as the production composition root
	// routes them (cmd/shingoedge/main.go): applied by kind, handed to a waiter.
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeAnswer, eng.HandleEdgeAnswer)
	// Core's sourceability feed, as the production composition root routes it
	// (cmd/shingoedge/main.go). Without it a cross-module scenario could not see
	// what the per-station feed does to an Edge's cache.
	router.RegisterSubject(subjectRouter, protocol.SubjectSourcingState, func(_ *protocol.Envelope, r *protocol.SourcingStateReport) {
		eng.HandleSourcingState(*r)
	})

	ingestor := protocol.NewIngestor(func(hdr *protocol.RawHeader) bool {
		return hdr.Dst.Station == stationID || hdr.Dst.Station == protocol.StationBroadcast
	})
	protoRouter := router.New[string]()
	router.Register(protoRouter, protocol.TypeData, func(env *protocol.Envelope, p *protocol.Data) {
		subjectRouter.Dispatch(env, p)
	})
	// Outbound-only order-channel types: registered as no-ops so the
	// router is comprehensive (mirrors production composition root).
	router.Register(protoRouter, protocol.TypeOrderRequest, func(*protocol.Envelope, *protocol.OrderRequest) {})
	router.Register(protoRouter, protocol.TypeOrderCancel, func(*protocol.Envelope, *protocol.OrderCancel) {})
	router.Register(protoRouter, protocol.TypeOrderReceipt, func(*protocol.Envelope, *protocol.OrderReceipt) {})
	router.Register(protoRouter, protocol.TypeOrderRedirect, func(*protocol.Envelope, *protocol.OrderRedirect) {})
	router.Register(protoRouter, protocol.TypeComplexOrderRequest, func(*protocol.Envelope, *protocol.ComplexOrderRequest) {})
	router.Register(protoRouter, protocol.TypeOrderRelease, func(*protocol.Envelope, *protocol.OrderRelease) {})
	router.Register(protoRouter, protocol.TypeOrderIngest, func(*protocol.Envelope, *protocol.OrderIngestRequest) {})
	router.Register(protoRouter, protocol.TypeOrderAck, edgeHandler.HandleOrderAck)
	router.Register(protoRouter, protocol.TypeOrderWaybill, edgeHandler.HandleOrderWaybill)
	router.Register(protoRouter, protocol.TypeOrderUpdate, edgeHandler.HandleOrderUpdate)
	router.Register(protoRouter, protocol.TypeOrderDelivered, edgeHandler.HandleOrderDelivered)
	router.Register(protoRouter, protocol.TypeOrderError, edgeHandler.HandleOrderError)
	router.Register(protoRouter, protocol.TypeOrderCancelled, edgeHandler.HandleOrderCancelled)
	router.Register(protoRouter, protocol.TypeOrderStaged, edgeHandler.HandleOrderStaged)
	router.Register(protoRouter, protocol.TypeOrderSkipped, edgeHandler.HandleOrderSkipped)
	ingestor.Dispatch = func(env *protocol.Envelope) {
		protoRouter.Dispatch(env, env.Type)
	}

	return &Edge{
		Engine:   eng,
		Ingestor: ingestor,
		DB:       db,
		station:  stationID,
	}
}

// Heartbeat sends the heartbeat this Edge's heartbeater would send now
// (Engine.HeartbeatBody) through the outbox, for a Bus to carry to Core's
// handler, its id told to the engine first as the heartbeater tells it
// (Engine.SentToCore); Core's ack comes back through the gate to
// Engine.OnCoreAck.
func (e *Edge) Heartbeat() error {
	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeHeartbeat,
		protocol.Address{Role: protocol.RoleEdge, Station: e.station}, protocol.Address{Role: protocol.RoleCore},
		e.Engine.HeartbeatBody())
	if err != nil {
		return err
	}
	e.Engine.SentToCore(protocol.SubjectEdgeHeartbeat, env.ID)
	return e.Engine.SendEnvelope(env)
}

// SendBinWatch sends this Edge's bins watch list as the heartbeater's boot
// burst does (Engine.PublishBinWatchAtBoot), through the outbox.
func (e *Edge) SendBinWatch() error {
	var err error
	e.Engine.PublishBinWatchAtBoot(func(l *protocol.BinWatchList) error {
		var env *protocol.Envelope
		if env, err = protocol.NewDataEnvelope(protocol.SubjectBinsWatch,
			protocol.Address{Role: protocol.RoleEdge, Station: e.station}, protocol.Address{Role: protocol.RoleCore}, l); err != nil {
			return err
		}
		err = e.Engine.SendEnvelope(env)
		return err
	})
	return err
}

// stockedPreflight is the changeover preflight with no Core to ask: every
// payload has a free bin, and which have none anywhere is not known.
type stockedPreflight struct{}

func (stockedPreflight) Available() bool { return true }

func (stockedPreflight) PreflightInventory([]string) (*service.PreflightCoreResult, error) {
	return &service.PreflightCoreResult{Missing: []string{}}, nil
}
