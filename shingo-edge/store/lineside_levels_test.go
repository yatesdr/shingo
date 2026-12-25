package store

import (
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// lineside_levels_test.go: ListLinesideLevels's gates, one test each. Whether
// a seat reports, what part it names and which piles it sums each read their
// own fact rather than the claim pointer (active_claim_id).

// linesideFixture builds one process running one style that consumes at one
// node, plus the node's runtime row. Returns the ids the tests steer with.
func linesideFixture(t *testing.T, db *DB, coreNode string) (processID, styleID, nodeID, claimID int64) {
	t.Helper()
	processID, err := db.CreateProcess("LS-"+coreNode, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: coreNode, Code: "C-" + coreNode,
		Name: coreNode, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err = db.CreateStyle("LS-STYLE-"+coreNode, "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err = upsertClaimRetiredMode(t, db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: coreNode, Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeManualSwap, PayloadCode: "REQUESTED-PART", UOPCapacity: 500, OutboundDestination: "OUT",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	return processID, styleID, nodeID, claimID
}

// bindCarrier puts a carrier on the node with a count, without saying what it
// is — the identity is the thing under test and each case sets it explicitly.
func bindCarrier(t *testing.T, db *DB, nodeID, claimID, binID int64, uop int) {
	t.Helper()
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &binID, 1, uop), "bind carrier")
}

func levelFor(t *testing.T, db *DB, coreNode string) *LinesideLevel {
	t.Helper()
	levels, err := db.ListLinesideLevels()
	testutil.MustNoErr(t, err, "list lineside levels")
	for i := range levels {
		if levels[i].CoreNodeName == coreNode {
			return &levels[i]
		}
	}
	return nil
}

// TestListLinesideLevels_ReportsTheCarrierNotTheClaim pins that the row names
// the carrier's part when the claim names another.
//
// Scar: at Springfield the row took its part from the claim pointer, which a
// changeover moves whether or not a carrier moves. For three days a seat
// reported a part of which none existed plant-wide, against a carrier of
// another part; with the part as Core's join key, that suppressed the running
// part's replenishment and dropped it from the correction the feed then made.
func TestListLinesideLevels_ReportsTheCarrierNotTheClaim(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_007")
	bindCarrier(t, db, nodeID, claimID, 15, 7032)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "SYN-PART01E.06", true, "delivery"), "record carrier")

	got := levelFor(t, db, "ALN_007")
	if got == nil {
		t.Fatal("no row for ALN_007 — a bound carrier with an established identity must report")
	}
	if got.PayloadCode != "SYN-PART01E.06" {
		t.Errorf("PayloadCode = %q, want SYN-PART01E.06. REQUESTED-PART means the report went "+
			"back to reading the claim, which is the incident: a part number of which zero "+
			"existed plant-wide, shipped against a carrier holding 7032 of something else.",
			got.PayloadCode)
	}
	if !got.PayloadKnown {
		t.Error("PayloadKnown = false for an identity a delivery envelope established")
	}
	if got.BinUOP != 7032 || got.BinCount != 1 {
		t.Errorf("BinUOP/BinCount = %d/%d, want 7032/1", got.BinUOP, got.BinCount)
	}
}

// TestListLinesideLevels_UnknownIdentityIsFlagged pins that a carrier nobody
// identified comes back flagged unknown, with no fallback to the claim's part.
// The row still comes back so the reporter can name what it withholds.
func TestListLinesideLevels_UnknownIdentityIsFlagged(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_002")
	bindCarrier(t, db, nodeID, claimID, 21, 400)

	got := levelFor(t, db, "ALN_002")
	if got == nil {
		t.Fatal("no row at all — the reporter needs the row to know it is withholding one")
	}
	if got.PayloadKnown {
		t.Error("PayloadKnown = true for a carrier no envelope and no person ever named")
	}
	if got.PayloadCode == "REQUESTED-PART" {
		t.Error("PayloadCode fell back to the claim. There is no safe guess here: the fallback " +
			"is what shipped a part number nobody established, keyed as a primary key on Core.")
	}
}

