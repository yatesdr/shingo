//go:build docker

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
	"shingocore/store/stationlog"
)

// A final drop at a seat a station claims enqueues exactly one landing, in the
// transaction that moves the bin, addressed to the claiming station; a drop at
// a storage slot enqueues none. The landing carries the part as known and a
// placement stamp. The fixtures register the claiming station at edgeSchema
// (registerEdgeSchema), though the registered schema decides nothing
// (TestPinH3_TheRegisteredSchemaDoesNotDecideTheLanding).

// The schemas the fixtures register: the floor's (v0.19.0), and one below
// where a v0.19.0 Core sent landings. Nothing in this Core reads either.
const edgeSchema, belowLandingSchema = 59, 19

// registerEdgeSchema records station in edge_registry at schema version v, as
// its register message would (edge_registry.schema_version, v137).
func registerEdgeSchema(t *testing.T, db *store.DB, station string, v int) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO edge_registry (station_uid, schema_version) VALUES ($1, $2)
		ON CONFLICT (station_uid) DO UPDATE SET schema_version = EXCLUDED.schema_version`, station, v)
	testutil.MustNoErr(t, err, "register the station's schema")
}

func landingsFor(t *testing.T, db *store.DB, binID int64) []struct {
	Dst string
	L   protocol.BinLanded
} {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type=$1 ORDER BY id`,
		"data."+protocol.SubjectBinLanded)
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()
	var out []struct {
		Dst string
		L   protocol.BinLanded
	}
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&data), "decode data")
		var l protocol.BinLanded
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &l), "decode landing")
		if l.BinID == binID {
			out = append(out, struct {
				Dst string
				L   protocol.BinLanded
			}{env.Dst.Station, l})
		}
	}
	return out
}

