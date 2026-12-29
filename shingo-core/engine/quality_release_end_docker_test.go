// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.

//go:build docker

package engine

import (
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestQualityHold_AReleaseThatEndsBeforeItsLiftIsHeldAgain: a release from
// quality hold takes the hold off in its birth, and one that ends before a robot
// lifts the bin puts it back, by whom and since when it was held, and pushes the
// containment snapshot. A bin a robot has had stays off hold, and so does one a
// person took off hold meanwhile or a later order for the same bin carries on.
// cost: 11 bins in one database, each with a release born and ended.
func TestQualityHold_AReleaseThatEndsBeforeItsLiftIsHeldAgain(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	d := eng.Dispatcher()
	var pushed atomic.Int32
	eng.SetContainmentChangedFunc(func() { pushed.Add(1) })

	release := func(t *testing.T, uuid, from, to string, bin int64) *orders.Order {
		t.Helper()
		env := testEnvelope()
		env.ID = "env-" + uuid
		if refused := d.RefusalsFor(env, func() {
			d.HandleOrderRequest(env, &protocol.OrderRequest{
				OrderUUID: uuid, OrderType: protocol.OrderTypeMove, Quantity: 1,
				SourceNode: from, DeliveryNode: to, BinID: bin, QualityRelease: true,
			})
		}); len(refused) != 0 {
			t.Fatalf("the release was refused: %+v", refused)
		}
		return testdb.RequireOrder(t, db, uuid)
	}
	cancel := func(o *orders.Order) {
		d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: o.EdgeUUID, Reason: "the station called it off"})
	}

	ended := func(t *testing.T, o *orders.Order) {
		t.Helper()
		if first := testdb.RequireOrder(t, db, o.EdgeUUID); !protocol.IsTerminal(first.Status) {
			t.Fatalf("the first release is %s, want ended by the second", first.Status)
		}
	}

	type at struct {
		hold, fg string
		bin      *bins.Bin
	}
	for i, c := range []struct {
		name  string
		waits bool // the release waits at Core: no robot is sent for the bin
		end   func(t *testing.T, o *orders.Order, a at)
		held  bool
	}{
		{"cancelled", false, func(t *testing.T, o *orders.Order, _ at) { cancel(o) }, true},
		{"failed", false, func(t *testing.T, o *orders.Order, _ at) {
			testutil.MustNoErr(t, d.Lifecycle().Fail(o, o.Requester(), "fleet_failed", "the fleet gave up"), "fail")
		}, true},
		{"skipped", true, func(t *testing.T, o *orders.Order, _ at) {
			testutil.MustNoErr(t, d.Lifecycle().Skip(o, o.Requester(), "not_needed", "not needed"), "skip")
		}, true},
		{"ended twice", false, func(t *testing.T, o *orders.Order, a at) {
			cancel(o)
			release(t, "RE-AGAIN", a.hold, a.fg, a.bin.ID)
			_, err := db.TerminalizeOrder(o.ID, protocol.StatusFailed, "a second end")
			testutil.MustNoErr(t, err, "the second end")
		}, false},
		{"lifted, then cancelled", false, func(t *testing.T, o *orders.Order, a at) {
			_, err := eng.BinService().Lift(a.bin.ID, service.PickupNotice{OrderID: o.ID, OrderUUID: o.EdgeUUID, Location: a.hold})
			testutil.MustNoErr(t, err, "the lift")
			cancel(o)
		}, false},
		{"delivered", false, func(t *testing.T, o *orders.Order, _ at) {
			sim.DriveState(o.VendorOrderID, "RUNNING")
			sim.DriveState(o.VendorOrderID, "FINISHED")
		}, false},
		{"set down with no lift read, then failed", false, func(t *testing.T, o *orders.Order, a at) {
			fg, err := db.GetNodeByName(a.fg)
			testutil.MustNoErr(t, err, "the outbound")
			_, err = eng.BinService().ApplyMultiBinArrival(o.ID, []orders.BinArrivalInstruction{{BinID: a.bin.ID, ToNodeID: fg.ID}})
			testutil.MustNoErr(t, err, "the arrival")
			_, err = db.TerminalizeOrder(o.ID, protocol.StatusFailed, "ended late")
			testutil.MustNoErr(t, err, "the end")
		}, false},
		{"taken off hold on the page, then cancelled", false, func(t *testing.T, o *orders.Order, a at) {
			testutil.MustNoErr(t, db.SetBinQualityHold(a.bin.ID, false, ""), "UNHOLD")
			cancel(o)
		}, false},
		{"an UNHOLD of that hold lands late, then it is cancelled", false, func(t *testing.T, o *orders.Order, a at) {
			var epoch int64
			var since time.Time
			testutil.MustNoErr(t, db.QueryRow(`SELECT delta_epoch, hold_at FROM bins WHERE id=$1`, a.bin.ID).Scan(&epoch, &since), "the hold")
			testutil.MustNoErr(t, db.ClearSeenHold(a.bin.ID, epoch, since), "UNHOLD")
			cancel(o)
		}, false},
		{"overtaken by a second release", true, func(t *testing.T, o *orders.Order, a at) {
			release(t, "RE-SECOND", a.hold, a.fg, a.bin.ID)
			ended(t, o)
		}, false},
		{"overtaken by a second release, then that one cancelled", true, func(t *testing.T, o *orders.Order, a at) {
			second := release(t, "RE-THIRD", a.hold, a.fg, a.bin.ID)
			ended(t, o)
			cancel(second)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := at{hold: fmt.Sprintf("RE-HOLD-%d", i), fg: fmt.Sprintf("RE-FG-%d", i)}
			hold := &nodes.Node{Name: a.hold, Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(hold), "the hold spot")
			testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: a.fg, Enabled: true}), "the outbound")
			a.bin = createTestBinAtNode(t, db, "", hold.ID, fmt.Sprintf("RE-BIN-%d", i))
			testutil.MustNoErr(t, db.SetBinQualityHold(a.bin.ID, true, "edge.first"), "held")
			var since sql.NullTime
			testutil.MustNoErr(t, db.QueryRow(`SELECT hold_at FROM bins WHERE id=$1`, a.bin.ID).Scan(&since), "since when")

			if c.waits {
				_, err := db.Exec(`UPDATE bins SET locked=true, locked_by='hold' WHERE id=$1`, a.bin.ID)
				testutil.MustNoErr(t, err, "a window's hold")
			}
			o := release(t, fmt.Sprintf("RE-%d", i), a.hold, a.fg, a.bin.ID)
			if held, _ := holdOfBin(t, db, a.bin.ID); held {
				t.Fatal("fixture: the release was born and the bin is still held")
			}
			before := pushed.Load()
			c.end(t, o, a)
			held, by := holdOfBin(t, db, a.bin.ID)
			if held != c.held {
				t.Fatalf("the bin's hold is %t (by %q), want %t", held, by, c.held)
			}
			if !c.held {
				return
			}
			var at sql.NullTime
			testutil.MustNoErr(t, db.QueryRow(`SELECT hold_at FROM bins WHERE id=$1`, a.bin.ID).Scan(&at), "since when")
			if by != "edge.first" || !at.Valid || !at.Time.Equal(since.Time) {
				t.Errorf("held again by %q since %v, want edge.first since %v", by, at.Time, since.Time)
			}
			if pushed.Load() == before {
				t.Error("the hold came back and no containment snapshot was pushed")
			}
		})
	}
}

