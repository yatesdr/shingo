//go:build docker && lockcheck

package dispatch

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// own_dig_close_lock_docker_test.go: a gate-staged order's own dig closes its
// chapter through every door that reaches advanceCompoundChapterEnd, and none
// of them holds a group's gate lock (laneGateSerializer) when the close runs
// the lane's release, which takes it. lockcheck's guard is what fails a lock
// taken under itself, so this file builds only with it.

// ownDigAtItsMark is a held-bin retrieve gate-staged at its lane's mark with its
// target buried behind one blocker, and the own dig the pass summoned for it:
// one leg, sent. It returns the order and that leg.
func ownDigAtItsMark(t *testing.T, db *store.DB, d *Dispatcher, prefix string) (*orders.Order, *orders.Order) {
	t.Helper()
	_, lane, slots, bp := staleDigLane(t, db, prefix)
	testdb.CreateBinAtNode(t, db, bp.Code, slots[2].ID, prefix+"-BLK")
	held := testdb.CreateBinAtNode(t, db, bp.Code, slots[3].ID, prefix+"-HELD")
	line := lineNode(t, db, prefix+"-LINE")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = fmt.Sprintf("%s-demand", prefix)
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.SourceNode = slots[3].Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
	})
	testdb.ReserveBin(t, db, order.ID, held.ID)
	testdb.HoldCart(t, db, order.ID, held.ID)
	order, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the held-bin order")
	_, err = d.DispatchHand(order, held.ID, slots[3], line)
	testutil.MustNoErr(t, err, "dispatch the held-bin order")
	d.EvaluateLaneReleases(lane.ID)
	legs := legsOf(t, db, order.ID)
	if len(legs) != 1 || legs[0].VendorOrderID == "" || d.laneLock.LockedBy(lane.ID) != order.ID {
		t.Fatalf("fixture: the own dig is %d legs (first sent: %v), lane held by %d; want one sent leg and "+
			"the lane held by order %d", len(legs), len(legs) > 0 && legs[0].VendorOrderID != "",
			d.laneLock.LockedBy(lane.ID), order.ID)
	}
	return order, legs[0]
}

// TestOwnDigClose_NoDoorHoldsTheGateLock drives the chapter close through each
// door: AdvanceCompoundOrder (the engine's block-completed, failed-leg,
// chapter-end-cancel and reconciliation callers, and the floor's advance with
// no leg left to send, reach the close through it) and HandleChildOrderComplete
// (the completion and recovery callers), each after a delivered leg; and
// HandleChildOrderFailure then the advance, after a failed one. The close runs
// the group's pass, so a gate lock held around a door is taken under itself.
//
// MUTATION: take d.laneGates.lock(0) at the top of AdvanceCompoundOrder and
// release it on return: the guard reports a gate lock under a gate lock.
func TestOwnDigClose_NoDoorHoldsTheGateLock(t *testing.T) {
	t.Parallel()
	delivered := func(t *testing.T, db *store.DB, d *Dispatcher, leg *orders.Order) {
		landLeg(t, d, db, leg)
	}
	failed := func(t *testing.T, db *store.DB, _ *Dispatcher, leg *orders.Order) {
		_, err := db.TerminalizeOrder(leg.ID, protocol.StatusFailed, "robot fault mid-dig (test)")
		testutil.MustNoErr(t, err, "fail the leg")
	}
	for _, door := range []struct {
		name     string
		end      func(*testing.T, *store.DB, *Dispatcher, *orders.Order)
		close    func(d *Dispatcher, parent, leg *orders.Order)
		released bool
	}{
		{"AdvanceCompoundOrder", delivered, func(d *Dispatcher, p, _ *orders.Order) { _ = d.AdvanceCompoundOrder(p.ID) }, true},
		{"HandleChildOrderComplete", delivered, func(d *Dispatcher, _, leg *orders.Order) {
			fresh, err := d.db.GetOrder(leg.ID)
			if err == nil && fresh != nil {
				d.HandleChildOrderComplete(fresh)
			}
		}, true},
		{"HandleChildOrderFailure", failed, func(d *Dispatcher, p, leg *orders.Order) {
			if d.HandleChildOrderFailure(p.ID, leg.ID) {
				_ = d.AdvanceCompoundOrder(p.ID)
			}
		}, false},
	} {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			parent, leg := ownDigAtItsMark(t, db, d, "ODC"+door.name[:4])
			door.end(t, db, d, leg)

			if report := lockcheck.Catch(func() { door.close(d, parent, leg) }); report != "" {
				t.Fatalf("closing the own dig's chapter through %s took a lock under a lock it holds:\n%s",
					door.name, report)
			}
			after, err := db.GetOrder(parent.ID)
			testutil.MustNoErr(t, err, "reload the parent")
			if door.released && (IsGateStaged(after) || after.Status != protocol.StatusInTransit) {
				t.Fatalf("after the close through %s the order is %s (staged=%v, cause %q), want its tail "+
					"appended and the robot sent in for its bin", door.name, after.Status, IsGateStaged(after),
					after.QueueCause)
			}
			if !door.released && (protocol.IsTerminal(after.Status) || !IsGateStaged(after)) {
				t.Fatalf("after a failed leg closed the chapter through %s the order is %s (staged=%v), want "+
					"it still at its mark", door.name, after.Status, IsGateStaged(after))
			}
		})
	}
}

