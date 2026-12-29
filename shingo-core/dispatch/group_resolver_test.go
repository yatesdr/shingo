//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"shingocore/dispatch/binresolver"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

func createTestBinAtNode(t *testing.T, db *store.DB, payloadCode string, nodeID int64, label string) *bins.Bin {
	return testdb.CreateBinAtNode(t, db, payloadCode, nodeID, label)
}

func setupNodeGroup(t *testing.T, db *store.DB) (grp *nodes.Node, lanes []*nodes.Node, slots [][]*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	// Get node type IDs
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP node type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "get LANE node type")

	// Create payload template
	bp = &payloads.Payload{Code: "WGA"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	// Create NGRP node
	grp = &nodes.Node{Name: "GRP-1", IsSynthetic: true, NodeTypeID: &grpType.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP node")
	grp, _ = db.GetNode(grp.ID)

	// Create 2 lanes
	lanes = make([]*nodes.Node, 2)
	slots = make([][]*nodes.Node, 2)
	for i := 0; i < 2; i++ {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{
			Name: fmt.Sprintf("GRP-1-L%d", i+1), IsSynthetic: true,
			NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true,
		}
		if err := db.CreateNode(lane); err != nil {
			t.Fatalf("create lane %d: %v", i, err)
		}
		lane, _ = db.GetNode(lane.ID)
		lanes[i] = lane

		// 3 slots per lane
		slots[i] = make([]*nodes.Node, 3)
		for d := 1; d <= 3; d++ {
			depth := d
			slot := &nodes.Node{
				Name:     fmt.Sprintf("GRP-1-L%d-S%d", i+1, d),
				ParentID: &lane.ID, Enabled: true, Depth: &depth,
			}
			if err := db.CreateNode(slot); err != nil {
				t.Fatalf("create slot L%d-S%d: %v", i+1, d, err)
			}
			slots[i][d-1] = slot
		}
	}
	return
}

func TestGroupResolveRetrieve_AccessibleFIFO(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	// Place bin at lane 0, slot depth 1 (front/accessible) — older
	older := createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-FIFO-OLD")

	// Distinct created_at values for FIFO ordering.
	time.Sleep(10 * time.Millisecond)

	// Place bin at lane 1, slot depth 1 (front/accessible) — newer
	createTestBinAtNode(t, db, bp.Code, slots[1][0].ID, "BIN-FIFO-NEW")

	result, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "ResolveRetrieve")
	if result.Bin == nil {
		t.Fatal("expected bin in result")
	}
	if result.Bin.ID != older.ID {
		t.Errorf("bin ID = %d, want %d (FIFO should pick older)", result.Bin.ID, older.ID)
	}
}

func TestGroupResolveRetrieve_BuriedFails(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	// Create a different payload template for the blocker
	blockerBP := &payloads.Payload{Code: "BLK"}
	testutil.MustNoErr(t, db.CreatePayload(blockerBP), "create blocker payload")

	// Place blocker at lane 0, slot depth 1 (front — blocks access)
	createTestBinAtNode(t, db, blockerBP.Code, slots[0][0].ID, "BIN-BLK")

	// Place target at lane 0, slot depth 3 (back — buried)
	buried := createTestBinAtNode(t, db, bp.Code, slots[0][2].ID, "BIN-BURIED")

	_, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	if err == nil {
		t.Fatal("expected error for buried bin, got nil")
	}

	var buriedErr *BuriedError
	if !errors.As(err, &buriedErr) {
		t.Fatalf("expected *BuriedError, got %T: %v", err, err)
	}
	if buriedErr.Bin.ID != buried.ID {
		t.Errorf("buried bin ID = %d, want %d", buriedErr.Bin.ID, buried.ID)
	}
}

