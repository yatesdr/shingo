//go:build docker

package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// redirect_home_docker_test.go — the redirect home (redirect_home.go): a robot parked at a
// station wait with a bin it set down short or carries is sent home with its
// bins in place of what the wait was gating, through the plan-change door and
// the append every release uses, and Core holds the send as it holds a
// station's release.

var rdCause = CancelCause{Code: protocol.TermOperatorCancelled, Actor: "test"}

// rdBin is a carrier of the cell's type holding count of part at nodeID,
// claimed by nobody yet.
func rdBin(c rpCell, label, part string, nodeID int64, count int) *bins.Bin {
	c.t.Helper()
	b := makeEmptyBin(c.t, c.db, nodeID, label)
	_, err := c.db.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, c.kd, b.ID)
	testutil.MustNoErr(c.t, err, "the carrier's type")
	testutil.MustNoErr(c.t, c.db.SetBinManifest(b.ID, `{"items":[]}`, part, count), "manifest")
	testutil.MustNoErr(c.t, c.db.ConfirmBinManifest(b.ID, ""), "confirm")
	return b
}

// rdClaim sets columns of the line's claim.
func rdClaim(c rpCell, set string) {
	c.t.Helper()
	_, err := c.db.Exec(`UPDATE style_claims SET ` + set)
	testutil.MustNoErr(c.t, err, "the claim: "+set)
}

// rdLeg is a complex order staged at its first wait with plan steps, its rows
// the allocator's for claims (plan step → bin), each bin claimed by it and
// standing where at says (a node name; "_TRANSIT" on the robot).
func rdLeg(c rpCell, uuid string, steps []resolvedStep, claims map[int]int64, at map[int64]string) *orders.Order {
	c.t.Helper()
	o := testdb.CreateOrder(c.t, c.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType, o.Status = uuid, "line-1", OrderTypeComplex, StatusStaged
		o.ProcessNode, o.DeliveryNode, o.PayloadCode = c.line.Name, steps[lastDropIndex(steps)].Node, c.part
		o.StepsJSON = string(mustJSON(c.t, steps))
	})
	testutil.MustNoErr(c.t, c.db.UpdateOrderVendor(o.ID, "V-"+uuid, "WAITING", ""), "vendor")
	testdb.SeedCarts(c.t, c.db, o.ID, claims)
	for bin, node := range at {
		n, err := c.db.GetNodeByDotName(node)
		testutil.MustNoErr(c.t, err, "node "+node)
		_, err = c.db.Exec(`UPDATE bins SET node_id=$1, claimed_by=$2 WHERE id=$3`, n.ID, o.ID, bin)
		testutil.MustNoErr(c.t, err, "place the bin")
	}
	return prReload(c.t, c.db, o.ID)
}

// rdRest is the stored plan after the wait the order was parked at.
func rdRest(t *testing.T, o *orders.Order, at int) string {
	t.Helper()
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok || len(steps) <= at {
		t.Fatalf("stored plan %s", o.StepsJSON)
	}
	return shape(steps[at+1:])
}

