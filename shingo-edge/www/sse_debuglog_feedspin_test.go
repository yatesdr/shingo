package www

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// sseEventNames opens /events on srv and streams the `event:` names it
// receives until ctx ends.
func sseEventNames(t *testing.T, ctx context.Context, url string) <-chan string {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	testutil.MustNoErr(t, err, "build request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	out := make(chan string, 64)
	go func() {
		defer resp.Body.Close()
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if name, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				select {
				case out <- name:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// waitEvent reads names until want arrives or the timeout passes.
func waitEvent(ch <-chan string, want string, timeout time.Duration) bool {
	deadline := time.After(timeout)
	for {
		select {
		case name, ok := <-ch:
			if !ok {
				return false
			}
			if name == want {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// TestSSE_DebugLogReachesEveryClient_FeedsPin pins who takes a debug-log
// frame on /events: only a client that connected with ?debug=1 (HandleSSE
// sets sseClient.debug from the query), while durable topics still reach
// every client. The name is the behaviour before the opt-in, when every page
// holding /events open took every debug line; the test asserts the opt-in.
// serial: real time: each frame must reach its client within 2 s; beside the parallel tests one did not
func TestSSE_DebugLogReachesEveryClient_FeedsPin(t *testing.T) {
	hub := NewEventHub()
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()

	ctx := t.Context()

	plain := sseEventNames(t, ctx, srv.URL+"/events")
	debug := sseEventNames(t, ctx, srv.URL+"/events?debug=1")
	// The connected frame is written after register, so both are in the hub.
	for name, ch := range map[string]<-chan string{"plain": plain, "debug": debug} {
		if !waitEvent(ch, "connected", 2*time.Second) {
			t.Fatalf("%s client never saw the connected frame", name)
		}
	}

	hub.Broadcast(SSEEvent{Type: "debug-log", Data: map[string]string{"msg": "feeds pin"}})

	cases := []struct {
		client string
		ch     <-chan string
		event  string
		want   bool
	}{
		{"/events", plain, "debug-log", false},
		{"/events?debug=1", debug, "debug-log", true},
	}
	for _, c := range cases {
		if got := waitEvent(c.ch, c.event, 2*time.Second); got != c.want {
			t.Errorf("%s received %s = %v, want %v", c.client, c.event, got, c.want)
		}
	}
	// Durable topics reach both clients.
	hub.Broadcast(SSEEvent{Type: "order-update", Data: map[string]int{"id": 1}})
	for name, ch := range map[string]<-chan string{"plain": plain, "debug": debug} {
		if !waitEvent(ch, "order-update", 2*time.Second) {
			t.Errorf("%s client did not receive order-update", name)
		}
	}
}
