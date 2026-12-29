package www

import (
	"bytes"
	"html/template"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/logship"
	"shingoedge/store/processes"
)

// The real engine answers the /status assertion; without this a missing
// method would turn /status into a 503 on a plant with every test green.
var _ statusEngine = (*engine.Engine)(nil)

// The real engine clears a held bin's marker for the containment screen; without
// this the release would answer 503 on a plant with every test green.
var _ holdMarker = (*engine.Engine)(nil)

// The real engine asks Core for a part's held partials; without this the
// finish-later picker would answer 503 on a plant with every test green.
var _ heldPartialsAsker = (*engine.Engine)(nil)

// stubCoreLink is what stubEngine's Core-link reads answer.
type stubCoreLink struct {
	ackLocal, ackServer time.Time
	received, confirmed map[string]time.Time
	restored            bool
	flags               []string
	ignored             int64
}

func (s *stubEngine) LastCoreAck() (time.Time, time.Time) {
	return s.statusCoreLink.ackLocal, s.statusCoreLink.ackServer
}

func (s *stubEngine) FeedTimes(key string) (received, confirmed time.Time, restored bool) {
	return s.statusCoreLink.received[key], s.statusCoreLink.confirmed[key], s.statusCoreLink.restored
}

func (s *stubEngine) FeedFlags() []string { return s.statusCoreLink.flags }

func (s *stubEngine) IgnoredCoreAnswers() int64 { return s.statusCoreLink.ignored }

// TestStatus_CoreLink_BeforeAck: before Core has answered, the keys are
// there and say "never" (null), not zero.
func TestStatus_CoreLink_BeforeAck(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)
	body := getStatus(t, h, r)
	for _, k := range []string{"core_clock_offset_ms", "seconds_since_last_ack"} {
		v, ok := body[k]
		if !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null before the first ack", k, v, ok)
		}
	}
	if _, ok := body["expired_drops"].(float64); !ok {
		t.Errorf("expired_drops = %v, want a number", body["expired_drops"])
	}
	if n, ok := body["ignored_acks"].(float64); !ok || n != 0 {
		t.Errorf("ignored_acks = %v, want 0", body["ignored_acks"])
	}
	feeds, ok := body["feed_confirmed_age_seconds"].(map[string]any)
	if !ok {
		t.Fatalf("feed_confirmed_age_seconds = %v, want an object", body["feed_confirmed_age_seconds"])
	}
	for _, key := range coreLinkFeeds {
		if v, ok := feeds[key]; !ok || v != nil {
			t.Errorf("feed %s age = %v (present %v), want null when never confirmed", key, v, ok)
		}
	}
	if flags, ok := body["feed_flags"].([]any); !ok || len(flags) != 0 {
		t.Errorf("feed_flags = %v, want []", body["feed_flags"])
	}
}

// TestStatus_CoreLink_AfterAck: an ack 10 s ago stamped 3 s ahead of this
// Edge's clock, containment confirmed 20 s ago, one flag, three acks ignored.
func TestStatus_CoreLink_AfterAck(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)
	eng := h.orchestration.(*stubEngine)
	now := time.Now()
	ackAt := now.Add(-10 * time.Second)
	eng.statusCoreLink = stubCoreLink{
		ackLocal:  ackAt,
		ackServer: ackAt.Add(3 * time.Second).UTC(),
		confirmed: map[string]time.Time{protocol.FeedContainment: now.Add(-20 * time.Second)},
		flags:     []string{"claims not converging: sent 3 times"},
		ignored:   3,
	}
	body := getStatus(t, h, r)
	if n, _ := body["ignored_acks"].(float64); n != 3 {
		t.Errorf("ignored_acks = %v, want the engine's 3", body["ignored_acks"])
	}
	if off, _ := body["core_clock_offset_ms"].(float64); off != 3000 {
		t.Errorf("core_clock_offset_ms = %v, want 3000", body["core_clock_offset_ms"])
	}
	if since, _ := body["seconds_since_last_ack"].(float64); since < 10 || since > 12 {
		t.Errorf("seconds_since_last_ack = %v, want about 10", body["seconds_since_last_ack"])
	}
	feeds, _ := body["feed_confirmed_age_seconds"].(map[string]any)
	if age, _ := feeds[protocol.FeedContainment].(float64); age < 20 || age > 22 {
		t.Errorf("containment age = %v, want about 20", feeds[protocol.FeedContainment])
	}
	if v, ok := feeds[protocol.FeedCatalog]; !ok || v != nil {
		t.Errorf("catalog age = %v (present %v), want null (never confirmed)", v, ok)
	}
	if flags, _ := body["feed_flags"].([]any); len(flags) != 1 {
		t.Errorf("feed_flags = %v, want the one flag", body["feed_flags"])
	}
}

