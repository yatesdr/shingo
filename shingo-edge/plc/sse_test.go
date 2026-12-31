package plc

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/store"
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

// CountRead writes the counter's rows in a transaction of their own, as the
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
		return slices.Contains(e.getEvents(), event)
	})
}

// setTestURL parses a httptest.Server URL and sets cfg.WarLink.Host/Port.
func setTestURL(cfg *config.Config, tsURL string) {
	u, _ := url.Parse(tsURL)
	cfg.WarLink.Host = u.Hostname()
	p, _ := strconv.Atoi(u.Port())
	cfg.WarLink.Port = p
}

// startStream is streamManager on a WarLink whose PLCs are always restPLCs, and
// what the manager emits.
func startStream(t *testing.T, restPLCs string, stream http.HandlerFunc) (*Manager, *mockEmitter) {
	t.Helper()
	m := streamManager(t, func() string { return restPLCs }, stream)
	return m, m.emitter.(*mockEmitter)
}

// streamManager is a manager in SSE mode, started, on a WarLink that answers GET
// /api/ with restPLCs, every tag list empty, and /api/events with stream. Both
// are in the calling synctest bubble, on its in-memory network, and end with
// the test.
func streamManager(t *testing.T, restPLCs func() string, stream http.HandlerFunc) *Manager {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, restPLCs())
		case "/api/events":
			w.Header().Set("Content-Type", "text/event-stream")
			stream(w, r)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, "{}")
		}
	}))
	transport := srv.Client().Transport // the first Client call sets srv.URL
	wl := NewWarlinkClient(srv.URL + "/api").(*httpWarlinkClient)
	wl.client.Transport, wl.sseClient.Transport = transport, transport
	cfg := config.Defaults()
	cfg.WarLink.Mode = "sse"
	m := newTestManager(nil, cfg, &mockEmitter{}, wl)
	m.StartWarLinkPoller()
	t.Cleanup(m.Stop)
	t.Cleanup(m.StopWarLinkPoller)
	return m
}

// keepalives is a stream with nothing to say: WarLink's comment every 30 s.
func keepalives(w http.ResponseWriter, r *http.Request) {
	for r.Context().Err() == nil {
		fmt.Fprint(w, ": keepalive\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Second)
	}
}

// said is a stream that sends each frame, a second after the one before, then
// stays open until the client goes.
func said(frames ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, f := range append([]string{": connected"}, frames...) {
			fmt.Fprintf(w, "%s\n\n", f)
			w.(http.Flusher).Flush()
			time.Sleep(time.Second)
		}
		<-r.Context().Done()
	}
}

// settled lets ten seconds pass, longer than any stream here has frames for.
func settled() {
	time.Sleep(10 * time.Second)
	synctest.Wait()
}

func TestSSE_RESTBootstrapAndValueChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, emitter := startStream(t, `[{"name":"PLC1","status":"Connected","product_name":"1756-L83E"}]`,
			said("event: value-change\ndata: {\"plc\":\"PLC1\",\"tag\":\"Counter1\",\"value\":42,\"type\":\"DINT\"}"))
		settled()

		if got, want := emitter.getEvents(), []string{"plc_connected:PLC1", "warlink_connected"}; !slices.Equal(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
		val, err := m.ReadTag("PLC1", "Counter1")
		testutil.MustNoErr(t, err, "ReadTag")
		if v, ok := val.(float64); !ok || v != 42 {
			t.Errorf("tag value = %v (%T), want 42", val, val)
		}
	})
}

