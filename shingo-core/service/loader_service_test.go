//go:build docker

package service

import (
	"errors"
	"fmt"
	"shingocore/internal/testdb"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// TestLoaderService_SetHome_RejectsSyntheticWindow guards the structural fix for
// the Springfield "lane 14" loader-window incident: a loader window/position
// must be a real physical slot, never a synthetic container (a node group or an
// empty lane). Assigning a container produced a loader that dispatched into a
// location with no slots ("synthetic node has no children").
func TestLoaderService_SetHome_RejectsSyntheticWindow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)

	loaderID, err := db.CreateLoader(loaders.Loader{
		Name: "TEST-LOADER", Role: "produce", Layout: "dedicated_positions",
		Replenishment: loaders.ReplenishmentThreshold,
	})
	testutil.MustNoErr(t, err, "create loader")

	// A synthetic container node (lane/group) must be rejected as a window.
	lane := &nodes.Node{Name: "FAKE-LANE", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "create synthetic lane")
	if err := svc.SetHome(loaderID, lane.ID, "", "", 0); err == nil {
		t.Fatal("SetHome accepted a synthetic container node as a loader window; want rejection")
	}

	// A real physical slot node must be accepted.
	slot := &nodes.Node{Name: "REAL-SLOT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(slot), "create physical slot")
	testutil.MustNoErr(t, svc.SetHome(loaderID, slot.ID, "", "", 0), "SetHome physical slot")
}

// TestLoaderService_SetHome_RefusesAPositionWithNodePayloads: a dedicated
// loader's position takes the part pinned to it on the loader, and the group
// pick reads that pin and no node_payloads for it, so a node that restricts
// which parts it takes (its own rows, or its group's) is refused as a position,
// by name, saying what to clear. A shared window's loader carries no pin and is
// not asked; a node with no restriction is taken.
func TestLoaderService_SetHome_RefusesAPositionWithNodePayloads(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-X", Description: "X", UOPCapacity: 10}), "PART-X")
	px, err := db.GetPayloadByCode("PART-X")
	testutil.MustNoErr(t, err, "read PART-X")
	dedicated, err := db.CreateLoader(loaders.Loader{Name: "PIN-LOADER", Role: "produce", Layout: "dedicated_positions",
		Replenishment: loaders.ReplenishmentThreshold})
	testutil.MustNoErr(t, err, "create the dedicated loader")
	shared, err := db.CreateLoader(loaders.Loader{Name: "WINDOW-LOADER", Role: "produce", Layout: "shared_window",
		Replenishment: loaders.ReplenishmentThreshold})
	testutil.MustNoErr(t, err, "create the shared-window loader")

	own := &nodes.Node{Name: "PIN-OWN", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(own), "create a node with its own restriction")
	testutil.MustNoErr(t, db.SetNodePayloads(own.ID, []int64{px.ID}), "restrict it")
	gid, err := db.CreateNodeGroup("PIN-GRP")
	testutil.MustNoErr(t, err, "create a group")
	testutil.MustNoErr(t, db.SetNodePayloads(gid, []int64{px.ID}), "restrict the group")
	inherited := &nodes.Node{Name: "PIN-INHERITED", Enabled: true, ParentID: &gid}
	testutil.MustNoErr(t, db.CreateNode(inherited), "create a node in the restricted group")
	bare := &nodes.Node{Name: "PIN-BARE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(bare), "create a node with no restriction")

	for _, n := range []*nodes.Node{own, inherited} {
		for _, kind := range []string{loaders.HomeKindHome, loaders.HomeKindBuffer} {
			err := svc.SetHome(dedicated, n.ID, "PART-X", kind, 0)
			if !errors.Is(err, ErrPositionHasNodePayloads) {
				t.Errorf("SetHome %s as a %s: %v, want ErrPositionHasNodePayloads", n.Name, kind, err)
				continue
			}
			for _, says := range []string{n.Name, "PART-X", "Clear that restriction"} {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("SetHome %s as a %s: %q does not say %q", n.Name, kind, err, says)
				}
			}
		}
		if h, err := db.GetLoaderHomeByPositionNode(n.ID); err != nil || h != nil {
			t.Errorf("%s: a refused position was stored (%+v, %v)", n.Name, h, err)
		}
	}
	testutil.MustNoErr(t, svc.SetHome(dedicated, bare.ID, "PART-X", loaders.HomeKindHome, 0), "a node with no restriction")
	testutil.MustNoErr(t, svc.SetHome(shared, own.ID, "", "", 0), "a shared window is not asked")
}