// TestCoreLink_OffsetFollowsTheEdgeClock: the offset /status reports is Core's
// stamp on the last ack minus this Edge's stamp on it, read with the Edge's own
// clock — so an Edge clock 2 or 6 minutes ahead reads -120000 / -360000 ms, one
// behind reads positive, and "seconds since the last ack" is on the Edge's
// clock throughout. The Edge's clock is injected: each case is an Edge whose
// clock runs `shift` from Core's (the engine stamps ackLocal from it, see
// engine TestOnCoreAck_StampsTheEdgeClock).
func TestCoreLink_OffsetFollowsTheEdgeClock(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	eng := h.orchestration.(*stubEngine)
	coreAt := time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		shift    time.Duration
		wantMS   int64
		wantNote string
	}{
		{0, 0, "+0.0 s"},
		{2 * time.Minute, -120000, "-120.0 s"},
		{6 * time.Minute, -360000, "-360.0 s"},
		{-2 * time.Minute, 120000, "+120.0 s"},
	} {
		edgeClock := func() time.Time { return coreAt.Add(c.shift) }
		eng.statusCoreLink = stubCoreLink{ackLocal: edgeClock(), ackServer: coreAt}
		got := readCoreLink(eng, edgeClock().Add(5*time.Second))
		if got.CoreClockOffsetMS == nil || *got.CoreClockOffsetMS != c.wantMS {
			t.Errorf("Edge clock %v from Core's: offset %v ms, want %d", c.shift, got.CoreClockOffsetMS, c.wantMS)
		}
		if got.SecondsSinceLastAck == nil || *got.SecondsSinceLastAck != 5 {
			t.Errorf("Edge clock %v from Core's: since last ack %v, want 5", c.shift, got.SecondsSinceLastAck)
		}
		if s := coreLinkSummary(got); !strings.Contains(s, c.wantNote) {
			t.Errorf("Edge clock %v from Core's: Diagnostics line %q, want it to carry %q", c.shift, s, c.wantNote)
		}
	}
}

// TestDiagnostics_CoreLinkNotes: each feed reads "No data from Core yet",
// "current", or "as of HH:MM" in the plant zone once its confirmation is older
// than FeedAsOfAfter. Nothing is hidden for being old.
// serial: stores the package's plantZone (usePlantLocation); a parallel NewRouter stores UTC over it
func TestDiagnostics_CoreLinkNotes(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	usePlantLocation(t, chicago)

	h, _ := newTestHandlers(t)
	eng := h.orchestration.(*stubEngine)
	now := time.Now()
	old := time.Date(2026, 10, 9, 14, 5, 0, 0, time.UTC) // 09:05 CDT
	eng.statusCoreLink = stubCoreLink{
		ackLocal:  now.Add(-5 * time.Second),
		ackServer: now.Add(-5 * time.Second).Add(-1500 * time.Millisecond),
		received:  map[string]time.Time{protocol.FeedCatalog: old},
		confirmed: map[string]time.Time{protocol.FeedContainment: now.Add(-30 * time.Second), protocol.FeedNodes: old},
	}
	cases := map[string]string{
		protocol.FeedContainment: "current",
		protocol.FeedNodes:       "as of 09:05",
		protocol.FeedCatalog:     "as of 09:05", // received, never confirmed
		protocol.FeedScene:       "No data from Core yet",
		protocol.FeedRefusals:    "No data from Core yet",
	}
	for key, want := range cases {
		if got := coreLinkFeedNote(eng, key, now); got != want {
			t.Errorf("%s note = %q, want %q", key, got, want)
		}
	}

	view := h.diagnosticsCoreLink()
	if view == nil {
		t.Fatal("diagnosticsCoreLink = nil with an engine that answers /status")
	}
	for _, part := range []string{"Core clock offset about -1.5 s", "last ack 5 s ago", "expired drops "} {
		if !strings.Contains(view.Summary, part) {
			t.Errorf("summary %q missing %q", view.Summary, part)
		}
	}

	tmpl := template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	var buf bytes.Buffer
	testutil.MustNoErr(t, tmpl.ExecuteTemplate(&buf, "diagnostics.html", map[string]any{"Page": "logs", "CoreLink": view}), "render diagnostics.html")
	for _, needle := range []string{"Core clock offset about -1.5 s", "nodes: as of 09:05", "scene: No data from Core yet"} {
		if !strings.Contains(buf.String(), needle) {
			t.Errorf("rendered Diagnostics missing %q", needle)
		}
	}
}

