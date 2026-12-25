//go:build docker

package engine

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// send_out_docker_test.go — the trip a LOAD or a CLEAR at a loader's window owes
// its bin, issued in the tap's own transaction (dispatch.TapWindow). One trip a
// cart, whatever is tapped, is window_trip_docker_test.go's; the tap through the
// station's door, and where the bin goes, are the integration scenarios'
// (TestScenario_LoaderWindow_).

// sendOutRig is a loader's window with a bin on it, an empty for a LOAD or a
// full for a CLEAR, and the group its bins leave to.
type sendOutRig struct {
	db     *store.DB
	eng    *Engine
	clear  bool
	part   string
	bin    int64
	win    int64
	loader int64
	out    *nodes.Node
}

func newSendOutRig(t *testing.T, db *store.DB, clear bool) *sendOutRig {
	t.Helper()
	_, win, part := testdb.SetupTestData(t, db)
	r := &sendOutRig{db: db, clear: clear, part: part.Code, win: win.ID}
	r.out, _ = storeGroupWithSlot(t, db, "SO")
	held, role := "", "produce"
	if clear {
		held, role = r.part, "consume"
	}
	loaders := service.NewLoaderService(db, nil)
	var err error
	r.loader, err = loaders.CreateLoader(service.LoaderCreate{Name: "SO-LOADER", Role: role, OutboundDest: r.out.Name})
	testutil.MustNoErr(t, err, "a loader")
	testutil.MustNoErr(t, loaders.SetHome(r.loader, r.win, "", "", 0), "its window")
	r.bin = createTestBinAtNode(t, db, held, win.ID, "SO-BIN").ID
	r.eng = newTestEngine(t, db, simulator.New())
	return r
}

func (r *sendOutRig) read(t *testing.T) *bins.Bin {
	t.Helper()
	b, err := r.db.GetBin(r.bin)
	testutil.MustNoErr(t, err, "the bin")
	return b
}

// sendsTo has the loader send its bins to to.
func (r *sendOutRig) sendsTo(t *testing.T, to string) {
	t.Helper()
	_, err := r.db.Exec(`UPDATE bin_loaders SET outbound_dest = $2 WHERE id = $1`, r.loader, to)
	testutil.MustNoErr(t, err, "the loader's outbound")
}

// tap is the station's LOAD of 10 or its CLEAR, run once more as the door does
// when a trip of the bin was written while it looked.
func (r *sendOutRig) tap(t *testing.T) (dispatch.Trip, error) {
	t.Helper()
	if r.clear {
		return r.clearCart(t)
	}
	return r.load(t, r.part, 10)
}

func (r *sendOutRig) load(t *testing.T, part string, n int64) (dispatch.Trip, error) {
	t.Helper()
	return onceMore(func() (dispatch.Trip, error) {
		_, _, trip, err := r.eng.LoadAtWindow(r.tapped(t), `{"items":[]}`, part, &n, false)
		return trip, err
	})
}

func (r *sendOutRig) clearCart(t *testing.T) (dispatch.Trip, error) {
	t.Helper()
	return onceMore(func() (dispatch.Trip, error) {
		_, trip, err := r.eng.ClearAtWindow(r.tapped(t), nil, bins.StampNone, nil)
		return trip, err
	})
}

func (r *sendOutRig) push(t *testing.T) (dispatch.Trip, error) {
	t.Helper()
	return onceMore(func() (dispatch.Trip, error) { return r.eng.PushAtWindow(r.tapped(t)) })
}

func (r *sendOutRig) tapped(t *testing.T) WindowTap {
	t.Helper()
	return WindowTap{Station: "line-1", NodeID: r.win, Bin: r.read(t), CoreSends: true}
}

// onceMore is the door's second run (www, Doors.binLoad and its twins).
func onceMore(tap func() (dispatch.Trip, error)) (dispatch.Trip, error) {
	trip, err := tap()
	if errors.Is(err, dispatch.ErrCartChanged) {
		return tap()
	}
	return trip, err
}

// moves is the uuids of the orders that leave the window.
func (r *sendOutRig) moves(t *testing.T) []string {
	t.Helper()
	rows, err := r.db.Query(`SELECT edge_uuid FROM orders o JOIN nodes n ON n.name = o.source_node WHERE n.id = $1 ORDER BY o.id`, r.win)
	testutil.MustNoErr(t, err, "the orders leaving the window")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		testutil.MustNoErr(t, rows.Scan(&u), "scan")
		out = append(out, u)
	}
	testutil.MustNoErr(t, rows.Err(), "the orders leaving the window")
	return out
}

