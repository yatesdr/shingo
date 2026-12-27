//go:build docker

package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// set_down_return_docker_test.go: a bin a cancelled or failed order set down
// short of its last drop goes home by a move that names it (set_down_return.go).

// setDownRig is one order mid-relay: it fetched its bin off SD-SRC, set it down
// on SD-STG (claim kept, as an intermediate drop keeps it), and would lift it
// again there for SD-LINE. Its robot is AMR-SD.
type setDownRig struct {
	db      *store.DB
	eng     *Engine
	backend *testdb.MockTrackingBackend
	bin     int64
	order   *orders.Order
	src     *nodes.Node
}

// first runs on the database before the order is made.
func newSetDownRig(t *testing.T, first ...func(*store.DB)) setDownRig {
	t.Helper()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)
	node := func(name string) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
		return n
	}
	src, stg := node("SD-SRC"), node("SD-STG")
	node("SD-LINE")
	for _, f := range first {
		f(db)
	}
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.Status = "sd-relay", "edge.sd", protocol.StatusInTransit
		o.SourceNode, o.DeliveryNode, o.ProcessNode = src.Name, "SD-LINE", "SD-LINE"
		o.StepsJSON = `[{"action":"pickup","node":"SD-SRC"},{"action":"dropoff","node":"SD-STG"},` +
			`{"action":"pickup","node":"SD-STG"},{"action":"dropoff","node":"SD-LINE"}]`
	})
	_, err := db.Exec(`UPDATE orders SET robot_id='AMR-SD' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "the order's robot")
	b := testdb.CreateBinAtNode(t, db, sd.Payload.Code, stg.ID, "SD-BIN")
	testdb.SeedCartRow(t, db, o.ID, b.ID, 0, 1)
	testdb.SeedCartRow(t, db, o.ID, b.ID, 2, 3)
	testdb.ClaimBinForTest(t, db, b.ID, o.ID)
	o, err = db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "re-read the order")
	return setDownRig{db: db, eng: eng, backend: backend, bin: b.ID, order: o, src: src}
}

// end ends the order through the lifecycle, as Core does: cancelled, or failed
// with code; the handlers then run and the after-queue is drained.
func (r setDownRig) end(t *testing.T, status protocol.Status, code string) {
	t.Helper()
	lc := r.eng.dispatcher.Lifecycle()
	if status == protocol.StatusCancelled {
		lc.CancelOrder(r.order, r.order.StationUID, "cancelled by operator",
			dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "tester"})
	} else {
		testutil.MustNoErr(t, lc.Fail(r.order, r.order.StationUID, code, "the robot faulted"), "fail the order")
	}
	r.eng.after.settle()
}

// returns is every order that returns the rig's order's bin.
func (r setDownRig) returns(t *testing.T) []*orders.Order {
	t.Helper()
	ords, err := r.db.ListOrdersByBin(r.bin, 20)
	testutil.MustNoErr(t, err, "the bin's orders")
	var out []*orders.Order
	for _, o := range ords {
		if o.RecoversOrderID != nil && *o.RecoversOrderID == r.order.ID {
			out = append(out, o)
		}
	}
	return out
}

// holds counts the hold rows written for the rig's bin.
func (r setDownRig) holds(t *testing.T) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, r.db.QueryRow(`SELECT count(*) FROM recovery_actions WHERE action=$1 AND target_id=$2`,
		actionSetDownReturnHeld, r.bin).Scan(&n), "hold rows")
	return n
}

// TestSetDownReturn_EachBinSetDownShortGoesHome: a cancel returns the bin set
// down short at once, by a move from where it stands to where it was fetched
// from, for any robot, and the station hears it; a failure waits for its robot
// to read idle, then the sweep returns it; a cargo mismatch's failure leaves it
// for a person; a bin another order holds is that order's, with no hold; one whose
// home does not read is asked again, with none.
func TestSetDownReturn_EachBinSetDownShortGoesHome(t *testing.T) {
	t.Parallel()
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		r.end(t, protocol.StatusCancelled, "")
		rets := r.returns(t)
		if len(rets) != 1 {
			t.Fatalf("%d returns, want one", len(rets))
		}
		ret := rets[0]
		if ret.SourceNode != "SD-STG" || ret.DeliveryNode != r.src.Name || ret.NamedBinID == nil ||
			*ret.NamedBinID != r.bin || ret.SourceIntent == dispatch.SourceIntentOnDeck {
			t.Errorf("the return is %s -> %s naming bin %v (intent %q), want SD-STG -> %s naming bin %d, "+
				"for any robot", ret.SourceNode, ret.DeliveryNode, ret.NamedBinID, ret.SourceIntent, r.src.Name, r.bin)
		}
		got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID)
		if len(got) != 1 || got[0].State != protocol.BinReturnReturning || got[0].Destination != r.src.Name {
			t.Errorf("notices = %+v, want one 'returning' to %s", got, r.src.Name)
		}
	})
	t.Run("failed, after its robot reads idle", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		busy := dispatchableRobot("AMR-SD")
		busy.Busy = true
		cacheRobot(r.eng, busy)
		r.end(t, protocol.StatusFailed, "fleet_failed")
		if n := len(r.returns(t)); n != 0 {
			t.Fatalf("%d returns while the failed order's robot is busy, want none", n)
		}
		cacheRobot(r.eng, dispatchableRobot("AMR-SD"))
		r.eng.sweepStrandedBins()
		if n := len(r.returns(t)); n != 1 {
			t.Errorf("%d returns once the robot reads idle, want one", n)
		}
	})
	t.Run("failed, its robot busy past the window", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		busy := dispatchableRobot("AMR-SD")
		busy.Busy = true
		cacheRobot(r.eng, busy)
		r.end(t, protocol.StatusFailed, "fleet_failed")
		r.eng.sweepStrandedBins()
		if held := r.holds(t); held != 0 {
			t.Fatalf("%d hold rows inside the window, want none: the bin waits for its robot", held)
		}
		// The failure ended three hours ago, past the two-hour window.
		_, err := r.db.Exec(`UPDATE order_history SET created_at = created_at - interval '3 hours' WHERE order_id=$1`,
			r.order.ID)
		testutil.MustNoErr(t, err, "age the failure's row")
		_, err = r.db.Exec(`UPDATE orders SET updated_at = updated_at - interval '3 hours' WHERE id=$1`, r.order.ID)
		testutil.MustNoErr(t, err, "age the failed order")
		r.eng.sweepStrandedBins()
		r.eng.sweepStrandedBins()
		got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID)
		if n, held := len(r.returns(t)), r.holds(t); n != 0 || held != 1 || len(got) != 1 ||
			got[0].State != protocol.BinReturnHeld {
			t.Errorf("%d returns, %d hold rows, notices %+v once the window passed with the robot busy, "+
				"want none, one, and one 'held'", n, held, got)
		}
		// The station's line names no place (the Edge's BinReturnLine): the
		// reason says where the bin is, and the window as a person reads it.
		if want := "set down at SD-STG; its robot AMR-SD did not read idle within the 2h 00m window"; len(got) == 1 &&
			got[0].Reason != want {
			t.Errorf("the held notice's reason is %q, want %q", got[0].Reason, want)
		}
	})
	t.Run("failed with the cargo not the ledger's", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		cacheRobot(r.eng, dispatchableRobot("AMR-SD"))
		r.end(t, protocol.StatusFailed, codeCargoLedgerMismatch)
		r.eng.sweepStrandedBins()
		if n := len(r.returns(t)); n != 0 {
			t.Errorf("%d returns after a cargo mismatch, want none: a person sorts it out", n)
		}
	})
	t.Run("its home full, then free", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		full := testdb.CreateBinAtNode(t, r.db, "PART-A", r.src.ID, "SD-FULL")
		said := func(when, want string) {
			t.Helper()
			got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID)
			var states []string
			for _, n := range got {
				states = append(states, n.State)
			}
			if s := strings.Join(states, ","); s != want || r.holds(t) != 1 {
				t.Errorf("%s: the station was told %q with %d hold rows, want %q with one", when, s, r.holds(t), want)
			}
		}
		r.end(t, protocol.StatusCancelled, "")
		r.eng.sweepStrandedBins()
		r.eng.sweepStrandedBins()
		said("its home full through two sweeps", protocol.BinReturnHeld)
		_, err := r.db.Exec(`UPDATE bins SET node_id=NULL WHERE id=$1`, full.ID)
		testutil.MustNoErr(t, err, "free its home")
		r.eng.sweepStrandedBins()
		r.eng.sweepStrandedBins()
		said("once its home is free", protocol.BinReturnHeld+","+protocol.BinReturnReturning)
		if n := len(r.returns(t)); n != 1 {
			t.Errorf("%d returns once its home is free, want one", n)
		}
	})
	t.Run("its home not read, then read", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		withTableHidden(t, r.db, "node_bin_types", func() {
			r.end(t, protocol.StatusCancelled, "")
			r.eng.sweepStrandedBins()
		})
		if got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID); len(r.returns(t))+r.holds(t)+len(got) != 0 {
			t.Errorf("its home unread: %d returns, %d hold rows, notices %+v; want none", len(r.returns(t)), r.holds(t), got)
		}
		r.eng.sweepStrandedBins()
		if n := len(r.returns(t)); n != 1 || r.holds(t) != 0 {
			t.Errorf("%d returns and %d hold rows once its home reads, want one and none", n, r.holds(t))
		}
	})
	t.Run("set down on its home already", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		bin, err := r.db.GetBin(r.bin)
		testutil.MustNoErr(t, err, "the bin")
		_, err = r.db.Exec(`UPDATE payloads SET uop_capacity=100 WHERE code=$1`, bin.PayloadCode)
		testutil.MustNoErr(t, err, "the part's count")
		_, err = r.db.Exec(`UPDATE bins SET uop_remaining=40 WHERE id=$1`, r.bin)
		testutil.MustNoErr(t, err, "a partial")
		testutil.MustNoErr(t, r.db.ReplacePlantClaims("PROC-SD",
			[]plantclaims.StyleRow{{ProcessID: "PROC-SD", StyleID: "STY", ConfigGen: 1, IsActive: true}},
			[]plantclaims.ClaimRow{{ProcessID: "PROC-SD", StyleID: "STY", CoreNodeName: r.src.Name, Role: protocol.ClaimRoleProduce,
				SwapMode: protocol.SwapModeSimple, PayloadCode: bin.PayloadCode, PartialDestination: "SD-STG"}}, 0), "its line's claim")
		r.end(t, protocol.StatusCancelled, "")
		got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID)
		if n, held := len(r.returns(t)), r.holds(t); n != 0 || held != 0 || len(got) != 0 {
			t.Errorf("%d returns, %d hold rows, notices %+v for a partial standing on its partial home, want none", n, held, got)
		}
	})
	t.Run("another order holding the bin", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		// Ended with no handler, so the soft hold is taken before the sweep's
		// return is tried: the end releases the order's own.
		_, err := r.db.TerminalizeOrder(r.order.ID, protocol.StatusCancelled, "cancelled by operator")
		testutil.MustNoErr(t, err, "end the order")
		other := testdb.CreateOrder(t, r.db, func(o *orders.Order) { o.EdgeUUID = "sd-other" })
		testdb.ReserveBin(t, r.db, other.ID, r.bin)
		r.eng.sweepStrandedBins()
		got, _ := binReturnNotices(t, r.db, r.order.EdgeUUID)
		if n, held := len(r.returns(t)), r.holds(t); n != 0 || held != 0 || len(got) != 0 {
			t.Errorf("%d returns, %d hold rows and %d notices with another order holding the bin, "+
				"want none: the bin is that order's", n, held, len(got))
		}
	})
}

// TestSetDownReturn_TheRightSpareStaysOnItsKeptSpot: a swap's fetch names SD-STG
// as its kept spot, and its bin stands there when the order ends. The right
// spare stays, whoever ended the order and however: a person, its partner's
// end, the idle rule, a failure. A changeover's act clears the spot, on the
// order itself or by the pair rule through its partner, and so does Core giving
// up on sending the order home; a bin that is not the right spare goes home too.
// No pass of the sweep changes the answer.
func TestSetDownReturn_TheRightSpareStaysOnItsKeptSpot(t *testing.T) {
	t.Parallel()
	const byHand, idle, act = protocol.TermOperatorCancelled, protocol.TermAbandoned, protocol.TermNotNeeded
	for _, c := range []struct {
		name  string
		set   string            // done to the rig's rows before the end
		pair  bool              // the leg that clears the line stands beside it, made first, and is the one ended
		end   protocol.TermCode // how: act is a changeover's START, "fleet_failed" a failure
		code  protocol.TermCode // how the rig's order then reads
		stays bool
	}{
		{name: "a person's cancel", end: byHand, code: byHand, stays: true},
		{name: "a person's cancel of its partner", pair: true, end: byHand, code: protocol.TermPeerTerminal, stays: true},
		{name: "the idle rule", end: idle, code: idle, stays: true},
		{name: "a failure", end: "fleet_failed", code: "fleet_failed", stays: true},
		{name: "a changeover's act", end: act, code: act},
		{name: "a changeover's act, its partner first", pair: true, end: act, code: protocol.TermPeerTerminal},
		{name: "Core giving up on sending it home", end: idle, code: idle,
			set: `UPDATE orders SET steps_json = replace(steps_json, '"action":"dropoff","node":"SD-STG"',
				'"action":"dropoff","node":"SD-STG","redirect":{}')`},
		{name: "a person's cancel, another part's bin on the spot", end: byHand, code: byHand,
			set: `UPDATE bins SET payload_code='SD-OTHER'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var evac *orders.Order
			r := newSetDownRig(t, func(db *store.DB) {
				if c.pair {
					evac = testdb.CreateOrder(t, db, func(o *orders.Order) {
						o.EdgeUUID, o.StationUID, o.Status, o.SiblingOrderUUID = "sd-evac", "edge.sd", protocol.StatusStaged, "sd-relay"
						o.SourceNode, o.DeliveryNode, o.ProcessNode = "SD-LINE", "SD-SRC", "SD-LINE"
						o.StepsJSON = `[{"action":"wait","node":"SD-LINE"},{"action":"pickup","node":"SD-LINE"},{"action":"dropoff","node":"SD-SRC"}]`
					})
				}
			})
			for _, sql := range []string{`UPDATE orders SET payload_code = (SELECT payload_code FROM bins WHERE label='SD-BIN'),
				steps_json = replace(steps_json, '"action":"pickup","node":"SD-SRC"', '"action":"pickup","node":"SD-SRC","spare_node":"SD-STG"')
				WHERE edge_uuid='sd-relay'`, c.set} {
				if sql != "" {
					_, err := r.db.Exec(sql)
					testutil.MustNoErr(t, err, sql)
				}
			}
			ended := r.order
			if c.pair {
				ended = evac
				_, err := r.db.Exec(`UPDATE orders SET sibling_order_uuid='sd-evac' WHERE edge_uuid='sd-relay'`)
				testutil.MustNoErr(t, err, "the pair")
			}
			ended, err := r.db.GetOrder(ended.ID)
			testutil.MustNoErr(t, err, "re-read the order to end")

			cacheRobot(r.eng, dispatchableRobot("AMR-SD"))
			switch c.end {
			case act:
				did, err := r.eng.dispatcher.ChangeoverOrders("edge.sd", protocol.ChangeoverAsk{Process: "PROC-SD", Changeover: 1,
					Origin: "7b0f3c1e-52a4-4c1d-9a53-0d3e6b8f2a10", Nodes: []string{"SD-LINE", "SD-STG"}}, true)
				testutil.MustNoErr(t, err, "START's act")
				if len(did) == 0 {
					t.Fatal("fixture: the act picked no order")
				}
			case "fleet_failed":
				testutil.MustNoErr(t, r.eng.dispatcher.Lifecycle().Fail(ended, ended.StationUID, string(c.end), "the robot faulted"), "fail it")
			default:
				r.eng.dispatcher.Lifecycle().CancelOrder(ended, ended.StationUID, "ended", dispatch.CancelCause{Code: c.end})
			}
			r.eng.after.settle()
			r.eng.sweepStrandedBins()
			r.eng.sweepStrandedBins()

			o, err := r.db.GetOrder(r.order.ID)
			testutil.MustNoErr(t, err, "the ended order")
			hist, err := r.db.LatestOrderHistoryForStatus(o.ID, o.Status)
			testutil.MustNoErr(t, err, "how it ended")
			if !protocol.IsTerminal(o.Status) || hist.Code != string(c.code) {
				t.Fatalf("fixture: the order is %s, coded %q, want it ended %q", o.Status, hist.Code, c.code)
			}
			got, _ := binReturnNotices(t, r.db, o.EdgeUUID)
			n, held := len(r.returns(t)), r.holds(t)
			if c.stays && (n != 0 || held != 0 || len(got) != 0) {
				t.Errorf("%d returns, %d hold rows, notices %+v, want the right spare left where it stands", n, held, got)
			}
			if !c.stays && n != 1 {
				t.Errorf("%d returns (%d hold rows, notices %+v), want the bin taken home", n, held, got)
			}
		})
	}
}

