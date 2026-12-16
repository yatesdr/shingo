//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// TestApiCreateLoader_KeepsTheKindTheOperatorChose pins that create keeps the
// loader kind the form's first question chose: "Single window" is
// funnel_windows (one window filled at a time), and loaderPayload sends it on
// create as on edit. The kind is a property of the loader, like layout, so it
// is accepted before any window is dragged in.
//
// Scar: apiCreateLoader's request struct once had no funnel_windows field, so
// the value decoded into nothing: answer "Single window", press Create, and the
// modal reopened showing "Multi window", with no error.
func TestApiCreateLoader_KeepsTheKindTheOperatorChose(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	rr := postJSON(t, h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name":          "FUNNEL-CREATE",
		"role":          "produce",
		"layout":        "shared_window",
		"replenishment": "operator",
		// The operator answered "Single window".
		"funnel_windows": true,
	})
	if rr.Code != 200 {
		t.Fatalf("create returned %d, body=%s", rr.Code, rr.Body.String())
	}

	got, err := loaders.GetLoaderByName(db.DB, "FUNNEL-CREATE", "produce")
	if err != nil || got == nil {
		t.Fatalf("read back the created loader: %v", err)
	}
	if !got.FunnelWindows {
		t.Errorf("funnel_windows = false, want true — the operator chose Single window on the "+
			"form's first question, the client sent it, and create dropped it. The loader they "+
			"just made spreads carriers across every window instead of filling one at a time, "+
			"and the form reopens showing Multi window with no error (loader id=%d)", got.ID)
	}
}

// The other half of the same round trip: NOT choosing single window has to keep
// meaning multi window. A create path that accepted the field but defaulted it
// wrong would pass the test above and still be broken, in the direction that
// affects every loader anyone has ever made rather than the ones made since.
func TestApiCreateLoader_DefaultsToSpreadWhenTheKindIsNotSingleWindow(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	rr := postJSON(t, h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name":          "SPREAD-CREATE",
		"role":          "produce",
		"layout":        "shared_window",
		"replenishment": "operator",
		// funnel_windows deliberately absent, which is what every client that
		// predates the field sends, and what "Multi window" sends today.
	})
	if rr.Code != 200 {
		t.Fatalf("create returned %d, body=%s", rr.Code, rr.Body.String())
	}

	got, err := loaders.GetLoaderByName(db.DB, "SPREAD-CREATE", "produce")
	if err != nil || got == nil {
		t.Fatalf("read back the created loader: %v", err)
	}
	if got.FunnelWindows {
		t.Errorf("funnel_windows = true, want false — an absent field must mean spread, which "+
			"is what every loader at every plant is today (loader id=%d)", got.ID)
	}
}