// TestListLinesideLevels_KnownEmptyCarrierIsNotTheRequestedPart pins that a
// carrier known to be empty comes back known with no part, not as zero of the
// claim's part; the reporter ships it bound with no part.
func TestListLinesideLevels_KnownEmptyCarrierIsNotTheRequestedPart(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_004")
	bindCarrier(t, db, nodeID, claimID, 22, 0)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "", true, "operator"), "record empty carrier")

	got := levelFor(t, db, "ALN_004")
	if got == nil {
		t.Fatal("no row for a node with a bound carrier")
	}
	if !got.PayloadKnown {
		t.Error("PayloadKnown = false — the operator cleared this carrier and can see it is empty")
	}
	if got.PayloadCode != "" {
		t.Errorf("PayloadCode = %q, want empty. An empty carrier holds no part, and naming the "+
			"claim's part here reports zero on-hand of a part that may be sitting in a bucket.",
			got.PayloadCode)
	}
}

// TestListLinesideLevels_ExistenceFollowsConfigNotThePointer pins that whether
// a seat reports follows the running style's claim. The fixture aims
// active_claim_id at a produce claim of a style nobody runs; the row still
// describes the seat as the running style configures it.
func TestListLinesideLevels_ExistenceFollowsConfigNotThePointer(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	processID, _, nodeID, claimID := linesideFixture(t, db, "ALN_009")
	otherStyle, err := db.CreateStyle("LS-RETIRED", "", processID)
	testutil.MustNoErr(t, err, "create other style")
	// A produce claim on a style the process is not running, for the pointer.
	otherClaim, err := upsertClaimRetiredMode(t, db, processes.NodeClaimInput{
		StyleID: otherStyle, CoreNodeName: "ALN_009", Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeManualSwap, PayloadCode: "STALE-PART", UOPCapacity: 500, OutboundDestination: "OUT",
	})
	testutil.MustNoErr(t, err, "upsert other claim")
	bindCarrier(t, db, nodeID, claimID, 30, 120)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "REAL-PART", true, "delivery"), "record carrier")
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &otherClaim, 120), "aim the pointer at the stale claim")

	got := levelFor(t, db, "ALN_009")
	if got == nil {
		t.Fatal("the node dropped out of the report because a pointer moved. The running style " +
			"still consumes here; that is what decides whether there is anything to say.")
	}
	if got.PayloadCode != "REAL-PART" {
		t.Errorf("PayloadCode = %q, want REAL-PART", got.PayloadCode)
	}
}

// TestListLinesideLevels_EmptySlotIsListedEmpty pins that a seat with nothing
// bound and no pile is a row: no carrier, 0 in it, 0 in the pile, and not the
// count the departed carrier left on the runtime row. Leaving it out would
// make an empty seat read as one the Edge does not run.
func TestListLinesideLevels_EmptySlotIsListedEmpty(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_011")
	bindCarrier(t, db, nodeID, claimID, 44, 250)
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "clear bin pointer")

	got := levelFor(t, db, "ALN_011")
	if got == nil {
		t.Fatal("no row for a seat the running style consumes at")
	}
	if got.BinID != nil || got.BinCount != 0 || got.BinUOP != 0 || got.BucketQty != 0 {
		t.Errorf("got %+v, want no carrier, 0, 0 (250 is the departed carrier's count)", got)
	}
}

