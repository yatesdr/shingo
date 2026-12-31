package outbox

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// inBubble runs fn on synctest's clock beside a started drainer, which it stops
// after.
func inBubble(t *testing.T, store Store, pub Publisher, interval time.Duration, fn func(*Drainer)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		d := NewDrainer(store, pub, "orders", interval, 50)
		d.Start()
		defer d.Stop()
		synctest.Wait()
		fn(d)
	})
}

// after lets d pass on the bubble's clock, and what falls due in it run.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (m *mockStore) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listCalls
}

func (m *mockStore) didPurge() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.purged
}

// retryCount reports how many times IncrementOutboxRetries fired for one row.
func (m *mockStore) retryCount(id int64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, got := range m.retried {
		if got == id {
			n++
		}
	}
	return n
}

// setPublishErr swaps the publisher's failure mode mid-test.
func (m *mockPublisher) setPublishErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publishErr = err
}

// TestDrainer_NotifyDrainsBeforeTick is the regression guard for the doorbell.
// The interval here is long enough that a tick cannot be what drains it.
//
// Scar: the loop was a bare ticker with nothing to tell it work had arrived,
// so a message waited a uniform 0-interval for its first send attempt —
// measured at Springfield on a 5s interval: mean 2.839s, p95 5.009s, with zero
// rows ever backlogged. A core->edge->core round trip paid it twice.
func TestDrainer_NotifyDrainsBeforeTick(t *testing.T) {
	t.Parallel()
	store := &mockStore{pending: []Message{{ID: 1, Topic: "orders", Payload: []byte("x")}}}
	inBubble(t, store, &mockPublisher{connected: true}, time.Hour, func(d *Drainer) {
		d.Notify()
		after(wakeSettle - 1)
		if got := store.calls(); got != 0 {
			t.Errorf("%d drains inside the settle, want 0", got)
		}
		after(1)
		if got := store.calls(); got != 1 {
			t.Errorf("%d drains once the settle was over, want 1: with an hour-long interval the only "+
				"thing that can drain is the doorbell", got)
		}
	})
}

// TestDrainer_NotifyBurstCoalesces pins the bound on drains per burst. Each
// drain offers a refused row again, so one drain per enqueue would burn its
// retry budget far faster than the tick ever did.
//
// The work here is done by the wake channel's capacity of 1, not by the settle
// window — measured, this burst yields a single drain even with wakeSettle at
// zero. So what this guards is that capacity: widening the channel, or
// spawning a drain per notification, would fail it.
func TestDrainer_NotifyBurstCoalesces(t *testing.T) {
	t.Parallel()
	store := &mockStore{}
	inBubble(t, store, &mockPublisher{connected: true}, time.Hour, func(d *Drainer) {
		for range 200 {
			d.Notify()
		}
		after(10 * wakeSettle)
		// The drain that answers the first wake, and one more for a signal raised
		// after the loop took it.
		if got := store.calls(); got < 1 || got > 2 {
			t.Errorf("200 notifications at once produced %d drains, want 1 or 2: the wake channel is not "+
				"coalescing the burst", got)
		}
	})
}

// TestDrainer_WakeDoesNotAdvancePurgeCadence guards the coupling that made
// lowering the interval unsafe in the first place. Purge runs every
// PurgeCycleInterval CYCLES, not on a clock, so counting wake-driven drains
// would tie housekeeping frequency to message rate — a busy plant would purge
// constantly and an idle one never.
//
// The interval is long enough that no tick fires, so any purge here came from
// a wake.
func TestDrainer_WakeDoesNotAdvancePurgeCadence(t *testing.T) {
	t.Parallel()
	store := &mockStore{}
	inBubble(t, store, &mockPublisher{connected: true}, time.Hour, func(d *Drainer) {
		const drains = PurgeCycleInterval * 2
		for range drains {
			d.Notify()
			after(wakeSettle)
		}
		if got := store.calls(); got != drains {
			t.Errorf("%d drains for %d spaced wakes: the test did not establish its condition", got, drains)
		}
		if store.didPurge() {
			t.Errorf("purge ran after %d wake-driven drains — purge must ride ticker "+
				"cycles only, or its cadence becomes a function of message rate", drains)
		}
	})
}

// TestDrainer_WakeDoesNotRetryFailedRows is the regression guard for the
// doorbell's effect on the RETRY budget: every drain offers the refused row
// again, so an unmuted wake spends one of its retries, and an outage would burn
// MaxRetries at the enqueue rate, row after row. The notifications are
// spaced past the settle so the wake channel's capacity of 1 does NOT coalesce
// them, and the interval is an hour so no tick can be responsible.
//
// Scar: the doorbell landed without the mute. Measured at Springfield's ~0.27
// enqueues/s, wakes spent a failing row's retries ~2.5x faster than the tick;
// at the settle window's limit a row would die in ~0.5s.
func TestDrainer_WakeDoesNotRetryFailedRows(t *testing.T) {
	t.Parallel()
	store := &mockStore{pending: []Message{{ID: 1, Topic: "orders", Payload: []byte("x")}}}
	pub := &mockPublisher{connected: true, publishErr: errors.New("kafka down")}
	inBubble(t, store, pub, time.Hour, func(d *Drainer) {
		for range 200 {
			d.Notify()
			after(2 * wakeSettle)
		}
		// One failing drain is expected — the wake that arrives before anything has
		// failed yet. Every wake after it must find the arm muted.
		if got := store.retryCount(1); got != 1 {
			t.Errorf("row 1 advanced to %d retries on wakes alone, want 1 — a "+
				"publish failure must mute the wake arm, or an outage burns MaxRetries "+
				"at the enqueue rate instead of the drain interval", got)
		}
	})
}