// TestPinH2_AFinalDropAtAClaimedSeatEnqueuesOneLandingToTheClaimingStation
// pins one outbox row in the move's transaction, addressed by the claims
// mirror, not to every Edge.
func TestPinH2_AFinalDropAtAClaimedSeatEnqueuesOneLandingToTheClaimingStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)

	const station = "edge-h2.line"
	_, err := db.ReplacePlantClaimsFromStation("proc-h2", station,
		[]plantclaims.StyleRow{{ProcessID: "proc-h2", StyleID: "style-h2", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: "proc-h2", StyleID: "style-h2", CoreNodeName: sd.LineNode.Name,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", UOPCapacity: 100}}, nil, 0)
	testutil.MustNoErr(t, err, "mirror: the station claims the line seat")
	registerEdgeSchema(t, db, station, edgeSchema)

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-H2-SEAT", "PART-A", 80)
	order := createTestOrder(t, db, sd.LineNode.ID)
	claimBinForTest(t, db, bin.ID, order.ID)
	testutil.MustNoErr(t, binSvc.MoveToTransit(bin.ID), "the lift")
	_, err = binSvc.ApplyArrival(bin.ID, sd.LineNode.ID, false, nil, order.ID)
	testutil.MustNoErr(t, err, "the final drop")

	got := landingsFor(t, db, bin.ID)
	if len(got) != 1 {
		t.Fatalf("landings = %d, want exactly 1", len(got))
	}
	l := got[0]
	if l.Dst != station {
		t.Errorf("landing addressed to %q, want the claiming station %q", l.Dst, station)
	}
	if l.L.CoreNodeName != sd.LineNode.Name || l.L.Count != 80 {
		t.Errorf("landing = node %q count %d, want %q/80", l.L.CoreNodeName, l.L.Count, sd.LineNode.Name)
	}
	if l.L.PayloadCode != "PART-A" || !l.L.PayloadKnown {
		t.Errorf("landing part = %q known=%v, want PART-A known (H.1)", l.L.PayloadCode, l.L.PayloadKnown)
	}
	if l.L.Epoch != binEpoch(t, db, bin.ID) {
		t.Errorf("landing generation = %d, want the bin's %d", l.L.Epoch, binEpoch(t, db, bin.ID))
	}
	if l.L.PlacedSeq <= 0 {
		t.Errorf("landing placement = seq %d, want a stamp (D10)", l.L.PlacedSeq)
	}
	if l.L.OrderUUID == "" {
		t.Error("landing carries no order uuid")
	}
}

// TestPinH2_ADropAtAStorageSlotEnqueuesNoLanding: a drop at a storage slot is
// not a seat, so no landing is sent.
func TestPinH2_ADropAtAStorageSlotEnqueuesNoLanding(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-H2-STOR", "PART-A", 80)
	order := createTestOrder(t, db, sd.StorageNode.ID)
	claimBinForTest(t, db, bin.ID, order.ID)
	testutil.MustNoErr(t, binSvc.MoveToTransit(bin.ID), "the lift")
	_, err := binSvc.ApplyArrival(bin.ID, sd.StorageNode.ID, false, nil, order.ID)
	testutil.MustNoErr(t, err, "the drop at storage")

	if got := landingsFor(t, db, bin.ID); len(got) != 0 {
		t.Errorf("landings at a storage slot = %d, want 0", len(got))
	}
}

// groupSeats is a node group's two direct children on a plant with two Edges:
// Published, which station A publishes as a position (a loader window or home
// standing in a group, as A's plant.claims report puts it in the mirror), and
// Unclaimed, which no station claims or publishes (a storage slot). Two Edges,
// so a child wrongly read as a seat nobody claims shows as the last arm (one
// row to each Edge) rather than passing as "sent to the only Edge". The
// fixture is written through db; the door under test runs on cdb, which counts
// its statements (store.OpenCounting).
type groupSeats struct {
	db, cdb              *store.DB
	counter              *store.QueryCounter
	sd                   *testdb.StandardData
	a, b                 string
	published, unclaimed *nodes.Node
}

func newGroupSeats(t *testing.T, label string) *groupSeats {
	t.Helper()
	db, cfg := testdb.OpenWithConfig(t)
	sd := testdb.SetupStandardData(t, db)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "the counting db")
	t.Cleanup(func() { cdb.Close() })
	gid, err := db.CreateNodeGroup(label + "-GRP")
	testutil.MustNoErr(t, err, "the group")
	g := &groupSeats{db: db, cdb: cdb, counter: counter, sd: sd,
		a: "edge-" + label + "-a.line", b: "edge-" + label + "-b.line",
		published: &nodes.Node{Name: label + "-W1", Enabled: true, ParentID: &gid},
		unclaimed: &nodes.Node{Name: label + "-S1", Enabled: true, ParentID: &gid}}
	testutil.MustNoErr(t, db.CreateNode(g.published), "the published child")
	testutil.MustNoErr(t, db.CreateNode(g.unclaimed), "the child nobody claims")
	registerEdgeSchema(t, db, g.a, edgeSchema)
	registerEdgeSchema(t, db, g.b, edgeSchema)
	_, err = db.ReplacePlantClaimsFromStation("LOADER-"+label, g.a,
		[]plantclaims.StyleRow{{ProcessID: "LOADER-" + label, StyleID: "LOADER-" + label + "-RUN", IsActive: true}},
		nil, []string{g.published.Name}, 0)
	testutil.MustNoErr(t, err, "mirror: station a publishes the group's child as a position")
	return g
}

// groupChild is one of a group's two children as a pin of the seat asks it: the
// node, whether it is a seat (a station publishes it), and what one call there
// costs in statements.
type groupChild struct {
	name   string
	node   *nodes.Node
	seat   bool
	budget int64
}

// TestPinH3_ALandingInAGroupGoesToTheStationPublishingTheChild: a final drop
// at a group's child that a station publishes is a landing at a seat, one row
// to that station; at the child nobody claims it is storage, no row and no
// last arm (the storage-slot guard). The not-a-seat judgement is
// helpers.NodeNotASeatSQL's: an NGRP child is storage only when no station
// claims or publishes it (plantclaims.ClaimingStationsSQL, the rows the
// landing's own address read reads). Budgets, exact: 14 at the other child
// (the drop's 12, the read of its nodes and the bin's pin, Moves.PinTx), 18 at
// the published one (those 14, the address read, the outbox row, its
// station's lock and the placement row).
func TestPinH3_ALandingInAGroupGoesToTheStationPublishingTheChild(t *testing.T) {
	t.Parallel()
	g := newGroupSeats(t, "syn-seat-land")
	svc := NewBinService(g.cdb, announcingService(g.cdb))
	for _, c := range []groupChild{
		{name: "published child", node: g.published, seat: true, budget: 18},
		{name: "child nobody claims", node: g.unclaimed, seat: false, budget: 14},
	} {
		bin := createTestBin(t, g.db, g.sd.StorageNode.ID, c.node.Name+"-BIN", "PART-A", 80)
		order := createTestOrder(t, g.db, c.node.ID)
		claimBinForTest(t, g.db, bin.ID, order.ID)
		testutil.MustNoErr(t, svc.MoveToTransit(bin.ID), c.name+": the lift")
		g.counter.Reset()
		_, err := svc.ApplyArrival(bin.ID, c.node.ID, false, nil, order.ID)
		testutil.MustNoErr(t, err, c.name+": the final drop")
		cost, why := g.counter.Count(), testutil.StatementBreakdown(g.counter.Statements())
		got := landingsFor(t, g.db, bin.ID)
		dsts := make([]string, 0, len(got))
		for _, l := range got {
			dsts = append(dsts, l.Dst)
		}
		if c.seat && !slices.Equal(dsts, []string{g.a}) {
			t.Errorf("%s %s: landings to %q, want exactly one, to the publishing station %q", c.name, c.node.Name, dsts, g.a)
		}
		if !c.seat && len(dsts) != 0 {
			t.Errorf("%s %s: landings to %q, want none (storage, not the last arm)", c.name, c.node.Name, dsts)
		}
		if cost != c.budget {
			t.Errorf("%s %s: the final drop cost %d statements, want exactly %d\n%s", c.name, c.node.Name, cost, c.budget, why)
		}
	}
}

// TestPinH2_TwoArrivalsGetIncreasingPlacementStamps: the stamp is a Core
// sequence, monotonic per Core, so a seat refuses an older landing.
func TestPinH2_TwoArrivalsGetIncreasingPlacementStamps(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	_, err := db.ReplacePlantClaimsFromStation("proc-h2b", "edge-h2b.line",
		[]plantclaims.StyleRow{{ProcessID: "proc-h2b", StyleID: "s", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: "proc-h2b", StyleID: "s", CoreNodeName: sd.LineNode.Name,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A"}}, nil, 0)
	testutil.MustNoErr(t, err, "mirror")
	registerEdgeSchema(t, db, "edge-h2b.line", edgeSchema)

	var seqs []int64
	for _, label := range []string{"BIN-H2-SEQ-1", "BIN-H2-SEQ-2"} {
		bin := createTestBin(t, db, sd.StorageNode.ID, label, "PART-A", 10)
		order := createTestOrder(t, db, sd.LineNode.ID)
		claimBinForTest(t, db, bin.ID, order.ID)
		testutil.MustNoErr(t, binSvc.MoveToTransit(bin.ID), "lift")
		_, err := binSvc.ApplyArrival(bin.ID, sd.LineNode.ID, false, nil, order.ID)
		testutil.MustNoErr(t, err, "drop")
		got := landingsFor(t, db, bin.ID)
		if len(got) != 1 {
			t.Fatalf("%s: landings = %d, want 1", label, len(got))
		}
		seqs = append(seqs, got[0].L.PlacedSeq)
		testutil.MustNoErr(t, binSvc.MoveToTransit(bin.ID), "clear the seat for the next")
	}
	if seqs[1] <= seqs[0] {
		t.Errorf("placement stamps %v, want increasing", seqs)
	}
}

// TestPinH3_TheRegisteredSchemaDoesNotDecideTheLanding: the station a landing
// is addressed to gets the landing whatever schema it last registered (a
// register that could not read its own reports none), for a mid-order
// set-down and a final drop alike.
func TestPinH3_TheRegisteredSchemaDoesNotDecideTheLanding(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)

	const station = "edge-h7.line"
	_, err := db.ReplacePlantClaimsFromStation("proc-h7", station,
		[]plantclaims.StyleRow{{ProcessID: "proc-h7", StyleID: "s", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: "proc-h7", StyleID: "s", CoreNodeName: sd.LineNode.Name,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A"}}, nil, 0)
	testutil.MustNoErr(t, err, "mirror")
	registerEdgeSchema(t, db, station, belowLandingSchema)

	// A mid-order set-down at the seat.
	mid := createTestBin(t, db, sd.StorageNode.ID, "BIN-H7-MID", "PART-A", 30)
	midOrder := createTestOrder(t, db, sd.StorageNode.ID)
	claimBinForTest(t, db, mid.ID, midOrder.ID)
	testutil.MustNoErr(t, binSvc.MoveToTransit(mid.ID), "lift")
	_, err = binSvc.ApplyIntermediateStore(mid.ID, sd.LineNode.ID, true, nil, midOrder.ID)
	testutil.MustNoErr(t, err, "set-down")
	if got := landingsFor(t, db, mid.ID); len(got) != 1 || got[0].Dst != station {
		t.Errorf("landings = %v, want exactly one, to %q (addressed, not broadcast)", got, station)
	}

	// The seat cleared; a final drop there.
	testutil.MustNoErr(t, binSvc.MoveToTransit(mid.ID), "the set-down bin leaves")
	final := createTestBin(t, db, sd.StorageNode.ID, "BIN-H7-FINAL", "PART-A", 40)
	finalOrder := createTestOrder(t, db, sd.LineNode.ID)
	claimBinForTest(t, db, final.ID, finalOrder.ID)
	testutil.MustNoErr(t, binSvc.MoveToTransit(final.ID), "lift")
	_, err = binSvc.ApplyArrival(final.ID, sd.LineNode.ID, true, nil, finalOrder.ID)
	testutil.MustNoErr(t, err, "final drop")
	if got := landingsFor(t, db, final.ID); len(got) != 1 || got[0].Dst != station {
		t.Errorf("landings = %v, want exactly one, to %q (addressed, not broadcast)", got, station)
	}
}

// ── The last arm ──
//
// A seat no station's mirror row claims, reached with no order station: an
// admin move onto a loader or FG seat (the Edge's publisher skips manual_swap
// claims, so those seats are not in the mirror). The landing goes to the
// plant's only Edge, or to every Edge when there are several, each addressed.

// unclaimedSeat is a parentless, untyped node no mirror row names: a loader or
// FG seat as Core's tables see it (a seat, not storage).
func unclaimedSeat(t *testing.T, db *store.DB, name string) *nodes.Node {
	t.Helper()
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create the seat")
	return n
}

// TestPinD19_AnAdminMoveOntoAnUnclaimedSeatReachesThePlantsOnlyEdge — one
// Edge: exactly one landing, addressed to it.
func TestPinD19_AnAdminMoveOntoAnUnclaimedSeatReachesThePlantsOnlyEdge(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-d19a.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seat := unclaimedSeat(t, db, "LDR-D19A-SEAT")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-D19A", "PART-A", 60)
	_, err := binSvc.MoveByHand(bin, seat.ID)
	testutil.MustNoErr(t, err, "the admin move onto the loader seat")

	got := landingsFor(t, db, bin.ID)
	if len(got) != 1 || got[0].Dst != edge {
		dsts := make([]string, len(got))
		for i, g := range got {
			dsts[i] = g.Dst
		}
		t.Fatalf("landings = %v, want exactly one, to the plant's only Edge %q: a seat no station "+
			"claims, reached with no order station, reached nobody", dsts, edge)
	}
	if got[0].L.CoreNodeName != seat.Name || got[0].L.Count != 60 {
		t.Errorf("landing = node %q count %d, want %q/60", got[0].L.CoreNodeName, got[0].L.Count, seat.Name)
	}
}

// TestMoveByHand_TellsTheNodeItLeftWithTheMovesStamp: a hand move from seat A
// to seat B writes, in its own transaction, the landing at B and the Released
// for A, broadcast, carrying the landing's placement stamp. Moved back, the
// landing at A is stamped after that Released, which is what lets the Edge
// refuse it there if it arrives late (the Edge's
// TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain).
func TestMoveByHand_TellsTheNodeItLeftWithTheMovesStamp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-rl.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seatA, seatB := ownedSeat(t, db, "SEAT-RL-A", edge), ownedSeat(t, db, "SEAT-RL-B", edge)
	bin := createTestBin(t, db, seatA.ID, "BIN-RL", "PART-A", 60)

	move := func(to *nodes.Node) (landingSeq int64, released protocol.UOPAdjustment, dst string) {
		t.Helper()
		fresh, err := db.GetBin(bin.ID)
		testutil.MustNoErr(t, err, "read the bin")
		before := len(outboxAdjustments(t, db, bin.ID))
		_, err = binSvc.MoveByHand(fresh, to.ID)
		testutil.MustNoErr(t, err, "the hand move to "+to.Name)
		landings := landingsFor(t, db, bin.ID)
		if len(landings) == 0 || landings[len(landings)-1].L.CoreNodeName != to.Name {
			t.Fatalf("no landing at %s after the move", to.Name)
		}
		adjs, dsts := outboxAdjustments(t, db, bin.ID), adjustmentDsts(t, db, bin.ID)
		if len(adjs) != before+1 {
			t.Fatalf("the move wrote %d adjustments, want 1: the Released, in the move's transaction", len(adjs)-before)
		}
		return landings[len(landings)-1].L.PlacedSeq, adjs[len(adjs)-1], dsts[len(dsts)-1]
	}

	toB, relA, dstA := move(seatB)
	if !relA.Released || relA.CoreNodeName != seatA.Name || relA.BinID != bin.ID || dstA != protocol.StationBroadcast {
		t.Errorf("the move's adjustment is %+v to %q, want the Released of bin %d from %s, broadcast",
			relA, dstA, bin.ID, seatA.Name)
	}
	if toB == 0 || relA.PlacedSeq != toB {
		t.Errorf("the Released carries stamp %d, want the move's own, %d (the landing at %s)", relA.PlacedSeq, toB, seatB.Name)
	}

	toA, relB, _ := move(seatA)
	if relB.CoreNodeName != seatB.Name || relB.PlacedSeq != toA {
		t.Errorf("moved back, the Released is %+v, want from %s at the landing's stamp %d", relB, seatB.Name, toA)
	}
	if toA <= relA.PlacedSeq {
		t.Errorf("the landing back at %s is stamped %d, not after the Released that left it (%d): "+
			"a late copy of that Released could not be told from the move that ends this stay",
			seatA.Name, toA, relA.PlacedSeq)
	}
}

// TestMoveByHand_AReleasedThatCannotBeWrittenRefusesTheMove: the Released is
// written in the move's transaction, so an outbox that refuses it refuses the
// move: the bin stays where it was and no landing is written.
//
// Scar: sent after the commit, a failed Released was logged with the bin
// moved and the seat it left never told.
func TestMoveByHand_AReleasedThatCannotBeWrittenRefusesTheMove(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-rf.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seatA, seatB := ownedSeat(t, db, "SEAT-RF-A", edge), ownedSeat(t, db, "SEAT-RF-B", edge)
	bin := createTestBin(t, db, seatA.ID, "BIN-RF", "PART-A", 60)
	_, err := db.Exec(`CREATE FUNCTION refuse_adjustments() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'outbox fault: %', NEW.msg_type; END $$`)
	testutil.MustNoErr(t, err, "the fault's function")
	_, err = db.Exec(`CREATE TRIGGER refuse_adjustments BEFORE INSERT ON outbox FOR EACH ROW
		WHEN (NEW.msg_type = 'data.` + protocol.SubjectUOPAdjustment + `') EXECUTE FUNCTION refuse_adjustments()`)
	testutil.MustNoErr(t, err, "the fault's trigger")

	if _, err := binSvc.MoveByHand(bin, seatB.ID); err == nil {
		t.Fatal("the move succeeded with its Released refused, want it refused with it")
	}
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read the bin")
	if got.NodeID == nil || *got.NodeID != seatA.ID {
		t.Errorf("the bin is at %v, want still at %s (%d): the move and its Released commit together", got.NodeID, seatA.Name, seatA.ID)
	}
	if n := len(landingsFor(t, db, bin.ID)); n != 0 {
		t.Errorf("%d landing(s) written by a refused move, want none", n)
	}
}

// TestPinD19_AnAdminMoveOntoAnUnclaimedSeatReachesEveryEdge — two Edges: a
// landing to each.
func TestPinD19_AnAdminMoveOntoAnUnclaimedSeatReachesEveryEdge(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	edges := []string{"edge-d19b.line1", "edge-d19b.line2"}
	for _, e := range edges {
		registerEdgeSchema(t, db, e, edgeSchema)
	}
	seat := unclaimedSeat(t, db, "FG-D19B-SEAT")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-D19B", "PART-A", 60)
	_, err := binSvc.MoveByHand(bin, seat.ID)
	testutil.MustNoErr(t, err, "the admin move onto the FG seat")

	var dsts []string
	for _, g := range landingsFor(t, db, bin.ID) {
		dsts = append(dsts, g.Dst)
	}
	if len(dsts) != 2 || dsts[0] == dsts[1] || !slices.Contains(dsts, edges[0]) || !slices.Contains(dsts, edges[1]) {
		t.Fatalf("landings to %v, want one to each of %v", dsts, edges)
	}
}

// TestPinD19_EveryEdgeOnTheLastArmGetsTheLanding: on the last arm every Edge
// is sent the landing, addressed, whatever schema it last registered.
func TestPinD19_EveryEdgeOnTheLastArmGetsTheLanding(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const newEdge, oldEdge = "edge-d19c.new", "edge-d19c.old"
	registerEdgeSchema(t, db, newEdge, edgeSchema)
	registerEdgeSchema(t, db, oldEdge, belowLandingSchema)
	seat := unclaimedSeat(t, db, "LDR-D19C-SEAT")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-D19C", "PART-A", 60)
	_, err := binSvc.MoveByHand(bin, seat.ID)
	testutil.MustNoErr(t, err, "the admin move")

	got := landingsFor(t, db, bin.ID)
	to := map[string]int{}
	for _, l := range got {
		to[l.Dst]++
	}
	if len(got) != 2 || to[newEdge] != 1 || to[oldEdge] != 1 {
		t.Errorf("landings = %v, want one to %q and one to %q", got, newEdge, oldEdge)
	}
}

// TestPinD19_AnAdminMoveOntoStorageStillReachesNobody — the last arm is for
// seats: a storage slot is still not sent (a guard; green before and after).
func TestPinD19_AnAdminMoveOntoStorageStillReachesNobody(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	registerEdgeSchema(t, db, "edge-d19d.line", edgeSchema)
	registerEdgeSchema(t, db, "edge-d19d.old", belowLandingSchema)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-D19D", "PART-A", 60)
	_, err := binSvc.MoveByHand(bin, sd.StorageNode.ID)
	testutil.MustNoErr(t, err, "the admin move onto storage")

	if got := landingsFor(t, db, bin.ID); len(got) != 0 {
		t.Errorf("landings at a storage slot = %d, want 0", len(got))
	}
}

// TestReseat_ReAnnouncesTheCarrierToTheAsker — the reseat ask
// (protocol.AskReseat): Core re-announces the carrier standing at the node to
// the asking station alone, through the landing (count, generation, part, a
// fresh placement stamp), and binds nothing itself; a repeat re-announces it
// under a newer stamp. A node with no carrier answers not landed and sends
// nothing; a name Core has no node for is refused, never answered as empty.
func TestReseat_ReAnnouncesTheCarrierToTheAsker(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-reseat.line"
	claimSeat(t, db, "PROC-RESEAT", station, sd.LineNode.Name)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-RESEAT", "PART-A", 37)
	r, err := binSvc.Reseat(station, sd.LineNode.Name, nil)
	testutil.MustNoErr(t, err, "reseat")
	if !r.Landed {
		t.Fatal("a carrier at the node: landed = false, want true")
	}
	got := landingsFor(t, db, bin.ID)
	if len(got) != 1 {
		t.Fatalf("landings = %d, want exactly 1", len(got))
	}
	l := got[0]
	if l.Dst != station || l.L.CoreNodeName != sd.LineNode.Name || l.L.Count != 37 ||
		l.L.PayloadCode != "PART-A" || !l.L.PayloadKnown || l.L.Epoch != binEpoch(t, db, bin.ID) || l.L.PlacedSeq <= 0 {
		t.Errorf("landing = %+v to %q, want bin %d at %s, count 37, PART-A known, the bin's generation, a stamp, to %q",
			l.L, l.Dst, bin.ID, sd.LineNode.Name, station)
	}

	_, err = binSvc.Reseat(station, sd.LineNode.Name, nil)
	testutil.MustNoErr(t, err, "reseat again")
	if again := landingsFor(t, db, bin.ID); len(again) != 2 || again[1].L.PlacedSeq <= l.L.PlacedSeq {
		t.Errorf("a repeat: landings %+v, want a second under a newer stamp", again)
	}

	var before int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&before), "count outbox")
	r, err = binSvc.Reseat(station, sd.StorageNode.Name, nil)
	testutil.MustNoErr(t, err, "reseat an empty node")
	var after int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&after), "count outbox")
	if r.Landed || after != before {
		t.Errorf("an empty node: landed = %v, outbox rows %d → %d; want false and none", r.Landed, before, after)
	}

	if _, err := binSvc.Reseat(station, "NO-SUCH-NODE", nil); !errors.Is(err, ErrReseatUnknownNode) {
		t.Errorf("an unknown name: err = %v, want ErrReseatUnknownNode", err)
	}
}

// TestReseat_DoesNotReadACartALiftIsMoving: a robot's lift of cart B off the
// node is in an open transaction when its claiming station asks the reseat.
// The reseat must wait for the lift, then answer from what it left: no cart,
// and no landing for B, which the seat would bind while B rides the robot. The
// lift is Lift's store writer (LiftBinToTransitTx), held open by the test; the
// wait is read from Postgres's lock waiters, never a timer. The first reseat,
// before the lift, shows the fixture's landing for B is sent.
func TestReseat_DoesNotReadACartALiftIsMoving(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-reseat-lift.line"
	claimSeat(t, db, "PROC-RESEAT-LIFT", station, sd.LineNode.Name)
	registerEdgeSchema(t, db, station, edgeSchema)
	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-RESEAT-LIFT", "PART-A", 37)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "the transit node")
	lockWaiters := func() int {
		var n int
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n), "lock waiters")
		return n
	}

	r, err := binSvc.Reseat(station, sd.LineNode.Name, nil)
	testutil.MustNoErr(t, err, "the reseat before the lift")
	if before := landingsFor(t, db, bin.ID); !r.Landed || len(before) != 1 {
		t.Fatalf("before the lift: landed = %v, landings for B %d; want true and 1", r.Landed, len(before))
	}

	lift, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the lift")
	defer func() { _ = lift.Rollback() }()
	l, err := db.LiftBinToTransitTx(lift, bin.ID, transit.ID, time.Now().UTC())
	testutil.MustNoErr(t, err, "the lift's UPDATE")
	if !l.Moved {
		t.Fatal("the lift moved nothing")
	}

	type answer struct {
		landed bool
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		r, err := binSvc.Reseat(station, sd.LineNode.Name, nil)
		answered <- answer{r.Landed, err}
	}()
	var got *answer
	testutil.EventuallyWithInterval(t, 5*time.Millisecond, 10*time.Second, func() bool {
		select {
		case a := <-answered:
			got = &a
			return true
		default:
			return lockWaiters() == 1
		}
	})
	if got != nil {
		t.Errorf("the reseat answered (landed = %v, err = %v) while the lift of bin %d was open: it read the node "+
			"with no row lock, so it saw the cart the lift is moving", got.landed, got.err, bin.ID)
	}
	testutil.MustNoErr(t, lift.Commit(), "commit the lift")
	if got == nil {
		select {
		case a := <-answered:
			got = &a
		case <-time.After(10 * time.Second):
			t.Fatal("the reseat did not answer within 10 s of the lift's commit")
		}
	}
	testutil.MustNoErr(t, got.err, "the reseat during the lift")
	if got.landed {
		t.Errorf("the reseat during the lift answered landed: bin %d left the node with the lift", bin.ID)
	}
	if after := landingsFor(t, db, bin.ID); len(after) != 1 {
		t.Errorf("landings for bin %d = %d, want the one before the lift: the reseat during the lift announced a "+
			"cart the robot carries", bin.ID, len(after))
	}
}

