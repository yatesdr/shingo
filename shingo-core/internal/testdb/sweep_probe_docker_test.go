//go:build docker

package testdb

import "testing"

// TestSweepProbe_RunsOnAMigratedDatabase: the end-of-test sweep probe runs on a
// freshly migrated database. When it does not (a column it names was dropped),
// every sweep returns before it asks anything, after every test, and nothing
// says so.
//
// Scar: orders.bin_id was dropped from the schema while the probe kept reading
// it, and no sweep ran after any test until the probe let it go.
func TestSweepProbe_RunsOnAMigratedDatabase(t *testing.T) {
	db := Open(t)
	if _, err := db.DB.Exec(sweepProbeSQL); err != nil {
		t.Fatalf("the sweep probe fails on a migrated database, so no end-of-test sweep runs: %v", err)
	}
}
