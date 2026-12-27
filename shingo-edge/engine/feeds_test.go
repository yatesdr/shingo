package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/corecopy"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// Whether Core speaks feeds is read off the ack's Feeds map: nil is an older
// Core, and the Edge keeps its own timers for it; {} is a newer Core that was
// asked about nothing. Before the first ack the Edge assumes the older Core.
func TestOnCoreAck_CoreSpeaksFeeds(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	if e.CoreSpeaksFeeds() {
		t.Fatal("before any ack: CoreSpeaksFeeds = true, want false")
	}
	cases := []struct {
		name  string
		feeds map[string]string
		want  bool
	}{
		{"newer Core, empty map", map[string]string{}, true},
		{"older Core, no map", nil, false},
		{"newer Core again", map[string]string{protocol.FeedCatalog: "c1"}, true},
	}
	for _, c := range cases {
		e.OnCoreAck(&protocol.EdgeHeartbeatAck{ServerTS: time.Now().UTC(), Feeds: c.feeds})
		if got := e.CoreSpeaksFeeds(); got != c.want {
			t.Errorf("%s: CoreSpeaksFeeds = %v, want %v", c.name, got, c.want)
		}
	}
}

// Only an equal digest confirms. A different one, or a key Core left out
// because it could not read it, leaves the confirmation where it was.
func TestOnCoreAck_ConfirmsOnlyAnEqualDigest(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	e.copies.Hold(protocol.FeedCatalog, "c1", "")
	if _, confirmed, _ := e.FeedTimes(protocol.FeedCatalog); !confirmed.IsZero() {
		t.Fatalf("confirmed before any ack: %v", confirmed)
	}

	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedCatalog: "c2"}})
	if _, confirmed, _ := e.FeedTimes(protocol.FeedCatalog); !confirmed.IsZero() {
		t.Errorf("a different digest confirmed the copy at %v", confirmed)
	}
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	if _, confirmed, _ := e.FeedTimes(protocol.FeedCatalog); !confirmed.IsZero() {
		t.Errorf("a key Core left out confirmed the copy at %v", confirmed)
	}
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedCatalog: "c1"}})
	if _, confirmed, _ := e.FeedTimes(protocol.FeedCatalog); confirmed.IsZero() {
		t.Error("an equal digest did not confirm the copy")
	}
}

// A restart keeps a digest only where the data it names is kept beside it: the
// containment, bins and node list copies, and the catalog, whose rows are in
// their own table. The scene keeps its times alone: its revision is the stored
// map's, and one kept here would outlive the map.
func TestFeedCopies_SurviveARestartOnlyWhereTheDataDoes(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	first.copies.Hold(protocol.FeedContainment, "k1", `{"digest":"k1"}`)
	first.copies.Hold(protocol.FeedCatalog, "c1", "")
	first.copies.Hold(protocol.FeedNodes, "n1", `{"digest":"n1"}`)
	first.copies.Hold(protocol.FeedScene, "s1", "")
	first.copies.Hold(protocol.FeedBins, "b1", `{"digest":"b1"}`)

	second := restartedEdge(t, first)
	cases := []struct {
		key        string
		wantDigest string
	}{
		{protocol.FeedContainment, "k1"},
		{protocol.FeedCatalog, "c1"},
		{protocol.FeedNodes, "n1"},
		{protocol.FeedScene, ""},
		{protocol.FeedBins, "b1"},
	}
	for _, c := range cases {
		if got := second.copies.Digest(c.key); got != c.wantDigest {
			t.Errorf("%s after restart: digest %q, want %q", c.key, got, c.wantDigest)
		}
		if received, _, _ := second.FeedTimes(c.key); received.IsZero() {
			t.Errorf("%s after restart: received time lost", c.key)
		}
	}
	if got := second.copies.Containment(); got == nil || got.Digest != "k1" {
		t.Errorf("containment copy after restart = %+v, want the one kept, k1", got)
	}
}