func TestGroupResolveStore_BackToFront(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	result, err := gr.ResolveStore(grp, bp.Code, binresolver.UnknownBinType("test: caller names no carrier"), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")

	// Should return the deepest slot (depth 3) of a lane
	isDeepest := result.Node.ID == slots[0][2].ID || result.Node.ID == slots[1][2].ID
	if !isDeepest {
		t.Errorf("expected deepest slot (depth 3), got node %s (ID %d)", result.Node.Name, result.Node.ID)
	}
}

func TestGroupResolveStore_Consolidation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lanes, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	// Place a bin at lane 0, slot depth 3 (deepest)
	createTestBinAtNode(t, db, bp.Code, slots[0][2].ID, "BIN-CONSOL")

	result, err := gr.ResolveStore(grp, bp.Code, binresolver.UnknownBinType("test: caller names no carrier"), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")

	// Should pick a slot in lane 0 (consolidation preference)
	if result.Node.ParentID == nil || *result.Node.ParentID != lanes[0].ID {
		t.Errorf("expected slot in lane 0 (ID %d) for consolidation, got parent_id=%v node=%s",
			lanes[0].ID, result.Node.ParentID, result.Node.Name)
	}
}

func TestGroupResolveStore_FullLane(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lanes, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	// Fill all 3 slots of lane 0
	for i := 0; i < 3; i++ {
		createTestBinAtNode(t, db, bp.Code, slots[0][i].ID, fmt.Sprintf("BIN-FULL-%d", i))
	}

	result, err := gr.ResolveStore(grp, "", binresolver.UnknownBinType("test: caller names no carrier"), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")

	// Should pick a slot in lane 1 since lane 0 is full
	if result.Node.ParentID == nil || *result.Node.ParentID != lanes[1].ID {
		t.Errorf("expected slot in lane 1 (ID %d), got parent_id=%v node=%s",
			lanes[1].ID, result.Node.ParentID, result.Node.Name)
	}
}

func TestGroupResolveRetrieve_LockedLaneSkipped(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lanes, slots, bp := setupNodeGroup(t, db)

	gr := &GroupResolver{DB: db}

	// Place bin at lane 0, slot depth 1
	createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-LOCKED")

	// Lock lane 0 with a real dig hold: ListChildNodesUnlocked filters dig-held
	// lanes out of the candidate query, so the fixture creates the durable row
	// it reads, with a real owning order (reservations.order_id is a foreign key).
	digger := testdb.CreateOrder(t, db)
	laneLock := NewLaneLockWithDB(db.DB)
	if !laneLock.TryLock(lanes[0].ID, digger.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}

	// Should fail since lane 0 is locked and lane 1 has no bins
	_, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	if err == nil {
		t.Fatal("expected error when lane is locked and no other bins available, got nil")
	}

	// Verify it's not a BuriedError — it should be a "no bin" error
	var buriedErr *BuriedError
	if errors.As(err, &buriedErr) {
		t.Error("should not be a BuriedError; lane 0 should have been skipped entirely")
	}
}

func TestNodeGroupResolveRetrieve_DirectChildren(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP type")

	bp := &payloads.Payload{Code: "PDC"}
	db.CreatePayload(bp)

	// Create group with direct physical children (no lanes)
	grp := &nodes.Node{Name: "GRP-DC", IsSynthetic: true, NodeTypeID: &grpType.ID, Enabled: true}
	db.CreateNode(grp)
	grp, _ = db.GetNode(grp.ID)

	child1 := &nodes.Node{Name: "DC-01", ParentID: &grp.ID, Enabled: true}
	db.CreateNode(child1)
	child2 := &nodes.Node{Name: "DC-02", ParentID: &grp.ID, Enabled: true}
	db.CreateNode(child2)

	// Place bin at child2
	b := createTestBinAtNode(t, db, bp.Code, child2.ID, "BIN-DC")

	gr := &GroupResolver{DB: db}
	result, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "ResolveRetrieve")
	if result.Bin.ID != b.ID {
		t.Errorf("bin ID = %d, want %d", result.Bin.ID, b.ID)
	}
	if result.Node.ID != child2.ID {
		t.Errorf("node ID = %d, want %d", result.Node.ID, child2.ID)
	}
}

func TestNodeGroupResolveRetrieve_Mixed(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup(t, db)

	// Add a direct physical child to the group
	directChild := &nodes.Node{Name: "GRP-1-DC1", ParentID: &grp.ID, Enabled: true}
	db.CreateNode(directChild)

	// Place older bin at direct child
	older := createTestBinAtNode(t, db, bp.Code, directChild.ID, "BIN-MIX-OLD")

	// Distinct created_at values for FIFO ordering.
	time.Sleep(10 * time.Millisecond)

	// Place newer bin at lane 0, slot 0
	createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-MIX-NEW")

	gr := &GroupResolver{DB: db}
	result, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "ResolveRetrieve")
	// Should pick the older bin from the direct child
	if result.Bin.ID != older.ID {
		t.Errorf("bin ID = %d, want %d (FIFO should pick older from direct child)", result.Bin.ID, older.ID)
	}
}

