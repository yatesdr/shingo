//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// failed_read_docker_test.go: what a pass does with an order when a statement of
// its own fails. A read that failed is not an answer: the order waits, and is
// neither ended nor sent on it.

// TestPairRule_ALegWhosePartnerDoesNotReadWaits: a take-away that could go by
// itself (its bin stands on the line, its set-down is free) does not go while one
// of the reads that find its partner fails, once or at every pass; it waits for
// the database, and goes with its supply once one can be found. The supply finds
// no bin until the end, so a take-away that went would have gone alone. The
// second leg's partner has no row, which adds the read of Core's refusals.
func TestPairRule_ALegWhosePartnerDoesNotReadWaits(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	stage, out, out2 := prNode(t, db, "PRF-STAGE"), prNode(t, db, "PRF-OUT"), prNode(t, db, "PRF-OUT2")
	line2 := prNode(t, db, "PRF-LINE2")
	prResident(t, db, sd.LineNode, sd.BinType.ID, sd.Payload.Code, "PRF-RESIDENT")
	prResident(t, db, line2, sd.BinType.ID, sd.Payload.Code, "PRF-RESIDENT2")
	prSubmitLeg(d, "prf-supply", "prf-evac", sd.Payload.Code, sd.LineNode.Name,
		prPick(sd.StorageNode.Name), prDropExcl(stage.Name), prWait(stage.Name), prPick(stage.Name), prDrop(sd.LineNode.Name))
	prSubmitLeg(d, "prf-evac", "prf-supply", sd.Payload.Code, sd.LineNode.Name,
		prWait(sd.LineNode.Name), prPick(sd.LineNode.Name), prDrop(out.Name))
	prSubmitLeg(d, "prf-lone", "prf-not-landed", sd.Payload.Code, line2.Name,
		prWait(line2.Name), prPick(line2.Name), prDrop(out2.Name))

	for _, uuid := range []string{"prf-evac", "prf-lone"} {
		leg := prReloadUUID(t, db, uuid)
		counter.Reset()
		d.coordinatedPairLegs(leg)
		reads := int(counter.Count())
		if reads < 2 {
			t.Fatalf("%s: finding its partner took %d statement(s): the test fails none of them", uuid, reads)
		}
		for n := 1; n <= reads; n++ {
			for pass := 1; pass <= 3; pass++ {
				leg = prReloadUUID(t, db, uuid)
				failed := testdb.FailNth(counter, n, func() { _ = d.DispatchPreparedComplex(leg) })
				leg = prReloadUUID(t, db, uuid)
				if leg.VendorOrderID != "" || !protocol.IsAcquiring(leg.Status) {
					t.Fatalf("%s, pass %d: it is %s with the fleet's order %q after a read of its partner failed: "+
						"it went alone, or ended\n   %s", uuid, pass, leg.Status, leg.VendorOrderID, failed)
				}
				if leg.QueueCause != string(CauseReadFailed) {
					t.Errorf("%s, pass %d: it waits under %q, want %q\n   %s", uuid, pass, leg.QueueCause, CauseReadFailed, failed)
				}
				prAssertHoldsNothing(t, db, leg, uuid+" after a read of its partner failed")
			}
		}
	}

	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "PRF-FRESH")
	prScanPass(t, d, db, "prf-evac", "prf-supply")
	supply, evac := prReloadUUID(t, db, "prf-supply"), prReloadUUID(t, db, "prf-evac")
	if supply.VendorOrderID == "" || evac.VendorOrderID == "" {
		t.Fatalf("the database answers and a bin came, and the pair did not go: supply %s %q, evac %s %q",
			supply.Status, supply.QueueReason, evac.Status, evac.QueueReason)
	}
}

// onOneConnection runs ask on a pool of one connection. A read that goes past the
// transaction ask holds waits for that transaction's own connection, which nobody
// gives back: that is said, and a second connection lets ask end.
func onOneConnection(t *testing.T, db *store.DB, what string, ask func()) {
	t.Helper()
	db.SetMaxOpenConns(1)
	defer db.SetMaxOpenConns(4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ask()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Errorf("%s asked for a second connection while its transaction held the one there is", what)
		db.SetMaxOpenConns(4)
		testutil.MustNoErr(t, db.Ping(), "wake what waits for a connection")
		<-done
	}
}