// TestApiDeleteLoader_ReleasesTheLoadersPositions:
// deleting a loader on the Loaders page archives it and
// releases what it held: its positions (a home and a buffer), its part rows
// and its carrier mix. Four Core readers find a position by its node and never
// ask whether its loader is archived (the home read, the home-and-layout read,
// the placement members, and the finder's full-carrier rule through the
// first), so a kept row left an archived loader's position a loader's to them.
// The loader's own row stays, archived, for the history that names it.
func TestApiDeleteLoader_ReleasesTheLoadersPositions(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	home := &nodes.Node{Name: "SYN-ARCH-HOME", Enabled: true}
	buf := &nodes.Node{Name: "SYN-ARCH-BUF", Enabled: true}
	for _, n := range []*nodes.Node{home, buf} {
		testutil.MustNoErr(t, db.CreateNode(n), "create "+n.Name)
	}
	id, err := db.CreateLoader(loaders.Loader{Name: "SYN-ARCH-LOADER", Role: loaders.RoleProduce,
		Layout: loaders.LayoutDedicatedPositions, Replenishment: loaders.ReplenishmentThreshold})
	testutil.MustNoErr(t, err, "the loader")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: home.ID,
		PayloadCode: "SYN-ARCH-PART", Kind: loaders.HomeKindHome}), "its home")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: buf.ID,
		Kind: loaders.HomeKindBuffer, SortOrder: 1}), "its buffer")
	testutil.MustNoErr(t, db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: "SYN-ARCH-PART",
		UOPThreshold: 10}), "its part row")
	cart := &bins.BinType{Code: "SYN-ARCH-CART"}
	testutil.MustNoErr(t, db.CreateBinType(cart), "a cart type")
	testutil.MustNoErr(t, db.UpsertLoaderQuota(loaders.Quota{LoaderID: id, BinTypeID: cart.ID, Want: 2}), "its carrier mix")

	rr := postJSON(t, h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": id})
	if rr.Code != http.StatusOK {
		t.Fatalf("delete returned %d, body=%s", rr.Code, rr.Body.String())
	}

	l, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read the loader back")
	if l == nil || l.ArchivedAt == nil {
		t.Fatalf("the loader row = %+v, want it kept and archived (its history names it)", l)
	}
	for _, n := range []*nodes.Node{home, buf} {
		if got, err := db.GetLoaderHomeByPositionNode(n.ID); err != nil || got != nil {
			t.Errorf("%s: the home read = %+v (err %v), want none: an archived loader holds no position", n.Name, got, err)
		}
		if got, layout, err := db.GetLoaderHomeAndLayout(n.ID); err != nil || got != nil {
			t.Errorf("%s: the home-and-layout read = %+v %q (err %v), want none", n.Name, got, layout, err)
		}
		if got, err := db.LoaderMembersForPlacement(n.ID, 0); err != nil || len(got) != 0 {
			t.Errorf("%s: the placement members = %+v (err %v), want none", n.Name, got, err)
		}
	}
	if got, err := db.ListLoaderPayloads(id); err != nil || len(got) != 0 {
		t.Errorf("the archived loader's part rows = %+v (err %v), want none", got, err)
	}
	if got, err := db.ListLoaderQuotas(id); err != nil || len(got) != 0 {
		t.Errorf("the archived loader's carrier mix = %+v (err %v), want none", got, err)
	}
}