func TestNodeGroupResolveStore_DirectChildren(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	grpType, _ := db.GetNodeTypeByCode("NGRP")
	bp := &payloads.Payload{Code: "PDS"}
	db.CreatePayload(bp)

	grp := &nodes.Node{Name: "GRP-DS", IsSynthetic: true, NodeTypeID: &grpType.ID, Enabled: true}
	db.CreateNode(grp)
	grp, _ = db.GetNode(grp.ID)

	child1 := &nodes.Node{Name: "DS-01", ParentID: &grp.ID, Enabled: true}
	db.CreateNode(child1)
	child2 := &nodes.Node{Name: "DS-02", ParentID: &grp.ID, Enabled: true}
	db.CreateNode(child2)

	gr := &GroupResolver{DB: db}
	result, err := gr.ResolveStore(grp, bp.Code, binresolver.UnknownBinType("test: caller names no carrier"), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")
	// Should pick one of the direct children
	if result.Node.ID != child1.ID && result.Node.ID != child2.ID {
		t.Errorf("expected direct child, got node %s (ID %d)", result.Node.Name, result.Node.ID)
	}
}

func TestGroupResolveStore_BinTypeRestriction(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup(t, db)

	// Create two bin types
	btSmall := &bins.BinType{Code: "SMALL"}
	testutil.MustNoErr(t, db.CreateBinType(btSmall), "create bin type SMALL")
	btLarge := &bins.BinType{Code: "LARGE"}
	testutil.MustNoErr(t, db.CreateBinType(btLarge), "create bin type LARGE")

	// Restrict lane 0 to SMALL only
	lanes, _ := db.ListChildNodes(grp.ID)
	var lane0 *nodes.Node
	for _, l := range lanes {
		if l.NodeTypeCode == "LANE" {
			lane0 = l
			break
		}
	}
	if lane0 == nil {
		t.Fatal("no lane found")
	}
	testutil.MustNoErr(t, db.SetNodeBinTypes(lane0.ID, []int64{btSmall.ID}), "set node bin types")

	gr := &GroupResolver{DB: db}

	// Try to store a LARGE bin — should skip lane 0 and use lane 1
	result, err := gr.ResolveStore(grp, bp.Code, binresolver.KnownBinType(btLarge.ID), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")

	// Verify the slot is NOT in lane 0
	if result.Node.ParentID != nil && *result.Node.ParentID == lane0.ID {
		t.Errorf("expected slot NOT in lane 0 (restricted to SMALL), got node %s in lane 0", result.Node.Name)
	}

	// Try to store a SMALL bin — should use lane 0
	result, err = gr.ResolveStore(grp, bp.Code, binresolver.KnownBinType(btSmall.ID), reservations.Anyone)
	testutil.MustNoErr(t, err, "ResolveStore")

	// The result can be in any lane since SMALL is allowed in lane 0
	_ = result
	_ = slots
}

// setBinLoadedAt sets the loaded_at timestamp on a bin via direct SQL.
func setBinLoadedAt(t *testing.T, db *store.DB, binID int64, loadedAt time.Time) {
	t.Helper()
	_, err := db.Exec(`UPDATE bins SET loaded_at=$1 WHERE id=$2`, loadedAt, binID)
	if err != nil {
		t.Fatalf("set loaded_at for bin %d: %v", binID, err)
	}
}

// setupNodeGroup3Lane creates an NGRP with 3 lanes of 3 slots each.
func setupNodeGroup3Lane(t *testing.T, db *store.DB) (grp *nodes.Node, lanes []*nodes.Node, slots [][]*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP node type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "get LANE node type")

	bp = &payloads.Payload{Code: "WGA"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: "GRP-3L", IsSynthetic: true, NodeTypeID: &grpType.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP node")
	grp, _ = db.GetNode(grp.ID)

	lanes = make([]*nodes.Node, 3)
	slots = make([][]*nodes.Node, 3)
	for i := 0; i < 3; i++ {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{
			Name: fmt.Sprintf("GRP-3L-L%d", i+1), IsSynthetic: true,
			NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true,
		}
		if err := db.CreateNode(lane); err != nil {
			t.Fatalf("create lane %d: %v", i, err)
		}
		lane, _ = db.GetNode(lane.ID)
		lanes[i] = lane

		slots[i] = make([]*nodes.Node, 3)
		for d := 1; d <= 3; d++ {
			depth := d
			slot := &nodes.Node{
				Name:     fmt.Sprintf("GRP-3L-L%d-S%d", i+1, d),
				ParentID: &lane.ID, Enabled: true, Depth: &depth,
			}
			if err := db.CreateNode(slot); err != nil {
				t.Fatalf("create slot L%d-S%d: %v", i+1, d, err)
			}
			slots[i][d-1] = slot
		}
	}
	return
}

// Layout:
//
//	Lane 1: depth 1 = BIN-NEW  (WGA, T+2s, accessible)
//	Lane 2: depth 1 = BIN-MID  (WGA, T+1s, accessible)
//	Lane 3: depth 1 = BLK-1    (BLK, blocker)
//	        depth 2 = BLK-2    (BLK, blocker)
//	        depth 3 = BIN-OLD  (WGA, T,     buried ← oldest)
//
// Strict FIFO must return BuriedError for BIN-OLD, not the accessible BIN-MID.
func TestFIFOSelection_BuriedOlderThanAccessible(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lanes, slots, bp := setupNodeGroup3Lane(t, db)

	_ = lanes // used implicitly via slots

	gr := &GroupResolver{DB: db}

	// Create blocker payload
	blkPayload := &payloads.Payload{Code: "BLK"}
	testutil.MustNoErr(t, db.CreatePayload(blkPayload), "create blocker payload")

	baseTime := time.Now().Add(-1 * time.Hour)

	// BIN-OLD: buried at lane 3, depth 3 — oldest (T)
	binOld := createTestBinAtNode(t, db, bp.Code, slots[2][2].ID, "BIN-OLD")
	setBinLoadedAt(t, db, binOld.ID, baseTime)

	// BLK-1: blocker at lane 3, depth 1
	createTestBinAtNode(t, db, blkPayload.Code, slots[2][0].ID, "BLK-1")

	// BLK-2: blocker at lane 3, depth 2
	createTestBinAtNode(t, db, blkPayload.Code, slots[2][1].ID, "BLK-2")

	// BIN-MID: accessible at lane 2, depth 1 — middle age (T+1s)
	binMid := createTestBinAtNode(t, db, bp.Code, slots[1][0].ID, "BIN-MID")
	setBinLoadedAt(t, db, binMid.ID, baseTime.Add(1*time.Second))

	// BIN-NEW: accessible at lane 1, depth 1 — newest (T+2s)
	binNew := createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-NEW")
	setBinLoadedAt(t, db, binNew.ID, baseTime.Add(2*time.Second))

	_, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	if err == nil {
		t.Fatal("expected BuriedError for oldest buried bin, got nil")
	}

	var buriedErr *BuriedError
	if !errors.As(err, &buriedErr) {
		t.Fatalf("expected *BuriedError, got %T: %v", err, err)
	}
	if buriedErr.Bin.ID != binOld.ID {
		t.Errorf("buried bin ID = %d, want %d (BIN-OLD is the globally oldest)", buriedErr.Bin.ID, binOld.ID)
	}
}

func TestFIFOSelection_AccessibleOlderThanBuried(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup3Lane(t, db)

	gr := &GroupResolver{DB: db}

	blkPayload := &payloads.Payload{Code: "BLK"}
	testutil.MustNoErr(t, db.CreatePayload(blkPayload), "create blocker payload")

	baseTime := time.Now().Add(-1 * time.Hour)

	// BIN-OLD-ACC: accessible at lane 1, depth 1 — oldest (T)
	binOldAcc := createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-OLD-ACC")
	setBinLoadedAt(t, db, binOldAcc.ID, baseTime)

	// BIN-NEW-BUR: buried at lane 3, depth 3 — newer (T+5s)
	binNewBur := createTestBinAtNode(t, db, bp.Code, slots[2][2].ID, "BIN-NEW-BUR")
	setBinLoadedAt(t, db, binNewBur.ID, baseTime.Add(5*time.Second))

	// Blocker in lane 3
	createTestBinAtNode(t, db, blkPayload.Code, slots[2][0].ID, "BLK-1")

	result, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "expected accessible result, got error")
	if result.Bin.ID != binOldAcc.ID {
		t.Errorf("bin ID = %d, want %d (accessible bin is older, no reshuffle needed)", result.Bin.ID, binOldAcc.ID)
	}
}

// Same layout as the FIFO test, but with retrieve_algorithm=COST.
// Should return BIN-MID (oldest accessible), NOT trigger BuriedError for BIN-OLD.
func TestCOSTSelection_IgnoresBuriedWhenAccessible(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup3Lane(t, db)

	// Set group to COST mode
	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, "retrieve_algorithm", "COST"), "set retrieve_algorithm")

	gr := &GroupResolver{DB: db}

	blkPayload := &payloads.Payload{Code: "BLK"}
	testutil.MustNoErr(t, db.CreatePayload(blkPayload), "create blocker payload")

	baseTime := time.Now().Add(-1 * time.Hour)

	// BIN-OLD: buried at lane 3, depth 3 — oldest (T)
	binOld := createTestBinAtNode(t, db, bp.Code, slots[2][2].ID, "BIN-OLD")
	setBinLoadedAt(t, db, binOld.ID, baseTime)

	// Blockers in lane 3
	createTestBinAtNode(t, db, blkPayload.Code, slots[2][0].ID, "BLK-1")
	createTestBinAtNode(t, db, blkPayload.Code, slots[2][1].ID, "BLK-2")

	// BIN-MID: accessible at lane 2, depth 1 — (T+1s)
	binMid := createTestBinAtNode(t, db, bp.Code, slots[1][0].ID, "BIN-MID")
	setBinLoadedAt(t, db, binMid.ID, baseTime.Add(1*time.Second))

	// BIN-NEW: accessible at lane 1, depth 1 — (T+2s)
	binNew := createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "BIN-NEW")
	setBinLoadedAt(t, db, binNew.ID, baseTime.Add(2*time.Second))

	result, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "COST mode should return accessible bin, got error")
	if result.Bin.ID != binMid.ID {
		t.Errorf("bin ID = %d, want %d (COST returns oldest accessible = BIN-MID)", result.Bin.ID, binMid.ID)
	}
	_ = binOld
	_ = binNew
}

