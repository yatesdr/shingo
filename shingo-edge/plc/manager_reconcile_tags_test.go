package plc

import (
	"testing"

	"shingoedge/config"
)

// TestReconcilePLC_FetchedTagsReachValues: a connected PLC whose fetch returns
// tags ends the poll with those tags readable. Status is not the assertion:
// the status path never broke, and the connection tests passed with and
// without the bug; mp.Values is what moved.
//
// Scar: extracting reconcilePLC turned the fetch's `tags, err =` into
// `tags, err :=`, declaring a second tags in the if-block, so applyTags got
// nil. Every PLC read Connected with zero tags and every reporting point
// failed "tag X not found on Y": nothing counted, while the PLC page stayed
// green.
func TestReconcilePLC_FetchedTagsReachValues(t *testing.T) {
	t.Parallel()
	mgr := newTestManager(nil, config.Defaults(), &mockEmitter{}, nil)
	mgr.wl = &mockWarlinkClient{
		plcs: []WarlinkPLC{{Name: "PRESS-1", Status: "Connected"}},
		tags: map[string]map[string]WarlinkTag{
			"PRESS-1": {
				"PRESS-1.PRESS-1_COUNTER": {
					PLC:   "PRESS-1",
					Name:  "PRESS-1.PRESS-1_COUNTER",
					Type:  "DINT",
					Value: 42,
				},
			},
		},
	}

	mgr.warlinkPollTick()

	if !mgr.IsConnected("PRESS-1") {
		t.Fatal("PRESS-1 should be connected — the fixture reports Connected with a clean tag")
	}

	// The value, through the same door a reporting point uses.
	v, err := mgr.ReadTag("PRESS-1", "PRESS-1_COUNTER")
	if err != nil {
		t.Fatalf("reading a tag the poll just fetched failed: %v\n"+
			"A connected PLC with zero values is the shadowed-tags shape: the fetch result "+
			"was discarded and applyTags emptied mp.Values, so every reporting point goes "+
			"silent while the PLC page still shows green.", err)
	}
	if v == nil {
		t.Fatal("tag read returned a nil value for a tag the fixture gave a value")
	}

	mp := mgr.GetPLC("PRESS-1")
	if mp == nil {
		t.Fatal("no managed PLC for PRESS-1 after a poll")
	}
	mp.mu.RLock()
	n := len(mp.Values)
	mp.mu.RUnlock()
	if n == 0 {
		t.Fatal("mp.Values is empty after a poll that fetched one tag")
	}
}

// TestReconcilePLC_ConnectionLevelTagErrorStillSkipsApplyTags is the other half
// of the restored semantics, and the half a naive "just return the tags"
// refactor breaks next.
//
// A connection-level tag error leaves tags POPULATED — connectionErrorFromTags
// reads them to make its decision — but flips effectiveStatus to Disconnected,
// and it is effectiveStatus, not the tags, that decides whether applyTags runs.
// So the poll must end with the values CLEARED even though a non-empty map was
// fetched. Anything that keys applyTags off "did we get tags" instead would
// publish the values of a PLC that is not talking.
func TestReconcilePLC_ConnectionLevelTagErrorStillSkipsApplyTags(t *testing.T) {
	t.Parallel()
	mgr := newTestManager(nil, config.Defaults(), &mockEmitter{}, nil)
	mgr.wl = &mockWarlinkClient{
		plcs: []WarlinkPLC{{Name: "PRESS-2", Status: "Connected"}},
		tags: map[string]map[string]WarlinkTag{
			"PRESS-2": {
				"PRESS-2.PRESS-2_COUNTER": {
					PLC:   "PRESS-2",
					Name:  "PRESS-2.PRESS-2_COUNTER",
					Type:  "DINT",
					Value: 7,
					Error: "ReadMultiple: SendUnitDataTransaction: not connected",
				},
			},
		},
	}

	mgr.warlinkPollTick()

	if mgr.IsConnected("PRESS-2") {
		t.Fatal("a connection-level error on every tag must read as disconnected")
	}
	mp := mgr.GetPLC("PRESS-2")
	if mp == nil {
		t.Fatal("no managed PLC for PRESS-2 after a poll")
	}
	mp.mu.RLock()
	n := len(mp.Values)
	mp.mu.RUnlock()
	if n != 0 {
		t.Fatalf("values = %d, want 0: the fetch returned a non-empty map, but effectiveStatus "+
			"is Disconnected and that is what gates applyTags", n)
	}
}