// TestLoaderWindowBinTypes_ReadsAndWritesTheNodesAllowedBinTypes: the loader
// page's per-window carrier list is the window's node's Allowed Bin Types
// (one list). The list it reads
// (/api/loader/list's window_bin_types) is the node's, as the nodes page set
// it; its save (/api/loader/set-window-bin-types) writes the node's list as the
// nodes page's "Selected types only" does (bin_type_mode specific) and audits
// both values; clearing it gives the node the mode the nodes page gives one with
// nothing of its own (inherit inside a group, any type outside one); and a node
// that is no window of the loader is refused, unwritten.
func TestLoaderWindowBinTypes_ReadsAndWritesTheNodesAllowedBinTypes(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	a := &bins.BinType{Code: "OCLW-A"}
	testutil.MustNoErr(t, db.CreateBinType(a), "type A")
	b := &bins.BinType{Code: "OCLW-B"}
	testutil.MustNoErr(t, db.CreateBinType(b), "type B")
	grp, err := db.CreateNodeGroup("OCLW-G")
	testutil.MustNoErr(t, err, "the group")
	testdb.MarkGroup(t, db, grp)
	inGroup := &nodes.Node{Name: "OCLW-W1", Enabled: true, ParentID: &grp}
	testutil.MustNoErr(t, db.CreateNode(inGroup), "a window in a group")
	alone := &nodes.Node{Name: "OCLW-W2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(alone), "a window in no group")
	stranger := &nodes.Node{Name: "OCLW-X", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(stranger), "a node of no loader")
	id, err := db.CreateLoader(loaders.Loader{Name: "OCLW-L", Role: loaders.RoleProduce,
		Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "the loader")
	for i, w := range []*nodes.Node{inGroup, alone} {
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: w.ID, SortOrder: i}), "window")
	}

	listed := func() map[string][]string {
		t.Helper()
		rr := httptest.NewRecorder()
		h.apiListLoaders(rr, httptest.NewRequest(http.MethodGet, "/api/loader/list", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Loaders []struct {
				Loader         loaders.Loader     `json:"loader"`
				WindowBinTypes map[int64][]string `json:"window_bin_types"`
			} `json:"loaders"`
		}
		testutil.MustNoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode the list")
		for _, l := range resp.Loaders {
			if l.Loader.ID == id {
				out := map[string][]string{}
				for nodeID, codes := range l.WindowBinTypes {
					switch nodeID {
					case inGroup.ID:
						out[inGroup.Name] = codes
					case alone.ID:
						out[alone.Name] = codes
					}
				}
				return out
			}
		}
		t.Fatal("the loader is not in the list")
		return nil
	}
	nodeList := func(n *nodes.Node) string {
		t.Helper()
		bts, err := db.ListBinTypesForNode(n.ID)
		testutil.MustNoErr(t, err, "the node's own list")
		codes := make([]string, 0, len(bts))
		for _, bt := range bts {
			codes = append(codes, bt.Code)
		}
		return db.GetNodeProperty(n.ID, "bin_type_mode") + " " + strings.Join(codes, ",")
	}
	save := func(n *nodes.Node, ids ...int64) *httptest.ResponseRecorder {
		t.Helper()
		return postJSON(t, h.apiSetWindowBinTypes, "/api/loader/set-window-bin-types",
			map[string]any{"loader_id": id, "position_node_id": n.ID, "bin_type_ids": ids})
	}

	// The read: what the nodes page set is what the loader page shows.
	testutil.MustNoErr(t, db.SetNodeBinTypes(alone.ID, []int64{b.ID}), "the nodes page sets W2's list")
	testutil.MustNoErr(t, db.SetNodeProperty(alone.ID, "bin_type_mode", "specific"), "Selected types only")
	if got := listed(); !reflect.DeepEqual(got, map[string][]string{alone.Name: {b.Code}}) {
		t.Errorf("the loader page lists %v, want W2's Allowed Bin Types [%s] and nothing for W1", got, b.Code)
	}

	// The save writes the node's list, as the nodes page would.
	if rr := save(inGroup, a.ID, b.ID); rr.Code != http.StatusOK {
		t.Fatalf("save W1: %d %s", rr.Code, rr.Body.String())
	}
	if got, want := nodeList(inGroup), "specific "+a.Code+","+b.Code; got != want {
		t.Errorf("W1's Allowed Bin Types after the loader page's save = %q, want %q", got, want)
	}
	if got := listed()[inGroup.Name]; !reflect.DeepEqual(got, []string{a.Code, b.Code}) {
		t.Errorf("the loader page lists %v for W1 after its save, want [%s %s]", got, a.Code, b.Code)
	}
	var audited int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE entity_type = 'node' AND entity_id = $1
		AND action IN ('bin_types', 'bin_type_mode')`, inGroup.ID).Scan(&audited), "audit rows")
	if audited != 2 {
		t.Errorf("the save left %d audit rows on W1, want 2 (its types and its mode), as the nodes page's save", audited)
	}

	// Clearing it: inherit inside a group, any type outside one.
	if rr := save(inGroup); rr.Code != http.StatusOK {
		t.Fatalf("clear W1: %d %s", rr.Code, rr.Body.String())
	}
	if got := nodeList(inGroup); got != "inherit " {
		t.Errorf("W1 cleared = %q, want %q (its group's list)", got, "inherit ")
	}
	if rr := save(alone); rr.Code != http.StatusOK {
		t.Fatalf("clear W2: %d %s", rr.Code, rr.Body.String())
	}
	if got := nodeList(alone); got != "all " {
		t.Errorf("W2 cleared = %q, want %q (any type)", got, "all ")
	}
	if got := listed(); len(got) != 0 {
		t.Errorf("the loader page lists %v with both cleared, want nothing (each takes anything)", got)
	}

	// A node of no loader is refused and not written.
	rr := save(stranger, a.ID)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "not a window of this loader") {
		t.Errorf("a stranger's save: %d %s, want 400 saying it is not a window of this loader", rr.Code, rr.Body.String())
	}
	if got := nodeList(stranger); got != " " {
		t.Errorf("the stranger's Allowed Bin Types after a refused save = %q, want none", got)
	}
}

// TestApiUpdateLoader_TheListNamesAPositionItsGroupLeavesOut,
// through the loaders page's doors: saving a loader made before v193 (POST
// /api/loader/update) goes through and makes its group from the free home, and
// the list the page draws (GET /api/loader/list) names the buffer standing in
// a group the plant made, with the sentence that says what to do next. A
// loader with nothing left out lists none, as an empty list.
func TestApiUpdateLoader_TheListNamesAPositionItsGroupLeavesOut(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grp, err := db.CreateNodeGroup("LOU-SUPERMARKET")
	testutil.MustNoErr(t, err, "the plant's group")
	testdb.MarkGroup(t, db, grp)
	buf := &nodes.Node{Name: "LOU-B1", Enabled: true, ParentID: &grp}
	testutil.MustNoErr(t, db.CreateNode(buf), "a buffer in the plant's group")
	home := &nodes.Node{Name: "LOU-H1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(home), "a free home")
	id, err := db.CreateLoader(loaders.Loader{Name: "LOU-LOADER", Role: loaders.RoleProduce,
		Layout: loaders.LayoutDedicatedPositions, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "a loader made before v193")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: home.ID, Kind: loaders.HomeKindHome}), "home")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: buf.ID, Kind: loaders.HomeKindBuffer, SortOrder: 1}), "buffer")
	other, err := db.CreateLoader(loaders.Loader{Name: "LOU-OTHER", Role: loaders.RoleProduce,
		Layout: loaders.LayoutDedicatedPositions, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "a loader with nothing left out")

	type row struct {
		Node, Group, Message string
	}
	listed := func() map[int64][]row {
		t.Helper()
		rr := httptest.NewRecorder()
		h.apiListLoaders(rr, httptest.NewRequest(http.MethodGet, "/api/loader/list", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Loaders []struct {
				Loader  loaders.Loader `json:"loader"`
				LeftOut *[]row         `json:"left_out"`
			} `json:"loaders"`
		}
		testutil.MustNoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode the list")
		out := map[int64][]row{}
		for _, l := range resp.Loaders {
			if l.LeftOut == nil {
				t.Fatalf("loader %s lists left_out as null or absent, want a list", l.Loader.Name)
			}
			out[l.Loader.ID] = *l.LeftOut
		}
		return out
	}
	if got := listed(); len(got[id]) != 0 {
		t.Fatalf("before the save the list names %v left out, want none: the loader keeps no group yet", got[id])
	}

	rr := postJSON(t, h.apiUpdateLoader, "/api/loader/update", map[string]any{
		"id": id, "name": "LOU-LOADER", "layout": loaders.LayoutDedicatedPositions, "replenishment": loaders.ReplenishmentOperator,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("the save was refused: %d %s, want it to go through", rr.Code, rr.Body.String())
	}
	l, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read the loader")
	if n, err := db.GetNode(home.ID); err != nil || l.GroupNodeID == nil || n.ParentID == nil || *n.ParentID != *l.GroupNodeID {
		t.Errorf("the free home stands outside the group the save made (group %v, err %v)", l.GroupNodeID, err)
	}
	got := listed()
	want := []row{{Node: "LOU-B1", Group: "LOU-SUPERMARKET", Message: "LOU-B1 stands in LOU-SUPERMARKET, so it is not in this " +
		"loader's group: take it out of LOU-SUPERMARKET, then save this loader again or add LOU-B1 again"}}
	if !reflect.DeepEqual(got[id], want) {
		t.Errorf("the list names %+v left out, want %+v", got[id], want)
	}
	if len(got[other]) != 0 {
		t.Errorf("a loader with nothing left out lists %+v", got[other])
	}
}

// TestApiDeleteLoader_ALaneAKanbanNamesAsASource: a loader whose group holds
// a lane a kanban names as a source is kept (409, naming the kanban), with
// nothing written: the loader is live and the source stands. The door has no
// confirm; the source is taken off the kanban first.
func TestApiDeleteLoader_ALaneAKanbanNamesAsASource(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	rr := postJSON(t, h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name": "SYN-LSRC", "role": "produce", "layout": "dedicated_positions", "replenishment": "operator"})
	var made struct {
		ID int64 `json:"id"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rr.Body.Bytes(), &made), "decode "+rr.Body.String())
	l, err := db.GetLoader(made.ID)
	testutil.MustNoErr(t, err, "read the loader")
	if l.GroupNodeID == nil {
		t.Fatalf("loader %s keeps no group", l.Name)
	}
	testdb.MarkGroup(t, db, *l.GroupNodeID)
	lane, err := db.AddLane(*l.GroupNodeID, "SYN-LSRC-L1")
	testutil.MustNoErr(t, err, "a lane in the loader's group")
	k, err := db.CreateNodeGroup("SYN-LSRC-K")
	testutil.MustNoErr(t, err, "the kanban")
	testdb.KanbanSources(t, db, k, lane)

	rr = postJSON(t, h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": made.ID})
	srcs, err := db.ListKanbanSources(k)
	testutil.MustNoErr(t, err, "the kanban's sources")
	says := "Lane SYN-LSRC-L1 is a source of kanban SYN-LSRC-K: removing it drops that source."
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), says) || len(srcs) != 1 {
		t.Errorf("%d %s, sources %+v; want 409 saying %q and the source kept", rr.Code, rr.Body.String(), srcs, says)
	}
	if l, err := db.GetLoader(made.ID); err != nil || l.ArchivedAt != nil {
		t.Errorf("the refused delete archived the loader (err %v)", err)
	}
}

