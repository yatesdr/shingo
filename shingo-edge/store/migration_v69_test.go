package store

import (
	"path/filepath"
	"testing"

	"shingoedge/store/stationlog"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

const v69Table = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'station_log'`

// TestV69_TheLogStartsEmptyAndGoesWithItsDownStep pins v69: a born database
// holds station_log with no row; `migrate down 69` takes the table and its
// rows away and leaves v68; this build's start puts it back, empty.
func TestV69_TheLogStartsEmptyAndGoesWithItsDownStep(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v69.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log`); n != 0 {
		t.Errorf("a born database holds %d log rows, want none", n)
	}
	_, err = stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m1"})
	db.Close()
	testutil.MustNoErr(t, err, "append a start row")
	for v := latestVersion(); v > 69; v-- { // the versions above v69, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down")
	}
	testutil.MustNoErr(t, MigrateDown(path, 69), "migrate down 69")
	if got := v62Count(t, path, v62Head); got != 68 {
		t.Errorf("head v%d after down 69, want v68", got)
	}
	if n := v62Count(t, path, v69Table); n != 0 {
		t.Errorf("station_log is still there after down 69")
	}
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 69")
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log`); n != 0 {
		t.Errorf("the log holds %d rows after the start, want none", n)
	}
}
