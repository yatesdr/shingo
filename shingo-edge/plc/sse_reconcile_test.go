package plc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"shingoedge/config"
)

// TestSSEReconcileLoop_PromotesStaleConnecting: while an SSE stream is up, a
// per-PLC status gone stale ("Connecting", cached by the one-shot bootstrap
// poll while WarLink was still opening its PLCs) is re-derived from WarLink's
// list within one interval. status-change is edge-triggered, so nothing else
// re-asks.
//
// Scar: WarLink and a Springfield Edge restarted together; the Edge cached
// most PLCs "Connecting", IsConnected stayed false and the cells stopped
// counting, for three and a half days across a weekend, while WarLink held
// 49 of 50 Connected. Only a manual restart cleared it.
func TestSSEReconcileLoop_PromotesStaleConnecting(t *testing.T) {
	cfg := config.Defaults()
	mgr := newTestManager(nil, cfg, &mockEmitter{}, nil)

	// WarLink's truth: the PLC is up.
	mgr.wl = &mockWarlinkClient{
		plcs: []WarlinkPLC{{Name: "P42_SNF1_PLC", Status: "Connected"}},
		tags: map[string]map[string]WarlinkTag{},
	}

	// The edge's stale view: caught mid-startup and never corrected.
	mgr.plcs["P42_SNF1_PLC"] = &ManagedPLC{
		Name:   "P42_SNF1_PLC",
		Status: "Connecting",
		Values: map[string]TagValue{},
	}

	if mgr.IsConnected("P42_SNF1_PLC") {
		t.Fatal("precondition: PLC should start stuck at Connecting")
	}

	// This manager's own interval — no package global to leak into others.
	mgr.SetSSETimingsForTest(0, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.sseReconcileLoop(ctx)

	deadline := time.After(2 * time.Second)
	for {
		if mgr.IsConnected("P42_SNF1_PLC") {
			return // reconciled
		}
		select {
		case <-deadline:
			t.Fatal("PLC still stuck at Connecting: SSE mode never re-derived per-PLC " +
				"status from WarLink, so a missed status-change wedges the cell " +
				"until someone restarts the service")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// TestSSEReconcileLoop_StopsWithContext pins that each SSE connection owns
// exactly one reconcile loop. Without this the loop would outlive its stream
// and every reconnect would add another, each polling WarLink forever.
func TestSSEReconcileLoop_StopsWithContext(t *testing.T) {
	cfg := config.Defaults()
	mgr := newTestManager(nil, cfg, &mockEmitter{}, nil)
	mgr.wl = &mockWarlinkClient{plcs: []WarlinkPLC{}, tags: map[string]map[string]WarlinkTag{}}

	mgr.SetSSETimingsForTest(0, 5*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { mgr.sseReconcileLoop(ctx); close(done) }()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sseReconcileLoop did not return when its connection context was cancelled")
	}
}

// failingWarlinkClient serves a working PLC list, then fails every ListPLCs —
// a transient REST outage while the SSE stream itself is healthy.
type failingWarlinkClient struct {
	mockWarlinkClient
	fail atomic.Bool
}

func (f *failingWarlinkClient) ListPLCs(ctx context.Context) ([]WarlinkPLC, error) {
	if f.fail.Load() {
		return nil, errors.New("simulated transient REST failure")
	}
	return f.plcs, nil
}

// TestSSEReconcile_RESTFailureDoesNotFlapConnection: under SSE a failed
// reconcile leaves the WarLink connection up and emits no disconnect.
// warlinkSync's failure path marks the connection down, which is right in
// poll mode, where REST is the transport; under SSE the stream is the
// transport and REST only reconciles, so one 8s timeout would flap the
// indicator and fire a phantom alert once a minute on a healthy stream.
func TestSSEReconcile_RESTFailureDoesNotFlapConnection(t *testing.T) {
	cfg := config.Defaults()
	mgr := newTestManager(nil, cfg, &mockEmitter{}, nil)
	fc := &failingWarlinkClient{}
	fc.plcs = []WarlinkPLC{{Name: "P42_SNF1_PLC", Status: "Connected"}}
	fc.tags = map[string]map[string]WarlinkTag{}
	mgr.wl = fc

	// The stream is up and has said so.
	mgr.warlinkConnected = true

	// REST goes away; the stream does not.
	fc.fail.Store(true)

	// Driven through sseReconcileLoop, not warlinkSync: the bug this guards
	// against is a wrong ownsConnState at the call site, so the call site is
	// in the path (a direct call passed with the loop passing true).
	mgr.SetSSETimingsForTest(0, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	go mgr.sseReconcileLoop(ctx)
	time.Sleep(150 * time.Millisecond) // several failing reconcile cycles
	cancel()

	mgr.mu.Lock()
	stillConnected := mgr.warlinkConnected
	mgr.mu.Unlock()
	if !stillConnected {
		t.Fatal("a transient REST failure marked WarLink DOWN while the SSE stream was healthy — " +
			"the reconcile channel must not own connection state")
	}

	// Poll mode is the opposite case and must still report the outage: there
	// REST *is* the transport, so a failed fetch is a real disconnect.
	mgr.warlinkSync(true)
	if mgr.warlinkConnected {
		t.Fatal("poll mode must still mark WarLink down on a REST failure — REST is the transport there")
	}
}
