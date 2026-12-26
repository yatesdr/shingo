package engine

import (
	"maps"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
)

// feed_aging_test.go — a held feed's "as of" reaches an idle board.
//
// A station view says "Bins as of <time>" (and "Catalog as of") once Core has
// not confirmed the copy for corecopy.FeedAsOfAfter, and the containment page
// says its "as of" the same way. Nothing is written when that threshold passes:
// it is time, not data. The board no longer polls, so the Edge's heartbeat tick
// (the one clock it already has: FeedDigests) and every confirmation or arrival
// compare each copy's age against the last state they saw, in memory, and
// announce a crossing either way, once.

// agingEvents counts board nudges and containment announcements.
func agingEvents(e *Engine) (nudges, containment *int) {
	n, c := 0, 0
	e.Events.Subscribe(func(evt Event) {
		switch evt.Type {
		case EventBoardNudge:
			n++
		case EventContainmentUpdated:
			c++
		}
	})
	return &n, &c
}

func TestFeedAging_AStaleCrossingNudgesOnceEachWay(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	base := time.Now()
	clock := base
	e.feeds.now = func() time.Time { return clock }
	e.feeds.reconcile = func() error { return nil } // the long silence below is an ack gap
	e.copies.Hold(protocol.FeedBins, "bins-1", "")
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: "bins-1"}})
	nudges, _ := agingEvents(e)

	steps := []struct {
		at   time.Duration
		ack  bool
		want int
		say  string
	}{
		{60 * time.Second, false, 0, "a tick while the copy is current"},
		{120 * time.Second, false, 0, "another, still inside FeedAsOfAfter"},
		{180 * time.Second, false, 1, "the tick after Core stopped confirming for longer than FeedAsOfAfter"},
		{240 * time.Second, false, 1, "a tick while it stays stale"},
		{600 * time.Second, false, 1, "and another"},
		{610 * time.Second, true, 2, "Core confirms it again"},
		{660 * time.Second, false, 2, "a tick after, current"},
	}
	for _, s := range steps {
		clock = base.Add(s.at)
		if s.ack {
			e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: "bins-1"}})
		} else {
			e.FeedDigests()
		}
		if *nudges != s.want {
			t.Fatalf("at +%v (%s): %d board nudges, want %d", s.at, s.say, *nudges, s.want)
		}
	}
}

// The containment page reloads on its own event, not on the board's nudge, so
// its copy's crossing is announced on that.
func TestFeedAging_ContainmentCrossingIsAnnouncedToItsPage(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	base := time.Now()
	clock := base
	e.feeds.now = func() time.Time { return clock }
	e.feeds.reconcile = func() error { return nil }
	e.copies.Hold(protocol.FeedContainment, "cont-1", "")
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedContainment: "cont-1"}})
	_, containment := agingEvents(e)

	clock = base.Add(100 * time.Second)
	e.FeedDigests()
	if *containment != 0 {
		t.Fatalf("a current containment copy announced %d times", *containment)
	}
	clock = base.Add(200 * time.Second)
	e.FeedDigests()
	e.FeedDigests()
	if *containment != 1 {
		t.Fatalf("containment crossing into stale: %d announcements, want 1", *containment)
	}
	clock = base.Add(260 * time.Second)
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedContainment: "cont-1"}})
	if *containment != 2 {
		t.Fatalf("containment confirmed again: %d announcements, want 2", *containment)
	}
}