// TestFeedCopies_ABodyThatCannotBeReadIsDroppedWithItsDigest: the Edge starts
// on a kept copy it cannot read, one cut off or one shaped as another version
// shapes it, holding nothing of the feed and quoting no digest for it, so Core
// sends it whole. Quoting the digest would tell Core the Edge has it.
func TestFeedCopies_ABodyThatCannotBeReadIsDroppedWithItsDigest(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, feed, body string }{
		{"the bins, cut off", protocol.FeedBins, `{"digest":"b1","rows":[{"node":"SYN-A1","occ`},
		{"the bins, rows by name", protocol.FeedBins, `{"digest":"b1","rows":{"SYN-A1":{"occupied":true}}}`},
		{"the bins, no body", protocol.FeedBins, ""},
		{"containment, cut off", protocol.FeedContainment, `{"digest":"k1","flags":[`},
		{"containment, flags by part", protocol.FeedContainment, `{"digest":"k1","flags":{"PART-A":"burr"}}`},
		{"the node list, cut off", protocol.FeedNodes, `{"digest":"n1","nodes":[{"name":"SYN-A1"},{"na`},
		{"the node list, nodes by name", protocol.FeedNodes, `{"digest":"n1","nodes":{"SYN-A1":{}},"payload_bin_types":[]}`},
	} {
		db := testEngineDB(t)
		eng := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
		eng.copies.Hold(c.feed, "whole", c.body)

		again := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
		again.Start()
		if again.LocalNodeBins().Held {
			t.Errorf("%s: a copy is held", c.name)
		}
		if _, held := again.LocalContainment(); held {
			t.Errorf("%s: a containment copy is held", c.name)
		}
		if n := len(again.CoreNodes()); n != 0 || again.payloadBinTypesKnown() {
			t.Errorf("%s: %d nodes are held, the carrier lists known: %v", c.name, n, again.payloadBinTypesKnown())
		}
		if got := again.FeedDigests()[c.feed]; got != "" {
			t.Errorf("%s: the heartbeat quotes %q, want none", c.name, got)
		}
		again.Stop()
	}
}

// TestFeedCopies_AnotherBuildsCopyIsShownAndAskedForAgain: a copy the build
// before this one kept is shown after the restart that installs this one, and
// its digest is not quoted: a build that reads one more field of the feed than
// the last did would find it missing in the copy, and Core, told the digest is
// held, would not send it.
func TestFeedCopies_AnotherBuildsCopyIsShownAndAskedForAgain(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	first := testEngine(t, db)
	first.copies = newCoreCopies(first, "v0.1.0")
	testutil.MustNoErr(t, pushBins(first, occupiedRow("SYN-A1", 7301, 1)), "Core's bins")
	first.copies.Hold(protocol.FeedCatalog, "c1", "")

	for _, c := range []struct {
		build  string
		quoted bool
	}{{"v0.1.0", true}, {"v0.1.1", false}} {
		eng := testEngine(t, db)
		eng.copies = newCoreCopies(eng, c.build)
		eng.copies.Load()
		if got := eng.LocalNodeBins().Rows["SYN-A1"].BinID; got != 7301 {
			t.Errorf("%s on v0.1.0's copy draws bin %d at SYN-A1, want 7301", c.build, got)
		}
		for _, feed := range []string{protocol.FeedBins, protocol.FeedCatalog} {
			if got := eng.FeedDigests()[feed]; (got != "") != c.quoted {
				t.Errorf("%s on v0.1.0's copy quotes %q for %s, want it quoted: %v", c.build, got, feed, c.quoted)
			}
		}
	}
}

// keptCopy is feed's row in db's feed_copy.
func keptCopy(t *testing.T, db *store.DB, feed string) store.FeedCopy {
	t.Helper()
	rows, err := db.ListFeedCopies()
	testutil.MustNoErr(t, err, "list feed copies")
	i := slices.IndexFunc(rows, func(r store.FeedCopy) bool { return r.Feed == feed })
	if i < 0 {
		t.Fatalf("no %s row", feed)
	}
	return rows[i]
}

