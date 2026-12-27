//go:build docker

package messaging

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// binsFixture is three watched places and one unknown name: SMN_A1 holds a
// stocked tote cart, SMN_A2 a bare cart with nothing in it, LANE-1.SLOT-1 (a
// child named by its dotted name) an empty node, and GHOST no node at all.
type binsFixture struct {
	db           *store.DB
	full, base   int64 // bin ids
	a1, a2, slot int64 // node ids
	manifest     string
}

// The manifest is written as Postgres hands jsonb back, so the rows compare
// byte for byte.
func newBinsFixture(t *testing.T, db *store.DB) binsFixture {
	t.Helper()
	var tote, bare int64
	testutil.MustNoErr(t, db.DB.QueryRow(
		`INSERT INTO bin_types (code, description) VALUES ('TOTE', 'synthetic') RETURNING id`).Scan(&tote), "tote type")
	testutil.MustNoErr(t, db.DB.QueryRow(
		`INSERT INTO bin_types (code, description, bare_of) VALUES ('TOTE-BARE', 'synthetic', $1) RETURNING id`,
		tote).Scan(&bare), "bare type")
	node := func(name string, parent *int64) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true, ParentID: parent}
		testutil.MustNoErr(t, db.CreateNode(n), "create node "+name)
		return n
	}
	a1, a2 := node("SMN_A1", nil), node("SMN_A2", nil)
	lane := node("LANE-1", nil)
	slot := node("SLOT-1", &lane.ID)
	bin := func(label string, typ, nodeID int64) int64 {
		b := &bins.Bin{BinTypeID: typ, Label: label, NodeID: &nodeID, Status: "available"}
		testutil.MustNoErr(t, db.CreateBin(b), "create bin "+label)
		return b.ID
	}
	f := binsFixture{db: db, a1: a1.ID, a2: a2.ID, slot: slot.ID, manifest: `{"items": [{"part_number": "PART-A"}]}`}
	f.full = bin("TOTE-1", tote, a1.ID)
	testutil.MustNoErr(t, db.SetBinManifest(f.full, f.manifest, "PART-A", 40), "manifest")
	testutil.MustNoErr(t, db.ConfirmBinManifest(f.full, ""), "confirm")
	f.base = bin("TOTE-2", bare, a2.ID)
	return f
}

var binsFixtureNames = []string{"GHOST", "LANE-1.SLOT-1", "SMN_A1", "SMN_A2"}

func binsWatchList(t *testing.T, names ...string) *protocol.BinWatchList {
	t.Helper()
	d, err := protocol.BinWatchDigest(names)
	testutil.MustNoErr(t, err, "watch digest")
	return &protocol.BinWatchList{Digest: d, Nodes: names}
}

// wantRows is the fixture's snapshot rows: one row per name, sorted; the name
// Core does not know is unknown, the node with no bin empty, and each bin's
// row carries the bins at its node (one) and its generation (a new bin's, 1);
// the full its count for display (40), the bare cart, with no part, none.
func (f binsFixture) wantRows() []protocol.NodeBinsRow {
	count := 40
	return []protocol.NodeBinsRow{
		{Node: "GHOST", State: protocol.BinsStateUnknown},
		{Node: "LANE-1.SLOT-1", State: protocol.BinsStateEmpty},
		{Node: "SMN_A1", State: protocol.BinsStateOccupied, Occupied: true, Bins: 1, BinID: f.full, BinLabel: "TOTE-1",
			BinTypeCode: "TOTE", PayloadCode: "PART-A", Manifest: &f.manifest, ManifestConfirmed: true, Epoch: 1, Stocked: true,
			DisplayUOP: &count},
		{Node: "SMN_A2", State: protocol.BinsStateOccupied, Occupied: true, Bins: 1, BinID: f.base, BinLabel: "TOTE-2",
			BinTypeCode: "TOTE-BARE", Bare: true, Epoch: 1},
	}
}

// One build is one read snapshot of six statements — BEGIN (read only,
// repeatable read), every name at once, the orders inbound to every place,
// the bins at every place, the places' latest placements, COMMIT — and its
// value is the golden: the rows, no groups, the list it answers and the digest
// of exactly what is sent. (The name's five predates the placements' read.)
func TestBuildNodeBins_FiveStatementsWhateverTheListLength(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	f := newBinsFixture(t, db)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { cdb.Close() })
	svc := NewCoreDataService(cdb, &feedsPinResponder{}, service.EpochAnnounce{})
	list := binsWatchList(t, binsFixtureNames...)
	svc.bins.replace("edge.a", list)

	counter.Reset()
	snap, known, err := svc.buildNodeBins("edge.a")
	testutil.MustNoErr(t, err, "build")
	if !known {
		t.Fatal("known = false for an Edge whose list Core holds")
	}
	stmts := counter.Statements()
	if len(stmts) != 6 {
		t.Errorf("one build = %d statements, want 6:\n%v", len(stmts), stmts)
	}
	if len(stmts) == 6 {
		begin, orders, binsRead, stamps, commit := strings.ToLower(stmts[0]), stmts[2], stmts[3], stmts[4],
			strings.ToLower(stmts[5])
		if !strings.Contains(begin, "begin") || !strings.Contains(begin, "repeatable read") || !strings.Contains(begin, "read only") ||
			!strings.Contains(orders, "FROM orders") || !strings.Contains(binsRead, "FROM bins") ||
			!strings.Contains(stamps, "FROM bin_placements") || commit != "commit" {
			t.Errorf("the build is not one read-only snapshot reading orders, bins, then placements:\n%v", stmts)
		}
	}
	if snap.ListDigest != list.Digest {
		t.Errorf("list_digest = %q, want the list's %q", snap.ListDigest, list.Digest)
	}
	if !reflect.DeepEqual(snap.Rows, f.wantRows()) {
		t.Errorf("rows =\n %+v\nwant\n %+v", snap.Rows, f.wantRows())
	}
	d, err := protocol.NodeBinsDigest(*snap)
	testutil.MustNoErr(t, err, "digest")
	if snap.Digest != d {
		t.Errorf("snapshot digest %q, NodeBinsDigest of the value sent %q", snap.Digest, d)
	}
	want := fmt.Sprintf(`{"digest":%q,"list_digest":%q,"rows":[`+
		`{"node":"GHOST","state":"unknown","occupied":false,"manifest_confirmed":false,"stocked":false,"partial":false},`+
		`{"node":"LANE-1.SLOT-1","state":"empty","occupied":false,"manifest_confirmed":false,"stocked":false,"partial":false},`+
		`{"node":"SMN_A1","state":"occupied","occupied":true,"bins":1,"bin_id":%d,"bin_label":"TOTE-1","bin_type_code":"TOTE",`+
		`"payload_code":"PART-A","manifest":"{\"items\": [{\"part_number\": \"PART-A\"}]}",`+
		`"manifest_confirmed":true,"epoch":1,"stocked":true,"partial":false,"display_uop":40},`+
		`{"node":"SMN_A2","state":"occupied","occupied":true,"bins":1,"bin_id":%d,"bin_label":"TOTE-2","bin_type_code":"TOTE-BARE",`+
		`"bare":true,"manifest_confirmed":false,"epoch":1,"stocked":false,"partial":false}],"groups":[]}`,
		d, list.Digest, f.full, f.base)
	if got := renderTwiceCore(t, snap); got != want {
		t.Errorf("snapshot =\n  %s\nwant\n  %s", got, want)
	}

	// The same six statements for a long list, and the bytes it costs.
	var tote int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM bin_types WHERE code = 'TOTE'`).Scan(&tote), "tote type")
	for _, n := range []int{22, 40} {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("SMN_%03d", i)
			if i%2 == 0 {
				x := &nodes.Node{Name: names[i], Enabled: true}
				testutil.MustNoErr(t, db.CreateNode(x), "node")
				testutil.MustNoErr(t, db.CreateBin(&bins.Bin{BinTypeID: tote, Label: fmt.Sprintf("B-%d-%03d", n, i),
					NodeID: &x.ID, Status: "available"}), "bin")
			}
		}
		station := fmt.Sprintf("edge.%d", n)
		svc.bins.replace(station, binsWatchList(t, names...))
		counter.Reset()
		big, _, err := svc.buildNodeBins(station)
		testutil.MustNoErr(t, err, "build")
		if got := counter.Count(); got != 6 {
			t.Errorf("%d names: one build = %d statements, want 6", n, got)
		}
		raw, zipped := wireBytes(t, big)
		t.Logf("%d watched nodes, half occupied: %d bytes raw, %d gzipped", n, raw, zipped)
		// The next size seeds afresh.
		_, err = db.DB.Exec(`DELETE FROM bins WHERE label LIKE 'B-%'`)
		testutil.MustNoErr(t, err, "clear bins")
		_, err = db.DB.Exec(`DELETE FROM nodes WHERE name LIKE 'SMN_0%'`)
		testutil.MustNoErr(t, err, "clear nodes")
	}
}

// placeAt writes a placement as a move at a claimed node writes one
// (bin_placements): stamp seq, the cart, the writer, the node left and the
// node reached (0 for none).
func placeAt(t *testing.T, db *store.DB, seq, bin int64, source string, from, to int64) {
	t.Helper()
	node := func(id int64) any {
		if id == 0 {
			return nil
		}
		return id
	}
	_, err := db.DB.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id)
		VALUES ($1, $2, $3, $4, $5)`, seq, bin, source, node(from), node(to))
	testutil.MustNoErr(t, err, "placement")
}

