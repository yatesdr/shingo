package schemadump

import (
	"context"
	"io"
	"strings"
	"testing"

	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"shingo/protocol/testutil"
)

// TestExtractDDLConstSkipsNonDDLConsts: the DDL is found past a raw-string or
// plain const declared ahead of it, whichever name it has.
//
// Scar: extractDDLConst took the first const in the file and failed when that
// was not the schema, which held only because of which vintages were chosen;
// a revision declaring another const first read as "wrong const" for a file
// that does hold the schema. The Edge's copy already scanned.
func TestExtractDDLConstSkipsNonDDLConsts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "DDL is the only const",
			src:  "package store\n\nconst schemaPostgres = `CREATE TABLE bins (id INT);`\n",
			want: "CREATE TABLE bins (id INT);",
		},
		{
			name: "a non-DDL raw-string const comes first",
			src: "package store\n\nconst schemaVersion = `v42`\n\n" +
				"const schemaPostgres = `CREATE TABLE bins (id INT);`\n",
			want: "CREATE TABLE bins (id INT);",
		},
		{
			name: "a non-raw-string const comes first",
			src: "package store\n\nconst migrationCount = 317\n\n" +
				"const postgresDDL = `CREATE TABLE bins (id INT);`\n",
			want: "CREATE TABLE bins (id INT);",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := extractDDLConst(tt.src)
			testutil.MustNoErr(t, err, "extractDDLConst")
			if got != tt.want {
				t.Errorf("extractDDLConst = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractDDLConstErrorsWhenNoDDLPresent(t *testing.T) {
	t.Parallel()

	src := "package store\n\nconst schemaVersion = `v42`\n"
	if _, err := extractDDLConst(src); err == nil {
		t.Fatal("extractDDLConst returned nil error for a file with no CREATE TABLE const")
	}
}

// TestExcludePartitions_DropsEveryStatementOfAChild: a child's table, its
// attach, its index and its index's attach go; the parent and its own index
// stay; a dump with no child is returned as it came.
func TestExcludePartitions_DropsEveryStatementOfAChild(t *testing.T) {
	t.Parallel()
	dump := `CREATE TABLE public.cell_part_events (
    id bigint NOT NULL
)
PARTITION BY RANGE (recorded_at);

CREATE TABLE public.cell_part_events_2026_06 (
    id bigint NOT NULL
);

ALTER TABLE ONLY public.cell_part_events ATTACH PARTITION public.cell_part_events_2026_06 FOR VALUES FROM ('2026-06-01 00:00:00+00') TO ('2026-07-01 00:00:00+00');

CREATE INDEX idx_cell_part_events_cell_time ON ONLY public.cell_part_events USING btree (cell_id, recorded_at);

CREATE INDEX cell_part_events_2026_06_cell_id_recorded_at_idx ON public.cell_part_events_2026_06 USING btree (cell_id, recorded_at);

ALTER INDEX public.idx_cell_part_events_cell_time ATTACH PARTITION public.cell_part_events_2026_06_cell_id_recorded_at_idx;
`
	got := ExcludePartitions(dump)
	for _, gone := range []string{"cell_part_events_2026_06"} {
		if strings.Contains(got, gone) {
			t.Errorf("ExcludePartitions kept a statement naming %s:\n%s", gone, got)
		}
	}
	for _, kept := range []string{"CREATE TABLE public.cell_part_events (", "CREATE INDEX idx_cell_part_events_cell_time ON ONLY"} {
		if !strings.Contains(got, kept) {
			t.Errorf("ExcludePartitions dropped %q:\n%s", kept, got)
		}
	}
	plain := "CREATE TABLE public.orders (\n    id bigint\n);\n"
	if ExcludePartitions(plain) != plain {
		t.Errorf("ExcludePartitions changed a dump with no partition")
	}
}

// TestBaselineFromGit_AnAbsentRevisionSaysTheCloneLacksIt: a revision git
// cannot resolve is named as missing from the clone, with the shallow-clone
// hint, not as a file that would not parse.
//
// Scar: in CI a vintage's revision failed with git's bare "exit status 128",
// naming the file it could not read, and it took a full local reproduction to
// see that actions/checkout's shallow clone lacked the tag, not that the
// vintage failed to converge.
func TestBaselineFromGit_AnAbsentRevisionSaysTheCloneLacksIt(t *testing.T) {
	t.Parallel()
	_, err := BaselineFromGit(".", "no-such-revision-for-schemadump")
	if err == nil || !strings.Contains(err.Error(), "is not present in this clone") {
		t.Fatalf("BaselineFromGit on an absent revision: err %v, want the shallow-clone hint", err)
	}
}

// TestDumpFile_IsPerDatabase: two databases dump to two paths in the
// container, so concurrent dumps on one instance cannot read each other's.
//
// Scar: the path was one fixed file while tests dumped concurrently on one
// shared instance, so each dump read whichever run's output landed last, and
// a test read a vintage's dump as the new database's.
func TestDumpFile_IsPerDatabase(t *testing.T) {
	t.Parallel()
	if a, b := dumpFile("fresh_1"), dumpFile("vintage_2"); a == b {
		t.Fatalf("dumpFile gives %q for two databases: concurrent dumps on one instance would read each other's output", a)
	}
}

// fakeDumpTarget is a container whose exec exits 0 printing out, and whose
// dump file holds file: with no sentinel in out, an exec the daemon reported
// done before pg_dump ran, beside a file an earlier dump left.
type fakeDumpTarget struct{ out, file string }

func (f fakeDumpTarget) Exec(context.Context, []string, ...tcexec.ProcessOption) (int, io.Reader, error) {
	return 0, strings.NewReader(f.out), nil
}

func (f fakeDumpTarget) CopyFileFromContainer(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.file)), nil
}

// TestPgDump_SuccessIsTheSentinelNotTheExitCode: an exec that exits 0 without
// printing the sentinel is a dump that did not run, and the file then in the
// container is not returned; with the sentinel, the file is the dump.
//
// Scar: testcontainers' Exec answered "exited 0" for an exec the daemon had
// not yet scheduled, and the copy that followed failed on a missing file that
// named the symptom and hid the cause. It failed only in the -race shards,
// where the detector's slowdown and CI's co-tenancy widen the window, and
// passed in the plain docker job and on a dev box every time.
func TestPgDump_SuccessIsTheSentinelNotTheExitCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	notRun := &Instance{target: fakeDumpTarget{file: "CREATE TABLE stale ();\n"}}
	if got, err := notRun.pgDump(ctx, "db", "--schema-only"); err == nil {
		t.Fatalf("pgDump returned %q and no error for an exec that printed no sentinel: the exit code was trusted", got)
	}
	ran := &Instance{target: fakeDumpTarget{out: "__SHINGO_DUMP_OK__\n", file: "CREATE TABLE t ();\n"}}
	got, err := ran.pgDump(ctx, "db", "--schema-only")
	testutil.MustNoErr(t, err, "pgDump with the sentinel printed")
	if got != "CREATE TABLE t ();\n" {
		t.Fatalf("pgDump = %q, want the dump file's bytes", got)
	}
}
