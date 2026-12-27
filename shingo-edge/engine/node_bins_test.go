package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/corelink"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// node_bins_test.go pins the Edge's half of the node-bins feed: the copy
// (applied, held, never written to SQLite), the event it fires, the heartbeat
// key, and when the watch list is published to Core.

// binsEngine is a test engine wired as engine.New wires the feed: the watch
// list is the station service's, and a list that moves publishes at once.
// Every envelope the engine sends is captured. One station holds a dedicated
// loader's home SMN_H1; its buffer spot SMN_F1 is on no station.
func binsEngine(t *testing.T, db *store.DB) (*Engine, *[]*protocol.Envelope) {
	t.Helper()
	eng := testEngine(t, db)
	eng.stationService.SetLoaderResolver(stationLoaderResolver{eng})
	eng.stationService.SetLoaderGenerationResolver(eng.loaderGeneration.Load)
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	eng.stationService.SetBinNodesChangedFunc(eng.binWatchChanged)
	var sent []*protocol.Envelope
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		sent = append(sent, env)
		return nil
	})
	loaderStation(t, db, "LDR-BINS", "SMN_H1")
	setCoreLoaders(t, eng, protocol.LoaderInfo{
		Name: "Homes", LoaderKey: "loader:31", Role: "produce", Layout: "dedicated_positions",
		Replenishment: "operator", OutboundDest: "FG-MARKET", InboundSource: "EMPTY-SUPER",
		Positions: []protocol.LoaderPosition{
			{CoreNodeName: "SMN_H1", PayloadCode: "PART-A", HomeKind: protocol.LoaderHomeKindHome, Ordinal: 1},
			{CoreNodeName: "SMN_F1", HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 2},
		},
	})
	return eng, &sent
}

// watchLists decodes the bins.watch lists among the captured envelopes.
func watchLists(t *testing.T, sent []*protocol.Envelope) []protocol.BinWatchList {
	t.Helper()
	var out []protocol.BinWatchList
	for _, env := range sent {
		var d protocol.Data
		if err := env.DecodePayload(&d); err != nil || d.Subject != protocol.SubjectBinsWatch {
			continue
		}
		var l protocol.BinWatchList
		testutil.MustNoErr(t, json.Unmarshal(d.Body, &l), "decode watch list")
		out = append(out, l)
	}
	return out
}

// ownedBinWatch is an ack's owned answer from a Core that holds the watch
// list with that digest ("" for none), never equal to a quote: the members
// decide.
func ownedBinWatch(digest string) map[string]protocol.OwnedAnswer {
	return map[string]protocol.OwnedAnswer{protocol.OwnedBinWatch: {
		Digest: "core-holds:" + digest, Members: protocol.OwnedSingleton(digest, digest == ""),
	}}
}

func binsSnapshot(t *testing.T, rows []protocol.NodeBinsRow, groups []protocol.NodeBinsGroup) protocol.NodeBinsSnapshot {
	t.Helper()
	snap := protocol.NodeBinsSnapshot{Rows: rows, Groups: groups}
	if snap.Groups == nil {
		snap.Groups = []protocol.NodeBinsGroup{}
	}
	d, err := protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "digest")
	snap.Digest = d
	return snap
}

// TestNodeBins_ApplyHoldsTheDigestAndNamesWhatChanged: the heartbeat always
// names the key ("" until something is held); an applied snapshot is held
// and quoted; the event names the nodes whose row or assignment changed and
// the groups whose wants changed, and an identical re-send fires nothing. A
// snapshot that cannot be applied leaves the held digest quoted, so a lost or
// refused snapshot is sent again on Core's next compare.
func TestNodeBins_ApplyHoldsTheDigestAndNamesWhatChanged(t *testing.T) {
	t.Parallel()
	eng, _ := binsEngine(t, testEngineDB(t))
	var events []NodeBinsUpdatedEvent
	eng.Events.SubscribeTypes(func(ev Event) {
		events = append(events, ev.Payload.(NodeBinsUpdatedEvent))
	}, EventNodeBinsUpdated)

	if d, ok := eng.FeedDigests()[protocol.FeedBins]; !ok || d != "" {
		t.Fatalf("heartbeat bins = %q (named %v), want named and \"\"", d, ok)
	}
	one := 1
	first := binsSnapshot(t, []protocol.NodeBinsRow{
		{Node: "SMN_F1", Occupied: true, PayloadCode: "PART-A", Stocked: true},
		{Node: "SMN_H1"},
	}, []protocol.NodeBinsGroup{{Group: "GRP", Wants: []protocol.NodeBinsWant{{BinType: "TOTE-1", Want: 2}},
		Assignments: []protocol.NodeBinsAssignment{{Node: "ULN_1", BinType: "TOTE-1", Layers: &one}}}})
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(first), "apply")
	if got := eng.FeedDigests()[protocol.FeedBins]; got != first.Digest {
		t.Errorf("heartbeat bins = %q, want the applied digest %q", got, first.Digest)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(first), "re-apply")
	second := binsSnapshot(t, []protocol.NodeBinsRow{
		{Node: "SMN_F1", Occupied: true, PayloadCode: "PART-A", Stocked: false},
		{Node: "SMN_H1"},
	}, []protocol.NodeBinsGroup{{Group: "GRP", Wants: []protocol.NodeBinsWant{{BinType: "TOTE-1", Want: 3}},
		Assignments: []protocol.NodeBinsAssignment{{Node: "ULN_1", BinType: "TOTE-1", Layers: &one}}}})
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(second), "apply second")
	want := []NodeBinsUpdatedEvent{
		{Nodes: []string{"SMN_F1", "SMN_H1", "ULN_1"}, Groups: []string{"GRP"}},
		{Nodes: []string{"SMN_F1"}, Groups: []string{"GRP"}},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}
	for i := range want {
		if !slices.Equal(events[i].Nodes, want[i].Nodes) || !slices.Equal(events[i].Groups, want[i].Groups) {
			t.Errorf("event %d = %+v, want %+v", i, events[i], want[i])
		}
	}

	if err := eng.ApplyNodeBinsSnapshot(protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{{Node: "SMN_F1"}}}); err == nil {
		t.Error("a snapshot with no digest applied")
	}
	if got := eng.FeedDigests()[protocol.FeedBins]; got != second.Digest {
		t.Errorf("after a refused snapshot the heartbeat quotes %q, want the held %q", got, second.Digest)
	}
	st := eng.LocalNodeBins()
	if !st.Held || st.Rows["SMN_F1"].Stocked || st.ReceivedAt.IsZero() {
		t.Errorf("held copy = %+v", st)
	}
}

