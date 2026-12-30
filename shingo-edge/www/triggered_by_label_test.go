package www

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// TestTriggeredByLabel_EveryValue: every value a completed row carries has
// words in the history panel; none is "--", an unknown one shows as written.
func TestTriggeredByLabel_EveryValue(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"manual", "manual-forced", "auto-catid", "auto-catid-forced", "admin-switch",
		"admin-switch-forced", "auto-catid-flip", "restore", "operator-hmi", "auto-task-terminal", domain.TriggeredStartRefused} {
		if l := triggeredByLabel(v); l == "" || l == v || l == "--" {
			t.Errorf("%s: label %q", v, l)
		}
	}
	if l := triggeredByLabel(""); l != "--" {
		t.Errorf("empty: %q, want --", l)
	}
	if l := triggeredByLabel("something-new"); l != "something-new" {
		t.Errorf("unknown: %q, want the value", l)
	}
}

// TestChangeoverHistory_ShowsWhatACutoverWentPast: a cutover past its gate
// keeps the blockers it overrode in the row's notes, and the history panel
// shows them beside who completed it; a row with no notes shows "--".
func TestChangeoverHistory_ShowsWhatACutoverWentPast(t *testing.T) {
	t.Parallel()
	tmpl := template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	at := time.Date(2026, 9, 5, 14, 23, 1, 0, time.UTC)
	const went = "forced past: SYN-NODE: order 12 is in_transit"
	var buf bytes.Buffer
	testutil.MustNoErr(t, tmpl.ExecuteTemplate(&buf, "changeover.html", map[string]any{
		"Page": "changeover", "ActiveProcessID": int64(1),
		"ChangeoverHistory": []domain.Changeover{
			{StartedAt: at, CompletedAt: &at, CalledBy: "SYN-LEAD", TriggeredBy: "manual-forced", Notes: went},
			{StartedAt: at, CompletedAt: &at, CalledBy: "SYN-LEAD", TriggeredBy: "manual"},
		},
	}), "render changeover.html")
	out := buf.String()
	i := strings.Index(out, "Changeover History")
	if i < 0 {
		t.Fatal("the page drew no history panel")
	}
	history := out[i:]
	if !strings.Contains(history, "<th>Notes</th>") || !strings.Contains(history, "<td>"+went+"</td>") {
		t.Errorf("the forced row does not show what it went past (%q):\n%s", went, history)
	}
	if strings.Count(history, "<td>--</td>") != 1 {
		t.Errorf("the row with no notes does not read --:\n%s", history)
	}
}
