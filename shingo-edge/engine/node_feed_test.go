package engine

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/service"
	"shingoedge/store/stations"
)

// A node list that marks a node as claimed by another station refuses no save:
// the node becomes a position here as any other does (the picker greys it;
// the save takes it).
func TestSetNodes_ANodeAnotherStationClaimsIsSaved(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	var resp protocol.NodeListResponse
	testutil.MustNoErr(t, json.Unmarshal([]byte(`{"nodes":[{"name":"CT-N1","node_type":"","claimed_by":"Line B"}],"digest":"ct1"}`), &resp), "decode")
	e.ApplyNodeList(&resp)
	pid, err := e.db.CreateProcess("CT-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	screen, err := e.db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "CT screen"})
	testutil.MustNoErr(t, err, "screen")
	_, err = e.stationService.SetNodes(screen, []string{"CT-N1"})
	testutil.MustNoErr(t, err, "the save")
	rows, err := e.db.ListProcessNodesByStation(screen)
	testutil.MustNoErr(t, err, "positions")
	if len(rows) != 1 || rows[0].CoreNodeName != "CT-N1" {
		t.Fatalf("positions after the save = %+v, want CT-N1", rows)
	}
}

// The node-list digest is held only once the reply applied; an empty loader
// set from Core is a value like any other and its digest is held; a reply with
// no digest (an older Core) applies and holds nothing.
func TestApplyNodeList_HoldsTheDigestItApplied(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		resp     protocol.NodeListResponse
		wantHeld string
	}{
		{"with loaders", protocol.NodeListResponse{Nodes: feedspinNodes(), Loaders: feedspinLoaders(), Digest: "n1"}, "n1"},
		{"empty loader set", protocol.NodeListResponse{Nodes: feedspinNodes(), Digest: "n2"}, "n2"},
		{"older Core, no digest", protocol.NodeListResponse{Nodes: feedspinNodes(), Loaders: feedspinLoaders()}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testEngine(t, testEngineDB(t))
			e.ApplyNodeList(&c.resp)
			if got := e.copies.Digest(protocol.FeedNodes); got != c.wantHeld {
				t.Errorf("held nodes digest = %q, want %q", got, c.wantHeld)
			}
			if len(e.CoreNodes()) != 2 {
				t.Errorf("core nodes = %d, want 2 (the reply applied)", len(e.CoreNodes()))
			}
		})
	}
}

// A loader cache write that fails leaves the old digest held, so the next
// heartbeat differs and Core sends again.
func TestApplyNodeList_FailedLoaderWriteKeepsTheOldDigest(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	e := testEngine(t, db)
	e.ApplyNodeList(&protocol.NodeListResponse{Nodes: feedspinNodes(), Loaders: feedspinLoaders(), Digest: "n1"})
	_, err := db.DB.Exec(`ALTER TABLE core_loaders RENAME TO core_loaders_hidden`)
	testutil.MustNoErr(t, err, "hide core_loaders")

	e.ApplyNodeList(&protocol.NodeListResponse{Nodes: feedspinNodes(), Loaders: feedspinLoaders(), Digest: "n2"})
	if got := e.copies.Digest(protocol.FeedNodes); got != "n1" {
		t.Errorf("held nodes digest after a failed loader write = %q, want the old n1", got)
	}
}

