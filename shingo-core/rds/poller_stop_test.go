package rds

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// bubbleServer is a client of a server that answers with h, both on the calling
// synctest bubble's in-memory network. It is closed at the test's cleanup.
func bubbleServer(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewTestServer(t, h)
	transport := srv.Client().Transport // the first Client call sets srv.URL
	client := NewClient(srv.URL, 5*time.Second)
	client.httpClient.Transport = transport
	return client
}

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
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int64
		release := make(chan struct{})
		letGo := sync.OnceFunc(func() { close(release) })
		client := bubbleServer(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
		})

		const interval = time.Second
		p := NewPoller(client, &mockPollerEmitter{}, &mockResolver{}, interval)
		p.Track("rds-1")
		p.Start()
		defer p.Stop()
		defer letGo() // before the Stop and the server's close, which wait for the held poll
		time.Sleep(interval)
		synctest.Wait()
		if n := requests.Load(); n != 1 {
			t.Fatalf("%d polls at the first interval, want 1", n)
		}

		var stopped atomic.Bool
		go func() {
			p.Stop()
			stopped.Store(true)
		}()
		time.Sleep(3 * interval) // inside the client's timeout and Stop's own limit
		synctest.Wait()
		if stopped.Load() {
			t.Fatal("Stop returned while a poll was still in flight")
		}
		letGo()
		synctest.Wait()
		if !stopped.Load() {
			t.Fatal("Stop did not return after the in-flight poll finished")
		}

		// A request arriving after Stop returned means the loop outlived it.
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := requests.Load(); n != 1 {
			t.Errorf("%d polls in the hour after Stop returned, want none", n-1)
		}
	})
}

// TestPollerStop_BeforeStartDoesNotBlock covers the case the `started` gate
// exists for: Stop is safe before Start, and a wait on the done channel of a
// loop that never launched would hang forever.
func TestPollerStop_BeforeStartDoesNotBlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := NewPoller(unreachable(), &mockPollerEmitter{}, &mockResolver{}, time.Minute)
		began := time.Now()
		p.Stop()
		p.Stop() // and again: stopOnce guards the close, the wait is re-entrant
		if d := time.Since(began); d != 0 {
			t.Errorf("Stop waited %s when the poller had never been started", d)
		}
	})
}

// TestPollerStop_TwiceAfterStartDoesNotBlock is the same guard on the other
// path: once the loop has exited, doneChan stays closed, so a second Stop
// returns immediately rather than waiting out stopDrainLimit.
func TestPollerStop_TwiceAfterStartDoesNotBlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := NewPoller(unreachable(), &mockPollerEmitter{}, &mockResolver{}, time.Second)
		p.Start()
		time.Sleep(10*time.Second + 500*time.Millisecond) // between two ticks
		began := time.Now()
		p.Stop()
		p.Stop()
		if d := time.Since(began); d != 0 {
			t.Errorf("the two Stops waited %s; the second should return at once once the loop is done", d)
		}
	})
}