// live is the cart's live orders out of the window.
func (r *sendOutRig) live(t *testing.T) []*orders.Order {
	t.Helper()
	var out []*orders.Order
	for _, u := range r.moves(t) {
		o, err := r.db.GetOrderByUUID(u)
		testutil.MustNoErr(t, err, "an order out of the window")
		if !protocol.IsTerminal(o.Status) {
			out = append(out, o)
		}
	}
	return out
}

// eachTap runs f on a LOAD's rig and on a CLEAR's, each on a database of its own.
func eachTap(t *testing.T, f func(t *testing.T, r *sendOutRig)) {
	t.Helper()
	for name, clear := range map[string]bool{"LOAD": false, "CLEAR": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, newSendOutRig(t, testDB(t), clear))
		})
	}
}

// TestSendOut_TwoTapsMakeOneOrder: two taps on one bin, both past their reads
// before either has written, leave one live order, and neither errs: the second
// finds the first's trip, runs once more and replaces it. Nothing but the bin's
// row stands between them: neither holds the scan lock, which is held here so
// that no pass takes the order from under the second.
// MUTATION: have AnotherTripOutTx answer false, and Acquire's conflict pass, and
// two live orders leave the window.
func TestSendOut_TwoTapsMakeOneOrder(t *testing.T) {
	t.Parallel()
	eachTap(t, func(t *testing.T, r *sendOutRig) {
		type answer struct {
			trip dispatch.Trip
			err  error
		}
		answers := make(chan answer, 2)
		var got []answer
		r.eng.door(func() {
			tx, err := r.db.Begin()
			testutil.MustNoErr(t, err, "begin")
			defer tx.Rollback() //nolint:errcheck // no-op after the rollback below
			var id int64
			testutil.MustNoErr(t, tx.QueryRow(`SELECT id FROM bins WHERE id = $1 FOR NO KEY UPDATE`, r.bin).Scan(&id), "hold the bin's row")
			for range 2 {
				go func() {
					trip, err := r.tap(t)
					answers <- answer{trip, err}
				}()
			}
			waitForLockWaiters(t, r.db, 2)
			testutil.MustNoErr(t, tx.Rollback(), "let the taps go")
			got = append(got, <-answers, <-answers)
		})
		moves, live := r.moves(t), r.live(t)
		if len(moves) != 2 || len(live) != 1 || live[0].EdgeUUID != moves[1] ||
			got[0] != (answer{dispatch.Trip{Order: moves[0]}, nil}) || got[1] != (answer{dispatch.Trip{Order: moves[1]}, nil}) {
			t.Errorf("the taps answered %+v (%v) and %+v (%v), the orders leaving the window are %v, live %v; want the second's order in the first's place", got[0].trip, got[0].err, got[1].trip, got[1].err, moves, said(live))
		}
	})
}

// waitForLockWaiters returns once n of the database's sessions wait on a lock.
func waitForLockWaiters(t *testing.T, db *store.DB, n int) {
	t.Helper()
	waitForWaiters(t, db, n, "")
}

// waitForTapsAtTheBin waits for n sessions that wait for a bin's row as a tap
// takes it (dispatch.TapWindow), and counts none of the engine's own.
func waitForTapsAtTheBin(t *testing.T, db *store.DB, n int) {
	t.Helper()
	waitForWaiters(t, db, n, "FROM bins WHERE id = $1 FOR NO KEY UPDATE")
}

