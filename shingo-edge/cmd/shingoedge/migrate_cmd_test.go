package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/backup"
	"shingoedge/internal/testdb"
	"shingoedge/store"
)

// buildVersion is the version this build brings a database to.
func buildVersion(t *testing.T) int {
	t.Helper()
	_, head, err := store.CheckDatabase(testdb.Path(t))
	testutil.MustNoErr(t, err, "this build's version")
	return head
}

// TestMigrateCheck_ExitsAndSays is the installer's contract: 0 and the two
// versions, 1 for a refusal, 2 for what cannot be read; no byte changed.
// install-edge.sh reads the exit and prints the sentence.
func TestMigrateCheck_ExitsAndSays(t *testing.T) {
	t.Parallel()
	head := buildVersion(t)
	for _, c := range []struct {
		name, plant string
		noConfig    bool
		staged      bool
		code        int
		out, errOut string
	}{
		{name: "at this build", code: 0, out: fmt.Sprintf("database v%d -> v%d", head, head)},
		{name: "at v59", plant: `DELETE FROM schema_migrations WHERE version >= 60`, code: 0, out: fmt.Sprintf("database v59 -> v%d", head)},
		{name: "a hole", plant: `DELETE FROM schema_migrations WHERE version = 30`, code: 1, errOut: "start it once"},
		{name: "a table gone at this build", plant: `DROP TABLE shifts`, code: 1, errOut: "table shifts"},
		{name: "no config", noConfig: true, code: 2, errOut: "is not there"},
		{name: "a staged restore that cannot be read", staged: true, code: 2, errOut: "staged restore"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := testdb.Path(t)
			if c.plant != "" {
				db, err := store.OpenMigrated(path)
				testutil.MustNoErr(t, err, "open")
				_, err = db.Exec(c.plant)
				testutil.MustNoErr(t, err, c.plant)
				testutil.MustNoErr(t, db.Close(), "close")
			}
			cfg := filepath.Join(t.TempDir(), "shingoedge.yaml")
			if !c.noConfig {
				testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(path)+"\n"), 0o600), "config")
			}
			if c.staged {
				testutil.MustNoErr(t, backup.StageRestoreArchive(cfg, "key", strings.NewReader("not an archive"), ""), "stage")
			}
			before, err := os.ReadFile(path)
			testutil.MustNoErr(t, err, "read")

			var out, errOut bytes.Buffer
			if code := runMigrate([]string{"-config", cfg, "check"}, &out, &errOut); code != c.code {
				t.Errorf("exit %d, want %d (%s)", code, c.code, errOut.String())
			}
			if !strings.Contains(out.String(), c.out) || !strings.Contains(errOut.String(), c.errOut) {
				t.Errorf("said %q and %q, want %q and %q", out.String(), errOut.String(), c.out, c.errOut)
			}
			after, err := os.ReadFile(path)
			testutil.MustNoErr(t, err, "read after")
			if !bytes.Equal(before, after) {
				t.Error("migrate check changed the database")
			}
		})
	}
}

// TestMigrateCheck_BesideARunningEdge: the installer asks while the service
// still runs, so from another process than the one holding the WAL. The check
// answers from what is committed, the -wal included, and changes no byte of
// the database, its -wal or its -shm.
func TestMigrateCheck_BesideARunningEdge(t *testing.T) {
	const childConfig = "EDGE_TEST_MIGRATE_CHECK_CONFIG"
	if cfg := os.Getenv(childConfig); cfg != "" {
		os.Exit(runMigrate([]string{"-config", cfg, "check"}, os.Stdout, os.Stderr))
	}
	path, head := testdb.Path(t), buildVersion(t)
	cfg := filepath.Join(t.TempDir(), "shingoedge.yaml")
	testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(path)+"\n"), 0o600), "config")
	running, err := store.Open(path)
	testutil.MustNoErr(t, err, "the running Edge")
	defer running.Close()

	files := []string{path, path + "-wal", path + "-shm"}
	check := func(wantCode int, want string) {
		t.Helper()
		var before [][]byte
		for _, f := range files {
			b, err := os.ReadFile(f)
			testutil.MustNoErr(t, err, f)
			before = append(before, b)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestMigrateCheck_BesideARunningEdge$")
		child.Env = append(os.Environ(), childConfig+"="+cfg)
		out, err := child.CombinedOutput()
		if code := child.ProcessState.ExitCode(); code != wantCode || !strings.Contains(string(out), want) {
			t.Errorf("exit %d (%v) saying %q, want %d and %q", code, err, out, wantCode, want)
		}
		for i, f := range files {
			b, err := os.ReadFile(f)
			testutil.MustNoErr(t, err, f)
			if !bytes.Equal(before[i], b) {
				t.Errorf("migrate check changed %s", filepath.Base(f))
			}
		}
	}
	_, err = running.Exec(`INSERT INTO shifts (name, shift_number, start_time, end_time) VALUES ('A', 1, '06:00', '14:00')`)
	testutil.MustNoErr(t, err, "a write")
	check(0, fmt.Sprintf("database v%d -> v%d", head, head))
	// Committed, and in the -wal alone.
	_, err = running.Exec(`DELETE FROM schema_migrations WHERE version = 30`)
	testutil.MustNoErr(t, err, "a hole")
	check(1, "missing v30")
}

