package www

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
)

// TestOrderStatusJSAgreesWithProtocol pins the JS-side status arrays in
// static/operator-station/order-status.js to the Go-side projectors in
// protocol/status.go: a status added to one side and not the other fails it.
// The arrays are plain string literals, read by a permissive regex and
// compared sorted. PRE_DISPATCH_STATUSES is the demand card's "waiting,
// nothing is moving yet"; VENDOR_TRACKED_STATUSES the robot panel's "has a
// robot", the statuses Core sends a robot's position for.
//
// Scar: the station once asked the demand-card question with literals
// (`'queued' || 'pending'`) and left `sourcing` out: a station hunting for
// material showed no demand card and no cause.
func TestOrderStatusJSAgreesWithProtocol(t *testing.T) {
	t.Parallel()
	path := filepath.Join("static", "operator-station", "order-status.js")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(body)

	cases := []struct {
		jsConst     string
		goProjector func() string
	}{
		{"TERMINAL_STATUSES", protocol.TerminalStatusSQLList},
		{"PRE_DISPATCH_STATUSES", protocol.PreDispatchStatusSQLList},
		{"VENDOR_TRACKED_STATUSES", protocol.VendorTrackedStatusSQLList},
	}

	for _, tc := range cases {
		t.Run(tc.jsConst, func(t *testing.T) {
			jsList := extractJSStatusArray(t, path, src, tc.jsConst)
			goList := splitSQLList(tc.goProjector())
			sort.Strings(jsList)
			sort.Strings(goList)
			if len(jsList) != len(goList) {
				t.Fatalf("%s: js len=%d (%v) vs go len=%d (%v)",
					tc.jsConst, len(jsList), jsList, len(goList), goList)
			}
			for i := range jsList {
				if jsList[i] != goList[i] {
					t.Errorf("%s mismatch at index %d: js=%q go=%q (js=%v go=%v)",
						tc.jsConst, i, jsList[i], goList[i], jsList, goList)
				}
			}
		})
	}
}

// TestWindowStateActiveStatusesAgreeWithProtocol pins operator-window-state.js's
// WINDOW_ACTIVE_STATUSES array against the protocol's non-terminal set.
//
// Scar: the file once inlined a narrower "active" list than order-status.js's
// isActive (= !terminal); orders in the missing statuses (sourcing,
// dispatched, submitted, faulted, reshuffling) fell to NO DEMAND on the window
// cards while the operator modal still counted them.
func TestWindowStateActiveStatusesAgreeWithProtocol(t *testing.T) {
	t.Parallel()
	path := filepath.Join("static", "operator-station", "operator-window-state.js")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(body)

	jsList := extractJSStatusArray(t, path, src, "WINDOW_ACTIVE_STATUSES")
	goList := splitSQLList(protocol.NonTerminalStatusSQLList())
	sort.Strings(jsList)
	sort.Strings(goList)
	if len(jsList) != len(goList) {
		t.Fatalf("WINDOW_ACTIVE_STATUSES: js len=%d (%v) vs go len=%d (%v) — the inlined active list must mirror !terminal",
			len(jsList), jsList, len(goList), goList)
	}
	for i := range jsList {
		if jsList[i] != goList[i] {
			t.Errorf("WINDOW_ACTIVE_STATUSES mismatch at index %d: js=%q go=%q (js=%v go=%v)",
				i, jsList[i], goList[i], jsList, goList)
		}
	}
}

// extractJSStatusArray finds a top-level `export const NAME = [ ... ];`
// declaration and returns the string members. Fails the test if the
// declaration isn't found — that's a stronger guarantee than returning
// nil silently (a missing declaration is the drift we want to catch).
func extractJSStatusArray(t *testing.T, path, src, name string) []string {
	t.Helper()
	// Multi-line tolerant: capture everything between [ and ].
	re := regexp.MustCompile(`(?s)export\s+const\s+` + regexp.QuoteMeta(name) + `\s*=\s*\[(.*?)\]\s*;`)
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("could not find `export const %s = [...]` in %s", name, path)
	}
	// Inner content: 'a', 'b', ...  (whitespace and newlines allowed).
	tokenRe := regexp.MustCompile(`'([^']+)'`)
	tokens := tokenRe.FindAllStringSubmatch(m[1], -1)
	out := make([]string, 0, len(tokens))
	for _, tk := range tokens {
		out = append(out, tk[1])
	}
	return out
}

// splitSQLList undoes buildStatusSQLList's join+quote: turns
// `'a','b','c'` back into ["a","b","c"].
func splitSQLList(sqlList string) []string {
	if sqlList == "" {
		return nil
	}
	parts := strings.Split(sqlList, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.Trim(p, "'")
		out = append(out, p)
	}
	return out
}