func waitForWaiters(t *testing.T, db *store.DB, n int, on string) {
	t.Helper()
	got := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND position($1 in query) > 0`, on).Scan(&got), "lock waiters")
		if got >= n {
			return
		}
	}
	t.Fatalf("%d session(s) wait on a lock, want %d", got, n)
}

// TestSendOut_TheTapStandsWithNoOrder: a bin with nowhere to go, or in another
// order's hands, does not undo the tap. The bin is loaded or cleared and the
// answer says why it has no order: a place Core does not know, and a bin a robot
// holds for another order, whose hold stays. A database fault undoes both and is
// the tap's error.
func TestSendOut_TheTapStandsWithNoOrder(t *testing.T) {
	t.Parallel()
	done := func(t *testing.T, r *sendOutRig) bool {
		b := r.read(t)
		if r.clear {
			return b.PayloadCode == "" && b.UOPRemaining == 0
		}
		return b.PayloadCode == r.part && b.UOPRemaining == 10
	}
	t.Run("a place Core does not know", func(t *testing.T) {
		t.Parallel()
		eachTap(t, func(t *testing.T, r *sendOutRig) {
			r.sendsTo(t, "NO-SUCH-PLACE")
			trip, err := r.tap(t)
			if err != nil || trip != (dispatch.Trip{None: protocol.NoTripNoPlace}) || !done(t, r) || len(r.moves(t)) != 0 {
				t.Errorf("answered %+v, %v; the tap done %v; orders %v; want the tap alone and %s", trip, err, done(t, r), r.moves(t), protocol.NoTripNoPlace)
			}
		})
	})
	t.Run("CLEAR of a bin a robot holds", func(t *testing.T) {
		t.Parallel()
		r := newSendOutRig(t, testDB(t), true)
		testdb.StrangerHolds(t, r.db, r.bin)
		var robot int64
		testutil.MustNoErr(t, r.db.QueryRow(`SELECT order_id FROM reservations WHERE bin_id = $1`, r.bin).Scan(&robot), "the holder")
		testutil.MustNoErr(t, reservations.Confirm(r.db, robot, r.bin), "the robot's hold")
		trip, err := r.tap(t)
		var holder int64
		var state string
		testutil.MustNoErr(t, r.db.QueryRow(`SELECT order_id, state FROM reservations WHERE bin_id = $1`, r.bin).Scan(&holder, &state), "the hold")
		if err != nil || trip != (dispatch.Trip{None: protocol.NoTripRobot}) || !done(t, r) || len(r.moves(t)) != 0 || holder != robot || state != "confirmed" {
			t.Errorf("answered %+v, %v; the tap done %v; orders %v; the bin held by %d (%s), want the CLEAR alone, %s and the robot's hold (%d)",
				trip, err, done(t, r), r.moves(t), holder, state, protocol.NoTripRobot, robot)
		}
	})
	t.Run("a database fault", func(t *testing.T) {
		t.Parallel()
		eachTap(t, func(t *testing.T, r *sendOutRig) {
			_, err := r.db.Exec(`CREATE FUNCTION so_fault() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'so_fault'; END $$;
				CREATE TRIGGER so_fault BEFORE INSERT ON orders FOR EACH ROW EXECUTE FUNCTION so_fault()`)
			testutil.MustNoErr(t, err, "a database that takes no order")
			before := r.read(t)
			trip, err := r.tap(t)
			after := r.read(t)
			if err == nil || !strings.Contains(err.Error(), "so_fault") || trip != (dispatch.Trip{}) || after.PayloadCode != before.PayloadCode ||
				after.UOPRemaining != before.UOPRemaining || after.DeltaEpoch != before.DeltaEpoch {
				t.Errorf("answered %+v, %v; the bin holds %d of %q at %d, want the fault and %d of %q at %d", trip, err,
					after.UOPRemaining, after.PayloadCode, after.DeltaEpoch, before.UOPRemaining, before.PayloadCode, before.DeltaEpoch)
			}
		})
	})
}

// move is the one order that leaves the window, once ok holds of it.
func (r *sendOutRig) move(t *testing.T, what string, ok func(*orders.Order) bool) *orders.Order {
	t.Helper()
	var o *orders.Order
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		moves := r.moves(t)
		if len(moves) != 1 {
			t.Fatalf("%s: orders %v leave the window, want one", what, moves)
		}
		var err error
		o, err = r.db.GetOrderByUUID(moves[0])
		testutil.MustNoErr(t, err, "the move")
		if ok(o) {
			return o
		}
	}
	t.Fatalf("%s: order %d is %s to %s", what, o.ID, o.Status, o.DeliveryNode)
	return nil
}

func atTheFleet(o *orders.Order) bool { return o.VendorOrderID != "" }

// TestSendOut_ADropTakenBeforeThePass: the tap writes the order pending, with
// the drop it chose, and answers while a pass holds the scan lock. When
// another bin has taken that drop by the time a pass reads the order, the move
// goes to another slot of the same group, as a parked store does
// (TestScanner_AParkedStoreWhoseChosenSlotFilledChoosesAgain, fulfillment).
func TestSendOut_ADropTakenBeforeThePass(t *testing.T) {
	t.Parallel()
	eachTap(t, func(t *testing.T, r *sendOutRig) {
		second := &nodes.Node{Name: "SO-S2", NodeTypeID: &storNodeType(t, r.db).ID, ParentID: &r.out.ID, Enabled: true}
		testutil.MustNoErr(t, r.db.CreateNode(second), "a second slot")
		var chosen string
		r.eng.door(func() {
			trip, err := r.tap(t)
			testutil.MustNoErr(t, err, "the tap")
			o := r.move(t, "after the tap", func(o *orders.Order) bool { return o.EdgeUUID == trip.Order })
			if chosen = o.DeliveryNode; o.Status != protocol.StatusPending || (chosen != "SO-S1" && chosen != "SO-S2") {
				t.Fatalf("the tap left order %d %s to %s, want it pending to a slot of %s", o.ID, o.Status, chosen, r.out.Name)
			}
			slot, err := r.db.GetNodeByName(chosen)
			testutil.MustNoErr(t, err, "the chosen slot")
			createTestBinAtNode(t, r.db, "", slot.ID, "SO-TAKES-IT")
		})
		o := r.move(t, "after the pass", atTheFleet)
		if o.DeliveryNode == chosen || !strings.HasPrefix(o.DeliveryNode, "SO-S") {
			t.Errorf("the move goes to %s, where another bin stands; want the other slot (first chosen: %s)", o.DeliveryNode, chosen)
		}
	})
}

// TestSendOut_CoreStopsBeforeThePass: a Core that stops after the tap's commit,
// with nothing answered and no robot asked, has the order on its rows: the next
// Core sends the bin on.
func TestSendOut_CoreStopsBeforeThePass(t *testing.T) {
	t.Parallel()
	eachTap(t, func(t *testing.T, r *sendOutRig) {
		r.eng.fulfillment.Door(func() { r.eng.fulfillment.HoldWhile(func() bool { return true }) })
		trip, err := r.tap(t)
		testutil.MustNoErr(t, err, "the tap")
		r.eng.Stop()
		if o := r.move(t, "at the stop", func(*orders.Order) bool { return true }); o.EdgeUUID != trip.Order || atTheFleet(o) {
			t.Fatalf("fixture: the stopped Core left order %d %s (vendor order %q), want it waiting for a pass", o.ID, o.Status, o.VendorOrderID)
		}
		r.eng = newTestEngine(t, r.db, simulator.New())
		r.move(t, "the next Core", atTheFleet)
	})
}

// TestWindowTap_TheMoveIsPlannedOnTheBinAsWritten: the bin a move's drop is
// chosen for, told before the tap writes, is the bin the tap then writes, for
// every kind of LOAD and CLEAR.
// MUTATION: leave out asCarrier in loadedBin, or the totes in clearedBin.
func TestWindowTap_TheMoveIsPlannedOnTheBinAsWritten(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newUnstartedEngine(t, db, simulator.New())
	_, win, part := testdb.SetupTestData(t, db)
	loaders := service.NewLoaderService(db, nil)
	holds, err := loaders.CreateLoader(service.LoaderCreate{Name: "WT-HOLDS", Role: "produce"})
	testutil.MustNoErr(t, err, "a loader")
	testutil.MustNoErr(t, db.SetHoldLoaded(holds, true, 10), "that holds what it loads")
	held := &nodes.Node{Name: "WT-HELD", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(held), "its window")
	testutil.MustNoErr(t, loaders.SetHome(holds, held.ID, "", "home", 0), "its window")

	four, two := 4, 2
	tote := &bins.BinType{Code: "WT-TOTE", TotesPerLayer: &four}
	testutil.MustNoErr(t, db.CreateBinType(tote), "a tote type")
	cart, marker := s2CartType(t, db, "WT-CART")
	ten := int64(10)
	load := func(tap WindowTap, replace bool) error {
		_, _, _, err := eng.LoadAtWindow(tap, `{"items":[]}`, part.Code, &ten, replace)
		return err
	}
	clear := func(tap WindowTap, typ *int64, stamp bins.BareStamp, layers *int) error {
		_, _, err := eng.ClearAtWindow(tap, typ, stamp, layers)
		return err
	}
	for _, tc := range []struct {
		name string
		node int64
		held string        // the part on the bin before the tap
		typ  *bins.BinType // and its type, nil for the fixture's
		lock string        // and who locks it
		as   func(*bins.Bin) (*bins.Bin, error)
		tap  func(WindowTap) error
	}{
		{"LOAD of an empty", win.ID, "", nil, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.loadedBin(b, part.Code, &ten, false, false) },
			func(tap WindowTap) error { return load(tap, false) }},
		{"LOAD where the window holds", held.ID, "", nil, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.loadedBin(b, part.Code, &ten, false, true) },
			func(tap WindowTap) error { return load(tap, false) }},
		{"LOAD of a bare cart", win.ID, "", marker, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.loadedBin(b, part.Code, &ten, false, false) },
			func(tap WindowTap) error { return load(tap, false) }},
		{"LOAD that replaces a tote", win.ID, part.Code, tote, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.loadedBin(b, part.Code, &ten, true, false) },
			func(tap WindowTap) error { return load(tap, true) }},
		{"CLEAR", win.ID, part.Code, nil, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, nil, bins.StampNone, nil) },
			func(tap WindowTap) error { return clear(tap, nil, bins.StampNone, nil) }},
		{"CLEAR of a bin the hold locks", win.ID, part.Code, nil, "hold",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, nil, bins.StampNone, nil) },
			func(tap WindowTap) error { return clear(tap, nil, bins.StampNone, nil) }},
		{"CLEAR of a bin a person locks", win.ID, part.Code, nil, "someone",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, nil, bins.StampNone, nil) },
			func(tap WindowTap) error { return clear(tap, nil, bins.StampNone, nil) }},
		{"CLEAR re-typed, two layers high", win.ID, part.Code, nil, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, &tote.ID, bins.StampNone, &two) },
			func(tap WindowTap) error { return clear(tap, &tote.ID, bins.StampNone, &two) }},
		{"CLEAR at a stage 1", win.ID, part.Code, cart, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, nil, bins.StampMarker, nil) },
			func(tap WindowTap) error { return clear(tap, nil, bins.StampMarker, nil) }},
		{"CLEAR of a bare cart", win.ID, "", marker, "",
			func(b *bins.Bin) (*bins.Bin, error) { return eng.clearedBin(b, nil, bins.StampCarrier, nil) },
			func(tap WindowTap) error { return clear(tap, nil, bins.StampCarrier, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) { // serial: the rows share one database
			id := createTestBinAtNode(t, db, tc.held, tc.node, "WT-"+strings.ReplaceAll(tc.name, " ", "-")).ID
			if tc.typ != nil {
				_, err := db.Exec(`UPDATE bins SET bin_type_id = $2, totes_on_cart = 3 WHERE id = $1`, id, tc.typ.ID)
				testutil.MustNoErr(t, err, "its type")
			}
			if tc.lock != "" {
				_, err := db.Exec(`UPDATE bins SET locked = true, locked_by = $2, locked_at = NOW() WHERE id = $1`, id, tc.lock)
				testutil.MustNoErr(t, err, "its lock")
			}
			before, err := db.GetBin(id)
			testutil.MustNoErr(t, err, "the bin before")
			told, err := tc.as(before)
			testutil.MustNoErr(t, err, "the bin as the tap will leave it")
			testutil.MustNoErr(t, tc.tap(WindowTap{Station: "line-1", NodeID: tc.node, Bin: before}), "the tap")
			written, err := db.GetBin(id)
			testutil.MustNoErr(t, err, "the bin after")
			if told, written := chosenBy(told), chosenBy(written); told != written {
				t.Errorf("told %+v\nwritten %+v", told, written)
			}
		})
	}
}

// binChoice is what the choice of a drop reads of a bin.
type binChoice struct {
	typeID          int64
	typeCode        string
	bare, locked    bool
	perLayer, totes sql.NullInt64
	part, status    string
	count, capacity int
	confirmed       bool
	state           string
}

func chosenBy(b *bins.Bin) binChoice {
	n := func(v *int) sql.NullInt64 {
		if v == nil {
			return sql.NullInt64{}
		}
		return sql.NullInt64{Int64: int64(*v), Valid: true}
	}
	return binChoice{typeID: b.BinTypeID, typeCode: b.BinTypeCode, bare: b.BinTypeBare, locked: b.Locked,
		perLayer: n(b.TotesPerLayer), totes: n(b.TotesOnCart), part: b.PayloadCode, status: string(b.Status),
		count: b.UOPRemaining, capacity: b.UOPCapacity, confirmed: b.ManifestConfirmed, state: string(b.CarrierState())}
}
