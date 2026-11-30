package www

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
	"time"

	"shingoedge/config"
	"shingoedge/domain"
)

// usePlantLocation sets the plant zone for one test and puts the old one back
// when it ends. The zone is the package's, so a test that calls it is not
// parallel: a parallel render would read Chicago or UTC by timing.
func usePlantLocation(t *testing.T, loc *time.Location) {
	t.Helper()
	orig := plantZone.Load()
	plantZone.Store(loc)
	t.Cleanup(func() { plantZone.Store(orig) })
}

// The plant-local display convention, pinned in rendered MARKUP on the edge
// side — the twin of core/www's TestRenderedPagesArePlantLocal. Storage is
// UTC, the wire is RFC3339-UTC, and the server's first paint is plant-local
// and labeled, so there is no post-paint rewrite to flicker. The edge parses
// its templates FLAT (router.go: templates/*.html + partials, one set), not
// core's clone-per-page, so this harness mirrors that shape.
//
// If this regresses, edge goes back to painting UTC and letting
// convertTimestamps rewrite it — the flicker defect this work closed, and the
// drift-with-core defect underneath it (the two binaries used to render the
// same event on different clocks).
// serial: stores the package's plantZone (usePlantLocation); a parallel NewRouter stores UTC over it
func TestRenderedPageIsPlantLocal(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	usePlantLocation(t, chicago)

	tmpl := template.Must(template.New("").
		Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))

	// 14:23:01Z == 09:23 CDT. Changeover history rows run through
	// {{formatTime .StartedAt}} and {{formatTimePtr .CompletedAt}} — the two
	// paths planttime.Format serves. ActiveProcessID gates the history table.
	started := time.Date(2026, 9, 5, 14, 23, 1, 0, time.UTC)
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "changeover.html", map[string]any{
		"Page": "changeover", "ActiveProcessID": int64(1),
		"ChangeoverHistory": []domain.Changeover{
			{StartedAt: started, CompletedAt: &started},
		},
	}); err != nil {
		t.Fatalf("render changeover.html: %v", err)
	}
	out := buf.String()

	if !strings.Contains(out, `data-utc="2026-09-05T14:23:01Z"`) {
		t.Errorf("rendered page missing the RFC3339-UTC instant in data-utc")
	}
	if !strings.Contains(out, "Sep 5, 2026 09:23 CDT") {
		t.Errorf("rendered page missing plant-local labeled text %q — "+
			"regression to UTC paint would show %q", "Sep 5, 2026 09:23 CDT", "Sep 5, 2026 14:23 UTC")
	}
}

// TestHeaderCarriesPlantTZ pins the inline zone handoff: header.html writes
// window.PLANT_TZ synchronously from the server-resolved zone, so the JS
// formatters and the server agree on one clock with no fetch-flash. An empty
// or stale value here is the "two clocks on one screen" defect.
// serial: stores the package's plantZone (usePlantLocation); a parallel NewRouter stores UTC over it
func TestHeaderCarriesPlantTZ(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	usePlantLocation(t, chicago)

	// The whole set, like the sibling test above: the PLANT_TZ / SHINGO_CLOCK
	// inlines live in partials/clock-globals.html now, so header.html alone no
	// longer parses. This still pins what it always pinned — that the RENDERED
	// header carries the plant zone — and the output is unchanged by the move.
	//
	// What it cannot pin is a page that never includes the partial, which is
	// the actual defect the move exists to fix. TestEveryClockPageCarriesGlobals
	// covers that.
	tmpl := template.Must(template.New("").
		Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))

	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "header", map[string]any{
		"Page": "changeover", "Authenticated": true,
	}); err != nil {
		t.Fatalf("render header.html: %v", err)
	}
	out := buf.String()

	// html/template JS-escapes the slash (\"America\\/Chicago\") — identical
	// string value to the browser, so match the escaped spelling.
	if !strings.Contains(out, `window.PLANT_TZ = "America\/Chicago";`) {
		t.Errorf("header.html missing window.PLANT_TZ = \"America/Chicago\" — the JS " +
			"formatters would fall back to the browser's local zone and disagree with the server paint")
	}
}

// TestResolvePlantLocation_UnsetIsUTCNotTheBoxZone pins that an unset or
// invalid timezone resolves to UTC, never time.Local: an unconfigured Edge
// shows UTC, visibly wrong and labelled, rather than the zone its box sits in.
// Scar: both plants' Edge configs carried `timezone: ""`, and at Hopkinsville
// the Pi's OS zone was Eastern while the plant's wall clock is Central, so a
// fallback to the box's zone bucketed hourly counts one hour off the plant day.
func TestResolvePlantLocation_UnsetIsUTCNotTheBoxZone(t *testing.T) {
	t.Parallel()
	for _, tz := range []string{"", "Not/AZone"} {
		cfg := &config.Config{Timezone: tz}
		if got := resolvePlantLocation(cfg); got != time.UTC {
			t.Errorf("timezone %q resolves to %v, want UTC: an unset zone must not adopt the box's own", tz, got)
		}
	}
	if got := resolvePlantLocation(nil); got != time.UTC {
		t.Errorf("no config resolves to %v, want UTC", got)
	}
	cfg := &config.Config{Timezone: "America/Chicago"}
	if got := resolvePlantLocation(cfg); got.String() != "America/Chicago" {
		t.Errorf("timezone America/Chicago resolves to %v", got)
	}
}