// restartedEdge is another run of the Edge on eng's database, as Start reads
// its copies back.
func restartedEdge(t *testing.T, eng *Engine) *Engine {
	t.Helper()
	again := testEngine(t, eng.db)
	readsCopiesBack(again)
	return again
}

// readsCopiesBack has eng read what its database keeps of Core's feeds, as Start
// does: no ack has come yet.
func readsCopiesBack(eng *Engine) {
	eng.copies = newCoreCopies(eng, "")
	eng.copies.Load()
}

// heldFeeds is the digest eng holds of each Core feed.
func heldFeeds(eng *Engine) map[string]string {
	feeds := map[string]string{}
	for _, key := range protocol.AllFeeds() {
		feeds[key] = eng.copies.Digest(key)
	}
	return feeds
}

// TestNodeBinsCopy_SurvivesARestart: a restarted Edge draws the bins it held,
// as of their time, with Core still to be heard, and quotes their digest. It
// decides from them only once Core confirms them: not before an ack, and not
// after one that quotes other bins, though the copy is dated after that ack (a
// Pi that came up with its clock behind).
func TestNodeBinsCopy_SurvivesARestart(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	testutil.MustNoErr(t, pushBins(first, occupiedRow("SYN-A1", 7101, 2)), "Core's bins")
	ackHeld(first)
	held := first.LocalNodeBins()

	eng := restartedEdge(t, first)
	st := eng.LocalNodeBins()
	if known, waiting := st.Reading(); !known || !waiting || !reflect.DeepEqual(st.Rows, held.Rows) {
		t.Fatalf("after a restart: known %v, waiting on Core %v, rows %+v; want %+v drawn, the load a press names with them, and waiting",
			known, waiting, st.Rows, held.Rows)
	}
	if !st.ReceivedAt.Equal(held.ReceivedAt) {
		t.Errorf("after a restart the bins arrived at %v, want %v", st.ReceivedAt, held.ReceivedAt)
	}
	digest := eng.FeedDigests()[protocol.FeedBins]
	if digest == "" || digest != first.copies.Digest(protocol.FeedBins) {
		t.Errorf("after a restart the heartbeat quotes %q, want the held %q", digest, first.copies.Digest(protocol.FeedBins))
	}
	if _, err := eng.binsRowAt("SYN-A1"); err == nil {
		t.Error("the restarted Edge decides from its bins before any ack")
	}
	eng.feeds.now = func() time.Time { return held.ReceivedAt.Add(-time.Hour) }
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: "other-bins"}})
	if _, err := eng.binsRowAt("SYN-A1"); err == nil {
		t.Error("the restarted Edge decides from bins the ack says Core has no longer")
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: digest}})
	if row, err := eng.binsRowAt("SYN-A1"); err != nil || row.BinID != 7101 {
		t.Errorf("confirmed by Core: SYN-A1 %+v (%v), want bin 7101 decided from", row, err)
	}
}

// TestNodeBinsCopy_ARefusalsRowsAreNotKept: the rows a refusal brings patch the
// bins in memory alone. A restart reads the last whole snapshot, which is what
// its digest names, so Core sends the newer one.
func TestNodeBinsCopy_ARefusalsRowsAreNotKept(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	testutil.MustNoErr(t, pushBins(first, occupiedRow("SYN-A1", 7201, 1)), "Core's bins")
	first.ApplyNodeBinsRows([]protocol.NodeBinsRow{occupiedRow("SYN-A1", 7202, 1)})
	if got := first.LocalNodeBins().Rows["SYN-A1"].BinID; got != 7202 {
		t.Fatalf("fixture: the refusal's row left bin %d there, want 7202", got)
	}
	eng := restartedEdge(t, first)
	if got := eng.LocalNodeBins().Rows["SYN-A1"].BinID; got != 7201 {
		t.Errorf("after a restart SYN-A1 holds bin %d, want 7201, the bin of the snapshot the digest names", got)
	}
}

