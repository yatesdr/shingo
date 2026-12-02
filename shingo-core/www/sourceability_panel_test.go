package www

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestSourceabilityEventsHasAUIConsumer pins that a page script fetches
// `GET /api/sourceability/events`, the table both of SourceabilityMonitor's
// recompute paths write: every other drift test here checks that a thing
// referenced exists, and this is the mirror, a thing that exists and is
// referenced by nothing. It is narrow on purpose: "every read-only /api GET
// route has a consumer" would need an allowlist, since a URL built by
// concatenation has no textual reference.
//
// Scar: the endpoint shipped routed, filterable and written to, with ZERO UI
// consumers for a whole release: it answered a question nobody could ask.
func TestSourceabilityEventsHasAUIConsumer(t *testing.T) {
	const endpoint = "/api/sourceability/events"

	var consumers []string
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(p) != ".js" {
			return nil
		}
		body, err := fs.ReadFile(staticFS, p)
		if err != nil {
			t.Errorf("read %s: %v", p, err)
			return nil
		}
		if strings.Contains(string(body), endpoint) {
			consumers = append(consumers, p)
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk static")

	if len(consumers) == 0 {
		t.Errorf("no page script fetches %s, so the sourceability verdict history is unreadable again.\n"+
			"  The table is written by both recompute paths and the endpoint is routed — what goes missing is the only\n"+
			"  way anyone can see it. If the panel is being retired deliberately, retire the endpoint with it.", endpoint)
	}
}

// TestSourcingPaneCarriesAVerdictHistoryContainer: the panel is filled
// client-side, keyed off `data-process`, so the container is emitted per pane,
// inside the {{range}} over processes; a missing one is invisible (the fetch
// and the grouping succeed and the loop writes to zero elements). It also pins
// WHERE the panel lives: sourceability_events is keyed by (process_key,
// style_id), this page's rail-and-pane key, so the pane IS the filter; the
// ledger-exceptions panel is keyed by bin and carrier and would make the
// reader re-supply a process context.
func TestSourcingPaneCarriesAVerdictHistoryContainer(t *testing.T) {
	body, err := fs.ReadFile(templateFS, "templates/sourcing.html")
	testutil.MustNoErr(t, err, "read sourcing.html")
	src := string(body)

	if !strings.Contains(src, `class="src-history" data-process=`) {
		t.Error(`sourcing.html has no <div class="src-history" data-process=…> — the verdict-history panel has nowhere to render.` +
			"\n  It must sit inside the per-process {{range}} so each pane gets its own container keyed by process.")
	}

	// The container must be inside the pane loop, not once on the page. The
	// cheap structural proof: the process variable the panes are keyed on is the
	// same one the container is keyed on.
	if !strings.Contains(src, `class="src-history" data-process="{{$p.ProcessID}}"`) {
		t.Error(`the src-history container is not keyed on {{$p.ProcessID}}, so it is either outside the per-process range` +
			"\n  or keyed on something the JS does not group by. Both render an empty panel with no error.")
	}

	// No chips: the page has a verdict pill vocabulary (.src-v-*), and a
	// second one on the same screen for the same concept confuses both.
	if strings.Contains(src, `"chip`) || strings.Contains(src, ` chip-`) {
		t.Error("sourcing.html references a chip class. This page's verdict vocabulary is .src-v-*; two pill vocabularies " +
			"for one concept on one screen is the U5 shape.")
	}
}