// stampsOf is each row's stamp by name, a row with none left out.
func stampsOf(rows []protocol.NodeBinsRow) map[string]int64 {
	out := map[string]int64{}
	for _, r := range rows {
		if r.PlacedSeq != 0 {
			out[r.Node] = r.PlacedSeq
		}
	}
	return out
}

// A row carries its node's latest placement stamp but an upgrade's
// (NodeBinsRow.PlacedSeq): a cart set down there or taken off, whichever is
// later, a stamp written out of order not lowering it; an upgrade's placement
// is not counted, and a name with no node has none. A new placement at a
// watched node moves the build's digest.
func TestBuildNodeBins_ARowCarriesItsNodesLatestPlacement(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	svc := NewCoreDataService(db, &feedsPinResponder{}, service.EpochAnnounce{})
	svc.bins.replace("edge.a", binsWatchList(t, binsFixtureNames...))
	build := func(what string) *protocol.NodeBinsSnapshot {
		t.Helper()
		snap, _, err := svc.buildNodeBins("edge.a")
		testutil.MustNoErr(t, err, "build "+what)
		return snap
	}
	before := build("with no placement")

	placeAt(t, db, 900, f.full, "upgrade", 0, f.a1)
	upgraded := build("after the upgrade's placement")
	if got := stampsOf(upgraded.Rows); len(got) != 0 || upgraded.Digest != before.Digest {
		t.Errorf("an upgrade's placement: stamps %v, digest %s; want none, and the digest left at %s",
			got, upgraded.Digest, before.Digest)
	}

	for _, step := range []struct {
		what  string
		place func()
		want  map[string]int64
	}{
		{"a cart set down at SMN_A1", func() { placeAt(t, db, 901, f.full, "arrival", 0, f.a1) },
			map[string]int64{"SMN_A1": 901}},
		{"a cart lifted off the empty LANE-1.SLOT-1", func() { placeAt(t, db, 902, f.base, "lift", f.slot, 0) },
			map[string]int64{"SMN_A1": 901, "LANE-1.SLOT-1": 902}},
		{"a cart moved from SMN_A1 to SMN_A2", func() { placeAt(t, db, 903, f.full, "hand_move", f.a1, f.a2) },
			map[string]int64{"SMN_A1": 903, "LANE-1.SLOT-1": 902, "SMN_A2": 903}},
		{"an older stamp written late at SMN_A2", func() { placeAt(t, db, 899, f.base, "arrival", 0, f.a2) },
			map[string]int64{"SMN_A1": 903, "LANE-1.SLOT-1": 902, "SMN_A2": 903}},
	} {
		prev := build("before " + step.what)
		step.place()
		snap := build("after " + step.what)
		if got := stampsOf(snap.Rows); !reflect.DeepEqual(got, step.want) {
			t.Errorf("%s: the rows' stamps = %v, want %v", step.what, got, step.want)
		}
		moved := snap.Digest != prev.Digest
		if want := !reflect.DeepEqual(stampsOf(prev.Rows), step.want); moved != want {
			t.Errorf("%s: the digest moved %t (%s to %s), want %t", step.what, moved, prev.Digest, snap.Digest, want)
		}
	}
}

// An Edge older than the stamp (v0.21.1, v0.22.0) holds the digest a snapshot
// arrived with and quotes it, as every Edge does, so its quote of a digest
// from before the stamp is a stale quote like any other: the heartbeat sends
// the copy once, and the quotes of what was sent converge. A new placement
// sends it once more.
func TestBinsFeed_AnOldEdgesQuoteIsSentTheCopyOncePerChange(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, err := db.EnrollEdge("edge.test", "")
	testutil.MustNoErr(t, err, "enroll")
	f := newBinsFixture(t, db)
	placeAt(t, db, 901, f.full, "arrival", 0, f.a1)
	resp := &feedsPinResponder{}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	svc.bins.replace("edge.test", binsWatchList(t, binsFixtureNames...))
	snap, _, err := svc.buildNodeBins("edge.test")
	testutil.MustNoErr(t, err, "build")
	old := *snap
	old.Rows = append([]protocol.NodeBinsRow{}, snap.Rows...)
	for i := range old.Rows {
		old.Rows[i].PlacedSeq = 0
	}
	oldDigest, err := protocol.NodeBinsDigest(old)
	testutil.MustNoErr(t, err, "the digest an older Core sent")
	if oldDigest == snap.Digest {
		t.Fatalf("fixture: the digest without the stamp equals the one with it (%s): the quote is not stale", oldDigest)
	}

	quote := func(held string) []protocol.NodeBinsSnapshot {
		t.Helper()
		_, sends := heartbeatWith(svc, resp, map[string]string{protocol.FeedBins: held})
		var out []protocol.NodeBinsSnapshot
		for _, s := range sends {
			if s.subject == protocol.SubjectBinsSnapshot {
				out = append(out, decodeWire[protocol.NodeBinsSnapshot](t, s.payload))
			}
		}
		return out
	}
	sent := quote(oldDigest)
	if len(sent) != 1 || sent[0].Digest != snap.Digest {
		t.Fatalf("a quote of the digest from before the stamp: sent %d snapshot(s), want one, digest %s", len(sent), snap.Digest)
	}
	for i := range 3 {
		if again := quote(sent[0].Digest); len(again) != 0 {
			t.Errorf("heartbeat %d quoting the digest sent: %d more send(s), want none", i+1, len(again))
		}
	}

	placeAt(t, db, 902, f.full, "hand_move", f.a1, f.a2)
	svc.feeds.dropStation("edge.test", protocol.FeedBins)
	next := quote(sent[0].Digest)
	if len(next) != 1 || next[0].Digest == sent[0].Digest {
		t.Fatalf("a new placement: sent %d snapshot(s), want one with a new digest", len(next))
	}
	for i := range 3 {
		if again := quote(next[0].Digest); len(again) != 0 {
			t.Errorf("heartbeat %d after the new placement, quoting it: %d more send(s), want none", i+1, len(again))
		}
	}
}

