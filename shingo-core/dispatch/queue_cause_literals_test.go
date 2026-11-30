package dispatch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// queueCauseScanDirs are the packages that SET queue causes. Both are scanned
// whole: fulfillment/ is included because it writes causes into the same column
// through the same type, so a literal over there is exactly as invisible to
// causeReleasers as one in here.
var queueCauseScanDirs = []string{
	filepath.Join("shingo-core", "dispatch"),
	filepath.Join("shingo-core", "fulfillment"),
}

// TestNoLiteralQueueCauseConversions keeps the cause vocabulary enumerable: no
// production file converts a literal to QueueCause. causeReleasers pairs every
// cause with the event that ends its wait, and
// TestEveryQueueCauseHasAReleaser asserts that mapping is total, which means
// something only over a set it can enumerate: a literal conversion is a cause
// in no constant block, invisible to it. Add the constant to queue_cause.go,
// where its causeReleasers row is written beside it, and use that.
//
// MUTATION: write a literal (e.g. QueueCause("swap-hold")) at a call site;
// this names the file and line.
func TestNoLiteralQueueCauseConversions(t *testing.T) {
	t.Parallel()
	root := repoRootFor(t)

	// The declaration site is the one legitimate place the string form appears:
	// the constant block IS the naming, and the type doc quotes the literals it
	// is explaining.
	allowed := map[string]bool{
		filepath.Join("shingo-core", "dispatch", "queue_cause.go"):               true,
		filepath.Join("shingo-core", "dispatch", "queue_releasers.go"):           true,
		filepath.Join("shingo-core", "dispatch", "queue_cause_literals_test.go"): true,
	}

	var offenders []string
	for _, dir := range queueCauseScanDirs {
		abs := filepath.Join(root, dir)
		entries, err := os.ReadDir(abs)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			// Production files only: a test that writes a literal creates no wait
			// class, and scanning tests would trip on prose quoting the form.
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			rel := filepath.Join(dir, e.Name())
			if allowed[rel] {
				continue
			}
			body, err := os.ReadFile(filepath.Join(abs, e.Name()))
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			for i, line := range strings.Split(string(body), "\n") {
				// Both spellings: in-package `QueueCause("…")` and the
				// cross-package `dispatch.QueueCause("…")`.
				if strings.Contains(line, `QueueCause("`) {
					offenders = append(offenders,
						filepath.ToSlash(rel)+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
				}
			}
		}
	}

	if len(offenders) > 0 {
		t.Errorf("literal QueueCause conversion(s) found — a cause that is not a constant is a "+
			"cause causeReleasers cannot enumerate, so TestEveryQueueCauseHasAReleaser passes "+
			"while this wait class has no documented releaser and no floor on record.\n"+
			"Name it in queue_cause.go and add its causeReleasers row:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}