// TestDiagnostics_ShowsTheRunningBuild: the Logs page names the version and
// commit WithBuild records, and shows no stamp when there is none.
func TestDiagnostics_ShowsTheRunningBuild(t *testing.T) {
	t.Parallel()
	h := &Handlers{}
	WithBuild("v0.1.0", "1a2b3c4d")(h)
	tmpl := template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	render := func(version, commit string) string {
		var buf bytes.Buffer
		data := map[string]any{"Page": "logs", "BuildVersion": version, "BuildCommit": commit}
		testutil.MustNoErr(t, tmpl.ExecuteTemplate(&buf, "diagnostics.html", data), "render diagnostics.html")
		return buf.String()
	}
	if got := render(h.buildVersion, h.buildCommit); !strings.Contains(got, "v0.1.0 &middot; 1a2b3c4d") {
		t.Error("the Logs page does not show the running build v0.1.0 · 1a2b3c4d")
	}
	if got := render("", ""); strings.Contains(got, "The running build") {
		t.Error("the Logs page shows a build stamp with no build recorded")
	}
}

// TestDiagnostics_ShowsTheStationLog: the Logs page's Station log card shows
// the shipper's state, era, Core's applied row and how far behind, with a red
// chip and the words "counts are not reaching Core" in a state where none
// does; no card without a shipper.
func TestDiagnostics_ShowsTheStationLog(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	eng := h.orchestration.(*stubEngine)
	tmpl := template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	render := func() string {
		var buf bytes.Buffer
		data := map[string]any{"Page": "logs", "StationLog": h.diagnosticsStationLog()}
		testutil.MustNoErr(t, tmpl.ExecuteTemplate(&buf, "diagnostics.html", data), "render diagnostics.html")
		return buf.String()
	}
	if got := render(); strings.Contains(got, "data-station-log") {
		t.Error("the Logs page shows a Station log card with no shipper")
	}
	for _, c := range []struct {
		st    logship.Status
		wants []string
	}{
		{logship.Status{State: logship.StateShipping, Says: "shipping: Core holds the log through row 40, 2 behind",
			Era: 1, Head: 42, CoreEra: 1, Applied: 40, Behind: 2},
			[]string{`chip chip-ok">Reaching Core`, "shipping: Core holds the log through row 40, 2 behind",
				"State: shipping | Era: 1 | Core holds through row: 40 | Behind: 2"}},
		{logship.Status{State: logship.StateEra, Says: "counts are not reaching Core: Core is in era 3 and this Edge writes in era 2, and Core names no row to move from",
			Era: 2, Head: 12, CoreEra: 3, Applied: 2},
			[]string{`chip chip-err">Not reaching Core`, "counts are not reaching Core: Core is in era 3",
				"State: era | Era: 2 | Core holds through row: 2 | Behind: 0"}},
		{logship.Status{State: logship.StateStarting, Says: "waiting for Core's first answer naming the log; nothing is sent before it", Era: 1},
			[]string{`chip chip-muted">Starting`, "waiting for Core&#39;s first answer naming the log"}},
	} {
		st := c.st
		eng.statusStationLog = &st
		got := render()
		for _, want := range c.wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: the Station log card is missing %q", c.st.State, want)
			}
		}
	}
}

// TestCoreLinkSummary_BeforeAck: no ack yet says so, and still shows drops
// and the acks ignored (a restart's leftovers come before its first ack).
func TestCoreLinkSummary_BeforeAck(t *testing.T) {
	t.Parallel()
	got := coreLinkSummary(coreLinkStatus{ExpiredDrops: 4, IgnoredAcks: 2})
	if got != "No heartbeat ack from Core yet | expired drops 4 | ignored acks 2" {
		t.Errorf("summary = %q", got)
	}
}