// MG3-3: inbound_source is resolve-checked at SAVE TIME.
//
// It was an unchecked string: typed by an operator, stored verbatim, and read
// months later by the source finder — which resolves it, gets nothing, and falls
// through to whatever its tier gates allow. A typo produced no error at save, no
// error at read, and a silent change of sourcing behaviour nobody could connect
// to the edit that caused it.
//
// It matters more now. A kanban is named by exactly this field, and
// phase 3 makes naming it consequential: the group either serves this claim or
// fences it, and both are decisions about a node. A field that might name
// nothing at all cannot carry either.
func TestLoaderService_InboundSourceIsResolveChecked(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)

	real := &nodes.Node{Name: "MG33-REAL-GROUP", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(real), "create the group")

	t.Run("a node that exists is accepted", func(t *testing.T) {
		if _, err := svc.Create("MG33-OK", "produce", "dedicated_positions",
			loaders.ReplenishmentThreshold, "", "MG33-REAL-GROUP", false); err != nil {
			t.Fatalf("a real node was rejected: %v", err)
		}
	})

	t.Run("blank is valid and means no scoped source", func(t *testing.T) {
		// The overwhelmingly common case, and the reason this is a resolve-check
		// rather than a required field.
		if _, err := svc.Create("MG33-BLANK", "produce", "dedicated_positions",
			loaders.ReplenishmentThreshold, "", "", false); err != nil {
			t.Fatalf("a blank inbound source was rejected: %v", err)
		}
	})

	t.Run("a typo is refused at save", func(t *testing.T) {
		_, err := svc.Create("MG33-TYPO", "produce", "dedicated_positions",
			loaders.ReplenishmentThreshold, "", "MG33-NO-SUCH-GROUP", false)
		if err == nil {
			t.Fatal("a claim naming a node that does not exist was saved. Save time is the " +
				"only place this is cheap: the operator is standing there and knows what " +
				"they meant, and at read time the finder has an order to place and no way " +
				"to ask")
		}
		if !errors.Is(err, ErrInboundSourceUnresolved) {
			t.Errorf("err = %v, want ErrInboundSourceUnresolved so the endpoint can render "+
				"it as a 400 rather than a 500", err)
		}
	})

	t.Run("update is checked too", func(t *testing.T) {
		id, err := svc.Create("MG33-UPD", "produce", "dedicated_positions",
			loaders.ReplenishmentThreshold, "", "", false)
		testutil.MustNoErr(t, err, "create")
		if err := svc.Update(LoaderUpdate{ID: id, Name: "MG33-UPD", Layout: "dedicated_positions",
			Replenishment: loaders.ReplenishmentThreshold,
			InboundSource: "MG33-STILL-NO-SUCH-GROUP"}); err == nil {
			t.Error("Update accepted an unresolvable inbound source. A field guarded only on " +
				"create is guarded on the path nobody uses twice")
		}
	})
}

// A source is a node group or a loader position — never a lane, and an
// unloader's fulls never come from a kanban. Refused at save, where the
// operator can fix it, rather than discovered when a bin put back in a sibling
// lane, or a full refused by the kanban, is never found again.
func TestLoaderService_FlowEndpointsAreTheRightKindOfNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)

	ngrp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "LANE type")
	group := &nodes.Node{Name: "FE-GRP", NodeTypeID: &ngrp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(group), "group")
	testdb.MarkGroup(t, db, group.ID)
	lane := &nodes.Node{Name: "FE-LANE", NodeTypeID: &laneType.ID, ParentID: &group.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "lane")
	kanbanNode := &nodes.Node{Name: "FE-KANBAN", NodeTypeID: &ngrp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(kanbanNode), "kanban")
	bt := &bins.BinType{Code: "FE-T", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "bin type")
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: kanbanNode.ID, BinTypeID: bt.ID, Want: 2}),
		"the kanban's level")

	if _, err := svc.Create("FE-IN-LANE", "consume", "dedicated_positions",
		loaders.ReplenishmentOperator, "", lane.Name, false); !errors.Is(err, ErrSourceIsALane) {
		t.Errorf("an inbound source naming a lane: err = %v, want ErrSourceIsALane", err)
	}
	if _, err := svc.Create("FE-OUT-LANE", "consume", "dedicated_positions",
		loaders.ReplenishmentOperator, lane.Name, "", false); !errors.Is(err, ErrSourceIsALane) {
		t.Errorf("an outbound destination naming a lane: err = %v, want ErrSourceIsALane", err)
	}
	if _, err := svc.Create("FE-FULLS-KANBAN", "consume", "dedicated_positions",
		loaders.ReplenishmentOperator, "", kanbanNode.Name, false); !errors.Is(err, ErrFullsFromAKanban) {
		t.Errorf("an unloader's fulls from a kanban: err = %v, want ErrFullsFromAKanban", err)
	}
	// A loader's EMPTIES coming from a kanban is what a kanban is for.
	if _, err := svc.Create("FE-EMPTIES-KANBAN", "produce", "dedicated_positions",
		loaders.ReplenishmentThreshold, "", kanbanNode.Name, false); err != nil {
		t.Errorf("a loader drawing empties from a kanban was refused: %v", err)
	}
	if _, err := svc.Create("FE-GROUP-OK", "consume", "dedicated_positions",
		loaders.ReplenishmentOperator, "", group.Name, false); err != nil {
		t.Errorf("an ordinary group as an unloader's inbound source was refused: %v", err)
	}
}

