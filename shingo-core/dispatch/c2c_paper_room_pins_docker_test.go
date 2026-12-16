//go:build docker

package dispatch

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Rank and commitment take paper room. Between plan and release a planned drop
// holds one unit of room in its group as paper: a pending `slot` row on the
// chosen slot tagged reserved_by='groupRoom'. It is taken by rank or yields to
// a committed robot; commitment wins over rank on a staged robot's paper, so an
// unsent plan never takes it, whatever its rank. The fixture: X holds the paper
// on S, the one slot of G any chooser could offer.

// c2cPaperHolder is X: a never-sent order whose plan drops into G at S, holding
// S's paper. priority ranks it.
func c2cPaperHolder(t *testing.T, db *store.DB, uuid, payload string, priority int, g c2cGroup, s *nodes.Node) *orders.Order {
	t.Helper()
	x := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.OrderType = OrderTypeComplex
		o.PayloadCode = payload
		o.DeliveryNode = s.Name
		o.Status = protocol.StatusQueued
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(x.ID, fmt.Sprintf(
		`[{"action":%q,"node":%q},{"action":%q,"node":%q,"group":%q}]`,
		protocol.ActionPickup, strings.ToUpper(uuid)+"-SRC", protocol.ActionDropoff, s.Name, g.grp.Name)),
		"X's plan")
	if priority != 0 {
		_, err := db.Exec(`UPDATE orders SET priority = $1 WHERE id = $2`, priority, x.ID)
		testutil.MustNoErr(t, err, "rank X")
	}
	c2cPaper(t, db, x.ID, s)
	return x
}

// c2cAskAtAcquiring is Y: a swap whose interior drop names G, through the real
// intake with the resolver production has, then one dispatch pass. The shape is
// TestC2bPin_AnInteriorGroupDropWaitsForAFreeChild's.
func c2cAskAtAcquiring(t *testing.T, d *Dispatcher, db *store.DB, prefix, payload string, binTypeID int64,
	priority int, g c2cGroup) *orders.Order {
	t.Helper()
	press, press2, cell := lineNode(t, db, prefix+"-PRESS"), lineNode(t, db, prefix+"-PRESS2"), lineNode(t, db, prefix+"-CELL")
	prResident(t, db, press, binTypeID, payload, prefix+"-FULL")
	testdb.CreateBinAtNode(t, db, "", cell.ID, prefix+"-EMPTY")
	uuid := strings.ToLower(prefix) + "-y"
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: uuid, PayloadCode: payload, Quantity: 1, Priority: priority, ProcessNode: press.Name,
		Steps: []protocol.ComplexOrderStep{
			prPick(press.Name), prDrop(g.grp.Name),
			{Action: protocol.ActionPickup, Node: cell.Name, Empty: true}, prDrop(press2.Name),
		},
	})
	if o := prReloadUUID(t, db, uuid); o.Priority != priority {
		_, err := db.Exec(`UPDATE orders SET priority = $1 WHERE id = $2`, priority, o.ID)
		testutil.MustNoErr(t, err, "rank Y")
	}
	prScanPass(t, d, db, uuid)
	return prReloadUUID(t, db, uuid)
}

// c2cSlotHolder is the order holding S's live slot row, or 0.
func c2cSlotHolder(t *testing.T, db *store.DB, s *nodes.Node) int64 {
	t.Helper()
	var holder int64
	err := db.DB.QueryRow(`SELECT order_id FROM reservations
		WHERE node_id = $1 AND resource_kind = 'slot' AND state <> 'released' LIMIT 1`, s.ID).Scan(&holder)
	if err != nil {
		return 0
	}
	return holder
}

// c2cOneFreeSlotGroup is G with exactly one free slot S: B's mouth. A is full
// and B1 holds a bin.
func c2cOneFreeSlotGroup(t *testing.T, db *store.DB, prefix, payload string) (c2cGroup, *nodes.Node) {
	t.Helper()
	g := c2cTwoLaneGroup(t, db, prefix, 2, 2)
	testdb.CreateBinAtNode(t, db, payload, g.a[0].ID, prefix+"-A0")
	testdb.CreateBinAtNode(t, db, payload, g.a[1].ID, prefix+"-A1")
	testdb.CreateBinAtNode(t, db, payload, g.b[1].ID, prefix+"-B1")
	return g, g.b[0]
}