// TestOnCoreAck_ConfirmationWritesAreBounded: Core's confirmations alone are
// written on a run's first ack and then at most every five minutes, every
// feed's time in one write, so the held copies of a station that stops there
// are all as of one ack. Where a row is lost, the copies are written whole.
func TestOnCoreAck_ConfirmationWritesAreBounded(t *testing.T) {
	t.Parallel()
	db, counter := testEngineDBCounting(t)
	e := testEngine(t, db)
	ack := &protocol.EdgeHeartbeatAck{Feeds: map[string]string{}}
	for _, key := range corecopy.FeedKeys() {
		ack.Feeds[key] = key + "-1"
		e.copies.Hold(key, key+"-1", "")
	}
	start, minute := time.Now(), 0
	e.feeds.now = func() time.Time { return start.Add(time.Duration(minute) * time.Minute) }

	kept := time.Time{}
	for minute = 0; minute <= 11; minute++ {
		if minute == 10 {
			_, err := db.Exec(`DELETE FROM feed_copy WHERE feed = ?`, protocol.FeedCatalog)
			testutil.MustNoErr(t, err, "lose a row")
		}
		counter.Reset()
		e.OnCoreAck(ack)
		writes := 0
		for _, stmt := range counter.Drain() {
			s := strings.TrimSpace(stmt)
			if strings.HasPrefix(s, "UPDATE feed_copy") || strings.HasPrefix(s, "INSERT INTO feed_copy") {
				writes++
			}
		}
		want := 0
		switch minute {
		case 0:
			want, kept = 2, e.feeds.now() // the first ack also keeps Core's word on itself (corelink)
		case 5:
			want, kept = 1, e.feeds.now()
		case 10:
			want, kept = 1+len(corecopy.FeedKeys()), e.feeds.now() // each written whole, for the lost row
		}
		if writes != want {
			t.Errorf("minute %d: the ack wrote feed_copy %d times, want %d", minute, writes, want)
		}
		for _, key := range corecopy.FeedKeys() {
			if got := keptCopy(t, db, key).ConfirmedAt; !got.Equal(kept) {
				t.Errorf("minute %d: %s is kept as confirmed at %v, want %v", minute, key, got, kept)
			}
		}
	}
}

// TestOnCoreAck_AConfirmationWritesItsTimeAlone: a confirmation due to be kept
// leaves the body on disk as it stands, and a restart reads the new time. Where
// the row is not the copy Core confirmed (its save failed, so an older copy or
// none is there), the copy is written whole: a time beside another copy's body
// would date a copy Core never confirmed then.
func TestOnCoreAck_AConfirmationWritesItsTimeAlone(t *testing.T) {
	t.Parallel()
	const held, saved = `{"digest":"k1"}`, `{"digest":"k1","is":"as saved"}`
	for _, c := range []struct {
		name, disk string
		want       string
	}{
		{"the row is the copy", `UPDATE feed_copy SET body='` + saved + `' WHERE feed=?`, saved},
		{"the row is an older copy", `UPDATE feed_copy SET digest='k0', body='{"digest":"k0"}' WHERE feed=?`, held},
		{"there is no row", `DELETE FROM feed_copy WHERE feed=?`, held},
	} {
		db := testEngineDB(t)
		e := testEngine(t, db)
		e.copies.Hold(protocol.FeedContainment, "k1", held)
		_, err := db.Exec(c.disk, protocol.FeedContainment)
		testutil.MustNoErr(t, err, c.name)
		e.feeds.now = func() time.Time { return time.Now().Add(5 * time.Minute) } // when a confirmation is due to be kept
		e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedContainment: "k1"}})

		again := testEngine(t, db)
		again.copies.Load()
		if digest, body := again.copies.Digest(protocol.FeedContainment), keptCopy(t, db, protocol.FeedContainment).Body; digest != "k1" || body != c.want {
			t.Errorf("%s: a restart reads %q with %s, want k1 with %s", c.name, digest, body, c.want)
		}
		_, before, _ := e.FeedTimes(protocol.FeedContainment)
		if _, after, _ := again.FeedTimes(protocol.FeedContainment); after.IsZero() || !after.Equal(before) {
			t.Errorf("%s: a restart reads the confirmation at %v, want %v", c.name, after, before)
		}
	}
}