// TestListLinesideLevels_BucketWithoutBinReportsZeroBinUOP pins that a seat
// whose carrier left reports its pile and a bin count of 0:
// remaining_uop_cached is the departed carrier's number until the next
// delivery overwrites it.
func TestListLinesideLevels_BucketWithoutBinReportsZeroBinUOP(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_013")
	bindCarrier(t, db, nodeID, claimID, 41, 640)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "REAL-PART", true, "delivery"), "record carrier")
	if _, err := db.CaptureLinesideBucket(nodeID, "REAL-PART", 90); err != nil {
		t.Fatalf("capture bucket: %v", err)
	}
	// The carrier goes. The count it left behind stays on the row.
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "clear bin pointer")

	got := levelFor(t, db, "ALN_013")
	if got == nil {
		t.Fatal("no row — the bucket still holds parts at this node")
	}
	if got.BinCount != 0 {
		t.Errorf("BinCount = %d, want 0", got.BinCount)
	}
	if got.BinUOP != 0 {
		t.Errorf("BinUOP = %d, want 0. 640 is the departed carrier's count; a count with no "+
			"carrier behind it is not inventory.", got.BinUOP)
	}
	if got.BucketQty != 90 {
		t.Errorf("BucketQty = %d, want 90 — the parts are pulled to lineside and still there", got.BucketQty)
	}
}

// TestListLinesideLevels_BucketOfAnotherPartIsNotSummedIn pins that the pile
// term sums the carrier's part only, and that another part's pile adds no
// second row for the seat.
func TestListLinesideLevels_BucketOfAnotherPartIsNotSummedIn(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_015")
	bindCarrier(t, db, nodeID, claimID, 51, 300)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "REAL-PART", true, "delivery"), "record carrier")
	if _, err := db.CaptureLinesideBucket(nodeID, "REAL-PART", 25); err != nil {
		t.Fatalf("capture matching bucket: %v", err)
	}
	if _, err := db.CaptureLinesideBucket(nodeID, "SOME-OTHER-PART", 400); err != nil {
		t.Fatalf("capture foreign bucket: %v", err)
	}

	// One node, one row: Core keys on (node, payload), so a second row would
	// report an on-hand for a part this carrier is not.
	levels, err := db.ListLinesideLevels()
	testutil.MustNoErr(t, err, "list")
	var rows []LinesideLevel
	for _, l := range levels {
		if l.CoreNodeName == "ALN_015" {
			rows = append(rows, l)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows for ALN_015, want 1: %+v", len(rows), rows)
	}
	got := &rows[0]
	if got.BucketQty != 25 {
		t.Errorf("BucketQty = %d, want 25. 425 means the foreign part's bucket was summed in "+
			"under REAL-PART's name.", got.BucketQty)
	}
}

// TestListLinesideLevels_StrandedPileIsNotSummedIn pins that the pile term sums
// active piles: a stranded pile of the carrier's part at the seat is left out.
func TestListLinesideLevels_StrandedPileIsNotSummedIn(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "SYN-SEAT-16")
	bindCarrier(t, db, nodeID, claimID, 61, 300)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "REAL-PART", true, "delivery"), "record carrier")
	if _, err := db.CaptureLinesideBucket(nodeID, "REAL-PART", 25); err != nil {
		t.Fatalf("capture active pile: %v", err)
	}
	// A stranded pile of the same part, left by an earlier cutover.
	if _, err := db.DB.Exec(`INSERT INTO node_lineside_bucket
		(node_id, payload_code, qty, state) VALUES (?, 'REAL-PART', 400, 'stranded')`,
		nodeID); err != nil {
		t.Fatalf("seed stranded pile: %v", err)
	}

	got := levelFor(t, db, "SYN-SEAT-16")
	if got == nil {
		t.Fatal("no row for the seat")
	}
	if got.BucketQty != 25 {
		t.Errorf("BucketQty = %d, want 25. 425 means the stranded pile was summed in.", got.BucketQty)
	}
}