func renderTwiceCore(t *testing.T, v any) string {
	t.Helper()
	a, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal again")
	if !bytes.Equal(a, b) {
		t.Fatalf("two renderings differ:\n  %s\n  %s", a, b)
	}
	return string(a)
}

func wireBytes(t *testing.T, v any) (raw, zipped int) {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, err = w.Write(b)
	testutil.MustNoErr(t, err, "gzip write")
	testutil.MustNoErr(t, w.Close(), "gzip")
	return len(b), z.Len()
}

// What moves the digest is what a station draws. A count that ticks and an
// adjustment that stays above zero do not; a count reaching zero or going
// below it reads not stocked; an epoch reset moves it, because the generation
// is on the row (a boundary the Edge is told of, which never ticks). Every
// build's row carries the count as it stands (DisplayUOP), outside the digest.
func TestBuildNodeBins_CountsDoNotMoveTheDigest(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	svc := NewCoreDataService(db, &feedsPinResponder{}, service.EpochAnnounce{})
	svc.bins.replace("edge.a", binsWatchList(t, binsFixtureNames...))
	var shown []int
	digest := func() (string, bool) {
		snap, _, err := svc.buildNodeBins("edge.a")
		testutil.MustNoErr(t, err, "build")
		for _, r := range snap.Rows {
			if r.Node == "SMN_A1" {
				if r.DisplayUOP == nil {
					t.Fatal("SMN_A1's row carries no count")
				}
				shown = append(shown, *r.DisplayUOP)
				return snap.Digest, r.Stocked
			}
		}
		t.Fatal("no SMN_A1 row")
		return "", false
	}
	set := func(sql string, args ...any) {
		t.Helper()
		_, err := db.DB.Exec(sql, args...)
		testutil.MustNoErr(t, err, sql)
	}
	base, _ := digest()
	for _, step := range []struct {
		name        string
		sql         string
		arg         any
		wantSame    bool
		wantStocked bool
	}{
		{"a count tick", `UPDATE bins SET uop_remaining = uop_remaining - 1 WHERE id = $1`, f.full, true, true},
		{"an adjustment staying above zero", `UPDATE bins SET uop_remaining = 7 WHERE id = $1`, f.full, true, true},
		// The generation is on the row: a reset is a boundary the Edge is told of.
		{"an epoch reset", `UPDATE bins SET delta_epoch = delta_epoch + 1 WHERE id = $1`, f.full, false, true},
		{"the count reaches zero", `UPDATE bins SET uop_remaining = 0 WHERE id = $1`, f.full, false, false},
		{"the count goes below zero", `UPDATE bins SET uop_remaining = -2 WHERE id = $1`, f.full, false, false},
	} {
		set(step.sql, step.arg)
		got, stocked := digest()
		if (got == base) != step.wantSame {
			t.Errorf("%s: digest %s, before %s, want same = %v", step.name, got, base, step.wantSame)
		}
		if stocked != step.wantStocked {
			t.Errorf("%s: stocked = %v, want %v", step.name, stocked, step.wantStocked)
		}
	}
	if want := []int{40, 39, 7, 7, 0, -2}; !reflect.DeepEqual(shown, want) {
		t.Errorf("the row's count build by build = %v, want %v", shown, want)
	}
}

// A watch list is answered with its snapshot at once, whatever was last sent,
// and the ack quotes its digest from then on. A changed list is answered the
// same way, with no heartbeat in between.
func TestHandleBinWatch_AnswersEveryListWithItsSnapshot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	_, err := db.EnrollEdge("edge.a", "")
	testutil.MustNoErr(t, err, "enroll")
	resp := &feedsPinResponder{}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	send := "send " + protocol.SubjectBinsSnapshot + " -> edge.a"

	list := binsWatchList(t, binsFixtureNames...)
	svc.HandleBinWatch(feedsPinEnv("edge.a"), list)
	if got := resp.trace(); !reflect.DeepEqual(got, []string{send}) {
		t.Fatalf("on a list: trace = %v, want one snapshot", got)
	}
	first := resp.events[0].payload.(*protocol.NodeBinsSnapshot)
	if !reflect.DeepEqual(first.Rows, f.wantRows()) {
		t.Errorf("rows = %+v", first.Rows)
	}

	// The same list again is sent again: a restarted Edge that holds nothing
	// asks with the list Core already has.
	svc.HandleBinWatch(feedsPinEnv("edge.a"), list)
	if got := len(resp.trace()); got != 2 {
		t.Errorf("the same list again: %d sends in all, want 2", got)
	}

	ack := heartbeatAck(t, svc, resp, map[string]string{protocol.FeedBins: first.Digest})
	if got := ack.Owned[protocol.OwnedBinWatch].Members[protocol.SingletonMember]; got != list.Digest {
		t.Errorf("ack owned bins.watch = %q, want %s", got, list.Digest)
	}
	if ack.Feeds[protocol.FeedBins] != first.Digest {
		t.Errorf("ack feeds[bins] = %q, want %s", ack.Feeds[protocol.FeedBins], first.Digest)
	}

	resp.events = nil
	shorter := binsWatchList(t, "SMN_A1")
	svc.HandleBinWatch(feedsPinEnv("edge.a"), shorter)
	if got := resp.trace(); !reflect.DeepEqual(got, []string{send}) {
		t.Fatalf("a changed list: trace = %v, want its snapshot with no heartbeat", got)
	}
	if rows := resp.events[0].payload.(*protocol.NodeBinsSnapshot).Rows; len(rows) != 1 || rows[0].Node != "SMN_A1" {
		t.Errorf("rows for the changed list = %+v", rows)
	}
}

// heartbeatAck runs one heartbeat with this Feeds map and returns its ack.
func heartbeatAck(t *testing.T, svc *CoreDataService, resp *feedsPinResponder, feeds map[string]string) *protocol.EdgeHeartbeatAck {
	t.Helper()
	svc.HandleEdgeHeartbeat(feedsPinEnv("edge.a"), &protocol.EdgeHeartbeat{Feeds: feeds,
		Owned: map[string]string{protocol.OwnedBinWatch: "not-the-digest"}})
	for i := len(resp.events) - 1; i >= 0; i-- {
		if a, ok := resp.events[i].payload.(*protocol.EdgeHeartbeatAck); ok {
			return a
		}
	}
	t.Fatal("no ack")
	return nil
}

