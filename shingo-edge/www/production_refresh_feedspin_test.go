package www

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// production_refresh_feedspin_test.go — which event refreshes what on the
// Production page, and which page opens /events with which URL. It reads
// source shape (the page's script runs too much DOM at load to drive under
// node without a browser), so the triggers come from the markup and the script.
//
// Production holds one /events stream, the page's bus (shared/bus.js):
// production.js subscribes the shift chart and the manual-order node lists,
// the hub's refreshOnEvents fires the hx-trigger events on #production-content
// (htmx.trigger), and production.html opens no stream of its own. Every Edge
// admin page's one stream is TestEdgeAdmin_OneBus's.

func readWWWFile(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Join(parts...), err)
	}
	return string(b)
}

func TestProductionRefreshTriggers_FeedsPin(t *testing.T) {
	t.Parallel()
	html := readWWWFile(t, "templates", "production.html")
	js := readWWWFile(t, "static", "js", "pages", "production.js")

	m := regexp.MustCompile(`(?s)<div id="production-content"(.*?)>`).FindStringSubmatch(html)
	if m == nil {
		t.Fatal("#production-content not found in production.html")
	}
	attrs := m[1]
	trig := regexp.MustCompile(`hx-trigger="([^"]*)"`).FindStringSubmatch(attrs)
	if trig == nil {
		t.Fatal("#production-content has no hx-trigger")
	}
	var triggers []string
	for _, p := range strings.Split(trig[1], ",") {
		triggers = append(triggers, strings.TrimSpace(p))
	}

	// What the content refresh listens for. A completion refreshes through
	// order-update: the Edge broadcasts EventOrderCompleted as order-update
	// (www/sse.go), and nothing sends order-completed.
	wantTriggers := []string{
		"refreshProduction from:body",
		"refreshMaterial from:body",
		"sse:order-update throttle:5s",
		"sse:order-failed",
		"sse:counter-update throttle:10s",
	}
	if strings.Join(triggers, "|") != strings.Join(wantTriggers, "|") {
		t.Errorf("hx-trigger = %q\nwant %q", triggers, wantTriggers)
	}

	busHandlers := regexp.MustCompile(`(?m)^onSSE\('([a-z-]+)'`).FindAllStringSubmatch(js, -1)
	var handlers []string
	for _, h := range busHandlers {
		handlers = append(handlers, h[1])
	}
	hub := readWWWFile(t, "static", "js", "shingoedge.js")

	cases := []struct {
		name string
		got  any
		want any
	}{
		// No second stream: no htmx sse extension, no createSSE of its own.
		{"production.html sse-connect=\"/events\"", strings.Contains(attrs, `sse-connect="/events"`), false},
		{"production.html hx-ext=\"sse\"", strings.Contains(attrs, `hx-ext="sse"`), false},
		{"production.js createSSE", strings.Count(js, "createSSE("), 0},
		{"production.js refreshOnEvents('production-content', onSSE)", strings.Count(js, "refreshOnEvents('production-content', onSSE)"), 1},
		// The page's own handlers; the order-update / order-failed /
		// counter-update refreshes are refreshOnEvents', subscribed first
		// (TestProductionRefresh_OneStream, shingoedge.refresh.test.js).
		{"production.js bus handlers", strings.Join(handlers, ","), "counter-update,material-refresh,core-nodes"},
		// The hub's verb, not production.js, calls htmx.trigger.
		{"shingoedge.js refreshOnEvents calls htmx.trigger", strings.Contains(hub, "window.htmx.trigger(target, 'sse:' + type, data)"), true},
		// Diagnostics asks the bus for debug-log rather than opening a stream.
		{"diagnostics.js asks the bus for debug-log", strings.Contains(readWWWFile(t, "static", "js", "pages", "diagnostics.js"), "setSSEQuery({ debug: 1 });"), true},
		{"manual-order.js subscribes core-nodes", strings.Contains(readWWWFile(t, "static", "js", "pages", "manual-order.js"), "onSSE('core-nodes', function() {"), true},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}
