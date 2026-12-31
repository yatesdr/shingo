package plc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// WarLink answers the connection's first read while it is still opening
		// its PLC, and says Connected from then on; the stream never mentions it.
		var reads atomic.Int32
		mgr := streamManager(t, func() string {
			if reads.Add(1) == 1 {
				return `[{"name":"P42_SNF1_PLC","status":"Connecting"}]`
			}
			return `[{"name":"P42_SNF1_PLC","status":"Connected"}]`
		}, keepalives)

		time.Sleep(sseReconcileInterval - 1)
		synctest.Wait()
		if mgr.IsConnected("P42_SNF1_PLC") {
			t.Fatal("precondition: PLC should be stuck at Connecting until the interval passes")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !mgr.IsConnected("P42_SNF1_PLC") {
			t.Fatal("PLC still stuck at Connecting: SSE mode never re-derived per-PLC " +
				"status from WarLink, so a missed status-change wedges the cell " +
				"until someone restarts the service")
		}
	})
}

// TestSSEReconcileLoop_StopsWithContext pins that each SSE connection owns
// exactly one reconcile loop. Without this the loop would outlive its stream
// and every reconnect would add another, each polling WarLink forever.
func TestSSEReconcileLoop_StopsWithContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mgr := newTestManager(nil, config.Defaults(), &mockEmitter{}, nil)
		mgr.wl = &mockWarlinkClient{plcs: []WarlinkPLC{}, tags: map[string]map[string]WarlinkTag{}}

		ctx, cancel := context.WithCancel(t.Context())
		var returned atomic.Bool
		go func() { mgr.sseReconcileLoop(ctx); returned.Store(true) }()
		time.Sleep(10*sseReconcileInterval + 1)
		synctest.Wait()
		if returned.Load() {
			t.Error("sseReconcileLoop returned with its connection still up")
		}
		cancel()
		synctest.Wait()
		if !returned.Load() {
			t.Error("sseReconcileLoop did not return when its connection context was cancelled")
		}
	})
}

// failingWarlinkClient serves a working PLC list, then fails every ListPLCs —
// a transient REST outage while the SSE stream itself is healthy.
type failingWarlinkClient struct {
	mockWarlinkClient
	fail  atomic.Bool
	asked atomic.Int32
}

func (f *failingWarlinkClient) ListPLCs(ctx context.Context) ([]WarlinkPLC, error) {
	f.asked.Add(1)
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
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mgr := newTestManager(nil, config.Defaults(), &mockEmitter{}, nil)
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
		ctx, cancel := context.WithCancel(t.Context())
		go mgr.sseReconcileLoop(ctx)
		time.Sleep(10 * sseReconcileInterval)
		synctest.Wait()
		cancel()
		if n := fc.asked.Load(); n != 10 {
			t.Errorf("ten intervals made %d reconciles, want 10", n)
		}
		if !mgr.IsWarLinkConnected() {
			t.Fatal("a transient REST failure marked WarLink DOWN while the SSE stream was healthy — " +
				"the reconcile channel must not own connection state")
		}

		// Poll mode is the opposite case and must still report the outage: there
		// REST *is* the transport, so a failed fetch is a real disconnect.
		mgr.warlinkSync(true)
		if mgr.IsWarLinkConnected() {
			t.Fatal("poll mode must still mark WarLink down on a REST failure — REST is the transport there")
		}
	})
}