// TestReseat_ASharedNodeAnswersNotYours: two stations claim the node and a cart
// stands there. A landing at such a node goes to nobody unless its order's
// station is one of the two (landingStations), so two seats never bind and
// count one cart. A reseat has no order, so station A's reseat must send no
// landing, to A or to anyone; A is answered that the cart is not its to bind.
func TestReseat_ASharedNodeAnswersNotYours(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const a, b = "edge-reseat-a.line", "edge-reseat-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "SEAT-RESEAT-SHARED")
	claimSeat(t, db, "PROC-RESEAT-A", a, seat.Name)
	claimSeatBeforeOneStation(t, db, "PROC-RESEAT-B", b, seat.Name)
	bin := createTestBin(t, db, seat.ID, "BIN-RESEAT-SHARED", "PART-A", 37)
	addr, err := db.ResolveLandingAddress(db.DB, seat.Name, 0)
	testutil.MustNoErr(t, err, "the landing's address")
	if sts := landingStations(addr); len(addr.Claiming) != 2 || len(sts) != 0 {
		t.Fatalf("the fixture: %d claimants, a landing with no order goes to %v; want 2 and nobody",
			len(addr.Claiming), sts)
	}

	_, err = binSvc.Reseat(a, seat.Name, nil)
	testutil.MustNoErr(t, err, "station A's reseat")
	if got := landingsFor(t, db, bin.ID); len(got) != 0 {
		dsts := make([]string, len(got))
		for i, l := range got {
			dsts[i] = l.Dst
		}
		t.Errorf("station A's reseat at a node two stations claim sent landings to %q, want none: the landing's "+
			"rule addresses nobody there", dsts)
	}
}

// TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw:
// the seat repair (protocol.AskSeatRepair) sends the cart at the asking seat's
// node as a landing naming what the seat held (BinLanded.Repair), carrying the
// stamp of the placement that put the cart there and drawing none, so it
// outranks no move Core made after it. A seat holding the cart closed is sent
// nothing (its RELEASE closed it); one holding it open is sent it. The reseat
// (an older Edge) draws a fresh stamp and writes a placement naming the node
// twice, which the next repair carries. A node two stations claim is answered
// not yours; a cart no placement put there goes with no stamp; a node a move
// emptied is answered no cart, with that move's stamp.
func TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-repair.line"
	claimSeat(t, db, "PROC-REPAIR", station, sd.LineNode.Name)
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-REPAIR", "PART-A", 37)
	_, err := binSvc.Move(placedBinAt(t, db, bin.ID), sd.LineNode.ID)
	testutil.MustNoErr(t, err, "the cart set down at the seat")
	placed := placementsOf(t, db, bin.ID)
	if len(placed) != 1 || placed[0].To != sd.LineNode.ID {
		t.Fatalf("the move's placements = %+v, want one onto the seat", placed)
	}
	moved := placed[0].Seq
	n0 := len(landingsFor(t, db, bin.ID))

	stamp := int64(5)
	saw := protocol.SeatSaw{BinID: 999, PlacedSeq: &stamp}
	r, err := binSvc.Reseat(station, sd.LineNode.Name, &saw)
	testutil.MustNoErr(t, err, "the seat repair")
	got := landingsFor(t, db, bin.ID)
	if !r.Landed || r.BinID != bin.ID || r.NotYours || r.PlacedSeq != moved || len(got) != n0+1 {
		t.Fatalf("a seat holding another cart: answered %+v with %d landings, want landed bin %d at stamp %d and "+
			"one landing", r, len(got)-n0, bin.ID, moved)
	}
	l := got[n0]
	if l.Dst != station || l.L.PlacedSeq != moved || l.L.Repair == nil || !l.L.Repair.Same(saw) ||
		l.L.Count != 37 || l.L.Epoch != binEpoch(t, db, bin.ID) || l.L.PayloadCode != "PART-A" || l.L.OrderUUID != "" {
		t.Errorf("the repair's landing = %+v (repair %+v) to %q, want bin %d at count 37, the bin's generation, "+
			"PART-A, no order, the move's stamp %d, naming what the seat saw %+v, to %q", l.L, l.L.Repair, l.Dst,
			bin.ID, moved, saw, station)
	}
	if after := placementsOf(t, db, bin.ID); len(after) != 1 {
		t.Errorf("the repair wrote placements %+v: it draws no stamp and writes none", after)
	}

	closed := protocol.SeatSaw{ClosedBinID: bin.ID}
	r, err = binSvc.Reseat(station, sd.LineNode.Name, &closed)
	testutil.MustNoErr(t, err, "the seat repair of a seat holding the cart closed")
	if !r.Landed || r.BinID != bin.ID || r.PlacedSeq != moved || len(landingsFor(t, db, bin.ID)) != n0+1 {
		t.Errorf("a seat holding the cart closed: answered %+v, %d landings; want landed bin %d at stamp %d and no "+
			"new landing", r, len(landingsFor(t, db, bin.ID))-n0, bin.ID, moved)
	}
	open := protocol.SeatSaw{BinID: bin.ID, PlacedSeq: &stamp}
	r, err = binSvc.Reseat(station, sd.LineNode.Name, &open)
	testutil.MustNoErr(t, err, "the seat repair of a seat holding the cart open")
	if got = landingsFor(t, db, bin.ID); !r.Landed || len(got) != n0+2 || got[n0+1].L.Repair == nil ||
		!got[n0+1].L.Repair.Same(open) || got[n0+1].L.PlacedSeq != moved {
		t.Errorf("a seat holding the cart open: answered %+v, landings %+v; want a second landing at the move's "+
			"stamp %d naming %+v", r, got[n0:], moved, open)
	}
	r, err = binSvc.Reseat(station, sd.LineNode.Name, nil)
	testutil.MustNoErr(t, err, "the reseat of an Edge older than the repair")
	got = landingsFor(t, db, bin.ID)
	if !r.Landed || len(got) != n0+3 || got[n0+2].L.Repair != nil || got[n0+2].L.PlacedSeq <= moved {
		t.Fatalf("the reseat: answered %+v, landings %+v; want a third landing, stamped after %d, with no repair",
			r, got[n0:], moved)
	}
	reseated := got[n0+2].L.PlacedSeq
	want := placementRow{Seq: reseated, Bin: bin.ID, Source: "reseat", From: sd.LineNode.ID, To: sd.LineNode.ID,
		FromStation: station, ToStation: station}
	if after := placementsOf(t, db, bin.ID); len(after) != 2 || after[1] != want {
		t.Errorf("the reseat's placements = %+v, want a second, %+v", after, want)
	}
	r, err = binSvc.Reseat(station, sd.LineNode.Name, &open)
	testutil.MustNoErr(t, err, "the seat repair after the reseat")
	if got = landingsFor(t, db, bin.ID); r.PlacedSeq != reseated || len(got) != n0+4 || got[n0+3].L.PlacedSeq != reseated {
		t.Errorf("the repair after the reseat: answered %+v, landings %+v; want the reseat's stamp %d", r, got[n0:], reseated)
	}

	claimSeatBeforeOneStation(t, db, "PROC-REPAIR-OTHER", "edge-repair-other.line", sd.LineNode.Name)
	r, err = binSvc.Reseat(station, sd.LineNode.Name, &saw)
	testutil.MustNoErr(t, err, "the seat repair at a node two stations claim")
	if !r.NotYours || r.Landed || r.BinID != bin.ID || r.PlacedSeq != 0 || len(landingsFor(t, db, bin.ID)) != n0+4 {
		t.Errorf("a node two stations claim: answered %+v, %d landings; want not yours naming bin %d, no stamp and no "+
			"new landing", r, len(landingsFor(t, db, bin.ID))-n0, bin.ID)
	}

	unplaced := ownedSeat(t, db, "REPAIR-UNPLACED", station)
	other := createTestBin(t, db, unplaced.ID, "BIN-REPAIR-UNPLACED", "PART-A", 12)
	r, err = binSvc.Reseat(station, unplaced.Name, &saw)
	testutil.MustNoErr(t, err, "the seat repair at a node no placement made")
	if got = landingsFor(t, db, other.ID); !r.Landed || r.PlacedSeq != 0 || len(got) != 1 || got[0].L.PlacedSeq != 0 {
		t.Errorf("a cart no placement put at its node: answered %+v, landings %+v; want one landing with no stamp", r, got)
	}

	_, err = binSvc.Move(placedBinAt(t, db, bin.ID), sd.StorageNode.ID)
	testutil.MustNoErr(t, err, "the cart moved off the seat")
	left := placementsOf(t, db, bin.ID)
	r, err = binSvc.Reseat(station, sd.LineNode.Name, &open)
	testutil.MustNoErr(t, err, "the seat repair of a node a move emptied")
	if r.BinID != 0 || r.Landed || r.PlacedSeq != left[len(left)-1].Seq || left[len(left)-1].From != sd.LineNode.ID {
		t.Errorf("a node a move emptied: answered %+v, placements %+v; want no cart, with the stamp of the move off it",
			r, left)
	}
}