// An Edge that has published no list, quoting no feed or the bins feed, is
// answered no list and nothing more: the bins key is unknown to the compare,
// so it is not answered and not sent. A list it has published stays, whatever
// its next heartbeat quotes (the floor's Edge always quotes the bins key).
func TestBinsFeed_EdgesWithoutAListGetNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	newBinsFixture(t, db)
	_, err := db.EnrollEdge("edge.a", "")
	testutil.MustNoErr(t, err, "enroll")
	resp := &feedsPinResponder{}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	ackOnly := []string{"reply " + protocol.SubjectEdgeHeartbeatAck}

	old := heartbeatAck(t, svc, resp, nil)
	if got := old.Owned[protocol.OwnedBinWatch].Members; len(got) != 0 {
		t.Errorf("no feeds: owned bins.watch = %v, want no list", got)
	}
	if got := resp.trace(); !reflect.DeepEqual(got, ackOnly) {
		t.Errorf("old Edge: trace = %v, want the ack alone", got)
	}

	resp.events = nil
	fresh := heartbeatAck(t, svc, resp, map[string]string{protocol.FeedBins: ""})
	if answer, ok := fresh.Owned[protocol.OwnedBinWatch]; !ok || len(answer.Members) != 0 {
		t.Errorf("no list held: owned bins.watch = %+v (answered %v), want no member", answer, ok)
	}
	if _, answered := fresh.Feeds[protocol.FeedBins]; answered {
		t.Errorf("no list held: feeds = %v, want no bins key", fresh.Feeds)
	}
	if got := resp.trace(); !reflect.DeepEqual(got, ackOnly) {
		t.Errorf("no list held: trace = %v, want the ack alone", got)
	}

	svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
	resp.events = nil
	kept := heartbeatAck(t, svc, resp, map[string]string{protocol.FeedCatalog: ""})
	if len(kept.Owned[protocol.OwnedBinWatch].Members) != 1 {
		t.Errorf("a heartbeat not naming bins: owned bins.watch = %+v, want the list held", kept.Owned[protocol.OwnedBinWatch])
	}
	if _, held := svc.bins.lists["edge.a"]; !held {
		t.Error("a heartbeat not naming bins dropped the list")
	}
}

// A lost snapshot heals on the heartbeat: the Edge quotes what it holds, Core's
// digest differs, and the snapshot goes. A push does not arm the resend guard,
// so the heartbeat after a lost push sends at once.
func TestBinsFeed_ALostSnapshotIsResentByTheHeartbeat(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	newBinsFixture(t, db)
	_, err := db.EnrollEdge("edge.a", "")
	testutil.MustNoErr(t, err, "enroll")
	resp := &feedsPinResponder{}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...)) // lost on the way

	resp.events = nil
	heartbeatAck(t, svc, resp, map[string]string{protocol.FeedBins: ""})
	want := []string{"send " + protocol.SubjectBinsSnapshot + " -> edge.a", "reply " + protocol.SubjectEdgeHeartbeatAck}
	if got := resp.trace(); !reflect.DeepEqual(got, want) {
		t.Errorf("heartbeat after a lost snapshot: trace = %v, want %v", got, want)
	}
}

// The ack names the bins the heartbeat itself sent. A restarted Edge's watch
// list has Core build its snapshot; a bin then changed by a writer that tells
// the feed nothing is in the copy the heartbeat sends, which reads afresh, and
// not in the build it was compared by. Named the older build, the Edge would
// hold Core's newest bins as not confirmed, and decide nothing from them, until
// its next heartbeat.
func TestBinsFeed_TheAckNamesTheBinsItsHeartbeatSent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	_, err := db.EnrollEdge("edge.a", "")
	testutil.MustNoErr(t, err, "enroll")
	resp := &feedsPinResponder{}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
	first := resp.events[0].payload.(*protocol.NodeBinsSnapshot).Digest

	placeAt(t, db, 903, f.full, "hand_move", f.a1, f.a2)
	resp.events = nil
	ack := heartbeatAck(t, svc, resp, map[string]string{protocol.FeedBins: ""})
	var sent []string
	for _, ev := range resp.events {
		if snap, ok := ev.payload.(*protocol.NodeBinsSnapshot); ok {
			sent = append(sent, snap.Digest)
		}
	}
	if len(sent) != 1 || sent[0] == first {
		t.Fatalf("fixture: the heartbeat sent %v after %s, want one newer copy", sent, first)
	}
	if got := ack.Feeds[protocol.FeedBins]; got != sent[0] {
		t.Errorf("the heartbeat sent bins %s and its ack names %s", sent[0], got)
	}
}

// sentBesideAck records the bins digests sent and the one the ack names, in the
// order they go. beside runs as the ack is about to go.
type sentBesideAck struct {
	mu     sync.Mutex
	went   []string
	beside func()
}

func (r *sentBesideAck) dbg(string, ...any) {}
func (r *sentBesideAck) sendData(_, _ string, v any) {
	if snap, ok := v.(*protocol.NodeBinsSnapshot); ok {
		r.note("bins " + snap.Digest)
	}
}
func (r *sentBesideAck) replyData(_ *protocol.Envelope, _ string, v any) {
	r.beside()
	r.note("ack " + v.(*protocol.EdgeHeartbeatAck).Feeds[protocol.FeedBins])
}
func (r *sentBesideAck) note(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.went = append(r.went, what)
}
func (r *sentBesideAck) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.went)
}

// TestBinsFeed_NoPushGoesBetweenWhatTheAckNamesAndTheAck: newer bins pushed as a
// heartbeat's ack goes are sent after it, or sent again after it. Sent only
// between what the ack names and the ack, they would leave the Edge holding bins
// the ack does not name, and deciding nothing from them until its next
// heartbeat.
func TestBinsFeed_NoPushGoesBetweenWhatTheAckNamesAndTheAck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// before runs before the heartbeat, beside as its ack is about to go.
		before, beside func(svc *CoreDataService, resp *sentBesideAck, f binsFixture)
	}{
		{"a change arms the push", nil, func(svc *CoreDataService, resp *sentBesideAck, f binsFixture) {
			svc.BinsChanged(f.full, f.a1, f.a2)
			for deadline := time.Now().Add(300 * time.Millisecond); len(resp.all()) < 2 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
		}},
		{"the push has begun", func(svc *CoreDataService, _ *sentBesideAck, _ binsFixture) {
			svc.bins.pushStarted("edge.a")
		}, func(svc *CoreDataService, _ *sentBesideAck, _ binsFixture) {
			svc.sendBins("edge.a", false)
			svc.bins.pushDone("edge.a", svc.pushBins)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			f := newBinsFixture(t, db)
			_, err := db.EnrollEdge("edge.a", "")
			testutil.MustNoErr(t, err, "enroll")
			resp := &sentBesideAck{}
			svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
			svc.bins.delay = time.Millisecond
			resp.beside = func() { tc.beside(svc, resp, f) }
			svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
			held := strings.TrimPrefix(resp.all()[0], "bins ")

			placeAt(t, db, 903, f.full, "hand_move", f.a1, f.a2)
			if tc.before != nil {
				tc.before(svc, resp, f)
			}
			svc.HandleEdgeHeartbeat(feedsPinEnv("edge.a"), &protocol.EdgeHeartbeat{Feeds: map[string]string{protocol.FeedBins: held}})
			settle(t, svc)
			got := resp.all()
			ack := slices.Index(got, "ack "+held)
			if ack < 0 {
				t.Fatalf("fixture: Core sent %q, want an ack naming the bins the Edge holds, %s", got, held)
			}
			if ack == len(got)-1 || got[len(got)-1] == got[0] {
				t.Errorf("Core sent %q; want the newer bins after the ack that names the older", got)
			}
		})
	}
}