// softMove is a plain move of the bin at a lane's mouth to a spot of the lane's
// group, holding both softly, with the hand it would take and the nodes its robot
// enters: every kind of row a hand writes. leg is the same as a dig's leg, whose
// bin its hand claims for the compound.
func softMove(t *testing.T, db *store.DB, d *Dispatcher, leg bool) (*orders.Order, Hand, []*nodes.Node) {
	t.Helper()
	_, lane, slots, spots, bp := setupNodeGroupWithShuffle(t, db)
	bin := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "SOFT-BIN")
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.Status, o.PayloadCode = "soft-move", OrderTypeMove, StatusPending, bp.Code
		o.SourceNode, o.DeliveryNode = slots[0].Name, spots[0].Name
	})
	entering := []*nodes.Node{slots[0], spots[0]}
	if leg {
		return o, Hand{Bins: []HandBin{{BinID: bin.ID, DigLeg: true}}}, entering
	}
	testutil.MustNoErr(t, db.ReserveSlot(spots[0].ID, o.ID), "hold the spot softly")
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(bin.ID, o.ID), "hold the bin softly")
	testdb.HoldCart(t, db, o.ID, bin.ID)
	return o, Hand{
		Slots: []HandSlot{{Node: spots[0]}},
		Bins:  []HandBin{{BinID: bin.ID}},
		Lanes: []laneHold{{laneID: lane.ID, mode: reservations.ModeOutbound}},
	}, entering
}

// TestHand_ReadsNothingPastItsTransaction: a hand holds one connection and asks
// for no other while its transaction is open.
func TestHand_ReadsNothingPastItsTransaction(t *testing.T) {
	t.Parallel()
	for _, leg := range []bool{false, true} {
		db := testDB(t)
		d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
		o, hand, entering := softMove(t, db, d, leg)
		onOneConnection(t, db, "the hand", func() {
			if err := d.acquireHand(o, hand, entering, "ask-1"); err != nil {
				t.Errorf("dig leg %t: the hand was not taken: %v", leg, err)
			}
			testutil.MustNoErr(t, d.lifecycle.Dispatch(o, "ask-1", "", "test", nil), "the fleet's yes")
		})
	}
}

// TestDigIssue_ReadsNothingPastItsTransaction: a dig's legs are written in one
// transaction, and each leg's part is read on it.
func TestDigIssue_ReadsNothingPastItsTransaction(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "ISSUE-BLOCKER")
	createTestBinAtNode(t, db, bp.Code, slots[1].ID, "ISSUE-TARGET")
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.Status = "issue-dig", OrderTypeComplex, StatusReshuffling
	})
	plan, err := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)
	testutil.MustNoErr(t, err, "plan the unbury")
	onOneConnection(t, db, "the dig's issue", func() {
		if err := d.writeCompoundChildren(parent, plan, nil); err != nil {
			t.Errorf("the dig's legs were not issued: %v", err)
		}
	})
	legs, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "the legs")
	if len(legs) != 1 || legs[0].PayloadCode != bp.Code {
		t.Errorf("the dig's legs are %+v, want one that names the part %s its bin holds", legs, bp.Code)
	}
}

