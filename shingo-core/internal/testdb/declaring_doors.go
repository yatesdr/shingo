package testdb

import (
	"testing"
	"time"

	"shingocore/store"
	"shingocore/store/plantclaims"
)

// OnTheLog makes station the one station claiming node, publishing it as a
// position of a process of its own (plantclaims.ClaimingStationsSQL reads
// positions), and puts its log at era 1 with row applied applied, as a page
// apply records it: a count made at Core of a cart there anchors at station.
func OnTheLog(t testing.TB, db *store.DB, station, node string, applied int64) {
	t.Helper()
	process := "LOG-" + node
	if _, err := db.ReplacePlantClaimsFromStation(process, station,
		[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}},
		nil, []string{node}, 0); err != nil {
		t.Fatalf("%s publishes %s: %v", station, node, err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin %s's page: %v", station, err)
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	a, err := store.LockStationForApplyTx(tx, station)
	if err != nil {
		t.Fatalf("lock %s's applied row: %v", station, err)
	}
	a.Era, a.Applied = 1, applied
	if err := store.SetStationAppliedTx(tx, a); err != nil {
		t.Fatalf("record %s's page: %v", station, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit %s's page: %v", station, err)
	}
}

// DeclaresAfterTheStation runs door, which declares a count of cart at Core,
// while a page apply holds the applied row of station, the one claiming
// cart's node (store.LockStationForApplyTx). It fails unless door waits on
// that row holding no lock on cart (another transaction takes the cart's row
// NOWAIT): station rows before bins, the order a counted page keeps
// (audit.LockAnchorsTx). It returns door's own error once the page ends.
func DeclaresAfterTheStation(t *testing.T, db *store.DB, station string, cart int64, what string, door func() error) error {
	t.Helper()
	page, err := db.Begin()
	if err != nil {
		t.Fatalf("begin the page: %v", err)
	}
	defer page.Rollback() //nolint:errcheck // rolled back below; this is the error close
	var pid int
	if err := page.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("the page's backend: %v", err)
	}
	if _, err := store.LockStationForApplyTx(page, station); err != nil {
		t.Fatalf("the page locks %s's applied row: %v", station, err)
	}
	done := make(chan error, 1)
	go func() { done <- door() }()
	deadline := time.Now().Add(5 * time.Second)
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`,
			pid).Scan(&waiting); err != nil {
			t.Fatalf("who waits on the page: %v", err)
		}
		if waiting == 0 && time.Now().After(deadline) {
			_ = page.Rollback()
			t.Fatalf("%s never waited on %s's applied row (it returned %v)", what, station, <-done)
		}
	}
	probe, err := db.Begin()
	if err != nil {
		t.Fatalf("begin the probe: %v", err)
	}
	_, held := probe.Exec(`SELECT 1 FROM bins WHERE id = $1 FOR UPDATE NOWAIT`, cart)
	_ = probe.Rollback()
	if err := page.Rollback(); err != nil {
		t.Fatalf("end the page: %v", err)
	}
	doorErr := <-done
	if held != nil {
		t.Errorf("%s holds cart %d's row while it waits for %s's applied row (%v): a page counting the "+
			"cart, holding that row, then waits on it, and the two deadlock", what, cart, station, held)
	}
	return doorErr
}