// TestSeatRepair_TheClosedCartIsReadFromTheStationsLog: a seat repair at a
// node whose cart the asking seat holds closed sends no landing. For a station
// Core has held a live era for, Core reads the closed cart from its copy
// (station_log), whatever the ask saw: a RELEASE closing the cart there since
// it arrived, its seat's latest cart row still closed; and so after a
// heartbeat with no log, as a log Edge sends while it boots. For one on the
// old stream (an older Edge, no log) it reads the ask's saw.
func TestSeatRepair_TheClosedCartIsReadFromTheStationsLog(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-repair-log.line"
	registerEdgeSchema(t, db, station, edgeSchema)
	claimSeat(t, db, "PROC-REPAIR-LOG", station, sd.LineNode.Name)
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-REPAIR-LOG", "PART-A", 37)
	_, err := binSvc.Move(placedBinAt(t, db, bin.ID), sd.LineNode.ID)
	testutil.MustNoErr(t, err, "the cart set down at the seat")
	next := int64(1)
	ship := func(kind, body string) {
		t.Helper()
		page := stationlog.DecodePage(station, protocol.LogPage{Era: 1, First: next, Rows: []json.RawMessage{
			json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":%q,"body":%s}`, next, kind, body))}})
		res, err := db.ApplyLogPage(page, nil)
		testutil.MustNoErr(t, err, "apply the page")
		if res.Outcome != stationlog.Stored {
			t.Fatalf("the page at row %d was %s", next, res.Outcome)
		}
		next++
	}
	closedSaw := protocol.SeatSaw{ClosedBinID: bin.ID}
	for _, step := range []struct {
		name  string
		setup func()
		saw   protocol.SeatSaw
		sent  bool
	}{
		{"the old stream, the ask saw it closed", func() {}, closedSaw, false},
		{"the old stream, the ask saw nothing", func() {}, protocol.SeatSaw{}, true},
		{"a log station whose copy has no RELEASE, the ask saw it closed", func() {
			setApplied(t, db, station, 1, 0)
			_, err := db.Exec(`UPDATE edge_registry SET log_era = 1, log_head = 0 WHERE station_uid = $1`, station)
			testutil.MustNoErr(t, err, "the station ships its log")
		}, closedSaw, true},
		{"a log station whose copy has the RELEASE, the ask saw nothing", func() {
			ship("release", fmt.Sprintf(`{"seat":7,"node":%q,"cart":%d,"count":30,"close":true,`+
				`"after":{"cart":%d,"closed":true}}`, sd.LineNode.Name, bin.ID, bin.ID))
			ship("draw", fmt.Sprintf(`{"seat":7,"cart":%d,"closed":true,"after":{"cart":%d,"closed":true}}`, bin.ID, bin.ID))
		}, protocol.SeatSaw{}, false},
		{"a log station whose copy has the lift's leave since", func() {
			ship("leave", fmt.Sprintf(`{"seat":7,"cart":%d,"reason":"closed_cart_left","after":{"closed":false}}`, bin.ID))
		}, closedSaw, true},
		{"a log station whose heartbeat carried no log as it boots, the ask saw it closed", func() {
			_, err := db.Exec(`UPDATE edge_registry SET log_era = NULL, log_head = NULL WHERE station_uid = $1`, station)
			testutil.MustNoErr(t, err, "the boot beat")
		}, closedSaw, true},
	} {
		step.setup()
		n0 := len(landingsFor(t, db, bin.ID))
		saw := step.saw
		r, err := binSvc.Reseat(station, sd.LineNode.Name, &saw)
		testutil.MustNoErr(t, err, step.name)
		if sent := len(landingsFor(t, db, bin.ID)) - n0; !r.Landed || r.BinID != bin.ID || (sent == 1) != step.sent || sent > 1 {
			t.Errorf("%s: answered %+v with %d landings, want landed bin %d and a landing sent %t", step.name, r, sent,
				bin.ID, step.sent)
		}
	}
}

// TestSeatRepair_AClosedCartOutlivesTheCopysPurge: Core's purge of a
// station's log (store.PurgeOldStationLog) keeps the rows a seat's closed cart
// is read from (stationlog.HoldsClosed), however old: the RELEASE that closed
// it and the seat's latest cart row, here a count of another cart since. The
// rows around them go. A repair asked after the purge sends no landing.
func TestSeatRepair_AClosedCartOutlivesTheCopysPurge(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-repair-purge.line"
	registerEdgeSchema(t, db, station, edgeSchema)
	claimSeat(t, db, "PROC-REPAIR-PURGE", station, sd.LineNode.Name)
	setApplied(t, db, station, 1, 0)
	_, err := db.Exec(`UPDATE edge_registry SET log_era = 1, log_head = 0 WHERE station_uid = $1`, station)
	testutil.MustNoErr(t, err, "the station ships its log")
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-REPAIR-PURGE", "PART-A", 37)
	_, err = binSvc.Move(placedBinAt(t, db, bin.ID), sd.LineNode.ID)
	testutil.MustNoErr(t, err, "the cart set down at the seat")
	draw := fmt.Sprintf(`{"seat":7,"cart":%d,"closed":true,"after":{"cart":%d,"closed":true}}`, bin.ID, bin.ID)
	var rows []json.RawMessage
	for i, r := range []struct{ kind, body string }{
		{"draw", draw},
		{"release", fmt.Sprintf(`{"seat":7,"node":%q,"cart":%d,"count":30,"close":true,"after":{"cart":%d,"closed":true}}`,
			sd.LineNode.Name, bin.ID, bin.ID)},
		{"draw", draw},
		{"count", fmt.Sprintf(`{"seat":7,"cart":%d,"count":5,"after":{"cart":%d,"closed":true}}`, bin.ID+1000, bin.ID)},
	} {
		rows = append(rows, json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":%q,"body":%s}`, i+1, r.kind, r.body)))
	}
	res, err := db.ApplyLogPage(stationlog.DecodePage(station, protocol.LogPage{Era: 1, First: 1, Rows: rows}), nil)
	testutil.MustNoErr(t, err, "apply the page")
	if res.Outcome != stationlog.Stored {
		t.Fatalf("the page was %s", res.Outcome)
	}
	now := time.Now().UTC()
	_, err = db.Exec(`UPDATE station_log SET applied_at = $2 WHERE station_uid = $1`, station, now.AddDate(0, 0, -91))
	testutil.MustNoErr(t, err, "age the rows")
	purged, err := db.PurgeOldStationLog(90, now)
	testutil.MustNoErr(t, err, "the purge")
	var left []int64
	q, err := db.Query(`SELECT id FROM station_log WHERE station_uid = $1 ORDER BY era, id`, station)
	testutil.MustNoErr(t, err, "read the copy")
	for q.Next() {
		var id int64
		testutil.MustNoErr(t, q.Scan(&id), "a row")
		left = append(left, id)
	}
	testutil.MustNoErr(t, q.Close(), "the rows")
	if purged != 2 || !slices.Equal(left, []int64{2, 4}) {
		t.Errorf("the purge removed %d and left rows %v, want the draws removed and the RELEASE (2) and the count "+
			"since (4) left", purged, left)
	}
	n0 := len(landingsFor(t, db, bin.ID))
	r, err := binSvc.Reseat(station, sd.LineNode.Name, &protocol.SeatSaw{})
	testutil.MustNoErr(t, err, "the repair after the purge")
	if sent := len(landingsFor(t, db, bin.ID)) - n0; !r.Landed || r.BinID != bin.ID || sent != 0 {
		t.Errorf("a repair after a 90-day purge of a seat closed 91 days: answered %+v with %d landings, want "+
			"landed bin %d and none sent: the purge took the rows the closed cart is read from, and the landing "+
			"opens it", r, sent, bin.ID)
	}
}

// TestReseat_ALandingInFlightComesFirst: a cart C set down at the node in an
// open transaction (the placement's statement, which evicts cart B, the one
// standing there, so it holds B's row) when the seat repair asks. The repair
// waits for the placement, so on Core's outbox the placement's landing of C is
// ahead of anything the repair writes, and it answers from what the placement
// left: B has gone, so B is not sent. The next repair answers C, its landing
// after C's own. A concurrent landing precedes the repair or follows it; the
// two never interleave.
func TestReseat_ALandingInFlightComesFirst(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-repair-race.line"
	claimSeat(t, db, "PROC-REPAIR-RACE", station, sd.LineNode.Name)
	registerEdgeSchema(t, db, station, edgeSchema)
	b := createTestBin(t, db, sd.LineNode.ID, "BIN-RACE-B", "PART-A", 37)
	c := createTestBin(t, db, sd.StorageNode.ID, "BIN-RACE-C", "PART-A", 12)
	lockWaiters := func() int {
		var n int
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n), "lock waiters")
		return n
	}
	saw := protocol.SeatSaw{}

	place, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the placement")
	defer func() { _ = place.Rollback() }()
	placed, err := db.PlaceBinTx(place, store.BinPlacement{BinID: c.ID, ToNodeID: sd.LineNode.ID, ReleaseClaim: true})
	testutil.MustNoErr(t, err, "the placement's statement")
	testutil.MustNoErr(t, binSvc.LandingHook(0)(place, placed), "the placement's landing")

	type answer struct {
		r   Reseated
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		r, err := binSvc.Reseat(station, sd.LineNode.Name, &saw)
		answered <- answer{r, err}
	}()
	var got *answer
	testutil.EventuallyWithInterval(t, 5*time.Millisecond, 10*time.Second, func() bool {
		select {
		case a := <-answered:
			got = &a
			return true
		default:
			return lockWaiters() == 1
		}
	})
	if got != nil {
		t.Errorf("the repair answered %+v while the placement holding cart %d's row was open: it read the node "+
			"with no row lock", got.r, b.ID)
	}
	testutil.MustNoErr(t, place.Commit(), "commit the placement")
	if got == nil {
		select {
		case a := <-answered:
			got = &a
		case <-time.After(10 * time.Second):
			t.Fatal("the repair did not answer within 10 s of the placement's commit")
		}
	}
	testutil.MustNoErr(t, got.err, "the repair during the placement")
	if got.r.BinID == b.ID || len(landingsFor(t, db, b.ID)) != 0 {
		t.Errorf("the repair during the placement answered %+v with %d landings of cart %d: it sent a cart the "+
			"placement evicted", got.r, len(landingsFor(t, db, b.ID)), b.ID)
	}

	r, err := binSvc.Reseat(station, sd.LineNode.Name, &saw)
	testutil.MustNoErr(t, err, "the repair after the placement")
	ls := landingsFor(t, db, c.ID)
	if !r.Landed || r.BinID != c.ID || len(ls) != 2 || ls[0].L.Repair != nil || ls[1].L.Repair == nil {
		t.Fatalf("the repair after the placement answered %+v, landings of cart %d %+v; want cart %d, the "+
			"placement's landing and then the repair's", r, c.ID, ls, c.ID)
	}
}

// TestRetire_AtASeatTellsTheNodeItLeft: a retire at a seat writes, in its own
// transaction, the Released of the node the carrier stood at, broadcast as a
// hand move's is, stamped by the retire's own statement, after the landing
// that seated it; a retire off storage tells nobody. The seat is one station
// claims, so the landing that seats the carrier is written and its stamp read.
func TestRetire_AtASeatTellsTheNodeItLeft(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-rt.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seat := ownedSeat(t, db, "SEAT-RT", edge)
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-RT", "PART-A", 60)
	_, err := binSvc.ApplyMultiBinArrival(0, []orders.BinArrivalInstruction{{BinID: bin.ID, ToNodeID: seat.ID}})
	testutil.MustNoErr(t, err, "seat the carrier")
	landings := landingsFor(t, db, bin.ID)
	if len(landings) != 1 {
		t.Fatalf("landings = %d, want 1 seating the carrier", len(landings))
	}

	_, err = binSvc.Retire(bin.ID)
	testutil.MustNoErr(t, err, "the retire")
	adjs, dsts := outboxAdjustments(t, db, bin.ID), adjustmentDsts(t, db, bin.ID)
	if len(adjs) != 1 {
		t.Fatalf("the retire wrote %d adjustments, want 1: the Released of %s", len(adjs), seat.Name)
	}
	if r := adjs[0]; !r.Released || r.CoreNodeName != seat.Name || dsts[0] != protocol.StationBroadcast {
		t.Errorf("the retire's adjustment is %+v to %q, want the Released of %s, broadcast", r, dsts[0], seat.Name)
	}
	if adjs[0].PlacedSeq <= landings[0].L.PlacedSeq {
		t.Errorf("the Released carries stamp %d, want one drawn by the retire, after the landing's %d",
			adjs[0].PlacedSeq, landings[0].L.PlacedSeq)
	}

	stored := createTestBin(t, db, sd.StorageNode.ID, "BIN-RT-STOR", "PART-A", 60)
	_, err = binSvc.Retire(stored.ID)
	testutil.MustNoErr(t, err, "the retire off storage")
	if n := len(outboxAdjustments(t, db, stored.ID)); n != 0 {
		t.Errorf("a retire off storage wrote %d adjustments, want none: no station binds there", n)
	}
}

// TestGhostEviction_TellsTheNodeTheGhostLeft: an arrival at a seat that still
// records another carrier moves that ghost to _TRANSIT, and the placement's
// word carries, beside the newcomer's landing, the Released of the seat for the
// ghost, broadcast, stamped with the placement's own stamp: after the ghost's
// landing and before any landing that could bring it back.
func TestGhostEviction_TellsTheNodeTheGhostLeft(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-gh.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seat := ownedSeat(t, db, "SEAT-GH", edge)
	ghost := createTestBin(t, db, sd.StorageNode.ID, "BIN-GH-OLD", "PART-A", 60)
	_, err := binSvc.ApplyMultiBinArrival(0, []orders.BinArrivalInstruction{{BinID: ghost.ID, ToNodeID: seat.ID}})
	testutil.MustNoErr(t, err, "seat the carrier that becomes the ghost")
	newcomer := createTestBin(t, db, sd.StorageNode.ID, "BIN-GH-NEW", "PART-A", 60)
	evicted, err := binSvc.ApplyMultiBinArrival(0, []orders.BinArrivalInstruction{{BinID: newcomer.ID, ToNodeID: seat.ID}})
	testutil.MustNoErr(t, err, "the arrival onto the recorded seat")
	if !slices.Equal(evicted, []int64{ghost.ID}) {
		t.Fatalf("evicted %v, want the ghost %d", evicted, ghost.ID)
	}
	landed := landingsFor(t, db, newcomer.ID)
	if len(landed) != 1 {
		t.Fatalf("newcomer landings = %d, want 1", len(landed))
	}

	adjs, dsts := outboxAdjustments(t, db, ghost.ID), adjustmentDsts(t, db, ghost.ID)
	if len(adjs) != 1 {
		t.Fatalf("the eviction wrote %d adjustments for the ghost, want 1: the Released of %s", len(adjs), seat.Name)
	}
	if r := adjs[0]; !r.Released || r.CoreNodeName != seat.Name || dsts[0] != protocol.StationBroadcast {
		t.Errorf("the ghost's adjustment is %+v to %q, want the Released of %s, broadcast", r, dsts[0], seat.Name)
	}
	if adjs[0].PlacedSeq != landed[0].L.PlacedSeq {
		t.Errorf("the ghost's Released carries stamp %d, want the placement's own, %d", adjs[0].PlacedSeq, landed[0].L.PlacedSeq)
	}
}

// TestCreate_AtASeatLandsThere: a bin record made at a seat comes to rest there:
// BinService.Create and CreateBatch each write its landing in the create's
// transaction, to the station claiming the seat, with a placement stamp and the
// part as unknown; a bin made at no node lands nowhere.
func TestCreate_AtASeatLandsThere(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const edge = "edge-cr.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seatA, seatB := ownedSeat(t, db, "SEAT-CR-A", edge), ownedSeat(t, db, "SEAT-CR-B", edge)

	one := &domain.Bin{BinTypeID: sd.BinType.ID, Label: "BIN-CR-ONE", NodeID: &seatA.ID, Status: domain.BinStatusAvailable}
	testutil.MustNoErr(t, binSvc.Create(one), "Create at a seat")
	testutil.MustNoErr(t, binSvc.CreateBatch(domain.Bin{BinTypeID: sd.BinType.ID, NodeID: &seatB.ID, Status: domain.BinStatusAvailable},
		"BIN-CR-BATCH", 1), "CreateBatch at a seat")
	batch, err := db.GetBinByLabel("BIN-CR-BATCH")
	testutil.MustNoErr(t, err, "read the batch's bin")
	for _, c := range []struct {
		door string
		bin  int64
		seat *nodes.Node
	}{{"Create", one.ID, seatA}, {"CreateBatch", batch.ID, seatB}} {
		got := landingsFor(t, db, c.bin)
		if len(got) != 1 || got[0].Dst != edge {
			t.Errorf("%s at %s wrote %d landing(s), want one, to %s", c.door, c.seat.Name, len(got), edge)
			continue
		}
		if l := got[0].L; l.CoreNodeName != c.seat.Name || l.PlacedSeq <= 0 || l.PayloadKnown {
			t.Errorf("%s's landing = %+v, want at %s with a stamp and the part unknown", c.door, l, c.seat.Name)
		}
	}

	nowhere := &domain.Bin{BinTypeID: sd.BinType.ID, Label: "BIN-CR-NONE", Status: domain.BinStatusAvailable}
	testutil.MustNoErr(t, binSvc.Create(nowhere), "Create at no node")
	if n := len(landingsFor(t, db, nowhere.ID)); n != 0 {
		t.Errorf("a bin made at no node wrote %d landing(s), want none", n)
	}
}

// TestCreate_EveryBinStartsDeclaredAtZero: each bin a create on Core's pages
// makes (BinService.Create, CreateBatch), at a seat or at no node, is
// declared at 0 in the create's transaction, so its fold starts from a count
// Core knows; at a seat a station claims, that is also the seat's count
// correction, 0, held to send, as every count made at Core there is. An
// admin's load afterwards declares its count as before.
func TestCreate_EveryBinStartsDeclaredAtZero(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const edge = "edge-cr-zero.line"
	registerEdgeSchema(t, db, edge, edgeSchema)
	seatA, seatB := ownedSeat(t, db, "SEAT-CRZ-A", edge), ownedSeat(t, db, "SEAT-CRZ-B", edge)
	one := &domain.Bin{BinTypeID: sd.BinType.ID, Label: "BIN-CRZ-ONE", NodeID: &seatA.ID, Status: domain.BinStatusAvailable}
	testutil.MustNoErr(t, binSvc.Create(one), "Create at a seat")
	testutil.MustNoErr(t, binSvc.CreateBatch(domain.Bin{BinTypeID: sd.BinType.ID, NodeID: &seatB.ID,
		Status: domain.BinStatusAvailable}, "BIN-CRZ-BATCH", 1), "CreateBatch at a seat")
	nowhere := &domain.Bin{BinTypeID: sd.BinType.ID, Label: "BIN-CRZ-NONE", Status: domain.BinStatusAvailable}
	testutil.MustNoErr(t, binSvc.Create(nowhere), "Create at no node")
	batch, err := db.GetBinByLabel("BIN-CRZ-BATCH")
	testutil.MustNoErr(t, err, "read the batch's bin")
	for _, c := range []struct {
		door string
		bin  int64
		seat bool
	}{{"Create at a seat", one.ID, true}, {"CreateBatch at a seat", batch.ID, true}, {"Create at no node", nowhere.ID, false}} {
		f, err := stationlog.Fold(db.DB, c.bin)
		testutil.MustNoErr(t, err, "fold the bin")
		if !f.Declared || f.From.Op != "created" || f.Count != 0 {
			t.Errorf("%s: the bin folds to %+v, want declared at 0 by its creation (op created)", c.door, f)
		}
		var held []string
		rows, err := db.Query(`SELECT kind || '|' || count || '|' || state FROM station_log_corrections
			WHERE cart = $1 ORDER BY id`, c.bin)
		testutil.MustNoErr(t, err, "the bin's corrections")
		for rows.Next() {
			var s string
			testutil.MustNoErr(t, rows.Scan(&s), "a correction")
			held = append(held, s)
		}
		testutil.MustNoErr(t, rows.Close(), "the bin's corrections")
		want := []string{}
		if c.seat {
			want = []string{"count|0|held"}
		}
		if !slices.Equal(held, want) {
			t.Errorf("%s: the bin's corrections are %q, want %q", c.door, held, want)
		}
	}
	thirty := 30
	_, err = manifest.SetFromTemplate(one.ID, sd.Payload.Code, &thirty, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "an admin loads the bin")
	if f, err := stationlog.Fold(db.DB, one.ID); err != nil || !f.Declared || f.From.Op != "set_for_production" ||
		f.Count != 30 {
		t.Errorf("after an admin's load of 30: the bin folds to %+v (%v), want 30 from the load", f, err)
	}
}