// The Edge's resend guard for the keys it owns follows Core's rule: the same
// digest inside two minutes is held back, three sends in a row flag the key,
// and Core quoting it back clears the flag.
func TestSendDue_GuardAndFlag(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	const key = "claims:PR1"
	if !e.sendDue(key, "d1", "") {
		t.Fatal("first send: held back")
	}
	if e.sendDue(key, "d1", "") {
		t.Error("same digest inside the guard: sent")
	}
	if !e.sendDue(key, "d2", "") || !e.sendDue(key, "d3", "") {
		t.Fatal("new digests: held back")
	}
	if got := e.FeedFlags(); len(got) != 1 || got[0] != "claims:PR1 not converging: sent 3 times" {
		t.Errorf("flags after three sends = %v", got)
	}
	e.converged(key)
	if got := e.FeedFlags(); len(got) != 0 {
		t.Errorf("flags after convergence = %v, want none", got)
	}
}

// A key whose value moves on every heartbeat, with Core quoting back each
// previous send, is converging: no flag. Core still quoting the first digest
// while three new ones go out is the stuck case and flags.
func TestSendDue_StreakEndsWhenCoreHoldsTheLastSend(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	const key = "claims:PR1"
	quoted := "d0"
	for _, d := range []string{"d1", "d2", "d3", "d4"} {
		if !e.sendDue(key, d, quoted) {
			t.Fatalf("%s held back with Core holding %s", d, quoted)
		}
		quoted = d // Core took it before the next ack
	}
	if got := e.FeedFlags(); len(got) != 0 {
		t.Errorf("flags = %v after four sends Core took, want none", got)
	}
	for _, d := range []string{"d5", "d6", "d7"} {
		e.sendDue(key, d, "d4")
	}
	if got := e.FeedFlags(); len(got) != 1 || got[0] != "claims:PR1 not converging: sent 3 times" {
		t.Errorf("Core stuck on d4: flags = %v, want the not-converging flag", got)
	}
}

// TestSendDue_FollowsTheBookClock: the Edge's resend guard reads the feed
// book's clock (feeds.now), as Core's compare reads its own, not the wall
// clock. Run the book's clock past the guard and the same digest goes again;
// on the wall clock the second send would still be held back.
func TestSendDue_FollowsTheBookClock(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	clock := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	e.feeds.now = func() time.Time { return clock }
	const key = "claims:PR1"
	if !e.sendDue(key, "d1", "") {
		t.Fatal("first send: held back")
	}
	clock = clock.Add(time.Minute)
	if e.sendDue(key, "d1", "") {
		t.Error("one book minute later: sent, want held back by the guard")
	}
	clock = clock.Add(time.Minute + time.Second)
	if !e.sendDue(key, "d1", "") {
		t.Error("the book's clock past the guard: held back, want a send")
	}
}

// TestOnCoreAck_StampsTheEdgeClock: an ack is stamped with this Edge's clock
// and carries Core's, so with the Edge's clock run ahead of or behind Core's
// the pair LastCoreAck returns differs by exactly the shift — the offset
// /status reports (www/core_link_status.go). Injected because the rig cannot
// shift one container's wall clock.
func TestOnCoreAck_StampsTheEdgeClock(t *testing.T) {
	t.Parallel()
	coreNow := time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)
	for _, shift := range []time.Duration{0, 2 * time.Minute, 6 * time.Minute, -2 * time.Minute} {
		e := testEngine(t, testEngineDB(t))
		e.feeds.now = func() time.Time { return coreNow.Add(shift) }
		e.OnCoreAck(&protocol.EdgeHeartbeatAck{ServerTS: coreNow, Feeds: map[string]string{}})
		local, server := e.LastCoreAck()
		if !local.Equal(coreNow.Add(shift)) || !server.Equal(coreNow) {
			t.Errorf("shift %v: ack stamped local %v, server %v; want %v and %v", shift, local, server, coreNow.Add(shift), coreNow)
		}
		if got := server.Sub(local); got != -shift {
			t.Errorf("shift %v: server - local = %v, want %v", shift, got, -shift)
		}
	}
}