// TestSetDownReturn_TheSweepMakesOnlyAMissingReturn: an order that ended with
// no handler to see it (Core down) has its return made by the sweep, once; and
// a return a person cancelled is not tried again, by this engine or the next.
func TestSetDownReturn_TheSweepMakesOnlyAMissingReturn(t *testing.T) {
	t.Parallel()
	t.Run("ended while Core was down", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		_, err := r.db.TerminalizeOrder(r.order.ID, protocol.StatusCancelled, "cancelled while Core was down")
		testutil.MustNoErr(t, err, "end the order with no handler")
		r.eng.sweepStrandedBins()
		r.eng.sweepStrandedBins()
		newTestEngine(t, r.db, testdb.NewTrackingBackend()).sweepStrandedBins()
		if n := len(r.returns(t)); n != 1 {
			t.Errorf("%d returns from three sweeps, want one", n)
		}
	})
	t.Run("the return cancelled", func(t *testing.T) {
		t.Parallel()
		r := newSetDownRig(t)
		r.end(t, protocol.StatusCancelled, "")
		rets := r.returns(t)
		if len(rets) != 1 {
			t.Fatalf("%d returns, want one", len(rets))
		}
		r.eng.dispatcher.Lifecycle().CancelOrder(rets[0], "", "cancelled by a person",
			dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "tester"})
		r.eng.after.settle()
		r.eng.sweepStrandedBins()
		newTestEngine(t, r.db, testdb.NewTrackingBackend()).sweepStrandedBins()
		if n := len(r.returns(t)); n != 1 {
			t.Errorf("%d returns after the first was cancelled, want that one alone: one try, then a person", n)
		}
		if held := r.holds(t); held != 0 {
			t.Errorf("%d hold rows for the bin: a second attempt was made and refused, want none made", held)
		}
	})
}

