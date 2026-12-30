package messaging

import (
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
)

// CellCatalogFunc returns the edge's cell catalog (PLC-grouped production counters)
// to attach to the registration payload. Nil or a nil return means "no
// catalog": an old or absent catalog is not an error.
type CellCatalogFunc func() []protocol.CellCatalogEntry

// TimezoneFunc returns the edge's resolved plant display zone (IANA name).
// Called on every register and heartbeat so a zone saved via /system-config
// reaches Core's registry within one interval. Nil or "" means "unconfigured" —
// Core's edges table shows the emptiness.
type TimezoneFunc func() string

// Heartbeater sends edge.register on startup and edge.heartbeat periodically.
type Heartbeater struct {
	sender    *DataSender
	stationID string
	version   string
	instance  string
	interval  time.Duration

	stopOnce sync.Once
	stopCh   chan struct{}

	// CatalogFn, when set, supplies the cell catalog included on every
	// register (startup + reconnect). Set post-construction, like DebugLog.
	CatalogFn CellCatalogFunc

	// TimezoneFn, when set, supplies the plant display zone stamped onto
	// every register and heartbeat (see TimezoneFunc). Set post-construction.
	TimezoneFn TimezoneFunc
	// SchemaVersionFn, when set, supplies the database's applied
	// schema_migrations version stamped onto every register (startup +
	// reconnect), so Core's /edges page can show each station's migration
	// state. Read at send time like the other Fns. -1 means "read failed";
	// the register still goes out with that value, which is the honest
	// answer, not a blank that reads as pre-runner.
	SchemaVersionFn func() int
	// SceneRevisionFn, when set, supplies the revision of the scene geometry
	// the Edge already holds, quoted on every node-list request so Core can
	// leave the geometry off when nothing changed. Read at send time, not
	// captured: a cache replaced between ticks shows up on the next request.
	// Nil, or an empty answer, asks Core for the full scene.
	SceneRevisionFn func() string
	// FeedsFn, when set, supplies the digest of every Core feed this Edge holds,
	// stamped onto every heartbeat so Core can answer them and send what
	// differs. Read at send time. Nil leaves the field nil, which Core reads as
	// an Edge that predates feeds.
	FeedsFn func() map[string]string
	// OwnedFn, when set, supplies the digest of every family of data this Edge
	// owns and Core holds a copy of (engine OwnedDigests), stamped onto every
	// heartbeat so Core can answer them on the ack. Read at send time, from the
	// engine's cache. Nil leaves the field nil, which Core reads as an Edge
	// that predates the owned map.
	OwnedFn func() map[string]string
	// PlacedSeqHighFn, when set, supplies the highest told stamp a seat holds
	// (engine PlacedSeqHigh), from memory, stamped onto every heartbeat. Nil
	// or 0 leaves the field off.
	PlacedSeqHighFn func() int64
	// ClockOffsetFn, when set, supplies the Edge's clock less Core's as last
	// measured (engine ClockOffsetMS), stamped onto every heartbeat. Nil, or a
	// nil answer, leaves the field off.
	ClockOffsetFn func() *int64
	// LogFn, when set, calls use with the station log as the heartbeat names
	// it: its era, head and start rows, which Core answers on the ack with the
	// row it applied. It holds the log's pages until use returns
	// (logship.Shipper.Beat), and the send is inside use. Nil, or a nil log,
	// leaves the field off: Core then answers no log.
	LogFn func(use func(*protocol.LogHead) error) error
	// CoreSpeaksFeedsFn, when set, reports whether the last ack came from a
	// Core that answers feed digests. While it does, the node list and catalog
	// arrive as feeds and the two-minute re-ask is not sent. Nil keeps the
	// re-ask, as for an older Core.
	CoreSpeaksFeedsFn func() bool
	// BinWatchFn, when set, is handed a publish for the bins watch list at
	// Start (and on a Kafka reconnect, with the other one-shots), so the list
	// rides the boot burst. Nil sends none: the first ack asks instead.
	BinWatchFn func(publish func(*protocol.BinWatchList) error)
	// SendingFn, when set, is told the subject and envelope id of each
	// register and heartbeat before it is published (engine SentToCore): Core
	// answers both by that id, and the Edge takes only an answer to its own.
	// Set post-construction, before Start.
	SendingFn func(subject, id string)
	// AfterOwedBurst, when set, runs after a burst the loop sent because the
	// boot's did not get out (sendOwedBoot): the boot's order reconcile
	// (cmd/shingoedge setupKafkaSubscribers). An error keeps the boot owed.
	// Set post-construction, before Start.
	AfterOwedBurst func() error

	// bootOwed is whether this Edge's boot still owes Core its burst: a
	// register the broker refused (the boot's, a reconnect's, or one Core
	// asked for), or a boot reconcile it refused (OweBoot). heartbeatOut is
	// whether the last heartbeat got out. The loop's first heartbeat that gets
	// out while the boot is owed sends the burst again, then AfterOwedBurst,
	// once. PIN: TestHeartbeater_ABootBurstThatMetNoBrokerGoesOutWhenItAnswers
	bootOwed     atomic.Bool
	heartbeatOut atomic.Bool

	DebugLog DebugLogFunc
}