// TestNodeListCopy_SurvivesARestart: a restarted Edge has Core's node list,
// carrier lists and carrier families before it hears Core. It checks a screen's
// positions against the list, knows what each part rides, and quotes the
// digest, so Core sends none of it again; the list Core answers the boot's
// request with, the same one, applies nothing.
func TestNodeListCopy_SurvivesARestart(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	list := &protocol.NodeListResponse{Digest: "n1", PlantWide: true, Loaders: feedspinLoaders(),
		Nodes:           append(feedspinNodes(), protocol.NodeInfo{Name: "GRP-1", NodeType: protocol.NodeClassNGRP}),
		PayloadBinTypes: feedspinBinTypes(), Family: map[string]string{"TOTE-1": "tote"}}
	first.ApplyNodeList(list)

	eng := restartedEdge(t, first)
	eng.stationService.SetCoreNodeResolver(eng.coreNodeNameSet)
	if got, want := eng.CoreNodes(), first.CoreNodes(); len(want) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the nodes are %v, want %v", got, want)
	}
	if got, want := eng.CoreNodeKinds(), first.CoreNodeKinds(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the kinds are %+v, want %+v", got, want)
	}
	if got, known := eng.partCarriers("PART-A"); !known || !reflect.DeepEqual(got, []string{"TOTE-1"}) {
		t.Errorf("after a restart PART-A rides %v (Core's lists known: %v), want TOTE-1", got, known)
	}
	if got := eng.BinTypeFamilies()["TOTE-1"]; got != "tote" {
		t.Errorf("after a restart TOTE-1's family is %q, want tote", got)
	}
	pid, err := eng.db.CreateProcess("SYN-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	screen, err := eng.db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "SYN screen"})
	testutil.MustNoErr(t, err, "screen")
	if _, err := eng.stationService.SetNodes(screen, []string{"LN-9"}); !errors.Is(err, service.ErrUnknownCoreNodes) {
		t.Errorf("a position Core's list does not hold, saved before Core is heard: %v, want it refused", err)
	}
	if got := eng.FeedDigests()[protocol.FeedNodes]; got != "n1" {
		t.Errorf("after a restart the heartbeat quotes %q for the node list, want n1", got)
	}
	generation, written := eng.PlantGeneration(), totalChanges(t, eng.db)
	eng.ApplyNodeList(list)
	if eng.PlantGeneration() != generation || totalChanges(t, eng.db) != written {
		t.Error("the list the restart kept, sent again, applied again")
	}
}

// TestNodeListCopy_AStopAfterTheLoadersHasCoreSendAgain: the loaders of a new
// list are written, then the row with its nodes and digest. An Edge stopped
// between the two starts on the old nodes beside the new loaders and quotes
// neither list, so Core sends the whole of its own, were it even the old one
// again.
func TestNodeListCopy_AStopAfterTheLoadersHasCoreSendAgain(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	first.ApplyNodeList(&protocol.NodeListResponse{Digest: "n1", Nodes: feedspinNodes(), Loaders: feedspinLoaders()})
	_, err := first.db.Exec(`CREATE TRIGGER stops BEFORE UPDATE OF body ON feed_copy BEGIN SELECT RAISE(FAIL, 'stopped'); END`)
	testutil.MustNoErr(t, err, "the stop")
	first.ApplyNodeList(&protocol.NodeListResponse{Digest: "n2", Nodes: []protocol.NodeInfo{{Name: "LN-3"}},
		Loaders: []protocol.LoaderInfo{sharedLoaderInfo("LD-2", "produce", "operator", "PART-B", 0, 0)}})

	eng := restartedEdge(t, first)
	loaders, err := eng.db.ListCoreLoaders()
	testutil.MustNoErr(t, err, "loaders")
	if len(loaders) != 1 || loaders[0].LoaderKey != "loader:LD-2" {
		t.Fatalf("fixture: the loaders after the stop are %+v, want the new list's", loaders)
	}
	if _, old := eng.CoreNodes()["LN-1"]; !old {
		t.Errorf("after the stop the nodes are %v, want the list kept before it", eng.CoreNodes())
	}
	if got := eng.FeedDigests()[protocol.FeedNodes]; got != "" {
		t.Errorf("after the stop the heartbeat quotes %q for the node list, want none", got)
	}
}

// The catalog digest is held after the rows land; an older Core's reply holds
// nothing.
func TestApplyCatalog_HoldsTheDigest(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	entries := []protocol.CatalogPayloadInfo{{ID: 1, Name: "Part A", Code: "PART-A", UOPCapacity: 24}}
	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Payloads: entries})
	if got := e.copies.Digest(protocol.FeedCatalog); got != "" {
		t.Errorf("older Core's reply held %q, want nothing", got)
	}
	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Payloads: entries, Digest: "c1"})
	if got := e.copies.Digest(protocol.FeedCatalog); got != "c1" {
		t.Errorf("held catalog digest = %q, want c1", got)
	}
}

