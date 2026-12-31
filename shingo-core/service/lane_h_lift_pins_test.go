//go:build docker

package service

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Unit pins for Core's half of a lift and a release: the bump a release keeps
// when the Edge could not fence it, and the lift's own writes (a lift ends no
// generation). The two-book pins are integration/scenarios/carrier_handoff*_test.go.

func ledgerOps(t *testing.T, db *store.DB, binID int64, op string) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM bin_uop_ledger WHERE bin_id=$1 AND op=$2`,
		binID, op).Scan(&n), "count ledger ops")
	return n
}

// TestRelease_AFencedReleaseBumpsNothingAndMovesTheCursor: a release fenced at
// its station's stream (seq 2, net -6) writes the declared count with no bump
// and no announcement, and moves the station's cursor for the generation to
// the fence, past the seq 1 it held.
func TestRelease_AFencedReleaseBumpsNothingAndMovesTheCursor(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-FENCE", "PART-A", 100)
	order := createTestOrder(t, db, sd.StorageNode.ID)
	claimBinForTest(t, db, bin.ID, order.ID)
	e := binEpoch(t, db, bin.ID)
	cursorAt(t, db, pinStation, bin.ID, e, 1, new(int64(-2)))
	declared := 94
	testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(bin.ID, order.ID, &declared,
		protocol.DispositionReleasePartial, "operator",
		&ReleaseFence{Station: pinStation, ReleaseFence: protocol.ReleaseFence{BinID: bin.ID, Epoch: e, AsOfSeq: 2, AsOfNet: -6,
			AsOfAt: time.Now().UTC()}}),
		"fenced release")
	if got := binEpoch(t, db, bin.ID); got != e {
		t.Fatalf("a fenced release moved delta_epoch %d -> %d; it declares inside the generation", e, got)
	}
	if adj := outboxAdjustments(t, db, bin.ID); len(adj) != 0 {
		t.Errorf("a fenced release announced %d generation(s); it bumps nothing, so it announces nothing", len(adj))
	}
	if got := binRemaining(t, db, bin.ID); got != declared {
		t.Errorf("uop_remaining = %d, want the declared %d", got, declared)
	}
	var seq, net int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT last_seq, applied_net FROM inventory_delta_dedup
		WHERE station_uid = $1 AND scope_kind = $2 AND scope_key = $3 AND epoch = $4`,
		pinStation, protocol.InvDeltaScopeBin, strconv.FormatInt(bin.ID, 10), e).Scan(&seq, &net), "read the cursor")
	if seq != 2 || net != -6 {
		t.Errorf("the cursor = seq %d net %d, want the fence's seq 2 net -6", seq, net)
	}
}

// TestRelease_UnfencedReleaseStillBumps: a release the Edge could not fence
// (no carrier bound, the bound carrier not the released one, a failed
// statement) carries none, and Core keeps the bump and announcement in the
// release's transaction: with no fence there is no other way to stop the
// pre-release deltas landing on the declaration a second time. A fence for a
// generation the bin is no longer at counts as none.
func TestRelease_UnfencedReleaseStillBumps(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	// The announcement is addressed like the landing, so the seat is one
	// pinStation claims.
	claimSeat(t, db, "PROC-NOFENCE", pinStation, sd.LineNode.Name)

	for _, tc := range []struct {
		label string
		fence *ReleaseFence
	}{
		{"BIN-NOFENCE", nil},
		{"BIN-OLDFENCE", &ReleaseFence{Station: pinStation, ReleaseFence: protocol.ReleaseFence{Epoch: -1}}},
	} {
		bin := createTestBin(t, db, sd.LineNode.ID, tc.label, "PART-A", 50)
		order := createTestOrder(t, db, sd.StorageNode.ID)
		claimBinForTest(t, db, bin.ID, order.ID)
		e := binEpoch(t, db, bin.ID)
		if tc.fence != nil {
			tc.fence.BinID = bin.ID
		}
		n := 40
		testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(bin.ID, order.ID, &n,
			protocol.DispositionReleasePartial, "operator", tc.fence), "release")
		if got := binEpoch(t, db, bin.ID); got != e+1 {
			t.Errorf("%s: release left delta_epoch %d -> %d, want a bump (no usable fence)", tc.label, e, got)
		}
		if adj := outboxAdjustments(t, db, bin.ID); len(adj) != 1 || adj[0].Epoch != e+1 {
			t.Errorf("%s: announcements = %+v, want one at epoch %d", tc.label, adj, e+1)
		}
	}
}

