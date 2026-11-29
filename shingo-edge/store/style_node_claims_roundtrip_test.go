package store

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// claimEditorBody is the request body the claim editor sent: every field the
// modal owned a control for, and nothing else — processes.js's claimBody /
// claimToBody, expressed in Go so the round-trip is testable without a browser.
//
// THE EDITOR IS GONE (U9d took the three-tab page and processes.js with it).
// The /api/style-node-claims routes went with Generate (pick-a-part U6). What
// survives is the store's write: these pin what UpsertStyleNodeClaim does with
// a body of this shape, which is the store's door, not a page's.
//
// The three columns it does NOT carry — sequence, keep_staged_node,
// auto_reorder — are the point. The editor has no control for any
// of them, so it must not be able to change them.
func claimEditorBody(c *processes.NodeClaim) processes.NodeClaimInput {
	return processes.NodeClaimInput{
		StyleID:               c.StyleID,
		CoreNodeName:          c.CoreNodeName,
		Role:                  c.Role,
		SwapMode:              c.SwapMode,
		PayloadCode:           c.PayloadCode,
		AllowedPayloadCodes:   c.AllowedPayloadCodes,
		UOPCapacity:           c.UOPCapacity,
		ReorderPoint:          c.ReorderPoint,
		LinesideSoftThreshold: c.LinesideSoftThreshold,
		InboundStaging:        c.InboundStaging,
		OutboundStaging:       c.OutboundStaging,
		InboundSource:         c.InboundSource,
		OutboundDestination:   c.OutboundDestination,
		ReuseCompatibleBins:   c.ReuseCompatibleBins,
		AutoPush:              c.AutoPush,
		StrictPack:            c.StrictPack,
		PackTolerancePct:      c.PackTolerancePct,
		PairedCoreNode:        c.PairedCoreNode,
		AutoConfirm:           c.AutoConfirm,
		// Round 3: the editor owns the marks' control, so the body carries them.
		ChangeoverEvacNodes: &c.ChangeoverEvacNodes,
		// Round 4: the Routing fieldset owns both, so the body carries them.
		KeyRoute: &c.KeyRoute,
		KeyTask:  &c.KeyTask,
	}
}

