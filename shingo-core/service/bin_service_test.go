//go:build docker

package service

import (
	"fmt"
	"shingo/protocol"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// newBinSvc returns a BinService wired with a fresh manifest service.
func newBinSvc(db *store.DB) *BinService {
	return NewBinService(db, NewBinManifestService(db, EpochAnnounce{}))
}

// ensureDefaultBinType returns (and lazily creates) the DEFAULT bin type used
// by the createTestBin helper from bin_manifest_test.go.
func ensureDefaultBinType(t *testing.T, db *store.DB) *bins.BinType {
	t.Helper()
	bt, err := db.GetBinTypeByCode("DEFAULT")
	if err != nil {
		bt = &bins.BinType{Code: "DEFAULT", Description: "Default test bin type"}
		testutil.MustNoErr(t, db.CreateBinType(bt), "create default bin type")
	}
	return bt
}

func TestBinService_Manifest_ReturnsComposedService(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	manifest := NewBinManifestService(db, EpochAnnounce{})
	svc := NewBinService(db, manifest)

	if svc.Manifest() != manifest {
		t.Errorf("Manifest() returned different instance than was passed in")
	}
}

func TestBinService_Create_AtPhysicalNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := &bins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "BS-CREATE-1",
		NodeID:    &sd.StorageNode.ID,
		Status:    "available",
	}
	testutil.MustNoErr(t, svc.Create(bin), "Create")
	if bin.ID == 0 {
		t.Fatal("expected bin ID to be assigned after Create")
	}

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get created bin")
	if got.Label != "BS-CREATE-1" {
		t.Errorf("Label = %q, want %q", got.Label, "BS-CREATE-1")
	}
	if got.NodeID == nil || *got.NodeID != sd.StorageNode.ID {
		t.Errorf("NodeID = %v, want %d", got.NodeID, sd.StorageNode.ID)
	}
}

func TestBinService_Create_NoNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := &bins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "BS-CREATE-NIL",
		Status:    "available",
	}
	testutil.MustNoErr(t, svc.Create(bin), "Create with nil NodeID")
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	if got.NodeID != nil {
		t.Errorf("NodeID = %v, want nil", got.NodeID)
	}
}

func TestBinService_Create_FailsWhenPhysicalNodeOccupied(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	// Pre-load the storage node with a bin.
	createTestBin(t, db, sd.StorageNode.ID, "BS-OCC-1", "", 0)

	bin := &bins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "BS-OCC-2",
		NodeID:    &sd.StorageNode.ID,
		Status:    "available",
	}
	err := svc.Create(bin)
	if err == nil {
		t.Fatal("expected Create to fail on occupied physical node")
	}
	// The refusal names the node and the bin standing on it, so the person can
	// check the floor; "already has" is what httpStatusForCreate maps to 409.
	want := sd.StorageNode.Name + " already has BS-OCC-1; move or retire it first"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestBinService_Create_FailsWhenNodeMissing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	missing := int64(99999)
	bin := &bins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "BS-MISS",
		NodeID:    &missing,
		Status:    "available",
	}
	if err := svc.Create(bin); err == nil {
		t.Fatal("expected Create to fail when node does not exist")
	}
}

func TestBinService_CreateBatch_AtSyntheticNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	syn := &nodes.Node{Name: "GRP-BATCH", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(syn), "create synthetic node")

	svc := newBinSvc(db)
	template := bins.Bin{
		BinTypeID: bt.ID,
		NodeID:    &syn.ID,
		Status:    "available",
	}
	testutil.MustNoErr(t, svc.CreateBatch(template, "BATCH-", 3), "CreateBatch")

	bins, err := db.ListBinsByNode(syn.ID)
	testutil.MustNoErr(t, err, "list bins")
	if len(bins) != 3 {
		t.Fatalf("len(bins) = %d, want 3", len(bins))
	}

	wantLabels := map[string]bool{"BATCH-0001": false, "BATCH-0002": false, "BATCH-0003": false}
	for _, b := range bins {
		if _, ok := wantLabels[b.Label]; !ok {
			t.Errorf("unexpected label %q", b.Label)
			continue
		}
		wantLabels[b.Label] = true
	}
	for label, seen := range wantLabels {
		if !seen {
			t.Errorf("missing label %q", label)
		}
	}
}

func TestBinService_CreateBatch_RejectsMultipleAtPhysicalNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	template := bins.Bin{
		BinTypeID: sd.BinType.ID,
		NodeID:    &sd.StorageNode.ID,
		Status:    "available",
	}
	err := svc.CreateBatch(template, "BAD-", 2)
	if err == nil {
		t.Fatal("expected CreateBatch(2) at physical node to fail")
	}

	// And confirm nothing was inserted.
	existing, _ := db.CountBinsByNode(sd.StorageNode.ID)
	if existing != 0 {
		t.Errorf("CountBinsByNode = %d, want 0 (no bins should be created on rejection)", existing)
	}
}

func TestBinService_CreateBatch_SingleAtPhysicalNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	template := bins.Bin{
		BinTypeID: sd.BinType.ID,
		NodeID:    &sd.StorageNode.ID,
		Status:    "available",
	}
	// count==1 uses the entered label verbatim: no numeric suffix.
	testutil.MustNoErr(t, svc.CreateBatch(template, "OK-1", 1), "CreateBatch(1)")

	bins, err := db.ListBinsByNode(sd.StorageNode.ID)
	testutil.MustNoErr(t, err, "list bins")
	if len(bins) != 1 || bins[0].Label != "OK-1" {
		t.Errorf("bins = %+v, want one bin with verbatim label OK-1", bins)
	}
}

func TestBinService_CreateBatch_DefaultsCountToOne(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	// count <= 0 should be normalized to 1.
	template := bins.Bin{
		BinTypeID: sd.BinType.ID,
		NodeID:    &sd.StorageNode.ID,
		Status:    "available",
	}
	testutil.MustNoErr(t, svc.CreateBatch(template, "DC-", 0), "CreateBatch(0)")
	bins, _ := db.ListBinsByNode(sd.StorageNode.ID)
	if len(bins) != 1 {
		t.Errorf("len(bins) = %d, want 1 (count=0 should default to 1)", len(bins))
	}
}