// TestAsOfCopies_Characterised pins what each of the Edge's as-of copies says
// for the same feed times. All five call corecopy.CurrentAt (binsAsOf,
// stampStationCatalog, containmentAsOf, coreLinkFeedNote, and the copies'
// own crossingsLocked, pinned in corecopy). A copy that arrived
// just now on top of an old confirmation is current to both the station and
// Diagnostics; one a restart read back is old to both at any age. The Production
// page draws no bin from what the others call old.
func TestAsOfCopies_Characterised(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	old := now.Add(-corecopy.FeedAsOfAfter - time.Second)
	fresh := now.Add(-corecopy.FeedAsOfAfter + time.Second)
	cases := []struct {
		name                string
		received, confirmed time.Time
		restored            bool
		// stale is the station screens' verdict; linkStale is Diagnostics'.
		stale, linkStale bool
	}{
		{"confirmed recently over an old arrival", old, fresh, false, false, false},
		{"arrived recently, never confirmed", fresh, time.Time{}, false, false, false},
		{"arrived long ago, never confirmed", old, time.Time{}, false, true, true},
		{"old arrival, old confirmation", old, old, false, true, true},
		{"arrived recently over an old confirmation", fresh, old, false, false, false},
		{"a restart's, confirmed recently", old, fresh, true, true, true},
	}
	for _, c := range cases {
		held := engine.NodeBinsState{Held: true, ReceivedAt: c.received, ConfirmedAt: c.confirmed, Restored: c.restored,
			Rows: map[string]protocol.NodeBinsRow{"SYN-1": {Node: "SYN-1", Occupied: true, BinID: 7}}}
		gotBins := binsAsOf(held, now) != nil
		drawn := []domain.OperatorStationView{{Nodes: []domain.StationNodeView{{Node: processes.Node{CoreNodeName: "SYN-1"}}}}}
		enrichViewBinState(held, now, drawn)
		if (drawn[0].Nodes[0].BinState == nil) != c.stale {
			t.Errorf("%s: the Production page draws %+v, want no bin: %v", c.name, drawn[0].Nodes[0].BinState, c.stale)
		}
		v := &domain.OperatorStationView{}
		stampStationCatalog(catalogFeedFake{received: c.received, confirmed: c.confirmed, restored: c.restored, speaks: true}, v, now)
		gotCatalog := v.Catalog != nil && v.Catalog.AsOf != nil
		gotContainment := containmentAsOf(&engine.ContainmentState{ReceivedAt: c.received, ConfirmedAt: c.confirmed, Restored: c.restored}, now) != ""
		eng := &stubEngine{statusCoreLink: stubCoreLink{
			received:  map[string]time.Time{protocol.FeedBins: c.received},
			confirmed: map[string]time.Time{protocol.FeedBins: c.confirmed},
			restored:  c.restored,
		}}
		gotLink := strings.HasPrefix(coreLinkFeedNote(eng, protocol.FeedBins, now), "as of")
		if gotBins != c.stale || gotCatalog != c.stale || gotContainment != c.stale {
			t.Errorf("%s: bins %v catalog %v containment %v, want all %v", c.name, gotBins, gotCatalog, gotContainment, c.stale)
		}
		if gotLink != c.linkStale {
			t.Errorf("%s: Diagnostics as-of %v, want %v", c.name, gotLink, c.linkStale)
		}
	}
}

// TestCoreLink_ListsEveryFeed: /status and Diagnostics list every feed, in
// protocol.AllFeeds order, from the engine's feed descriptor.
func TestCoreLink_ListsEveryFeed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	eng := &stubEngine{statusCoreLink: stubCoreLink{
		received: map[string]time.Time{protocol.FeedBins: now.Add(-time.Second)},
	}}
	s := readCoreLink(eng, now)
	var lines []string
	for _, key := range coreLinkFeeds {
		lines = append(lines, key+": "+coreLinkFeedNote(eng, key, now))
	}
	all := protocol.AllFeeds()
	if strings.Join(coreLinkFeeds, ",") != strings.Join(all, ",") {
		t.Errorf("Core-link feeds = %v, want %v", coreLinkFeeds, all)
	}
	for _, key := range all {
		if _, ok := s.FeedConfirmedAgeSeconds[key]; !ok {
			t.Errorf("/status feed_confirmed_age_seconds has no %s", key)
		}
	}
	if !slices.Contains(lines, "bins: current") {
		t.Errorf("Diagnostics' feed lines = %q, want one %q", lines, "bins: current")
	}
}