func TestCOSTSelection_FallsToBuriedWhenNoneAccessible(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, _, slots, bp := setupNodeGroup3Lane(t, db)

	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, "retrieve_algorithm", "COST"), "set retrieve_algorithm")

	gr := &GroupResolver{DB: db}

	blkPayload := &payloads.Payload{Code: "BLK"}
	testutil.MustNoErr(t, db.CreatePayload(blkPayload), "create blocker payload")

	// Only buried bins, no accessible
	buried := createTestBinAtNode(t, db, bp.Code, slots[0][2].ID, "BIN-BURIED")
	createTestBinAtNode(t, db, blkPayload.Code, slots[0][0].ID, "BLK-FRONT")

	_, err := gr.ResolveRetrieve(grp, bp.Code, reservations.Anyone, nil)
	if err == nil {
		t.Fatal("expected BuriedError when no accessible bins exist in COST mode")
	}

	var buriedErr *BuriedError
	if !errors.As(err, &buriedErr) {
		t.Fatalf("expected *BuriedError, got %T: %v", err, err)
	}
	if buriedErr.Bin.ID != buried.ID {
		t.Errorf("buried bin ID = %d, want %d", buriedErr.Bin.ID, buried.ID)
	}
}

// TestOneLaneGroup_AFullPullTakesTheFrontCart: a group whose only storage is one
// lane of two slots, holding two full carts of one part loaded as a lane fills,
// the deep one first, so the oldest is the deepest; a plain pull of the part
// through intake and the scanner. A one-lane group with FIFO stored, or none,
// takes the front cart, COST's rule: FIFO's dig for the deep cart has nowhere to
// park. A group with a second lane, or a direct slot beside its lane, is not one
// lane and keeps FIFO's answer, the dig, parking the front cart there. A
// one-lane group storing FAVL keeps FAVL: its part behind another part's cart
// waits for material, as FAVL never digs.
func TestOneLaneGroup_AFullPullTakesTheFrontCart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix, rule string // rule "" stores none: the default, FIFO
		lanes              int
		direct             bool       // a direct slot in the group beside its lanes
		otherFront         bool       // the front cart carries another part
		wantFront          bool       // the pull carries the front cart
		wantWait           QueueCause // the pull waits for material under it; "" digs or carries
	}{
		{"one lane, no rule stored", "OLNONE", "", 1, false, false, true, ""},
		{"one lane, FIFO stored", "OLFIFO", binresolver.RetrieveFIFO, 1, false, false, true, ""},
		{"two lanes, FIFO stored", "OLTWO", binresolver.RetrieveFIFO, 2, false, false, false, ""},
		{"one lane and a direct slot, FIFO stored", "OLDIR", binresolver.RetrieveFIFO, 1, true, false, false, ""},
		{"one lane, FAVL stored, the part behind another part's cart", "OLFAVL", binresolver.RetrieveFAVL, 1, false,
			true, false, CauseFinderGroupEmpty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			d, _ := newTestDispatcherWithResolver(t, db)
			line := lineNode(t, db, tc.prefix+"-LINE")
			part := tc.prefix + "-P"
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: part}), "payload")
			grpID, err := nodes.CreateGroup(db.DB, tc.prefix+"-GRP")
			testutil.MustNoErr(t, err, "CreateGroup")
			testdb.MarkGroup(t, db, grpID)
			if tc.rule != "" {
				testutil.MustNoErr(t, db.SetNodeProperty(grpID, binresolver.PropRetrieveAlgorithm, tc.rule),
					"the group's retrieve rule")
			}
			var slots []*nodes.Node // the first lane's, front to back
			for l := 1; l <= tc.lanes; l++ {
				laneID, err := nodes.AddLane(db.DB, grpID, fmt.Sprintf("%s-L%d", tc.prefix, l))
				testutil.MustNoErr(t, err, "AddLane")
				for depth := 1; depth <= 2; depth++ {
					depth := depth
					s := &nodes.Node{Name: fmt.Sprintf("%s-L%d-S%d", tc.prefix, l, depth), Enabled: true,
						ParentID: &laneID, Depth: &depth}
					testutil.MustNoErr(t, db.CreateNode(s), "create slot")
					if l == 1 {
						slots = append(slots, s)
					}
				}
			}
			if tc.direct {
				one := 1
				testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: tc.prefix + "-D1", Enabled: true,
					ParentID: &grpID, Depth: &one}), "create the direct slot")
			}
			loaded := time.Now().Add(-2 * time.Hour)
			deep := createTestBinAtNode(t, db, part, slots[1].ID, tc.prefix+"-DEEP")
			setBinLoadedAt(t, db, deep.ID, loaded)
			frontPart := part
			if tc.otherFront {
				frontPart = tc.prefix + "-OTHER"
				testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: frontPart}), "the other payload")
			}
			front := createTestBinAtNode(t, db, frontPart, slots[0].ID, tc.prefix+"-FRONT")
			setBinLoadedAt(t, db, front.ID, loaded.Add(time.Hour))

			// The scanner's pass over the pending pull (fulfillment's tryFulfill):
			// a found cart is claimed and sent, a buried one has its dig planned,
			// a dig short of parking waits under the cause it names, and so does a
			// pull the finder parks.
			uuid := strings.ToLower(tc.prefix) + "-pull"
			d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
				OrderUUID: uuid, OrderType: OrderTypeRetrieve, PayloadCode: part,
				SourceNode: tc.prefix + "-GRP", DeliveryNode: line.Name, Quantity: 1,
			})
			o := testdb.RequireOrder(t, db, uuid)
			switch res := d.finder.FindSource(o, IntentFull); res.Outcome {
			case OutcomeReshuffle:
				if err := d.PlanBuriedReshuffle(o, res.Buried); errors.Is(err, ErrReshuffleWait) {
					d.SetQueueReason(o, protocol.QueueStorageRearranging, ReshuffleWaitCause(err),
						ReshuffleWaitParams(err, o.PayloadCode))
				} else {
					testutil.MustNoErr(t, err, "plan the dig")
				}
				o = testdb.RequireOrder(t, db, uuid)
			case OutcomeWait:
				d.SetQueueReason(o, res.QueueCode, res.QueueCause, res.QueueParams)
				o = testdb.RequireOrder(t, db, uuid)
			default:
				o = dispatchSimpleViaScanner(t, d, db, uuid)
			}
			got := testdb.OnlyCart(t, o)
			if onFront := got != nil && *got == front.ID; onFront != tc.wantFront {
				t.Fatalf("the pull carries cart %s (front %d, deep %d), want the front cart %v: a group whose "+
					"only storage is one lane takes the front cart, any other keeps its rule (status %s, cause %q)",
					ptrText(got), front.ID, deep.ID, tc.wantFront, o.Status, o.QueueCause)
			}
			if stored := db.GetNodeProperty(grpID, binresolver.PropRetrieveAlgorithm); stored != tc.rule {
				t.Errorf("the group's stored rule reads %q, want %q: the stored value is kept", stored, tc.rule)
			}
			switch {
			case tc.wantWait != "":
				if o.QueueCode != string(protocol.QueueWaitingForMaterial) || o.QueueCause != string(tc.wantWait) {
					t.Errorf("the pull waits under %s / %q, want %s / %q: FAVL never digs, so the part behind "+
						"another part's cart waits for material, not for a dig with nowhere to park",
						o.QueueCode, o.QueueCause, protocol.QueueWaitingForMaterial, tc.wantWait)
				}
			case !tc.wantFront && o.Status != StatusReshuffling:
				t.Errorf("the pull is %s (cause %q), want %s: FIFO digs for the older deep cart",
					o.Status, o.QueueCause, StatusReshuffling)
			}
		})
	}
}