// liftPinSeat creates a node a station binds at (a plain line node: not
// synthetic, not storage, no lane parent) and returns its id.
func liftPinSeat(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create "+name)
	return n.ID
}

// TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt: the lift
// reads the landing's not-a-seat judgement (bins.Lift.From), so a lift off a
// group's child a station publishes is a seat lift and writes `lifted`, and a
// lift off the child nobody claims writes none (the storage-slot guard); neither
// ends the bin's generation. Budgets, exact: 6 off the child nobody claims (the
// lift's 5 and the read of the node it leaves, LockMovesTx), 11 off the
// published child (those 6, its station's lock and placement row, the lifted
// ledger row, and the boundary's exception read and write).
func TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt(t *testing.T) {
	t.Parallel()
	g := newGroupSeats(t, "syn-seat-lift")
	svc := NewBinService(g.cdb, announcingService(g.cdb))
	for _, c := range []groupChild{
		{name: "published child", node: g.published, seat: true, budget: 11},
		{name: "child nobody claims", node: g.unclaimed, seat: false, budget: 6},
	} {
		bin := createTestBin(t, g.db, c.node.ID, c.node.Name+"-BIN", "PART-A", 60)
		order := createTestOrder(t, g.db, g.sd.StorageNode.ID)
		claimBinForTest(t, g.db, bin.ID, order.ID)
		e := binEpoch(t, g.db, bin.ID)
		g.counter.Reset()
		_, err := svc.Lift(bin.ID, PickupNotice{Station: g.a, OrderUUID: c.node.Name + "-ORDER", OrderID: order.ID, Location: c.node.Name})
		testutil.MustNoErr(t, err, c.name+": the lift")
		cost, why := g.counter.Count(), testutil.StatementBreakdown(g.counter.Statements())
		want := 0
		if c.seat {
			want = 1
		}
		if n := ledgerOps(t, g.db, bin.ID, audit.OpLifted); n != want {
			t.Errorf("%s %s: lifted rows = %d, want %d (a seat lift writes one)", c.name, c.node.Name, n, want)
		}
		if got := binEpoch(t, g.db, bin.ID); got != e {
			t.Errorf("%s %s: the lift moved delta_epoch %d -> %d; a lift ends no generation", c.name, c.node.Name, e, got)
		}
		if cost != c.budget {
			t.Errorf("%s %s: the lift cost %d statements, want exactly %d\n%s", c.name, c.node.Name, cost, c.budget, why)
		}
	}
}

// TestLift_EndsNoGenerationOffASeatOrStorage: a lift moves the cart and leaves
// its generation, which is its load (a clear, a set, a load or a claim changes
// it): off a seat a station claims, by the station's order or by Core's own
// lift, and off storage. A storage lift writes no `lifted` row; a seat lift
// writes one (TestLift_ASeatLiftWritesLiftedBumpedOrNot).
func TestLift_EndsNoGenerationOffASeatOrStorage(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const station = "edge-eng.line"
	registerEdgeSchema(t, db, station, edgeSchema)
	seat := ownedSeat(t, db, "SEAT-ENG", station)

	for _, tc := range []struct {
		label  string
		at     int64
		notice PickupNotice
	}{
		{"BIN-ENG-SEAT", seat.ID, PickupNotice{Station: station, OrderUUID: "eng-order", Location: seat.Name}},
		{"BIN-ENG-CORE", seat.ID, PickupNotice{}},
		{"BIN-ENG-STOR", sd.StorageNode.ID, PickupNotice{Station: station, OrderUUID: "eng-order", Location: sd.StorageNode.Name}},
	} {
		bin := createTestBin(t, db, tc.at, tc.label, "PART-A", 60)
		e := binEpoch(t, db, bin.ID)
		l, err := binSvc.Lift(bin.ID, tc.notice)
		testutil.MustNoErr(t, err, "lift "+tc.label)
		if got := binEpoch(t, db, bin.ID); got != e || l.Epoch != e {
			t.Errorf("%s: the lift left delta_epoch %d -> %d (the pickup carries %d); a lift ends no generation",
				tc.label, e, got, l.Epoch)
		}
		if n := ledgerOps(t, db, bin.ID, audit.OpLifted); tc.at == sd.StorageNode.ID && n != 0 {
			t.Errorf("%s: a storage lift wrote %d lifted rows, want 0", tc.label, n)
		}
	}
}