// TestBinWatch_WhenTheListIsPublished: the list goes to a Core whose ack
// carries BinWatch and quotes a different digest, at once when the list
// changes, and on the first such ack while nothing is held whatever was
// quoted (a restarted Edge asks), and on the first ack of a Core that held it
// and quotes otherwise (a restarted Core). Never to a Core whose last ack
// lacked the field (an old Core, or one rolled back), and the guard holds a
// repeat of a send in flight back.
func TestBinWatch_WhenTheListIsPublished(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, sent := binsEngine(t, db)
	own := []string{"SMN_F1", "SMN_H1"}
	ownDigest, err := protocol.BinWatchDigest(own)
	testutil.MustNoErr(t, err, "digest")
	count := func() int { return len(watchLists(t, *sent)) }

	// A Core with feeds and no bins feed: nothing published, bins by HTTP.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	if count() != 0 || speaksBins(eng) {
		t.Fatalf("an ack without the family: %d published, speaks %v", count(), speaksBins(eng))
	}

	// A restarted Edge on a Core that still holds its list: the first ack
	// quotes this Edge's own digest, and the Edge asks anyway.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch(ownDigest)})
	if lists := watchLists(t, *sent); len(lists) != 1 || !slices.Equal(lists[0].Nodes, own) || lists[0].Digest != ownDigest {
		t.Fatalf("first ack: published %+v, want one list %v", lists, own)
	}
	// The next ack quotes it: nothing.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch(ownDigest)})
	if count() != 1 {
		t.Errorf("an ack quoting the Edge's own list published again (%d)", count())
	}
	// A Core that restarted quotes "": it held the list and lost it, so the
	// same list goes at once, inside the guard, on that first ack. A second
	// "" while that copy is in flight is held back.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch("")})
	if lists := watchLists(t, *sent); len(lists) != 2 || lists[1].Digest != ownDigest {
		t.Fatalf("first ack after a Core restart: published %+v, want the list again at once", lists)
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch("")})
	if count() != 2 {
		t.Errorf("the guard did not hold a repeat while the re-send is in flight (%d)", count())
	}

	// The list changes (a node joins the station): published at once, on the
	// next read of the list, with no heartbeat in between.
	sid := stationIDByCode(t, db, "LDR-BINS-ST")
	if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processOfStation(t, db, sid), OperatorStationID: &sid,
		CoreNodeName: "SMN_H2", Code: "SMN_H2", Name: "SMN_H2", Sequence: 2, Enabled: true}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	eng.stationService.WatchedBinNodes()
	if lists := watchLists(t, *sent); len(lists) != 3 || !slices.Equal(lists[2].Nodes, []string{"SMN_F1", "SMN_H1", "SMN_H2"}) {
		t.Fatalf("after the list changed: %+v", lists)
	}

	// Core rolled back: the next ack lacks the field. Nothing is published,
	// not even when the list moves again.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processOfStation(t, db, sid), OperatorStationID: &sid,
		CoreNodeName: "SMN_H3", Code: "SMN_H3", Name: "SMN_H3", Sequence: 3, Enabled: true}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	eng.stationService.WatchedBinNodes()
	if count() != 3 || speaksBins(eng) {
		t.Errorf("after Core rolled back: %d published, speaks %v", count(), speaksBins(eng))
	}
}

// TestBinWatch_AListThatMovesEveryHeartbeatIsNotFlagged: an Edge whose list
// changes between three heartbeats in a row converges each time Core quotes
// what it sent, so the key is never flagged as not converging.
func TestBinWatch_AListThatMovesEveryHeartbeatIsNotFlagged(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, sent := binsEngine(t, db)
	sid := stationIDByCode(t, db, "LDR-BINS-ST")
	quoted := ""
	for i := 0; i < 4; i++ {
		eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch(quoted)})
		lists := watchLists(t, *sent)
		quoted = lists[len(lists)-1].Digest // Core takes what was sent
		name := "SMN_X" + string(rune('A'+i))
		if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processOfStation(t, db, sid), OperatorStationID: &sid,
			CoreNodeName: name, Code: name, Name: name, Sequence: 10 + i, Enabled: true}); err != nil {
			t.Fatalf("create node: %v", err)
		}
	}
	if got := len(watchLists(t, *sent)); got < 4 {
		t.Errorf("published %d lists over four moves, want at least 4", got)
	}
	if flags := eng.FeedFlags(); len(flags) != 0 {
		t.Errorf("flagged: %v", flags)
	}
}

func stationIDByCode(t *testing.T, db *store.DB, code string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT id FROM operator_stations WHERE code=?`, code).Scan(&id); err != nil {
		t.Fatalf("station %s: %v", code, err)
	}
	return id
}

func processOfStation(t *testing.T, db *store.DB, sid int64) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT process_id FROM operator_stations WHERE id=?`, sid).Scan(&id); err != nil {
		t.Fatalf("process of station %d: %v", sid, err)
	}
	return id
}

// TestBinWatch_PublishedAtBoot: the boot burst carries the watch list before
// any ack, and the first ack's own publish of the same list (a restarted Edge
// with nothing held asks) is held back while the boot send is in flight. A
// boot send that failed records nothing, so the first ack still asks.
func TestBinWatch_PublishedAtBoot(t *testing.T) {
	t.Parallel()
	own := []string{"SMN_F1", "SMN_H1"}
	ownDigest, err := protocol.BinWatchDigest(own)
	testutil.MustNoErr(t, err, "digest")

	eng, sent := binsEngine(t, testEngineDB(t))
	var boot []*protocol.BinWatchList
	eng.PublishBinWatchAtBoot(func(l *protocol.BinWatchList) error { boot = append(boot, l); return nil })
	if len(boot) != 1 || !slices.Equal(boot[0].Nodes, own) || boot[0].Digest != ownDigest {
		t.Fatalf("boot burst: %+v, want one list %v", boot, own)
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch(ownDigest)})
	if n := len(watchLists(t, *sent)); n != 0 {
		t.Errorf("first ack after a boot send: published %d more, want 0 (the boot send is in flight)", n)
	}

	eng, sent = binsEngine(t, testEngineDB(t))
	eng.PublishBinWatchAtBoot(func(*protocol.BinWatchList) error { return errors.New("broker down") })
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch("")})
	if n := len(watchLists(t, *sent)); n != 1 {
		t.Errorf("first ack after a failed boot send: published %d, want 1", n)
	}
}