// TestC2cPin_RankTakesPaperRoom: X is queued and never sent, holding the paper
// on S; Y outranks X (higher priority) and asks G at acquiring. Y's chooser is
// offered S and takes it, X's row is gone, and X's wait names Y (slot-taken,
// the HolderNote store.TakeSlotByRank writes).
func TestC2cPin_RankTakesPaperRoom(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g, s := c2cOneFreeSlotGroup(t, db, "C2CP4A", sd.Payload.Code)
	x := c2cPaperHolder(t, db, "c2cp4a-x", sd.Payload.Code, 0, g, s)

	y := c2cAskAtAcquiring(t, d, db, "C2CP4A", sd.Payload.Code, sd.BinType.ID, 100, g)

	var red []string
	if y.QueueCause == string(CauseNGRPResolve) {
		red = append(red, fmt.Sprintf("Y (priority 100) waits under %q although S is only an outranked plan's paper",
			y.QueueCause))
	}
	if h := c2cSlotHolder(t, db, s); h != y.ID {
		red = append(red, fmt.Sprintf("S's slot row is held by order %d, want Y (%d)", h, y.ID))
	}
	if n := c2bSlotRows(t, db, x.ID); n != 0 {
		red = append(red, fmt.Sprintf("the outranked X still holds %d slot row(s)", n))
	}
	xa, err := db.GetOrder(x.ID)
	testutil.MustNoErr(t, err, "reload X")
	if xa.QueueCause != "slot-taken" || !strings.Contains(xa.QueueReason, fmt.Sprint(y.ID)) {
		red = append(red, fmt.Sprintf("X's wait is %q (%q), want slot-taken naming Y (order %d)",
			xa.QueueCause, xa.QueueReason, y.ID))
	}
	if len(red) != 0 {
		t.Fatalf("P4 (a): %v", red)
	}
}

// TestC2cPin_AnEqualRankNeverTakesAnOlderPlansPaper is the control: Y at X's
// rank and younger. DemandRank.Outranks breaks a priority tie for the
// incumbent (older wins), so X keeps S and Y waits.
func TestC2cPin_AnEqualRankNeverTakesAnOlderPlansPaper(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g, s := c2cOneFreeSlotGroup(t, db, "C2CP4A2", sd.Payload.Code)
	x := c2cPaperHolder(t, db, "c2cp4a2-x", sd.Payload.Code, 0, g, s)

	y := c2cAskAtAcquiring(t, d, db, "C2CP4A2", sd.Payload.Code, sd.BinType.ID, 0, g)

	if h := c2cSlotHolder(t, db, s); h != x.ID {
		t.Fatalf("S's slot row is held by order %d, want the older X (%d): an equal rank never takes", h, x.ID)
	}
	if y.QueueCause != string(CauseNGRPResolve) {
		t.Fatalf("the younger Y is %s under %q, want it waiting under %q", y.Status, y.QueueCause, CauseNGRPResolve)
	}
}

// TestC2cPin_ACommittedRobotTakesAnUnsentPlansPaper: Z is dispatched and staged
// at G's spot; its pencilled slot A0 filled while it drove, and G has no free
// slot but S, which X, never sent, holds as paper. X outranks Z on purpose:
// the take is by commitment, not rank. A plan never blocks a committed robot:
// Z is released into S on the pass, X's row is gone, its wait says "a committed
// robot" (the same door as the rank take), and X re-plans on its next pass.
func TestC2cPin_ACommittedRobotTakesAnUnsentPlansPaper(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g, s := c2cOneFreeSlotGroup(t, db, "C2CP4B", sd.Payload.Code)
	x := c2cPaperHolder(t, db, "c2cp4b-x", sd.Payload.Code, 100, g, s)
	press, press2 := lineNode(t, db, "C2CP4B-PRESS"), lineNode(t, db, "C2CP4B-PRESS2")
	elsewhere := lineNode(t, db, "C2CP4B-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2CP4B-EMPTY")
	z := c2cAtSpot(t, db, "c2cp4b-z", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[0].Name, elsewhere.Name, press2.Name, true))

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, z)
	_, drop := c2cInteriorDrop(steps)
	var red []string
	if drop.Node != s.Name || after.WaitIndex < 2 {
		red = append(red, fmt.Sprintf("Z's drop is at %q at wait index %d (cause %q), want it released into %s: "+
			"a committed robot is not blocked by an unsent plan's paper", drop.Node, after.WaitIndex,
			after.QueueCause, s.Name))
	}
	if n := c2bSlotRows(t, db, x.ID); n != 0 {
		red = append(red, fmt.Sprintf("the unsent X still holds %d slot row(s)", n))
	}
	xa, err := db.GetOrder(x.ID)
	testutil.MustNoErr(t, err, "reload X")
	if xa.QueueCause != "slot-taken" || !strings.Contains(xa.QueueReason, fmt.Sprint(z.ID)) {
		red = append(red, fmt.Sprintf("X's wait is %q (%q), want slot-taken naming Z (order %d) so it re-plans",
			xa.QueueCause, xa.QueueReason, z.ID))
	}
	if len(red) != 0 {
		t.Fatalf("P4 (b): %v", red)
	}
}