// TestRedirectHome_TheActByWhereEachBinIs: at a station wait, a bin carried in
// is set down at home; one set down short is lifted where it stands and set down
// at home; one carried out keeps its path. An order that moved no bin, whose bin
// has no room at home, or that stands at Core's own wait is not redirected:
// cancelled, or refused. Each redirect is written with rows that match its plan
// and sent: the robot is on its way.
func TestRedirectHome_TheActByWhereEachBinIs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		// leg builds the order; it returns the position of the wait.
		leg      func(c rpCell) (*orders.Order, int)
		want     RedirectVerdict
		wantRest string // prefix of the rest's shape; "" for no check
		cancel   bool   // a changeover's CANCEL makes the act
	}{
		{name: "a bin carried in is set down at home", prefix: "RDA", want: RedirectSent, wantRest: "dropoff@RDA-STORE",
			leg: func(c rpCell) (*orders.Order, int) {
				a := rdBin(c, "RDA-A", c.part, c.line.ID, 100)
				return rdLeg(c, "rda", []resolvedStep{vsPick(prNode(c.t, c.db, "RDA-STORE").Name), rlWait(c.line.Name, WaitKindStation), vsDrop(c.line.Name)},
					map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"}), 1
			}},
		{name: "a bin set down short is lifted where it stands and set down at home", prefix: "RDB",
			want: RedirectSent, wantRest: "pickup@RDB-STG dropoff@RDB-STORE",
			leg: func(c rpCell) (*orders.Order, int) {
				stg := prNode(c.t, c.db, "RDB-STG")
				a := rdBin(c, "RDB-A", c.part, c.line.ID, 100)
				return rdLeg(c, "rdb", []resolvedStep{vsPick(prNode(c.t, c.db, "RDB-STORE").Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
					vsPick(stg.Name), vsDrop(c.line.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name}), 2
			}},
		{name: "a bin carried out keeps its path", prefix: "RDC", want: RedirectSent, wantRest: "dropoff@RDC-OUT",
			leg: func(c rpCell) (*orders.Order, int) {
				out := prNode(c.t, c.db, "RDC-OUT")
				a := rdBin(c, "RDC-A", c.part, c.line.ID, 0)
				return rdLeg(c, "rdc", []resolvedStep{vsPick(c.line.Name), rlWait(c.line.Name, WaitKindStation), vsDrop(out.Name)},
					map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"}), 1
			}},
		{name: "a bin set aside goes back where it was lifted, at a CANCEL", prefix: "RDH", want: RedirectSent, cancel: true,
			wantRest: "pickup@RDH-STG dropoff@RDH-LINE",
			leg: func(c rpCell) (*orders.Order, int) {
				stg := prNode(c.t, c.db, "RDH-STG")
				a := rdBin(c, "RDH-A", c.part, c.line.ID, 100)
				return rdLeg(c, "rdh", []resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
					vsPick(stg.Name), vsDrop(c.line.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name}), 2
			}},
		{name: "a bin a person had set aside for its order goes back where the plan as sent lifts it, at a CANCEL", prefix: "RDJ",
			want: RedirectSent, cancel: true, wantRest: "pickup@RDJ-STG dropoff@RDJ-LINE",
			leg: func(c rpCell) (*orders.Order, int) {
				stg := prNode(c.t, c.db, "RDJ-STG")
				a := rdBin(c, "RDJ-A", c.part, c.line.ID, 100)
				own := vsPick(stg.Name)
				own.Takes = protocol.TakesOwn
				fitted, _ := plan.Fit([]resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation), own, vsDrop(c.line.Name)},
					nil, plan.Floor{Line: c.line.Name, LineBare: true, Aside: plan.AsideBin{Node: stg.Name, Bin: a.ID}})
				return rdLeg(c, "rdj", fitted, map[int]int64{1: a.ID}, map[int64]string{a.ID: stg.Name}), 0
			}},
		{name: "a bin on quality hold set down short goes on where its order was taking it", prefix: "RDI", want: RedirectSent,
			wantRest: "pickup@RDI-STG dropoff@RDI-OUT",
			leg: func(c rpCell) (*orders.Order, int) {
				stg, out := prNode(c.t, c.db, "RDI-STG"), prNode(c.t, c.db, "RDI-OUT")
				a := rdBin(c, "RDI-A", c.part, c.line.ID, 100)
				_, err := c.db.Exec(`UPDATE bins SET quality_hold=true WHERE id=$1`, a.ID)
				testutil.MustNoErr(c.t, err, "the hold")
				o := rdLeg(c, "rdi", []resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
					vsPick(stg.Name), vsDrop(out.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name})
				testutil.MustNoErr(c.t, c.d.holdDrop(out, o.ID), "the drop it holds since it was sent")
				return o, 2
			}},
		{name: "a contained part set down short goes on to containment, where its order was taking it", prefix: "RDM",
			want: RedirectSent, wantRest: "pickup@RDM-STG dropoff@RDM-CONT",
			leg: func(c rpCell) (*orders.Order, int) {
				stg, cont := prNode(c.t, c.db, "RDM-STG"), prNode(c.t, c.db, "RDM-CONT")
				rdClaim(c, "containment_destination='RDM-CONT'")
				testutil.MustNoErr(c.t, c.db.SetPayloadContainment(c.part, "alert", "tester", true), "contain the part")
				a := rdBin(c, "RDM-A", c.part, c.line.ID, 100)
				o := rdLeg(c, "rdm", []resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
					vsPick(stg.Name), vsDrop(cont.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name})
				testutil.MustNoErr(c.t, c.d.holdDrop(cont, o.ID), "the drop it holds since it was sent")
				return o, 2
			}},
		{name: "a partial set down short, its partial home taken, goes by what it is", prefix: "RDP",
			want: RedirectSent, wantRest: "pickup@RDP-STG dropoff@RDP-FG-1",
			leg: func(c rpCell) (*orders.Order, int) {
				stg, out, ph := prNode(c.t, c.db, "RDP-STG"), prNode(c.t, c.db, "RDP-OUT"), prNode(c.t, c.db, "RDP-PH")
				fg, err := c.db.CreateNodeGroup("RDP-FG")
				testutil.MustNoErr(c.t, err, "the finished group")
				testutil.MustNoErr(c.t, c.db.CreateNode(&nodes.Node{Name: "RDP-FG-1", Enabled: true, ParentID: &fg}), "its slot")
				rdClaim(c, "role='produce', outbound_destination='RDP-FG', partial_destination='RDP-PH'")
				rdBin(c, "RDP-SITTER", c.part, ph.ID, 10)
				a := rdBin(c, "RDP-A", c.part, c.line.ID, 40)
				return rdLeg(c, "rdp", []resolvedStep{vsPick(c.line.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
					vsPick(stg.Name), vsDrop(out.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name}), 2
			}},
		{name: "an order that moved no bin is cancelled", prefix: "RDE", want: RedirectCancelled,
			leg: func(c rpCell) (*orders.Order, int) {
				out := prNode(c.t, c.db, "RDE-OUT")
				a := rdBin(c, "RDE-A", c.part, c.line.ID, 0)
				return rdLeg(c, "rde", []resolvedStep{rlWait(c.line.Name, WaitKindStation), vsPick(c.line.Name), vsDrop(out.Name)},
					map[int]int64{1: a.ID}, map[int64]string{a.ID: c.line.Name}), 0
			}},
		{name: "a bin with no room at home is a plain cancel", prefix: "RDF", want: RedirectCancelled,
			leg: func(c rpCell) (*orders.Order, int) {
				odd := prNode(c.t, c.db, "RDF-ODD")
				rdBin(c, "RDF-SITTER", "RDF-NOBODYS", odd.ID, 10)
				a := rdBin(c, "RDF-A", "RDF-NOBODYS", odd.ID, 10)
				return rdLeg(c, "rdf", []resolvedStep{vsPick(odd.Name), rlWait(c.line.Name, WaitKindStation), vsDrop(c.line.Name)},
					map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"}), 1
			}},
		{name: "an order at Core's own wait is refused", prefix: "RDG", want: RedirectRefused,
			leg: func(c rpCell) (*orders.Order, int) {
				a := rdBin(c, "RDG-A", c.part, c.line.ID, 100)
				return rdLeg(c, "rdg", []resolvedStep{vsPick(prNode(c.t, c.db, "RDG-STORE").Name), rlWait(c.line.Name, WaitKindVacate), vsDrop(c.line.Name)},
					map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"}), 1
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newRPCell(t, tc.prefix, protocol.ClaimRoleConsume, tc.prefix+"-OUT", "")
			o, at := tc.leg(c)
			before := testdb.CartLifts(t, c.db, o.ID)
			calls := len(c.backend.ReleaseCalls())
			coming := func(node string) bool {
				t.Helper()
				yes, err := c.db.CarrierComingTo(node, &orders.Order{})
				testutil.MustNoErr(t, err, "coming to "+node)
				return yes
			}
			toLine := coming(c.line.Name)

			got, why := c.d.redirectHome(o.ID, rdCause, tc.cancel)
			if got != tc.want {
				t.Fatalf("Redirect = %s (%s), want %s", got, why, tc.want)
			}
			after := prReload(t, c.db, o.ID)
			switch tc.want {
			case RedirectCancelled:
				if after.Status != StatusCancelled {
					t.Errorf("status %s, want cancelled", after.Status)
				}
				return
			case RedirectRefused:
				if after.StepsJSON != o.StepsJSON || after.Status != o.Status {
					t.Errorf("a refused redirect changed the order: %s %s", after.Status, after.StepsJSON)
				}
				return
			}
			if rest := rdRest(t, after, at); !strings.HasPrefix(rest, tc.wantRest) || strings.Contains(rest, "wait@") {
				t.Errorf("the rest after the wait is %q, want %q... with no wait", rest, tc.wantRest)
			}
			steps, _ := decodeSteps(after.StepsJSON)
			if err := cartsPlanMismatch(steps, after.Carts); err != nil {
				t.Errorf("the rows after the redirect: %v", err)
			}
			if !RedirectedHome(after) || after.Status != protocol.StatusInTransit {
				t.Errorf("redirected %v, status %s: want a redirected order on its way", RedirectedHome(after), after.Status)
			}
			if len(c.backend.ReleaseCalls()) != calls+1 {
				t.Errorf("%d appends, want the one that sends the rest", len(c.backend.ReleaseCalls())-calls)
			}
			home := steps[lastDropIndex(steps)].Node
			if after.DeliveryNode != home {
				t.Errorf("delivery_node %s, want the new last drop %s", after.DeliveryNode, home)
			}
			if coming(c.line.Name) != (home == c.line.Name) || !coming(home) {
				t.Errorf("coming to the line %v (before the act %v), to %s %v: want coming only where the new rest "+
					"sets a bin down", coming(c.line.Name), toLine, home, coming(home))
			}
			t.Logf("rows before %+v, after %+v", before, testdb.CartLifts(t, c.db, o.ID))
			if again, _ := c.d.RedirectHome(o.ID, rdCause); again != RedirectRefused {
				t.Errorf("a second redirect = %s, want refused", again)
			}
		})
	}
}

// TestRedirectHome_AFetchNotMadeLetsItsBinGo: the fetch the redirect drops leaves
// no row and no claim on its bin.
func TestRedirectHome_AFetchNotMadeLetsItsBinGo(t *testing.T) {
	t.Parallel()
	c := newRPCell(t, "RDH", protocol.ClaimRoleConsume, "RDH-OUT", "")
	stg := prNode(t, c.db, "RDH-STG")
	a := rdBin(c, "RDH-A", c.part, c.line.ID, 100)
	b := rdBin(c, "RDH-B", c.part, c.line.ID, 100)
	storeA, storeB := prNode(t, c.db, "RDH-STORE-A"), prNode(t, c.db, "RDH-STORE-B")
	o := rdLeg(c, "rdh", []resolvedStep{vsPick(storeA.Name), vsDrop(stg.Name), rlWait(stg.Name, WaitKindStation),
		vsPick(storeB.Name), vsDrop(c.line.Name), vsPick(stg.Name), vsDrop(c.line.Name)},
		map[int]int64{0: a.ID, 3: b.ID}, map[int64]string{a.ID: stg.Name, b.ID: storeB.Name})

	if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectSent {
		t.Fatalf("Redirect = %s (%s), want sent", got, why)
	}
	if testdb.HasCartRow(t, c.db, o.ID, b.ID) {
		t.Error("the bin whose fetch was dropped still has a row")
	}
	fresh, err := c.db.GetBin(b.ID)
	testutil.MustNoErr(t, err, "the bin not fetched")
	if fresh.ClaimedBy != nil {
		t.Errorf("the bin not fetched is still claimed by order %d", *fresh.ClaimedBy)
	}
	for _, l := range testdb.CartLifts(t, c.db, o.ID) {
		if l.BinID == a.ID && l.From == stg.Name && l.To != storeA.Name {
			t.Errorf("the set-down bin is lifted at %s and set down at %s, want its home", l.From, l.To)
		}
	}
}

// TestRedirectHome_ASwapPartnerCancelledAfterLeavesItRunning: of a two-robot
// pair, the supply staged with its bin set down short is redirected home, then
// its evac is cancelled. The pair rule cancels a partner only while it is
// still the process's (stillWorksTheProcess), and a redirected supply has
// departed: it runs on. The same pair not redirected loses its supply.
func TestRedirectHome_ASwapPartnerCancelledAfterLeavesItRunning(t *testing.T) {
	t.Parallel()
	for _, redirect := range []bool{true, false} {
		t.Run(fmt.Sprintf("redirected %v", redirect), func(t *testing.T) {
			t.Parallel()
			c := newRPCell(t, "RDK", protocol.ClaimRoleConsume, "RDK-OUT", "")
			stg, out := prNode(t, c.db, "RDK-STG"), prNode(t, c.db, "RDK-OUT")
			a := rdBin(c, "RDK-A", c.part, c.line.ID, 100)
			supply := rdLeg(c, "rdk-supply", []resolvedStep{vsPick(prNode(t, c.db, "RDK-STORE").Name), vsDrop(stg.Name),
				rlWait(stg.Name, WaitKindStation), vsPick(stg.Name), vsDrop(c.line.Name)},
				map[int]int64{0: a.ID}, map[int64]string{a.ID: stg.Name})
			_, err := c.db.Exec(`UPDATE orders SET sibling_order_uuid='rdk-evac' WHERE id=$1`, supply.ID)
			testutil.MustNoErr(t, err, "pair the supply")
			testutil.MustNoErr(t, c.db.AdvanceOrderStepsDone(supply.ID, 2), "the supply's steps done")
			evac := mkSwapLegWithSteps(t, c.db, "rdk-evac", "rdk-supply", StatusStaged, c.line.Name, out.Name, c.part,
				[]resolvedStep{rlWait(c.line.Name, WaitKindStation), vsPick(c.line.Name), vsDrop(out.Name)})
			if redirect {
				if got, why := c.d.RedirectHome(supply.ID, rdCause); got != RedirectSent {
					t.Fatalf("RedirectHome = %s (%s), want sent", got, why)
				}
			}
			_, err = c.db.Exec(`UPDATE orders SET status='cancelled' WHERE id=$1`, evac.ID)
			testutil.MustNoErr(t, err, "the evac is cancelled")
			c.d.HandleSwapPeerTerminal(evac.ID, SwapTerminalCancelled)
			if cancelled := prReload(t, c.db, supply.ID).Status == StatusCancelled; cancelled == redirect {
				t.Errorf("redirected %v: the supply cancelled %v after its evac was, want %v", redirect, cancelled, !redirect)
			}
		})
	}
}

// TestRedirectHome_TheStationReleaseItSupersedesIsHandedBackOnce: a station's
// RELEASE that Core holds at the wait (while the fleet settles it, for the
// table turn, or until a bin leaves the drop) has lost once the redirect writes
// its rest home. The station is told once, as Core tells it when it gives a
// held release up: invalid_state under the press's envelope where Core kept
// one, saying the robot goes home. A settle whose answer comes after the act
// is told when the rest is written. With no release held, nothing is told.
func TestRedirectHome_TheStationReleaseItSupersedesIsHandedBackOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		// wait and drop are the station wait and the line drop after it; press:
		// the station's RELEASE goes to a fleet that does not answer (settle).
		wait  func(line string) resolvedStep
		drop  func(line string) resolvedStep
		press bool
		// late: the read of what the fleet holds fails at the act.
		late bool
		told bool
	}{
		{name: "no release held: nothing told", prefix: "RDN", wait: func(l string) resolvedStep { return rlWait(l, WaitKindStation) },
			drop: vsDrop},
		{name: "held while the fleet settles it", prefix: "RDS", wait: func(l string) resolvedStep { return rlWait(l, WaitKindStation) },
			drop: vsDrop, press: true, told: true},
		{name: "held while the fleet settles it, its answer after the act", prefix: "RDL",
			wait: func(l string) resolvedStep { return rlWait(l, WaitKindStation) }, drop: vsDrop, press: true, late: true, told: true},
		{name: "held for the table turn", prefix: "RDT", wait: voTurnHeld, drop: vsDrop, told: true},
		{name: "held until a bin leaves the drop", prefix: "RDV", wait: func(l string) resolvedStep { return rlWait(l, WaitKindStation) },
			drop: func(l string) resolvedStep { return voDrop(l, voHeld(l)) }, told: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newRPCell(t, tc.prefix, protocol.ClaimRoleConsume, tc.prefix+"-OUT", "")
			uuid := strings.ToLower(tc.prefix)
			a := rdBin(c, tc.prefix+"-A", c.part, c.line.ID, 100)
			o := rdLeg(c, uuid, []resolvedStep{vsPick(prNode(t, c.db, tc.prefix+"-STORE").Name), tc.wait(c.line.Name),
				tc.drop(c.line.Name)}, map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"})
			var press *protocol.Envelope
			if tc.press {
				c.backend.SetTakeFirstThenFail(0, errTimeout)
				env, r := heldPress(c.d, uuid, true)
				c.backend.SetTakeFirstThenFail(0, nil)
				if len(r) != 0 || settleMarkOf(t, c.db, o.ID) == nil {
					t.Fatalf("fixture: the press was not held while the fleet settles it: refused %+v", r)
				}
				press = env
			}
			mark := outboxMark(t, c.db)
			if tc.late {
				c.backend.SetHeldReadError(errTimeout)
				if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectHeld {
					t.Fatalf("RedirectHome with the fleet not answering = %s (%s), want held", got, why)
				}
				if told := errorsTold(t, c.db, mark, uuid); len(told) != 0 {
					t.Errorf("told %+v before the rest home was written, want nothing", told)
				}
				c.backend.SetHeldReadError(nil)
				c.d.RedriveRedirects(o.ID)
			} else if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectSent {
				t.Fatalf("RedirectHome = %s (%s), want sent", got, why)
			}
			c.d.RedriveRedirects(0)
			c.d.SweepLaneWaiters()
			if !RedirectedHome(prReload(t, c.db, o.ID)) {
				t.Fatal("the order was not redirected")
			}
			told := errorsTold(t, c.db, mark, uuid)
			if !tc.told {
				if len(told) != 0 {
					t.Errorf("told %+v with no release held, want nothing", told)
				}
				return
			}
			cor := ""
			if press != nil {
				cor = press.ID
			}
			if len(told) != 1 || told[0].cor != cor || told[0].station != "line-1" || told[0].code != "invalid_state" ||
				!strings.Contains(told[0].detail, "home") {
				t.Errorf("the station was told %+v, want one invalid_state answering %q at line-1 saying the robot goes home",
					told, cor)
			}
			if !strings.Contains(strings.Join(orderAudit(t, c.db, o.ID), ","), "release_handed_back") {
				t.Error("no release_handed_back audit row")
			}
		})
	}
}

// TestRedirectHome_AReleaseAfterTheRedirectIsRefused: the station's RELEASE
// reaches Core after the redirect has sent the robot home (the redirect won
// the race). Core refuses it once with invalid_state, saying the robot goes
// home, so the station rolls its release back; a release ignored would leave
// the station's release out until the order ends. With and without the
// station's echo of the wait it released.
func TestRedirectHome_AReleaseAfterTheRedirectIsRefused(t *testing.T) {
	t.Parallel()
	c := newRPCell(t, "RDA", protocol.ClaimRoleConsume, "RDA-OUT", "")
	for _, echo := range []bool{false, true} {
		uuid := fmt.Sprintf("rda-%v", echo)
		a := rdBin(c, "RDA-"+uuid, c.part, c.line.ID, 100)
		o := rdLeg(c, uuid, []resolvedStep{vsPick(prNode(t, c.db, "RDA-STORE-"+uuid).Name),
			rlWait(c.line.Name, WaitKindStation), vsDrop(c.line.Name)},
			map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"})
		if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectSent {
			t.Fatalf("RedirectHome = %s (%s), want sent", got, why)
		}
		env := testEnvelope()
		env.ID = "env-" + uuid
		rel := &protocol.OrderRelease{OrderUUID: uuid}
		if echo {
			rel.StationWait = new(int)
		}
		r := c.d.RefusalsFor(env, func() { c.d.HandleOrderRelease(env, rel) })
		if len(r) != 1 || r[0].ErrorCode != "invalid_state" || !strings.Contains(r[0].Detail, "home") {
			t.Errorf("echo %v: a RELEASE after the redirect drew %+v, want one invalid_state saying the robot goes home",
				echo, r)
		}
	}
}

// rdAge moves the redirect mark's act and its last failed call back.
func rdAge(t *testing.T, c rpCell, id int64, act, asked time.Duration) {
	t.Helper()
	o := prReload(t, c.db, id)
	steps, at := redirectAt(o)
	if at < 0 {
		t.Fatal("fixture: no redirect mark to age")
	}
	steps[at].Redirect.At = steps[at].Redirect.At.Add(-act)
	steps[at].Redirect.AskedAt = steps[at].Redirect.AskedAt.Add(-asked)
	j, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal")
	testutil.MustNoErr(t, testdb.SeedPlan(c.db, id, string(j)), "age the redirect mark")
}

// TestRedirectHome_TheHeldSendIsAskedAgainOrCancelled: a rest the fleet did not
// take is held at the wait, which is Core's: the station's RELEASE is refused
// and a second redirect is refused. The re-driver sends it again once the call
// that failed is settleResendAfter old, and not before. Not taken five
// minutes from the act, the floor cancels the order, as Core giving up.
func TestRedirectHome_TheHeldSendIsAskedAgainOrCancelled(t *testing.T) {
	t.Parallel()
	c := newRPCell(t, "RDJ", protocol.ClaimRoleConsume, "RDJ-OUT", "")
	leg := func(uuid string) *orders.Order {
		a := rdBin(c, "RDJ-"+uuid, c.part, c.line.ID, 100)
		return rdLeg(c, uuid, []resolvedStep{vsPick(prNode(c.t, c.db, "RDJ-STORE-"+uuid).Name), rlWait(c.line.Name, WaitKindStation), vsDrop(c.line.Name)},
			map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"})
	}
	refused := errors.New("rds POST /addBlocks: 400 order is busy")

	o := leg("rdj-again")
	c.backend.SetReleaseError(refused)
	if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectHeld {
		t.Fatalf("Redirect with the fleet refusing = %s (%s), want held", got, why)
	}
	held := prReload(t, c.db, o.ID)
	if steps, at := redirectAt(held); at < 0 || !coreOwnsWait(steps, held.WaitIndex) || held.Status != StatusStaged {
		t.Fatalf("after a refused send: status %s, redirect at %d; want the redirect held at the wait, Core's",
			held.Status, at)
	}
	if r := stationRelease(c.d, held.EdgeUUID); len(r) != 1 || !strings.Contains(r[0].Detail, "sending this robot home") {
		t.Errorf("the station's RELEASE on a held redirect drew %+v, want one refusal naming the redirect", r)
	}
	if again, _ := c.d.RedirectHome(o.ID, rdCause); again != RedirectRefused {
		t.Errorf("a second redirect = %s, want refused", again)
	}
	c.backend.SetReleaseError(nil)
	calls := len(c.backend.ReleaseCalls())
	if got := c.d.RedriveRedirects(o.ID); len(got) != 0 || len(c.backend.ReleaseCalls()) != calls {
		t.Errorf("the re-driver advanced %v with %d sends before the failed call was old enough",
			got, len(c.backend.ReleaseCalls())-calls)
	}
	rdAge(t, c, o.ID, 0, settleResendAfter+time.Second)
	if got := c.d.RedriveRedirects(o.ID); len(got) != 1 || prReload(t, c.db, o.ID).Status != protocol.StatusInTransit {
		t.Errorf("the re-driver advanced %v, status %s; want the rest sent again", got, prReload(t, c.db, o.ID).Status)
	}

	o = leg("rdj-never")
	c.backend.SetReleaseError(refused)
	if got, why := c.d.RedirectHome(o.ID, rdCause); got != RedirectHeld {
		t.Fatalf("Redirect with the fleet refusing = %s (%s), want held", got, why)
	}
	rdAge(t, c, o.ID, settleHandBackAfter, settleResendAfter+time.Second)
	c.d.SweepLaneWaiters()
	if got := prReload(t, c.db, o.ID); got.Status != StatusCancelled {
		t.Fatalf("five minutes on, status %s, want cancelled", got.Status)
	}
	h, err := c.db.LatestOrderHistoryForStatus(o.ID, StatusCancelled)
	testutil.MustNoErr(t, err, "the cancel's history")
	if fmt.Sprint(h.Code) != string(protocol.TermAbandoned) {
		t.Errorf("cancelled with code %v, want %s: Core gave up", h.Code, protocol.TermAbandoned)
	}
}

// TestRedirectHome_AHomeThatDoesNotReadIsAskedAgainOrCancelled: a redirect whose
// bins' home did not read is held at the wait with nothing written of the new rest
// and nothing sent. The re-driver sends it once the home reads; five minutes from
// the act it still does not, the order is cancelled, as Core giving up.
func TestRedirectHome_AHomeThatDoesNotReadIsAskedAgainOrCancelled(t *testing.T) {
	t.Parallel()
	c := newRPCell(t, "RDU", protocol.ClaimRoleConsume, "RDU-OUT", "")
	rename := func(from, to string) {
		_, err := c.db.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to)
		testutil.MustNoErr(t, err, "rename "+from)
	}
	for _, reads := range []bool{true, false} {
		uuid := fmt.Sprintf("rdu-%v", reads)
		a := rdBin(c, "RDU-"+uuid, c.part, c.line.ID, 100)
		o := rdLeg(c, uuid, []resolvedStep{vsPick(prNode(t, c.db, "RDU-STORE-"+uuid).Name), rlWait(c.line.Name, WaitKindStation), vsDrop(c.line.Name)},
			map[int]int64{0: a.ID}, map[int64]string{a.ID: "_TRANSIT"})
		calls := len(c.backend.ReleaseCalls())
		rename("node_bin_types", "node_bin_types_hidden")
		got, why := c.d.RedirectHome(o.ID, rdCause)
		held := prReload(t, c.db, o.ID)
		steps, at := redirectAt(held)
		if got != RedirectHeld || at < 0 || steps[at].Redirect.Written || held.Status != StatusStaged || len(c.backend.ReleaseCalls()) != calls {
			t.Fatalf("its home unread: %s (%s), status %s, plan %s; want it held at its wait, not written and not sent", got, why, held.Status, held.StepsJSON)
		}
		want := protocol.StatusInTransit
		if !reads {
			want = StatusCancelled
			rdAge(t, c, o.ID, settleHandBackAfter, 0)
			c.d.RedriveRedirects(o.ID)
		}
		rename("node_bin_types_hidden", "node_bin_types")
		if reads {
			c.d.RedriveRedirects(o.ID)
		}
		if got := prReload(t, c.db, o.ID); got.Status != want {
			t.Errorf("its home reads %v: status %s, want %s", reads, got.Status, want)
		}
	}
}
