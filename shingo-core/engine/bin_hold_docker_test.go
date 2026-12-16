//go:build docker

package engine

import (
	"fmt"
	"testing"

	"shingo/protocol/eventbus"
	"shingo/protocol/testutil"

	"shingocore/config"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/bins"
)

// bin_hold_docker_test.go — the dwell timer through the engine's own loop
// body, not the store functions it reads: a held cart whose dwell has passed
// is unlocked by unlockExpiredHolds (binHoldLoop's work), a cart inside its
// dwell stays held, and a person's lock is never touched however old it gets.
// Only the unlock is announced: one unlocked event, for the expired cart. The
// lock's life through the doors is www's (bin_hold_doors_test.go); its effect
// on sourcing is dispatch's.
func TestBinHoldTimer_TheDwellUnlocksAndThePersonStays(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)

	// A produce loader with the hold on, its home at the window, dwell one
	// minute - through the loader service, as the save door does.
	svc := service.NewLoaderService(db, nil)
	id, err := svc.CreateLoader(service.LoaderCreate{Name: "HOLD-TIMER", Role: "produce"})
	testutil.MustNoErr(t, err, "create loader")
	testutil.MustNoErr(t, svc.SetHome(id, sd.StorageNode.ID, sd.Payload.Code, "", 0, service.ThresholdBy{}), "set home")
	testutil.MustNoErr(t, svc.Update(service.LoaderUpdate{
		ID: id, Name: "HOLD-TIMER", HoldLoaded: true, DwellMinutes: 1,
	}), "hold on")

	// Three carts at the window: past its dwell, inside it, and one a
	// person locked by hand (also past any dwell).
	cart := func(label string) *bins.Bin {
		return testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, label)
	}
	expired := cart("BIN-HOLD-EXPIRED")
	fresh := cart("BIN-HOLD-FRESH")
	persons := cart("BIN-HOLD-PERSONS")
	testutil.MustNoErr(t, bins.LockForHold(db.DB, expired.ID), "hold expired")
	testutil.MustNoErr(t, bins.LockForHold(db.DB, fresh.ID), "hold fresh")
	testutil.MustNoErr(t, db.LockBin(persons.ID, "stephen"), "person lock")
	if _, err := db.DB.Exec(`UPDATE bins SET locked_at = NOW() - interval '5 minutes'
		WHERE id IN ($1, $2)`, expired.ID, persons.ID); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	eng := New(Config{
		AppConfig: config.Defaults(),
		DB:        db,
		Fleet:     simulator.New(),
		MsgClient: nil,
		LogFunc:   func(string, ...any) {},
	})
	var unlocked []BinUpdatedEvent
	eventbus.SubscribeTyped(eng.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
		unlocked = append(unlocked, evt.Payload)
	}, EventBinUpdated)
	eng.unlockExpiredHolds()
	if len(unlocked) != 1 || unlocked[0].BinID != expired.ID || unlocked[0].Action != BinActionUnlocked ||
		unlocked[0].NodeID != sd.StorageNode.ID {
		t.Errorf("bin events = %+v, want one unlocked for bin %d at node %d: the scanner and the bins feed must hear the timer",
			unlocked, expired.ID, sd.StorageNode.ID)
	}

	lockState := func(binID int64) (bool, string) {
		var locked bool
		var by string
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT locked, COALESCE(locked_by,'') FROM bins WHERE id=$1`, binID).
			Scan(&locked, &by), fmt.Sprintf("read bin %d's lock", binID))
		return locked, by
	}
	if locked, _ := lockState(expired.ID); locked {
		t.Error("a hold past its dwell is still locked; the timer must release it")
	}
	if locked, by := lockState(fresh.ID); !locked || by != "hold" {
		t.Errorf("a hold inside its dwell: locked=%v by %q, want held", locked, by)
	}
	if locked, by := lockState(persons.ID); !locked || by != "stephen" {
		t.Errorf("a person's lock: locked=%v by %q, want untouched", locked, by)
	}
}

// TestBinHoldTimer_AStrandedHoldTakesTheDefaultDwell pins the dwell of a held
// cart with no loader home under it: the default (loaders.DefaultDwellMinutes),
// so a hold whose cart was moved off its window by hand, or whose loader was
// deleted, still ends without a person. While its loader stands, a cart at
// the window keeps the loader's own dwell.
func TestBinHoldTimer_AStrandedHoldTakesTheDefaultDwell(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)

	svc := service.NewLoaderService(db, nil)
	id, err := svc.CreateLoader(service.LoaderCreate{Name: "HOLD-STRAND", Role: "produce"})
	testutil.MustNoErr(t, err, "create loader")
	testutil.MustNoErr(t, svc.SetHome(id, sd.StorageNode.ID, sd.Payload.Code, "", 0, service.ThresholdBy{}), "set home")
	testutil.MustNoErr(t, svc.Update(service.LoaderUpdate{
		ID: id, Name: "HOLD-STRAND", HoldLoaded: true, DwellMinutes: 30,
	}), "hold on, dwell 30")

	// Each cart is held at the window, then set where it stands and how long
	// it has been held: two moved by hand to the line, where no home stands
	// (10 minutes, past the default; 3, inside it), and one still at the
	// window 6 minutes (inside its loader's 30, past the default).
	held := func(label string, nodeID int64, minutes int) *bins.Bin {
		b := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, label)
		testutil.MustNoErr(t, bins.LockForHold(db.DB, b.ID), "hold "+label)
		_, err := db.DB.Exec(`UPDATE bins SET node_id = $2, locked_at = NOW() - make_interval(mins => $3::int)
			WHERE id = $1`, b.ID, nodeID, minutes)
		testutil.MustNoErr(t, err, "move and backdate "+label)
		return b
	}
	movedOld := held("BIN-STRAND-OLD", sd.LineNode.ID, 10)
	movedNew := held("BIN-STRAND-NEW", sd.LineNode.ID, 3)
	atWindow := held("BIN-STRAND-WINDOW", sd.StorageNode.ID, 6)

	eng := New(Config{
		AppConfig: config.Defaults(),
		DB:        db,
		Fleet:     simulator.New(),
		MsgClient: nil,
		LogFunc:   func(string, ...any) {},
	})
	var unlocked []int64
	eventbus.SubscribeTyped(eng.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
		if evt.Payload.Action == BinActionUnlocked {
			unlocked = append(unlocked, evt.Payload.BinID)
		}
	}, EventBinUpdated)
	held1 := func(when string, b *bins.Bin, want bool) {
		t.Helper()
		var locked bool
		var by string
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT locked, COALESCE(locked_by,'') FROM bins WHERE id=$1`, b.ID).
			Scan(&locked, &by), "read "+b.Label+"'s lock")
		if got := locked && by == "hold"; got != want {
			t.Errorf("%s: %s held=%v (locked=%v by %q), want held=%v", when, b.Label, got, locked, by, want)
		}
	}

	eng.unlockExpiredHolds()
	held1("moved off its window", movedOld, false)
	held1("moved off its window", movedNew, true)
	held1("its loader standing", atWindow, true)

	testutil.MustNoErr(t, svc.Delete(id), "delete the loader")
	eng.unlockExpiredHolds()
	held1("its loader deleted", atWindow, false)
	held1("its loader deleted", movedNew, true)
	if fmt.Sprint(unlocked) != fmt.Sprint([]int64{movedOld.ID, atWindow.ID}) {
		t.Errorf("unlocked events for bins %v, want %v: each stranded unlock is announced once", unlocked,
			[]int64{movedOld.ID, atWindow.ID})
	}
}
