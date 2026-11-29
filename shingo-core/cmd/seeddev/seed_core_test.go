//go:build docker

package main

import (
	"testing"

	"shingocore/internal/testdb"
	"shingocore/plantspec"
	"shingocore/store"
)

// Verifies seedCore writes a plant's core topology into a real Postgres
// (testcontainers) and is idempotent on re-run.
//
// The plant is a STABLE FIXTURE (testdata/seed-fixture.yaml), NOT plants/master.yaml.
// This pins seeddev's behaviour independent of however the demo plant is tuned — the
// demo is a mutable dev fixture (rates/lanes/bins change as the sim is balanced), so
// exact-value assertions against it break on every plant edit for no real signal. The
// fixture freezes the loader/topology shapes seeddev must handle (multi-window,
// single-window, dedicated-positions, deep-lane ASRS). The master's own validity is
// guarded separately by plantspec.TestShippedDemoPlantValid.
func TestSeedCore_DemoPlant(t *testing.T) {
	t.Parallel()

	db := testdb.Open(t)

	plant, err := plantspec.Load("testdata/seed-fixture.yaml")
	if err != nil {
		t.Fatalf("load seed fixture: %v", err)
	}
	if err := plant.Validate(); err != nil {
		t.Fatalf("validate seed fixture: %v", err)
	}

	if err := seedCore(db, plant, map[string]int64{}); err != nil {
		t.Fatalf("seedCore: %v", err)
	}

	// Storage hierarchy: NGRP group → deep lane → depth-ordered slot. SMN_002 is the
	// depth-2 (buried) slot of Lane_01 in SYN_SM_Stamp — its seeded BIN-LH-02 sits
	// behind the mouth bin, the geometry FIFO retrieve must reshuffle past. Names
	// follow docs/node-naming-standards.md (SYN_ group, Lane_NN lane, SMN_ slot).
	zone, err := db.GetNodeByName("SYN_SM_Stamp")
	if err != nil || zone == nil {
		t.Fatalf("zone SYN_SM_Stamp: %v", err)
	}
	slot, err := db.GetNodeByName("SMN_002")
	if err != nil || slot == nil {
		t.Fatalf("slot SMN_002: %v", err)
	}
	if slot.Depth == nil || *slot.Depth != 2 {
		t.Fatalf("SMN_002 depth: want 2 (buried), got %v", slot.Depth)
	}
	if slot.ParentID == nil {
		t.Fatal("SMN_002 should have a lane parent")
	}

	// Payload + a loaded bin sitting in the slot.
	pl, err := db.GetPayloadByCode("PANEL-LH")
	if err != nil || pl == nil {
		t.Fatalf("payload PANEL-LH: %v", err)
	}
	if pl.UOPCapacity != 30 {
		t.Fatalf("PANEL-LH capacity: want 30, got %d", pl.UOPCapacity)
	}
	bin, err := db.GetBinByLabel("BIN-LH-02")
	if err != nil || bin == nil {
		t.Fatalf("bin BIN-LH-02: %v", err)
	}
	if bin.PayloadCode != "PANEL-LH" || bin.UOPRemaining != 30 {
		t.Fatalf("BIN-LH-02: want PANEL-LH/30, got %s/%d", bin.PayloadCode, bin.UOPRemaining)
	}
	if bin.NodeID == nil || *bin.NodeID != slot.ID {
		t.Fatalf("BIN-LH-02 should sit at SMN_002 (id %d), got %v", slot.ID, bin.NodeID)
	}

	// A station node exists (composite cell node — WELD-1 consume PANEL-LH).
	if n, err := db.GetNodeByName("ALN_001"); err != nil || n == nil {
		t.Fatalf("station ALN_001: %v", err)
	}

	// Multi-window synthetic loader. PLK_LOADER is a shared_window loader keyed on a
	// SYNTHETIC identity — no anchor node of its own — with its three windows as homes
	// and BRKT as its shared payload. This is the clean multi-window shape: no phantom
	// anchor node that never receives a bin. Seeded through the loader door, it gets
	// the group Core keeps for every loader (brief M eighth answers, N10): the one
	// node named PLK_LOADER is that group, holding its windows, known by its row.
	loader, err := db.GetLoaderByName("PLK_LOADER", "produce")
	if err != nil || loader == nil {
		t.Fatalf("bin_loaders PLK_LOADER: %v", err)
	}
	seededLoaderGroup(t, db, loader, "PLK_LOADER", "PLK_W1", "PLK_W2", "PLK_W3")
	if loader.Layout != "shared_window" {
		t.Fatalf("PLK_LOADER layout: want shared_window, got %q", loader.Layout)
	}
	homes, err := db.ListLoaderHomes(loader.ID)
	if err != nil {
		t.Fatalf("ListLoaderHomes: %v", err)
	}
	gotWindows := map[string]bool{}
	for _, h := range homes {
		hn, err := db.GetNode(h.PositionNodeID)
		if err != nil || hn == nil {
			t.Fatalf("home node %d: %v", h.PositionNodeID, err)
		}
		gotWindows[hn.Name] = true
	}
	if len(homes) != 3 {
		t.Fatalf("PLK_LOADER homes: want 3 windows, got %d (%v)", len(homes), gotWindows)
	}
	for _, w := range []string{"PLK_W1", "PLK_W2", "PLK_W3"} {
		if !gotWindows[w] {
			t.Fatalf("PLK_LOADER missing window home %s (got %v)", w, gotWindows)
		}
	}
	pls, err := db.ListLoaderPayloads(loader.ID)
	if err != nil {
		t.Fatalf("ListLoaderPayloads: %v", err)
	}
	if len(pls) != 1 || pls[0].PayloadCode != "BRKT" {
		t.Fatalf("PLK_LOADER payloads: want [BRKT], got %+v", pls)
	}
	// The loader has no node of its own (core_node_name dropped), so its demand rows are
	// addressed at its window node(s); query by loader_id (order-independent). Role +
	// threshold resolve from the window claim: produce, threshold 80.
	var dRole string
	var dThresh int
	if err := db.QueryRow(`SELECT role, replenish_uop_threshold FROM demand_registry
		WHERE loader_id=$1 AND payload_code='BRKT'`, loader.ID).Scan(&dRole, &dThresh); err != nil {
		t.Fatalf("demand_registry for PLK_LOADER (loader_id=%d): %v", loader.ID, err)
	}
	if dRole != "produce" || dThresh != 80 {
		t.Fatalf("PLK_LOADER demand: want produce/80, got %s/%d", dRole, dThresh)
	}

	// Single-window loader: PLK_X1 is its own real-node shared_window loader (the classic
	// single-node shape — distinct from the synthetic multi-window PLK_LOADER).
	x1, err := db.GetLoaderByName("PLK_X1", "produce")
	if err != nil || x1 == nil {
		t.Fatalf("bin_loaders PLK_X1: %v", err)
	}
	if x1.Layout != "shared_window" {
		t.Fatalf("PLK_X1 layout: want shared_window, got %q", x1.Layout)
	}
	// Step 1: its anchor is materialised as the sole window member (no zero-member loader).
	x1homes, err := db.ListLoaderHomes(x1.ID)
	if err != nil {
		t.Fatalf("ListLoaderHomes PLK_X1: %v", err)
	}
	if len(x1homes) != 1 {
		t.Fatalf("PLK_X1 homes: want 1 materialised anchor window, got %d", len(x1homes))
	}
	if hn, _ := db.GetNode(x1homes[0].PositionNodeID); hn == nil || hn.Name != "PLK_X1" {
		t.Fatalf("PLK_X1 sole window must be its own anchor node PLK_X1, got %+v", hn)
	}

	// Dedicated-positions loader: PLK_DECK keyed on a SYNTHETIC id (no anchor node; the
	// node named PLK_DECK is its group, as PLK_LOADER's), two BRKT positions
	// (same-payload-two-position), sourcing from the near-line group.
	deck, err := db.GetLoaderByName("PLK_DECK", "produce")
	if err != nil || deck == nil {
		t.Fatalf("bin_loaders PLK_DECK: %v", err)
	}
	if deck.Layout != "dedicated_positions" {
		t.Fatalf("PLK_DECK layout: want dedicated_positions, got %q", deck.Layout)
	}
	if deck.InboundSource != "SYN_BUF_Deck" {
		t.Fatalf("PLK_DECK inbound_source: want SYN_BUF_Deck, got %q", deck.InboundSource)
	}
	dh, err := db.ListLoaderHomes(deck.ID)
	if err != nil {
		t.Fatalf("ListLoaderHomes PLK_DECK: %v", err)
	}
	if len(dh) != 2 {
		t.Fatalf("PLK_DECK homes: want 2 positions, got %d", len(dh))
	}
	gotPos := map[string]string{} // node name → payload
	for _, h := range dh {
		hn, err := db.GetNode(h.PositionNodeID)
		if err != nil || hn == nil {
			t.Fatalf("home node %d: %v", h.PositionNodeID, err)
		}
		gotPos[hn.Name] = h.PayloadCode
	}
	for _, pn := range []string{"PLK_D1", "PLK_D2"} {
		if gotPos[pn] != "STUD" {
			t.Fatalf("PLK_DECK position %s payload: want STUD (same-payload-two-position, de-confounded loop), got %q", pn, gotPos[pn])
		}
	}
	// Per-position demand rows: same payload on both positions, each its own registry row
	// at threshold 80 (the pooled-detection / member-aware-routing fixture).
	for _, pn := range []string{"PLK_D1", "PLK_D2"} {
		var thr int
		if err := db.QueryRow(`SELECT replenish_uop_threshold FROM demand_registry
			WHERE core_node_name=$1 AND payload_code='STUD'`, pn).Scan(&thr); err != nil {
			t.Fatalf("demand_registry %s: %v", pn, err)
		}
		if thr != 80 {
			t.Fatalf("%s demand threshold: want 80, got %d", pn, thr)
		}
	}

	// Step 1 invariant: NO loader resolves to zero members. Every shared loader has its
	// windows (or a materialised anchor window); every dedicated loader has its positions.
	all, err := db.ListLoaders()
	if err != nil {
		t.Fatalf("ListLoaders: %v", err)
	}
	for _, l := range all {
		h, err := db.ListLoaderHomes(l.ID)
		if err != nil {
			t.Fatalf("ListLoaderHomes %s: %v", l.Name, err)
		}
		if len(h) == 0 {
			t.Fatalf("loader %s/%s resolves to ZERO members — step-1 invariant violated", l.Name, l.Role)
		}
	}

	// ── The kanban ──────────────────────────────────────────────
	//
	// FLAT: positions parented by the ZONE, no lane between. That is the only
	// shape a kanban can have — the save-time rules refuse one with
	// lanes — and until the spec grew `positions` it could not be written down at
	// all, which would have left phase 2's soak unable to stage what it soaks.
	mgZone, err := db.GetNodeByName("SYN_PRESS_EMPTIES")
	if err != nil || mgZone == nil {
		t.Fatalf("zone SYN_PRESS_EMPTIES: %v", err)
	}
	pos, err := db.GetNodeByName("PEB_001")
	if err != nil || pos == nil {
		t.Fatalf("position PEB_001: %v", err)
	}
	if pos.ParentID == nil || *pos.ParentID != mgZone.ID {
		t.Fatalf("PEB_001 parent = %v, want the zone itself (%d) — a position hangs off the group, not a lane",
			pos.ParentID, mgZone.ID)
	}

	// The row, written through the same save the settings modal uses so a seeded
	// group and a hand-configured one are the same rows.
	k, err := db.GetKanban(mgZone.ID)
	if err != nil || k == nil {
		t.Fatalf("SYN_PRESS_EMPTIES has no kanbans row: %v", err)
	}
	if !k.Strict || k.StationUID != "edge1.line1" {
		t.Errorf("SYN_PRESS_EMPTIES kanban = %+v, want strict, station edge1.line1, overflow SYN_SM_Stamp", k)
	}
	sources, err := db.ListKanbanSources(mgZone.ID)
	if err != nil {
		t.Fatalf("ListKanbanSources: %v", err)
	}
	if len(sources) != 1 || sources[0].SourceNodeName != "SYN_SM_Stamp" || sources[0].Rank != 1 {
		t.Errorf("SYN_PRESS_EMPTIES sources = %+v, want SYN_SM_Stamp at rank 1", sources)
	}
	if got := db.GetNodeProperty(mgZone.ID, "overflow_destination"); got != "" {
		t.Errorf("SYN_PRESS_EMPTIES overflow_destination property = %q; a kanban holds its overflow on its row", got)
	}

	levels, err := db.ListKanbanLevels(mgZone.ID)
	if err != nil {
		t.Fatalf("ListKanbanLevels: %v", err)
	}
	if len(levels) != 2 {
		t.Fatalf("kanban levels = %d, want the fixture's mixed level of 2 lines", len(levels))
	}
	byCode := map[string]int{}
	for _, l := range levels {
		byCode[l.BinTypeCode] = l.Want
	}
	if byCode["STANDARD"] != 2 || byCode["STANDARD-SM"] != 1 {
		t.Errorf("kanban level = %v, want STANDARD:2 STANDARD-SM:1", byCode)
	}

	// SUPPORTS RESOLVE FROM PROCESS TO NODE at seed time — the spec says PRESS-1,
	// the table holds the positions that process's claim names: its node and the
	// one paired with it, where the empty lands. Same resolution the settings
	// modal does at save, and for the same reason: Core cannot read an Edge claim
	// when it has to decide anything.
	sup, err := db.ListKanbanSupports(mgZone.ID)
	if err != nil {
		t.Fatalf("ListKanbanSupports: %v", err)
	}
	if len(sup) != 2 || sup[0].ProcessNodeName != "PLN_001" || sup[1].ProcessNodeName != "PLN_002" {
		t.Fatalf("kanban supports = %+v, want the two positions PRESS-1's claim names (PLN_001, PLN_002)", sup)
	}

	// Idempotent: a second run must not error or duplicate.
	if err := seedCore(db, plant, map[string]int64{}); err != nil {
		t.Fatalf("seedCore re-run (idempotency): %v", err)
	}
	levels, err = db.ListKanbanLevels(mgZone.ID)
	if err != nil {
		t.Fatalf("ListKanbanLevels after re-seed: %v", err)
	}
	if len(levels) != 2 {
		t.Errorf("kanban levels after re-seed = %d, want 2 (upsert, not insert)", len(levels))
	}
	sup, err = db.ListKanbanSupports(mgZone.ID)
	if err != nil {
		t.Fatalf("ListKanbanSupports after re-seed: %v", err)
	}
	if len(sup) != 2 {
		t.Errorf("kanban supports after re-seed = %d, want 2 (replace, not append)", len(sup))
	}
}

// seededLoaderGroup asserts a seeded loader stands in the group Core keeps for
// it, through the loader door (brief M eighth answers, N10): a synthetic group
// named name, the one the loader's row names, holding exactly the windows.
func seededLoaderGroup(t *testing.T, db *store.DB, l *store.Loader, name string, windows ...string) {
	t.Helper()
	if l.GroupNodeID == nil {
		t.Fatalf("%s keeps no group: the seed did not go through the loader door", l.Name)
	}
	g, err := db.GetNode(*l.GroupNodeID)
	if err != nil || g == nil || g.Name != name || !g.IsSynthetic {
		t.Fatalf("%s's group = %+v (err %v), want the synthetic group %s", l.Name, g, err, name)
	}
	kids, err := db.ListChildNodes(g.ID)
	if err != nil {
		t.Fatalf("%s's children: %v", name, err)
	}
	got := map[string]bool{}
	for _, k := range kids {
		got[k.Name] = true
	}
	if len(got) != len(windows) {
		t.Fatalf("%s holds %v, want %v", name, got, windows)
	}
	for _, w := range windows {
		if !got[w] {
			t.Fatalf("%s holds %v, want %v", name, got, windows)
		}
	}
}