// TestLockOrderPin_ASecondReleaseAndTheFirstsEndDoNotDeadlock: a second release
// of a bin takes it from the first, whose end may be under way and puts the
// bin's hold back. Both lock the first's order row before the bin's; the other
// way round, Postgres aborts one.
func TestLockOrderPin_ASecondReleaseAndTheFirstsEndDoNotDeadlock(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	hold, fg := &nodes.Node{Name: "RL-HOLD", Enabled: true}, &nodes.Node{Name: "RL-FG", Enabled: true}
	for _, n := range []*nodes.Node{hold, fg} {
		testutil.MustNoErr(t, db.CreateNode(n), "node "+n.Name)
	}
	bin := createTestBinAtNode(t, db, "", hold.ID, "RL-BIN")
	testutil.MustNoErr(t, db.SetBinQualityHold(bin.ID, true, "edge.first"), "held")
	_, err := db.Exec(`UPDATE bins SET locked=true, locked_by='hold' WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "a window's hold: the releases wait")
	eng := newTestEngine(t, db, simulator.New())
	release := func(uuid string) []protocol.OrderError {
		env := testEnvelope()
		env.ID = "env-" + uuid
		return eng.Dispatcher().RefusalsFor(env, func() {
			eng.Dispatcher().HandleOrderRequest(env, &protocol.OrderRequest{
				OrderUUID: uuid, OrderType: protocol.OrderTypeMove, Quantity: 1,
				SourceNode: hold.Name, DeliveryNode: fg.Name, BinID: bin.ID, QualityRelease: true,
			})
		})
	}
	if refused := release("rl-first"); len(refused) != 0 {
		t.Fatalf("the first release was refused: %+v", refused)
	}
	first := testdb.RequireOrder(t, db, "rl-first")

	// The first's end is under way: it holds its order row.
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the first's end")
	defer func() { _ = tx.Rollback() }()
	var pid int
	testutil.MustNoErr(t, tx.QueryRow(`SELECT pg_backend_pid() FROM orders WHERE id=$1 FOR UPDATE`, first.ID).Scan(&pid), "its order row")
	done := make(chan []protocol.OrderError, 1)
	go func() { done <- release("rl-second") }()
	// The second release waits on it.
	testutil.Eventually(t, 5*time.Second, func() bool {
		var waiting int
		return db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting) == nil && waiting > 0
	})
	_, _, _, err = db.TerminalizeOrderTx(tx, first.ID, protocol.StatusCancelled, "called off", store.HistoryReason{}, protocol.OrderUpdate{})
	testutil.MustNoErr(t, err, "the first's end")
	testutil.MustNoErr(t, tx.Commit(), "the first's end")
	if refused := <-done; len(refused) != 0 {
		t.Errorf("the second release was refused: %+v", refused)
	}
	if held, by := holdOfBin(t, db, bin.ID); held {
		t.Errorf("the bin is held by %q while its second release lives", by)
	}
}