// TestOnCoreAck_ItReadsItsClockOffAPromptAnswer: an ack that comes within two
// seconds of its heartbeat gives this Edge's clock less Core's, out by half the
// trip at most, whichever way the clock is out. One that comes later (its
// heartbeat waited) leaves the last reading, and so does one that answers a
// heartbeat already overtaken; a run that has had none has no reading.
func TestOnCoreAck_ItReadsItsClockOffAPromptAnswer(t *testing.T) {
	t.Parallel()
	for _, shift := range []time.Duration{0, 40 * time.Second, -40 * time.Second} {
		core := time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)
		e := testEngine(t, testEngineDB(t))
		e.feeds.now = func() time.Time { return core.Add(shift) }
		last := "none"
		for i, s := range []struct {
			say        string
			there      time.Duration // on its way to Core
			back       time.Duration // the ack's
			overtaken  bool          // a later heartbeat's ack is taken first
			from, till time.Duration // the reading, less the shift; both 0 for the last one
		}{
			{say: "late, and no reading yet", there: 31 * time.Second, back: 100 * time.Millisecond},
			{say: "at once", from: 0, till: time.Millisecond},
			{say: "a second there", there: time.Second, from: -500 * time.Millisecond, till: -499 * time.Millisecond},
			{say: "two seconds back", back: 2 * time.Second, from: time.Second, till: 1001 * time.Millisecond},
			{say: "just over two seconds", there: time.Second, back: 1001 * time.Millisecond},
			{say: "31 s there", there: 31 * time.Second, back: 100 * time.Millisecond},
			{say: "31 s back", there: 100 * time.Millisecond, back: 31 * time.Second},
			{say: "overtaken", there: time.Second, overtaken: true, from: 0, till: time.Millisecond},
		} {
			id := fmt.Sprint(i)
			e.SentToCore(protocol.SubjectEdgeHeartbeat, id)
			core = core.Add(s.there)
			ack := &protocol.EdgeHeartbeatAck{ServerTS: core, Feeds: map[string]string{}}
			core = core.Add(s.back)
			if s.overtaken {
				e.SentToCore(protocol.SubjectEdgeHeartbeat, "later")
				if e.TakeCoreAnswer(protocol.SubjectEdgeHeartbeatAck, "later") {
					e.OnCoreAck(&protocol.EdgeHeartbeatAck{ServerTS: core, Feeds: map[string]string{}})
				}
			}
			if e.TakeCoreAnswer(protocol.SubjectEdgeHeartbeatAck, id) {
				e.OnCoreAck(ack)
			}
			got := "none"
			if ms := e.ClockOffsetMS(); ms != nil {
				got = (time.Duration(*ms) * time.Millisecond).String()
				off := time.Duration(*ms)*time.Millisecond - shift
				if s.from != s.till && (off < s.from || off > s.till) {
					t.Errorf("a clock %v off, %s: read as %v off, want %v to %v", shift, s.say, off+shift, shift+s.from, shift+s.till)
				}
			}
			if s.from == s.till && got != last {
				t.Errorf("a clock %v off, %s: the reading went from %s to %s, want it left", shift, s.say, last, got)
			}
			last = got
			core = core.Add(time.Minute)
		}
	}
}

// TestOnCoreAck_TellsTheObserverAfterTheAckMoved: the observer is told once
// per ack, after LastCoreAck holds the ack it is told about, and with the
// book's lock free (it reads LastCoreAck itself); removed, it is told nothing.
func TestOnCoreAck_TellsTheObserverAfterTheAckMoved(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	at := time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)
	e.feeds.now = func() time.Time { return at }
	var seen []time.Time
	e.SetCoreAckObserver(func() {
		local, _ := e.LastCoreAck()
		seen = append(seen, local)
	})
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	at = at.Add(time.Minute)
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	want := []time.Time{time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC), time.Date(2026, 11, 14, 9, 1, 0, 0, time.UTC)}
	if len(seen) != 2 || !seen[0].Equal(want[0]) || !seen[1].Equal(want[1]) {
		t.Fatalf("the observer saw %v, want each ack's own time %v", seen, want)
	}
	e.SetCoreAckObserver(nil)
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	if len(seen) != 2 {
		t.Errorf("a removed observer was told %d more times", len(seen)-2)
	}
}

