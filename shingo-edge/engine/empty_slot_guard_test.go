package engine

import (
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/orders"
	ordertestutil "shingoedge/orders/testutil"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/uop"
)

// empty_slot_guard_test.go — what the empty-slot guard costs. The slot
// remembers the bin it last held and that bin's stamp, written by the same
// statement that empties it, and the empty-slot bind is refused in the same
// statement that would have bound. So neither path gains a statement.

// newCountingCoverageEngine is newCoverageEngine on a store that counts every
// statement it sends.
func newCountingCoverageEngine(t *testing.T) (*Engine, *store.QueryCounter) {
	t.Helper()
	db, counter, err := store.OpenCounting(filepath.Join(t.TempDir(), "engine-count.db"))
	testutil.MustNoErr(t, err, "open counting store")
	t.Cleanup(func() { db.Close() })
	cfg := &config.Config{}
	eng := &Engine{
		cfg:      cfg,
		db:       db,
		Events:   NewEventBus(),
		stopChan: make(chan struct{}),
		logFn:    func(string, ...any) {},
		debugFn:  func(string, ...any) {},
	}
	bridgeCore(t, eng, "")
	eng.reconciliation = newReconciliationService(eng.db)
	eng.coreSync = newCoreSyncService(eng)
	eng.orderMgr = orders.NewManager(db, ordertestutil.NoOpOrderEmitter{}, cfg.StationID())
	eng.stationService = service.NewStationService(db)
	eng.changeoverService = service.NewChangeoverService(db)
	// Production wires the UOP mutator as the inventory sink (main.go);
	// the Released clear routes through it.
	eng.SetInventoryDeltaSink(uop.New(db, "stn-test", db, db))
	return eng, counter
}

// TestEmptySlotGuard_CostsNoStatement pins the statements on both halves of
// the guard: emptying a slot through a Released adjustment, and a correction
// arriving at the emptied slot. Released = 6: node lookup, runtime read, and
// the carrier-left verb's four writes, pointer and count in one statement
// (uop.LeaveSeat, which also remembers the departed bin), its leave row with the
// seat's closed cart (stationlog.AppendSeat, two), then the identity through the lineside doorway (Engine.carrierLeft). Late correction
// = 3 (node lookup, runtime read, the bind write): the guard's refusal
// predicate rides the bind statement, not a read before it.
func TestEmptySlotGuard_CostsNoStatement(t *testing.T) {
	t.Parallel()
	eng, counter := newCountingCoverageEngine(t)
	const binX = int64(7201)
	boundNodeFixture(t, eng, "EPOCH-COST", binX, 4)
	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: binX, CoreNodeName: "EPOCH-COST", Epoch: 5})

	counter.Reset()
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: binX, CoreNodeName: "EPOCH-COST", Released: true, Epoch: 5, Actor: "admin-under-test",
	})
	if got := counter.Count(); got != 6 {
		t.Errorf("Released adjustment issued %d statements, want 6 — remembering the departed "+
			"bin must ride the statement that clears the pointer, and the identity is one doorway write", got)
	}

	counter.Reset()
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: binX, CoreNodeName: "EPOCH-COST", NewRemaining: 11, Epoch: 4, Actor: "admin-under-test",
	})
	if got := counter.Count(); got != 3 {
		t.Errorf("late correction at the empty slot issued %d statements, want 3 — the refusal "+
			"must ride the bind statement, not a read before it", got)
	}
}