func TestSSE_StatusChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, emitter := startStream(t, `[{"name":"PLC1","status":"Connected"}]`,
			said("event: status-change\ndata: {\"plc\":\"PLC1\",\"status\":\"disconnected\",\"error\":\"timeout\"}"))
		settled()

		for _, want := range []string{"plc_connected:PLC1", "plc_disconnected:PLC1", "plc_health_alert:PLC1"} {
			if got := emitter.getEvents(); !slices.Contains(got, want) {
				t.Errorf("events %v lack %s", got, want)
			}
		}
		// Verify status normalized to title case
		mp := m.GetPLC("PLC1")
		if mp == nil {
			t.Fatal("PLC1 not found")
		}
		if mp.Status != "Disconnected" {
			t.Errorf("status = %q, want Disconnected", mp.Status)
		}
	})
}

func TestSSE_HealthEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, emitter := startStream(t, `[{"name":"PLC1","status":"Connected"}]`, said(
			"event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":true,\"status\":\"ok\",\"error\":\"\",\"timestamp\":\"2025-01-01T00:00:00Z\"}",
			"event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":false,\"status\":\"error\",\"error\":\"connection refused\",\"timestamp\":\"2025-01-01T00:00:10Z\"}",
			"event: health\ndata: {\"plc\":\"PLC1\",\"driver\":\"ab-eip\",\"online\":true,\"status\":\"ok\",\"error\":\"\",\"timestamp\":\"2025-01-01T00:00:20Z\"}"))
		settled()

		got := emitter.getEvents()
		alert, recovered := slices.Index(got, "plc_health_alert:PLC1"), slices.Index(got, "plc_health_recover:PLC1")
		if alert < 0 || recovered < alert {
			t.Errorf("events %v, want PLC1's health alert and then its recovery", got)
		}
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
	})
}

func TestSSE_StopCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, emitter := startStream(t, `[]`, said())
		settled()
		if got := emitter.getEvents(); !slices.Contains(got, "warlink_connected") {
			t.Fatalf("events %v lack warlink_connected", got)
		}
		began := time.Now()
		m.StopWarLinkPoller()
		if d := time.Since(began); d != 0 {
			t.Errorf("StopWarLinkPoller took %s with a stream open, want it at once", d)
		}
	})
}

func TestSSE_Reconnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var connects atomic.Int32
		m, _ := startStream(t, `[]`, func(w http.ResponseWriter, r *http.Request) {
			if connects.Add(1) == 1 {
				return // the first stream ends at once
			}
			said()(w, r)
		})
		settled()
		if n := connects.Load(); n != 2 || !m.IsWarLinkConnected() {
			t.Errorf("ten seconds after the first stream dropped: %d connections, connected %v; want 2 and true", n, m.IsWarLinkConnected())
		}
	})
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
	synctest.Test(t, func(t *testing.T) {
		m, _ := startStream(t, `[]`,
			said("event: value-change\ndata: {\"plc\":\"NewPLC\",\"tag\":\"Tag1\",\"value\":99,\"type\":\"INT\"}"))
		settled()

		val, err := m.ReadTag("NewPLC", "Tag1")
		testutil.MustNoErr(t, err, "ReadTag")
		if v, ok := val.(float64); !ok || v != 99 {
			t.Errorf("tag value = %v (%T), want 99", val, val)
		}
	})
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
	synctest.Test(t, func(t *testing.T) {
		var connects atomic.Int32
		m, _ := startStream(t, `[]`, func(w http.ResponseWriter, r *http.Request) {
			if connects.Add(1) > 1 {
				keepalives(w, r)
				return
			}
			fmt.Fprint(w, ": connected\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done() // a half-open stream: nothing further, and never closed
		})
		after := func(d time.Duration, wantConnects int32, when string) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			if n := connects.Load(); n != wantConnects || !m.IsWarLinkConnected() {
				t.Fatalf("%s: %d connections, connected %v; want %d and true", when, n, m.IsWarLinkConnected(), wantConnects)
			}
		}
		after(sseStallTimeout-time.Second, 1, "a second before the stall timeout")
		after(time.Minute, 2, "a minute after it: the loop took its own cancel for a shutdown, or the second stream was not promoted")
		after(time.Hour, 2, "an hour of keepalives: the loop is churning")
	})
}