// syncSends counts bins snapshots sent per station, safe to read while push
// timers run.
type syncSends struct {
	mu    sync.Mutex
	sends map[string]int
}

func (r *syncSends) dbg(string, ...any)                        {}
func (r *syncSends) replyData(*protocol.Envelope, string, any) {}
func (r *syncSends) sendData(subject, station string, _ any) {
	if subject != protocol.SubjectBinsSnapshot {
		return
	}
	r.mu.Lock()
	r.sends[station]++
	r.mu.Unlock()
}

func (r *syncSends) count(station string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sends[station]
}

// settle waits until no push is armed and none is running: every push a change
// armed has built its snapshot and sent it (or found it unchanged). It reads
// the pushes' own book rather than sleeping: under load a build outlasts any
// fixed sleep, and a count read then is 0 sends.
func settle(t *testing.T, svc *CoreDataService) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.bins.mu.Lock()
		n, running := len(svc.bins.pending), svc.bins.running
		svc.bins.mu.Unlock()
		if n == 0 && running == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pushes still pending (%d) or running (%d) after 5 s", n, running)
		}
		time.Sleep(svc.bins.delay / 4)
	}
}

// pushFixture serves edge.a the fixture's four names and edge.b SMN_A2 alone,
// on a database that counts its statements.
func pushFixture(t *testing.T) (*CoreDataService, *syncSends, binsFixture, *store.QueryCounter) {
	t.Helper()
	db, cfg := testdb.OpenWithConfig(t)
	f := newBinsFixture(t, db)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { cdb.Close() })
	resp := &syncSends{sends: map[string]int{}}
	svc := NewCoreDataService(cdb, resp, service.EpochAnnounce{})
	svc.bins.delay = 20 * time.Millisecond
	svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
	svc.HandleBinWatch(feedsPinEnv("edge.b"), binsWatchList(t, "SMN_A2"))
	if resp.count("edge.a") != 1 || resp.count("edge.b") != 1 {
		t.Fatalf("on the lists: sends %v, want one each", resp.sends)
	}
	return svc, resp, f, counter
}

// A change at a watched bin pushes the Edges watching it, once per burst, and
// only when what they draw changed: a count that stays above zero sends
// nothing, and an Edge not watching the bin is not touched.
func TestBinsPush_AfterAChangeAtAWatchedBin(t *testing.T) {
	t.Parallel()
	svc, resp, f, counter := pushFixture(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := svc.db.DB.Exec(sql, args...)
		testutil.MustNoErr(t, err, sql)
	}

	exec(`UPDATE bins SET uop_remaining = 39 WHERE id = $1`, f.full) // a count tick
	svc.BinsChanged(f.full)
	settle(t, svc)
	if a, b := resp.count("edge.a"), resp.count("edge.b"); a != 1 || b != 1 {
		t.Errorf("a count tick: sends a=%d b=%d, want no more than the lists' one each", a, b)
	}

	exec(`UPDATE bins SET uop_remaining = 0 WHERE id = $1`, f.full) // emptied
	counter.Reset()
	for i := 0; i < 5; i++ { // one delivery emits several events
		svc.BinsChanged(f.full, f.a1)
	}
	settle(t, svc)
	if got := counter.Count(); got != 6 {
		t.Errorf("five changes for one Edge: %d statements, want one build's 6", got)
	}
	if a, b := resp.count("edge.a"), resp.count("edge.b"); a != 2 || b != 1 {
		t.Errorf("a burst at a watched bin: sends a=%d b=%d, want one more to a only", a, b)
	}

	// A bin event by node alone (an arrival names where it went).
	exec(`UPDATE bins SET node_id = $1 WHERE id = $2`, f.slot, f.full)
	svc.BinsChanged(0, f.a1, f.slot)
	settle(t, svc)
	if a := resp.count("edge.a"); a != 3 {
		t.Errorf("a bin moved between watched nodes: a=%d, want 3", a)
	}
}

// FlushPushes runs what is armed, now, on the caller's goroutine. The delays
// here outlive any test, so every send below is the flush's: a burst for one
// Edge is one push, a push whose snapshot is the one last sent sends nothing,
// and a change door's pushes run with the bins pushes.
func TestFlushPushes_RunsWhatIsArmedNow(t *testing.T) {
	t.Parallel()
	svc, resp, f, _ := pushFixture(t)
	svc.bins.delay, svc.feeds.pushDelay = time.Hour, time.Hour
	if n := svc.FlushPushes(); n != 0 {
		t.Fatalf("nothing armed: the flush ran %d pushes, want 0", n)
	}

	_, err := svc.db.DB.Exec(`UPDATE bins SET uop_remaining = 0 WHERE id = $1`, f.full) // emptied
	testutil.MustNoErr(t, err, "empty the bin")
	for i := 0; i < 5; i++ { // one delivery emits several events
		svc.BinsChanged(f.full, f.a1)
	}
	if n := svc.FlushPushes(); n != 1 {
		t.Errorf("a burst for one Edge: the flush ran %d pushes, want 1", n)
	}
	if a, b := resp.count("edge.a"), resp.count("edge.b"); a != 2 || b != 1 {
		t.Errorf("after the flush: sends a=%d b=%d, want one more to a only, sent by the flush", a, b)
	}

	svc.BinsChanged(f.full) // nothing edge.a draws has moved since that send
	if n, a := svc.FlushPushes(), resp.count("edge.a"); n != 1 || a != 2 {
		t.Errorf("an unchanged snapshot: the flush ran %d pushes and a has %d sends, want 1 and still 2", n, a)
	}

	svc.FeedsChanged(nil) // the plant-wide door: a push for each station Core has sent to
	if n := svc.FlushPushes(); n != 2 {
		t.Errorf("the plant-wide door: the flush ran %d pushes, want edge.a's and edge.b's", n)
	}
	if !svc.bins.settled() || !svc.feeds.pushesSettled() {
		t.Error("a push is armed or running after the flush returned")
	}
}

// heldSends records the bins snapshots sent, in the order they are enqueued,
// and holds the next one on its way when asked (holdNext): after its build has
// read and before it is enqueued, where a push's goroutine can be descheduled.
type heldSends struct {
	mu      sync.Mutex
	hold    chan struct{} // the held send waits for it to close
	holding chan struct{} // closed once a send is held
	sent    []*protocol.NodeBinsSnapshot
}