// TestDrainer_MuteClearsOnSuccessfulTick pins the other half: muting is not
// permanent. Once a TICKER drain completes with no failure the doorbell is
// armed again, so the latency win returns as soon as the broker does.
//
// Only a ticker drain clears it. A wake-driven success must not, or a broker
// that accepts one publish in ten would let the multiplier re-arm between
// failures — which is the partial-failure case the mute exists for.
func TestDrainer_MuteClearsOnSuccessfulTick(t *testing.T) {
	t.Parallel()
	const interval = 5 * time.Second
	store := &mockStore{pending: []Message{{ID: 1, Topic: "orders", Payload: []byte("x")}}}
	pub := &mockPublisher{connected: true, publishErr: errors.New("kafka down")}
	inBubble(t, store, pub, interval, func(d *Drainer) {
		drains := func(when string, want int) {
			t.Helper()
			if got := store.calls(); got != want {
				t.Errorf("%s: %d drains, want %d", when, got, want)
			}
		}
		start := time.Now()
		d.Notify()
		after(wakeSettle)
		drains("the wake whose publish fails", 1)

		pub.setPublishErr(nil) // the broker recovers
		d.Notify()
		after(wakeSettle)
		drains("a wake before a tick has drained", 1)

		after(time.Until(start.Add(interval)))
		drains("the tick", 2)
		d.Notify()
		after(wakeSettle)
		drains("a wake after the tick, or the doorbell stays dead until a restart", 3)
	})
}

// TestDrainer_PurgeUsesSeparateRetentions pins that the two cutoffs stay apart:
// a dead letter is the ONLY surviving record of a destroyed message, where a
// delivered row is just a receipt, so they cannot share a lifetime.
//
// Scar: they shared a 24h window, and it cost evidence twice in one week: an
// investigation found a clean outbox and concluded Springfield had never
// retried a message — it had, the proof had been purged — and two dead-lettered
// production deltas were ~50 minutes from deletion before anyone knew of them.
func TestDrainer_PurgeUsesSeparateRetentions(t *testing.T) {
	t.Parallel()
	store := &mockStore{}
	inBubble(t, store, &mockPublisher{connected: true}, 5*time.Second, func(*Drainer) {
		after(PurgeCycleInterval * 5 * time.Second)
	})
	if !store.purged {
		t.Fatal("no purge observed — the test could not establish its condition")
	}
	gotDelivered, gotDead := store.purgeDelivered, store.purgeDeadLetter

	if gotDelivered != MessageRetentionPeriod {
		t.Errorf("delivered cutoff = %v, want %v", gotDelivered, MessageRetentionPeriod)
	}
	if gotDead != DeadLetterRetentionPeriod {
		t.Errorf("dead-letter cutoff = %v, want %v", gotDead, DeadLetterRetentionPeriod)
	}
	if gotDead <= gotDelivered {
		t.Errorf("dead letters (%v) are kept no longer than delivered rows (%v) — "+
			"the whole point is that the destroyed message outlives the receipt",
			gotDead, gotDelivered)
	}
}

// overlapStore records the most drain passes ever in flight at once.
type overlapStore struct {
	*mockStore
	inflight, peak atomic.Int32
}

func (s *overlapStore) ListPendingOutbox(limit int) ([]Message, error) {
	n := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(3 * wakeSettle) // a pass long enough for the other arm to fire inside it
	return s.mockStore.ListPendingOutbox(limit)
}

// TestDrainer_WakeNeverOverlapsATickerDrain pins that the two arms take turns.
// Both run on the one loop goroutine, so a wake arriving mid-tick waits for the
// tick's pass and a tick arriving mid-wake waits for the wake's. Two passes at
// once would both read the same pending rows and publish each one twice.
func TestDrainer_WakeNeverOverlapsATickerDrain(t *testing.T) {
	t.Parallel()
	store := &overlapStore{mockStore: &mockStore{}}
	// A pass is 3 settles long, with a tick due every 2 and a wake every one.
	inBubble(t, store, &mockPublisher{connected: true}, 2*wakeSettle, func(d *Drainer) {
		for range 150 {
			d.Notify()
			after(wakeSettle)
		}
	})
	if got := store.calls(); got < 40 {
		t.Errorf("only %d drains in 150 settles, want 40: the pin needs both arms firing", got)
	}
	if p := store.peak.Load(); p != 1 {
		t.Errorf("%d drain passes ran at once, want 1: a wake and a tick overlapped", p)
	}
}
