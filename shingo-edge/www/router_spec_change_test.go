package www

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// router_spec_change_test.go — the spec-change coalescer carries process ids.
// The plant-claims publish is per process, so the coalescer must remember
// which processes were edited while it was busy, not merely that something
// was: a one-slot channel would publish one of a burst across two processes
// and leave the other's Core mirror stale.

// specChangeRecorder records hook calls. The FIRST per-process call blocks
// inside the hook until release is closed, so a test can pile requests up
// behind a busy loop and see exactly what the drain does with them.
type specChangeRecorder struct {
	mu      sync.Mutex
	calls   []int64 // process ids in hook order; specChangeAllMarker for a whole-plant call
	release chan struct{}
	entered chan struct{} // closed when the first per-process call is inside the hook
	once    sync.Once
}

const specChangeAllMarker int64 = -1

func newSpecChangeHandlers(t *testing.T) (*Handlers, *specChangeRecorder) {
	t.Helper()
	rec := &specChangeRecorder{release: make(chan struct{}), entered: make(chan struct{})}
	h := &Handlers{
		specChangeCh:     make(chan struct{}, 1),
		specChangeStop:   make(chan struct{}),
		specChangeWindow: defaultSpecChangeWindow,
	}
	h.SetPlantSpecChangeHook(
		func(processID int64) {
			rec.mu.Lock()
			rec.calls = append(rec.calls, processID)
			rec.mu.Unlock()
			rec.once.Do(func() {
				close(rec.entered)
				<-rec.release
			})
		},
		func() {
			rec.mu.Lock()
			rec.calls = append(rec.calls, specChangeAllMarker)
			rec.mu.Unlock()
		},
	)
	go h.specChangeLoop()
	t.Cleanup(func() { close(h.specChangeStop) })
	return h, rec
}

// wantCalls lets an hour pass, so a loop with more to publish has published it,
// and asserts the exact sequence: an implementation that publishes too MANY
// reports fails as well as one that drops some.
func wantCalls(t *testing.T, rec *specChangeRecorder, want []int64) {
	t.Helper()
	time.Sleep(time.Hour)
	synctest.Wait()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !slices.Equal(rec.calls, want) {
		t.Errorf("hook calls = %v, want %v (-1 = whole plant)", rec.calls, want)
	}
}

func TestSpecChangeCoalescer_BurstAcrossProcessesPublishesEach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h, rec := newSpecChangeHandlers(t)

		h.requestSpecChangePublish(4)
		<-rec.entered // the loop is inside the hook for 4 and stays there

		// The burst lands while the loop is busy: two more processes, one of
		// them twice, and 4 again.
		h.requestSpecChangePublish(6)
		h.requestSpecChangePublish(4)
		h.requestSpecChangePublish(6)
		h.requestSpecChangePublish(9)
		close(rec.release)

		// 4 (the call that was blocking), then ONE drain of the pending set in
		// sorted order: 4 again (it was edited after its publish started), 6, 9.
		// Nothing collapsed to a single publish and nothing was dropped.
		wantCalls(t, rec, []int64{4, 4, 6, 9})
	})
}

func TestSpecChangeCoalescer_WholePlantSubsumesPending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h, rec := newSpecChangeHandlers(t)

		h.requestSpecChangePublish(4)
		<-rec.entered

		h.requestSpecChangePublish(6)
		h.requestSpecChangePublishAll()
		h.requestSpecChangePublish(9)
		close(rec.release)

		// PublishAll carries every process; publishing 6 and 9 again afterwards
		// would only add outbox rows.
		wantCalls(t, rec, []int64{4, specChangeAllMarker})

		// And the next edit is that process's alone.
		h.requestSpecChangePublish(6)
		wantCalls(t, rec, []int64{4, specChangeAllMarker, 6})
	})
}

// Test fixtures build Handlers without NewRouter (no channel, no map). A
// request on such a Handlers must be a no-op, not a nil-map panic: every
// style/claim handler test would otherwise fail on its last line.
func TestSpecChangeCoalescer_UnwiredHandlersAreInert(t *testing.T) {
	t.Parallel()
	h := &Handlers{}
	h.requestSpecChangePublish(1)
	h.requestSpecChangePublishAll()
}

// TestSpecChangeCoalescer_ASequentialBurstIsOnePublish: forty sequential saves
// of one process, as a preset apply makes them, publish once. The set alone
// absorbs only overlapping edits; the window turns the burst into one drain. A
// save of another process after it publishes that one alone. The boards' refresh
// for the same burst is TestSSE_NudgeIsCoalesced.
func TestSpecChangeCoalescer_ASequentialBurstIsOnePublish(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h, rec := newSpecChangeHandlers(t)
		close(rec.release) // no call blocks
		for range 40 {
			h.requestSpecChangePublish(4)
			time.Sleep(defaultSpecChangeWindow / 80)
		}
		synctest.Wait()
		rec.mu.Lock()
		early := len(rec.calls)
		rec.mu.Unlock()
		if early != 0 {
			t.Errorf("%d reports half a window into the burst, want none yet", early)
		}
		wantCalls(t, rec, []int64{4})
		h.requestSpecChangePublish(5)
		wantCalls(t, rec, []int64{4, 5})
	})
}