// NewHeartbeater creates a heartbeater for the given edge identity.
//
// instance identifies ONE RUN of the edge process and must be generated ONCE
// by the composition root, not here: this constructor runs inside
// setupKafkaSubscribers, inline or on the Kafka-retry goroutine (cmd/shingoedge
// main.go). See config.NewInstanceID.
func NewHeartbeater(client *Client, stationID, version, instance string, ordersTopic string) *Heartbeater {
	stopCh := make(chan struct{})
	return &Heartbeater{
		sender:    NewDataSender(client, ordersTopic, stopCh),
		stationID: stationID,
		version:   version,
		instance:  instance,
		interval:  60 * time.Second,
		stopCh:    stopCh,
	}
}

// Start sends the boot burst and begins the heartbeat loop.
func (h *Heartbeater) Start() {
	h.SendBootBurst()
	go h.loop()
}

// SendBootBurst sends the one-shots a starting Edge owes Core: the
// registration, the node list and catalog requests, the bins watch list, and
// then one heartbeat. The heartbeat is what makes the first ack come one round
// trip after the burst rather than at the loop's first tick 60 s later, and no
// decision is actable before a first ack (corecopy.Actable, NotActableNoAck).
// It goes last so its feed digests are read after the watch list is out. A
// Kafka reconnect re-fires the whole burst, and so does the loop, once, after
// a register the broker refused (sendOwedBoot).
func (h *Heartbeater) SendBootBurst() {
	h.sendRegister()
	h.sendNodeListRequest()
	h.sendCatalogRequest()
	h.SendBinWatch()
	h.sendHeartbeat()
}

// Stop halts the heartbeat loop and cuts its sender's retry waits; a send in
// flight finishes. main calls it as the process's stop begins
// (setupKafkaSubscribers). Idempotent.
func (h *Heartbeater) Stop() {
	h.stopOnce.Do(func() { close(h.stopCh) })
}

// SendRegister sends an edge.register message to core. Called on startup
// and when core requests re-registration.
func (h *Heartbeater) SendRegister() {
	h.sendRegister()
}

func (h *Heartbeater) sendRegister() {
	hostname, _ := os.Hostname()
	var catalog []protocol.CellCatalogEntry
	if h.CatalogFn != nil {
		catalog = h.CatalogFn()
	}
	var tz string
	if h.TimezoneFn != nil {
		tz = h.TimezoneFn()
	}
	var schemaVersion int
	if h.SchemaVersionFn != nil {
		schemaVersion = h.SchemaVersionFn()
	}
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectEdgeRegister,
		protocol.Address{Role: protocol.RoleEdge, Station: h.stationID},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeRegister{
			Hostname:      hostname,
			Instance:      h.instance,
			Version:       h.version,
			Timezone:      tz,
			SchemaVersion: schemaVersion,
			Catalog:       catalog,
		},
	)
	if err != nil {
		log.Printf("heartbeater: build register: %v", err)
		return
	}
	h.sending(protocol.SubjectEdgeRegister, env.ID)
	if err := h.sender.PublishEnvelope(env, "register"); err != nil {
		log.Printf("heartbeater: send register failed after retries: %v — sent again with the first heartbeat that gets out", err)
		h.bootOwed.Store(true)
	} else {
		log.Printf("heartbeater: sent edge.register (station=%s)", h.stationID)
		h.DebugLog.Log("register sent station=%s", h.stationID)
	}
}

// nodeListRequest builds the request body: the cached scene revision, if any.
func (h *Heartbeater) nodeListRequest() *protocol.NodeListRequest {
	req := &protocol.NodeListRequest{}
	if h.SceneRevisionFn != nil {
		req.SceneRevision = h.SceneRevisionFn()
	}
	return req
}

func (h *Heartbeater) sendNodeListRequest() {
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectNodeListRequest,
		protocol.Address{Role: protocol.RoleEdge, Station: h.stationID},
		protocol.Address{Role: protocol.RoleCore},
		h.nodeListRequest(),
	)
	if err != nil {
		log.Printf("heartbeater: build node list request: %v", err)
		return
	}
	if err := h.sender.PublishEnvelope(env, "node list request"); err != nil {
		log.Printf("heartbeater: send node list request failed after retries: %v", err)
	} else {
		log.Printf("heartbeater: sent node.list_request (station=%s)", h.stationID)
		h.DebugLog.Log("node_list_request sent station=%s", h.stationID)
	}
}

