//go:build docker

package engine

import (
	"fmt"
	"testing"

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
// The lock's life through the doors is www's (bin_hold_doors_test.go); its
// effect on sourcing is dispatch's.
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
	eng.unlockExpiredHolds()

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