// TestMigrateDown_RunsOnlyTheNewest: `migrate down N` exits 0 when N is the
// newest version recorded and this build carries its down step, and 1 with
// the reason otherwise, as Core's does: once it has run, the newest is the one
// before, and check says so; every version from this build's down to v61 comes down in turn. v60 has
// no down step (a delete has no undo), and down 60 says so; a refusal changes
// no byte, and a database that is not there is not made.
func TestMigrateDown_RunsOnlyTheNewest(t *testing.T) {
	t.Parallel()
	path, head := testdb.Path(t), buildVersion(t)
	cfg := filepath.Join(t.TempDir(), "shingoedge.yaml")
	testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(path)+"\n"), 0o600), "config")
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := runMigrate(append([]string{"-config", cfg}, args...), &out, &errOut)
		return code, out.String(), errOut.String()
	}
	refused := func(n, want string) {
		t.Helper()
		before, err := os.ReadFile(path)
		testutil.MustNoErr(t, err, "read")
		if code, out, errOut := run("down", n); code != 1 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("down %s: exit %d, %q and %q; want exit 1 and %q", n, code, out, errOut, want)
		}
		after, err := os.ReadFile(path)
		testutil.MustNoErr(t, err, "read after")
		if !bytes.Equal(before, after) {
			t.Errorf("the refused down %s changed the database", n)
		}
	}

	refused("60", "has no down step")
	refused(strconv.Itoa(head+1), fmt.Sprintf("carries no migration v%d", head+1))
	refused("61", fmt.Sprintf("the newest version recorded is v%d", head))
	for n := head; n > 60; n-- {
		v := strconv.Itoa(n)
		if code, out, errOut := run("down", v); code != 0 || out != "migrate down "+v+": done\n" || errOut != "" {
			t.Fatalf("down %s: exit %d, %q and %q; want 0 and done", v, code, out, errOut)
		}
	}
	refused("61", "the newest version recorded is v60")
	refused("60", "has no down step")
	if code, out, _ := run("check"); code != 0 || out != fmt.Sprintf("database v60 -> v%d\n", head) {
		t.Errorf("check after down %d to 61: exit %d, %q; want 0 and v60 -> v%d", head, code, out, head)
	}

	gone := filepath.Join(t.TempDir(), "absent.db")
	testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(gone)+"\n"), 0o600), "config")
	if code, _, errOut := run("down", "61"); code != 1 || !strings.Contains(errOut, "holds no Edge database") {
		t.Errorf("down 61 with no database: exit %d, %q; want 1 and the reason", code, errOut)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("down 61 with no database made %s (%v)", gone, err)
	}
}