// TestFeedAging_ARestartsCopiesAreOldUntilCoreSpeaks: a copy a restart read back
// is old at any age, as nobody knows what moved while the station was off: the
// first tick announces it, seconds after Core confirmed it. Core's confirmation
// ends that for each copy it names, and its next copy for another.
func TestFeedAging_ARestartsCopiesAreOldUntilCoreSpeaks(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	testutil.MustNoErr(t, pushBins(first, occupiedRow("SYN-A1", 7101, 2)), "Core's bins")
	holdActableContainment(t, first)
	first.copies.Hold(protocol.FeedCatalog, "catalog-1", "")
	feeds := first.FeedDigests()
	first.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: feeds})

	e := restartedEdge(t, first)
	aged := func() map[string]bool {
		e.FeedDigests() // the heartbeat's tick
		old := map[string]bool{}
		for _, key := range []string{protocol.FeedBins, protocol.FeedCatalog, protocol.FeedContainment} {
			received, confirmed, restored := e.FeedTimes(key)
			_, old[key] = corecopy.CurrentAt(received, confirmed, restored, time.Now())
		}
		return old
	}
	// told is what the containment page and the changeover's pickers are handed.
	told := func(state string, old bool) {
		t.Helper()
		if c, held := e.LocalContainment(); !held || c.Restored != old {
			t.Errorf("%s: the containment page is handed %+v, want a restart's copy: %v", state, c, old)
		}
		if _, current := e.SourcingStateForProcess("SYN-LINE"); current == old {
			t.Errorf("%s: the stock verdicts are current: %v, want %v", state, current, !old)
		}
	}
	all := map[string]bool{protocol.FeedBins: true, protocol.FeedCatalog: true, protocol.FeedContainment: true}
	nudges, containment := agingEvents(e)
	if got := aged(); !maps.Equal(got, all) || *nudges != 1 || *containment != 1 {
		t.Errorf("just started: old %v, %d nudges, %d containment announcements; want all three, one of each", got, *nudges, *containment)
	}
	told("just started", true)

	*nudges, *containment = 0, 0
	moved := maps.Clone(feeds)
	moved[protocol.FeedBins] = "Core's newer bins"
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: moved})
	want := map[string]bool{protocol.FeedBins: true, protocol.FeedCatalog: false, protocol.FeedContainment: false}
	if got := aged(); !maps.Equal(got, want) || *nudges == 0 || *containment != 1 {
		t.Errorf("Core confirms all but the bins: old %v, %d nudges, %d containment announcements; want the bins alone, and both told", got, *nudges, *containment)
	}
	told("Core confirms all but the bins", false)

	*nudges = 0
	newer := binsSnapshot(t, []protocol.NodeBinsRow{occupiedRow("SYN-A1", 7102, 1)}, nil)
	testutil.MustNoErr(t, e.ApplyNodeBinsSnapshot(newer), "Core's newer bins")
	want[protocol.FeedBins] = false
	if got := aged(); !maps.Equal(got, want) || *nudges == 0 {
		t.Errorf("Core sends the bins, not confirmed yet: old %v, %d nudges; want none old, and the boards told", got, *nudges)
	}
}

// Nothing held is nothing to age: an Edge that never received a feed says so
// by another sign ("not known yet"), and the tick announces nothing for it.
func TestFeedAging_NothingHeldIsNeverACrossing(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	clock := time.Now()
	e.feeds.now = func() time.Time { return clock }
	nudges, containment := agingEvents(e)
	for i := 0; i < 5; i++ {
		clock = clock.Add(time.Minute)
		e.FeedDigests()
	}
	if *nudges != 0 || *containment != 0 {
		t.Fatalf("with nothing held: %d nudges, %d containment announcements; want none", *nudges, *containment)
	}
}

// TestOnCoreAck_TheAskKindsAreSetBeforeAnyoneIsWoken: whoever an ack wakes can
// ask Core at once, so the ack's ask kinds are taken before the first wake. The
// bins sign turns at the first ack that confirms the bins and nudges the boards.
func TestOnCoreAck_TheAskKindsAreSetBeforeAnyoneIsWoken(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	_, own, ok := e.binWatchList()
	if !ok {
		t.Fatal("the watch list has no digest")
	}
	testutil.MustNoErr(t, e.ApplyNodeBinsSnapshot(protocol.NodeBinsSnapshot{Digest: "bins-1", ListDigest: own}), "a snapshot before any ack")
	beforeAnyAck(e)
	woken, known := 0, false
	e.Events.Subscribe(func(evt Event) {
		if evt.Type == EventBoardNudge {
			woken++
			known = e.CoreAnswers(protocol.AskChangeoverLook)
		}
	})
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskChangeoverLook}, Feeds: map[string]string{protocol.FeedBins: "bins-1"}})
	if woken != 1 || !known {
		t.Errorf("woken %d times, Core's ask kinds known then: %v; want once, and known", woken, known)
	}
}