// TestBinService_CreateBatch_WidthPreservingIncrement verifies the count>1
// label rule: a trailing digit run is incremented from its parsed value,
// preserving zero-pad width (CART-08 → CART-08, CART-09, CART-10).
func TestBinService_CreateBatch_WidthPreservingIncrement(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)
	syn := &nodes.Node{Name: "GRP-WIDTH", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(syn), "create synthetic node")
	svc := newBinSvc(db)

	template := bins.Bin{BinTypeID: bt.ID, NodeID: &syn.ID, Status: "available"}
	testutil.MustNoErr(t, svc.CreateBatch(template, "CART-08", 3), "CreateBatch")

	got, err := db.ListBinsByNode(syn.ID)
	testutil.MustNoErr(t, err, "list bins")
	want := map[string]bool{"CART-08": false, "CART-09": false, "CART-10": false}
	if len(got) != len(want) {
		t.Fatalf("len(bins) = %d, want %d (%+v)", len(got), len(want), got)
	}
	for _, b := range got {
		if _, ok := want[b.Label]; !ok {
			t.Errorf("unexpected label %q", b.Label)
			continue
		}
		want[b.Label] = true
	}
	for label, seen := range want {
		if !seen {
			t.Errorf("missing label %q", label)
		}
	}
}

// TestBinService_CreateBatch_CollisionCreatesNothing verifies the count==1
// collision case: re-creating an existing verbatim label is rejected and no
// duplicate is created.
func TestBinService_CreateBatch_CollisionCreatesNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)
	syn := &nodes.Node{Name: "GRP-DUP", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(syn), "create synthetic node")
	svc := newBinSvc(db)

	template := bins.Bin{BinTypeID: bt.ID, NodeID: &syn.ID, Status: "available"}
	testutil.MustNoErr(t, svc.CreateBatch(template, "DUP-1", 1), "seed bin")

	err := svc.CreateBatch(template, "DUP-1", 1)
	if err == nil {
		t.Fatal("expected collision error on duplicate label")
	}
	if !strings.Contains(err.Error(), "already exist") {
		t.Errorf("error = %q, want 'already exist'", err.Error())
	}

	got, _ := db.ListBinsByNode(syn.ID)
	dup := 0
	for _, b := range got {
		if b.Label == "DUP-1" {
			dup++
		}
	}
	if dup != 1 {
		t.Errorf("DUP-1 bins = %d, want 1 (collision must not create a duplicate)", dup)
	}
}

// TestBinService_CreateBatch_MidBatchCollisionAtomic verifies the
// all-or-nothing contract: when one label in a batch collides, none of the
// batch is created — even the labels that were free. CART-09 pre-exists, so
// CreateBatch(CART-08, 3) (→ CART-08, CART-09, CART-10) must create neither
// CART-08 nor CART-10.
func TestBinService_CreateBatch_MidBatchCollisionAtomic(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)
	syn := &nodes.Node{Name: "GRP-MIDDUP", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(syn), "create synthetic node")
	svc := newBinSvc(db)

	// Seed the middle label of the batch.
	seed := &bins.Bin{BinTypeID: bt.ID, Label: "CART-09", NodeID: &syn.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(seed), "seed CART-09")

	template := bins.Bin{BinTypeID: bt.ID, NodeID: &syn.ID, Status: "available"}
	err := svc.CreateBatch(template, "CART-08", 3)
	if err == nil {
		t.Fatal("expected mid-batch collision to fail the whole batch")
	}

	got, _ := db.ListBinsByNode(syn.ID)
	if len(got) != 1 || got[0].Label != "CART-09" {
		t.Errorf("bins = %+v, want only the pre-existing CART-09 (no partial batch)", got)
	}
}

func TestBinService_ChangeStatus(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-STAT-1", "", 0)
	testutil.MustNoErr(t, svc.ChangeStatus(bin.ID, "reserved"), "ChangeStatus")
	got, _ := db.GetBin(bin.ID)
	if got.Status != "reserved" {
		t.Errorf("Status = %q, want %q", got.Status, "reserved")
	}
}

func TestBinService_Release_ClearsStaging(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-REL-1", "", 0)

	testutil.MustNoErr(t, db.StageBin(bin.ID, nil), "StageBin")
	staged, _ := db.GetBin(bin.ID)
	if staged.StagedAt == nil {
		t.Fatal("expected staged_at to be set after StageBin")
	}

	released, err := svc.Release(bin.ID)
	testutil.MustNoErr(t, err, "Release")
	if !released {
		t.Error("Release of a staged bin reported released=false")
	}
	got, _ := db.GetBin(bin.ID)
	if got.StagedAt != nil {
		t.Errorf("StagedAt = %v, want nil after Release", got.StagedAt)
	}
	if got.Status != "available" {
		t.Errorf("Status = %q, want %q", got.Status, "available")
	}
}

func TestBinService_Lock_RequiresActor(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LOCK-NA", "", 0)
	if err := svc.Lock(bin.ID, ""); err == nil {
		t.Fatal("expected Lock with empty actor to error")
	}

	got, _ := db.GetBin(bin.ID)
	if got.Locked {
		t.Errorf("Locked = true, want false (Lock with empty actor must not change state)")
	}
}

func TestBinService_Lock_Unlock_RoundTrip(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LOCK-1", "", 0)

	testutil.MustNoErr(t, svc.Lock(bin.ID, "tester"), "Lock")
	got, _ := db.GetBin(bin.ID)
	if !got.Locked {
		t.Error("Locked = false, want true after Lock")
	}
	if got.LockedBy != "tester" {
		t.Errorf("LockedBy = %q, want %q", got.LockedBy, "tester")
	}

	// Locking again should fail (already locked).
	if err := svc.Lock(bin.ID, "tester"); err == nil {
		t.Error("expected second Lock to fail (already locked)")
	}

	testutil.MustNoErr(t, svc.Unlock(bin.ID), "Unlock")
	got, _ = db.GetBin(bin.ID)
	if got.Locked {
		t.Error("Locked = true, want false after Unlock")
	}
	if got.LockedBy != "" {
		t.Errorf("LockedBy = %q, want empty after Unlock", got.LockedBy)
	}
}

func TestBinService_LoadPayload_RequiresPayloadCode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LP-EMPTY", "", 0)
	if err := svc.LoadPayload(bin.ID, "", nil, protocol.DeclaredByLifecycle); err == nil {
		t.Fatal("expected LoadPayload with empty payload code to fail")
	}
}

func TestBinService_LoadPayload_RejectsUnknownPayload(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LP-UNK", "", 0)
	err := svc.LoadPayload(bin.ID, "DOES-NOT-EXIST", nil, protocol.DeclaredByLifecycle)
	if err == nil {
		t.Fatal("expected LoadPayload with unknown payload to fail")
	}
	if !strings.Contains(err.Error(), "DOES-NOT-EXIST") {
		t.Errorf("error = %q, want it to mention the unknown code", err.Error())
	}
}