// TestHand_ADatabaseFaultIsNotTheFleetsRefusal: whichever statement of a hand
// fails, the order is refused by the hand (HandRefusal) or by the database
// (StatusWriteFailed), and holds no more than it did. Anything else reads as the
// robot system's answer, which was never asked.
func TestHand_ADatabaseFaultIsNotTheFleetsRefusal(t *testing.T) {
	t.Parallel()
	for _, leg := range []bool{false, true} {
		db, counter := testdb.OpenCounted(t)
		d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
		o, hand, entering := softMove(t, db, d, leg)
		held := func() (s string) {
			testutil.MustNoErr(t, db.QueryRow(`SELECT (SELECT count(*) FROM reservations WHERE order_id=$1 AND state='confirmed')
				|| ' confirmed, ' || (SELECT count(*) FROM bins WHERE claimed_by=$1) || ' claimed, ask ' ||
				(SELECT asked_vendor_order_id FROM orders WHERE id=$1)`, o.ID).Scan(&s), "what the order holds")
			return s
		}
		before, taken := held(), false
		for n := 1; !taken; n++ {
			var err error
			failed := testdb.FailNth(counter, n, func() { err = d.acquireHand(o, hand, entering, "ask-1") })
			if taken = failed == ""; taken {
				testutil.MustNoErr(t, err, "the hand, with every statement answered")
				testutil.MustNoErr(t, d.lifecycle.Dispatch(o, "ask-1", "", "test", nil), "the fleet's yes")
				break
			}
			var fault *StatusWriteFailed
			if _, refused := AsHandRefusal(err); !refused && !errors.As(err, &fault) {
				t.Errorf("dig leg %t, statement %d failed: the hand answered %v, which reads as the robot system's\n   %.150s", leg, n, err, failed)
			}
			if after := held(); after != before {
				t.Fatalf("dig leg %t, statement %d failed: the order holds %q, held %q before\n   %.150s", leg, n, after, before, failed)
			}
		}
	}
}

// TestSplice_OnlyARefusalEndsTheOrder: an order bound for a lane whose waiting
// spots do not read waits, at every pass that they do not; one whose lane has none
// is ended, since no pass can send it.
func TestSplice_OnlyARefusalEndsTheOrder(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	sd := testdb.SetupStandardData(t, db)
	back := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, back)
	grp, _, slot := gatedLane(t, db, "SPL", "")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "SPL-BIN")
	prSubmitLeg(d, "spl", "", sd.Payload.Code, sd.LineNode.Name, prPick(sd.StorageNode.Name), prDrop(slot.Name))

	for pass := 1; pass <= 3; pass++ {
		o, failed := prReloadUUID(t, db, "spl"), 0
		counter.FailWhen(func(sql string) bool {
			spots := strings.Contains(sql, "node_properties")
			if spots {
				failed++
			}
			return spots
		})
		_ = d.DispatchPreparedComplex(o)
		counter.FailWhen(nil)
		o = prReloadUUID(t, db, "spl")
		if failed == 0 || !protocol.IsAcquiring(o.Status) || o.QueueCause != string(CauseReadFailed) || len(back.CreateRequests()) != 0 {
			t.Fatalf("pass %d, %d read(s) of the spots failed: it is %s under %q, %d asked of the fleet; want it waiting under %q and nothing asked: %s",
				pass, failed, o.Status, o.QueueCause, len(back.CreateRequests()), CauseReadFailed, o.ErrorDetail)
		}
	}

	// Past the door that refuses it: a row lost some other way.
	_, err := db.Exec(`DELETE FROM node_properties WHERE node_id=$1 AND key=$2`, grp, PropGroupWaitPoints)
	testutil.MustNoErr(t, err, "the group loses its spots")
	_ = d.DispatchPreparedComplex(prReloadUUID(t, db, "spl"))
	if o := prReloadUUID(t, db, "spl"); o.Status != protocol.StatusFailed || len(back.CreateRequests()) != 0 {
		t.Errorf("with no waiting spot it is %s under %q, %d asked of the fleet; want it failed and nothing asked",
			o.Status, o.QueueCause, len(back.CreateRequests()))
	}
}