func (r *heldSends) dbg(string, ...any)                        {}
func (r *heldSends) replyData(*protocol.Envelope, string, any) {}
func (r *heldSends) sendData(subject, _ string, v any) {
	if subject != protocol.SubjectBinsSnapshot {
		return
	}
	r.mu.Lock()
	hold, holding := r.hold, r.holding
	r.hold, r.holding = nil, nil
	r.mu.Unlock()
	if hold != nil {
		close(holding)
		<-hold
	}
	r.mu.Lock()
	r.sent = append(r.sent, v.(*protocol.NodeBinsSnapshot))
	r.mu.Unlock()
}

// holdNext holds the next bins send on its way: holding closes once it is held,
// and release lets it go.
func (r *heldSends) holdNext() (holding <-chan struct{}, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hold := make(chan struct{})
	r.hold, r.holding = hold, make(chan struct{})
	return r.holding, func() { close(hold) }
}

func (r *heldSends) sends() []*protocol.NodeBinsSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*protocol.NodeBinsSnapshot(nil), r.sent...)
}

// TestBinsPush_AnEdgeIsSentItsSnapshotsInTheOrderTheyWereRead pins that an Edge
// is sent its bins snapshots in the order Core read them, so the copy it keeps
// is the newest (sendBins: one send per Edge at a time). The second send here
// is each one that can come while a push is on its way: the push a change
// armed, the watch list, and the heartbeat's compare.
//
// Scar: two sends to one Edge built and enqueued at once, and the older read
// went last. In TestScenario_KeepStagedRecovery_AfterCancelledChangeover the
// keep-staged spot's copy lost the refill the newer snapshot listed inbound,
// and the keeper, reading the spot bare with nothing coming, ordered a second
// refill, which waited on the occupied spot.
func TestBinsPush_AnEdgeIsSentItsSnapshotsInTheOrderTheyWereRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// second is the second send, made while the first push is held. It
		// returns once that send is enqueued or has been put behind the first.
		second func(t *testing.T, svc *CoreDataService, resp *heldSends, f binsFixture)
	}{
		{"the push a change armed", func(t *testing.T, svc *CoreDataService, resp *heldSends, f binsFixture) {
			svc.BinsChanged(f.full, f.a1, f.slot)
			svc.bins.mu.Lock()
			armed := len(svc.bins.pending) > 0
			svc.bins.mu.Unlock()
			if !armed {
				return // put behind the push on its way
			}
			go svc.FlushPushes() // the rig's flush, beside the first push's own timer
			deadline := time.Now().Add(10 * time.Second)
			for len(resp.sends()) < 2 {
				if time.Now().After(deadline) {
					t.Fatal("the push the change armed was taken by the flush and sent nothing in 10 s")
				}
				time.Sleep(time.Millisecond)
			}
		}},
		{"the watch list", func(t *testing.T, svc *CoreDataService, _ *heldSends, _ binsFixture) {
			svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
		}},
		{"the heartbeat's compare", func(t *testing.T, svc *CoreDataService, _ *heldSends, _ binsFixture) {
			svc.HandleEdgeHeartbeat(feedsPinEnv("edge.a"), &protocol.EdgeHeartbeat{
				Feeds: map[string]string{protocol.FeedBins: "a copy Core no longer holds"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			f := newBinsFixture(t, db)
			_, err := db.EnrollEdge("edge.a", "")
			testutil.MustNoErr(t, err, "enroll")
			resp := &heldSends{}
			svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
			svc.bins.delay = time.Hour // no timer fires: every push here is one the test starts
			svc.HandleBinWatch(feedsPinEnv("edge.a"), binsWatchList(t, binsFixtureNames...))
			exec := func(sql string, args ...any) {
				t.Helper()
				_, err := db.DB.Exec(sql, args...)
				testutil.MustNoErr(t, err, sql)
			}

			exec(`UPDATE bins SET uop_remaining = 0 WHERE id = $1`, f.full) // the first change: emptied
			holding, release := resp.holdNext()
			first := make(chan struct{})
			go func() { defer close(first); svc.pushBins("edge.a") }() // as its timer runs it
			<-holding
			exec(`UPDATE bins SET node_id = $1 WHERE id = $2`, f.slot, f.full) // the second, after the first read
			tc.second(t, svc, resp, f)
			release()
			<-first
			svc.FlushPushes()

			want, _, err := svc.buildNodeBins("edge.a")
			testutil.MustNoErr(t, err, "Core's snapshot now")
			sent := resp.sends()
			order := make([]string, len(sent))
			for i, s := range sent {
				order[i] = s.Digest[:10]
			}
			if last := sent[len(sent)-1]; last.Digest != want.Digest {
				t.Errorf("edge.a was last sent snapshot %s, read before the bin moved; Core's now is %s (sent, in "+
					"order: %v): a send that read first went last, and the Edge keeps it", last.Digest[:10],
					want.Digest[:10], order)
			}
		})
	}
}

// An order to or from a watched place pushes its Edges when it starts and when
// it ends; an order elsewhere arms nothing and is not remembered.
func TestBinsPush_OrdersToAWatchedPlace(t *testing.T) {
	t.Parallel()
	svc, resp, f, _ := pushFixture(t)
	id, err := svc.db.CreateLoader(loaders.Loader{Name: "UL-1", Role: loaders.RoleConsume,
		Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator, OutboundDest: "KD-1"})
	testutil.MustNoErr(t, err, "loader")
	testutil.MustNoErr(t, svc.db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: f.a2}), "window")
	svc.HandleBinWatch(feedsPinEnv("edge.b"), binsWatchList(t, "SMN_A2")) // re-read with the loader there

	svc.BinsOrderStarted(51, "ELSEWHERE")
	if _, kept := svc.bins.orders[51]; kept {
		t.Error("an order elsewhere was remembered")
	}

	// The change lands before the order that pushes it: the push is armed by
	// BinsOrderStarted and builds binsPushDelay later, so a write after the
	// start races the build (seen under a loaded gate: the build read the old
	// count and sent nothing).
	_, err = svc.db.DB.Exec(`UPDATE bins SET uop_remaining = 5 WHERE id = $1`, f.base)
	testutil.MustNoErr(t, err, "stock the base")
	before := resp.count("edge.b")
	svc.BinsOrderStarted(52, "KD-1")
	if got := svc.bins.orders[52]; !reflect.DeepEqual(got, []string{"edge.b"}) {
		t.Errorf("order to the outbound group: remembered for %v, want [edge.b]", got)
	}
	settle(t, svc)
	if got := resp.count("edge.b") - before; got != 1 {
		t.Errorf("order to the group started: %d sends to edge.b, want 1", got)
	}

	_, err = svc.db.DB.Exec(`UPDATE bins SET uop_remaining = 0 WHERE id = $1`, f.base)
	testutil.MustNoErr(t, err, "drain the base")
	svc.BinsOrderEnded(52)
	settle(t, svc)
	if got := resp.count("edge.b") - before; got != 2 {
		t.Errorf("order to the group ended: %d sends to edge.b in all, want 2", got)
	}
	if _, kept := svc.bins.orders[52]; kept {
		t.Error("an ended order is still remembered")
	}
	if a := resp.count("edge.a"); a != 1 {
		t.Errorf("edge.a, not watching the group's window: %d sends, want its list's one", a)
	}
}

