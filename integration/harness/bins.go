package harness

import (
	"testing"
	"time"

	"shingo/protocol"

	coremessaging "shingocore/messaging"

	edgeharness "shingoedge/testharness"
)

// BinsFeed is Core's bins feed as a plant runs it, for a scenario whose Core
// subscribes the feed and routes bins.watch and edge.heartbeat
// (testharness.NewCore with its feed hooks): the Edge sends its watch list,
// Core answers with a snapshot (HandleBinWatch) and pushes after the changes
// it is told of (BinsChanged, BinsOrderStarted, BinsOrderEnded), and Core's
// heartbeat ack keeps the Edge's copy actable (corecopy.ActableAckWithin).
// Nothing waits on Core's push timer: after every pump the Bus runs what is
// armed (FlushPushes) and pumps what it sent, and heartbeats again once
// heartbeatEvery of wall time has passed. A fixture's own write, which Core is
// not told of, reaches the Edge when the scenario calls Bus.PushBins.
type BinsFeed struct {
	t    *testing.T
	core *coremessaging.CoreDataService
	edge *edgeharness.Edge
	bus  *Bus
	beat time.Time
}

// heartbeatEvery is the heartbeater's interval (shingoedge messaging
// NewHeartbeater).
const heartbeatEvery = 60 * time.Second

// StartBinsFeed puts bus on Core's real bins feed: the Edge sends its watch
// list and a heartbeat, and the snapshot and the ack land. It fails the test
// when the Edge's copy is not then actable.
func StartBinsFeed(t *testing.T, bus *Bus, core *coremessaging.CoreDataService, edge *edgeharness.Edge) *BinsFeed {
	t.Helper()
	f := &BinsFeed{t: t, core: core, edge: edge, bus: bus}
	bus.feed = f
	if err := edge.SendBinWatch(); err != nil {
		t.Fatalf("harness: the Edge's watch list: %v", err)
	}
	f.heartbeat()
	bus.PumpAll()
	if ok, why := edge.Engine.BinsActable(); !ok {
		t.Fatalf("harness: the Edge's bins copy is not actable after its boot (%s): Core must route %s and %s, "+
			"subscribe the feed (testharness.HookBinsFeed) and answer the asks (HookAskKinds)",
			why, protocol.SubjectBinsWatch, protocol.SubjectEdgeHeartbeat)
	}
	return f
}

// HearCore sends the Edge's heartbeat and carries Core's ack back, as a
// plant's Edge hears Core after its first heartbeat, so the Edge asks every
// kind the ack names (Engine.CoreAnswers). Core must route edge.heartbeat and
// edge.ask and name its kinds (testharness.HookAskKinds); a Bus on the bins
// feed has heard Core already (StartBinsFeed). It fails the test when the ack
// left a kind of protocol.AskKinds unnamed.
func HearCore(t *testing.T, bus *Bus, edge *edgeharness.Edge) {
	t.Helper()
	if err := edge.Heartbeat(); err != nil {
		t.Fatalf("harness: the Edge's heartbeat: %v", err)
	}
	bus.PumpAll()
	for _, kind := range protocol.AskKinds() {
		if !edge.Engine.CoreAnswers(kind) {
			t.Fatalf("harness: Core's heartbeat ack does not name the %s ask: Core must route %s and %s and name "+
				"its kinds (testharness.HookAskKinds)", kind, protocol.SubjectEdgeHeartbeat, protocol.SubjectEdgeAsk)
		}
	}
}

func (f *BinsFeed) heartbeat() {
	f.t.Helper()
	if err := f.edge.Heartbeat(); err != nil {
		f.t.Fatalf("harness: the Edge's heartbeat: %v", err)
	}
	f.beat = time.Now()
}

// settle runs what Core has armed and pumps what it sent, until a flush runs
// nothing, a heartbeat first when one is due; pump false runs the pushes and
// leaves what they sent in Core's outbox (PumpEdgeOutbox). It returns the
// messages it delivered.
func (f *BinsFeed) settle(pump bool) int {
	n := 0
	if pump && time.Since(f.beat) >= heartbeatEvery {
		f.heartbeat()
		n += f.bus.pumpBoth()
	}
	for i := 0; i < 100; i++ {
		ran := f.core.FlushPushes()
		if ran == 0 || !pump {
			return n
		}
		n += f.bus.pumpBoth()
	}
	panic("harness: Core's bins pushes did not settle after 100 flushes (a push that arms another?)")
}

// republish is Bus.PushBins on the real feed: the watch list again, and its
// snapshot pumped.
func (f *BinsFeed) republish() {
	f.t.Helper()
	if err := f.edge.SendBinWatch(); err != nil {
		f.t.Fatalf("harness: the Edge's watch list: %v", err)
	}
	f.bus.PumpAll()
}