// TestLift_ASeatLiftWritesLiftedBumpedOrNot: a lift off a seat writes the
// ledger op lifted, a binding boundary (audit.EpochBumpOps), though it ends no
// generation, so the row's readers read the lift as they did when it did:
// the FIFO date's carrier rows (audit.RecentCarrierRows) and
// /material-flags' binding age (store.DB.CarrierBindings) start at it, as the
// per-bin timeline and soakstat's handoff window do by its op. Core's own lift
// (MoveToTransit's empty notice) off a seat no station claims.
func TestLift_ASeatLiftWritesLiftedBumpedOrNot(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	bin := createTestBin(t, db, liftPinSeat(t, db, "SEAT-LW"), "BIN-LW", "PART-A", 60)
	_, err := binSvc.Lift(bin.ID, PickupNotice{})
	testutil.MustNoErr(t, err, "the lift off the seat")

	if n := ledgerOps(t, db, bin.ID, audit.OpLifted); n != 1 {
		t.Fatalf("lifted rows = %d, want 1: a seat lift ends the binding, bumped or not", n)
	}
	var at time.Time
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT applied_at FROM bin_uop_ledger WHERE bin_id=$1 AND op=$2`,
		bin.ID, audit.OpLifted).Scan(&at), "the lifted row's time")
	rows, err := audit.RecentCarrierRows(db.DB, bin.ID, 1)
	testutil.MustNoErr(t, err, "the FIFO date's carrier rows")
	if len(rows) != 1 || rows[0].Op != audit.OpLifted {
		t.Errorf("the FIFO date's newest carrier row is %+v, want the lift's", rows)
	}
	bindings, err := db.CarrierBindings()
	testutil.MustNoErr(t, err, "carrier bindings")
	i := slices.IndexFunc(bindings, func(b bins.CarrierBinding) bool { return b.BinID == bin.ID })
	if i < 0 {
		t.Fatalf("carrier bindings hold no row for bin %d", bin.ID)
	}
	if b := bindings[i]; b.BoundAt == nil || !b.BoundAt.Equal(at) {
		t.Errorf("the binding of %s starts at %v, want at the lift's row (%v)", bin.Label, b.BoundAt, at)
	}
}

// pickupsFor is every pickup in the outbox for binID, in order, with the
// station each is addressed to.
func pickupsFor(t *testing.T, db *store.DB, binID int64) []struct {
	Dst string
	P   protocol.BinPickedUp
} {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type=$1 ORDER BY id`,
		"data."+protocol.SubjectBinPickedUp)
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()
	var out []struct {
		Dst string
		P   protocol.BinPickedUp
	}
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&data), "decode data")
		var p protocol.BinPickedUp
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &p), "decode pickup")
		if p.BinID == binID {
			out = append(out, struct {
				Dst string
				P   protocol.BinPickedUp
			}{env.Dst.Station, p})
		}
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// TestLift_ThePickupCarriesTheLiftsOwnStamp: the lift draws a placement stamp
// in its own UPDATE and the pickup carries it, after the stamp of the landing
// that set the carrier down at the seat and before the stamp of the landing
// that brings it back; a retry that moves nothing draws none. The seat is one
// station claims, so each landing is written and its stamp can be read beside
// the pickup's.
func TestLift_ThePickupCarriesTheLiftsOwnStamp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-ls.line"
	registerEdgeSchema(t, db, station, edgeSchema)
	seat := ownedSeat(t, db, "SEAT-LS", station)
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-LS", "PART-A", 60)
	order := createTestOrder(t, db, seat.ID)

	land := func() int64 {
		t.Helper()
		_, err := binSvc.ApplyMultiBinArrival(order.ID, []orders.BinArrivalInstruction{{BinID: bin.ID, ToNodeID: seat.ID}})
		testutil.MustNoErr(t, err, "the landing at "+seat.Name)
		got := landingsFor(t, db, bin.ID)
		if len(got) == 0 {
			t.Fatalf("no landing at %s", seat.Name)
		}
		return got[len(got)-1].L.PlacedSeq
	}
	lift := func() protocol.BinPickedUp {
		t.Helper()
		_, err := binSvc.Lift(bin.ID, PickupNotice{Station: station, OrderUUID: "ls-order", OrderID: order.ID, Location: seat.Name})
		testutil.MustNoErr(t, err, "the lift")
		got := pickupsFor(t, db, bin.ID)
		if len(got) == 0 {
			t.Fatal("no pickup written with the lift")
		}
		return got[len(got)-1].P
	}

	setDown := land()
	lifted := lift()
	retry := lift()
	back := land()
	if lifted.PlacedSeq <= setDown || lifted.PlacedSeq >= back {
		t.Errorf("the pickup carries stamp %d, want one drawn by the lift: after the landing it ends (%d) "+
			"and before the landing that brings the carrier back (%d)", lifted.PlacedSeq, setDown, back)
	}
	if retry.PlacedSeq != 0 {
		t.Errorf("a retry that moved nothing carries stamp %d, want none (0): it ends no landing", retry.PlacedSeq)
	}
}