// TestBinWatch_ASnapshotNamingTheListIsCoreHoldingIt: Core's bins snapshot
// names the watch list it answers. When that is the list last sent, Core holds
// it, as an ack quoting it would say, so a Core that restarts before any ack
// quoted the list gets it again on its first ack, inside the guard (the sim
// shape: a list sent, its snapshot back, Core restarted 30 s later). A
// snapshot naming an older list is not the last send held: the guard still
// holds the repeat while the newer list is in flight.
func TestBinWatch_ASnapshotNamingTheListIsCoreHoldingIt(t *testing.T) {
	t.Parallel()
	own, err := protocol.BinWatchDigest([]string{"SMN_F1", "SMN_H1"})
	testutil.MustNoErr(t, err, "digest")
	snapNaming := func(list string) protocol.NodeBinsSnapshot {
		snap := binsSnapshot(t, []protocol.NodeBinsRow{{Node: "SMN_F1"}, {Node: "SMN_H1"}}, nil)
		snap.ListDigest = list
		if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
			t.Fatalf("digest: %v", err)
		}
		return snap
	}

	eng, sent := binsEngine(t, testEngineDB(t))
	eng.PublishBinWatchAtBoot(func(*protocol.BinWatchList) error { return nil })
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snapNaming(own)), "apply the list's snapshot")
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch("")})
	if lists := watchLists(t, *sent); len(lists) != 1 || lists[0].Digest != own {
		t.Fatalf("Core restarted after the list's snapshot: published %+v, want the list again at once", lists)
	}

	eng, sent = binsEngine(t, testEngineDB(t))
	eng.PublishBinWatchAtBoot(func(*protocol.BinWatchList) error { return nil })
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snapNaming("an-older-list")), "apply an older list's snapshot")
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: ownedBinWatch("")})
	if n := len(watchLists(t, *sent)); n != 0 {
		t.Errorf("a snapshot of an older list: published %d, want the in-flight send held", n)
	}
}

// TestBinWatch_AListThatMovedBeforeTheFirstAckGoesOnIt (the sim shape: an
// Edge restarted while Core runs): the boot burst publishes the list and the
// first heartbeat quotes it; Core answers the burst in order, its node list
// first, so the loaders it carries move the list (a buffer spot joins) before
// its ack arrives, while no ack has yet served the family and the move's hook
// sends nothing. The first ack, equal to the quote, sends the moved list
// itself, so the copy Core built for the boot list reads "built for another
// list" until Core answers the moved list, not until the next heartbeat. Once
// the family is served a move's hook sends it, and an ack equal to the quote
// sends it no second time.
func TestBinWatch_AListThatMovedBeforeTheFirstAckGoesOnIt(t *testing.T) {
	t.Parallel()
	eng, sent := binsEngine(t, testEngineDB(t))
	eng.PublishBinWatchAtBoot(func(*protocol.BinWatchList) error { return nil })
	boot, bootDigest, ok := eng.binWatchList()
	if !ok {
		t.Fatal("fixture: the boot list has no digest")
	}
	quote := eng.OwnedDigests()[protocol.OwnedBinWatch]
	snap := binsSnapshot(t, []protocol.NodeBinsRow{{Node: "SMN_F1"}, {Node: "SMN_H1"}}, nil)
	snap.ListDigest = bootDigest
	var err error
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		t.Fatalf("digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply the boot list's snapshot")

	setCoreLoaders(t, eng, protocol.LoaderInfo{
		Name: "Homes", LoaderKey: "loader:31", Role: "produce", Layout: "dedicated_positions",
		Replenishment: "operator", OutboundDest: "FG-MARKET", InboundSource: "EMPTY-SUPER",
		Positions: []protocol.LoaderPosition{
			{CoreNodeName: "SMN_H1", PayloadCode: "PART-A", HomeKind: protocol.LoaderHomeKindHome, Ordinal: 1},
			{CoreNodeName: "SMN_F1", HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 2},
			{CoreNodeName: "SMN_F2", HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 3},
		},
	})
	eng.stationService.WatchedBinNodes() // a reader rebuilds the lists; the hook runs unserved
	moved, movedDigest, _ := eng.binWatchList()
	if slices.Equal(moved, boot) {
		t.Fatalf("fixture: the node list left the list at %v", boot)
	}
	if n := len(watchLists(t, *sent)); n != 0 {
		t.Fatalf("fixture: %d lists sent before any ack served the family", n)
	}

	ack := func(quote string, confirm string) {
		eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: confirm},
			Owned: map[string]protocol.OwnedAnswer{protocol.OwnedBinWatch: {Digest: quote}}})
	}
	ack(quote, snap.Digest) // Core holds the boot list: equal to the quote
	if lists := watchLists(t, *sent); len(lists) != 1 || lists[0].Digest != movedDigest || !slices.Equal(lists[0].Nodes, moved) {
		t.Fatalf("the first ack, equal to the boot quote, sent %+v; want the moved list %v once: a list that moved "+
			"before the first ack waits for the next heartbeat, and the copy reads %q until then", lists, moved, corecopy.NotActableOtherList)
	}

	// Core answers the moved list: the copy is actable.
	next := binsSnapshot(t, []protocol.NodeBinsRow{{Node: "SMN_F1"}, {Node: "SMN_F2"}, {Node: "SMN_H1"}}, nil)
	next.ListDigest = movedDigest
	if next.Digest, err = protocol.NodeBinsDigest(next); err != nil {
		t.Fatalf("digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(next), "apply the moved list's snapshot")
	quote = eng.OwnedDigests()[protocol.OwnedBinWatch]
	ack(quote, next.Digest)
	if ok, why := eng.BinsActable(); !ok {
		t.Errorf("after Core answered the moved list: not actable (%q)", why)
	}

	// Served: a move between a quote and its ack goes from its hook, once.
	sid := stationIDByCode(t, eng.db, "LDR-BINS-ST")
	if _, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: processOfStation(t, eng.db, sid), OperatorStationID: &sid,
		CoreNodeName: "SMN_H2", Code: "SMN_H2", Name: "SMN_H2", Sequence: 2, Enabled: true}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	eng.stationService.WatchedBinNodes()
	ack(quote, next.Digest)
	if lists := watchLists(t, *sent); len(lists) != 2 || !slices.Contains(lists[1].Nodes, "SMN_H2") {
		t.Errorf("a served move and an ack equal to the quote before it: sent %+v, want the hook's one send", lists)
	}
}