// A cart's tote numbers ride its row as the HTTP answer carries them: unknown
// is absent (the golden above, where no number is set), and a set number is
// sent as it stands, 0 included.
func TestBuildNodeBins_CarriesTheToteNumbers(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	_, err := db.DB.Exec(`UPDATE bin_types SET totes_per_layer = 8 WHERE code = 'TOTE'`)
	testutil.MustNoErr(t, err, "totes per layer")
	_, err = db.DB.Exec(`UPDATE bins SET totes_on_cart = 16 WHERE id = $1`, f.full)
	testutil.MustNoErr(t, err, "totes on the full")
	_, err = db.DB.Exec(`UPDATE bins SET totes_on_cart = 0 WHERE id = $1`, f.base)
	testutil.MustNoErr(t, err, "a base")
	svc := NewCoreDataService(db, &feedsPinResponder{}, service.EpochAnnounce{})
	svc.bins.replace("edge.a", binsWatchList(t, binsFixtureNames...))
	snap, _, err := svc.buildNodeBins("edge.a")
	testutil.MustNoErr(t, err, "build")
	got := map[string][2]string{}
	show := func(p *int) string {
		if p == nil {
			return "unknown"
		}
		return fmt.Sprint(*p)
	}
	for _, r := range snap.Rows {
		got[r.Node] = [2]string{show(r.TotesOnCart), show(r.TotesPerLayer)}
	}
	want := map[string][2]string{
		"GHOST": {"unknown", "unknown"}, "LANE-1.SLOT-1": {"unknown", "unknown"},
		"SMN_A1": {"16", "8"}, "SMN_A2": {"0", "unknown"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tote numbers by node = %v, want %v", got, want)
	}
}

// A watched group (an NGRP node) answers a group row naming its members —
// what the children door answers for include_synthetic=false: the
// non-synthetic children, "group.child", by name — and a row per member
// directly after it. A member that is itself a group gets a group row and is
// not expanded; a member the Edge also watches keeps its own row at its own
// place, and no name appears twice. The members are read in one statement,
// the build's sixth, and the members are indexed for pushes like any place.
func TestBuildNodeBins_AWatchedGroupsMembers(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	f := newBinsFixture(t, db)
	grpID, err := nodes.CreateGroup(db.DB, "G-1")
	testutil.MustNoErr(t, err, "group")
	ngrp, err := nodes.GetTypeByCode(db.DB, protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "NGRP type")
	child := func(name string, synthetic bool, typeID *int64) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true, IsSynthetic: synthetic, ParentID: &grpID, NodeTypeID: typeID}
		testutil.MustNoErr(t, db.CreateNode(n), "member "+name)
		return n
	}
	child("G-B", false, nil)
	gA := child("G-A", false, nil)
	child("G-LANE", true, nil)
	child("G-SUB", false, &ngrp.ID)
	var tote int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM bin_types WHERE code = 'TOTE'`).Scan(&tote), "tote type")
	cart := &bins.Bin{BinTypeID: tote, Label: "TOTE-G", NodeID: &gA.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(cart), "cart at G-A")

	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { cdb.Close() })
	svc := NewCoreDataService(cdb, &feedsPinResponder{}, service.EpochAnnounce{})
	svc.bins.replace("edge.a", binsWatchList(t, "G-1", "G-1.G-B", "SMN_A1"))
	counter.Reset()
	snap, _, err := svc.buildNodeBins("edge.a")
	testutil.MustNoErr(t, err, "build")
	if got := counter.Count(); got != 7 {
		t.Errorf("one build with a watched group = %d statements, want 7:\n%v", got, counter.Statements())
	}
	want := []protocol.NodeBinsRow{
		{Node: "G-1", State: protocol.BinsStateGroup, Members: []string{"G-1.G-A", "G-1.G-B", "G-1.G-SUB"}},
		{Node: "G-1.G-A", State: protocol.BinsStateOccupied, Occupied: true, Bins: 1, BinID: cart.ID, BinLabel: "TOTE-G",
			BinTypeCode: "TOTE", Epoch: 1},
		{Node: "G-1.G-SUB", State: protocol.BinsStateGroup},
		{Node: "G-1.G-B", State: protocol.BinsStateEmpty},
		f.wantRows()[2],
	}
	if !reflect.DeepEqual(snap.Rows, want) {
		t.Errorf("rows =\n %+v\nwant\n %+v", snap.Rows, want)
	}
	if got := svc.bins.watchingBin(0, []int64{gA.ID}); !reflect.DeepEqual(got, []string{"edge.a"}) {
		t.Errorf("a bin event at a member marks %v, want [edge.a]", got)
	}
	if got := svc.bins.watchingNames([]string{"G-1.G-A"}); !reflect.DeepEqual(got, []string{"edge.a"}) {
		t.Errorf("an order to a member by its row name marks %v, want [edge.a]", got)
	}
}

// A row carries the live orders the dropoff gate counts as on their way to its
// node, whichever name the order gives it (bare or "parent.child"), in order
// id order, each once; one that sets its bin down there on its way elsewhere is
// on its way there too, and an order holding no claimed bin is not. Such an
// order starting moves the digest, so its push goes out.
func TestBuildNodeBins_InboundOrders(t *testing.T) {
	t.Parallel()
	svc, resp, _, _ := pushFixture(t)
	db := svc.db
	var tote int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM bin_types WHERE code = 'TOTE'`).Scan(&tote), "tote type")
	src := &nodes.Node{Name: "STORE-1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "source")
	order := func(uuid, dest string, claimed bool) int64 {
		t.Helper()
		o := &domain.Order{EdgeUUID: uuid, StationUID: "edge.a", OrderType: "retrieve", Status: "pending",
			Quantity: 1, SourceNode: "STORE-1", DeliveryNode: dest, PayloadCode: "PART-A"}
		testutil.MustNoErr(t, orders.Create(db.DB, o), "order "+uuid)
		// The fleet has it: `dispatched` names its job in one write (the INSERT
		// binds no vendor id).
		testdb.SeedDispatched(t, db, o.ID, "sg-"+uuid)
		if claimed {
			b := &bins.Bin{BinTypeID: tote, Label: "CARRIED-" + uuid, NodeID: &src.ID, Status: "available"}
			testutil.MustNoErr(t, db.CreateBin(b), "carrier "+uuid)
			_, err := db.DB.Exec(`UPDATE bins SET claimed_by = $1 WHERE id = $2`, o.ID, b.ID)
			testutil.MustNoErr(t, err, "claim")
			testdb.SeedCartRow(t, db, o.ID, b.ID, 0, 1) // its cart, set down at dest
		}
		return o.ID
	}
	before, _, err := svc.buildNodeBins("edge.b")
	testutil.MustNoErr(t, err, "build before")

	toA2 := order("ord-a2", "SMN_A2", true)
	order("ord-bare", "SLOT-1", true)
	order("ord-dotted", "LANE-1.SLOT-1", true)
	order("ord-unclaimed", "SMN_A2", false)
	through := order("ord-through", "SMN_A2", true)
	_, err = db.DB.Exec(`UPDATE orders SET steps_json = $2 WHERE id = $1`, through, `[{"action":"pickup","node":"STORE-1"},`+
		`{"action":"dropoff","node":"SLOT-1"},{"action":"pickup","node":"SLOT-1"},`+
		`{"action":"dropoff","node":"LANE-1.SLOT-1"},{"action":"dropoff","node":"SMN_A2"}]`)
	testutil.MustNoErr(t, err, "its plan, naming the slot both ways")

	snap, _, err := svc.buildNodeBins("edge.a")
	testutil.MustNoErr(t, err, "build")
	got := map[string][]protocol.NodeBinsInbound{}
	for _, r := range snap.Rows {
		if len(r.Inbound) > 0 {
			got[r.Node] = r.Inbound
		}
	}
	in := func(uuid string) protocol.NodeBinsInbound { return protocol.NodeBinsInbound{OrderUUID: uuid} }
	want := map[string][]protocol.NodeBinsInbound{
		"SMN_A2":        {in("ord-a2"), in("ord-through")},
		"LANE-1.SLOT-1": {in("ord-bare"), in("ord-dotted"), in("ord-through")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inbound by row = %+v\nwant %+v", got, want)
	}

	after, _, err := svc.buildNodeBins("edge.b")
	testutil.MustNoErr(t, err, "build after")
	if after.Digest == before.Digest {
		t.Error("an order on its way to a watched node left the digest where it was")
	}
	sent := resp.count("edge.b")
	svc.BinsOrderStarted(toA2, "STORE-1", "SMN_A2")
	settle(t, svc)
	if got := resp.count("edge.b") - sent; got != 1 {
		t.Errorf("an order to SMN_A2 started: %d sends to edge.b, want 1", got)
	}
}

// A write door's refusal reads its rows through the snapshot's own row code:
// the rows for the names asked, exactly as a snapshot of the same list carries
// them, in one read snapshot of six statements (the name's five predates the
// placements' read).
func TestNodeBinsRows_TheSnapshotRowsInFiveStatements(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	f := newBinsFixture(t, db)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { cdb.Close() })
	svc := NewCoreDataService(cdb, &feedsPinResponder{}, service.EpochAnnounce{})

	counter.Reset()
	rows, err := svc.NodeBinsRows(binsFixtureNames)
	testutil.MustNoErr(t, err, "rows")
	if stmts := counter.Statements(); len(stmts) != 6 {
		t.Errorf("one rows read = %d statements, want 6:\n%v", len(stmts), stmts)
	}
	if !reflect.DeepEqual(rows, f.wantRows()) {
		t.Errorf("rows =\n %+v\nwant\n %+v", rows, f.wantRows())
	}
}