// TestCoreLink_WritesOneRowPerChange: the first ack writes Core heard; acks
// after it write nothing; a heartbeat tick past corecopy.FeedAsOfAfter since
// the last ack writes Core not heard once, naming that ack; the next ack, heard
// again.
func TestCoreLink_WritesOneRowPerChange(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	e := testEngine(t, db)
	at := time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)
	e.feeds.now = func() time.Time { return at }
	kinds := func() []string {
		var out []string
		for _, r := range logRows(t, db) {
			if r.Kind == string(stationlog.KindCoreHeard) || r.Kind == string(stationlog.KindCoreNotHeard) {
				out = append(out, r.Kind)
			}
		}
		return out
	}
	e.ageFeeds()
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	at = at.Add(time.Minute)
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	e.ageFeeds()
	at = at.Add(corecopy.FeedAsOfAfter + time.Second)
	e.ageFeeds()
	e.ageFeeds()
	e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	want := "core_heard,core_not_heard,core_heard"
	if got := strings.Join(kinds(), ","); got != want {
		t.Errorf("the link's rows: %s, want %s", got, want)
	}
	var link stationlog.Link
	lastOf(t, db, stationlog.KindCoreNotHeard, &link)
	if link.LastAck != stationlog.Stamp(time.Date(2026, 11, 14, 9, 1, 0, 0, time.UTC)) {
		t.Errorf("Core not heard names the ack %q, want the last one, 09:01", link.LastAck)
	}
}

// The station's name is the one the last ack that carried it named: nothing
// before the first such ack, kept through an ack that carries none (an older
// Core, or no registry answer), "" when Core holds none, and a new one when
// Core renames the station.
func TestOnCoreAck_HoldsTheStationName(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	name := func(s string) *string { return &s }
	steps := []struct {
		say  string
		sent *string
		want string
	}{
		{"an ack with no name before any", nil, ""},
		{"the name", name("EDGE 7"), "EDGE 7"},
		{"an ack with no name keeps it", nil, "EDGE 7"},
		{"the same name again", name("EDGE 7"), "EDGE 7"},
		{"a rename on Core", name("PRESS 4 EDGE"), "PRESS 4 EDGE"},
		{"Core holding none", name(""), ""},
		{"an ack with no name after none", nil, ""},
	}
	if got := e.StationName(); got != "" {
		t.Fatalf("before any ack: StationName = %q, want none", got)
	}
	for _, s := range steps {
		e.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, DisplayName: s.sent})
		if got := e.StationName(); got != s.want {
			t.Errorf("%s: StationName = %q, want %q", s.say, got, s.want)
		}
	}
}

