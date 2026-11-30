package store

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestTimelineInsertsStampTheAppClock pins that an INSERT into a timeline table
// writes created_at from the app clock (fast-forward under the sim), not the
// column's DEFAULT now() (Postgres wall time). A source scan: on a live plant
// the clocks agree and the failure is invisible at runtime.
//
// Scar: in the sim, reservations.created_at and mission_telemetry.created_at
// read 15 months behind the app-clock columns, so durations across them went
// negative and the downstream clamps turned them silently into zero.
//
// MUTATION (verified): drop created_at from the reservations INSERT; this
// names the file and the table.
func TestTimelineInsertsStampTheAppClock(t *testing.T) {
	t.Parallel()

	// Tables whose rows are read BESIDE app-clock rows — compared, ordered, or
	// subtracted against orders/order_history. A row here stamped by Postgres is
	// a row in a different year from the thing it describes.
	timeline := []string{
		"reservations",
		"mission_telemetry",
		"mission_events",
		"orders",
		"order_history",
	}

	insert := regexp.MustCompile(`INSERT INTO (\w+)`)
	var offenders []string

	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") ||
			strings.HasSuffix(path, "_test.go") {
			return err
		}
		// migrations.go writes DDL and seed rows, not timeline rows.
		if strings.HasSuffix(path, "migrations.go") {
			return nil
		}
		src, rErr := os.ReadFile(filepath.Clean(path))
		if rErr != nil {
			return rErr
		}
		body := string(src)
		for _, m := range insert.FindAllStringSubmatchIndex(body, -1) {
			table := body[m[2]:m[3]]
			if !slices.Contains(timeline, table) {
				continue
			}
			// PROSE IS NOT CODE. orders.go's own doc says "exactly one INSERT
			// INTO orders statement", and a scanner that cannot tell that
			// sentence from the statement it describes reports the file
			// documenting the rule as the file breaking it. (10 is LF.)
			lineStart := strings.LastIndexByte(body[:m[0]], 10) + 1
			if strings.HasPrefix(strings.TrimSpace(body[lineStart:m[0]]), "//") {
				continue
			}
			// The statement runs to the close of its SQL literal. m[0] is already
			// inside that literal, so the next backtick is the closing one.
			end := strings.IndexByte(body[m[0]:], '`')
			if end < 0 {
				end = len(body) - m[0]
			}
			if !strings.Contains(body[m[0]:m[0]+end], "created_at") {
				offenders = append(offenders,
					path+" -> INSERT INTO "+table+" (no explicit created_at)")
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk the store package")

	for _, o := range offenders {
		t.Errorf("%s\n\tThis row is stamped by the DATABASE's wall clock while every row it is read "+
			"beside carries the app clock. On a live plant the two agree and nothing shows; in the "+
			"sim they are months apart, durations across the pair go negative, and the clamps "+
			"downstream turn that into a confident, permanent 0. Write created_at from clock.Now().", o)
	}
}