// Proves the gap: all accessible empties are consumed, only buried empties remain.
// FindEmptyCompatibleBin still returns a buried empty (it doesn't check lane depth),
// but IsSlotAccessible shows the bin is unreachable. The retrieve_empty path has no
// BuriedError detection and no reshuffle trigger — the robot gets sent to a slot it
// can't physically access.
//
// Layout:
//
//	Lane 1: depth 1 = FULL-BIN (WGA, blocker)
//	        depth 2 = FULL-BIN (WGA, blocker)
//	        depth 3 = EMPTY-BIN (no manifest, buried)
//	Lane 2: depth 1 = FULL-BIN (WGA, blocker)
//	        depth 3 = EMPTY-BIN (no manifest, buried)
//
// No accessible empties exist anywhere in the NGRP.
func TestFindEmptyCompatible_LaneUnawareStarvation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lanes, slots, bp := setupNodeGroup3Lane(t, db)

	_ = lanes

	// Set up bin type and payload-bin-type link for FindEmptyCompatibleBin
	bt, err := db.GetBinTypeByCode("DEFAULT")
	if err != nil {
		bt = &bins.BinType{Code: "DEFAULT", Description: "Default test bin type"}
		testutil.MustNoErr(t, db.CreateBinType(bt), "create default bin type")
	}
	testutil.MustNoErr(t, db.SetPayloadBinTypes(bp.ID, []int64{bt.ID}), "set payload bin types")

	// Fill lane 1 (index 0): full bins at depth 1 and 2, empty bin buried at depth 3
	createTestBinAtNode(t, db, bp.Code, slots[0][0].ID, "FULL-L1-S1")
	createTestBinAtNode(t, db, bp.Code, slots[0][1].ID, "FULL-L1-S2")

	// Empty bin at depth 3 — no manifest, just a bare bin
	emptyL1 := &bins.Bin{BinTypeID: bt.ID, Label: "EMPTY-L1-S3", NodeID: &slots[0][2].ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(emptyL1), "create empty bin L1")

	// Fill lane 2 (index 1): full bin at depth 1, empty bin buried at depth 3
	createTestBinAtNode(t, db, bp.Code, slots[1][0].ID, "FULL-L2-S1")

	emptyL2 := &bins.Bin{BinTypeID: bt.ID, Label: "EMPTY-L2-S3", NodeID: &slots[1][2].ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(emptyL2), "create empty bin L2")

	// GAP PROOF 1: FindEmptyCompatibleBin returns a buried empty (lane-unaware)
	found, err := db.FindEmptyCompatibleBin(bp.Code, "", 0, bins.EmptyFence{}, reservations.Anyone, domain.Height{})
	if err != nil {
		t.Fatalf("FindEmptyCompatibleBin returned error: %v — if all empties are buried and the query filtered by accessibility, this would be the starvation scenario", err)
	}
	t.Logf("FindEmptyCompatibleBin returned bin %d (%s) — lane-unaware, doesn't check burial", found.ID, found.Label)

	// GAP PROOF 2: The returned bin is NOT accessible (buried behind full bins)
	accessible, err := db.IsSlotAccessible(*found.NodeID)
	testutil.MustNoErr(t, err, "IsSlotAccessible")
	if accessible {
		t.Fatal("expected buried empty bin to be inaccessible, but IsSlotAccessible returned true")
	}
	t.Logf("Bin %d is at an inaccessible slot — robot would be dispatched to a location it can't reach", found.ID)

	// GAP PROOF 3, as recorded against planRetrieveEmpty (since replaced by
	// planTransport): the retrieve_empty planning path did not call the NGRP
	// resolver, so there was no BuriedError detection and no reshuffle trigger.
	// This is a documentation-only assertion — the removed code path was:
	//   planRetrieveEmpty → FindEmptyCompatibleBin → ClaimBin → dispatch (removed)
	// No lane awareness anywhere in that chain.
	t.Log("TC-41 gap confirmed: FindEmptyCompatibleBin returns buried bins, planRetrieveEmpty has no reshuffle path")
}