func TestBinService_LoadPayload_AppliesTemplate(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	// Add a manifest item to the standard payload so SetBinManifestFromTemplate
	// has something concrete to write.
	item := &payloads.ManifestItem{
		PayloadID:     sd.Payload.ID,
		PartNumber:    "PART-X",
		PartsPerCycle: 7,
	}
	testutil.MustNoErr(t, db.CreatePayloadManifestItem(item, ""), "create payload manifest item")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LP-OK", "", 0)
	twentyFive := 25
	testutil.MustNoErr(t, svc.LoadPayload(bin.ID, sd.Payload.Code, &twentyFive, protocol.DeclaredByLifecycle), "LoadPayload")

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != sd.Payload.Code {
		t.Errorf("PayloadCode = %q, want %q", got.PayloadCode, sd.Payload.Code)
	}
	if got.UOPRemaining != 25 {
		t.Errorf("UOPRemaining = %d, want 25 (override)", got.UOPRemaining)
	}
	if got.Manifest == nil || !strings.Contains(*got.Manifest, "PART-X") {
		t.Errorf("Manifest = %v, want it to contain PART-X", got.Manifest)
	}
}

func TestBinService_LoadPayload_RejectsIncompatibleBinType(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	otherBT := &bins.BinType{Code: "OTHER-BT", Description: "non-default test bin type"}
	testutil.MustNoErr(t, db.CreateBinType(otherBT), "create other bin type")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(sd.Payload.ID, []int64{otherBT.ID}), "SetPayloadBinTypes")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LP-INCOMPAT", "", 0)
	// DeclaredByPerson, the one production caller's declarer
	// (www/bin_actions.go), makes this a refusal rather than a finding
	// (judgeBinTypeCarriesPayload).
	err := svc.LoadPayload(bin.ID, sd.Payload.Code, nil, protocol.DeclaredByPerson)
	if err == nil {
		t.Fatal("expected LoadPayload to reject payload not compatible with bin type")
	}
	if !strings.Contains(err.Error(), "not compatible") {
		t.Errorf("error = %q, want 'not compatible'", err.Error())
	}
}

func TestBinService_LoadPayload_AllowsWhenAllowlistEmpty(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	// No SetPayloadBinTypes → empty allow-list → unrestricted (advisory semantics).
	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LP-EMPTYCOMPAT", "", 0)
	testutil.MustNoErr(t, svc.LoadPayload(bin.ID, sd.Payload.Code, nil, protocol.DeclaredByLifecycle), "LoadPayload with empty compat list should succeed")
}

func TestBinService_Move_HappyPath(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	from := &nodes.Node{Name: "MOVE-FROM", Enabled: true}
	to := &nodes.Node{Name: "MOVE-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "create from")
	testutil.MustNoErr(t, db.CreateNode(to), "create to")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-1", NodeID: &from.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	svc := newBinSvc(db)
	res, err := svc.Move(bin, to.ID)
	testutil.MustNoErr(t, err, "Move")
	if res == nil || res.DestNode == nil || res.DestNode.ID != to.ID {
		t.Errorf("DestNode = %+v, want node id %d", res, to.ID)
	}

	got, _ := db.GetBin(bin.ID)
	if got.NodeID == nil || *got.NodeID != to.ID {
		t.Errorf("NodeID = %v, want %d", got.NodeID, to.ID)
	}
}

// TestBinService_MoveByHand_RefusesTransit pins that a hand move cannot put a
// bin at _TRANSIT; a normal destination still moves.
//
// Scar: a Springfield bin was moved to _TRANSIT by hand to free its slot, and
// the stranded inference then blamed the robot of its last order for losing
// it.
func TestBinService_MoveByHand_RefusesTransit(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT")
	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-MBH-1", "", 0)
	if _, err := svc.MoveByHand(bin, transit.ID); err == nil || !strings.Contains(err.Error(), "not a location") {
		t.Fatalf("MoveByHand to _TRANSIT: err = %v, want a refusal", err)
	}
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	if got.NodeID == nil || *got.NodeID != sd.StorageNode.ID {
		t.Errorf("bin moved to %v despite the refusal", got.NodeID)
	}

	to := &nodes.Node{Name: "MBH-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(to), "create to")
	if _, err := svc.MoveByHand(bin, to.ID); err != nil {
		t.Fatalf("MoveByHand to a real node: %v", err)
	}
}

func TestBinService_Move_RejectsZeroNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-MV-Z", "", 0)
	if _, err := svc.Move(bin, 0); err == nil {
		t.Fatal("expected Move(0) to error")
	}
}

func TestBinService_Move_RejectsSameNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-MV-SAME", "", 0)
	_, err := svc.Move(bin, sd.StorageNode.ID)
	if err == nil {
		t.Fatal("expected Move to same node to error")
	}
}

func TestBinService_Move_RejectsOccupiedPhysicalDestination(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	from := &nodes.Node{Name: "MV-OCC-FROM", Enabled: true}
	to := &nodes.Node{Name: "MV-OCC-TO", Enabled: true}
	db.CreateNode(from)
	db.CreateNode(to)

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-OCC-1", NodeID: &from.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create source bin")
	occupant := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-OCC-OCC", NodeID: &to.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(occupant), "create occupant bin")

	svc := newBinSvc(db)
	if _, err := svc.Move(bin, to.ID); err == nil {
		t.Fatal("expected Move to occupied physical node to error")
	}
	got, _ := db.GetBin(bin.ID)
	if got.NodeID == nil || *got.NodeID != from.ID {
		t.Errorf("NodeID = %v, want %d (no move on occupied dest)", got.NodeID, from.ID)
	}
}