// TestBinsActable_FromTheBook: the engine's own reading of the rule, through
// a snapshot applied and the acks that follow it.
func TestBinsActable_FromTheBook(t *testing.T) {
	t.Parallel()
	eng, _ := binsEngine(t, testEngineDB(t))
	clock := time.Now()
	eng.feeds.now = func() time.Time { return clock }
	own, err := protocol.BinWatchDigest([]string{"SMN_F1", "SMN_H1"})
	testutil.MustNoErr(t, err, "digest")
	if ok, why := eng.BinsActable(); ok || why != corecopy.NotActableNothingHeld {
		t.Fatalf("before any snapshot: %v %q", ok, why)
	}
	snap := binsSnapshot(t, []protocol.NodeBinsRow{{Node: "SMN_F1"}, {Node: "SMN_H1"}}, nil)
	snap.ListDigest = own
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		t.Fatalf("digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply")
	if ok, why := eng.BinsActable(); ok || why != corecopy.NotActableNoAck {
		t.Errorf("held, no ack yet: %v %q", ok, why)
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: snap.Digest}, Owned: ownedBinWatch(own)})
	if ok, why := eng.BinsActable(); !ok {
		t.Errorf("confirmed by the last ack: not actable (%q)", why)
	}
	clock = clock.Add(corecopy.ActableAckWithin + time.Second)
	if ok, why := eng.BinsActable(); ok || why != corecopy.NotActableAckOld {
		t.Errorf("no ack for %v: %v %q", corecopy.ActableAckWithin, ok, why)
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: "a-different-digest"}, Owned: ownedBinWatch(own)})
	if ok, why := eng.BinsActable(); ok || why != corecopy.NotActableNotConfirmed {
		t.Errorf("a Core that restarted (quotes another digest): %v %q", ok, why)
	}
}

// holdGroupRow gives eng a bins copy holding one group row: the group's
// members as Core answers a watched group (row v2).
func holdGroupRow(t *testing.T, eng *Engine, group string, members ...string) {
	t.Helper()
	snap := protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{{Node: group, State: protocol.BinsStateGroup, Members: members}}}
	for _, m := range members {
		snap.Rows = append(snap.Rows, protocol.NodeBinsRow{Node: m, State: protocol.BinsStateEmpty})
	}
	var err error
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		t.Fatalf("digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply")
}