// TestUpsertStyleNodeClaim_EditorSaveIsANoOp is the characterization test for
// the save-stomp.
//
// fetch -> claimEditorBody -> save -> fetch must be the identity on EVERY
// persisted column. Before the pointer contract it was not: updateClaim wrote
// all 22 columns unconditionally, so the ones the editor does not send were
// reset on every save of an unrelated field — board order to 0, both flags to
// false. An engineer changing an
// inbound source silently reordered the board.
//
// Distinctive non-default values throughout, so a column that gets reset says
// so instead of coincidentally matching its zero value.
func TestUpsertStyleNodeClaim_EditorSaveIsANoOp(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	processID, err := db.CreateProcess("RT-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := db.CreateStyle("RT-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")

	seed := processes.NodeClaimInput{
		StyleID:               styleID,
		CoreNodeName:          "RT-NODE",
		Role:                  protocol.ClaimRoleProduce,
		SwapMode:              protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:           "PART-RT",
		AllowedPayloadCodes:   []string{"PART-RT", "PART-RT2"},
		UOPCapacity:           720,
		ReorderPoint:          37,
		LinesideSoftThreshold: 12,
		InboundStaging:        "RT-IN-STAGE",
		OutboundStaging:       "RT-OUT-STAGE",
		InboundSource:         "RT-EMPTIES",
		OutboundDestination:   "RT-MARKET",
		ReuseCompatibleBins:   true,
		AutoPush:              true,
		StrictPack:            true,
		PackTolerancePct:      7,
		PairedCoreNode:        "RT-NODE-B",
		AutoConfirm:           true,
		// A new column is not done until something reads it back and asserts on
		// the value. Distinctive: both positions, the back one first (not the
		// order the claim names them in).
		ChangeoverEvacNodes: domain.Ptr([]string{"RT-NODE-B", "RT-NODE"}),
		// Pointer-typed and NOT sent by the editor body below, so an editor
		// save must leave it alone: it describes the press's hardware.
		RefillBy: domain.Ptr(protocol.RefillByIndexRobot),
		// Round 4: distinctive on both counts — a TWO-point route so a
		// truncation shows, and in an order that is not sorted, so a store
		// that treated the route as a set would say so.
		KeyRoute: domain.Ptr([]string{"RT-AISLE-B", "RT-AISLE-A"}),
		KeyTask:  domain.Ptr("unload"),
		// The ones the editor never sends, seeded to values that are NOT the
		// zero value, so a stomp is visible.
		Sequence:    domain.Ptr(7),
		AutoReorder: domain.Ptr(true),
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, seed)
	testutil.MustNoErr(t, err, "seed claim")
	setLegacyKeepStaged(t, db, claimID)

	before, err := db.GetStyleNodeClaim(claimID)
	testutil.MustNoErr(t, err, "fetch before")

	// The editor round-trip: fetch, map to the body it sends, save.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, claimEditorBody(before)); err != nil {
		t.Fatalf("editor save: %v", err)
	}

	after, err := db.GetStyleNodeClaim(claimID)
	testutil.MustNoErr(t, err, "fetch after")

	// Column by column, named, so a failure says WHICH one moved.
	for _, c := range []struct {
		col         string
		before, got any
	}{
		{"role", before.Role, after.Role},
		{"swap_mode", before.SwapMode, after.SwapMode},
		{"payload_code", before.PayloadCode, after.PayloadCode},
		{"uop_capacity", before.UOPCapacity, after.UOPCapacity},
		{"reorder_point", before.ReorderPoint, after.ReorderPoint},
		{"auto_reorder", before.AutoReorder, after.AutoReorder},
		{"inbound_staging", before.InboundStaging, after.InboundStaging},
		{"outbound_staging", before.OutboundStaging, after.OutboundStaging},
		{"inbound_source", before.InboundSource, after.InboundSource},
		{"outbound_destination", before.OutboundDestination, after.OutboundDestination},
		{"keep_staged_node", before.KeepStagedNode, after.KeepStagedNode},
		{"paired_core_node", before.PairedCoreNode, after.PairedCoreNode},
		{"auto_confirm", before.AutoConfirm, after.AutoConfirm},
		{"sequence", before.Sequence, after.Sequence},
		{"lineside_soft_threshold", before.LinesideSoftThreshold, after.LinesideSoftThreshold},
		{"reuse_compatible_bins", before.ReuseCompatibleBins, after.ReuseCompatibleBins},
		{"auto_push", before.AutoPush, after.AutoPush},
		{"strict_pack", before.StrictPack, after.StrictPack},
		{"pack_tolerance_pct", before.PackTolerancePct, after.PackTolerancePct},
		{"refill_by", before.RefillBy, after.RefillBy},
	} {
		if c.before != c.got {
			t.Errorf("%s changed across an editor save: %v -> %v (the editor owns no control for it)",
				c.col, c.before, c.got)
		}
	}
	if len(after.AllowedPayloadCodes) != len(before.AllowedPayloadCodes) {
		t.Errorf("allowed_payload_codes changed: %v -> %v", before.AllowedPayloadCodes, after.AllowedPayloadCodes)
	}
	if strings.Join(after.ChangeoverEvacNodes, ",") != strings.Join(before.ChangeoverEvacNodes, ",") {
		t.Errorf("changeover_evac_nodes changed across an editor save: %v -> %v",
			before.ChangeoverEvacNodes, after.ChangeoverEvacNodes)
	}

	// And the seeded values really were distinctive — a test that seeded zeros
	// would pass no matter what updateClaim did.
	// The round-3 columns must have taken too, or their assertions above are
	// comparing two blanks and proving nothing.
	if len(before.ChangeoverEvacNodes) != 2 {
		t.Fatalf("round-3 seed did not take: positions=%v", before.ChangeoverEvacNodes)
	}
	if !before.IndexRobotFetches() {
		t.Fatal("round-4 seed did not take: refill_by is Robot 1, so its no-op assertion proves nothing")
	}
	if strings.Join(before.KeyRoute, ",") != "RT-AISLE-B,RT-AISLE-A" || before.KeyTask != "unload" {
		t.Fatalf("round-4 key-route seed did not take (order included): route=%v task=%q",
			before.KeyRoute, before.KeyTask)
	}
	if strings.Join(after.KeyRoute, ",") != strings.Join(before.KeyRoute, ",") {
		t.Errorf("key_route changed across an editor save: %v -> %v", before.KeyRoute, after.KeyRoute)
	}
	if after.KeyTask != before.KeyTask {
		t.Errorf("key_task changed across an editor save: %q -> %q", before.KeyTask, after.KeyTask)
	}
	if before.Sequence != 7 || !before.AutoReorder || before.KeepStagedNode == "" {
		t.Fatalf("seed did not take, so this test proves nothing: seq=%d autoReorder=%v keepStagedNode=%q",
			before.Sequence, before.AutoReorder, before.KeepStagedNode)
	}
}

