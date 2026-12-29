//go:build sim

package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/store"
)

// TestSimBackup_TheEdgesOwnRestorePutsTheNamedBackupBack pins the sim's Edge
// backup rig on the Edge's own backup and restore: a backup taken under a name
// into the sim's directory (SimBackupNow) stays beside a later one, as a run's
// prune would not leave it; staged as the Configuration page stages a backup
// (StageRestore) and applied as a boot applies one (ApplyPendingRestore), it
// puts the database back as it was when taken.
func TestSimBackup_TheEdgesOwnRestorePutsTheNamedBackupBack(t *testing.T) {
	const uid = "stn-5151515151515151"
	dir := t.TempDir()
	dbPath := filepath.ToSlash(filepath.Join(dir, "shingoedge.db"))
	configPath := filepath.Join(dir, "shingoedge.yaml")
	testutil.MustNoErr(t, os.WriteFile(configPath, []byte("station_uid: "+uid+"\ndatabase_path: "+dbPath+"\n"), 0o644), "write config")
	cfg, err := config.Load(configPath)
	testutil.MustNoErr(t, err, "load config")
	db, err := store.Open(dbPath)
	testutil.MustNoErr(t, err, "open the Edge's database")
	shift := func(name string, number int) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO shifts (name, shift_number, start_time, end_time) VALUES (?, ?, '06:00', '14:00')`, name, number)
		testutil.MustNoErr(t, err, "shift "+name)
	}
	logs := &logBuffer{}
	svc := NewService(db, cfg, configPath, "test", logs.write)
	svc.UseDirStorage(filepath.Join(dir, "sim-backups"))
	ctx := context.Background()

	shift("BEFORE", 1)
	key, err := svc.SimBackupNow(ctx, "quiet")
	testutil.MustNoErr(t, err, "the named backup")
	if want := uid + "/sim/quiet.tar.gz"; key != want || key != svc.SimBackupKey("quiet") {
		t.Fatalf("backup kept as %q; want %q", key, want)
	}
	shift("AFTER", 2)
	_, err = svc.SimBackupNow(ctx, "later")
	testutil.MustNoErr(t, err, "the later backup")
	listed, err := svc.ListBackups(ctx)
	testutil.MustNoErr(t, err, "list")
	var keys []string
	for _, b := range listed {
		keys = append(keys, b.Key)
	}
	if got := strings.Join(keys, ","); !strings.Contains(got, uid+"/sim/quiet.tar.gz") || !strings.Contains(got, uid+"/sim/later.tar.gz") {
		t.Fatalf("listed %s; want both named backups", got)
	}

	testutil.MustNoErr(t, svc.StageRestore(ctx, key), "stage the named backup")
	marker, err := PendingRestore(configPath)
	if err != nil || marker == nil || marker.Key != key {
		t.Fatalf("staged restore %+v, err %v; want one for %s", marker, err, key)
	}
	testutil.MustNoErr(t, db.Close(), "close the database, as a stopping Edge does")
	testutil.MustNoErr(t, ApplyPendingRestore(configPath, logs.write), "apply at boot")
	if got := shiftNames(t, dbPath); !strings.Contains(got, "BEFORE") || strings.Contains(got, "AFTER") {
		t.Fatalf("shifts after the restore: %q; want BEFORE and not AFTER", got)
	}
	if !strings.Contains(logs.String(), "backup: staged restore applied successfully") {
		t.Fatalf("the boot's restore logged %q", logs.String())
	}
	if _, err := (dirStorage{root: dir}).Get(ctx, "../escape.tar.gz"); err == nil {
		t.Fatal("a key outside the backup directory was read")
	}
}