// TestTakeCoreAnswer_OnlyThisProcesssRecentAsksInOrder walks one Edge's
// heartbeats and registers through the gate, on its feed clock. An answer is
// taken when it names an ask this process sent, of the subject it answers,
// still kept; for an ack, sent within corecopy.ActableAckWithin; and no answer
// of its kind to a later ask was taken. Every other is counted.
func TestTakeCoreAnswer_OnlyThisProcesssRecentAsksInOrder(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	e.feeds.now = func() time.Time { return at }
	const ack, registered = protocol.SubjectEdgeHeartbeatAck, protocol.SubjectEdgeRegistered
	e.SentToCore(protocol.SubjectEdgeRegister, "reg-boot")
	e.SentToCore(protocol.SubjectEdgeHeartbeat, "hb-boot")
	e.SentToCore(protocol.SubjectNodeListRequest, "ask-not-kept")
	at = at.Add(60 * time.Second)
	e.SentToCore(protocol.SubjectEdgeHeartbeat, "hb-1")
	at = at.Add(2 * time.Second)

	steps := []struct {
		say           string
		answer, corID string
		at            time.Duration // the clock moved before this answer
		want          bool
	}{
		{"an empty CorID (no Core on main sends one)", ack, "", 0, false},
		{"an ack the last process's heartbeat drew", ack, "hb-last-process", 0, false},
		{"a registered reply the last process's register drew", registered, "reg-last-process", 0, false},
		{"an ack naming a register", ack, "reg-boot", 0, false},
		{"a registered reply naming a heartbeat", registered, "hb-boot", 0, false},
		{"an answer to a subject the gate does not keep", ack, "ask-not-kept", 0, false},
		{"the boot's registered reply", registered, "reg-boot", 0, true},
		{"the boot heartbeat's ack, 62 s after it went", ack, "hb-boot", 0, true},
		{"the next heartbeat's ack", ack, "hb-1", 0, true},
		{"Core's second ack to that heartbeat", ack, "hb-1", 0, true},
		{"the boot heartbeat's ack again, after a later one's", ack, "hb-boot", 0, false},
		{"the boot's registered reply again", registered, "reg-boot", 0, true},
		{"the newest heartbeat's ack read past corecopy.ActableAckWithin", ack, "hb-1", corecopy.ActableAckWithin, false},
		{"the boot's registered reply read as late", registered, "reg-boot", 0, true},
	}
	ignored := int64(0)
	for _, s := range steps {
		at = at.Add(s.at)
		if got := e.TakeCoreAnswer(s.answer, s.corID); got != s.want {
			t.Errorf("%s: taken = %v, want %v", s.say, got, s.want)
		}
		if !s.want {
			ignored++
		}
		if got := e.IgnoredCoreAnswers(); got != ignored {
			t.Errorf("%s: %d answers counted ignored, want %d", s.say, got, ignored)
		}
	}

	// The ring keeps coreAsksKept asks: past that many newer ones, the
	// boot's register is not kept and its reply is ignored like a leftover.
	for i := 0; i < coreAsksKept; i++ {
		e.SentToCore(protocol.SubjectEdgeHeartbeat, fmt.Sprintf("hb-later-%d", i))
	}
	if e.TakeCoreAnswer(registered, "reg-boot") {
		t.Errorf("the boot's registered reply was taken after %d newer asks pushed its register out", coreAsksKept)
	}
	if !e.TakeCoreAnswer(ack, fmt.Sprintf("hb-later-%d", coreAsksKept-1)) {
		t.Error("the newest heartbeat's ack was not taken")
	}
}

// The first ack after more than four minutes without one reconciles orders;
// acks a minute apart do not, and the first ack since boot does not.
func TestOnCoreAck_GapReconciles(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	runs := 0
	e.feeds.reconcile = func() error { runs++; return nil }
	ack := &protocol.EdgeHeartbeatAck{Feeds: map[string]string{}}

	e.OnCoreAck(ack)
	if runs != 0 {
		t.Fatalf("first ack since boot reconciled (%d)", runs)
	}
	e.OnCoreAck(ack)
	if runs != 0 {
		t.Fatalf("ack right after the last reconciled (%d)", runs)
	}
	e.feeds.now = func() time.Time { return time.Now().Add(feedAckGap + time.Second) }
	e.OnCoreAck(ack)
	if runs != 1 {
		t.Errorf("ack after a gap: reconciles = %d, want 1", runs)
	}
	e.OnCoreAck(ack)
	if runs != 1 {
		t.Errorf("ack after the gap ack: reconciles = %d, want still 1", runs)
	}
}

// Core quotes what it held when it answered, and more may have been sent
// since: a quote of a send made since the last one Core proved ends the streak,
// up to the newest 256 of them. The same rule as Core's (protocol/resend).
func TestSendDue_AQuoteOfAnOlderSendConverges(t *testing.T) {
	t.Parallel()
	const key = "claims:PR1"
	cases := []struct {
		sends, quoted int
		kept          bool
	}{
		{3, 1, true}, {3, 2, true}, {3, 3, true}, {22, 1, true},
		{256, 1, true}, {257, 1, false}, {257, 2, true}, {300, 44, false}, {300, 45, true},
	}
	db := testEngineDB(t)
	for _, c := range cases {
		e := testEngine(t, db)
		for i := 1; i <= c.sends; i++ {
			e.sendDue(key, fmt.Sprintf("d%d", i), "")
		}
		if len(e.FeedFlags()) != 1 {
			t.Fatalf("fixture: %d sends never quoted back, flags %v", c.sends, e.FeedFlags())
		}
		if !e.sendDue(key, "next", fmt.Sprintf("d%d", c.quoted)) {
			t.Fatalf("%d sends, quote %d: the newer value was held back", c.sends, c.quoted)
		}
		if got := len(e.FeedFlags()) == 0; got != c.kept {
			t.Errorf("%d sends, then Core quotes send %d: converging %v, want %v", c.sends, c.quoted, got, c.kept)
		}
	}
}