// setLegacyKeepStaged names a keep-staged node behind the store's back, so
// "absent means untouched" is tested on a stored name whichever door wrote it.
func setLegacyKeepStaged(t *testing.T, db *DB, claimID int64) {
	t.Helper()
	// On the claim's inbound staging: keep staged is a switch on it (owner,
	// 2026-11-28; claimrules.KeptSpotRefused), so a spot of its own would
	// refuse every later save of the row.
	_, err := db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node=inbound_staging WHERE id=?`, claimID)
	testutil.MustNoErr(t, err, "set keep_staged_node")
}

// A writer that DOES speak about them still changes them. "Absent means
// untouched" must not become "unchangeable" — the replenishment admin page and
// the board reorder both depend on being able to write them.
func TestUpsertStyleNodeClaim_ExplicitOptionalFieldsStillWrite(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	processID, err := db.CreateProcess("RT2-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := db.CreateStyle("RT2-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")

	base := processes.NodeClaimInput{
		StyleID:      styleID,
		CoreNodeName: "RT2-NODE",
		Role:         protocol.ClaimRoleConsume,
		// A press-index cell: its row USES the index-robot flip this test
		// writes explicitly below; single_robot's row refuses it at the store
		// since flowspec D4.
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PairedCoreNode:      "RT2-B",
		PayloadCode:         "PART-RT2",
		InboundStaging:      "RT2-IN",
		OutboundStaging:     "RT2-OUT",
		OutboundDestination: "RT2-DEST",
		Sequence:            domain.Ptr(3),
		AutoReorder:         domain.Ptr(true),
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, base)
	testutil.MustNoErr(t, err, "seed claim")
	setLegacyKeepStaged(t, db, claimID)

	upd := base
	upd.Sequence = domain.Ptr(9)
	upd.AutoReorder = domain.Ptr(false)
	upd.KeepStagedNode = domain.Ptr("")
	upd.RefillBy = domain.Ptr(protocol.RefillByIndexRobot)
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, upd); err != nil {
		t.Fatalf("explicit update: %v", err)
	}

	after, err := db.GetStyleNodeClaim(claimID)
	testutil.MustNoErr(t, err, "fetch after")
	if after.Sequence != 9 {
		t.Errorf("sequence = %d, want 9", after.Sequence)
	}
	if after.AutoReorder {
		t.Error("auto_reorder = true, want false — an explicit false must write")
	}
	if after.KeepStagedNode != "" {
		t.Errorf("keep_staged_node = %q, want blank — an explicit blank must write", after.KeepStagedNode)
	}
	if !after.IndexRobotFetches() {
		t.Error("refill_by = Robot 1, want Robot 2 — an explicit value must write")
	}
}

// TestUpsertStyleNodeClaim_EvacFieldsAreEditable is the other half of the
// round-trip, and the no-op test cannot stand in for it.
//
// That test asserts these columns do not CHANGE across a save. A store that
// stopped writing them on UPDATE entirely would satisfy it perfectly — the
// seeded values would simply sit there. This asserts the opposite direction:
// an editor that CHANGES the selection persists the change. A column is not
// done until something reads back a value it actually wrote.
func TestUpsertStyleNodeClaim_EvacFieldsAreEditable(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	processID, err := db.CreateProcess("EV-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := db.CreateStyle("EV-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")

	base := processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "EV-PRESS",
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "PART-EV",
		OutboundDestination: "EV-MARKET",
		PairedCoreNode:      "EV-PRESS-B",
		ChangeoverEvacNodes: domain.Ptr([]string{"EV-PRESS"}),
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, base)
	testutil.MustNoErr(t, err, "seed claim")

	upd := base
	upd.ChangeoverEvacNodes = domain.Ptr([]string{"EV-PRESS-B", "EV-PRESS"})
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, upd); err != nil {
		t.Fatalf("update: %v", err)
	}

	after, err := db.GetStyleNodeClaim(claimID)
	testutil.MustNoErr(t, err, "fetch after")
	if got := strings.Join(after.ChangeoverEvacNodes, ","); got != "EV-PRESS-B,EV-PRESS" {
		t.Errorf("changeover_evac_nodes = %q, want EV-PRESS-B,EV-PRESS", got)
	}

	// Clearing the selection has to persist too — an empty set is a real
	// answer ("no position blocks the tool"), not an absent one. Under the pointer
	// contract that distinction is expressible: a non-nil pointer to an empty
	// value CLEARS, while nil leaves the stored value alone. Sending nil here
	// would be the writer saying nothing, and would correctly change nothing.
	clr := base
	clr.ChangeoverEvacNodes = domain.Ptr([]string{})
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, clr); err != nil {
		t.Fatalf("clear: %v", err)
	}
	cleared, err := db.GetStyleNodeClaim(claimID)
	testutil.MustNoErr(t, err, "fetch cleared")
	if len(cleared.ChangeoverEvacNodes) != 0 {
		t.Errorf("cleared marks = %v, want none", cleared.ChangeoverEvacNodes)
	}
}

// TestUpsertStyleNodeClaim_ThePairedPickIsStoredAndRead pins the column of the
// owner's fifth answers, rule 2 (changeover_paired_staging, v63): where an
// Index Swap's paired position's new bin waits in a tool change is written,
// read back, left alone by a write that says nothing of it, cleared by one that
// says blank, and carried by a style clone. Its one reader is the tool change
// (engine toolChangeHoldAt, TestToolChange_ThePairedPositionWaitsAtItsPick).
func TestUpsertStyleNodeClaim_ThePairedPickIsStoredAndRead(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	processID, err := db.CreateProcess("PP-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := db.CreateStyle("PP-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	base := processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PP-PRESS", Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: "PART-PP", OutboundDestination: "PP-MARKET",
		PairedCoreNode: "PP-PRESS-B", ChangeoverEvacNodes: domain.Ptr([]string{"PP-PRESS", "PP-PRESS-B"}),
		ChangeoverPairedStaging: domain.Ptr("PP-STAGE"),
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, base)
	testutil.MustNoErr(t, err, "seed claim")
	read := func(what string) string {
		t.Helper()
		c, err := db.GetStyleNodeClaim(claimID)
		testutil.MustNoErr(t, err, "fetch "+what)
		return c.ChangeoverPairedStaging
	}
	if got := read("inserted"); got != "PP-STAGE" {
		t.Errorf("inserted: changeover_paired_staging = %q, want PP-STAGE", got)
	}
	silent := base
	silent.ChangeoverPairedStaging = nil
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, silent)
	testutil.MustNoErr(t, err, "silent update")
	if got := read("after a silent write"); got != "PP-STAGE" {
		t.Errorf("a write that says nothing of it: changeover_paired_staging = %q, want PP-STAGE kept", got)
	}
	clone, err := db.CloneStyle(domain.CoreNodeKinds{}, styleID, "PP-CLONE", "", "")
	testutil.MustNoErr(t, err, "clone")
	claims, err := db.ListStyleNodeClaims(clone)
	testutil.MustNoErr(t, err, "clone's claims")
	if len(claims) != 1 || claims[0].ChangeoverPairedStaging != "PP-STAGE" {
		t.Errorf("the clone's claims %+v, want PP-PRESS with changeover_paired_staging PP-STAGE", claims)
	}
	blank := base
	blank.ChangeoverPairedStaging = domain.Ptr("")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, blank)
	testutil.MustNoErr(t, err, "clearing update")
	if got := read("cleared"); got != "" {
		t.Errorf("a write that says blank: changeover_paired_staging = %q, want none", got)
	}
}

// A new claim still gets its defaults: absent means untouched only on UPDATE,
// because only UPDATE has a prior value to leave alone.
func TestUpsertStyleNodeClaim_InsertDefaultsForAbsentOptionals(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	processID, err := db.CreateProcess("RT3-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := db.CreateStyle("RT3-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")

	mk := func(node string) int64 {
		id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID:             styleID,
			CoreNodeName:        node,
			Role:                protocol.ClaimRoleConsume,
			SwapMode:            protocol.SwapModeSingleRobot,
			PayloadCode:         "PART-RT3",
			InboundStaging:      "RT3-IN",
			OutboundStaging:     "RT3-OUT",
			OutboundDestination: "RT3-DEST",
		})
		testutil.MustNoErr(t, err, "create claim "+node)
		return id
	}
	firstID, secondID := mk("RT3-A"), mk("RT3-B")

	first, err := db.GetStyleNodeClaim(firstID)
	testutil.MustNoErr(t, err, "fetch first")
	second, err := db.GetStyleNodeClaim(secondID)
	testutil.MustNoErr(t, err, "fetch second")

	if first.Sequence != 1 || second.Sequence != 2 {
		t.Errorf("sequences = %d, %d; want 1, 2 — an absent sequence takes the next free board slot",
			first.Sequence, second.Sequence)
	}
	if first.AutoReorder || first.KeepStagedNode != "" {
		t.Errorf("new claim = autoReorder:%v keepStagedNode:%q, want false and blank",
			first.AutoReorder, first.KeepStagedNode)
	}
}
