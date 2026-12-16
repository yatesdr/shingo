package plc

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// mockEmitter records emitted events for test assertions.
type mockEmitter struct {
	mu     sync.Mutex
	events []string
	// db is the manager's database (newTestManager): CountRead writes the
	// point's rows on it.
	db *store.DB
}

func (e *mockEmitter) EmitCounterRead(rpID int64, plcName, tagName string, value int64) {}

// CountLineRead writes the station counter's tags in a transaction of their
// own and reports the commit, as CountRead does a point's.
func (e *mockEmitter) CountLineRead(r CountedLineRead) bool {
	return e.CountRead(CountedRead{Write: func(ex counters.DBTX, _ stationlog.Ref) (bool, error) { return r.Write(ex) }})
}

// CountRead writes the point's rows in a transaction of their own, as the
// engine's count does with no seat behind them and no reading row (the
// point's newest counted reading is the zero key), and reports the commit.
func (e *mockEmitter) CountRead(r CountedRead) bool {
	if e.db == nil {
		return false
	}
	tx, err := e.db.Begin()
	if err != nil {
		return false
	}
	ok, err := r.Write(tx, stationlog.Ref{})
	if err != nil || !ok {
		_ = tx.Rollback()
		return false
	}
	return tx.Commit() == nil
}

// useDB gives the emitter the manager's database (newTestManager).
func (e *mockEmitter) useDB(db *store.DB) { e.db = db }

// strokes reports whether a counted read carries strokes of a style: the
// reads whose strokes the engine walks, the ones the poll once emitted.
func strokes(r CountedRead) bool { return r.ID.StyleID != 0 && r.Delta > 0 }

// AttributeTick attributes every tick to its point's style, as an Edge with no
// CATID monitor does.
func (e *mockEmitter) AttributeTick(processID, pointStyleID int64) TickIdentity {
	return TickIdentity{StyleID: pointStyleID, Kind: TickToday}
}

func (e *mockEmitter) EmitPLCConnected(plcName string) {
	e.mu.Lock()
	e.events = append(e.events, "plc_connected:"+plcName)
	e.mu.Unlock()
}

func (e *mockEmitter) EmitPLCDisconnected(plcName string, err error) {
	e.mu.Lock()
	e.events = append(e.events, "plc_disconnected:"+plcName)
	e.mu.Unlock()
}

func (e *mockEmitter) EmitPLCHealthAlert(plcName string, errMsg string) {
	e.mu.Lock()
	e.events = append(e.events, "plc_health_alert:"+plcName)
	e.mu.Unlock()
}

func (e *mockEmitter) EmitPLCHealthRecover(plcName string) {
	e.mu.Lock()
	e.events = append(e.events, "plc_health_recover:"+plcName)
	e.mu.Unlock()
}

func (e *mockEmitter) EmitCounterReadError(rpID int64, plcName, tagName, errMsg string) {}

func (e *mockEmitter) EmitCounterSeeded(plcName, tagName string) {}

func (e *mockEmitter) EmitWarLinkConnected() {
	e.mu.Lock()
	e.events = append(e.events, "warlink_connected")
	e.mu.Unlock()
}

func (e *mockEmitter) EmitWarLinkDisconnected(err error) {
	e.mu.Lock()
	e.events = append(e.events, "warlink_disconnected")
	e.mu.Unlock()
}

func (e *mockEmitter) EmitCurtainChanged() {
	e.mu.Lock()
	e.events = append(e.events, "curtain_changed")
	e.mu.Unlock()
}

func (e *mockEmitter) getEvents() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	cp := make([]string, len(e.events))
	copy(cp, e.events)
	return cp
}

func (e *mockEmitter) waitFor(t *testing.T, event string, timeout time.Duration) {
	t.Helper()
	testutil.EventuallyWithInterval(t, 10*time.Millisecond, timeout, func() bool {
		for _, ev := range e.getEvents() {
			if ev == event {
				return true
			}
		}
		return false
	})
}

// setTestURL parses a httptest.Server URL and sets cfg.WarLink.Host/Port.
func setTestURL(cfg *config.Config, tsURL string) {
	u, _ := url.Parse(tsURL)
	cfg.WarLink.Host = u.Hostname()
	p, _ := strconv.Atoi(u.Port())
	cfg.WarLink.Port = p
}

// newTestServer creates a mock WarLink server that serves both REST endpoints
// and SSE events. restPLCs is the JSON response for GET /api/, sseEvents are
// written to /api/events after connection.
func newTestServer(restPLCs string, sseHandler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, restPLCs)
		case r.URL.Path == "/api/events":
			sseHandler(w, r)
		default:
			// Tags endpoint: return empty map for any PLC
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, "{}")
		}
	}))
}