// upsertClaimRetiredMode upserts a claim with a swap mode the allowlist
// refuses (manual_swap), by upserting placeholders and rewriting the columns:
// the legacy row shape the read paths still meet until the Edge takes Core's
// loader sync, which quarantines it (Engine.SetCoreLoaders). The engine's
// tests carry the same helper (shingo-edge/engine/legacy_claim_seed_test.go);
// store cannot import it.
func upsertClaimRetiredMode(t *testing.T, db *DB, in processes.NodeClaimInput) (int64, error) {
	t.Helper()
	want := in
	in.SwapMode = protocol.SwapModeSequential // placeholders to pass the allowlist
	in.InboundSource, in.OutboundDestination = "SEED-SRC", "SEED-DST"
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	if err != nil {
		return id, err
	}
	_, err = db.DB.Exec(`UPDATE style_node_claims SET swap_mode=?, inbound_source=?, outbound_destination=? WHERE id=?`,
		string(want.SwapMode), want.InboundSource, want.OutboundDestination, id)
	return id, err
}

// TestListLinesideLevels_OneStatementForEverySeat pins the read at one
// statement for three seats, each with a carrier, an identity and a pile, so
// every joined term is in play. A statement per seat would be one per row per
// report on a Pi whose store is a single SQLite connection.
func TestListLinesideLevels_OneStatementForEverySeat(t *testing.T) {
	t.Parallel()
	db, counter, err := OpenCounting(filepath.Join(t.TempDir(), "levels.db"))
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { db.Close() })
	for i, node := range []string{"ALN_020", "ALN_021", "ALN_022"} {
		_, _, nodeID, claimID := linesideFixture(t, db, node)
		bindCarrier(t, db, nodeID, claimID, int64(60+i), 100+i)
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-A", true, "delivery"), "record carrier")
		if _, err := db.CaptureLinesideBucket(nodeID, "PART-A", 5); err != nil {
			t.Fatalf("capture bucket: %v", err)
		}
	}

	counter.Reset()
	levels, err := db.ListLinesideLevels()
	testutil.MustNoErr(t, err, "list")
	if len(levels) != 3 {
		t.Fatalf("got %d rows, want 3: %+v", len(levels), levels)
	}
	if got := counter.Count(); got != 1 {
		t.Errorf("ListLinesideLevels issued %d statements for 3 seats, want 1", got)
	}
}