// TestApplyCatalog_TheHeldDigestWritesNothing: a catalog whose digest is the
// one held applies none of its rows (here a row that differs, so a write would
// show) and keeps the digest and its received time; one with no digest (an
// older Core) still applies.
func TestApplyCatalog_TheHeldDigestWritesNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	e := testEngine(t, db)
	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Digest: "c1",
		Payloads: []protocol.CatalogPayloadInfo{{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 24}}})
	first, _, _ := e.FeedTimes(protocol.FeedCatalog)
	capacity := func() int {
		t.Helper()
		row, err := db.GetPayloadCatalogByCode("PART-A")
		testutil.MustNoErr(t, err, "read PART-A")
		return row.UOPCapacity
	}

	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Digest: "c1",
		Payloads: []protocol.CatalogPayloadInfo{{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 99}}})
	if got := capacity(); got != 24 {
		t.Errorf("PART-A capacity after the held digest = %d, want 24: the rows were written", got)
	}
	if got := e.copies.Digest(protocol.FeedCatalog); got != "c1" {
		t.Errorf("held catalog digest = %q, want c1", got)
	}
	if again, _, _ := e.FeedTimes(protocol.FeedCatalog); first.IsZero() || again.Before(first) {
		t.Errorf("received time %v after %v: the held digest must still be received (the screens' as-of)", again, first)
	}

	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{
		Payloads: []protocol.CatalogPayloadInfo{{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 99}}})
	if got := capacity(); got != 99 {
		t.Errorf("PART-A capacity after an older Core's reply = %d, want 99: a reply with no digest applies", got)
	}
}

// TestApplyCatalog_StaleDigestTakesTheManifestLines: an Edge holding an older
// catalog (no lines, digest c1) is sent the current one, whose row carries its
// manifest template lines (digest c2). The lines land in the Edge's catalog
// copy, the new digest is held, and the next heartbeat quotes it, so Core
// stops sending.
func TestApplyCatalog_StaleDigestTakesTheManifestLines(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	e := testEngine(t, db)
	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Digest: "c1",
		Payloads: []protocol.CatalogPayloadInfo{{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 24}}})
	lines := []protocol.ManifestItem{{PartNumber: "PN-A1", PartsPerCycle: 2, Description: "left"}}
	e.ApplyCatalog(&protocol.CatalogPayloadsResponse{Digest: "c2",
		Payloads: []protocol.CatalogPayloadInfo{{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 24, Manifest: lines}}})

	row, err := db.GetPayloadCatalogByCode("PART-A")
	testutil.MustNoErr(t, err, "read PART-A")
	if !reflect.DeepEqual(row.Manifest, lines) {
		t.Errorf("PART-A lines = %+v, want %+v", row.Manifest, lines)
	}
	if got := e.FeedDigests()[protocol.FeedCatalog]; got != "c2" {
		t.Errorf("heartbeat quotes catalog %q, want c2", got)
	}
}

// The heartbeat names the node list, the scene and the catalog: the held
// digests, the scene revision the geometry store holds, "" where nothing is
// held yet.
func TestFeedDigests_NodesSceneCatalog(t *testing.T) {
	t.Parallel()
	e := testEngine(t, testEngineDB(t))
	got := e.FeedDigests()
	for _, key := range []string{protocol.FeedNodes, protocol.FeedScene, protocol.FeedCatalog} {
		if d, ok := got[key]; !ok || d != "" {
			t.Errorf("fresh Edge: %s = %q (present %v), want present and empty", key, d, ok)
		}
	}

	pts, eds := completeScene()
	e.ApplyNodeList(&protocol.NodeListResponse{Nodes: feedspinNodes(), Digest: "n1",
		ScenePoints: pts, SceneEdges: eds, SceneRevision: "rev-1"})
	got = e.FeedDigests()
	if got[protocol.FeedNodes] != "n1" || got[protocol.FeedScene] != "rev-1" {
		t.Errorf("after a reply: %v, want nodes n1 and scene rev-1", got)
	}
}