// loaderGroupOf is the group l's row names and the names of its children, in
// order; "" and nil when it names none.
func loaderGroupOf(t *testing.T, db *store.DB, id int64) (string, []string) {
	t.Helper()
	l, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read loader")
	if l.GroupNodeID == nil {
		return "", nil
	}
	g, err := db.GetNode(*l.GroupNodeID)
	testutil.MustNoErr(t, err, "read the loader's group")
	kids, err := db.ListChildNodes(g.ID)
	testutil.MustNoErr(t, err, "the group's children")
	names := []string{}
	for _, k := range kids {
		names = append(names, k.Name)
	}
	sort.Strings(names)
	return g.Name, names
}

// plantGroup is a group the plant made, with the named nodes in it.
func plantGroup(t *testing.T, db *store.DB, name string, members ...string) int64 {
	t.Helper()
	id, err := db.CreateNodeGroup(name)
	testutil.MustNoErr(t, err, "plant group "+name)
	testdb.MarkGroup(t, db, id)
	for _, m := range members {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: m, Enabled: true, ParentID: &id}), "member "+m)
	}
	return id
}

// TestLoaderGroup_ANewLoaderGetsItsGroupAtItsCreate (R288): a loader made on
// the loaders page gets its group with it, named after it and known by its
// row; a free position joins it, and a new position standing in another group
// is refused in words that say what to do (R290). A loader named like a node
// (its one window, say) has its group named with groupSuffix; with that name
// taken too, the create is refused before anything is written.
func TestLoaderGroup_ANewLoaderGetsItsGroupAtItsCreate(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)
	id, err := svc.CreateLoader(LoaderCreate{Name: "LG-NEW", Role: loaders.RoleProduce, Layout: loaders.LayoutDedicatedPositions})
	testutil.MustNoErr(t, err, "create")
	if g, kids := loaderGroupOf(t, db, id); g != "LG-NEW" || len(kids) != 0 {
		t.Fatalf("a new loader's group = %q %v, want LG-NEW, empty", g, kids)
	}
	home := &nodes.Node{Name: "LG-NEW-H1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(home), "home")
	testutil.MustNoErr(t, svc.SetHome(id, home.ID, "", "", 0), "add a free home")
	if _, kids := loaderGroupOf(t, db, id); strings.Join(kids, ",") != "LG-NEW-H1" {
		t.Errorf("after adding a free home the group holds %v, want LG-NEW-H1", kids)
	}
	plantGroup(t, db, "LG-PLANT", "LG-PLANT-1")
	taken, err := db.GetNodeByDotName("LG-PLANT.LG-PLANT-1")
	testutil.MustNoErr(t, err, "plant member")
	err = svc.SetHome(id, taken.ID, "", loaders.HomeKindBuffer, 0)
	if !errors.Is(err, ErrWindowInAnotherGroup) || !strings.Contains(err.Error(), "LG-PLANT-1 is in LG-PLANT") ||
		!strings.Contains(err.Error(), "take it out of that group, then add it again") {
		t.Errorf("a new buffer standing in LG-PLANT: err = %v, want ErrWindowInAnotherGroup naming it and what to do", err)
	}
	if h, err := db.GetLoaderHomeByPositionNode(taken.ID); err != nil || h != nil {
		t.Errorf("the refused add wrote a position (%+v, err %v)", h, err)
	}

	named, err := svc.CreateLoader(LoaderCreate{Name: "LG-PLANT-1", Role: loaders.RoleProduce})
	testutil.MustNoErr(t, err, "a loader named like its window")
	if g, _ := loaderGroupOf(t, db, named); g != "LG-PLANT-1 · group" {
		t.Errorf("the group of a loader named like a node = %q, want LG-PLANT-1 · group", g)
	}
	plantGroup(t, db, "LG-TAKEN · group")
	testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "LG-TAKEN", Enabled: true}), "a node named LG-TAKEN")
	before, err := db.ListLoaders()
	testutil.MustNoErr(t, err, "list")
	if _, err := svc.CreateLoader(LoaderCreate{Name: "LG-TAKEN", Role: loaders.RoleProduce}); !errors.Is(err, ErrGroupNameTaken) {
		t.Errorf("a loader whose group can take neither name: err = %v, want ErrGroupNameTaken", err)
	}
	if after, err := db.ListLoaders(); err != nil || len(after) != len(before) {
		t.Errorf("the refused create wrote a loader (%d, then %d; err %v)", len(before), len(after), err)
	}
}