// TestMigrateUp_LeavesTheStartNothingToConvert: `migrate up` is the installer's
// step before the start. It brings a database of an older version to this
// build's and says both versions; a second one changes nothing. A step that
// fails exits 1 with the reason and leaves the versions before it, so the
// installer never starts the service on it; a database check refuses is
// refused here too, and one that is not there is made, as a start makes it. A
// staged restore is left for the start, and said.
func TestMigrateUp_LeavesTheStartNothingToConvert(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, path string) func(args ...string) (int, string, string) {
		cfg := filepath.Join(t.TempDir(), "shingoedge.yaml")
		testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(path)+"\n"), 0o600), "config")
		return func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			code := runMigrate(append([]string{"-config", cfg}, args...), &out, &errOut)
			return code, out.String(), errOut.String()
		}
	}
	down := func(t *testing.T, run func(...string) (int, string, string), from, to int) {
		t.Helper()
		for v := from; v > to; v-- {
			if code, _, errOut := run("down", strconv.Itoa(v)); code != 0 {
				t.Fatalf("down %d: exit %d, %s", v, code, errOut)
			}
		}
	}
	head := buildVersion(t)

	t.Run("an older database", func(t *testing.T) {
		t.Parallel()
		run := setup(t, testdb.Path(t))
		down(t, run, head, 74)
		for _, from := range []int{74, head} {
			want := fmt.Sprintf("database v%d -> v%d: done\n", from, head)
			if code, out, errOut := run("up"); code != 0 || out != want || errOut != "" {
				t.Errorf("up from v%d: exit %d, %q and %q; want 0 and %q", from, code, out, errOut, want)
			}
		}
		if code, out, _ := run("check"); code != 0 || out != fmt.Sprintf("database v%d -> v%d\n", head, head) {
			t.Errorf("check after up: exit %d, %q", code, out)
		}
	})
	t.Run("a step that fails", func(t *testing.T) {
		t.Parallel()
		path := testdb.Path(t)
		run := setup(t, path)
		down(t, run, head, 74)
		db, err := sql.Open("sqlite", "file:"+path)
		testutil.MustNoErr(t, err, "open")
		_, err = db.Exec(`CREATE TABLE keeper_states (in_the_way INTEGER)`) // v75 makes this table
		testutil.MustNoErr(t, err, "a table in v75's way")
		testutil.MustNoErr(t, db.Close(), "close")
		if code, out, errOut := run("up"); code != 1 || out != "" || !strings.Contains(errOut, "keeper_states") {
			t.Errorf("up: exit %d, %q and %q; want 1 and the reason", code, out, errOut)
		}
		if code, out, _ := run("check"); code != 0 || out != fmt.Sprintf("database v74 -> v%d\n", head) {
			t.Errorf("check after the failure: exit %d, %q; want v74, where it stood", code, out)
		}
	})
	t.Run("a refused database", func(t *testing.T) {
		t.Parallel()
		path := testdb.Path(t)
		db, err := store.OpenMigrated(path)
		testutil.MustNoErr(t, err, "open")
		_, err = db.Exec(`DELETE FROM schema_migrations WHERE version = 30`)
		testutil.MustNoErr(t, err, "a hole")
		testutil.MustNoErr(t, db.Close(), "close")
		if code, out, errOut := setup(t, path)("up"); code != 1 || out != "" || !strings.Contains(errOut, "missing v30") {
			t.Errorf("up: exit %d, %q and %q; want 1 and the refusal", code, out, errOut)
		}
	})
	t.Run("no database", func(t *testing.T) {
		t.Parallel()
		run := setup(t, filepath.Join(t.TempDir(), "absent.db"))
		if code, out, errOut := run("up"); code != 0 || out != fmt.Sprintf("database v0 -> v%d: done\n", head) {
			t.Errorf("up: exit %d, %q and %q; want 0 and a born database", code, out, errOut)
		}
	})
	t.Run("a staged restore", func(t *testing.T) {
		t.Parallel()
		path := testdb.Path(t)
		cfg := filepath.Join(t.TempDir(), "shingoedge.yaml")
		testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+filepath.ToSlash(path)+"\n"), 0o600), "config")
		testutil.MustNoErr(t, backup.StageRestoreArchive(cfg, "key", strings.NewReader("not an archive"), ""), "stage")
		var out, errOut bytes.Buffer
		if code := runMigrate([]string{"-config", cfg, "up"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "staged restore") {
			t.Errorf("up beside a staged restore that cannot be read: exit %d, %q and %q; want 2, as check says", code, out.String(), errOut.String())
		}
	})
}

// TestMain_AnArgumentAfterTheFlagsIsUsage: the Edge reads flags only, so an
// argument left after them is a usage error: exit 2 and the usage on stderr,
// before the boot's first line, as Core's is (its test of this name).
// `shingoedge -config X migrate down 61`, the migrate command written after a
// flag, would start a live Edge on X's database; so would a debug filter
// written as a second word (--log-debug engine). main exits the process, so it
// runs in a child: this test binary again, told by the environment to call
// main with the arguments, in a scratch directory.
func TestMain_AnArgumentAfterTheFlagsIsUsage(t *testing.T) {
	const childArgs = "SHINGOEDGE_TEST_MAIN_ARGS"
	if args, ok := os.LookupEnv(childArgs); ok {
		os.Args = append([]string{"shingoedge"}, strings.Split(args, "\x1f")...)
		main()
		os.Exit(0)
	}
	t.Parallel()
	dir := t.TempDir()
	// A database in a directory that is not there: a child that boots stops at
	// the open.
	cfg := filepath.Join(dir, "shingoedge.yaml")
	db := filepath.ToSlash(filepath.Join(dir, "absent", "shingoedge.db"))
	testutil.MustNoErr(t, os.WriteFile(cfg, []byte("database_path: "+db+"\n"), 0o600), "config")
	for _, args := range [][]string{
		{"-config", cfg, "migrate", "down", "61"},
		{"--config", cfg, "check"},
		{"--log-debug", "engine", "--config", cfg},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMain_AnArgumentAfterTheFlagsIsUsage$")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), childArgs+"="+strings.Join(args, "\x1f"))
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		cancel()
		code := 0
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatalf("run shingoedge %q: %v", args, err)
		}
		if code != 2 || !strings.Contains(stderr.String(), "is not a flag") || !strings.Contains(stderr.String(), "Usage: shingoedge") {
			t.Errorf("shingoedge %q: exit %d, stderr %q; want exit 2, the argument named and the usage on stderr", args, code, stderr.String())
		}
		if strings.Contains(stderr.String(), "shingoedge: starting") {
			t.Errorf("shingoedge %q started a boot", args)
		}
	}
}
