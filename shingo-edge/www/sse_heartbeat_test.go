package www

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// flushRecorder wraps httptest.ResponseRecorder with a Flush method so
// HandleSSE doesn't bail with "SSE not supported" — the real handler
// requires the writer to implement http.Flusher.
type flushRecorder struct {
	*httptest.ResponseRecorder
	mu       sync.Mutex
	flushed  []byte
	flushCnt int
}

func (f *flushRecorder) Flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushCnt++
	f.flushed = append(f.flushed, f.ResponseRecorder.Body.Bytes()[len(f.flushed):]...)
}

func (f *flushRecorder) snapshot() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.flushed)
}

// TestSSE_HeartbeatCarriesBuildID: the keepalive is a named heartbeat event
// carrying the build id, so the page's build-id reload (shared/bus.js) fires
// mid-stream when a proxy holds the connection through an Edge restart. A
// bare `: keepalive` comment line would be stripped by EventSource.
func TestSSE_HeartbeatCarriesBuildID(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hub := NewEventHub()
		hub.Start()
		t.Cleanup(hub.Stop)

		ctx, cancel := context.WithTimeout(t.Context(), sseKeepaliveInterval+time.Second) // one heartbeat
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

		rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
		hub.HandleSSE(rec, req)

		body := rec.snapshot()
		if !strings.Contains(body, "event: connected") {
			t.Fatalf("expected 'connected' event in SSE stream; got:\n%s", body)
		}
		if !strings.Contains(body, "event: heartbeat") {
			t.Fatalf("expected named 'heartbeat' event in SSE stream (Note 9b regression: bare `: keepalive` comment doesn't reach EventSource); got:\n%s", body)
		}
		if !strings.Contains(body, `"build":"`+serverInstance+`"`) {
			t.Errorf("expected heartbeat to carry build id %q; got:\n%s", serverInstance, body)
		}
	})
}
