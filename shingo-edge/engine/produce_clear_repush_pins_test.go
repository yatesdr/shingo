package engine

import (
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// produce_clear_repush_pins_test.go — CLEAR at a produce (loader) window
// re-pushes only the loader that owns the window (rePushOwnLoader): one
// empties ask to Core, and nothing staged at another loader.
//
// Two Core-owned, operator-staged produce loaders: A (window WA, the one being
// cleared) and B (window WB, free, nothing in flight).
//
// Scar: CLEAR walked EVERY operator-staged produce loader with a read each, and
// staged an empty at any of them that had a free window — including a loader
// whose window this tap did not free.
func TestProduceClear_RePushesOnlyItsOwnLoader(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	asks := answerLoaderAsks(t, eng)
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)

	const wa, wb = "PCR-WA", "PCR-WB"
	seedCoreLoader(t, eng,
		sharedLoaderInfo(wa, "produce", "operator", "PART-PC", 0, 0),
		sharedLoaderInfo(wb, "produce", "operator", "PART-PC", 0, 0))
	procID, err := db.CreateProcess("PCR-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	node := func(core string, seq int) int64 {
		id, nerr := db.CreateProcessNode(processes.NodeInput{
			ProcessID: procID, CoreNodeName: core, Code: core, Name: core, Sequence: seq, Enabled: true,
		})
		testutil.MustNoErr(t, nerr, "create node "+core)
		_, nerr = db.EnsureProcessNodeRuntime(id)
		testutil.MustNoErr(t, nerr, "runtime "+core)
		return id
	}
	waID := node(wa, 1)
	node(wb, 2)
	core.set(wa, true, "PART-PC") // the carrier being cleared stays on WA
	core.set(wb, false, "")

	before := asks.asks.Load()
	testutil.MustNoErr(t, eng.ClearBin(waID, drawn(eng, waID), "", false, nil), "ClearBin at a produce window")
	awaitAsks(t, eng)
	if n := scActiveEmptiesTo(t, db, wb); n != 0 {
		t.Errorf("empties staged at the OTHER loader's window %s = %d, want 0", wb, n)
	}
	if n := scActiveEmptiesTo(t, db, wa); n != 0 {
		t.Errorf("empties staged at %s = %d, want 0 (its carrier is still resident)", wa, n)
	}
	if n := asks.asks.Load() - before; n != 1 {
		t.Errorf("empties asks during the produce CLEAR = %d, want 1 (the own loader)", n)
	}
	if ask := asks.lastAsk(); ask.LoaderKey != "loader:"+wa {
		t.Errorf("the CLEAR asked for empties at %q, want the own loader loader:%s", ask.LoaderKey, wa)
	}
}
