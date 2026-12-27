package messaging

import (
	"log"
	"sync"
	"time"

	"shingo/protocol"
	"shingocore/store"
	storemessaging "shingocore/store/messaging"
)

// CoreHandler handles the order-channel inbound messages, handing each to the
// dispatcher (the narrow Dispatcher interface), and owns the stale-edge loop.
// TypeData subjects are CoreDataService's; CoreHandler is its
// coreDataResponder (dbg, replyData, sendData), publishing through the outbox.
type CoreHandler struct {
	db            *store.DB
	client        *Client
	stationID     string
	dispatchTopic string
	dispatcher    Dispatcher
	DebugLog      func(string, ...any)

	// StaleEdgeThreshold controls how long an edge can skip heartbeats
	// before the stale-detection loop marks it stale and announces it.
	// Composition root sets this after construction from MessagingConfig;
	// zero falls back to DefaultStaleEdgeThreshold.
	StaleEdgeThreshold time.Duration

	// stopOnce and stopCh stop the stale-edge loop.
	stopOnce sync.Once
	stopCh   chan struct{}
}

// DefaultStaleEdgeThreshold is the stale-edge threshold when none is
// configured: long enough to ride out a flaky link, short enough that a hard
// crash is reported while somebody can still act on it. Exported because the
// demand reconciler asks the same question of the heartbeat timestamp
// (Engine.edgeSilenceHorizon), from the same config key and this default: two
// numbers would let this loop declare a station gone while the reconciler
// still read its silence as ordinary.
const DefaultStaleEdgeThreshold = 15 * time.Minute

// NewCoreHandler creates a handler for the order-channel inbound messages and
// stale-edge management. The composition root passes the concrete
// *dispatch.Dispatcher, builds the CoreDataService separately with this
// handler as its responder (NewCoreDataService), and registers both on its
// routers (buildProtocolRouter, buildSubjectRouter).
func NewCoreHandler(db *store.DB, client *Client, stationID, dispatchTopic string, dispatcher Dispatcher) *CoreHandler {
	return &CoreHandler{
		db:            db,
		client:        client,
		stationID:     stationID,
		dispatchTopic: dispatchTopic,
		dispatcher:    dispatcher,
		stopCh:        make(chan struct{}),
	}
}

func (h *CoreHandler) dbg(format string, args ...any) {
	if fn := h.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// coreAddr returns the core-side protocol address.
func (h *CoreHandler) coreAddr() protocol.Address {
	return protocol.Address{Role: protocol.RoleCore, Station: h.stationID}
}

func (h *CoreHandler) enqueueEnvelope(msgType, stationID string, env interface{ Encode() ([]byte, error) }) error {
	data, err := env.Encode()
	if err != nil {
		return err
	}
	return h.db.EnqueueOutbox(h.dispatchTopic, data, msgType, stationID)
}

// replyData builds and publishes a data reply envelope to the requesting edge
// station, its CorID the id of the envelope it answers: the Edge takes a
// heartbeat ack or a registered reply only when that names an ask of its own
// process.
// PIN: TestCoreHandler_TheAckAndTheRegisteredReplyNameTheirAsk
func (h *CoreHandler) replyData(env *protocol.Envelope, subject string, payload any) {
	data, msgType, err := storemessaging.BuildDataReply(subject, h.stationID, env.Src.Station, env.ID, payload)
	if err != nil {
		log.Printf("core_handler: %v", err)
		return
	}
	if err := h.db.EnqueueOutbox(h.dispatchTopic, data, msgType, env.Src.Station); err != nil {
		log.Printf("core_handler: enqueue reply %s: %v", subject, err)
	}
}

// sendData builds and publishes a data envelope (not a reply) to a specific station.
func (h *CoreHandler) sendData(subject, stationID string, payload any) {
	dst := protocol.Address{Role: protocol.RoleEdge, Station: stationID}
	env, err := protocol.NewDataEnvelope(subject, h.coreAddr(), dst, payload)
	if err != nil {
		log.Printf("core_handler: build %s for %s: %v", subject, stationID, err)
		return
	}
	msgType := "data." + subject
	if err := h.enqueueEnvelope(msgType, stationID, env); err != nil {
		log.Printf("core_handler: enqueue %s for %s: %v", subject, stationID, err)
	}
}

// Start begins the stale-edge detection goroutine.
func (h *CoreHandler) Start() {
	go h.staleEdgeLoop()
}

// Stop halts the stale-edge detection goroutine.
func (h *CoreHandler) Stop() {
	h.stopOnce.Do(func() { close(h.stopCh) })
}

// The order message handlers hand each envelope to the dispatcher after it
// has cleared the inbox dedup (middleware.NewInboxDedup), which writes its row
// after the handler, so a run cut short reaches the handler again: each should
// be safe to run twice (dispatch/run_twice_docker_test.go).

func (h *CoreHandler) HandleOrderRequest(env *protocol.Envelope, p *protocol.OrderRequest) {
	log.Printf("core_handler: order request from %s: uuid=%s type=%s", env.Src.Station, p.OrderUUID, p.OrderType)
	h.dbg("-> order_request from=%s uuid=%s type=%s", env.Src.Station, p.OrderUUID, p.OrderType)
	h.dispatcher.HandleOrderRequest(env, p)
}

func (h *CoreHandler) HandleOrderCancel(env *protocol.Envelope, p *protocol.OrderCancel) {
	log.Printf("core_handler: order cancel from %s: uuid=%s", env.Src.Station, p.OrderUUID)
	h.dbg("-> order_cancel from=%s uuid=%s", env.Src.Station, p.OrderUUID)
	h.dispatcher.HandleOrderCancel(env, p)
}

func (h *CoreHandler) HandleOrderReceipt(env *protocol.Envelope, p *protocol.OrderReceipt) {
	log.Printf("core_handler: delivery receipt from %s: uuid=%s", env.Src.Station, p.OrderUUID)
	h.dbg("-> order_receipt from=%s uuid=%s", env.Src.Station, p.OrderUUID)
	h.dispatcher.HandleOrderReceipt(env, p)
}

func (h *CoreHandler) HandleOrderRedirect(env *protocol.Envelope, p *protocol.OrderRedirect) {
	log.Printf("core_handler: redirect from %s: uuid=%s -> %s", env.Src.Station, p.OrderUUID, p.NewDeliveryNode)
	h.dbg("-> order_redirect from=%s uuid=%s new_dest=%s", env.Src.Station, p.OrderUUID, p.NewDeliveryNode)
	h.dispatcher.HandleOrderRedirect(env, p)
}

func (h *CoreHandler) HandleComplexOrderRequest(env *protocol.Envelope, p *protocol.ComplexOrderRequest) {
	log.Printf("core_handler: complex order from %s: uuid=%s steps=%d", env.Src.Station, p.OrderUUID, len(p.Steps))
	h.dbg("-> complex_order from=%s uuid=%s steps=%d", env.Src.Station, p.OrderUUID, len(p.Steps))
	h.dispatcher.HandleComplexOrderRequest(env, p)
}

func (h *CoreHandler) HandleOrderRelease(env *protocol.Envelope, p *protocol.OrderRelease) {
	log.Printf("core_handler: order release from %s: uuid=%s", env.Src.Station, p.OrderUUID)
	h.dbg("-> order_release from=%s uuid=%s", env.Src.Station, p.OrderUUID)
	h.dispatcher.HandleOrderRelease(env, p)
}

func (h *CoreHandler) HandleOrderIngest(env *protocol.Envelope, p *protocol.OrderIngestRequest) {
	log.Printf("core_handler: order ingest from %s: uuid=%s payload=%s bin=%s", env.Src.Station, p.OrderUUID, p.PayloadCode, p.BinLabel)
	h.dbg("-> order_ingest from=%s uuid=%s payload=%s bin=%s", env.Src.Station, p.OrderUUID, p.PayloadCode, p.BinLabel)
	h.dispatcher.HandleOrderIngest(env, p)
}

func (h *CoreHandler) staleEdgeLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			h.SweepStaleEdges()
		}
	}
}