func TestSSE_RESTBootstrapAndValueChange(t *testing.T) {
	t.Parallel()
	ts := newTestServer(
		`[{"name":"PLC1","status":"Connected","product_name":"1756-L83E"}]`,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			// Wait for REST bootstrap to complete, then send value-change
			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(100 * time.Millisecond)

			fmt.Fprintf(w, "event: value-change\ndata: {\"plc\":\"PLC1\",\"tag\":\"Counter1\",\"value\":42,\"type\":\"DINT\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(200 * time.Millisecond)
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	emitter.waitFor(t, "warlink_connected", 2*time.Second)
	emitter.waitFor(t, "plc_connected:PLC1", 2*time.Second)

	// Wait for value-change to be processed
	// Poll until the value-change event is reflected in ReadTag.
	testutil.Eventually(t, 2*time.Second, func() bool {
		val, err := m.ReadTag("PLC1", "Counter1")
		if err != nil {
			return false
		}
		v, ok := val.(float64)
		return ok && v == 42
	})

	val, err := m.ReadTag("PLC1", "Counter1")
	testutil.MustNoErr(t, err, "ReadTag")
	if v, ok := val.(float64); !ok || v != 42 {
		t.Errorf("tag value = %v (%T), want 42", val, val)
	}

	m.StopWarLinkPoller()
	m.Stop()
}

func TestSSE_StatusChange(t *testing.T) {
	t.Parallel()
	ts := newTestServer(
		`[{"name":"PLC1","status":"Connected"}]`,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(100 * time.Millisecond)

			// PLC disconnects
			fmt.Fprintf(w, "event: status-change\ndata: {\"plc\":\"PLC1\",\"status\":\"disconnected\",\"error\":\"timeout\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(200 * time.Millisecond)
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	emitter.waitFor(t, "plc_connected:PLC1", 2*time.Second)
	emitter.waitFor(t, "plc_disconnected:PLC1", 2*time.Second)
	emitter.waitFor(t, "plc_health_alert:PLC1", 2*time.Second)

	// Verify status normalized to title case
	mp := m.GetPLC("PLC1")
	if mp == nil {
		t.Fatal("PLC1 not found")
	}
	if mp.Status != "Disconnected" {
		t.Errorf("status = %q, want Disconnected", mp.Status)
	}

	m.StopWarLinkPoller()
	m.Stop()
}

func TestSSE_HealthEvent(t *testing.T) {
	t.Parallel()
	ts := newTestServer(
		`[{"name":"PLC1","status":"Connected"}]`,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(100 * time.Millisecond)

			// First health: online
			fmt.Fprintf(w, "event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":true,\"status\":\"ok\",\"error\":\"\",\"timestamp\":\"2025-01-01T00:00:00Z\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(50 * time.Millisecond)

			// Second health: offline
			fmt.Fprintf(w, "event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":false,\"status\":\"error\",\"error\":\"connection refused\",\"timestamp\":\"2025-01-01T00:00:10Z\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(50 * time.Millisecond)

			// Third health: back online
			fmt.Fprintf(w, "event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":true,\"status\":\"ok\",\"error\":\"\",\"timestamp\":\"2025-01-01T00:00:20Z\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(200 * time.Millisecond)
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	// Wait for health events to be processed
	emitter.waitFor(t, "plc_health_alert:PLC1", 2*time.Second)
	emitter.waitFor(t, "plc_health_recover:PLC1", 2*time.Second)

	// Verify health data
	h := m.GetPLCHealth("PLC1")
	if h == nil {
		t.Fatal("PLC1 health not found")
	}
	if !h.Online {
		t.Error("expected PLC1 to be online after recovery")
	}
	if h.Driver != "ab-eip" {
		t.Errorf("driver = %q, want ab-eip", h.Driver)
	}

	m.StopWarLinkPoller()
	m.Stop()
}

func TestSSE_StopCancellation(t *testing.T) {
	t.Parallel()
	ts := newTestServer(
		`[]`,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			fmt.Fprintf(w, ": connected\n\n")
			flusher.Flush()

			// Block until client disconnects
			<-r.Context().Done()
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	emitter.waitFor(t, "warlink_connected", 2*time.Second)

	// Stop should return promptly (not hang)
	done := make(chan struct{})
	go func() {
		m.StopWarLinkPoller()
		close(done)
	}()

	select {
	case <-done:
		// OK
	case <-time.After(3 * time.Second):
		t.Fatal("StopWarLinkPoller did not return in time")
	}

	m.Stop()
}

func TestSSE_Reconnection(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	connectCount := 0

	ts := newTestServer(
		`[]`,
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			connectCount++
			n := connectCount
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			fmt.Fprintf(w, ": connected\n\n")
			flusher.Flush()

			if n == 1 {
				// First connection: close immediately to trigger reconnect
				return
			}
			// Second connection: stay open
			<-r.Context().Done()
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	// Wait for at least two connections (reconnect after first drop)
	testutil.EventuallyWithInterval(t, 50*time.Millisecond, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return connectCount >= 2
	})

	m.StopWarLinkPoller()
	m.Stop()
}

func TestSSE_PollModeDefault(t *testing.T) {
	t.Parallel()
	// Verify that without mode="sse", StartWarLinkPoller uses poll mode.
	var mu sync.Mutex
	paths := []string{}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()

		// Return valid PLC list for polling
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "[]")
	}))
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "" // default = poll

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	// Wait for at least one poll
	emitter.waitFor(t, "warlink_connected", 2*time.Second)

	m.StopWarLinkPoller()

	mu.Lock()
	defer mu.Unlock()
	// Should have hit "/api/" (poll), not "/api/events" (SSE)
	for _, p := range paths {
		if p == "/api/events" {
			t.Errorf("poll mode should not hit /api/events")
		}
	}
	if len(paths) == 0 {
		t.Error("expected at least one request")
	}
}

func TestSSE_ValueChangeCreatesUnknownPLC(t *testing.T) {
	t.Parallel()
	// SSE value-change for a PLC not in REST bootstrap should create the PLC entry
	ts := newTestServer(
		`[]`, // No PLCs in REST bootstrap
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(100 * time.Millisecond)

			fmt.Fprintf(w, "event: value-change\ndata: {\"plc\":\"NewPLC\",\"tag\":\"Tag1\",\"value\":99,\"type\":\"INT\"}\n\n")
			flusher.Flush()

			// Server-side event pacing on localhost: deterministic, not an async wait.
			time.Sleep(200 * time.Millisecond)
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)

	m.StartWarLinkPoller()

	emitter.waitFor(t, "warlink_connected", 2*time.Second)
	// Poll until the value-change event is reflected in ReadTag.
	testutil.Eventually(t, 2*time.Second, func() bool {
		val, err := m.ReadTag("NewPLC", "Tag1")
		if err != nil {
			return false
		}
		v, ok := val.(float64)
		return ok && v == 99
	})

	val, err := m.ReadTag("NewPLC", "Tag1")
	testutil.MustNoErr(t, err, "ReadTag")
	if v, ok := val.(float64); !ok || v != 99 {
		t.Errorf("tag value = %v (%T), want 99", val, val)
	}

	m.StopWarLinkPoller()
	m.Stop()
}

// TestSSE_StallReconnects: a silent stream (a half-open TCP path) triggers a
// reconnect, a second connection that comes back up, never a permanent loop
// exit.
//
// Scar: a Springfield Pi's WiFi path died silently overnight; the stall timer
// cancelled the stream and the read loop took that for a shutdown, returned
// nil and exited sseLoop with warlinkConnected still true. The Edge spent five
// hours "online" with no stream and no reconcile, until a human re-saved the
// WarLink config.
func TestSSE_StallReconnects(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	connectCount := 0

	ts := newTestServer(
		`[]`,
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			connectCount++
			n := connectCount
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)

			// Initial comment so the client's bootstrap completes and the
			// connection is considered established.
			fmt.Fprintf(w, ": connected\n\n")
			flusher.Flush()

			if n == 1 {
				// First connection: send nothing further and never close —
				// a half-open TCP stream. Locally the server handler blocks
				// until the client tears the connection down; the ONLY thing
				// that can end it is the client cancelling its context, which
				// is exactly the stall path under test.
				<-r.Context().Done()
				return
			}
			// Reconnected: keepalives keep the second stream alive.
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					fmt.Fprintf(w, ": keepalive\n\n")
					flusher.Flush()
				}
			}
		},
	)
	defer ts.Close()

	emitter := &mockEmitter{}
	cfg := config.Defaults()
	setTestURL(cfg, ts.URL)
	cfg.WarLink.Mode = "sse"

	m := newTestManager(nil, cfg, emitter, nil)
	// This manager's own stall timeout, not a package global — see
	// Manager.SetSSETimingsForTest.
	m.SetSSETimingsForTest(150*time.Millisecond, 0)

	m.StartWarLinkPoller()
	defer m.StopWarLinkPoller()
	defer m.Stop()

	emitter.waitFor(t, "warlink_connected", 2*time.Second)

	// The two halves are waited on together: the server counts a connection
	// first, and the client sets warlinkConnected only after its REST
	// bootstrap, so split they race under load. Together they still fail the
	// wedge (a loop that exited never reconnects), and the message below says
	// which half was missing.
	reconnected := testutil.AssertEventually(t, 50*time.Millisecond, 5*time.Second, func() bool {
		mu.Lock()
		n := connectCount
		mu.Unlock()
		return n >= 2 && m.IsWarLinkConnected()
	})
	if !reconnected {
		mu.Lock()
		n := connectCount
		mu.Unlock()
		if n < 2 {
			t.Fatalf("connectCount = %d after the stall — the loop treated its own "+
				"stall-cancel as a shutdown and exited instead of reconnecting", n)
		}
		t.Fatal("reconnected, but warlinkConnected never came back true — the second " +
			"connection is not being promoted to connected")
	}
	// A third connection would prove the loop is cycling on stalls; its
	// absence after a generous window proves the second stream (with
	// keepalives) is being kept, not churned.
	time.Sleep(600 * time.Millisecond)
	mu.Lock()
	n := connectCount
	mu.Unlock()
	if n > 2 {
		t.Fatalf("connectCount = %d after stable keepalives; loop is churn-reconnecting", n)
	}
}
