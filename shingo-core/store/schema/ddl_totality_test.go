package schema_test

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"

	"shingocore/store"
)

// The baseline (baseline.sql) is what a new database is born on and the shape
// this build ships. It is generated (make schema-baseline); the docker test
// TestBaselineIsCurrent regenerates it and compares. This one reads the
// committed file and needs no container, so a baseline that misses a migration
// this build carries fails the plain gate.
//
// It is the DDL-totality test of the replaying schema, rewritten for one home.
// That test asked which half of the schema each table lived in, the baseline
// DDL or a numbered migration, because both ran on every boot and a table the
// baseline still declared after a migration dropped it came back every boot.
// The squash at v183 left one half: the baseline creates every table, and a
// later migration's table reaches the baseline when it is regenerated.

var (
	createTableRe = regexp.MustCompile(`(?m)^CREATE TABLE public\.(\w+)`)
	partitionRe   = regexp.MustCompile(`(?m)^.*(PARTITION OF |ATTACH PARTITION ).*$`)
	sessionRe     = regexp.MustCompile(`(?m)^(SET |SELECT pg_catalog\.set_config\(|\\(un)?restrict ).*$`)
	migrationRe   = regexp.MustCompile(`(?m)^INSERT INTO public\.schema_migrations VALUES \((\d+), now\(\)\);$`)
)

const regen = "run `make schema-baseline` (go run ./cmd/schemabaseline) and commit the result"

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func tables(t *testing.T, what, sql string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, m := range createTableRe.FindAllStringSubmatch(sql, -1) {
		seen[m[1]] = true
	}
	if len(seen) == 0 {
		t.Fatalf("parsed zero tables out of %s; the parser is broken, not the schema", what)
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TestBaseline_CreatesEveryShippedTable: the baseline creates tables, carries
// no partition (partitions are made at runtime, by store/heartbeat and
// store/robotconfidence), sets no session setting (one would outlive the
// baseline on the pool connection that ran it), and records every version this
// build carries, the retired chain's and each migration above it, and no other.
func TestBaseline_CreatesEveryShippedTable(t *testing.T) {
	t.Parallel()
	baseline := readFile(t, "baseline.sql")
	tables(t, "baseline.sql", baseline)

	for _, line := range partitionRe.FindAllString(baseline, -1) {
		t.Errorf("the baseline carries a partition, which runtime code creates and a new database must not be "+
			"born with: %s. Regenerate it (%s); the generator refuses a dump that has one.", line, regen)
	}
	for _, line := range sessionRe.FindAllString(baseline, -1) {
		t.Errorf("the baseline changes a session setting, which would outlive it on the pool connection that "+
			"ran it: %s. Regenerate it (%s); the generator strips these.", line, regen)
	}

	recorded := map[int]bool{}
	for _, m := range migrationRe.FindAllStringSubmatch(baseline, -1) {
		v, err := strconv.Atoi(m[1])
		testutil.MustNoErr(t, err, "a schema_migrations version in the baseline")
		recorded[v] = true
	}
	for v := 1; v <= store.RetiredChain; v++ {
		if !recorded[v] {
			t.Errorf("the baseline does not record schema_migrations v%d, so a database born on it is refused at its "+
				"next boot as missing it. Regenerate it: %s.", v, regen)
		}
	}
	for v := store.RetiredChain + 1; v <= store.LatestMigrationVersion(); v++ {
		if !recorded[v] {
			t.Errorf("the baseline does not record schema_migrations v%d, a migration this build carries, so it was "+
				"not regenerated after it: the boot's drift report holds every database to the baseline and would "+
				"name what v%d changed on each. Regenerate it: %s.", v, v, regen)
		}
	}
	for v := range recorded {
		if v < 1 || v > store.LatestMigrationVersion() {
			t.Errorf("the baseline records schema_migrations v%d, which this build carries no migration for. "+
				"Regenerate it: %s.", v, regen)
		}
	}
}

// TestBaselineParsers_MatchTheShapesInUse pins the parsers against the real
// shapes: a regex that quietly stops matching turns the checks above into
// no-ops that always pass.
func TestBaselineParsers_MatchTheShapesInUse(t *testing.T) {
	t.Parallel()
	baseline := readFile(t, "baseline.sql")
	if n := len(createTableRe.FindAllString(baseline, -1)); n < 50 {
		t.Errorf("the table regex matched %d tables in the baseline; it has far more, so the regex has drifted", n)
	}
	if n := len(migrationRe.FindAllString(baseline, -1)); n < store.RetiredChain {
		t.Errorf("the schema_migrations regex matched %d rows; the baseline records %d, so the regex has drifted", n, store.RetiredChain)
	}
	for _, line := range []string{
		"CREATE TABLE public.cell_part_events_2026_06 PARTITION OF public.cell_part_events",
		"ALTER TABLE ONLY public.cell_part_events ATTACH PARTITION public.cell_part_events_2026_06 FOR VALUES FROM ('2026-06-01') TO ('2026-07-01');",
	} {
		if !partitionRe.MatchString(line) {
			t.Errorf("the partition regex does not match %q", line)
		}
	}
	for _, line := range []string{
		"SET statement_timeout = 0;",
		"SELECT pg_catalog.set_config('search_path', '', false);",
		`\restrict abc123`,
	} {
		if !sessionRe.MatchString(line) {
			t.Errorf("the session-setting regex does not match %q", line)
		}
	}
}
