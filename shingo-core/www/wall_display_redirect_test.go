package www

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestWallDisplayMoved_PreservesQueryString: the query string is the whole
// redirect. /wall-display/{id} serves two pages off one route: bare renders
// the framed version with Core's nav, ?kiosk=1 the chromeless page. A wall
// monitor is pointed at the kiosk form, so a redirect from the old
// /dashboard/{id} that forwards the path and drops the query returns 301 and a
// page, and every floor screen quietly grows a nav bar; nobody finds out from
// a log. /heartbeat had the same failure from the other direction
// (TestHeartbeatKiosk_RedirectStaysChromeless). handleWallDisplayMoved reads
// nothing but the URL, so the test mounts it on a bare chi router, and the
// route pattern that supplies {id} is part of what is asserted.
func TestWallDisplayMoved_PreservesQueryString(t *testing.T) {
	t.Parallel()

	h := &Handlers{}
	r := chi.NewRouter()
	r.Get("/dashboard/{id}", h.handleWallDisplayMoved)

	cases := []struct {
		name     string
		req      string
		wantCode int
		wantLoc  string
	}{{
		name:     "kiosk form survives — the wall-monitor URL",
		req:      "/dashboard/4?kiosk=1",
		wantCode: http.StatusMovedPermanently,
		wantLoc:  "/wall-display/4?kiosk=1",
	}, {
		name:     "bare form stays bare — no stray ? appended",
		req:      "/dashboard/4",
		wantCode: http.StatusMovedPermanently,
		wantLoc:  "/wall-display/4",
	}, {
		name:     "every param carries, not just kiosk",
		req:      "/dashboard/12?kiosk=1&station=plant-a.line-1",
		wantCode: http.StatusMovedPermanently,
		wantLoc:  "/wall-display/12?kiosk=1&station=plant-a.line-1",
	}, {
		// The id is re-parsed, not pasted through, so the Location is a number
		// the /wall-display/{id} route could have produced; a non-numeric id
		// was already broken at the old path. Traversal is not tested: chi
		// cleans "/dashboard/../x" before routing, so it 404s at the mux and
		// does not reach this handler.
		name:     "non-numeric id is refused, not forwarded",
		req:      "/dashboard/abc?kiosk=1",
		wantCode: http.StatusBadRequest,
		wantLoc:  "",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.req, nil))

			if rec.Code != tc.wantCode {
				t.Fatalf("GET %s: status = %d, want %d", tc.req, rec.Code, tc.wantCode)
			}
			if got := rec.Header().Get("Location"); got != tc.wantLoc {
				t.Errorf("GET %s: Location = %q, want %q", tc.req, got, tc.wantLoc)
			}
		})
	}
}