// TestContainmentNodeMatches_FromTheContainmentCopy: a group containment
// destination's members are the containment copy's children; no copy held is
// no match.
//
// Scar: the first containment release matched a claim's destination to the
// tile's node by equality. A claim names the hold group and the tile its child,
// so no claim ever covered the node and every release was refused. A group
// destination matches its members.
func TestContainmentNodeMatches_FromTheContainmentCopy(t *testing.T) {
	t.Parallel()
	eng, _ := binsEngine(t, testEngineDB(t))
	if eng.containmentNodeMatches("QC-GRP", "A") {
		t.Error("no containment copy held: matched a member")
	}
	if !eng.containmentNodeMatches("QC-1", "QC-1") {
		t.Error("a concrete destination did not match itself")
	}
	snap := protocol.ContainmentSnapshot{Destinations: []protocol.ContainmentDestination{
		{Node: "QC-GRP", Children: []string{"QC-GRP.A", "QC-GRP.B"}, Bins: []protocol.ContainmentBin{}}}}
	var err error
	if snap.Digest, err = protocol.ContainmentDigest(snap); err != nil {
		t.Fatalf("digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyContainmentSnapshot(snap), "apply")
	for _, n := range []string{"QC-GRP.A", "B"} {
		if !eng.containmentNodeMatches("QC-GRP", n) {
			t.Errorf("%s did not match the group's member", n)
		}
	}
	if eng.containmentNodeMatches("QC-GRP", "C") {
		t.Error("a non-member matched")
	}
}

// TestNodeBins_ApplyRowsPatchesTheCopyKeepsItsDigest: the rows a refused write
// carries replace those rows in the held copy and fire the event for the nodes
// that changed; the held digest still names the snapshot Core sent, so the
// next heartbeat compare fetches Core's current one. A row for a name the copy
// does not hold is not added, and with no copy held the rows are dropped.
func TestNodeBins_ApplyRowsPatchesTheCopyKeepsItsDigest(t *testing.T) {
	t.Parallel()
	eng, _ := binsEngine(t, testEngineDB(t))
	var events []NodeBinsUpdatedEvent
	eng.Events.SubscribeTypes(func(ev Event) {
		events = append(events, ev.Payload.(NodeBinsUpdatedEvent))
	}, EventNodeBinsUpdated)

	eng.ApplyNodeBinsRows([]protocol.NodeBinsRow{{Node: "SMN_F1", State: protocol.BinsStateEmpty}})
	if eng.LocalNodeBins().Held || len(events) != 0 {
		t.Fatalf("rows with no copy held: held %v, events %+v; want dropped", eng.LocalNodeBins().Held, events)
	}

	snap := binsSnapshot(t, []protocol.NodeBinsRow{
		{Node: "SMN_F1", State: protocol.BinsStateOccupied, Occupied: true, BinID: 7, PayloadCode: "PART-A", Stocked: true},
		{Node: "SMN_H1", State: protocol.BinsStateEmpty},
	}, nil)
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply")
	events = nil
	eng.ApplyNodeBinsRows([]protocol.NodeBinsRow{
		{Node: "SMN_F1", State: protocol.BinsStateOccupied, Occupied: true, BinID: 8, PayloadCode: "PART-B", Stocked: true},
		{Node: "SMN_H1", State: protocol.BinsStateEmpty},
		{Node: "NOT-WATCHED", State: protocol.BinsStateEmpty},
	})
	st := eng.LocalNodeBins()
	if r := st.Rows["SMN_F1"]; r.BinID != 8 || r.PayloadCode != "PART-B" {
		t.Errorf("SMN_F1 = %+v, want Core's row (bin 8, PART-B)", r)
	}
	if _, added := st.Rows["NOT-WATCHED"]; added {
		t.Error("a row for a name the copy does not hold was added")
	}
	if got := eng.FeedDigests()[protocol.FeedBins]; got != snap.Digest {
		t.Errorf("heartbeat bins = %q, want the held snapshot's %q", got, snap.Digest)
	}
	if len(events) != 1 || !slices.Equal(events[0].Nodes, []string{"SMN_F1"}) {
		t.Errorf("events = %+v, want one naming SMN_F1", events)
	}
}

// holdActableBins gives eng a bins copy it may decide from: rows as Core
// answered this Edge's current watch list (its list digest), confirmed by a
// heartbeat ack taken now. A decision site's test holds what Core says here
// instead of answering an HTTP read.
func holdActableBins(t *testing.T, eng *Engine, rows ...protocol.NodeBinsRow) {
	t.Helper()
	testutil.MustNoErr(t, pushBins(eng, rows...), "holdActableBins")
}

// pushBins is holdActableBins for a fake Core that pushes its table from its
// own goroutine (an HTTP handler that changed a bin): an error instead of a
// test failure.
func pushBins(eng *Engine, rows ...protocol.NodeBinsRow) error {
	_, own, ok := eng.binWatchList()
	if !ok {
		return errors.New("the watch list has no digest")
	}
	for i := range rows {
		if rows[i].State == "" {
			rows[i].State = protocol.BinsStateEmpty
			if rows[i].Occupied {
				rows[i].State = protocol.BinsStateOccupied
			}
		}
	}
	snap := protocol.NodeBinsSnapshot{ListDigest: own, Rows: rows, Groups: []protocol.NodeBinsGroup{}}
	var err error
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		return fmt.Errorf("digest: %w", err)
	}
	if err := eng.ApplyNodeBinsSnapshot(snap); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	ackHeld(eng)
	if ok, why := eng.BinsActable(); !ok {
		return fmt.Errorf("the copy is not actable (%s)", why)
	}
	return nil
}

// TestBinsForDecision_FailsClosed: a decision reads rows only from a copy it
// may decide from; otherwise every name is refused with Actable's reason and
// the operator's sentence. A name with no row is absent (binsForDecision) or
// refused as unwatched (binsRowAt); an unknown name is a row, never empty.
func TestBinsForDecision_FailsClosed(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	_, err := eng.binsForDecision("SMN_A1")
	var nc *BinsNotCurrent
	if !errors.As(err, &nc) || nc.Node != "SMN_A1" || nc.Why != corecopy.NotActableNothingHeld {
		t.Fatalf("nothing held: err = %v, want BinsNotCurrent{SMN_A1, %q}", err, corecopy.NotActableNothingHeld)
	}
	if got, want := err.Error(), "Core has not answered for SMN_A1, nothing was done"; got != want {
		t.Errorf("sentence = %q, want %q", got, want)
	}
	holdActableBins(t, eng,
		protocol.NodeBinsRow{Node: "SMN_A1", Occupied: true, BinID: 7},
		protocol.NodeBinsRow{Node: "SMN_GONE", State: protocol.BinsStateUnknown})
	rows, err := eng.binsForDecision("SMN_A1", "SMN_GONE", "SMN_NOT_WATCHED")
	testutil.MustNoErr(t, err, "actable")
	if rows["SMN_A1"].BinID != 7 || rows["SMN_GONE"].State != protocol.BinsStateUnknown {
		t.Errorf("rows = %+v", rows)
	}
	if _, ok := rows["SMN_NOT_WATCHED"]; ok {
		t.Error("a name the copy holds no row for was answered")
	}
	if _, err := eng.binsRowAt("SMN_NOT_WATCHED"); !errors.As(err, &nc) || nc.Why != NotActableUnwatched {
		t.Errorf("binsRowAt unwatched: %v, want BinsNotCurrent{%q}", err, NotActableUnwatched)
	}
	eng.feeds.now = func() time.Time { return time.Now().Add(corecopy.ActableAckWithin + time.Second) }
	if _, err := eng.binsRowAt("SMN_A1"); !errors.As(err, &nc) || nc.Why != corecopy.NotActableAckOld {
		t.Errorf("ack aged out: %v, want BinsNotCurrent{%q}", err, corecopy.NotActableAckOld)
	}
}

// TestLocalNodeBins_TheSignReadsTheDoorsRule: the state the station's sign
// reads carries the doors' rule (Actable): nothing held on a fresh Edge, no
// reason while the doors may decide, and Actable's reason once
// the ack is 100 s old, where the display rule (CurrentAt) still calls the copy
// current. The boards are told each turn once (lookAtSign), so an idle
// station's sign moves.
func TestLocalNodeBins_TheSignReadsTheDoorsRule(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	if st := eng.LocalNodeBins(); st.Held || st.Why != corecopy.NotActableNothingHeld {
		t.Fatalf("a fresh Edge: %+v, want nothing held, %q", st, corecopy.NotActableNothingHeld)
	}
	at := time.Now()
	eng.feeds.now = func() time.Time { return at }
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "SMN_A1", Occupied: true, BinID: 7})
	if st := eng.LocalNodeBins(); !st.Held || st.Why != "" {
		t.Fatalf("held and acked: %+v, want the doors free to decide", st)
	}
	nudges, _ := agingEvents(eng)
	eng.lookAtSign()
	if *nudges != 0 {
		t.Errorf("%d board nudges with the sign as it was told at the ack, want 0", *nudges)
	}
	at = at.Add(corecopy.ActableAckWithin + 25*time.Second)
	st := eng.LocalNodeBins()
	if st.Why != corecopy.NotActableAckOld {
		t.Errorf("the ack 100 s old: %+v, want %q", st, corecopy.NotActableAckOld)
	}
	if _, old := corecopy.CurrentAt(st.ReceivedAt, st.ConfirmedAt, st.Restored, at); old {
		t.Fatalf("fixture: the display rule already calls the copy old at 100 s; the window is not tested")
	}
	eng.lookAtSign()
	eng.lookAtSign()
	if *nudges != 1 {
		t.Errorf("%d board nudges as the copy aged, want 1", *nudges)
	}
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: eng.copies.Digest(protocol.FeedBins)}})
	if *nudges != 2 {
		t.Errorf("%d board nudges once Core answers again, want 2", *nudges)
	}
}