// RequestNodeSync sends a node list request to core with the sender's tries:
// the resyncs Core's own messages ask for (cmd/shingoedge buildInboundRouter).
// A Sync button asks through RequestNodeSyncOnce.
func (h *Heartbeater) RequestNodeSync() {
	h.sendNodeListRequest()
}

// RequestCatalogSync sends a payload catalog request to core with the
// sender's tries, as RequestNodeSync does a node list request.
func (h *Heartbeater) RequestCatalogSync() {
	h.sendCatalogRequest()
}

// RequestNodeSyncOnce sends one node list request, with no retry, and says
// whether Kafka took it: the node Sync buttons' ask (main.go hands it to the
// engine's SetNodeSyncFunc), whose press is answered at once, ok only when the
// ask was sent. The boot burst, the loop and RequestNodeSync keep the sender's
// tries. PIN: TestHeartbeater_ASyncPressSendsOnceAndAnswersWhetherKafkaTookIt
func (h *Heartbeater) RequestNodeSyncOnce() error {
	return h.askOnce(protocol.SubjectNodeListRequest, h.nodeListRequest())
}

// RequestCatalogSyncOnce sends one payload catalog request, as
// RequestNodeSyncOnce does a node list request: the catalog Sync buttons' ask.
func (h *Heartbeater) RequestCatalogSyncOnce() error {
	return h.askOnce(protocol.SubjectCatalogPayloadsRequest, &protocol.CatalogPayloadsRequest{})
}

// askOnce sends one request to Core with one publish, and returns why it did
// not go, in the words a Sync door shows before "no ... sent".
func (h *Heartbeater) askOnce(subject string, body any) error {
	env, err := protocol.NewDataEnvelope(subject,
		protocol.Address{Role: protocol.RoleEdge, Station: h.stationID}, protocol.Address{Role: protocol.RoleCore}, body)
	if err != nil {
		return fmt.Errorf("the request could not be built (%w)", err)
	}
	if err := h.sender.PublishOnce(env); err != nil {
		log.Printf("heartbeater: %s on a Sync press not sent: %v", subject, err)
		return fmt.Errorf("Kafka did not take it (%w)", err)
	}
	log.Printf("heartbeater: sent %s on a Sync press (station=%s)", subject, h.stationID)
	h.DebugLog.Log("%s sent on a Sync press station=%s", subject, h.stationID)
	return nil
}

func (h *Heartbeater) sendCatalogRequest() {
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectCatalogPayloadsRequest,
		protocol.Address{Role: protocol.RoleEdge, Station: h.stationID},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.CatalogPayloadsRequest{},
	)
	if err != nil {
		log.Printf("heartbeater: build catalog request: %v", err)
		return
	}
	if err := h.sender.PublishEnvelope(env, "catalog request"); err != nil {
		log.Printf("heartbeater: send catalog request failed after retries: %v", err)
	} else {
		log.Printf("heartbeater: sent catalog.payloads_request (station=%s)", h.stationID)
		h.DebugLog.Log("catalog_request sent station=%s", h.stationID)
	}
}

// HeartbeatBody is the periodic heartbeat as the loop would send it now, for
// the debug page, through the engine (engine Engine.HeartbeatBody, wired in
// main.go).
func (h *Heartbeater) HeartbeatBody() *protocol.EdgeHeartbeat {
	var out *protocol.EdgeHeartbeat
	_ = h.withBody(func(b *protocol.EdgeHeartbeat) error { out = b; return nil })
	return out
}

// withBody builds the periodic heartbeat, every field read at send time, and
// calls use with it. The one builder: the loop sends it, and so does
// HeartbeatBody.
func (h *Heartbeater) withBody(use func(*protocol.EdgeHeartbeat) error) error {
	b := &protocol.EdgeHeartbeat{}
	if h.TimezoneFn != nil {
		b.Timezone = h.TimezoneFn()
	}
	if h.FeedsFn != nil {
		b.Feeds = h.FeedsFn()
	}
	if h.OwnedFn != nil {
		b.Owned = h.OwnedFn()
	}
	if h.PlacedSeqHighFn != nil {
		b.PlacedSeqHigh = h.PlacedSeqHighFn()
	}
	if h.ClockOffsetFn != nil {
		b.ClockOffsetMS = h.ClockOffsetFn()
	}
	if h.LogFn == nil {
		return use(b)
	}
	// The log last, and use inside its hold: no page above the head goes first.
	// PIN: TestHeartbeater_TheHeartbeatLeavesInsideTheLogsHold
	return h.LogFn(func(l *protocol.LogHead) error { b.Log = l; return use(b) })
}