// Core taking each copy one ack behind is converging.
func TestSendDue_CoreOneAckBehindIsNotFlagged(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	const key = "claims:PR1"
	for i, quoted := range []string{"d0", "d0", "d1", "d2", "d3", "d4"} {
		if !e.sendDue(key, fmt.Sprintf("d%d", i+1), quoted) {
			t.Fatalf("send %d held back", i+1)
		}
		if got := e.FeedFlags(); len(got) != 0 {
			t.Errorf("ack %d, Core one copy behind: flags = %v, want none", i+1, got)
		}
	}
}

// A Core frozen at one digest is believed once at most wherever that digest
// stands among the sends, never sent or empty: the third send flags.
func TestSendDue_AFrozenQuoteStillFlags(t *testing.T) {
	t.Parallel()
	const key = "claims:PR1"
	db := testEngineDB(t)
	for _, frozen := range []string{"", "never-sent", "d1", "d2"} {
		e := testEngine(t, db)
		e.sendDue(key, "d1", "")
		e.converged(key)
		e.sendDue(key, "d2", "d1")
		for i := 3; i <= 5; i++ {
			e.sendDue(key, fmt.Sprintf("d%d", i), frozen)
		}
		if got := e.FeedFlags(); len(got) != 1 {
			t.Errorf("Core frozen at %q: flags = %v, want the flag", frozen, got)
		}
	}
}

// The watch list a bins snapshot names ends the streak when it is any list
// sent since the last one proved, not only the newest.
func TestHeldByCore_AnOlderSendEndsTheStreak(t *testing.T) {
	t.Parallel()
	const key = "bins.watch"
	e := testEngine(t, testEngineDB(t))
	for _, d := range []string{"w1", "w2", "w3"} {
		e.sendDue(key, d, "")
	}
	e.heldByCore(key, "w2")
	if got := e.FeedFlags(); len(got) != 0 {
		t.Errorf("a snapshot answered w2 with w3 on its way: flags = %v, want none", got)
	}
	if e.sendDue(key, "w3", "w2") {
		t.Error("w3 is in flight: want it held back")
	}
}

// A Core that held what was sent and restarted is sent it at once, inside the
// guard, and that send is then in flight.
func TestSendDue_ARestartedCoreIsHealedAtOnce(t *testing.T) {
	t.Parallel()
	const key = "bins.watch"
	e := testEngine(t, testEngineDB(t))
	e.sendDue(key, "w1", "")
	e.heldByCore(key, "w1")
	if !e.sendDue(key, "w1", "") {
		t.Error("held, then quoted as nothing: want the same digest at once")
	}
	if e.sendDue(key, "w1", "") {
		t.Error("that copy in flight: want it held back")
	}
	if got := e.FeedFlags(); len(got) != 0 {
		t.Errorf("flags = %v, want none", got)
	}
}

// TestFeedFlags_CarryTheStartsSchemaDrift: the start's drift report is on the
// Edge's flag list, the one /status and Diagnostics read.
func TestFeedFlags_CarryTheStartsSchemaDrift(t *testing.T) {
	t.Parallel()
	path := testdb.Path(t)
	planted, err := store.OpenMigrated(path)
	testutil.MustNoErr(t, err, "open")
	_, err = planted.Exec(`ALTER TABLE orders ADD COLUMN by_hand TEXT`)
	testutil.MustNoErr(t, err, "drift")
	testutil.MustNoErr(t, planted.Close(), "close")

	db, err := store.Open(path)
	testutil.MustNoErr(t, err, "start")
	defer db.Close()
	const want = "schema drift: column orders.by_hand is in the database and not in this build's schema"
	if got := testEngine(t, db).FeedFlags(); len(got) != 1 || got[0] != want {
		t.Errorf("flags = %v, want %q", got, want)
	}
}