// TestLoaderGroup_SavingAnExistingLoaderMakesItFromTheFreePositions (R289,
// R290): a loader made before v193 keeps no group and plans as before; its
// first save on the loaders page makes the group from the positions that are
// free, and a buffer standing in a group the plant made is left there and
// named with what to do, the save not refused and the loader's own rows
// untouched. Taken out of the plant's group and saved again, it joins.
func TestLoaderGroup_SavingAnExistingLoaderMakesItFromTheFreePositions(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "LG-PART", Description: "part", UOPCapacity: 10}), "part")
	id, err := db.CreateLoader(loaders.Loader{Name: "LG-OLD", Role: loaders.RoleProduce, Layout: loaders.LayoutDedicatedPositions,
		Replenishment: loaders.ReplenishmentThreshold})
	testutil.MustNoErr(t, err, "an existing loader, as the release before made it")
	pos := map[string]int64{}
	for _, n := range []string{"LG-OLD-H1", "LG-OLD-H2"} {
		nn := &nodes.Node{Name: n, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(nn), n)
		pos[n] = nn.ID
	}
	plantGroup(t, db, "LG-SUPERMARKET", "LG-OLD-B1")
	buf, err := db.GetNodeByDotName("LG-SUPERMARKET.LG-OLD-B1")
	testutil.MustNoErr(t, err, "buffer")
	pos["LG-OLD-B1"] = buf.ID
	for i, h := range []loaders.Home{
		{PositionNodeID: pos["LG-OLD-H1"], PayloadCode: "LG-PART", Kind: loaders.HomeKindHome, UOPThreshold: 5},
		{PositionNodeID: pos["LG-OLD-H2"], PayloadCode: "LG-PART", Kind: loaders.HomeKindHome, UOPThreshold: 6},
		{PositionNodeID: pos["LG-OLD-B1"], Kind: loaders.HomeKindBuffer},
	} {
		h.LoaderID, h.SortOrder = id, i
		testutil.MustNoErr(t, db.UpsertLoaderHome(h), "position")
	}
	homesBefore, err := db.ListLoaderHomes(id)
	testutil.MustNoErr(t, err, "homes")
	if g, _ := loaderGroupOf(t, db, id); g != "" {
		t.Fatalf("an existing loader keeps group %q before its save, want none", g)
	}
	cur, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read")
	if out, err := svc.LeftOut(*cur); err != nil || len(out) != 0 {
		t.Fatalf("before its save the page names %v left out (err %v), want nothing", out, err)
	}

	testutil.MustNoErr(t, svc.Update(LoaderUpdate{ID: id, Name: "LG-OLD", Layout: cur.Layout, Replenishment: cur.Replenishment}),
		"the first save goes through")
	if g, kids := loaderGroupOf(t, db, id); g != "LG-OLD" || strings.Join(kids, ",") != "LG-OLD-H1,LG-OLD-H2" {
		t.Errorf("after the save the group = %q %v, want LG-OLD holding the two free homes", g, kids)
	}
	if n, err := db.GetNode(buf.ID); err != nil || n.ParentID == nil || *n.ParentID == *mustGroupID(t, db, id) {
		t.Errorf("the buffer left the plant's group (%+v, err %v)", n, err)
	}
	cur, err = db.GetLoader(id)
	testutil.MustNoErr(t, err, "read")
	out, err := svc.LeftOut(*cur)
	testutil.MustNoErr(t, err, "left out")
	if len(out) != 1 || out[0] != (LeftOut{Node: "LG-OLD-B1", Group: "LG-SUPERMARKET"}) {
		t.Fatalf("left out = %v, want LG-OLD-B1 in LG-SUPERMARKET", out)
	}
	if msg := out[0].Message(); msg != "LG-OLD-B1 stands in LG-SUPERMARKET, so it is not in this loader's group: "+
		"take it out of LG-SUPERMARKET, then save this loader again or add LG-OLD-B1 again" {
		t.Errorf("the message = %q", msg)
	}
	if homesAfter, err := db.ListLoaderHomes(id); err != nil || fmt.Sprint(homesAfter) != fmt.Sprint(homesBefore) {
		t.Errorf("the save changed the positions: %v, were %v (err %v)", homesAfter, homesBefore, err)
	}

	testutil.MustNoErr(t, db.ReparentNode(buf.ID, nil, 0), "the plant takes the buffer out of its group")
	testutil.MustNoErr(t, svc.Update(LoaderUpdate{ID: id, Name: "LG-OLD", Layout: cur.Layout, Replenishment: cur.Replenishment}),
		"save again")
	if _, kids := loaderGroupOf(t, db, id); strings.Join(kids, ",") != "LG-OLD-B1,LG-OLD-H1,LG-OLD-H2" {
		t.Errorf("after saving again the group holds %v, want the buffer too", kids)
	}
	if out, err := svc.LeftOut(*cur); err != nil || len(out) != 0 {
		t.Errorf("after saving again the page names %v left out (err %v), want nothing", out, err)
	}
}