func (h *Heartbeater) sendHeartbeat() {
	err := h.withBody(func(body *protocol.EdgeHeartbeat) error {
		env, err := protocol.NewDataEnvelope(
			protocol.SubjectEdgeHeartbeat,
			protocol.Address{Role: protocol.RoleEdge, Station: h.stationID},
			protocol.Address{Role: protocol.RoleCore},
			body,
		)
		if err != nil {
			log.Printf("heartbeater: build heartbeat: %v", err)
			return err
		}
		h.sending(protocol.SubjectEdgeHeartbeat, env.ID)
		if err = h.sender.PublishEnvelope(env, "heartbeat"); err != nil {
			log.Printf("heartbeater: send heartbeat failed after retries: %v", err)
		}
		return err
	})
	h.heartbeatOut.Store(err == nil)
	if err == nil {
		h.DebugLog.Log("heartbeat sent station=%s", h.stationID)
	}
}

// sending tells SendingFn of a register or heartbeat about to be published.
func (h *Heartbeater) sending(subject, id string) {
	if h.SendingFn != nil {
		h.SendingFn(subject, id)
	}
}

// OweBoot records that this boot's work did not all reach Core (main: the boot
// reconcile was refused): the loop's next heartbeat that gets out sends the
// burst again, then AfterOwedBurst.
func (h *Heartbeater) OweBoot() {
	h.bootOwed.Store(true)
}

// sendOwedBoot sends what a boot the broker refused still owes Core, once a
// heartbeat has got out: the burst again, then AfterOwedBurst. A refusal of
// either leaves the boot owed for the next heartbeat that gets out. The loop
// calls it after every tick's heartbeat; it does nothing unless both hold.
func (h *Heartbeater) sendOwedBoot() {
	if !h.heartbeatOut.Load() || !h.bootOwed.CompareAndSwap(true, false) {
		return
	}
	log.Printf("heartbeater: Kafka answers again: re-sending the boot burst it refused (station=%s)", h.stationID)
	h.SendBootBurst()
	if h.bootOwed.Load() {
		return // the register was refused again
	}
	if h.AfterOwedBurst != nil {
		if err := h.AfterOwedBurst(); err != nil {
			log.Printf("heartbeater: after the late boot burst: %v — owed until the next heartbeat that gets out", err)
			h.bootOwed.Store(true)
		}
	}
}

func (h *Heartbeater) coreSpeaksFeeds() bool {
	return h.CoreSpeaksFeedsFn != nil && h.CoreSpeaksFeedsFn()
}

func (h *Heartbeater) loop() {
	// A panic restarts the loop after 5 s, loudly, rather than ending it:
	// a process with no heartbeats is marked stale by Core's deadman.
	// Scar: messaging-heartbeat-loop-exit-on-panic
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("PANIC heartbeater-loop: %v\n%s", r, debug.Stack())
					log.Printf("WARNING heartbeater restarting after 5s — if this repeats, Core will mark this edge stale")
				}
			}()
			ticker := time.NewTicker(h.interval)
			defer ticker.Stop()
			tick := 0
			for {
				select {
				case <-h.stopCh:
					return
				case <-ticker.C:
					h.sendHeartbeat()
					tick++
					// Every other tick (~2 min at 60 s), an older Core is
					// asked for the node list and catalog again; a Core
					// that answers feed digests sends both when they
					// differ. A request's builders read each node's kind
					// from it (Engine.CoreNodeKinds), so it must not go stale.
					if tick%2 == 0 && !h.coreSpeaksFeeds() {
						h.sendNodeListRequest()
						h.sendCatalogRequest()
					}
					// A boot the broker refused: its burst again, and
					// what main owes after it, once this heartbeat got out.
					h.sendOwedBoot()
				}
			}
		}()
		// If the inner loop returned cleanly via stopCh, exit.
		select {
		case <-h.stopCh:
			return
		case <-time.After(5 * time.Second):
			// Restart the loop after the backoff. If the panic is
			// deterministic, the warning log fires every 5s — loud
			// signal. If transient, the loop self-heals before Core's
			// deadman trips.
		}
	}
}

// SendBinWatch hands BinWatchFn the publish for the bins watch list: one
// bins.watch envelope on the heartbeater's sender, the path the register
// rides.
func (h *Heartbeater) SendBinWatch() {
	if h.BinWatchFn == nil {
		return
	}
	h.BinWatchFn(func(list *protocol.BinWatchList) error {
		env, err := protocol.NewDataEnvelope(
			protocol.SubjectBinsWatch,
			protocol.Address{Role: protocol.RoleEdge, Station: h.stationID},
			protocol.Address{Role: protocol.RoleCore},
			list,
		)
		if err != nil {
			return err
		}
		return h.sender.PublishEnvelope(env, "bins watch")
	})
}
