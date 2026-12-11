//go:build docker

package loaders_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/loaders"
)

// seedNode inserts a node_type + node so bin_loader_homes.position_node_id has a
// valid FK target. Mirrors the minimal insert in store/nodes/group.go.
func seedNode(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	var ntID int64
	testutil.MustNoErr(t, db.DB.QueryRow(
		`INSERT INTO node_types (code, name) VALUES ($1,$1) ON CONFLICT (code) DO UPDATE SET name=EXCLUDED.name RETURNING id`,
		"NT-"+name).Scan(&ntID), "seed node_type")
	var nodeID int64
	if err := db.DB.QueryRow(
		`INSERT INTO nodes (name, is_synthetic, node_type_id, enabled) VALUES ($1, false, $2, true) RETURNING id`,
		name, ntID).Scan(&nodeID); err != nil {
		t.Fatalf("seed node %s: %v", name, err)
	}
	return nodeID
}

// configGen reads bin_loaders.config_gen, which every loader config write bumps
// and no Go field carries, so the tests read the column.
func configGen(t *testing.T, db *store.DB, id int64) int64 {
	t.Helper()
	var gen int64
	if err := db.DB.QueryRow(`SELECT config_gen FROM bin_loaders WHERE id=$1`, id).Scan(&gen); err != nil {
		t.Fatalf("read config_gen loader=%d: %v", id, err)
	}
	return gen
}

func produceLoader(name string) loaders.Loader {
	return loaders.Loader{
		Name: name, Role: loaders.RoleProduce,
		Layout: loaders.LayoutDedicatedPositions, Replenishment: loaders.ReplenishmentThreshold,
		OutboundDest: "FG-MARKET", InboundSource: "EMPTY-SUPER",
	}
}

func TestLoaderCRUD(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	id, err := db.CreateLoader(produceLoader("LDR-1"))
	if err != nil || id == 0 {
		t.Fatalf("CreateLoader: id=%d err=%v", id, err)
	}

	got, err := db.GetLoader(id)
	if err != nil || got == nil {
		t.Fatalf("GetLoader: %v", err)
	}
	if got.Name != "LDR-1" || got.Layout != loaders.LayoutDedicatedPositions {
		t.Errorf("GetLoader = %+v, want LDR-1 / dedicated_positions", got)
	}
	gen1 := configGen(t, db, id)
	if gen1 != 1 {
		t.Errorf("fresh loader config_gen = %d, want 1", gen1)
	}

	byName, err := db.GetLoaderByName("LDR-1", loaders.RoleProduce)
	if err != nil || byName == nil || byName.ID != id {
		t.Errorf("GetLoaderByName = %+v err=%v, want id=%d", byName, err, id)
	}

	upd := *got
	upd.Layout = loaders.LayoutSharedWindow
	upd.OutboundDest = "OVERFLOW-MARKET"
	testutil.MustNoErr(t, db.UpdateLoader(upd), "UpdateLoader")
	got2, _ := db.GetLoader(id)
	if got2.Layout != loaders.LayoutSharedWindow || got2.OutboundDest != "OVERFLOW-MARKET" {
		t.Errorf("after update = %+v, want shared_window / OVERFLOW-MARKET", got2)
	}
	if gen2 := configGen(t, db, id); gen2 <= gen1 {
		t.Errorf("config_gen did not advance on update: %d -> %d", gen1, gen2)
	}

	all, err := db.ListLoaders()
	if err != nil || len(all) != 1 {
		t.Fatalf("ListLoaders = %d err=%v, want 1", len(all), err)
	}

	testutil.MustNoErr(t, db.DeleteLoader(id), "DeleteLoader")
	// Soft delete: the row survives (the bin_uop_ledger history names it), archived
	// and out of ListLoaders. Get* are raw lookups and still return it.
	archived, err := db.GetLoader(id)
	if err != nil || archived == nil {
		t.Fatalf("GetLoader after soft-delete = %+v err=%v, want the archived row to survive", archived, err)
	}
	if archived.ArchivedAt == nil {
		t.Error("DeleteLoader should set archived_at (soft-delete), got nil")
	}
	if all, err := db.ListLoaders(); err != nil || len(all) != 0 {
		t.Errorf("ListLoaders after soft-delete = %d err=%v, want 0 (archived excluded from active config)", len(all), err)
	}
}