// mustGroupID is the group id loader id's row names; the test fails if none.
func mustGroupID(t *testing.T, db *store.DB, id int64) *int64 {
	t.Helper()
	l, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read loader")
	if l.GroupNodeID == nil {
		t.Fatalf("loader %d keeps no group", id)
	}
	return l.GroupNodeID
}

// TestLoaderGroup_ReSettingAPositionMakesNoGroup: setting a part or a
// threshold on a position an existing loader has (the loaders page's picker,
// the Inventory page's threshold) is not a save of the loader, so it makes no
// group and refuses nothing, a position standing in a plant's group included.
// Adding a new position that stands in no group is the plant's act on the
// loader and makes it (R287).
func TestLoaderGroup_ReSettingAPositionMakesNoGroup(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "LG-RS-PART", Description: "part", UOPCapacity: 10}), "part")
	id, err := db.CreateLoader(loaders.Loader{Name: "LG-RS", Role: loaders.RoleProduce, Layout: loaders.LayoutDedicatedPositions,
		Replenishment: loaders.ReplenishmentThreshold})
	testutil.MustNoErr(t, err, "an existing loader")
	home := &nodes.Node{Name: "LG-RS-H1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(home), "home")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: home.ID, PayloadCode: "LG-RS-PART",
		Kind: loaders.HomeKindHome}), "home")
	plantGroup(t, db, "LG-RS-PLANT", "LG-RS-B1")
	buf, err := db.GetNodeByDotName("LG-RS-PLANT.LG-RS-B1")
	testutil.MustNoErr(t, err, "buffer")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: buf.ID, Kind: loaders.HomeKindBuffer, SortOrder: 1}), "buffer")

	testutil.MustNoErr(t, svc.SetHome(id, home.ID, "LG-RS-PART", "", 12, ThresholdBy{Source: ThresholdCalculated}), "a threshold")
	testutil.MustNoErr(t, svc.SetHome(id, buf.ID, "", loaders.HomeKindBuffer, 0), "re-set the buffer in the plant's group")
	if g, _ := loaderGroupOf(t, db, id); g != "" {
		t.Errorf("re-setting positions made group %q, want none: the loader is not saved", g)
	}
	if n, err := db.GetNode(home.ID); err != nil || n.ParentID != nil {
		t.Errorf("re-setting a position moved its node (err %v)", err)
	}

	second := &nodes.Node{Name: "LG-RS-H2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(second), "second home")
	testutil.MustNoErr(t, svc.SetHome(id, second.ID, "LG-RS-PART", "", 0), "add a new free home")
	if g, kids := loaderGroupOf(t, db, id); g != "LG-RS" || strings.Join(kids, ",") != "LG-RS-H1,LG-RS-H2" {
		t.Errorf("after adding a free home the group = %q %v, want LG-RS holding both homes", g, kids)
	}
}