// TestResident_TheFeedAndReseatNameTheSameCarrier: the carrier a seat's word
// names when a node records more than one bin, the resident, has one spelling
// (bins.ResidentFirstSQL), so the bins feed's row (NodeBinsRows) and a Reseat's
// landing name the same bin: the newest not retired. A retired row left at the
// node (from before a retire vacated it) is neither's.
func TestResident_TheFeedAndReseatNameTheSameCarrier(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	var tote int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT bin_type_id FROM bins WHERE id = $1`, f.full).Scan(&tote), "tote type")
	add := func(label string) int64 {
		b := &bins.Bin{BinTypeID: tote, Label: label, NodeID: &f.a1, Status: "available"}
		testutil.MustNoErr(t, db.CreateBin(b), "create bin "+label)
		return b.ID
	}
	resident := add("TOTE-RES-NEW")
	retired := add("TOTE-RES-RETIRED")
	_, err := db.DB.Exec(`UPDATE bins SET status = 'retired' WHERE id = $1`, retired)
	testutil.MustNoErr(t, err, "a retired row left at the node")

	rows, err := NewCoreDataService(db, &feedsPinResponder{}, service.EpochAnnounce{}).NodeBinsRows([]string{"SMN_A1"})
	testutil.MustNoErr(t, err, "the feed's rows")
	if len(rows) != 1 || rows[0].BinID != resident {
		t.Errorf("the feed's row at SMN_A1 = %+v, want bin %d, the newest not retired", rows, resident)
	}

	binSvc := service.NewBinService(db, service.NewBinManifestService(db,
		service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"}))
	// The plant's one Edge: the landing's rule addresses an unclaimed seat to
	// it (the last arm), so the reseat sends it the cart.
	_, err = db.DB.Exec(`INSERT INTO edge_registry (station_uid) VALUES ('edge.a')`)
	testutil.MustNoErr(t, err, "register the asking Edge")
	r, err := binSvc.Reseat("edge.a", "SMN_A1", nil)
	testutil.MustNoErr(t, err, "reseat")
	landed := r.Landed
	var raw []byte
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT payload FROM outbox WHERE msg_type = $1 ORDER BY id DESC LIMIT 1`,
		"data."+protocol.SubjectBinLanded).Scan(&raw), "the reseat's landing")
	var env protocol.Envelope
	testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode envelope")
	var data protocol.Data
	testutil.MustNoErr(t, env.DecodePayload(&data), "decode data")
	var l protocol.BinLanded
	testutil.MustNoErr(t, json.Unmarshal(data.Body, &l), "decode landing")
	if !landed || l.BinID != resident {
		t.Errorf("the reseat at SMN_A1 landed %t, bin %d; want bin %d, the feed's", landed, l.BinID, resident)
	}
}

// TestBuildNodeBins_AClaimsPlacementIsNoMove: a claim's placement (a station
// newly claiming a node a cart stands at, helpers.PlacedByClaim) is no move an
// Edge was told of, so a row's stamp stays its node's latest move's and the
// digest does not move, as for an upgrade's; a move after it is read.
func TestBuildNodeBins_AClaimsPlacementIsNoMove(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	f := newBinsFixture(t, db)
	svc := NewCoreDataService(db, &feedsPinResponder{}, service.EpochAnnounce{})
	svc.bins.replace("edge.a", binsWatchList(t, binsFixtureNames...))
	build := func(what string) *protocol.NodeBinsSnapshot {
		t.Helper()
		snap, _, err := svc.buildNodeBins("edge.a")
		testutil.MustNoErr(t, err, "build "+what)
		return snap
	}
	placeAt(t, db, 901, f.full, "arrival", 0, f.a1)
	arrived := build("after the arrival")
	placeAt(t, db, 902, f.full, "claim", f.a1, f.a1)
	claimed := build("after the claim's placement")
	if got, want := stampsOf(claimed.Rows), map[string]int64{"SMN_A1": 901}; !reflect.DeepEqual(got, want) ||
		claimed.Digest != arrived.Digest {
		t.Errorf("a claim's placement: stamps %v, digest %s; want %v, and the digest left at %s",
			got, claimed.Digest, want, arrived.Digest)
	}
	placeAt(t, db, 903, f.full, "hand_move", f.a1, f.a2)
	if got, want := stampsOf(build("after a move").Rows), map[string]int64{"SMN_A1": 903, "SMN_A2": 903}; !reflect.DeepEqual(got, want) {
		t.Errorf("a move after the claim's placement: stamps %v, want %v", got, want)
	}
}