// TestListLinesideLevels_StatesTheLogHead pins that every row carries the
// station log's head as the counts were read, by the head's own reader
// (stationlog.Head): a live row, never a history era's, however high its id.
func TestListLinesideLevels_StatesTheLogHead(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeA, claimA := linesideFixture(t, db, "ALN_HEAD_A")
	_, _, nodeB, _ := linesideFixture(t, db, "ALN_HEAD_B")
	bindCarrier(t, db, nodeA, claimA, 71, 40)
	if _, err := db.CaptureLinesideBucket(nodeB, "PART-A", 5); err != nil {
		t.Fatalf("capture bucket: %v", err)
	}
	_, err := db.DB.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (?, 999999, ?, '{}')`,
		protocol.LogEraReadingsHistory, protocol.LogKindReading)
	testutil.MustNoErr(t, err, "a history row above every live id")
	head, err := stationlog.Head(db.DB)
	testutil.MustNoErr(t, err, "the head")
	if head.Era < 1 || head.ID < 1 {
		t.Fatalf("the fixture wrote no live log row: head %+v", head)
	}
	levels, err := db.ListLinesideLevels()
	testutil.MustNoErr(t, err, "list")
	if len(levels) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(levels), levels)
	}
	for _, l := range levels {
		if l.LogEra != head.Era || l.LogID != head.ID {
			t.Errorf("%s states the head as (%d, %d), want (%d, %d)", l.CoreNodeName, l.LogEra, l.LogID, head.Era, head.ID)
		}
	}
}

// TestRetireNode_TakesThePilesWithIt pins that no pile read names a retired
// node: lineside.ListKeys leaves out its rows and lineside.Level does not sum
// them, so the boot resend asks Core to mirror no level for the retired cell.
func TestRetireNode_TakesThePilesWithIt(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, _ := linesideFixture(t, db, "ALN_RETIRE")
	if _, err := db.CaptureLinesideBucket(nodeID, "REAL-PART", 70); err != nil {
		t.Fatalf("capture bucket: %v", err)
	}

	testutil.MustNoErr(t, db.DeleteProcessNode(nodeID), "retire node")

	keys, err := db.ListLinesidePileKeys()
	testutil.MustNoErr(t, err, "list pile keys")
	for _, k := range keys {
		if k.NodeID == nodeID {
			t.Errorf("key %+v still names the retired node — the boot resend would ask Core to "+
				"mirror a level for a cell that no longer exists", k)
		}
	}
	level, err := db.LinesidePileLevel("ALN_RETIRE", "REAL-PART", "active")
	testutil.MustNoErr(t, err, "read level")
	if level != 0 {
		t.Errorf("level = %d, want 0 — the retired node's stock is not stock at the core name", level)
	}
}

// TestRetireNode_DeletesThePileRowsAndKeepsTheNode pins the two writes of
// processes.DeleteNode no reader shows. It deletes the node's
// node_lineside_bucket rows: the retire is an UPDATE, so the table's ON DELETE
// CASCADE never fires, and the pile reads already skip a retired node, so
// TestRetireNode_TakesThePilesWithIt stays green without the delete. And it
// keeps the process_nodes row, retired, for the changeover history that names it.
//
// Scar: a removed position was once hard-deleted. Springfield's Edge then held
// changeover node tasks whose node row was gone, under changeovers that all
// survived: a past changeover opened with the part that said what each node was
// to do missing.
func TestRetireNode_DeletesThePileRowsAndKeepsTheNode(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, _ := linesideFixture(t, db, "ALN_RETIRE_ROWS")
	if _, err := db.CaptureLinesideBucket(nodeID, "REAL-PART", 70); err != nil {
		t.Fatalf("capture bucket: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM node_lineside_bucket WHERE node_id=?`, nodeID); n == 0 {
		t.Fatalf("fixture: no pile row for the node")
	}

	testutil.MustNoErr(t, db.DeleteProcessNode(nodeID), "retire node")

	if n := count(t, db, `SELECT COUNT(*) FROM node_lineside_bucket WHERE node_id=?`, nodeID); n != 0 {
		t.Errorf("%d pile rows survive the retire: DeleteNode deletes them in its transaction, no cascade does", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM process_nodes WHERE id=? AND deleted_at IS NOT NULL`, nodeID); n != 1 {
		t.Errorf("the node row is not kept retired: changeover history names it, so DeleteNode sets deleted_at")
	}
}

// TestRetireNode_ACartBound: a position retired with a cart bound to its
// seat. DeleteNode keeps the seat's runtime row, the cart's pointer and count
// with it, so the lift still flushes the count and leaves the seat; a seat
// with nothing bound loses its runtime row (the second node).
//
// Scar: DeleteNode deleted the runtime row whatever was bound, and the cart's
// count went with it.
func TestRetireNode_ACartBound(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, _, nodeID, claimID := linesideFixture(t, db, "ALN_RETIRE_CART")
	_, _, emptyID, _ := linesideFixture(t, db, "ALN_RETIRE_EMPTY")
	bindCarrier(t, db, nodeID, claimID, 7701, 40)

	testutil.MustNoErr(t, db.DeleteProcessNode(nodeID), "retire node")
	testutil.MustNoErr(t, db.DeleteProcessNode(emptyID), "retire the empty node")

	if n := count(t, db, `SELECT COUNT(*) FROM process_node_runtime_states WHERE process_node_id=?
		AND active_bin_id = 7701 AND remaining_uop_cached = 40`, nodeID); n != 1 {
		t.Errorf("the retired node keeps %d runtime rows holding bin 7701 at 40, want its one", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM process_node_runtime_states WHERE process_node_id=?`, emptyID); n != 0 {
		t.Errorf("the retired node with nothing bound keeps %d runtime rows, want none", n)
	}
}
