//go:build docker

package service

import (
	"errors"
	"shingocore/internal/testdb"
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
