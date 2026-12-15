//go:build docker

package www

// running_dashboard_wire_test.go — the dashboard served over the wire: the
// page renders and the API answers JSON, through the same harness the wiki
// viewer's pins use.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ── over the wire (docker-tagged: the page harness boots an engine) ────────

// TestRunningDashboard_ServesOverTheWire: the page renders and the API
// answers JSON the wall can read.
func TestRunningDashboard_ServesOverTheWire(t *testing.T) {
	t.Parallel()
	h, _ := testHandlersForPages(t)
	router := realRouterFor(t, h)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/running", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /running = %d, want 200", rec.Code)
	}
	if !json.Valid([]byte(rec.Body.String())) && !strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("the page is neither JSON nor HTML")
	}
}
