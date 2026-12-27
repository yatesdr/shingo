package harness

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/outbox"

	edgemessaging "shingoedge/store/messaging"

	coremessaging "shingocore/store/messaging"
)

// Bus routes protocol envelopes between an Edge and a Core that the caller
// has already built. The Bus owns the in-memory publishers and the pumps; the
// engines, dispatchers and databases are the caller's (most scenarios build
// them with shingoedge/testharness and shingocore/testharness), so the Bus
// does not depend on how a scenario stands its sides up.
type Bus struct {
	t *testing.T

	edge EdgeSide
	core CoreSide

	// Outbox adapters wrap the typed DB methods into the outbox.Store
	// interface that pump expects.
	edgeOut *edgeOutboxAdapter
	coreOut *coreOutboxAdapter

	// In-memory publishers. edgePub.target = core ingestor (Edge → Core
	// delivery) and corePub.target = edge ingestor (the reverse).
	edgePub *memPublisher
	corePub *memPublisher

	// feed, when set, runs Core's own bins pushes after every pump
	// (StartBinsFeed).
	feed *BinsFeed
}

// EdgeSide collects the Edge-process objects the Bus needs to route
// messages. Caller is responsible for constructing each field.
type EdgeSide struct {
	// EdgeStore exposes the methods the Bus needs from the Edge DB.
	// Pass *shingoedge/store.DB directly — it satisfies this interface
	// structurally.
	EdgeStore EdgeOutboxOps

	// EdgeIngestor receives messages from Core: an ingestor whose Dispatch
	// reaches the Edge's handlers (shingoedge/testharness Edge.Ingestor).
	EdgeIngestor *protocol.Ingestor

	// Ship is one pass of the shipper of the Edge's station log, whose pages go
	// into the Edge's outbox (logship.Shipper.ShipPending); nil for an Edge that
	// ships none. Asking runs it. In any other scene the scenario does, which
	// decides when the rows go.
	Ship func() error
}

// CoreSide is the Core-process counterpart to EdgeSide.
type CoreSide struct {
	// CoreStore exposes the outbox methods the Bus needs. Pass
	// *shingocore/store.DB directly.
	CoreStore CoreOutboxOps

	// CoreIngestor receives messages from Edge: an ingestor whose Dispatch
	// reaches Core's handlers (shingocore/testharness Core.Ingestor).
	CoreIngestor *protocol.Ingestor
}

// EdgeOutboxOps is the subset of Edge *store.DB methods the Bus needs.
// Defined here so the integration module doesn't have to import
// shingoedge/messaging's unexported edgeOutboxStore adapter.
type EdgeOutboxOps interface {
	ListPendingOutbox(limit int) ([]edgemessaging.Message, error)
	AckOutbox(id int64) error
	IncrementOutboxRetries(id int64) error
	MarkOutboxExhausted(id int64, reason string) error
	PurgeOldOutbox(delivered, deadLetter time.Duration) (int64, error)
}

// CoreOutboxOps is the Core-side counterpart. Core's outbox returns
// *messaging.OutboxMessage (pointer slice) where Edge returns Message
// (value slice) — the divergence is why each side gets its own
// adapter rather than a shared interface.
type CoreOutboxOps interface {
	ListPendingOutbox(limit int) ([]*coremessaging.OutboxMessage, error)
	AckOutbox(id int64) error
	IncrementOutboxRetries(id int64) error
	MarkOutboxExhausted(id int64, reason string) error
	PurgeOldOutbox(delivered, deadLetter time.Duration) (int64, error)
}

// NewBus wires the routing between two pre-constructed sides. Caller
// must populate EdgeStore + EdgeIngestor + CoreStore + CoreIngestor
// before calling. NewBus does not start any goroutines and does not
// block.
func NewBus(t *testing.T, edge EdgeSide, core CoreSide) *Bus {
	t.Helper()
	if edge.EdgeStore == nil || edge.EdgeIngestor == nil {
		t.Fatal("harness: EdgeSide.EdgeStore and .EdgeIngestor must be set")
	}
	if core.CoreStore == nil || core.CoreIngestor == nil {
		t.Fatal("harness: CoreSide.CoreStore and .CoreIngestor must be set")
	}
	b := &Bus{
		t:    t,
		edge: edge,
		core: core,
	}
	b.edgeOut = &edgeOutboxAdapter{ops: edge.EdgeStore}
	b.coreOut = &coreOutboxAdapter{ops: core.CoreStore}
	// edgePub publishes Edge's outbox messages INTO Core's ingestor.
	// corePub does the reverse.
	b.edgePub = newMemPublisher(core.CoreIngestor)
	b.corePub = newMemPublisher(edge.EdgeIngestor)
	return b
}

// PumpEdgeOutbox drains Edge's outbox once, delivering each message to
// Core's ingestor synchronously, and returns the count it took (pump). On a
// bins feed it then runs Core's armed pushes and leaves what they send in
// Core's outbox. Use it when the test cares about ordering ("after the
// operator's release, exactly one OrderRelease reaches Core"); to let
// everything settle, use PumpAll.
func (b *Bus) PumpEdgeOutbox() int {
	b.t.Helper()
	n := pump(b.edgeOut, b.edgePub, "edge→core")
	if b.feed != nil {
		b.feed.settle(false)
	}
	return n
}

// PushBins brings Core's bins to the Edge now, for a scenario that changed
// Core's bins directly (a fixture write) and so told Core's feed nothing: the
// Edge sends its watch list again and Core answers it with a fresh snapshot
// (BinsFeed). A Bus not on the feed has nothing to push and fails the test.
func (b *Bus) PushBins() {
	b.t.Helper()
	if b.feed == nil {
		b.t.Fatal("harness: PushBins on a Bus with no bins feed (StartBinsFeed)")
	}
	b.feed.republish()
}