// TestRefuseOccupied_ALiveDeliveryHeadingThereIsRefusedAtEveryDoor pins that a
// person cannot put a bin on a physical node a live order is delivering to: the
// hand move, create and recovery ask dispatch's own question, the
// dropoff-capacity gate's (plan.DropoffCapacityAt: no bin on the node and no
// order holding a claimed bin on its way to it). The refusal names the node and
// the order. The cart that order claims is not refused its own drop.
//
// Scar: on the kanban rig (R6) a hand move onto a slot a delivery was heading to
// was accepted, and the robot held at its drop behind a cart nothing was
// scheduled to lift.
func TestRefuseOccupied_ALiveDeliveryHeadingThereIsRefusedAtEveryDoor(t *testing.T) {
	t.Parallel()
	f := newDoorsFixture(t)
	// delivery is a drop with a live order on its way to it, holding the cart it
	// claimed: what dispatch's gate counts as in flight.
	delivery := func(name string) (*nodes.Node, *orders.Order, *bins.Bin) {
		drop := f.node(name)
		coming := f.newBin(name+"-COMING", f.transit.ID)
		order := testdb.CreateOrder(t, f.db, func(o *orders.Order) {
			o.Status = protocol.StatusInTransit
			o.SourceNode, o.DeliveryNode = f.from.Name, drop.Name
		})
		testdb.ClaimBinForTest(t, f.db, coming.ID, order.ID)
		return drop, order, coming
	}

	for i, door := range f.doors() {
		drop, order, _ := delivery(fmt.Sprintf("LD-DROP-%d", i))
		want := fmt.Sprintf("%s already has order %d on its way to it; put the bin somewhere else, "+
			"or cancel that order first", drop.Name, order.ID)
		if err := door.put(drop); err == nil || err.Error() != want {
			t.Errorf("%s onto %s with order %d delivering there: error = %v, want %q",
				door.name, drop.Name, order.ID, err, want)
		}
		if n, err := f.db.CountBinsByNode(drop.ID); err != nil || n != 0 {
			t.Errorf("%s: %s holds %d bins (err %v) after the refusal, want 0", door.name, drop.Name, n, err)
		}
	}

	// The order's own cart, found and put on its own drop, is not refused.
	drop, order, coming := delivery("LD-OWN")
	if err := f.svc.RecoverTransitAnomaly(coming.ID, drop.ID, "operator.test"); err != nil {
		t.Errorf("recovering order %d's own cart onto its own drop was refused: %v", order.ID, err)
	}
}

// TestRefuseOccupied_AnOrderStillToSetABinDownThereIsRefusedAtEveryDoor: a
// person cannot put a bin on a node a live order is still to set a bin down on,
// whatever its last drop. A two-robot supply sets its bin down on its staging,
// lifts it again and sets it on the line: until the staging set-down has run
// (steps_done) each door refuses the staging, naming the order. So does a robot
// that is to stand there with its bin until it is released. Once it has
// run, at a node no step still to run touches, and for its own cart, it does not.
//
// Scar: in the certification kit's run a hand move put a bin on a staging a
// supply was on its way to set its bin down on; the robot waited 46.6 sim-min.
func TestRefuseOccupied_AnOrderStillToSetABinDownThereIsRefusedAtEveryDoor(t *testing.T) {
	t.Parallel()
	// supply is a two-robot supply holding the cart it claimed, with done of its
	// steps run: lift at the market, set down on the staging (declared
	// exclusive), wait there, lift again, set down on the line.
	supply := func(f *doorsFixture, name string, done int) (market, stage, line *nodes.Node, order *orders.Order, cart *bins.Bin) {
		market, stage, line = f.node(name+"-MKT"), f.node(name+"-STG"), f.node(name+"-LINE")
		cart = f.newBin(name+"-CART", f.transit.ID)
		order = testdb.CreateOrder(f.t, f.db, func(o *orders.Order) {
			o.OrderType, o.Status = protocol.OrderTypeComplex, protocol.StatusInTransit
			o.SourceNode, o.DeliveryNode = market.Name, line.Name
			o.StepsJSON = fmt.Sprintf(`[{"action":"pickup","node":%[1]q},`+
				`{"action":"dropoff","node":%[2]q,"exclusive_slot":true},{"action":"wait","node":%[2]q},`+
				`{"action":"pickup","node":%[2]q},{"action":"dropoff","node":%[3]q}]`, market.Name, stage.Name, line.Name)
		})
		testutil.MustNoErr(f.t, f.db.AdvanceOrderStepsDone(order.ID, done), "the supply's steps done")
		testdb.ClaimBinForTest(f.t, f.db, cart.ID, order.ID)
		return market, stage, line, order, cart
	}

	t.Run("refused while its set-down is still to run", func(t *testing.T) {
		t.Parallel()
		f := newDoorsFixture(t)
		for i, door := range f.doors() {
			// Lifted at the market, on its way to set its bin down on the staging.
			_, stage, line, order, _ := supply(f, fmt.Sprintf("MR-ON-%d", i), 1)
			want := fmt.Sprintf("%s already has order %d on its way to it (order %d sets a bin down there "+
				"before going on to %s); put the bin somewhere else, or cancel that order first",
				stage.Name, order.ID, order.ID, line.Name)
			if err := door.put(stage); err == nil || err.Error() != want {
				t.Errorf("%s onto %s with order %d still to set its bin down there: error = %v, want %q",
					door.name, stage.Name, order.ID, err, want)
			}
			if n, err := f.db.CountBinsByNode(stage.ID); err != nil || n != 0 {
				t.Errorf("%s: %s holds %d bins (err %v) after the refusal, want 0", door.name, stage.Name, n, err)
			}
		}
	})

	t.Run("refused while its robot is to hold its bin there", func(t *testing.T) {
		t.Parallel()
		f := newDoorsFixture(t)
		// holding is an order whose robot fetched its bin and stands at a spot with
		// it, released from there or not.
		holding := func(name string, released int) (spot, line *nodes.Node, order *orders.Order) {
			spot, line = f.node(name+"-SPOT"), f.node(name+"-LINE")
			order = testdb.CreateOrder(t, f.db, func(o *orders.Order) {
				o.OrderType, o.Status = protocol.OrderTypeComplex, protocol.StatusStaged
				o.SourceNode, o.DeliveryNode = f.from.Name, line.Name
				o.StepsJSON = fmt.Sprintf(`[{"action":"pickup","node":%q},{"action":"wait","node":%q,"wait_kind":"station"},`+
					`{"action":"dropoff","node":%q}]`, f.from.Name, spot.Name, line.Name)
			})
			testutil.MustNoErr(t, f.db.AdvanceOrderStepsDone(order.ID, 2), "its robot is there")
			testutil.MustNoErr(t, f.db.UpdateOrderWaitIndex(order.ID, 0, released), "its release")
			testdb.ClaimBinForTest(t, f.db, f.newBin(name+"-CART", f.transit.ID).ID, order.ID)
			return spot, line, order
		}
		for i, door := range f.doors() {
			spot, line, order := holding(fmt.Sprintf("MR-HOLD-%d", i), 0)
			want := fmt.Sprintf("%s already has order %d on its way to it (the robot of order %d holds a bin there "+
				"before it goes on to %s); put the bin somewhere else, or cancel that order first",
				spot.Name, order.ID, order.ID, line.Name)
			if err := door.put(spot); err == nil || err.Error() != want {
				t.Errorf("%s onto %s, where the robot of order %d holds its bin: error = %v, want %q", door.name, spot.Name, order.ID, err, want)
			}
			if left, _, _ := holding(fmt.Sprintf("MR-LEFT-%d", i), 1); door.put(left) != nil {
				t.Errorf("%s onto %s, which the robot has left, was refused", door.name, left.Name)
			}
		}
	})

	t.Run("every order on its way there is named", func(t *testing.T) {
		t.Parallel()
		f := newDoorsFixture(t)
		_, stage, line, order, _ := supply(f, "MR-TWO", 1)
		plain := testdb.CreateOrder(t, f.db, func(o *orders.Order) {
			o.Status = protocol.StatusInTransit
			o.SourceNode, o.DeliveryNode = f.from.Name, stage.Name
		})
		testdb.ClaimBinForTest(t, f.db, f.newBin("MR-TWO-COMING", f.transit.ID).ID, plain.ID)
		want := fmt.Sprintf("%s already has orders %d, %d on their way to it (order %d sets a bin down there "+
			"before going on to %s); put the bin somewhere else, or cancel those orders first",
			stage.Name, order.ID, plain.ID, order.ID, line.Name)
		for _, door := range f.doors() {
			if err := door.put(stage); err == nil || err.Error() != want {
				t.Errorf("%s onto %s with orders %d and %d on their way: error = %v, want %q",
					door.name, stage.Name, order.ID, plain.ID, err, want)
			}
		}
	})

	t.Run("taken once it has run, where nothing still to run touches, and its own cart", func(t *testing.T) {
		t.Parallel()
		f := newDoorsFixture(t)
		for i, door := range f.doors() {
			// Its staging set-down run and its bin lifted again (done 4); its market,
			// lifted from and touched by no step still to run (done 1).
			_, ranStage, _, _, _ := supply(f, fmt.Sprintf("MR-RAN-%d", i), 4)
			market, _, _, _, _ := supply(f, fmt.Sprintf("MR-OFF-%d", i), 1)
			for _, n := range []*nodes.Node{ranStage, market} {
				if err := door.put(n); err != nil {
					t.Errorf("%s onto %s, which no step still to run sets a bin down on, was refused: %v",
						door.name, n.Name, err)
				}
			}
		}
		_, stage, _, order, cart := supply(f, "MR-OWN", 1)
		if err := f.svc.RecoverTransitAnomaly(cart.ID, stage.ID, "operator.test"); err != nil {
			t.Errorf("recovering order %d's own cart onto its staging was refused: %v", order.ID, err)
		}
	})
}

