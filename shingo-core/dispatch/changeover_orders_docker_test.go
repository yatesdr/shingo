//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// changeover_orders_docker_test.go — a changeover's look and act
// (changeover_orders.go), on one cell holding an order in each state of SHAPE
// section 7's table, built with the redirect's fixtures (rdLeg, rdBin).

// TestChangeoverOrders_EachOrderByWhatItsRobotHasDone: the look picks the
// station's orders whose rest sets a bin on the changing node and answers each
// by what its robot has done, writing nothing; the act does it: the waiting
// robot with a bin is sent home, every other picked order is cancelled, coded
// not_needed, with the act's reason. An evac that has not lifted is the process's and is picked; one
// that has lifted, an order to a node the ask does not name, and the asking
// changeover's own order, are not; a CANCEL's look (OnlyOrigin) picks that own
// order alone. After the act a second look picks nothing, and the act asked
// again writes nothing but the end of an old order that reached Core since.
func TestChangeoverOrders_EachOrderByWhatItsRobotHasDone(t *testing.T) {
	t.Parallel()
	c := newRPCell(t, "COA", protocol.ClaimRoleConsume, "COA-OUT", "")
	line := c.line.Name
	other := prNode(t, c.db, "COA-OTHER").Name
	setStatus := func(o *orders.Order, s protocol.Status) {
		_, err := c.db.Exec(`UPDATE orders SET status=$1 WHERE id=$2`, string(s), o.ID)
		testutil.MustNoErr(t, err, "status")
	}
	store := func(name string) string { return prNode(t, c.db, name).Name }

	testdb.CreateOrder(t, c.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.SourceNode, o.DeliveryNode = "co-queued", "line-1", store("COA-S1"), line
	})
	b := rdBin(c, "COA-B", c.part, prNode(t, c.db, "COA-S2").ID, 100)
	rdLeg(c, "co-nothing-lifted", []resolvedStep{rlWait(line, WaitKindStation), vsPick("COA-S2"), vsDrop(line)},
		map[int]int64{1: b.ID}, map[int64]string{b.ID: "COA-S2"})
	cb := rdBin(c, "COA-C", c.part, c.line.ID, 100)
	carried := rdLeg(c, "co-waiting-carried", []resolvedStep{vsPick(store("COA-S3")), rlWait(line, WaitKindStation), vsDrop(line)},
		map[int]int64{0: cb.ID}, map[int64]string{cb.ID: "_TRANSIT"})
	_, err := c.db.Exec(`UPDATE orders SET robot_id='AMR-7' WHERE id=$1`, carried.ID)
	testutil.MustNoErr(t, err, "robot")
	dbin := rdBin(c, "COA-D", c.part, c.line.ID, 100)
	rdLeg(c, "co-core-wait", []resolvedStep{vsPick(store("COA-S4")), rlWait(line, WaitKindVacate), vsDrop(line)},
		map[int]int64{0: dbin.ID}, map[int64]string{dbin.ID: "_TRANSIT"})
	eb := rdBin(c, "COA-E", c.part, c.line.ID, 100)
	setStatus(rdLeg(c, "co-moving", []resolvedStep{vsPick(store("COA-S5")), vsDrop(line)},
		map[int]int64{0: eb.ID}, map[int64]string{eb.ID: "_TRANSIT"}), protocol.StatusInTransit)
	fb := rdBin(c, "COA-F", c.part, c.line.ID, 100)
	setStatus(rdLeg(c, "co-faulted", []resolvedStep{vsPick(store("COA-S6")), vsDrop(line)},
		map[int]int64{0: fb.ID}, map[int64]string{fb.ID: "_TRANSIT"}), protocol.StatusFaulted)
	gb := rdBin(c, "COA-G", c.part, c.line.ID, 0)
	lifted := rdLeg(c, "co-evac-lifted", []resolvedStep{vsPick(line), vsDrop("COA-OUT")},
		map[int]int64{0: gb.ID}, map[int64]string{gb.ID: "_TRANSIT"})
	setStatus(lifted, protocol.StatusInTransit)
	testutil.MustNoErr(t, c.db.AdvanceOrderStepsDone(lifted.ID, 1), "its lift's block finished")
	ib := rdBin(c, "COA-I", c.part, c.line.ID, 0)
	setStatus(rdLeg(c, "co-evac-unlifted", []resolvedStep{vsPick(line), vsDrop("COA-OUT")},
		map[int]int64{0: ib.ID}, map[int64]string{ib.ID: line}), protocol.StatusInTransit)
	jb := rdBin(c, "COA-J", c.part, c.line.ID, 0)
	own := rdLeg(c, "co-own", []resolvedStep{vsPick(line), vsDrop("COA-OUT")},
		map[int]int64{0: jb.ID}, map[int64]string{jb.ID: line})
	const origin = "6f1c2a7e-0000-4000-8000-00000000c0a7"
	_, err = c.db.Exec(`UPDATE orders SET origin_id=$1 WHERE id=$2`, origin, own.ID)
	testutil.MustNoErr(t, err, "the changeover's own order")
	hb := rdBin(c, "COA-H", c.part, c.line.ID, 100)
	rdLeg(c, "co-elsewhere", []resolvedStep{vsPick(store("COA-S8")), rlWait(other, WaitKindStation), vsDrop(other)},
		map[int]int64{0: hb.ID}, map[int64]string{hb.ID: "_TRANSIT"})

	want := map[string]string{
		"co-queued":          protocol.ChangeoverCancel,
		"co-nothing-lifted":  protocol.ChangeoverCancel,
		"co-waiting-carried": protocol.ChangeoverRedirect,
		"co-core-wait":       protocol.ChangeoverRecover,
		"co-moving":          protocol.ChangeoverRecover,
		"co-faulted":         protocol.ChangeoverFaulted,
		"co-evac-unlifted":   protocol.ChangeoverCancel,
	}
	ask := protocol.ChangeoverAsk{Process: "COA-PROC", Nodes: []string{line, "COA-SPOT"}, Changeover: 7, Origin: origin}
	before := map[string]*orders.Order{}
	for uuid := range want {
		before[uuid] = prReloadUUID(t, c.db, uuid)
	}
	check := func(stage string, got []protocol.ChangeoverOrder) {
		t.Helper()
		seen := map[string]bool{}
		for _, o := range got {
			seen[o.OrderUUID] = true
			if w, ok := want[o.OrderUUID]; !ok || o.Verdict != w || o.Node != line {
				t.Errorf("%s: %s at %s answered %s (%s), want %q at %s", stage, o.OrderUUID, o.Node, o.Verdict, o.Why, w, line)
			}
		}
		for uuid := range want {
			if !seen[uuid] {
				t.Errorf("%s: %s not picked", stage, uuid)
			}
		}
	}
	look, err := c.d.ChangeoverOrders("line-1", ask, false)
	testutil.MustNoErr(t, err, "look")
	check("look", look)
	for _, o := range look {
		if o.OrderUUID == "co-waiting-carried" && o.Robot != "AMR-7" {
			t.Errorf("the look names robot %q for the waiting order, want AMR-7", o.Robot)
		}
	}
	for uuid, was := range before {
		if now := prReloadUUID(t, c.db, uuid); now.Status != was.Status || now.StepsJSON != was.StepsJSON {
			t.Errorf("the look changed %s: %s → %s", uuid, was.Status, now.Status)
		}
	}

	cancel := ask
	cancel.OnlyOrigin = true
	mine, err := c.d.ChangeoverOrders("line-1", cancel, false)
	testutil.MustNoErr(t, err, "a CANCEL's look")
	if len(mine) != 1 || mine[0].OrderUUID != "co-own" || mine[0].Node != line {
		t.Errorf("a CANCEL's look picked %+v, want the changeover's own order at %s alone", mine, line)
	}

	did, err := c.d.ChangeoverOrders("line-1", ask, true)
	testutil.MustNoErr(t, err, "act")
	check("act", did)
	for uuid, verdict := range want {
		o := prReloadUUID(t, c.db, uuid)
		if verdict == protocol.ChangeoverRedirect {
			if !RedirectedHome(o) || o.Status != protocol.StatusInTransit {
				t.Errorf("%s: redirected %v, %s; want sent home and on its way", uuid, RedirectedHome(o), o.Status)
			}
			continue
		}
		var code, detail string
		testutil.MustNoErr(t, c.db.QueryRow(`SELECT COALESCE(code, ''), COALESCE(detail, '') FROM order_history
			WHERE order_id=$1 AND status='cancelled' ORDER BY id DESC LIMIT 1`, o.ID).Scan(&code, &detail),
			"cancel's code "+uuid)
		if o.Status != protocol.StatusCancelled || code != string(protocol.TermNotNeeded) {
			t.Errorf("%s: %s coded %q, want cancelled coded not_needed", uuid, o.Status, code)
		}
		// The station reads this opening as its CANCEL's act (endedByCancelsAct).
		if !strings.HasPrefix(detail, protocol.CancelReasonChangeoverPrefix+ask.Process+": ") {
			t.Errorf("%s: cancelled with %q, want the act's reason, opening \"changeover of process %s: \"", uuid,
				detail, ask.Process)
		}
	}
	for _, uuid := range []string{"co-evac-lifted", "co-elsewhere", "co-own"} {
		if o := prReloadUUID(t, c.db, uuid); protocol.IsTerminal(o.Status) {
			t.Errorf("%s ended %s: an order the changeover does not pick finishes", uuid, o.Status)
		}
	}
	again, err := c.d.ChangeoverOrders("line-1", ask, false)
	testutil.MustNoErr(t, err, "second look")
	if len(again) != 0 {
		t.Errorf("a second look after the act picked %+v, want none: the redirected order is going home", again)
	}

	// The station asks the act again until nothing old works its line. An act
	// repeated on the orders it has already taken writes nothing, one waiting
	// to be sent home and the recovery of one it cancelled included; one that
	// follows an old order Core had not heard of at the first ends that one.
	kb := rdBin(c, "COA-K", c.part, c.line.ID, 100)
	held := rlWait(line, WaitKindStation)
	held.Redirect = &plan.RedirectHold{}
	rdLeg(c, "co-held-home", []resolvedStep{vsPick("COA-S3"), held, vsDrop(line)},
		map[int]int64{0: kb.ID}, map[int64]string{kb.ID: "_TRANSIT"})
	moving := prReloadUUID(t, c.db, "co-moving")
	testdb.CreateOrder(t, c.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.SourceNode, o.DeliveryNode = "co-recovery", "line-1", line, "COA-S1"
		o.RecoversOrderID = &moving.ID
	})
	was := coWritten(t, c)
	did, err = c.d.ChangeoverOrders("line-1", ask, true)
	testutil.MustNoErr(t, err, "the act again")
	if now := coWritten(t, c); len(did) != 0 || now != was {
		t.Errorf("the act again answered %+v, want nothing done; Core's rows read\n%s\nwant them as the first act left them\n%s",
			did, now, was)
	}
	testdb.CreateOrder(t, c.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.SourceNode, o.DeliveryNode = "co-late", "line-1", "COA-S1", line
	})
	did, err = c.d.ChangeoverOrders("line-1", ask, true)
	testutil.MustNoErr(t, err, "the act again, behind a late order")
	if len(did) != 1 || did[0].OrderUUID != "co-late" || did[0].Verdict != protocol.ChangeoverCancel {
		t.Errorf("the act again answered %+v, want the late order cancelled alone", did)
	}
}

