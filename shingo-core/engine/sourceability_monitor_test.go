package engine

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"shingocore/store/plantclaims"
)

// No DB: exercises the debounce/dirty-set batching with an injected recompute
// callback, so it runs everywhere (not gated behind the docker tag).

func newDebounceTestMonitor() (*SourceabilityMonitor, func() (int, []plantclaims.ProcessKey)) {
	var (
		mu       sync.Mutex
		calls    int
		lastKeys []plantclaims.ProcessKey
	)
	m := &SourceabilityMonitor{
		debounceWindow: SourceabilityDebounceWindow,
		dirty:          map[plantclaims.ProcessKey]struct{}{},
		index: map[string][]plantclaims.ProcessKey{
			"BIN-A": {{ProcessID: "SNF2", StyleID: "A"}},
			"BIN-B": {{ProcessID: "SNF2", StyleID: "B"}},
		},
	}
	m.recomputeFn = func(keys []plantclaims.ProcessKey) {
		mu.Lock()
		calls++
		lastKeys = keys
		mu.Unlock()
	}
	observe := func() (int, []plantclaims.ProcessKey) {
		mu.Lock()
		defer mu.Unlock()
		return calls, lastKeys
	}
	return m, observe
}

// TestSourceabilityMonitor_DebounceBatchesRecomputes: a burst of change events
// inside the debounce window collapses to ONE recompute covering the distinct
// dirty styles — no per-event recompute storm.
func TestSourceabilityMonitor_DebounceBatchesRecomputes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, observe := newDebounceTestMonitor()
		start := time.Now()
		for range 20 {
			m.onPayloadChanged("BIN-A")
			m.onPayloadChanged("BIN-B")
			time.Sleep(time.Millisecond)
		}

		time.Sleep(time.Until(start.Add(m.debounceWindow - 1)))
		synctest.Wait()
		if calls, _ := observe(); calls != 0 {
			t.Errorf("recomputes before the window was over = %d, want 0", calls)
		}

		time.Sleep(time.Hour)
		synctest.Wait()
		calls, keys := observe()
		if calls != 1 {
			t.Errorf("recomputes = %d, want 1 (40 events → one batched recompute)", calls)
		}
		if len(keys) != 2 {
			t.Errorf("recomputed keys = %v, want the 2 distinct styles", keys)
		}
	})
}

// TestSourceabilityMonitor_UnclaimedPayloadIgnored: an event for a payload no
// style requires marks nothing dirty and triggers no recompute.
func TestSourceabilityMonitor_UnclaimedPayloadIgnored(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, observe := newDebounceTestMonitor()

		m.onPayloadChanged("BIN-NOBODY-WANTS")

		time.Sleep(time.Hour)
		synctest.Wait()
		if calls, _ := observe(); calls != 0 {
			t.Errorf("recomputes = %d, want 0 (irrelevant payload)", calls)
		}
	})
}

// TestSourceabilityMonitor_SecondBurstRecomputesAgain: after a window fires, a
// later change starts a fresh window and recomputes again.
func TestSourceabilityMonitor_SecondBurstRecomputesAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, observe := newDebounceTestMonitor()
		for i, payload := range []string{"BIN-A", "BIN-B"} {
			m.onPayloadChanged(payload)
			time.Sleep(m.debounceWindow)
			synctest.Wait()
			if calls, _ := observe(); calls != i+1 {
				t.Errorf("after burst %d recomputes = %d, want %d", i+1, calls, i+1)
			}
		}
	})
}

// TestSourceabilityMonitor_StopCancelsAnArmedDebounce: a debounce armed by an
// event just before the engine stops never fires, and an event after the stop
// arms nothing. The flush used to fire after Stop, against a closed database.
func TestSourceabilityMonitor_StopCancelsAnArmedDebounce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, observe := newDebounceTestMonitor()

		m.onPayloadChanged("BIN-A")
		m.stop()
		m.onPayloadChanged("BIN-B")

		time.Sleep(time.Hour)
		synctest.Wait()
		if calls, _ := observe(); calls != 0 {
			t.Errorf("recomputes after stop = %d, want 0", calls)
		}
	})
}

// TestSourceabilityMonitor_StopWaitsForARunningRecompute: a recompute already
// running when the engine stops finishes before stop returns, so the caller
// closes the database only after it.
func TestSourceabilityMonitor_StopWaitsForARunningRecompute(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, _ := newDebounceTestMonitor()
		started, release := make(chan struct{}), make(chan struct{})
		m.recomputeFn = func([]plantclaims.ProcessKey) {
			close(started)
			<-release
		}

		m.onPayloadChanged("BIN-A")
		<-started
		var stopped atomic.Bool
		go func() {
			m.stop()
			stopped.Store(true)
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		if stopped.Load() {
			t.Error("stop returned while a recompute was still running")
		}
		close(release)
		synctest.Wait()
		if !stopped.Load() {
			t.Error("stop did not return after the recompute finished")
		}
	})
}
