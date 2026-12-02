//go:build docker

package www

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHeartbeatKiosk_RedirectStaysChromeless pins that /heartbeat, a
// CHROMELESS route, redirects to the heartbeat wall display with ?kiosk=1. It
// first pins that a started engine redirects with nothing created:
// engine.Start() calls SeedDefaultDashboards, which creates an enabled
// full-plant "Plant Heartbeat" when no heartbeat display exists, so the bare
// kiosk fallback (renderBare) is unreachable, and a change that makes it
// reachable says so here. Then it pins the chromeless hop.
//
// Scar: the hop was built without ?kiosk=1 and landed on the FRAMED page,
// Core's nav bar and an iframe border, on a screen bolted to a wall.
func TestHeartbeatKiosk_RedirectStaysChromeless(t *testing.T) {
	t.Parallel()
	h, _ := testHandlersForPages(t)

	// Nothing created here on purpose — the seed is the point.
	rec := httptest.NewRecorder()
	h.handleHeartbeatKiosk(rec, httptest.NewRequest(http.MethodGet, "/heartbeat", nil))

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302: a started engine seeds an enabled heartbeat "+
			"display, so this route redirects rather than rendering its bare fallback", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/wall-display/") {
		t.Errorf("Location = %q, want a /wall-display/ path", loc)
	}
	if !strings.HasSuffix(loc, "?kiosk=1") {
		t.Errorf("Location = %q — a chromeless route redirected to the FRAMED page. "+
			"Every floor monitor pointed at /heartbeat grows Core's nav bar.", loc)
	}
}