// TestLift_ThePickupReachesEveryStationClaimingTheSeat: the pickup is addressed
// by the place the carrier left, the node the lift's recheck read, whether or
// not the lift ended the cart's generation (bins.Lift.From), and not only by
// the lifting order. Off a seat two stations claim, each is told, and the
// order's station too when it is a third; a lift by no station's order (Core's
// own, MoveToTransit's empty notice, or a leg that moves a blocker: its order
// and no station) tells the claimants alone. Off storage, no seat, only the
// order's station is told, as before.
func TestLift_ThePickupReachesEveryStationClaimingTheSeat(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const a, b, c = "edge-pa-a.line", "edge-pa-b.line", "edge-pa-c.line"
	twoEdges(t, db, a, b)
	registerEdgeSchema(t, db, c, edgeSchema)
	seat := unclaimedSeat(t, db, "SEAT-PA")
	claimSeat(t, db, "PROC-PA-A", a, seat.Name)
	claimSeatBeforeOneStation(t, db, "PROC-PA-B", b, seat.Name)
	blocker := createTestOrder(t, db, sd.StorageNode.ID)

	for _, tc := range []struct {
		label, from string
		at          *nodes.Node
		notice      PickupNotice
		want        []string
	}{
		{"BIN-PA-THIRD", "a seat two claim, by a third station's order", seat,
			PickupNotice{Station: c, OrderUUID: "pa-order", Location: seat.Name}, []string{a, b, c}},
		{"BIN-PA-CORE", "a seat two claim, by Core", seat, PickupNotice{}, []string{a, b}},
		{"BIN-PA-BLOCK", "a seat two claim, by a leg that moves a blocker", seat,
			PickupNotice{OrderID: blocker.ID, Location: seat.Name}, []string{a, b}},
		{"BIN-PA-STOR", "storage, by a station's order", sd.StorageNode,
			PickupNotice{Station: c, OrderUUID: "pa-order", Location: sd.StorageNode.Name}, []string{c}},
	} {
		bin := createTestBin(t, db, sd.StorageNode.ID, tc.label, "PART-A", 60)
		if tc.at.ID != sd.StorageNode.ID {
			_, err := binSvc.ApplyMultiBinArrival(0, []orders.BinArrivalInstruction{{BinID: bin.ID, ToNodeID: tc.at.ID}})
			testutil.MustNoErr(t, err, "set "+tc.label+" down at "+tc.at.Name)
		}
		_, err := binSvc.Lift(bin.ID, tc.notice)
		testutil.MustNoErr(t, err, "lift "+tc.label)
		var got []string
		for _, p := range pickupsFor(t, db, bin.ID) {
			got = append(got, p.Dst)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("the lift off %s told %v, want %v", tc.from, got, tc.want)
		}
	}
}