// doorsFixture is a person's three doors onto a physical node, the callers of
// refuseOccupied, each putting a new bin there, and what they need.
type doorsFixture struct {
	t             *testing.T
	db            *store.DB
	svc           *BinService
	bt            *bins.BinType
	from, transit *nodes.Node
}

func newDoorsFixture(t *testing.T) *doorsFixture {
	t.Helper()
	db := testDB(t)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT")
	f := &doorsFixture{t: t, db: db, svc: newBinSvc(db), bt: ensureDefaultBinType(t, db), transit: transit}
	f.from = f.node("LD-FROM")
	return f
}

func (f *doorsFixture) node(name string) *nodes.Node {
	f.t.Helper()
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(f.t, f.db.CreateNode(n), "create "+name)
	return n
}

func (f *doorsFixture) newBin(label string, at int64) *bins.Bin {
	f.t.Helper()
	b := &bins.Bin{BinTypeID: f.bt.ID, Label: label, NodeID: &at, Status: "available"}
	testutil.MustNoErr(f.t, f.db.CreateBin(b), "create "+label)
	return b
}

// personDoor is one of a person's doors, putting a new bin on drop.
type personDoor struct {
	name string
	put  func(drop *nodes.Node) error
}

// doors are the hand move of a bin from f.from, create, and the recovery of a
// bin found on _TRANSIT, each labelled after the node it is put on.
func (f *doorsFixture) doors() []personDoor {
	return []personDoor{
		{"the hand move", func(drop *nodes.Node) error {
			_, err := f.svc.MoveByHand(f.newBin(drop.Name+"-CARRIED", f.from.ID), drop.ID)
			return err
		}},
		{"create", func(drop *nodes.Node) error {
			return f.svc.Create(&bins.Bin{BinTypeID: f.bt.ID, Label: drop.Name + "-NEW", NodeID: &drop.ID, Status: "available"})
		}},
		{"recovery", func(drop *nodes.Node) error {
			return f.svc.RecoverTransitAnomaly(f.newBin(drop.Name+"-FOUND", f.transit.ID).ID, drop.ID, "operator.test")
		}},
	}
}

func TestBinService_Move_ClearsStagingOnMoveToStorage(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP node type")
	grp := &nodes.Node{Name: "MV-STG-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "MV-STG-NGRP-S1", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create storage slot")

	from := &nodes.Node{Name: "MV-STG-FROM", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "create lineside from")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-STG", NodeID: &from.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create staged bin")

	svc := newBinSvc(db)
	if _, err := svc.Move(bin, slot.ID); err != nil {
		t.Fatalf("Move: %v", err)
	}

	got, _ := db.GetBin(bin.ID)
	if got.Status != "available" {
		t.Errorf("Status = %q, want available (staging cleared on move to storage slot)", got.Status)
	}
	if got.NodeID == nil || *got.NodeID != slot.ID {
		t.Errorf("NodeID = %v, want %d", got.NodeID, slot.ID)
	}
}

func TestBinService_Move_KeepsStagingOnMoveToLineside(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	// Plain nodes with no NGRP/LANE in their path are lineside, not storage.
	from := &nodes.Node{Name: "MV-KEEP-FROM", Enabled: true}
	to := &nodes.Node{Name: "MV-KEEP-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "create from")
	testutil.MustNoErr(t, db.CreateNode(to), "create to")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-KEEP", NodeID: &from.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create staged bin")

	svc := newBinSvc(db)
	if _, err := svc.Move(bin, to.ID); err != nil {
		t.Fatalf("Move: %v", err)
	}

	got, _ := db.GetBin(bin.ID)
	if got.Status != "staged" {
		t.Errorf("Status = %q, want staged (move to a non-storage node must not clear staging)", got.Status)
	}
}

func TestBinService_Move_RejectsMissingDestination(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-MV-MISS", "", 0)
	if _, err := svc.Move(bin, 99999); err == nil {
		t.Fatal("expected Move to missing node to error")
	}
}