// TestSetDownReturn_ItsJobIsItsOwn: a failed order's fleet job still running,
// its set-down bin's return gets a job of its own (dispatch's vendor id embeds
// the order's id). The fleet's reports for each job resolve to that job's
// order (GetOrderByVendorID, which answers one row by LIMIT 1), and the
// terminate chase stops the failed order's job, never the return's.
func TestSetDownReturn_ItsJobIsItsOwn(t *testing.T) {
	t.Parallel()
	r := newSetDownRig(t)
	const job = "sg-sd-carrier"
	testutil.MustNoErr(t, r.db.UpdateOrderVendor(r.order.ID, job, "RUNNING", "AMR-SD"), "the failed order's job")
	cacheRobot(r.eng, dispatchableRobot("AMR-SD"))
	r.end(t, protocol.StatusFailed, "fleet_failed")
	rets := r.returns(t)
	if len(rets) != 1 {
		t.Fatalf("%d returns, want one", len(rets))
	}
	ret, err := r.db.GetOrder(rets[0].ID)
	testutil.MustNoErr(t, err, "re-read the return")
	if ret.VendorOrderID == "" {
		t.Fatalf("the return was not dispatched: no job to tell apart")
	}
	if ret.VendorOrderID == job {
		t.Errorf("the return rides the failed order's job %s, want one of its own", job)
	}
	for _, c := range []struct {
		job  string
		want int64
	}{{job, r.order.ID}, {ret.VendorOrderID, ret.ID}} {
		got, err := r.db.GetOrderByVendorID(c.job)
		if err != nil || got == nil || got.ID != c.want {
			var id int64
			if got != nil {
				id = got.ID
			}
			t.Errorf("the fleet's reports for %s resolve to order %d (%v), want order %d", c.job, id, err, c.want)
		}
	}

	_, err = r.db.Exec(`UPDATE orders SET vendor_state = 'RUNNING', updated_at = now() - interval '1 minute' WHERE id = $1`,
		r.order.ID)
	testutil.MustNoErr(t, err, "the failed order's job still running, past the chase's settle")
	before := map[string]int{}
	for _, id := range r.backend.CancelRequests() {
		before[id]++
	}
	fl := &chaseFleet{state: map[string]string{job: "RUNNING", ret.VendorOrderID: "RUNNING"}}
	r.eng.chaseUnterminatedOrders(fl, map[int64]int{})
	stops := map[string]int{}
	for _, id := range r.backend.CancelRequests() {
		stops[id]++
	}
	if stops[job]-before[job] != 1 || stops[ret.VendorOrderID] != 0 {
		t.Errorf("the chase stopped %v (before it: %v), want the failed order's job %s once and never the return's %s",
			stops, before, job, ret.VendorOrderID)
	}
}
