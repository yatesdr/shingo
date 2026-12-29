package store

import (
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

// TestPurge_TheRowsAfterItUseThePagesItFreed: a purge of the station's log leaves the
// file as large as it was, and as many rows written after it fit in the pages it
// freed. So the file does not grow with each purge, and nothing has to rebuild it.
func TestPurge_TheRowsAfterItUseThePagesItFreed(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "purge.db"))
	testutil.MustNoErr(t, err, "open")
	t.Cleanup(func() { db.Close() })
	const rows = 5000
	size := func(from int) (pages int) {
		_, err := db.Exec(`WITH RECURSIVE n(id) AS (SELECT ? UNION ALL SELECT id + 1 FROM n WHERE id < ?)
			INSERT INTO station_log (era, id, kind, body) SELECT 1, id, 'reading', json_object('value', id) FROM n`, from, from+rows-1)
		testutil.MustNoErr(t, err, "a run of rows")
		testutil.MustNoErr(t, db.QueryRow(`PRAGMA page_count`).Scan(&pages), "page_count")
		return pages
	}
	empty := size(1_000_000)
	first := size(1_010_000)
	for pass := 1; pass <= 3; pass++ {
		_, err := db.Exec(`DELETE FROM station_log WHERE era = 1`)
		testutil.MustNoErr(t, err, "the purge")
		size(1_020_000 + 20_000*pass)
		if after := size(1_030_000 + 20_000*pass); after > first+first/50 {
			t.Fatalf("after purge %d and as many rows again the file is %d pages, was %d (one run of rows is %d)", pass, after, first, first-empty)
		}
	}
}
