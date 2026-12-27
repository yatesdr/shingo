package store

import (
	"os"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

// TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt exercises both
// arms of the threshold on a real file, and pins the one property that
// makes the whole purge worth running on a Pi: with auto_vacuum NONE, a
// DELETE alone does not give the disk back. With a line running the file is left
// as it is.
//
// MUTATION: VacuumIfFragmented returning (false, nil) fails "vacuum did not
// run"; vacuuming whatever the threshold fails "vacuum ran on an unfragmented
// file".
func TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "vac.db")
	db, err := Open(dbPath)
	testutil.MustNoErr(t, err, "open")
	t.Cleanup(func() { db.Close() })

	// auto_vacuum must be NONE for any of this to be the real behaviour.
	var autoVacuum int
	testutil.MustNoErr(t, db.QueryRow("PRAGMA auto_vacuum").Scan(&autoVacuum), "auto_vacuum")
	if autoVacuum != 0 {
		t.Fatalf("auto_vacuum = %d, want 0 (NONE) — the purge would not need a VACUUM at all", autoVacuum)
	}

	lines := func(stopped bool) func() (bool, error) { return func() (bool, error) { return stopped, nil } }

	// A freshly migrated database is not fragmented.
	if ran, err := db.VacuumIfFragmented(VacuumFreeFraction, lines(true)); err != nil || ran {
		t.Fatalf("vacuum ran on an unfragmented file: ran=%v err=%v", ran, err)
	}

	// The station log's rows, as a day's readings fill it, then deleted as
	// its purge deletes them (logship.Shipper.Purge).
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	for i := 1; i <= 20000; i++ {
		if _, err := tx.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (1, ?, 'reading', json_object('value', ?))`,
			i, i); err != nil {
			tx.Rollback()
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	testutil.MustNoErr(t, tx.Commit(), "commit")
	testutil.MustNoErr(t, db.CheckpointWAL(), "checkpoint")
	grown := fileSize(t, dbPath)

	if _, err := db.Exec(`DELETE FROM station_log WHERE era = 1`); err != nil {
		t.Fatalf("purge: %v", err)
	}
	testutil.MustNoErr(t, db.CheckpointWAL(), "checkpoint after purge")

	// The delete alone leaves the file the size it grew to.
	if afterDelete := fileSize(t, dbPath); afterDelete < grown {
		t.Errorf("file shrank from %d to %d on DELETE alone — auto_vacuum is not NONE after all", grown, afterDelete)
	}

	// Nor does the rebuild run while a line does: it holds the one connection.
	if ran, err := db.VacuumIfFragmented(VacuumFreeFraction, lines(false)); err != nil || ran {
		t.Errorf("the database was rebuilt with a line running: ran=%v err=%v", ran, err)
	}

	ran, err := db.VacuumIfFragmented(VacuumFreeFraction, lines(true))
	testutil.MustNoErr(t, err, "vacuum")
	if !ran {
		t.Fatalf("vacuum did not run after purging %d rows", 20000)
	}
	if afterVacuum := fileSize(t, dbPath); afterVacuum >= grown {
		t.Errorf("file is %d bytes after VACUUM, was %d before the purge", afterVacuum, grown)
	}

	// And it stops firing: the rebuilt file has no freelist to reclaim.
	if ran, err := db.VacuumIfFragmented(VacuumFreeFraction, lines(true)); err != nil || ran {
		t.Errorf("vacuum ran a second time: ran=%v err=%v — the threshold is meant to be self-limiting", ran, err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Size()
}
