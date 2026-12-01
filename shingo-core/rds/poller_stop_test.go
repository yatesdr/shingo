package rds

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPollerStop_IsSynchronous pins that Stop waits for the loop: called while
// a poll is in flight, it does not return until that poll has finished, and no
// poll follows it. The handler holds its poll until the test releases it, so
// an in-flight poll is certain when Stop is called, and a Stop that only asks
// the loop to end returns while it is still held.
//
// Scar: Stop only asked: the loop ended at its own pace and a running poll
// carried on after Stop returned. A wall-clock test that stopped, waited and
// counted failed about one run in eight on a loaded box, and the check that
// replaced it counted requests only, which an asking Stop passes too.
func TestPollerStop_IsSynchronous(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64
	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		<-release
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	defer letGo() // before srv.Close, which waits for the held handler

	p := NewPoller(NewClient(srv.URL, 5*time.Second), &mockPollerEmitter{}, &mockResolver{}, 5*time.Millisecond)
	p.Track("rds-1")
	p.Start()

	deadline := time.After(2 * time.Second)
	for requests.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("no poll observed; the loop never ran")
		case <-time.After(2 * time.Millisecond):
		}
	}

	stopped := make(chan struct{})
	go func() {
		p.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a poll was still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	letGo()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the in-flight poll finished")
	}
	atStop := requests.Load()

	// A request arriving after Stop returned means the loop outlived it.
	time.Sleep(50 * time.Millisecond)
	if after := requests.Load(); after != atStop {
		t.Errorf("polls continued after Stop returned: %d at Stop, %d after", atStop, after)
	}
}

// TestPollerStop_BeforeStartDoesNotBlock covers the case the `started` gate
// exists for: Stop is safe before Start, and a wait on the done channel of a
// loop that never launched would hang forever.
func TestPollerStop_BeforeStartDoesNotBlock(t *testing.T) {
	t.Parallel()

	p := NewPoller(NewClient("http://localhost:1", time.Second), &mockPollerEmitter{}, &mockResolver{}, time.Minute)

	done := make(chan struct{})
	go func() {
		p.Stop()
		p.Stop() // and again: stopOnce guards the close, the wait is re-entrant
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked when the poller had never been started")
	}
}

// TestPollerStop_TwiceAfterStartDoesNotBlock is the same guard on the other
// path: once the loop has exited, doneChan stays closed, so a second Stop
// returns immediately rather than waiting out stopDrainLimit.
func TestPollerStop_TwiceAfterStartDoesNotBlock(t *testing.T) {
	t.Parallel()

	p := NewPoller(NewClient("http://localhost:1", time.Second), &mockPollerEmitter{}, &mockResolver{}, 5*time.Millisecond)
	p.Start()
	time.Sleep(20 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		p.Stop()
		p.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a second Stop blocked; it should return at once once the loop is done")
	}
}