// TestWaitsOnCore_TheRefusalsThatEndWhenCoreAnswers: the one reading of "the
// Edge is waiting on Core" (WaitsOnCore) is true for the bins copy's refusal,
// for a Core not yet heard at a changeover's act, and for an ask still out,
// wrapped or bare, and false for a refusal a person must act on. None of the
// waiting sentences asks for a second press, and only one with something out
// at Core says it waits: where nothing was sent or held, the sentence is that
// Core has not answered and nothing was done.
func TestWaitsOnCore_TheRefusalsThatEndWhenCoreAnswers(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	_, unread := eng.binsRowAt("SMN_A1")
	beforeAnyAck(eng)
	notHeard := corelink.Cannot(startDoor, eng.link.Takes(protocol.AskChangeoverAct))
	waiting := map[string]error{
		"the bins copy":           unread,
		"wrapped":                 fmt.Errorf("node X: %w", unread),
		"no ack at the act":       notHeard,
		"an ask out":              ErrAskPending,
		"a start already waiting": errNoAnswerYet("cannot start changeover — a start or cancel for this process is already waiting on Core"),
	}
	for name, err := range waiting {
		if !WaitsOnCore(err) {
			t.Errorf("%s: WaitsOnCore(%v) = false, want true", name, err)
		}
		if s := strings.ToLower(err.Error()); strings.Contains(s, "again") {
			t.Errorf("%s: %q asks for a second press", name, err)
		}
		out := name == "an ask out" || name == "a start already waiting"
		if s := err.Error(); !out && (!strings.Contains(s, "Core has not answered") ||
			!strings.HasSuffix(s, ", nothing was done") || strings.Contains(strings.ToLower(s), "wait")) {
			t.Errorf("%s: %q, want it to say Core has not answered and nothing was done, and not to say it waits", name, err)
		}
	}
	for name, err := range map[string]error{
		"nil":            nil,
		"a person's":     errors.New("node X: order 1 is already bringing a bin to X — wait for it to land"),
		"core refused":   &CoreRefusal{Status: 409, Sentence: "no"},
		"an older Core":  corelink.Cannot(startDoor, corelink.ErrCoreOlder),
		"a running move": fmt.Errorf("%w: X holds BIN-1.", ErrRunningPositionMove),
	} {
		if WaitsOnCore(err) {
			t.Errorf("%s: WaitsOnCore(%v) = true, want false", name, err)
		}
	}
}

// holdActableContainment gives eng a containment copy it may decide from: the
// destinations as Core sent them, confirmed by a heartbeat ack taken now.
func holdActableContainment(t *testing.T, eng *Engine, dests ...protocol.ContainmentDestination) {
	t.Helper()
	snap := protocol.ContainmentSnapshot{Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{},
		Destinations: dests}
	var err error
	if snap.Digest, err = protocol.ContainmentDigest(snap); err != nil {
		t.Fatalf("holdActableContainment: digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyContainmentSnapshot(snap), "holdActableContainment: apply")
	ackHeld(eng)
	if _, err := eng.containmentForDecision("any"); err != nil {
		t.Fatalf("holdActableContainment: not actable: %v", err)
	}
}

// ackHeld is a heartbeat ack, taken now, from a Core that holds every feed
// digest eng holds and eng's watch list: each held copy is confirmed by it.
func ackHeld(eng *Engine) {
	// The same Core: the kinds it answered, it still answers, and it keeps
	// presses if it did, or takes them from the log.
	_, own, _ := eng.binWatchList()
	acts := slices.DeleteFunc(slices.Clone(actKinds), func(kind string) bool { return !eng.link.TakesAct(kind) })
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: heldFeeds(eng), Owned: ownedBinWatch(own), Asks: kindsNow(eng), Acts: acts,
		KeepPresses: eng.link.ChecksLate()})
}