// TestStore_AFullLaneIsNotAnUnreadOne: a group whose one lane is full, or closed by a
// claim, has no room, and the order says so; it waits for the database only while a
// read of the lane fails, though the read after it answers.
func TestStore_AFullLaneIsNotAnUnreadOne(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	d, _ := newTestDispatcherWithResolver(t, db)
	grp, _, slots, spots, bp := setupNodeGroupWithShuffle(t, db)
	for _, spot := range spots {
		_, err := db.Exec(`UPDATE nodes SET enabled=false WHERE id=$1`, spot.ID)
		testutil.MustNoErr(t, err, "leave the group its lane")
	}
	drop := func(fails func(string) bool) error {
		counter.FailWhen(fails)
		defer counter.FailWhen(nil)
		_, err := d.pure.StoreDestination(grp, bp.Code, binresolver.UnknownBinType("test"), reservations.Anyone)
		return err
	}
	testutil.MustNoErr(t, drop(nil), "an empty lane")
	once := false
	if err := drop(func(sql string) bool {
		slot := !once && strings.Contains(sql, "ORDER BY COALESCE(n.depth, 0) DESC")
		once = once || slot
		return slot
	}); !once || !databaseFault(err) {
		t.Errorf("the lane's slots did not read once (%t), and the group answers %v; want the database's fault", once, err)
	}

	fillLaneSlots(t, db, bp.Code, "FULL", slots...)
	if err := drop(nil); err == nil || databaseFault(err) {
		t.Errorf("a full lane, every read answered, and the group answers %v; want no room, and no database's fault", err)
	}
}