// TestApiDeleteLoader_ItsGroupGoesWithItUnlessSomethingNamesIt, through the
// loaders page's doors: a
// loader's delete drops the groups Core kept for it, found by the column, and
// gives their positions back to the grid. While a claim names one, the delete
// is refused with 409 naming the claim, and nothing is written: the loader is
// listed, the group stands with its positions. A pair's stage 1 sending to its
// stage 2's group does not keep it: deleting either stage drops both groups.
func TestApiDeleteLoader_ItsGroupGoesWithItUnlessSomethingNamesIt(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	post := func(handler http.HandlerFunc, path string, body map[string]any) map[string]any {
		t.Helper()
		rr := postJSON(t, handler, path, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		var resp map[string]any
		testutil.MustNoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode "+path)
		return resp
	}
	node := func(name string) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), name)
		return n
	}
	groupOf := func(id int64) *nodes.Node {
		t.Helper()
		l, err := db.GetLoader(id)
		testutil.MustNoErr(t, err, "read the loader")
		if l.GroupNodeID == nil {
			t.Fatalf("loader %s keeps no group", l.Name)
		}
		g, err := db.GetNode(*l.GroupNodeID)
		testutil.MustNoErr(t, err, "read its group")
		return g
	}
	parentOf := func(n *nodes.Node) *int64 {
		t.Helper()
		got, err := db.GetNode(n.ID)
		testutil.MustNoErr(t, err, "read "+n.Name)
		return got.ParentID
	}
	claims := func(rows ...plantclaims.ClaimRow) {
		t.Helper()
		_, err := db.ReplacePlantClaimsFromStation("SYN-LDEL-LINE", "edge-ldel.line",
			[]plantclaims.StyleRow{{ProcessID: "SYN-LDEL-LINE", StyleID: "RUN", IsActive: true}}, rows, nil, 0)
		testutil.MustNoErr(t, err, "the claims")
	}

	// A dedicated loader made on the page, two homes added on it.
	id := int64(post(h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name": "SYN-LDEL", "role": "produce", "layout": "dedicated_positions", "replenishment": "operator",
	})["id"].(float64))
	homes := []*nodes.Node{node("SYN-LDEL-H1"), node("SYN-LDEL-H2")}
	for _, n := range homes {
		post(h.apiSetLoaderHome, "/api/loader/set-home", map[string]any{"loader_id": id, "position_node_id": n.ID})
	}
	grp := groupOf(id)
	claims(plantclaims.ClaimRow{ProcessID: "SYN-LDEL-LINE", StyleID: "RUN", CoreNodeName: "SYN-LDEL-SEAT",
		Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", InboundSource: grp.Name})

	rr := postJSON(t, h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": id})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "claim of SYN-LDEL-LINE / RUN") ||
		!strings.Contains(rr.Body.String(), grp.Name) {
		t.Errorf("deleting a loader whose group a claim names: %d %s, want 409 naming the claim and the group", rr.Code, rr.Body.String())
	}
	if l, err := db.GetLoader(id); err != nil || l.ArchivedAt != nil {
		t.Errorf("the refused delete archived the loader (err %v)", err)
	}
	for _, n := range homes {
		if p := parentOf(n); p == nil || *p != grp.ID {
			t.Errorf("the refused delete moved %s out of %s", n.Name, grp.Name)
		}
	}

	claims()
	post(h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": id})
	if g, err := db.GetNode(grp.ID); err == nil && g != nil {
		t.Errorf("the loader's group %s survived its delete", g.Name)
	}
	for _, n := range homes {
		if p := parentOf(n); p != nil {
			t.Errorf("%s still stands in a group after its loader's delete", n.Name)
		}
	}

	// A two-stage unloader: a window on each stage, so stage 1 sends to stage
	// 2's group. A claim naming stage 1's group keeps the pair; with none,
	// deleting stage 2 drops both groups.
	pair := post(h.apiCreateTwoStageLoader, "/api/loader/create-two-stage", map[string]any{"name": "SYN-LDEL-PAIR"})
	s1, s2 := int64(pair["id"].(float64)), int64(pair["stage2_id"].(float64))
	w1, w2 := node("SYN-LDEL-W1"), node("SYN-LDEL-W2")
	post(h.apiSetLoaderHome, "/api/loader/set-home", map[string]any{"loader_id": s1, "position_node_id": w1.ID})
	post(h.apiSetLoaderHome, "/api/loader/set-home", map[string]any{"loader_id": s2, "position_node_id": w2.ID})
	g1, g2 := groupOf(s1), groupOf(s2)
	if one, err := db.GetLoader(s1); err != nil || one.OutboundDest != g2.Name {
		t.Fatalf("stage 1 sends to %v, want stage 2's group %s (err %v)", one, g2.Name, err)
	}
	claims(plantclaims.ClaimRow{ProcessID: "SYN-LDEL-LINE", StyleID: "RUN", CoreNodeName: "SYN-LDEL-PRESS",
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", OutboundDestination: g1.Name})
	if rr := postJSON(t, h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": s2}); rr.Code != http.StatusConflict {
		t.Errorf("deleting a pair whose stage-1 group a claim names: %d %s, want 409", rr.Code, rr.Body.String())
	}
	claims()
	post(h.apiDeleteLoader, "/api/loader/delete", map[string]any{"id": s2})
	for _, g := range []*nodes.Node{g1, g2} {
		if got, err := db.GetNode(g.ID); err == nil && got != nil {
			t.Errorf("the pair's group %s survived its delete", got.Name)
		}
	}
	for _, n := range []*nodes.Node{w1, w2} {
		if p := parentOf(n); p != nil {
			t.Errorf("%s still stands in a group after the pair's delete", n.Name)
		}
	}
}
