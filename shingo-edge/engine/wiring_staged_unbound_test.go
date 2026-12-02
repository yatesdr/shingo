package engine

import (
	"testing"

	"shingo/protocol/testutil"
)

// TestStagedUnbound_TicksWithNoBinEverBoundAreLogged pins the steady state a bin
// physically delivered to a consuming lineside node leaves when its order never
// reached delivered (stuck at staged, or the delivered gate declined to bind):
// no active bin, consume ticks logged in the ledger and not charged, and no
// BinUOPDelta carrying the new bin's id, so Core's uop_remaining for it holds
// its delivered snapshot while the line drains. It is a characterization
// anchor: a change that silently binds a staged bin, papering over the
// producer, trips it.
//
// Scar: on a plant line the tile read the truth (46) while Core's bin, and the
// on-hand sum the replenishment monitor trusts, held the stale delivered value.
func TestStagedUnbound_TicksWithNoBinEverBoundAreLogged(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "STAGED-UNBOUND",
		PayloadCode: "PART-SNF3",
		UOPCapacity: 150,
		InitialUOP:  0,
	})

	// The new carrier (CARRIER-0024 analog, bin id 24) is delivered physically
	// but its order is stuck at `staged` — the OrderDelivered event never fires,
	// so handleNodeOrderDelivered never binds. Model that durable runtime state
	// directly: an empty slot (no active bin). seedConsumeNode defaults a bin at
	// the slot, so clear it.
	const newBinID int64 = 24
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil),
		"clear active bin (delivered-but-staged: nothing bound)")

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	sink := &fakeDeltaSink{}
	eng.SetInventoryDeltaSink(sink)

	tick := func(d int) {
		eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
			ProcessID: processID, StyleID: styleID, Delta: int64(d),
		}})
	}

	// The line runs: consume ticks keep arriving at the node (46 units drawn,
	// mirroring the incident's tile falling to 46).
	tick(20)
	tick(20)
	tick(6)

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")

	// 1) active_bin_id never points at the new bin — nothing bound it.
	if rt.ActiveBinID != nil {
		t.Fatalf("ActiveBinID = %v, want nil — a staged-but-unbound delivery must NOT bind (that IS the bug); got a binding",
			rt.ActiveBinID)
	}

	// 2) the ticks are logged in the ledger, not charged.
	if s := readSeat55(t, eng, processID, nodeID); rt.PendingUOPDelta != 0 || s.logged != 46 {
		t.Errorf("hold %d, logged %d; want no hold and 46 logged (every consume tick while the slot is unbound)",
			rt.PendingUOPDelta, s.logged)
	}

	// 3) the cache never moved — held ticks must not touch remaining while unbound.
	if rt.RemainingUOPCached != 0 {
		t.Errorf("RemainingUOPCached = %d, want 0 (held ticks do not decrement an unbound slot)",
			rt.RemainingUOPCached)
	}

	// 4) NOT ONE BinUOPDelta ever carried the new bin's ID (nor any other) — so
	//    Core's bins.uop_remaining for CARRIER-0024 can never move. binAtNode
	//    returns bin id 0 for an unbound slot, which the mutator skips.
	for _, bc := range sink.binCalls {
		if bc.BinID == newBinID {
			t.Fatalf("a BinUOPDelta carried the new bin id %d (%+v) — the repro expects ZERO; the stream is detached",
				newBinID, bc)
		}
	}
	if len(sink.binCalls) != 0 {
		t.Errorf("binCalls = %d, want 0 (unbound slot → no bin delta emitted): %+v",
			len(sink.binCalls), sink.binCalls)
	}
}