// TestHardRelease_ATakeTheHandRefusesNamesTheHolder: the engineer's release of
// Z, a committed robot at G's spot, runs G's pass, which offers Z S, X's paper.
// The test holds S's lane lock until the hand waits for it, then sends X and
// confirms its row on S: the hand finds no paper to take and refuses, nothing
// sent. The engineer's answer and the audit row name X, the slot's holder.
func TestHardRelease_ATakeTheHandRefusesNamesTheHolder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, backend := newTestDispatcherWithResolver(t, db)
	g, s := c2cOneFreeSlotGroup(t, db, "HRTAKE", sd.Payload.Code)
	x := c2cPaperHolder(t, db, "hrtake-x", sd.Payload.Code, 100, g, s)
	press, press2 := lineNode(t, db, "HRTAKE-PRESS"), lineNode(t, db, "HRTAKE-PRESS2")
	elsewhere := lineNode(t, db, "HRTAKE-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "HRTAKE-EMPTY")
	z := c2cAtSpot(t, db, "hrtake-z", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[0].Name, elsewhere.Name, press2.Name, true))

	lock, err := db.DB.Begin()
	testutil.MustNoErr(t, err, "begin the lane lock's transaction")
	defer lock.Rollback()
	_, err = lock.Exec(`SELECT pg_advisory_xact_lock($1)`, g.laneB.ID)
	testutil.MustNoErr(t, err, "hold S's lane lock")
	released := make(chan error, 1)
	go func() { released <- d.HardReleaseStagedOrder(z.ID, "test-engineer") }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waits bool
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted AND objid::bigint = $1)`, g.laneB.ID).Scan(&waits),
			"read the lane lock's waiters")
		if waits {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fixture: the hard release never waited for lane %s's lock in 20 s", g.laneB.Name)
		}
	}
	// X is sent and its own release makes its row on S armor, as the race does.
	_, err = lock.Exec(`UPDATE orders SET status = $2, vendor_order_id = 'sg-hrtake-x' WHERE id = $1`,
		x.ID, string(protocol.StatusDispatched))
	testutil.MustNoErr(t, err, "send X")
	testutil.MustNoErr(t, store.ConfirmSlotClaimTx(lock, s.ID, x.ID, nil), "X's row on S becomes armor")
	testutil.MustNoErr(t, lock.Commit(), "let the hand go")
	err = <-released

	after, rErr := db.GetOrder(z.ID)
	testutil.MustNoErr(t, rErr, "reload Z")
	if err == nil || !strings.Contains(err.Error(), "release hand") || !IsGateStaged(after) {
		t.Fatalf("fixture: want the release hand on %s refused with Z still at its mark; err %v, gate-staged=%v",
			s.Name, err, IsGateStaged(after))
	}
	held := fmt.Sprintf("held by order %d", x.ID)
	var red []string
	if !strings.Contains(err.Error(), held) {
		red = append(red, fmt.Sprintf("the refusal %q does not say %q", err, held))
	}
	if row := hardReleaseRow(t, db, z.ID); !strings.Contains(row, held) {
		red = append(red, fmt.Sprintf("the audit row %q does not say %q", row, held))
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		red = append(red, fmt.Sprintf("%d appends went to the fleet", n))
	}
	if len(red) != 0 {
		t.Fatalf("a refused engineer's release at a slot order %d holds: %s", x.ID, strings.Join(red, "; "))
	}
}

// TestC2cPin_AnUnsentPlanNeverTakesAStagedRobotsPaper is the control for
// commitment: X is dispatched and standing at G's spot, holding the paper on S;
// Y is unsent and outranks X. A staged order's paper is not offered by rank to
// an unsent plan: Y waits and X keeps S.
func TestC2cPin_AnUnsentPlanNeverTakesAStagedRobotsPaper(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g, s := c2cOneFreeSlotGroup(t, db, "C2CP4B2", sd.Payload.Code)
	xPress, xPress2 := lineNode(t, db, "C2CP4B2-XPRESS"), lineNode(t, db, "C2CP4B2-XPRESS2")
	xEmpty := lineNode(t, db, "C2CP4B2-XEMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", xEmpty.ID, "C2CP4B2-XEMPTY")
	xPlan := c2cSwapPlan(g, xPress.Name, s.Name, xEmpty.Name, xPress2.Name, true)
	xPlan[2].WaitLane = g.laneB.ID // S is B's mouth: the wait names the lane its entry is in
	x := c2cAtSpot(t, db, "c2cp4b2-x", sd.Payload.Code, 0, xPlan)
	c2cPaper(t, db, x.ID, s)

	y := c2cAskAtAcquiring(t, d, db, "C2CP4B2", sd.Payload.Code, sd.BinType.ID, 100, g)

	if h := c2cSlotHolder(t, db, s); h != x.ID {
		t.Fatalf("S's slot row is held by order %d, want the committed X (%d): F2, an unsent plan never takes "+
			"a staged robot's paper, whatever its rank", h, x.ID)
	}
	if y.VendorOrderID != "" || !protocol.IsAcquiring(y.Status) {
		t.Fatalf("the unsent Y was sent (%s, vendor %q) with G's only room held by a committed robot",
			y.Status, y.VendorOrderID)
	}
	xa, err := db.GetOrder(x.ID)
	testutil.MustNoErr(t, err, "reload X")
	if xa.QueueCause == "slot-taken" {
		t.Fatalf("the committed X was told its slot was taken (%q)", xa.QueueReason)
	}
}