// TestOwnDigClose_TwoChapterEndsForOneParentReleaseItOnce: the leg's and its
// block's completions both reach the chapter close, from two goroutines. The
// fleet holds the first's append until the second returns or waits for the
// group's gate lock (heldUntilReturnedOrAtTheGateLock), which the first pass
// holds across that append. The second waits there and finds nothing owed:
// one append, one occupancy row, the parent in transit with no cause.
//
// MUTATION: take no gate lock in evaluateGroupReleasesPass: the second returns
// during the hold. With claimWait also broken the parent is left dispatched
// with cause gate-release-failed; claimWait broken alone stays green.
func TestOwnDigClose_TwoChapterEndsForOneParentReleaseItOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	parent, leg := ownDigAtItsMark(t, db, d, "ODC2")
	landLeg(t, d, db, leg)

	second := make(chan error, 1)
	fired, where := false, ""
	backend.SetOnRelease(func() {
		if fired {
			return
		}
		fired = true
		gid := make(chan string, 1)
		go func() {
			gid <- goroutineID()
			second <- d.AdvanceCompoundOrder(parent.ID)
		}()
		where = heldUntilReturnedOrAtTheGateLock(<-gid, second)
	})
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "the first chapter end")
	if !fired {
		t.Fatal("fixture: the first chapter end sent the parent no tail, so no second event arrived during it")
	}
	testutil.MustNoErr(t, <-second, "the second chapter end")

	appends := 0
	for _, c := range backend.ReleaseCalls() {
		if c.VendorOrderID == parent.VendorOrderID {
			appends++
		}
	}
	var occupancy int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE order_id=$1
		AND resource_kind='occupancy' AND state <> 'released'`, parent.ID).Scan(&occupancy), "count occupancy")
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload the parent")
	var red []string
	if where != atTheGateLock {
		red = append(red, fmt.Sprintf("the second chapter end %s while the first's append was at the fleet; "+
			"want it waiting for the group's gate lock, which the first pass holds across its append", where))
	}
	if appends != 1 || occupancy != 1 || after.WaitIndex != 1 {
		red = append(red, fmt.Sprintf("%d appends of the parent's tail, %d occupancy rows, wait index %d; want 1, 1, 1",
			appends, occupancy, after.WaitIndex))
	}
	if after.Status != protocol.StatusInTransit || after.QueueCause != "" {
		red = append(red, fmt.Sprintf("the parent is %s with cause %q; want in_transit with none", after.Status,
			after.QueueCause))
	}
	if len(red) != 0 {
		t.Fatalf("two chapter ends for one parent: %s", strings.Join(red, "; "))
	}
}

// atTheGateLock is heldUntilReturnedOrAtTheGateLock's answer for a call seen
// waiting for a group's gate lock.
const atTheGateLock = "waited for the group's gate lock"

// heldUntilReturnedOrAtTheGateLock holds its caller, a fleet append inside a
// pass, until the call running on goroutine gid has returned (its error is put
// back on done) or that goroutine is waiting for a group's gate lock
// (laneGateSerializer.lock, read from its stack). No sleep decides the answer:
// the stack is read until one is true, for at most 20 s.
func heldUntilReturnedOrAtTheGateLock(gid string, done chan error) string {
	buf := make([]byte, 4<<20)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		select {
		case err := <-done:
			done <- err
			return "returned"
		default:
		}
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			header, _, _ := strings.Cut(g, "\n")
			if strings.HasPrefix(header, "goroutine "+gid+" [sync.Mutex.Lock") &&
				strings.Contains(g, "dispatch.(*laneGateSerializer).lock") {
				return atTheGateLock
			}
		}
		if time.Now().After(deadline) {
			return "neither returned nor was seen at laneGateSerializer.lock in 20 s (if that lock " +
				"was renamed, rename it in heldUntilReturnedOrAtTheGateLock)"
		}
	}
}

// goroutineID is the id of the goroutine that calls it, from its stack header.
func goroutineID() string {
	buf := make([]byte, 64)
	fields := strings.Fields(string(buf[:runtime.Stack(buf, false)]))
	if len(fields) < 2 {
		return ""
	}
	return fields[1]
}