// TestLoaderGroup_AMultiWindowLoadersWindowInAPlantGroupStays: a multi-window
// loader whose windows stand in a group the plant made keeps them there and
// raises nothing, and its save makes no second group (owner: "multi window is
// fine as groups"). One with a free window gets its group at the save, and a
// window added from a plant's group stays in it. A rename carries the group,
// with groupSuffix to a node's name; a rename its group can take no name for
// is refused before anything is written; a window taken off leaves the group.
func TestLoaderGroup_AMultiWindowLoadersWindowInAPlantGroupStays(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewLoaderService(db, nil)
	area := plantGroup(t, db, "LG-AREA", "LG-W1", "LG-W2", "LG-W3")
	in := func(n string) *nodes.Node {
		nn, err := db.GetNodeByDotName("LG-AREA." + n)
		testutil.MustNoErr(t, err, n)
		return nn
	}
	id, err := db.CreateLoader(loaders.Loader{Name: "LG-UNL", Role: loaders.RoleConsume, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "an existing unloader")
	for i, w := range []string{"LG-W1", "LG-W2"} {
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: in(w).ID, SortOrder: i}), w)
	}
	save := func(name string) error {
		cur, err := db.GetLoader(id)
		testutil.MustNoErr(t, err, "read")
		return svc.Update(LoaderUpdate{ID: id, Name: name, Layout: cur.Layout, Replenishment: cur.Replenishment})
	}
	testutil.MustNoErr(t, save("LG-UNL"), "save")
	if g, _ := loaderGroupOf(t, db, id); g != "" {
		t.Errorf("the save made group %q, want none: every window stands in the plant's group", g)
	}
	cur, err := db.GetLoader(id)
	testutil.MustNoErr(t, err, "read")
	if out, err := svc.LeftOut(*cur); err != nil || len(out) != 0 {
		t.Errorf("the page names %v left out (err %v), want nothing for a multi-window loader", out, err)
	}

	free := &nodes.Node{Name: "LG-W4", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(free), "a free window")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: free.ID, SortOrder: 2}), "free window")
	testutil.MustNoErr(t, save("LG-UNL"), "save with a free window")
	if g, kids := loaderGroupOf(t, db, id); g != "LG-UNL" || strings.Join(kids, ",") != "LG-W4" {
		t.Errorf("the save made %q %v, want LG-UNL holding the free window", g, kids)
	}
	testutil.MustNoErr(t, svc.SetHome(id, in("LG-W3").ID, "", "", 0), "add a window from the plant's group")
	if n := in("LG-W3"); n.ParentID == nil || *n.ParentID != area {
		t.Errorf("the added window moved to %v, want it to stay in LG-AREA", n.ParentID)
	}

	testutil.MustNoErr(t, save("LG-UNL-RENAMED"), "rename")
	if g, kids := loaderGroupOf(t, db, id); g != "LG-UNL-RENAMED" || strings.Join(kids, ",") != "LG-W4" {
		t.Errorf("after the rename the group = %q %v, want the same group renamed", g, kids)
	}
	testutil.MustNoErr(t, save("LG-AREA"), "rename to a node's name")
	if g, _ := loaderGroupOf(t, db, id); g != "LG-AREA · group" {
		t.Errorf("renamed to a node's name, the group = %q, want LG-AREA · group", g)
	}
	plantGroup(t, db, "LG-W1 · group")
	if err := save("LG-W1"); !errors.Is(err, ErrGroupNameTaken) {
		t.Errorf("a rename whose group can take neither name: err = %v, want ErrGroupNameTaken", err)
	}
	if l, err := db.GetLoader(id); err != nil || l.Name != "LG-AREA" {
		t.Errorf("the refused rename wrote the name (%v, err %v)", l, err)
	}
	testutil.MustNoErr(t, svc.RemoveHome(id, free.ID), "take the free window off")
	if n, err := db.GetNode(free.ID); err != nil || n.ParentID != nil {
		t.Errorf("the window taken off still stands in a group (err %v)", err)
	}
}