func TestBinService_Move_AllowsSyntheticDestinationWithBins(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	from := &nodes.Node{Name: "MV-SYN-FROM", Enabled: true}
	syn := &nodes.Node{Name: "MV-SYN-DEST", Enabled: true, IsSynthetic: true}
	db.CreateNode(from)
	db.CreateNode(syn)

	// Pre-load the synthetic destination with a bin.
	pre := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-SYN-PRE", NodeID: &syn.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(pre), "pre-load bin")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-SYN-1", NodeID: &from.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	svc := newBinSvc(db)
	if _, err := svc.Move(bin, syn.ID); err != nil {
		t.Fatalf("Move to synthetic destination: %v", err)
	}
	got, _ := db.GetBin(bin.ID)
	if got.NodeID == nil || *got.NodeID != syn.ID {
		t.Errorf("NodeID = %v, want %d", got.NodeID, syn.ID)
	}
}

func TestBinService_RecordCount_NoDiscrepancy(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-CNT-1", "PART-A", 100)
	res, err := svc.RecordCount(bin, 100, "counter")
	testutil.MustNoErr(t, err, "RecordCount")
	if res.Expected != 100 {
		t.Errorf("Expected = %d, want 100", res.Expected)
	}
	if res.Actual != 100 {
		t.Errorf("Actual = %d, want 100", res.Actual)
	}
	if res.Discrepancy {
		t.Error("Discrepancy = true, want false (counts match)")
	}

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 100 {
		t.Errorf("UOPRemaining = %d, want 100", got.UOPRemaining)
	}
	if got.LastCountedBy != "counter" {
		t.Errorf("LastCountedBy = %q, want %q", got.LastCountedBy, "counter")
	}
	if got.LastCountedAt == nil {
		t.Error("LastCountedAt = nil, want non-nil")
	}
}

func TestBinService_RecordCount_WithDiscrepancy(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-CNT-2", "PART-A", 100)
	res, err := svc.RecordCount(bin, 88, "counter")
	testutil.MustNoErr(t, err, "RecordCount")
	if !res.Discrepancy {
		t.Error("Discrepancy = false, want true (88 vs 100)")
	}
	if res.Expected != 100 || res.Actual != 88 {
		t.Errorf("Expected/Actual = %d/%d, want 100/88", res.Expected, res.Actual)
	}

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 88 {
		t.Errorf("UOPRemaining = %d, want 88", got.UOPRemaining)
	}
}