// TestReserve_AFailedReadLetsGoOfNothing: whichever one statement of an order's
// reserve fails, the slot and the bin it holds stay its own, since a hold matches
// no need only when the needs and the holds have been read; and a pickup whose
// spot does not read is no pickup with nothing left to take.
func TestReserve_AFailedReadLetsGoOfNothing(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, _, slot := gatedLane(t, db, "RSV", "")
	order := func(uuid, from, onto string) (*orders.Order, *ComplexPlan) {
		steps := []resolvedStep{{Action: protocol.ActionPickup, Node: from}, {Action: protocol.ActionDropoff, Node: onto}}
		return mkComplexOrder(t, db, uuid, from, sd.LineNode.Name, onto, sd.Payload.Code, steps), &ComplexPlan{ResolvedSteps: steps}
	}
	reserve := func(o *orders.Order, p *ComplexPlan) (reserveOutcome, error) {
		_, slotErr := d.allocator.reserveComplexSlots(o, p.ResolvedSteps, d.db)
		_, out, planErr := d.allocator.reserveComplexPlan(o, p, d.db)
		return out, errors.Join(slotErr, planErr)
	}

	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "RSV-BIN")
	holder, plan := order("rsv-holds", sd.StorageNode.Name, slot.Name)
	if out, err := reserve(holder, plan); err != nil || out != reserveComplete {
		t.Fatalf("fixture: the reserve came to %v (%v)", out, err)
	}
	holds := func() (n int) {
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM reservations WHERE order_id=$1`, holder.ID).Scan(&n), "its holds")
		return n
	}
	if holds() != 2 {
		t.Fatalf("fixture: it holds %d, want its slot and its bin", holds())
	}
	for n := 1; ; n++ {
		var said error
		failed := testdb.FailNth(counter, n, func() { _, said = reserve(holder, plan) })
		if failed == "" {
			break
		}
		if got := holds(); got != 2 {
			t.Errorf("statement %d failed (%v) and it holds %d, want its slot and its bin\n   %.200s", n, said, got, failed)
			_, err := reserve(holder, plan)
			testutil.MustNoErr(t, err, "reserve again")
		}
	}

	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "RSV-OLD")
	clears, plan := order("rsv-clears", sd.LineNode.Name, slot.Name)
	for n := 1; ; n++ {
		var out reserveOutcome
		var said error
		failed := testdb.FailNth(counter, n, func() { _, out, said = d.allocator.reserveComplexPlan(clears, plan, d.db) })
		if failed == "" {
			break
		}
		if out == reserveMoot {
			t.Errorf("statement %d failed (%v) and the line reads as cleared, with a bin on it\n   %.200s", n, said, failed)
		}
		_, err := db.Exec(`DELETE FROM reservations WHERE order_id=$1`, clears.ID)
		testutil.MustNoErr(t, err, "let go")
	}
}

// TestSwapPeerTerminal_AStatementThatFailsLeavesThePartnerToTheNextAsking: a dead
// leg's partner is settled as it stands: a take-away still on its way to the line is
// cancelled, one that has carried the line's bin away and a supply that has set its
// bin down are left. Whichever statement of the rule fails, it says so and has
// settled nothing wrong, and the next asking settles it.
//
// cost: a pair for every statement of the rule, on one database whose connection is lost each time.
func TestSwapPeerTerminal_AStatementThatFailsLeavesThePartnerToTheNextAsking(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	_, line, bp := testdb.SetupTestData(t, db)
	src, out := prNode(t, db, "SWF-SRC"), prNode(t, db, "SWF-OUT")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	supply := []resolvedStep{vsPick(src.Name), vsDrop(line.Name)}
	evac := []resolvedStep{rlWait(line.Name, WaitKindStation), vsPick(line.Name), vsDrop(out.Name)}

	for _, c := range []struct {
		name       string
		peer, dead []resolvedStep
		done       int // the partner's finished steps
		want       protocol.Status
	}{
		{"on its way", evac, supply, 0, StatusCancelled},
		{"gone", evac, supply, 2, protocol.StatusInTransit},
		{"set down", supply, evac, 2, protocol.StatusInTransit},
	} {
		for n, failed := 1, " "; failed != ""; n++ {
			p := fmt.Sprintf("swf-%s-%d", c.name, n)
			peer := mkSwapLegWithSteps(t, db, p+"-peer", p+"-dead", protocol.StatusInTransit, line.Name, c.peer[len(c.peer)-1].Node, bp.Code, c.peer)
			dead := mkSwapLegWithSteps(t, db, p+"-dead", p+"-peer", StatusFailed, line.Name, c.dead[len(c.dead)-1].Node, bp.Code, c.dead)
			testutil.MustNoErr(t, db.AdvanceOrderStepsDone(peer.ID, c.done), "the partner's finished steps")
			bin := testdb.CreateBinAtNode(t, db, bp.Code, prNode(t, db, p).ID, p)
			if c.name == "set down" {
				_, err := db.Exec(`UPDATE bins SET node_id=$1 WHERE id=$2`, line.ID, bin.ID)
				testutil.MustNoErr(t, err, "the supply's bin on the line")
			}
			testdb.SeedCartRow(t, db, peer.ID, bin.ID, 0, 1)

			var err error
			failed = testdb.FailNth(counter, n, func() { err = d.HandleSwapPeerTerminal(dead.ID, SwapTerminalFailed) })
			got := prReload(t, db, peer.ID).Status
			if err == nil && got != c.want {
				t.Errorf("%s, statement %d (%s) failed: the rule reports nothing and the partner is %s, want it %s", c.name, n, failed, got, c.want)
			}
			if err != nil && got != protocol.StatusInTransit {
				t.Errorf("%s, statement %d (%s) failed: the rule says %v and the partner is %s, want it as it was", c.name, n, failed, err, got)
			}
			testutil.MustNoErr(t, d.HandleSwapPeerTerminal(dead.ID, SwapTerminalFailed), "the next asking")
			if got := prReload(t, db, peer.ID).Status; got != c.want {
				t.Errorf("%s, statement %d (%s) failed: after the next asking the partner is %s, want it %s", c.name, n, failed, got, c.want)
			}
		}
	}
}

// TestHandleOrderCancel_AFailedStatementIsNotAnswered: a station asks its cancel until
// Core answers. Whichever one statement of the cancel fails, the order ends as it
// would have and the station is told so, or it is as it was and the station is told
// nothing: a bin whose place did not read is not taken off a robot that has set it
// down. Asked again, it is answered.
//
// cost: an order for every statement of each cancel, on one database whose connection is lost each time.
func TestHandleOrderCancel_AFailedStatementIsNotAnswered(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	_, line, bp := testdb.SetupTestData(t, db)
	src := prNode(t, db, "HCF-SRC")
	r := newTwiceRigOn(t, db)
	env := testEnvelope()
	env.Src.Station = "ST"
	code := regexp.MustCompile(`"(?:error_code|status)":"([a-z_]+)"`)

	for _, setDown := range []bool{false, true} {
		want, before := "", string(protocol.StatusInTransit)+", told"
		for n := 0; ; n++ {
			uuid := fmt.Sprintf("hcf-%t-%d", setDown, n)
			o := mkSwapLegWithSteps(t, db, uuid, "", protocol.StatusInTransit, line.Name, line.Name, bp.Code,
				[]resolvedStep{vsPick(src.Name), vsDrop(line.Name)})
			at := src.ID
			if setDown {
				at = line.ID
			}
			testdb.SeedCartRow(t, db, o.ID, testdb.CreateBinAtNode(t, db, bp.Code, at, uuid).ID, 0, 1)
			// ask cancels it with the nth statement failing, none at 0, and answers where
			// that leaves the order and what its station is told.
			ask := func(n int) (left, failed string) {
				mark := outboxMark(t, db)
				failed = testdb.FailNth(counter, n, func() {
					r.d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: uuid, Reason: "cancelled by operator", Intent: true})
				})
				left = string(prReload(t, db, o.ID).Status) + ", told"
				for _, m := range toldSince(t, db, mark) {
					left += " " + code.FindStringSubmatch(m)[1]
				}
				return left, failed
			}
			got, failed := ask(n)
			if n == 0 {
				if want = got; want == before {
					t.Fatalf("fixture: with no fault the cancel leaves it %s", want)
				}
				continue
			}
			if failed == "" {
				break
			}
			if got != want && got != before {
				t.Errorf("set down %t, statement %d failed: it is %s; want it %s, or %s and asked again\n   %.200s", setDown, n, got, want, before, failed)
			}
			if got == before {
				if got, _ = ask(0); got != want {
					t.Errorf("set down %t, statement %d failed, and asked again it is %s; want %s\n   %.200s", setDown, n, got, want, failed)
				}
			}
		}
	}
}

// TestCancelOrder_ALegEndsOnlyWithItsParent: the legs of a dig end because its order
// has. Whichever one statement of the order's cancel fails, the order is live with all
// its legs and the door says so, or it has ended and the lane floor's next pass leaves
// no leg waiting for a robot; one that a robot works already may finish its move.
//
// cost: a dig for every statement of the cancel, on one database whose connection is lost each time.
func TestCancelOrder_ALegEndsOnlyWithItsParent(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	kept := 0
	for n := 1; ; n++ {
		parent, _, _, legs := planDigToDissolve(t, db, d, fmt.Sprintf("CLP%d", n), 1)
		stale := prReload(t, db, parent.ID)
		var err error
		failed := testdb.FailNth(counter, n, func() { err = d.CancelOrderWithCascade(stale, "ST", "a person", CancelCause{}) })
		if failed == "" {
			break
		}
		ended := protocol.IsTerminal(prReload(t, db, parent.ID).Status)
		if ended {
			d.SweepLaneWaiters()
		} else {
			kept++
		}
		live, unsent := 0, 0
		for _, leg := range legs {
			if leg = prReload(t, db, leg.ID); !protocol.IsTerminal(leg.Status) {
				live++
				if leg.VendorOrderID == "" {
					unsent++
				}
			}
		}
		if ended != (err == nil) || ended && unsent != 0 || !ended && live != len(legs) {
			t.Errorf("statement %d failed: the order has ended %t, the door says %v, and %d of its %d legs are live, %d of them unsent\n   %.200s",
				n, ended, err, live, len(legs), unsent, failed)
		}
		if !ended { // a later round's lane is its own, but the floor walks them all
			testutil.MustNoErr(t, d.CancelOrderWithCascade(stale, "ST", "a person", CancelCause{}), "cancel it with nothing failing")
		}
	}
	if kept == 0 {
		t.Fatal("no statement kept the cancel from being written")
	}
}