// TestHomeOnePayloadPerPosition pins that a position node belongs to one loader
// and carries one payload (UNIQUE(position_node_id)): re-assigning a position
// replaces its payload, and moving it to another loader relocates the one row.
// One payload on two different positions is allowed.
//
// Scar: at Springfield a home loader was set up as one node carrying about
// twenty payloads, and one kanban signal swept every payload into a
// retrieve_empty: 39 orders at a one-bin node, each parked on "destination
// occupied" and cancelled. The constraint makes that setup unstorable.
func TestHomeOnePayloadPerPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	loaderA, _ := db.CreateLoader(produceLoader("A"))
	loaderB, _ := db.CreateLoader(produceLoader("B"))
	pos1 := seedNode(t, db, "POS-1")
	pos2 := seedNode(t, db, "POS-2")

	// Assign pos1=PART-A to loaderA.
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loaderA, PositionNodeID: pos1, PayloadCode: "PART-A"}), "upsert pos1=PART-A")
	// Re-assign pos1=PART-B (same loader) → replaces, still one row.
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loaderA, PositionNodeID: pos1, PayloadCode: "PART-B"}), "upsert pos1=PART-B")
	homesA, _ := db.ListLoaderHomes(loaderA)
	if len(homesA) != 1 || homesA[0].PayloadCode != "PART-B" {
		t.Fatalf("loaderA homes = %+v, want one row PART-B", homesA)
	}

	// Same payload on a second position of loaderA is allowed.
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loaderA, PositionNodeID: pos2, PayloadCode: "PART-B"}), "upsert pos2=PART-B (D1)")
	if homesA, _ = db.ListLoaderHomes(loaderA); len(homesA) != 2 {
		t.Errorf("loaderA homes = %d, want 2 (same payload, two positions allowed)", len(homesA))
	}

	// Moving pos1 to loaderB relocates the single position row globally.
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loaderB, PositionNodeID: pos1, PayloadCode: "PART-C"}), "move pos1 to loaderB")
	homesA, _ = db.ListLoaderHomes(loaderA)
	homesB, _ := db.ListLoaderHomes(loaderB)
	if len(homesA) != 1 || homesA[0].PositionNodeID != pos2 {
		t.Errorf("loaderA homes after move = %+v, want only pos2", homesA)
	}
	if len(homesB) != 1 || homesB[0].PositionNodeID != pos1 || homesB[0].PayloadCode != "PART-C" {
		t.Errorf("loaderB homes after move = %+v, want pos1=PART-C", homesB)
	}
}

func TestPayloadSetAndConfigGen(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	id, _ := db.CreateLoader(produceLoader("SW"))

	gen := func() int64 { return configGen(t, db, id) }
	g0 := gen()

	testutil.MustNoErr(t, db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: "PART-X", UOPThreshold: 100}), "upsert PART-X")
	if gen() <= g0 {
		t.Errorf("config_gen did not advance on payload add")
	}
	// Update the same payload (threshold change).
	testutil.MustNoErr(t, db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: "PART-X", UOPThreshold: 250}), "update PART-X")
	testutil.MustNoErr(t, db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: "PART-Y"}), "upsert PART-Y")
	ps, _ := db.ListLoaderPayloads(id)
	if len(ps) != 2 {
		t.Fatalf("payloads = %d, want 2", len(ps))
	}
	if ps[0].PayloadCode != "PART-X" || ps[0].UOPThreshold != 250 {
		t.Errorf("PART-X = %+v, want threshold 250 (upsert updated)", ps[0])
	}
	testutil.MustNoErr(t, db.RemoveLoaderPayload(id, "PART-Y"), "remove PART-Y")
	if ps, _ = db.ListLoaderPayloads(id); len(ps) != 1 {
		t.Errorf("payloads after remove = %d, want 1", len(ps))
	}
}

// TestCascadeDelete archives a loader with a home and a payload and gives the
// position to a new loader. It cannot fail on the release: DeleteLoader archives
// rather than deletes, and UpsertHome's ON CONFLICT would move a kept row to the
// new loader without error. TestApiDeleteLoader_ReleasesTheLoadersPositions (www)
// is the release's pin.
func TestCascadeDelete(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	id, _ := db.CreateLoader(produceLoader("C"))
	pos := seedNode(t, db, "POS-C")
	_ = db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: pos, PayloadCode: "PART-A"})
	_ = db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: "PART-A"})

	cfg, err := db.GetLoaderConfig(id)
	if err != nil || cfg == nil || len(cfg.Homes) != 1 || len(cfg.Payloads) != 1 {
		t.Fatalf("GetLoaderConfig = %+v err=%v, want 1 home + 1 payload", cfg, err)
	}

	testutil.MustNoErr(t, db.DeleteLoader(id), "DeleteLoader")
	// A new loader takes the position.
	id2, _ := db.CreateLoader(produceLoader("C2"))
	if err := db.UpsertLoaderHome(loaders.Home{LoaderID: id2, PositionNodeID: pos, PayloadCode: "PART-Z"}); err != nil {
		t.Errorf("position not freed by cascade delete: %v", err)
	}
}