// binsRowsOf is what Core's bins table says for rows written as node-bins
// answers (the HTTP stubs' tables), plus an empty row for each name in also
// that rows leaves out (the stubs answer any name as an empty node Core has).
// Stocked is the count above zero, Partial above zero and below the row's
// capacity; Epoch the delta epoch. Sorted by name.
func binsRowsOf(rows map[string]protocol.NodeBinInfo, also ...string) []protocol.NodeBinsRow {
	names := map[string]bool{}
	for n := range rows {
		names[n] = true
	}
	for _, n := range also {
		if n != "" {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	slices.Sort(sorted)
	out := make([]protocol.NodeBinsRow, 0, len(sorted))
	for _, n := range sorted {
		b := rows[n]
		r := protocol.NodeBinsRow{Node: n, State: protocol.BinsStateEmpty, Occupied: b.Occupied}
		if b.Occupied {
			r.State = protocol.BinsStateOccupied
			r.BinID, r.BinLabel, r.BinTypeCode, r.Bare, r.PayloadCode = b.BinID, b.BinLabel, b.BinTypeCode, b.Bare, b.PayloadCode
			r.Stocked = b.UOPRemaining > 0
			r.Partial = b.UOPRemaining > 0 && b.UOPRemaining < b.UOPCapacity
			r.UOPCapacity, r.Epoch = b.UOPCapacity, b.DeltaEpoch
			r.Manifest, r.ManifestConfirmed = b.Manifest, b.ManifestConfirmed
			r.TotesOnCart, r.TotesPerLayer = b.TotesOnCart, b.TotesPerLayer
			r.HeldSince, r.HeldFor = b.HeldSince, b.HeldFor
			if b.HeldSince != "" {
				r.HeldUOP = b.UOPRemaining
			}
		}
		out = append(out, r)
	}
	return out
}

// holdCoreRows holds, as a table eng may decide from, what an HTTP stub's
// node-bins table says (binsRowsOf): the fixtures that answered node-bins
// over HTTP hold the same answer for the sites that read the table.
func holdCoreRows(t *testing.T, eng *Engine, rows map[string]protocol.NodeBinInfo, also ...string) {
	t.Helper()
	holdActableBins(t, eng, binsRowsOf(rows, also...)...)
}

// holdProcessNodes holds, as a table eng may decide from, the answer
// fakeCoreBinServer gives for any node: every process node in eng's store
// occupied (or not) by one bin carrying payload, bin 77.
func holdProcessNodes(t *testing.T, eng *Engine, occupied bool, payload string) {
	t.Helper()
	nodes, err := eng.db.ListProcessNodes()
	testutil.MustNoErr(t, err, "holdProcessNodes")
	rows := map[string]protocol.NodeBinInfo{}
	for _, n := range nodes {
		b := protocol.NodeBinInfo{NodeName: n.CoreNodeName, Occupied: occupied}
		if occupied {
			b.PayloadCode, b.BinID = payload, 77
		}
		rows[n.CoreNodeName] = b
	}
	holdCoreRows(t, eng, rows)
}

// placesOf is every place a REQUEST or a keeper may read in eng's store: each
// process node, and each place a claim names (its line, paired positions,
// staging and keep-staged spot). Sorted, each once.
func placesOf(t *testing.T, eng *Engine) []string {
	t.Helper()
	rows, err := eng.db.DB.Query(`SELECT core_node_name FROM process_nodes
		UNION SELECT core_node_name FROM style_node_claims
		UNION SELECT paired_core_node FROM style_node_claims
		UNION SELECT inbound_staging FROM style_node_claims
		UNION SELECT outbound_staging FROM style_node_claims
		UNION SELECT keep_staged_node FROM style_node_claims`)
	testutil.MustNoErr(t, err, "placesOf")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		testutil.MustNoErr(t, rows.Scan(&n), "placesOf")
		if n != "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// holdPlaces holds, as a table eng may decide from, what a node-bins stub
// answering by name says (answer) for every place in eng's store (placesOf):
// a name answer leaves out (ok false) gets no row.
func holdPlaces(t *testing.T, eng *Engine, answer func(name string) (protocol.NodeBinInfo, bool)) {
	t.Helper()
	rows := map[string]protocol.NodeBinInfo{}
	for _, n := range placesOf(t, eng) {
		if b, ok := answer(n); ok {
			rows[n] = b
		}
	}
	holdCoreRows(t, eng, rows)
}

// occupiedAt is a node-bins answer occupied exactly at the names given, as
// the census and press stubs answer.
func occupiedAt(names ...string) func(string) (protocol.NodeBinInfo, bool) {
	return func(n string) (protocol.NodeBinInfo, bool) {
		return protocol.NodeBinInfo{NodeName: n, Occupied: slices.Contains(names, n)}, true
	}
}

// everyAs is a node-bins answer of one verdict for every name, as
// headOccupancyStub answers.
func everyAs(occupied bool) func(string) (protocol.NodeBinInfo, bool) {
	return func(n string) (protocol.NodeBinInfo, bool) {
		return protocol.NodeBinInfo{NodeName: n, Occupied: occupied}, true
	}
}

// speaksBins is whether the last heartbeat ack answered the watch family (in
// BinWatch, or in the owned map: the family's served): false before the first
// ack and after an ack from a Core without the feed.
func speaksBins(e *Engine) bool {
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	return e.feeds.ownedLocked(protocol.OwnedBinWatch).served
}