// coWritten is what an act writes, as text: every order, its history, every
// bin, and how many messages Core has sent.
func coWritten(t *testing.T, c rpCell) string {
	t.Helper()
	var all []string
	for _, q := range []string{
		`SELECT COALESCE(string_agg(row_to_json(o)::text, E'\n' ORDER BY o.id), '') FROM orders o`,
		`SELECT COALESCE(string_agg(row_to_json(h)::text, E'\n' ORDER BY h.id), '') FROM order_history h`,
		`SELECT COALESCE(string_agg(row_to_json(b)::text, E'\n' ORDER BY b.id), '') FROM bins b`,
		`SELECT count(*)::text FROM outbox`,
	} {
		var rows string
		testutil.MustNoErr(t, c.db.QueryRow(q).Scan(&rows), "read back what the act wrote")
		all = append(all, rows)
	}
	return strings.Join(all, "\n--\n")
}

// TestChangeoverOrders_ASetAsideBinGoesBackOnTheLineOnlyAtACancel: a tool
// change's bin set aside at staging, its robot parked there. A CANCEL puts it
// back on the line it was lifted off, as its plan would, also when the fleet
// answers only after the act; any other changeover's act sends it by what it
// holds, a full of parts to the inbound source, and sets no bin on the line.
//
// MUTATION: pass false for ask.OnlyOrigin in changeoverAct: both CANCEL rows go
// to the inbound source.
// MUTATION: tag plan.RedirectHold.ToLine json:"-": the late CANCEL goes to the
// inbound source.
func TestChangeoverOrders_ASetAsideBinGoesBackOnTheLineOnlyAtACancel(t *testing.T) {
	t.Parallel()
	const origin = "6f1c2a7e-0000-4000-8000-00000000c0b8"
	for _, tc := range []struct {
		name, prefix string
		cancel, late bool
		want         string
	}{
		{name: "a START", prefix: "COS", want: "pickup@COS-STG wait@COS-IN-WAIT:lane dropoff@COS-IN-L1-S3"},
		{name: "a CANCEL", prefix: "COC", cancel: true, want: "pickup@COC-STG dropoff@COC-LINE"},
		{name: "a CANCEL the fleet answers late", prefix: "COL", cancel: true, late: true, want: "pickup@COL-STG dropoff@COL-LINE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newRPCell(t, tc.prefix, protocol.ClaimRoleConsume, tc.prefix+"-OUT", "")
			stg := prNode(t, c.db, tc.prefix+"-STG")
			in, _, _ := rpLanedGroup(t, c.db, tc.prefix+"-IN")
			_, err := c.db.Exec(`UPDATE style_claims SET inbound_source=$1 WHERE core_node_name=$2`, in.Name, c.line.Name)
			testutil.MustNoErr(t, err, "the line's inbound source")
			a := rdBin(c, tc.prefix+"-A", c.part, c.line.ID, 100)
			o := rdLeg(c, strings.ToLower(tc.prefix), []resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name),
				rlWait(stg.Name, WaitKindStation), vsPick(stg.Name), vsDrop(c.line.Name)},
				map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name})
			ask := protocol.ChangeoverAsk{Process: tc.prefix + "-PROC", Nodes: []string{c.line.Name}, Changeover: 7}
			if tc.cancel {
				_, err := c.db.Exec(`UPDATE orders SET origin_id=$1 WHERE id=$2`, origin, o.ID)
				testutil.MustNoErr(t, err, "the changeover's own order")
				ask.Origin, ask.OnlyOrigin = origin, true
			}
			if tc.late { // a RELEASE the fleet did not answer, which the act must settle first
				c.backend.SetTakeFirstThenFail(0, errTimeout)
				heldPress(c.d, o.EdgeUUID, true)
				c.backend.SetTakeFirstThenFail(0, nil)
				c.backend.SetHeldReadError(errTimeout)
			}
			did, err := c.d.ChangeoverOrders("line-1", ask, true)
			testutil.MustNoErr(t, err, "the act")
			if len(did) != 1 || did[0].Verdict != protocol.ChangeoverRedirect {
				t.Fatalf("the act did %+v, want the one order sent home", did)
			}
			if tc.late {
				held := prReload(t, c.db, o.ID)
				if steps, at := redirectAt(held); at < 0 || steps[at].Redirect.Written {
					t.Fatalf("fixture: the act was not held for the fleet's answer: %s", held.StepsJSON)
				}
				c.backend.SetHeldReadError(nil)
				c.d.RedriveRedirects(o.ID)
			}
			after := prReload(t, c.db, o.ID)
			if rest := rdRest(t, after, 2); rest != tc.want || after.Status != protocol.StatusInTransit {
				t.Errorf("the rest is %q, the order %s; want %q on its way", rest, after.Status, tc.want)
			}
		})
	}
}
