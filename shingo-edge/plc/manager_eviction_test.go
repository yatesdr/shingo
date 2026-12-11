package plc

import (
	"testing"

	"shingoedge/config"
)

// TestWarlinkPollEvictsPLCsRemovedUpstream: a PLC removed upstream leaves the
// manager's view (PLCNames, PLCStatuses), not just its status.
//
// Scar: a removed PLC's entry once survived for the life of the process, so it
// kept showing in the Processes-page dropdown and GET /api/plcs until the edge
// restarted, and removing a PLC looked as if it needed a restart.
func TestWarlinkPollEvictsPLCsRemovedUpstream(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	emitter := &mockEmitter{}
	mgr := newTestManager(nil, cfg, emitter, nil)
	client := &mockWarlinkClient{
		plcs: []WarlinkPLC{
			{Name: "keep_PLC", Status: "Connected"},
			{Name: "remove_PLC", Status: "Connected"},
		},
	}
	mgr.wl = client

	mgr.warlinkPollTick()
	if got := mgr.PLCNames(); len(got) != 2 {
		t.Fatalf("after discovery PLCNames() = %v, want both PLCs", got)
	}

	// Upstream drops one.
	client.plcs = []WarlinkPLC{{Name: "keep_PLC", Status: "Connected"}}
	mgr.warlinkPollTick()

	if got := mgr.PLCNames(); len(got) != 1 || got[0] != "keep_PLC" {
		t.Errorf("PLCNames() = %v, want only [keep_PLC] — a removed PLC must not linger in the dropdown", got)
	}
	if statuses := mgr.PLCStatuses(); len(statuses) != 1 {
		t.Errorf("PLCStatuses() = %v, want only keep_PLC", statuses)
	}
	if mgr.GetPLC("remove_PLC") != nil {
		t.Error("GetPLC still returns the evicted PLC")
	}
	if mgr.IsConnected("remove_PLC") {
		t.Error("evicted PLC still reports connected")
	}
	if !mgr.IsConnected("keep_PLC") {
		t.Error("the surviving PLC was disturbed by the eviction")
	}
}

// TestWarlinkPollEvictsAlreadyDisconnectedPLC: a PLC that has already gone
// Disconnected and is then removed upstream is still evicted; gating eviction
// on "was connected" would leave it behind for good.
func TestWarlinkPollEvictsAlreadyDisconnectedPLC(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	mgr := newTestManager(nil, cfg, &mockEmitter{}, nil)
	client := &mockWarlinkClient{
		plcs: []WarlinkPLC{{Name: "flaky_PLC", Status: "Disconnected"}},
	}
	mgr.wl = client

	mgr.warlinkPollTick()
	if mgr.GetPLC("flaky_PLC") == nil {
		t.Fatal("PLC was not discovered")
	}
	if mgr.IsConnected("flaky_PLC") {
		t.Fatal("a PLC reported Disconnected should not read as connected")
	}

	client.plcs = nil
	mgr.warlinkPollTick()

	if mgr.GetPLC("flaky_PLC") != nil {
		t.Error("an already-disconnected PLC was not evicted when it left the WarLink list")
	}
	if got := mgr.PLCNames(); len(got) != 0 {
		t.Errorf("PLCNames() = %v, want empty", got)
	}
}

// TestWarlinkPollEvictionEmitsDisconnectOnce: eviction fires the disconnect
// event once, and only for a PLC that was connected; a re-poll with the PLC
// still absent has no further transition to report.
func TestWarlinkPollEvictionEmitsDisconnectOnce(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	emitter := &mockEmitter{}
	mgr := newTestManager(nil, cfg, emitter, nil)
	client := &mockWarlinkClient{
		plcs: []WarlinkPLC{{Name: "gone_PLC", Status: "Connected"}},
	}
	mgr.wl = client
	mgr.warlinkPollTick()

	before := countEvents(emitter, "plc_disconnected:gone_PLC")
	client.plcs = nil
	mgr.warlinkPollTick()
	afterFirst := countEvents(emitter, "plc_disconnected:gone_PLC")
	mgr.warlinkPollTick()
	afterSecond := countEvents(emitter, "plc_disconnected:gone_PLC")

	if afterFirst != before+1 {
		t.Errorf("disconnect events for gone_PLC: %d → %d, want exactly one more", before, afterFirst)
	}
	if afterSecond != afterFirst {
		t.Errorf("a second poll with the PLC still absent emitted another disconnect (%d → %d)", afterFirst, afterSecond)
	}
}

// TestSSEResurrectedPLCNeverHasEmptyStatus: an SSE event for an evicted PLC
// lazily re-inserts it, and the entry carries a status, not "": a blank one
// renders as neither connected nor disconnected in PLCStatuses() and GET
// /api/plcs. The tag-change and health handlers assign no Status, so the
// constructor's default (newManagedPLC) is what holds this.
func TestSSEResurrectedPLCNeverHasEmptyStatus(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	mgr := newTestManager(nil, cfg, &mockEmitter{}, nil)
	client := &mockWarlinkClient{plcs: []WarlinkPLC{{Name: "gone_PLC", Status: "Connected"}}}
	mgr.wl = client

	mgr.warlinkPollTick()
	client.plcs = nil
	mgr.warlinkPollTick()
	if mgr.GetPLC("gone_PLC") != nil {
		t.Fatal("precondition: PLC should have been evicted")
	}

	// A value-change event for the evicted PLC re-inserts it. This handler never
	// assigns Status.
	mgr.handleSSEValueChange(`{"plc":"gone_PLC","tag":"gone_PLC.SomeTag","type":"DINT","value":1}`)

	mp := mgr.GetPLC("gone_PLC")
	if mp == nil {
		t.Fatal("tag-change did not re-insert the PLC; adjust the test, not the guard")
	}
	if got := mgr.PLCStatuses()["gone_PLC"]; got == "" {
		t.Error("resurrected PLC has an EMPTY status — renders as a blank cell in /api/plcs")
	}
	if mgr.IsConnected("gone_PLC") {
		t.Error("a resurrected PLC must not read as connected until a status event says so")
	}
}

// countEvents counts exact matches in mockEmitter's recorded event log.
func countEvents(e *mockEmitter, want string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev == want {
			n++
		}
	}
	return n
}