// TestBinService_RecordCount_WritesAuditRow pins that every cycle count writes
// a bin_uop_ledger row (op=cycle_count) with the operator-versus-system
// divergence.
func TestBinService_RecordCount_WritesAuditRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-CNT-AUDIT", "PART-A", 100)
	if _, err := svc.RecordCount(bin, 73, "counter-X"); err != nil {
		t.Fatalf("RecordCount: %v", err)
	}

	var (
		op         string
		beforeUOP  int
		afterUOP   int
		actor      string
		auditCount int
	)
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM bin_uop_ledger
		WHERE bin_id=$1 AND op='cycle_count'`, bin.ID).Scan(&auditCount), "count audit rows")
	if auditCount != 1 {
		t.Fatalf("cycle_count audit rows = %d, want 1", auditCount)
	}
	testutil.MustNoErr(t, db.QueryRow(`SELECT op, before_uop, after_uop, actor
		FROM bin_uop_ledger WHERE bin_id=$1 AND op='cycle_count'`,
		bin.ID).Scan(&op, &beforeUOP, &afterUOP, &actor), "read audit row")
	if beforeUOP != 100 {
		t.Errorf("before_uop = %d, want 100 (system's expected count)", beforeUOP)
	}
	if afterUOP != 73 {
		t.Errorf("after_uop = %d, want 73 (operator's submitted count)", afterUOP)
	}
	if actor != "counter-X" {
		t.Errorf("actor = %q, want counter-X", actor)
	}
}

func TestBinService_AddNote_RequiresMessage(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-NOTE-EMPTY", "", 0)
	if err := svc.AddNote(bin.ID, "general", "", "actor"); err == nil {
		t.Fatal("expected AddNote with empty message to fail")
	}
}

func TestBinService_AddNote_DefaultsType(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-NOTE-1", "", 0)
	testutil.MustNoErr(t, svc.AddNote(bin.ID, "", "hello world", "actor"), "AddNote")

	entries, err := db.ListEntityAudit("bin", bin.ID)
	testutil.MustNoErr(t, err, "ListEntityAudit")
	if len(entries) == 0 {
		t.Fatal("expected at least one audit entry")
	}
	// The most recent entry should be our note (action = "note:general").
	found := false
	for _, e := range entries {
		if e.Action == "note:general" && e.NewValue == "hello world" && e.Actor == "actor" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("did not find note:general entry with our message; got %+v", entries)
	}
}

func TestBinService_AddNote_PassesThroughExplicitType(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-NOTE-2", "", 0)
	testutil.MustNoErr(t, svc.AddNote(bin.ID, "discrepancy", "off by one", "qa"), "AddNote")

	entries, _ := db.ListEntityAudit("bin", bin.ID)
	found := false
	for _, e := range entries {
		if e.Action == "note:discrepancy" && e.NewValue == "off by one" && e.Actor == "qa" {
			found = true
		}
	}
	if !found {
		t.Errorf("did not find note:discrepancy entry; got %+v", entries)
	}
}

func TestBinService_Update_AppliesPartialChanges(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-UPD-1", "", 0)

	// Create a second bin type so we can swap.
	bt2 := &bins.BinType{Code: "DEFAULT2", Description: "Second type"}
	testutil.MustNoErr(t, db.CreateBinType(bt2), "create second bin type")

	newLabel := "BS-UPD-1-RENAMED"
	newDesc := "renamed"
	testutil.MustNoErr(t, svc.Update(bin, &newLabel, &newDesc, &bt2.ID, nil), "Update")

	got, _ := db.GetBin(bin.ID)
	if got.Label != "BS-UPD-1-RENAMED" {
		t.Errorf("Label = %q, want %q", got.Label, "BS-UPD-1-RENAMED")
	}
	if got.Description != "renamed" {
		t.Errorf("Description = %q, want %q", got.Description, "renamed")
	}
	if got.BinTypeID != bt2.ID {
		t.Errorf("BinTypeID = %d, want %d", got.BinTypeID, bt2.ID)
	}
}

// TestBinService_Update_WritesOnlyWhatItEdits: the edit door writes label,
// description and bin type, and not node_id or status. The *Bin the caller
// passes was read earlier; a door-write between that read and the save (a
// flag, a move) must survive the edit.
//
// Scar: the save wrote the stale node_id and status straight back over it.
func TestBinService_Update_WritesOnlyWhatItEdits(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-UPD-STALE", "", 0)
	stale, _ := db.GetBin(bin.ID) // the caller's read

	// Door-writes after the read: the bin is flagged and moved.
	testutil.MustNoErr(t, db.UpdateBinStatus(bin.ID, "flagged"), "flag")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(bin.ID, sd.LineNode.ID, false), "move")

	newLabel := "BS-UPD-STALE-2"
	testutil.MustNoErr(t, svc.Update(stale, &newLabel, nil, nil, nil), "Update")

	got, _ := db.GetBin(bin.ID)
	if got.Label != newLabel {
		t.Errorf("Label = %q, want %q", got.Label, newLabel)
	}
	if got.Status != "flagged" {
		t.Errorf("Status = %q, want %q — the edit wrote back the status from a stale read", got.Status, "flagged")
	}
	if got.NodeID == nil || *got.NodeID != sd.LineNode.ID {
		t.Errorf("NodeID = %v, want %d — the edit wrote back the node from a stale read", got.NodeID, sd.LineNode.ID)
	}
}

func TestBinService_Update_NilPointersLeaveFieldsAlone(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-UPD-NIL", "", 0)
	originalLabel := bin.Label
	originalBT := bin.BinTypeID

	testutil.MustNoErr(t, svc.Update(bin, nil, nil, nil, nil), "Update with all nils")

	got, _ := db.GetBin(bin.ID)
	if got.Label != originalLabel {
		t.Errorf("Label changed from %q to %q (nil pointer should leave it alone)", originalLabel, got.Label)
	}
	if got.BinTypeID != originalBT {
		t.Errorf("BinTypeID changed from %d to %d (nil pointer should leave it alone)", originalBT, got.BinTypeID)
	}
}

// --- Queries --------------------------------------------------------------

func TestBinService_GetBin_ReturnsCreated(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-GET-1", "", 0)
	got, err := svc.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "GetBin")
	if got == nil || got.ID != bin.ID {
		t.Fatalf("GetBin returned %+v, want id %d", got, bin.ID)
	}
	if got.Label != "BS-GET-1" {
		t.Errorf("Label = %q, want %q", got.Label, "BS-GET-1")
	}
}

func TestBinService_GetBin_MissingErrors(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)
	if _, err := svc.GetBin(99999); err == nil {
		t.Fatal("expected GetBin on missing id to error")
	}
}

func TestBinService_ListBins_IncludesCreated(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-LIST-1", "", 0)
	bins, err := svc.ListBins()
	testutil.MustNoErr(t, err, "ListBins")
	found := false
	for _, b := range bins {
		if b.ID == bin.ID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("ListBins did not include id %d (got %d bins)", bin.ID, len(bins))
	}
}

func TestBinService_Delete_RemovesBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-DEL-1", "", 0)
	testutil.MustNoErr(t, svc.Delete(bin.ID), "Delete")
	if _, err := db.GetBin(bin.ID); err == nil {
		t.Fatal("expected GetBin to error after Delete")
	}
}

// TestBinService_Retire_MarksRetiredAndClearsNode pins that Retire flips the
// status and vacates node_id in one write, so the carrier leaves operational
// readers (CountByAllNodes, ListByNode) without losing history.
func TestBinService_Retire_MarksRetiredAndClearsNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-RET-1", "", 0)
	if bin.NodeID == nil {
		t.Fatalf("precondition: created bin should have NodeID set")
	}
	_, err := svc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "Retire")

	got, err := db.GetBin(bin.ID)
	if err != nil {
		t.Fatalf("GetBin after Retire: %v — row should still exist (history preserved)", err)
	}
	if got.Status != domain.BinStatusRetired {
		t.Errorf("after Retire status = %q, want %q", got.Status, domain.BinStatusRetired)
	}
	if got.NodeID != nil {
		t.Errorf("after Retire NodeID = %v, want nil (carrier must vacate production)", *got.NodeID)
	}

	count, err := db.CountBinsByNode(sd.StorageNode.ID)
	testutil.MustNoErr(t, err, "CountBinsByNode")
	if count != 0 {
		t.Errorf("retired bin must not count against the old node; CountBinsByNode = %d, want 0", count)
	}

	// Idempotent: second call should not error.
	_, err = svc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "Retire (idempotent)")
}

// TestBinService_Retire_ClaimedBin pins Retire's behavior on a bin claimed by
// an active order with no order_bins row for it: the carrier still retires,
// since the claim on the bin row is informational and the order is the source
// of truth for in-flight semantics.
func TestBinService_Retire_ClaimedBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-RET-CLAIMED", "", 0)
	claimer := dispatchedHolder(t, db) // the claimer is a committed robot
	testdb.ClaimBinForTest(t, db, bin.ID, claimer.ID)

	_, err := svc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "Retire claimed bin")

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "GetBin after Retire")
	if got.Status != domain.BinStatusRetired {
		t.Errorf("status = %q, want %q", got.Status, domain.BinStatusRetired)
	}
	if got.NodeID != nil {
		t.Errorf("NodeID = %v, want nil", *got.NodeID)
	}
}

// TestBinService_Retire_LockedBin pins Retire's behavior on a locked
// bin. Lock state is operator-asserted "do not auto-move" — it should
// not block an explicit admin Retire action.
func TestBinService_Retire_LockedBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-RET-LOCKED", "", 0)
	testutil.MustNoErr(t, svc.Lock(bin.ID, "admin"), "Lock")

	_, err := svc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "Retire locked bin")

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "GetBin after Retire")
	if got.Status != domain.BinStatusRetired {
		t.Errorf("status = %q, want %q", got.Status, domain.BinStatusRetired)
	}
}

// TestBinService_Retire_RefusesWhenBinBoundToLiveOrder pins the orphan-order
// guard: a bin a non-terminal order still has an order_bins row for cannot be
// retired out from under it. It keys on that row, not claimed_by, which
// ApplyArrival clears on landing (contrast TestBinService_Retire_ClaimedBin).
//
// Scar: at SMN_029 a delivered retrieve_empty whose carrier was retired and
// moved kept its HMI delivery card and its loader's in-flight budget for 15
// hours, blocking the replacement empty that would have cleared it.
func TestBinService_Retire_RefusesWhenBinBoundToLiveOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-RET-BOUND", "", 0)
	binID := bin.ID
	order := testdb.CreateOrder(t, db, func(o *domain.Order) {
		o.Status = "delivered"
		o.DeliveryNode = "SMN_029"
		o.HoldFromBirth(binID)
	})

	_, err := svc.Retire(bin.ID)
	if err == nil {
		t.Fatal("Retire must refuse a bin bound to a live order")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("order %d", order.ID)) {
		t.Errorf("error should name the blocking order %d; got %q", order.ID, err)
	}

	got, gerr := db.GetBin(bin.ID)
	testutil.MustNoErr(t, gerr, "GetBin")
	if got.Status == domain.BinStatusRetired {
		t.Error("bin was retired despite the guard — the mutation must not have run")
	}
}

// TestBinService_Move_RefusesWhenBinBoundToLiveOrder is the Move twin of the
// retire guard above: a manual relocation of a bin a live order points at is
// refused before it can strand the order.
func TestBinService_Move_RefusesWhenBinBoundToLiveOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bt := ensureDefaultBinType(t, db)

	from := &nodes.Node{Name: "MV-BOUND-FROM", Enabled: true}
	to := &nodes.Node{Name: "MV-BOUND-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "create from")
	testutil.MustNoErr(t, db.CreateNode(to), "create to")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BS-MV-BOUND", NodeID: &from.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	binID := bin.ID
	testdb.CreateOrder(t, db, func(o *domain.Order) {
		o.Status = "in_transit"
		o.HoldFromBirth(binID)
	})

	svc := newBinSvc(db)
	if _, err := svc.Move(bin, to.ID); err == nil {
		t.Fatal("Move must refuse a bin bound to a live order")
	}

	got, _ := db.GetBin(bin.ID)
	if got.NodeID == nil || *got.NodeID != from.ID {
		t.Errorf("bin moved despite the guard; NodeID = %v, want %d (unchanged)", got.NodeID, from.ID)
	}
}

// TestBinService_Retire_AllowedWhenOnlyTerminalOrders confirms the guard is
// scoped to LIVE orders: a bin whose only referencing order has gone terminal
// (the normal post-confirm state) retires freely.
func TestBinService_Retire_AllowedWhenOnlyTerminalOrders(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BS-RET-TERM", "", 0)
	binID := bin.ID
	testdb.CreateOrder(t, db, func(o *domain.Order) {
		o.Status = "confirmed"
		o.HoldFromBirth(binID)
	})

	_, err := svc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "Retire with only terminal referencing orders")

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "GetBin")
	if got.Status != domain.BinStatusRetired {
		t.Errorf("status = %q, want %q", got.Status, domain.BinStatusRetired)
	}
}

func TestBinService_HasNotes_ReportsBoth(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	withNote := createTestBin(t, db, sd.StorageNode.ID, "BS-HN-1", "", 0)
	withoutNote := createTestBin(t, db, sd.StorageNode.ID, "BS-HN-2", "", 0)
	testutil.MustNoErr(t, db.AddBinNote(withNote.ID, "general", "hello", "tester"), "seed note")

	got, err := svc.HasNotes([]int64{withNote.ID, withoutNote.ID})
	testutil.MustNoErr(t, err, "HasNotes")
	if !got[withNote.ID] {
		t.Errorf("HasNotes[%d] = false, want true", withNote.ID)
	}
	if got[withoutNote.ID] {
		t.Errorf("HasNotes[%d] = true, want false", withoutNote.ID)
	}
}

func TestBinService_CreateBinType_Persists(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "BS-BT-CR", Description: "create test"}
	testutil.MustNoErr(t, svc.CreateBinType(bt), "CreateBinType")
	if bt.ID == 0 {
		t.Fatal("expected bin type ID assignment")
	}
	got, err := db.GetBinType(bt.ID)
	testutil.MustNoErr(t, err, "GetBinType")
	if got.Code != "BS-BT-CR" || got.Description != "create test" {
		t.Errorf("readback = %+v, want code=BS-BT-CR description=create test", got)
	}
}

func TestBinService_GetBinType_RoundTrip(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "BS-BT-GET", Description: "get test"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "seed bin type")
	got, err := svc.GetBinType(bt.ID)
	testutil.MustNoErr(t, err, "GetBinType")
	if got.Code != "BS-BT-GET" {
		t.Errorf("Code = %q, want %q", got.Code, "BS-BT-GET")
	}
}

func TestBinService_UpdateBinType_Persists(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "BS-BT-UP", Description: "before"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "seed bin type")
	bt.Description = "after"
	testutil.MustNoErr(t, svc.UpdateBinType(bt), "UpdateBinType")
	got, _ := db.GetBinType(bt.ID)
	if got.Description != "after" {
		t.Errorf("Description = %q, want %q", got.Description, "after")
	}
}

func TestBinService_DeleteBinType_Removes(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "BS-BT-DEL", Description: "delete test"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "seed bin type")
	testutil.MustNoErr(t, svc.DeleteBinType(bt.ID), "DeleteBinType")
	if _, err := db.GetBinType(bt.ID); err == nil {
		t.Fatal("expected GetBinType to error after DeleteBinType")
	}
}

func TestBinService_ListBinTypes_IncludesCreated(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "BS-BT-LIST", Description: "list test"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "seed bin type")
	types, err := svc.ListBinTypes()
	testutil.MustNoErr(t, err, "ListBinTypes")
	found := false
	for _, b := range types {
		if b.ID == bt.ID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("ListBinTypes did not include id %d (got %d types)", bt.ID, len(types))
	}
}

// ── CountBinsByAllNodes ──

func TestBinService_CountBinsByAllNodes_GroupsByNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := newBinSvc(db)

	// Two bins at the storage node, one at the line node.
	mk := func(label string, nodeID int64) {
		b := &bins.Bin{
			BinTypeID: sd.BinType.ID,
			Label:     label,
			NodeID:    &nodeID,
			Status:    "available",
		}
		if err := db.CreateBin(b); err != nil {
			t.Fatalf("CreateBin %s: %v", label, err)
		}
	}
	// Storage node is a physical node (one-bin-per-node rule), so the
	// "two bins at storage" case has to use a synthetic parent. Seed a
	// synthetic NGRP node and put two bins there, plus one at the line
	// node.
	grp := &nodes.Node{Name: "CBBAN-GRP", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create synthetic grp")
	mk("CBBAN-1", grp.ID)
	mk("CBBAN-2", grp.ID)
	mk("CBBAN-3", sd.LineNode.ID)

	counts, err := svc.CountBinsByAllNodes()
	testutil.MustNoErr(t, err, "CountBinsByAllNodes")
	if counts[grp.ID] != 2 {
		t.Errorf("counts[%d] = %d, want 2", grp.ID, counts[grp.ID])
	}
	if counts[sd.LineNode.ID] != 1 {
		t.Errorf("counts[%d] = %d, want 1", sd.LineNode.ID, counts[sd.LineNode.ID])
	}
}