// PumpAll drains both directions until both outboxes are empty in the
// same iteration, then settles the bins feed when the Bus is on one. It
// catches reply chains: a reply Core enqueues while handling an inbound
// message is delivered on the next iteration. It returns the messages
// delivered, and panics when 100 iterations do not settle (pumpAll).
func (b *Bus) PumpAll() int {
	b.t.Helper()
	n := b.pumpBoth()
	if b.feed != nil {
		n += b.feed.settle(true)
	}
	return n
}

// pumpBoth drains both directions until both are quiet (pumpAll).
func (b *Bus) pumpBoth() int {
	return pumpAll(b.edgeOut, b.edgePub, b.coreOut, b.corePub, 100)
}

// Asking runs door, an Edge door that waits on Core's answer to a press or a
// question, while the Bus carries the station's log and the messages both ways,
// as a plant's shipper and its two outbox drainers do beside the door, and
// returns door's error once it returns. What door left in either outbox is the
// caller's to settle.
func (b *Bus) Asking(door func() error) error {
	b.t.Helper()
	done := make(chan error, 1)
	go func() { done <- Tap(door) }()
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Millisecond):
			if b.edge.Ship != nil {
				if err := b.edge.Ship(); err != nil {
					b.t.Fatalf("harness: ship the station log: %v", err)
				}
			}
			b.PumpAll()
		}
	}
}

// Tap runs door, an Edge door whose messages the scenario carries meanwhile on
// another goroutine (Asking, or its own loop).
func Tap(door func() error) error { return door() }

// InTap reports that the caller runs under Tap. A wait there ends with the
// answer the scenario brings; one in a message's handler, or in a door nobody
// carries for, gets no answer before it returns.
func InTap() bool {
	pcs := make([]uintptr, 128)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "integration/harness.Tap") {
			return true
		}
		if !more {
			return false
		}
	}
}

// RewriteCoreToEdge hands every later Core → Edge message to f, and the
// Edge's ingestor the bytes f returns. A scenario reads what Core sent there,
// or stands in for an older Core by taking out what that Core does not send.
// Call it from the goroutine that pumps.
func (b *Bus) RewriteCoreToEdge(f func(raw []byte) []byte) {
	b.t.Helper()
	b.corePub.rewrite = f
}

// RewriteEdgeToCore is RewriteCoreToEdge the other way: every later Edge → Core
// message, and Core's ingestor the bytes f returns.
func (b *Bus) RewriteEdgeToCore(f func(raw []byte) []byte) {
	b.t.Helper()
	b.edgePub.rewrite = f
}

// EdgeFailNext arms the Edge → Core publisher to fail its next Publish call
// once, for a test of the Edge outbox's retry without Kafka
// (TestBus_FailNext_IncrementsRetries).
func (b *Bus) EdgeFailNext(err error) {
	b.t.Helper()
	b.edgePub.FailNext(err)
}

// Outbox adapters. Each side's *store.DB lists its outbox in its own message
// type (the Edge a Message value, Core an *OutboxMessage pointer); an adapter
// maps one to the outbox.Store that pump reads. Production's adapters
// (shingoedge/messaging edgeOutboxStore, shingocore/messaging coreOutboxStore)
// are unexported, so the mapping is repeated here rather than exported.

type edgeOutboxAdapter struct {
	ops EdgeOutboxOps
}

func (a *edgeOutboxAdapter) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	msgs, err := a.ops.ListPendingOutbox(limit)
	if err != nil {
		return nil, err
	}
	result := make([]outbox.Message, len(msgs))
	for i, m := range msgs {
		result[i] = outbox.Message{
			ID:      m.ID,
			Topic:   "", // edge uses fixed topic from config; harness ignores topic
			Payload: m.Payload,
			MsgType: m.MsgType,
			Retries: m.Retries,
		}
	}
	return result, nil
}

func (a *edgeOutboxAdapter) AckOutbox(id int64) error {
	return a.ops.AckOutbox(id)
}

func (a *edgeOutboxAdapter) IncrementOutboxRetries(id int64) error {
	return a.ops.IncrementOutboxRetries(id)
}

func (a *edgeOutboxAdapter) MarkOutboxExhausted(id int64, reason string) error {
	return a.ops.MarkOutboxExhausted(id, reason)
}

func (a *edgeOutboxAdapter) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := a.ops.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}

type coreOutboxAdapter struct {
	ops CoreOutboxOps
}

func (a *coreOutboxAdapter) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	msgs, err := a.ops.ListPendingOutbox(limit)
	if err != nil {
		return nil, err
	}
	result := make([]outbox.Message, len(msgs))
	for i, m := range msgs {
		result[i] = outbox.Message{
			ID:      m.ID,
			Topic:   m.Topic,
			Payload: m.Payload,
			MsgType: m.MsgType,
			Retries: m.Retries,
		}
	}
	return result, nil
}

func (a *coreOutboxAdapter) AckOutbox(id int64) error {
	return a.ops.AckOutbox(id)
}

func (a *coreOutboxAdapter) IncrementOutboxRetries(id int64) error {
	return a.ops.IncrementOutboxRetries(id)
}

func (a *coreOutboxAdapter) MarkOutboxExhausted(id int64, reason string) error {
	return a.ops.MarkOutboxExhausted(id, reason)
}

func (a *coreOutboxAdapter) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := a.ops.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}
