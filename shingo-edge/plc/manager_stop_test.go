package plc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingEmitter is mockEmitter that counts the counter deltas it is handed.
type countingEmitter struct {
	mockEmitter
	mu     sync.Mutex
	deltas int
}

func (e *countingEmitter) CountRead(r CountedRead) bool {
	if !e.mockEmitter.CountRead(r) {
		return false
	}
	if strokes(r) {
		e.mu.Lock()
		e.deltas++
		e.mu.Unlock()
	}
	return true
}

func (e *countingEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deltas
}

// TestStop_NoTickAfterReturn pins what the Edge's shutdown order rests on
// (main.go stops the engine before the deferred stops run): once Manager.Stop
// returns, the poll hands the emitter no further counted read, though the
// counter keeps climbing.
func TestStop_NoTickAfterReturn(t *testing.T) {
	t.Parallel()
	em := &countingEmitter{}
	r := newTickRigAt(t, em, 5*time.Millisecond)

	// The counter climbs on its own for the whole test, before and after
	// Stop, so a poll that outlived Stop would find a change to record.
	var v atomic.Int64
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			r.setCount(v.Add(1))
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(done) })

	r.mgr.StartPolling()
	deadline := time.Now().Add(2 * time.Second)
	for em.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	r.mgr.Stop()

	emittedAtStop := em.count()
	if emittedAtStop < 3 {
		t.Fatalf("deltas before Stop = %d, want at least 3: the poll never ran", emittedAtStop)
	}

	time.Sleep(20 * r.cfg.PollRate)
	if got := em.count(); got != emittedAtStop {
		t.Errorf("deltas after Stop = %d, want %d: a tick was emitted after Stop returned", got, emittedAtStop)
	}
}