// SweepStaleEdges is one pass of stale-edge detection: it marks every active
// edge that has missed its heartbeat window stale and tells each one
// (edge.stale). Detecting is the whole job. Core keeps the station's
// demand_registry, its own derivation from its own loader aggregate, so a quiet
// Edge is no evidence it changed; the re-derive on register notices a change
// made while the station was down. Split from the loop and exported so the
// engine's tests drive this body rather than a copy of it.
// PIN: TestStaleStation_KeepsRegistryEpisodeAndOrders
func (h *CoreHandler) SweepStaleEdges() {
	threshold := h.StaleEdgeThreshold
	if threshold <= 0 {
		threshold = DefaultStaleEdgeThreshold
	}
	staleIDs, err := h.db.MarkStaleEdges(threshold)
	if err != nil {
		log.Printf("core_handler: mark stale edges: %v", err)
		return
	}
	if len(staleIDs) > 0 {
		h.dbg("stale edge check: %d stale", len(staleIDs))
	}
	for _, sid := range staleIDs {
		log.Printf("core_handler: edge %s marked stale, sending notification", sid)
		h.sendStaleNotification(sid)
	}
}

func (h *CoreHandler) sendStaleNotification(stationID string) {
	h.sendData(protocol.SubjectEdgeStale, stationID,
		&protocol.EdgeStale{Message: "heartbeat timeout — marked stale by core"})
}

// ReplyAnswer sends the answer to an ask (protocol.SubjectEdgeAnswer) as a
// reply to the ask's envelope, on the outbox, and returns the outbox row's id:
// the ask server (shingo-core asks) records it for a kind whose repeat is
// answered by replaying the first answer.
func (h *CoreHandler) ReplyAnswer(env *protocol.Envelope, answer *protocol.EdgeAnswer) (int64, error) {
	data, msgType, err := storemessaging.BuildDataReply(protocol.SubjectEdgeAnswer, h.stationID, env.Src.Station, env.ID, answer)
	if err != nil {
		return 0, err
	}
	return h.db.EnqueueOutboxReturningID(h.dispatchTopic, data, msgType, env.Src.Station)
}

// ReplyAct writes the answer to an act of station's log on ex, a row of the
// outbox: ReplyAnswer's reply, its correlation id the act's uuid, for an act has
// no envelope of its own. In the transaction that closes the act, the station is
// told of it if and only if it is closed (acts.Runner).
func (h *CoreHandler) ReplyAct(ex storemessaging.Execer, station, act string, answer *protocol.EdgeAnswer) error {
	data, msgType, err := storemessaging.BuildDataReply(protocol.SubjectEdgeAnswer, h.stationID, station, act, answer)
	if err != nil {
		return err
	}
	return storemessaging.EnqueueOutbox(ex, h.dispatchTopic, data, msgType, station)
}
