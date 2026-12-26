//go:build docker

package dispatch

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// fitRig is one Core for the fit's driven tests: each floor stands on nodes of
// its own, named by a prefix.
type fitRig struct {
	t       *testing.T
	db      *store.DB
	d       *Dispatcher
	backend *testdb.MockTrackingBackend
}

func newFitRig(t *testing.T) fitRig {
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	for _, code := range []string{"PART", "NEXT", "OTHER"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, UOPCapacity: 100}), "payload "+code)
	}
	tellToStations(db)
	d, backend := newTestDispatcherWithResolver(t, db)
	return fitRig{t: t, db: db, d: d, backend: backend}
}

// stand puts a bin of part at a node, an empty one for a blank part.
func (r fitRig) stand(node *nodes.Node, part string) *bins.Bin {
	r.t.Helper()
	if part == "" {
		return makeEmptyBin(r.t, r.db, node.ID, "E-"+node.Name)
	}
	return createTestBinAtNode(r.t, r.db, part, node.ID, "B-"+node.Name)
}

// standAt is stand at a node laid before, by its name.
func (r fitRig) standAt(name, part string) *bins.Bin {
	r.t.Helper()
	node, err := r.db.GetNodeByDotName(name)
	testutil.MustNoErr(r.t, err, name)
	return r.stand(node, part)
}

// onItsWay is another order's robot bringing a bin of part to a node.
func (r fitRig) onItsWay(prefix, to, part string) {
	r.t.Helper()
	market := prNode(r.t, r.db, prefix+"MARKET")
	b := r.stand(market, part)
	o := &orders.Order{EdgeUUID: prefix + "refill", StationUID: "line-1", OrderType: OrderTypeRetrieve, Status: StatusInTransit,
		Quantity: 1, SourceNode: market.Name, DeliveryNode: to}
	testutil.MustNoErr(r.t, r.db.CreateOrder(o), "the refill on its way")
	testdb.ClaimBinForTest(r.t, r.db, b.ID, o.ID)
}

// land sets the bin the order uuid carries down at the order's end, which ends
// the order.
func (r fitRig) land(on interface {
	Exec(string, ...any) (sql.Result, error)
}, uuid string) {
	r.t.Helper()
	for _, q := range []string{
		`UPDATE bins SET claimed_by=NULL, node_id=(SELECT n.id FROM nodes n JOIN orders o ON o.delivery_node=n.name WHERE o.edge_uuid=$1)
			WHERE claimed_by=(SELECT id FROM orders WHERE edge_uuid=$1)`,
		`DELETE FROM reservations WHERE order_id=(SELECT id FROM orders WHERE edge_uuid=$1)`,
		`UPDATE orders SET status='confirmed' WHERE edge_uuid=$1`,
	} {
		_, err := on.Exec(q, uuid)
		testutil.MustNoErr(r.t, err, "land the bin of "+uuid)
	}
}

// clear takes away whatever stands at a node.
func (r fitRig) clear(name string) {
	r.t.Helper()
	node, err := r.db.GetNodeByDotName(name)
	testutil.MustNoErr(r.t, err, name)
	standing, err := r.db.ListBinsByNode(node.ID)
	testutil.MustNoErr(r.t, err, "the bins at "+name)
	for _, b := range standing {
		testutil.MustNoErr(r.t, r.db.DeleteBin(b.ID), "take the bin off "+name)
	}
}

// lay makes c's nodes, named with prefix, and stands on them what its floor
// says. The source is stocked only where the spare does not do.
func (r fitRig) lay(prefix string, c fitvectors.Case) {
	r.t.Helper()
	at := map[string]*nodes.Node{}
	for _, name := range []string{"IN", "IN-STG", "SPOT", "LINE", "B", "OUT-STG", "OUT"} {
		at[name] = prNode(r.t, r.db, prefix+name)
	}
	brings := broughtBy(c)
	if c.Floor.Line == "full" {
		r.stand(at["LINE"], "PART")
	} else {
		// No old bin goes there, so a full storage spot holds nobody.
		stor, err := r.db.GetNodeTypeByCode("STOR")
		testutil.MustNoErr(r.t, err, "storage type")
		at["OUT"].NodeTypeID = &stor.ID
		testutil.MustNoErr(r.t, r.db.UpdateNode(at["OUT"]), "OUT a storage spot")
		r.stand(at["OUT"], "OTHER")
	}
	if c.Floor.Back == "right" {
		r.stand(at["B"], brings)
	}
	switch c.Floor.Spot {
	case "right":
		r.stand(at["SPOT"], brings)
	case "wrong":
		r.stand(at["SPOT"], "OTHER")
	case "coming":
		r.onItsWay(prefix, at["SPOT"].Name, brings)
	}
	if c.Floor.Spot != "right" {
		r.stand(at["IN"], brings)
	}
}

// send sends c's whole swap as the station does and scans it a few times. It
// returns the legs' orders as they stand.
func (r fitRig) send(prefix string, c fitvectors.Case, env *protocol.Envelope) []*orders.Order {
	r.t.Helper()
	uuids := make([]string, len(c.Sent))
	for i := range c.Sent {
		uuids[i] = fmt.Sprintf("%sleg-%d", prefix, i)
	}
	for i, l := range c.Sent {
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(r.t, json.Unmarshal(l.Steps, &steps), "decode "+c.Name)
		for j := range steps {
			for _, n := range []*string{&steps[j].Node, &steps[j].SpareNode, &steps[j].ElseFrom} {
				if *n != "" {
					*n = prefix + *n
				}
			}
		}
		req := &protocol.ComplexOrderRequest{OrderUUID: uuids[i], PayloadCode: l.Payload, Quantity: 1,
			ProcessNode: prefix + "LINE", Steps: steps}
		if len(uuids) == 2 {
			req.SiblingOrderUUID = uuids[1-i]
		}
		r.d.HandleComplexOrderRequest(env, req)
	}
	for range 3 {
		prScanPass(r.t, r.d, r.db, uuids...)
	}
	out := make([]*orders.Order, len(uuids))
	for i, u := range uuids {
		out[i] = prReloadUUID(r.t, r.db, u)
	}
	return out
}

// planWords is a plan in words, the test's node prefix left out.
func planWords(steps []resolvedStep, prefix, orderPart string) string {
	var out []string
	for _, s := range steps {
		what := ""
		if s.Action == protocol.ActionPickup {
			what = " " + resolvedStepPayload(s, orderPart)
			if s.Empty {
				what += " empty"
			}
		}
		out = append(out, s.Action+" "+strings.TrimPrefix(s.Node, prefix)+what)
	}
	return strings.Join(out, ", ")
}

func storedPlan(t *testing.T, o *orders.Order) []resolvedStep {
	t.Helper()
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		t.Fatalf("order %d has no plan", o.ID)
	}
	return steps
}

// TestFitToFloor_TheFloorIsReadFromCoresRows: every swap type on every floor of
// the table (an index press's back holding its bin; a bare spot is no spot to
// Core), sent whole to a Core whose rows are that floor. The robots go on the
// plan the fit makes of it, stored with its ends; a leg with nothing to lift is
// skipped, or waits with its partner; an order that waits for a bin on its way
// to the spot, or for a wrong one to leave it, keeps the plan as sent. The source
// is bare wherever the spare does, so a plan that still asked for it would wait.
// A tool change's cases are left out: lay stands no leaving style's spare.
// cost: every other swap of the table, a database a swap type, laid out, sent and read back: the fit's own
// table shows the plan, not that Core reads the floor right.
func TestFitToFloor_TheFloorIsReadFromCoresRows(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the table")
	byShape := map[string][]fitvectors.Case{}
	for _, c := range cases {
		if c.Tool == nil && (c.Floor.Back == "" || c.Floor.Back == "right") && c.Floor.Spot != "bare" {
			byShape[c.Shape] = append(byShape[c.Shape], c)
		}
	}
	for shape, cases := range byShape {
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			for n, c := range cases {
				r.goesAsFitted(fmt.Sprintf("F%d-", n), c)
			}
		})
	}
}

// goesAsFitted lays c's floor, sends its swap and judges each leg by the fit of
// the floor c names.
func (r fitRig) goesAsFitted(prefix string, c fitvectors.Case) {
	t := r.t
	r.lay(prefix, c)
	floor := plan.Floor{Line: "LINE", LineBare: c.Floor.Line == "empty", Spares: map[string]plan.Spare{
		"SPOT": map[string]plan.Spare{"right": plan.SpareStands, "coming": plan.SpareComes}[c.Floor.Spot]}}
	sent := make([][]plan.Step, 2)
	for i, l := range c.Sent {
		testutil.MustNoErr(t, json.Unmarshal(l.Steps, &sent[i]), "decode "+c.Name)
	}
	legs := r.send(prefix, c, testEnvelope())
	parked := func(o *orders.Order) bool { return protocol.IsAcquiring(o.Status) }
	for i, o := range legs {
		part := c.Sent[i].Payload
		floor.Part = part
		fitted, waitsAt := plan.Fit(sent[i], &plan.Partner{Steps: sent[1-i]}, floor)
		got, asSent := planWords(storedPlan(t, o), prefix, part), planWords(sent[i], "", part)
		partnerWaits := len(legs) == 2 && parked(legs[1-i])
		switch {
		case !hasPickup(fitted):
			if o.Status != protocol.StatusSkipped && !(partnerWaits && parked(o)) {
				t.Errorf("%s, leg %d has nothing to lift and is %s (%s), want skipped", c.Name, i, o.Status, o.QueueReason)
			}
		case waitsAt != "" || (parked(o) && partnerWaits && c.Floor.Spot == "coming"):
			if o.QueueCause != string(CauseHoldingForOutside) || got != asSent {
				t.Errorf("%s, leg %d is %s under %q on %s; want it waiting for the bin on its way, on %s", c.Name, i, o.Status, o.QueueCause, got, asSent)
			}
		case c.Floor.Spot == "wrong" && o.QueueCode == string(protocol.QueueWaitingForSlot):
			if got != asSent {
				t.Errorf("%s, leg %d waits for the spot on %s, want %s", c.Name, i, got, asSent)
			}
		case o.VendorOrderID == "":
			t.Errorf("%s, leg %d did not go: %s, %s (%s)", c.Name, i, o.Status, o.QueueReason, o.QueueCause)
		default:
			if want := planWords(fitted, "", part); got != want {
				t.Errorf("%s, leg %d went on\n got  %s\n want %s", c.Name, i, got, want)
			}
			source, delivery := extractEndpoints(fitted)
			if o.SourceNode != prefix+source || o.DeliveryNode != prefix+delivery {
				t.Errorf("%s, leg %d reads %s to %s, want %s to %s", c.Name, i, o.SourceNode, o.DeliveryNode, source, delivery)
			}
		}
	}
}

// fitCase is the table's case of that name.
func fitCase(t *testing.T, name string) fitvectors.Case {
	t.Helper()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the table")
	for _, c := range cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the table has no case %q", name)
	return fitvectors.Case{}
}

// TestFitToFloor_ARefusedCreateGoesBackToThePlanAsSent: the fleet refuses the
// create, the spare is taken meanwhile, and the next pass fetches from the
// source. The station is told each plan it is on.
func TestFitToFloor_ARefusedCreateGoesBackToThePlanAsSent(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"single_robot", "two_robot"} {
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			c := fitCase(t, shape+", consume, steady, line full, spot right")
			r.lay("", c)
			r.backend.SetFail(true)
			legs := r.send("", c, testEnvelope())
			var sent []resolvedStep
			testutil.MustNoErr(t, json.Unmarshal(c.Sent[0].Steps, &sent), "decode")
			o := legs[0]
			if got := storedPlan(t, o); o.VendorOrderID != "" || !reflect.DeepEqual(got, sent) {
				t.Fatalf("refused, the order is %s (vendor %q) on\n got  %+v\n want %+v", o.Status, o.VendorOrderID, got, sent)
			}
			if _, delivery := extractEndpoints(sent); o.DeliveryNode != delivery || o.SourceNode != "IN" {
				t.Errorf("refused, the order reads %s to %s, want IN to %s", o.SourceNode, o.DeliveryNode, delivery)
			}

			spot, err := r.db.GetNodeByDotName("SPOT")
			testutil.MustNoErr(t, err, "spot")
			standing, err := r.db.ListBinsByNode(spot.ID)
			testutil.MustNoErr(t, err, "the spare")
			testutil.MustNoErr(t, r.db.ReleaseReservation(o.ID, standing[0].ID), "let go of the spare")
			testutil.MustNoErr(t, r.db.DeleteBin(standing[0].ID), "take the spare")
			in, err := r.db.GetNodeByDotName("IN")
			testutil.MustNoErr(t, err, "source")
			r.stand(in, "PART")
			r.backend.SetFail(false)
			prScanPass(t, r.d, r.db, legs[0].EdgeUUID)
			if o = prReload(t, r.db, o.ID); o.VendorOrderID == "" {
				t.Fatalf("the spare gone, the order did not go for the source's bin: %s, %s", o.Status, o.QueueReason)
			}
			if got, want := planWords(storedPlan(t, o), "", "PART"), planWords(sent, "", "PART"); got != want {
				t.Errorf("the spare gone, the robot went on\n got  %s\n want %s", got, want)
			}
		})
	}
}

// TestFitToFloor_ThePartnersNewBinIsNotTheOldOne: the fleet takes the robot that
// brings the new bin and refuses its partner, and the new bin is set down on a
// line that holds no old one before the partner is sent. The partner takes
// nothing off the line: an index press's Robot 1 still fills the back, and a leg
// with nothing left to do is skipped.
func TestFitToFloor_ThePartnersNewBinIsNotTheOldOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, want string }{
		{"index/robot 1 refills, consume, changeover, line empty, spot none, back right",
			"wait LINE, pickup IN NEXT, dropoff B"},
		{"two_robot, consume, steady, line full, spot none", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			table := fitCase(t, c.name)
			r.lay("", table)
			r.backend.SetOnCreate(func() { r.backend.SetFail(true) })
			legs := r.send("", table, testEnvelope())
			brings, other := legs[0], legs[1]
			if brings.VendorOrderID == "" || brings.DeliveryNode != "LINE" || other.VendorOrderID != "" {
				t.Fatalf("the fleet took %q to %s and %q, want the first leg alone, to LINE", brings.VendorOrderID, brings.DeliveryNode, other.VendorOrderID)
			}
			// An old bin goes off the line by hand, and OUT has room for another.
			_, err := r.db.Exec(`UPDATE bins SET node_id=(SELECT id FROM nodes WHERE name='OUT-STG') WHERE node_id=(SELECT id FROM nodes WHERE name='LINE')`)
			testutil.MustNoErr(t, err, "move the old bin")
			r.clear("OUT")
			r.land(r.db, brings.EdgeUUID)
			r.backend.SetOnCreate(nil)
			r.backend.SetFail(false)
			prScanPass(t, r.d, r.db, other.EdgeUUID)
			other = prReload(t, r.db, other.ID)
			if c.want == "" {
				if other.Status != StatusSkipped {
					t.Errorf("the other leg is %s (%s) on %s, want it skipped: its line holds the new bin", other.Status, other.QueueReason,
						planWords(storedPlan(t, other), "", other.PayloadCode))
				}
				return
			}
			if got := planWords(withoutInsertedWaits(storedPlan(t, other)), "", other.PayloadCode); other.VendorOrderID == "" || got != c.want {
				t.Errorf("the other leg is %s (%s) on\n got  %s\n want %s", other.Status, other.QueueReason, got, c.want)
			}
		})
	}
}

// TestFitToFloor_ALegGoesByWhatItsPartnerStillHasToDo: the fleet takes an index
// press's Robot 2, which lifts the back and fills a bare line, and refuses Robot 1,
// which then fills the back. Robot 1 stops for a release only while Robot 2 has yet
// to lift the back: not once it has, nor once its order is over.
func TestFitToFloor_ALegGoesByWhatItsPartnerStillHasToDo(t *testing.T) {
	t.Parallel()
	const goes, stops = "pickup IN PART, dropoff B", "wait LINE, pickup IN PART, dropoff B"
	for _, c := range []struct {
		name, want string
		partner    func(r fitRig, o *orders.Order)
	}{
		{"it has yet to lift the back", stops, func(fitRig, *orders.Order) {}},
		{"it has lifted the back", goes, func(r fitRig, o *orders.Order) {
			testutil.MustNoErr(r.t, r.db.AdvanceOrderStepsDone(o.ID, 2), "its lift is done")
		}},
		{"its order is over", goes, func(r fitRig, o *orders.Order) { r.land(r.db, o.EdgeUUID) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			table := fitCase(t, "index/robot 1 refills, consume, steady, line empty, spot none, back right")
			slices.Reverse(table.Sent)
			r.lay("", table)
			r.backend.SetOnCreate(func() { r.backend.SetFail(true) })
			legs := r.send("", table, testEnvelope())
			brings, other := legs[0], legs[1]
			if brings.VendorOrderID == "" || brings.DeliveryNode != "LINE" || other.VendorOrderID != "" {
				t.Fatalf("the fleet took %q to %s and %q, want Robot 2 alone, to LINE", brings.VendorOrderID, brings.DeliveryNode, other.VendorOrderID)
			}
			c.partner(r, brings)
			r.backend.SetOnCreate(nil)
			r.backend.SetFail(false)
			prScanPass(t, r.d, r.db, other.EdgeUUID)
			other = prReload(t, r.db, other.ID)
			if got := planWords(withoutInsertedWaits(storedPlan(t, other)), "", other.PayloadCode); other.VendorOrderID == "" || got != c.want {
				t.Errorf("Robot 1 is %s (%s) on\n got  %s\n want %s", other.Status, other.QueueReason, got, c.want)
			}
		})
	}
}

// TestFitToFloor_AnOldRequestKeepsItsWaitAtTheLine: Core reads the line bare,
// but the request is older than ten minutes, so a person may have fed it.
func TestFitToFloor_AnOldRequestKeepsItsWaitAtTheLine(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	c := fitCase(t, "single_robot, consume, steady, line empty, spot bare")
	for age, wantWait := range map[time.Duration]bool{9 * time.Minute: false, 11 * time.Minute: true} {
		prefix := fmt.Sprintf("AGE%d-", int(age.Minutes()))
		r.lay(prefix, c)
		env := testEnvelope()
		env.Timestamp = time.Now().UTC().Add(-age)
		o := r.send(prefix, c, env)[0]
		got := planWords(storedPlan(t, o), prefix, "PART")
		if o.VendorOrderID == "" || strings.Contains(got, "wait LINE") != wantWait {
			t.Errorf("a request %s old went (vendor %q) on %s; want a wait at the line: %v", age, o.VendorOrderID, got, wantWait)
		}
	}
}

// TestFitToFloor_ASpareOnItsSpotDigsForNothing: the source is a group whose only
// stock is buried, and the swap's bin already stands on its spot. Intake asks
// for no dig and the robot goes. With the spot bare the bin is dug out.
func TestFitToFloor_ASpareOnItsSpotDigsForNothing(t *testing.T) {
	t.Parallel()
	for _, spare := range []bool{true, false} {
		t.Run(fmt.Sprintf("spare on its spot %v", spare), func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			grp, _, slots, part := setupNodeGroup(t, r.db)
			createTestBinAtNode(t, r.db, "OTHER", slots[0][0].ID, "BLOCKER")
			createTestBinAtNode(t, r.db, part.Code, slots[0][2].ID, "BURIED")
			line, spot, out := prNode(t, r.db, "LINE"), prNode(t, r.db, "SPOT"), prNode(t, r.db, "OUT")
			createTestBinAtNode(t, r.db, part.Code, line.ID, "OLD")
			if spare {
				createTestBinAtNode(t, r.db, part.Code, spot.ID, "SPARE")
			}
			fetch := prPick(grp.Name)
			fetch.SpareNode = spot.Name
			prSubmitLeg(r.d, "dig-or-not", "", part.Code, line.Name, fetch, prDropExcl(spot.Name), prWait(line.Name),
				prPick(line.Name), prDrop(out.Name), prPick(spot.Name), prDrop(line.Name))
			prScanPass(t, r.d, r.db, "dig-or-not")
			o := prReloadUUID(t, r.db, "dig-or-not")
			if spare && o.VendorOrderID == "" {
				t.Errorf("its bin stands on the spot, and the order is %s (%s): it dug for a bin it does not fetch", o.Status, o.QueueReason)
			}
			if !spare && o.Status != StatusReshuffling {
				t.Errorf("control: with the spot bare the order is %s (%s), want it digging", o.Status, o.QueueReason)
			}
		})
	}
}

// TestFitToFloor_ASpareOnItsSpotWaitsForNoStock: the source is a group with no
// bin at all, and the swap's bin already stands on its spot, so the robot goes.
// With the spot bare the order waits for material.
func TestFitToFloor_ASpareOnItsSpotWaitsForNoStock(t *testing.T) {
	t.Parallel()
	for _, spare := range []bool{true, false} {
		t.Run(fmt.Sprintf("spare on its spot %v", spare), func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			grp, _, _, part := setupNodeGroup(t, r.db)
			line, spot, out := prNode(t, r.db, "LINE"), prNode(t, r.db, "SPOT"), prNode(t, r.db, "OUT")
			createTestBinAtNode(t, r.db, part.Code, line.ID, "OLD")
			if spare {
				createTestBinAtNode(t, r.db, part.Code, spot.ID, "SPARE")
			}
			fetch := prPick(grp.Name)
			fetch.SpareNode = spot.Name
			prSubmitLeg(r.d, "dry-or-not", "", part.Code, line.Name, fetch, prDropExcl(spot.Name), prWait(line.Name),
				prPick(line.Name), prDrop(out.Name), prPick(spot.Name), prDrop(line.Name))
			prScanPass(t, r.d, r.db, "dry-or-not")
			o := prReloadUUID(t, r.db, "dry-or-not")
			if spare && o.VendorOrderID == "" {
				t.Errorf("its bin stands on the spot, and the order is %s (%s): it waits for a bin it does not fetch", o.Status, o.QueueReason)
			}
			if !spare && (o.Status != StatusQueued || o.QueueCode != string(protocol.QueueWaitingForMaterial)) {
				t.Errorf("control: with the spot bare the order is %s (%s), want it waiting for material", o.Status, o.QueueReason)
			}
		})
	}
}

// TestFitToFloor_AGroupSourceKeepsThePlanAsSent: the fitted plan opens with a
// fetch from a group that was dry at intake, so the pass that finds stock rebuilds
// that step with the slot it chose. The fleet refuses, and the order is back on
// every step it was sent.
func TestFitToFloor_AGroupSourceKeepsThePlanAsSent(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	grp, _, slots, part := setupNodeGroup(t, r.db)
	line, spot, out := prNode(t, r.db, "LINE"), prNode(t, r.db, "SPOT"), prNode(t, r.db, "OUT")
	fetch, turn := prPick(grp.Name), prWait(line.Name)
	fetch.SpareNode, turn.Purpose = spot.Name, "swap"
	r.backend.SetFail(true)
	prSubmitLeg(r.d, "from-a-group", "", part.Code, line.Name, fetch, prDropExcl(spot.Name), turn,
		prPick(line.Name), prDrop(out.Name), prPick(spot.Name), prDrop(line.Name))
	createTestBinAtNode(t, r.db, part.Code, slots[0][0].ID, "STOCK")
	prScanPass(t, r.d, r.db, "from-a-group")
	want := fmt.Sprintf("pickup %s WGA, dropoff SPOT, wait LINE, pickup LINE WGA, dropoff OUT, pickup SPOT WGA, dropoff LINE", slots[0][0].Name)
	o := prReloadUUID(t, r.db, "from-a-group")
	if got := planWords(storedPlan(t, o), "", part.Code); o.VendorOrderID != "" || got != want {
		t.Fatalf("refused, the order is %s (vendor %q) on\n got  %s\n want %s", o.Status, o.VendorOrderID, got, want)
	}
	r.backend.SetFail(false)
	prScanPass(t, r.d, r.db, "from-a-group")
	want = fmt.Sprintf("pickup %s WGA, dropoff LINE", slots[0][0].Name)
	o = prReloadUUID(t, r.db, "from-a-group")
	if got := planWords(withoutInsertedWaits(storedPlan(t, o)), "", part.Code); o.VendorOrderID == "" || got != want {
		t.Errorf("the order is %s (%s) on\n got  %s\n want %s", o.Status, o.QueueReason, got, want)
	}
}

// TestFitToFloor_ABinOfTheWrongPartIsNoSpare: the fetch goes to the source.
func TestFitToFloor_ABinOfTheWrongPartIsNoSpare(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	c := fitCase(t, "sequential/second order, consume, steady, line full, spot wrong")
	r.lay("", c)
	o := r.send("", c, testEnvelope())[0]
	if got := planWords(storedPlan(t, o), "", "PART"); o.VendorOrderID == "" || !strings.HasPrefix(got, "pickup IN PART") {
		t.Errorf("a wrong bin on the spot: the order (vendor %q) went on %s, want the source's bin", o.VendorOrderID, got)
	}
}

// TestFitToFloor_ACarrierThePartMayNotRideIsNoSpare: a full of the part, or an
// empty, on a carrier type the part may not ride stands on the spot, and the
// fetch goes to the source. The same bin on the part's own type is the control.
func TestFitToFloor_ACarrierThePartMayNotRideIsNoSpare(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	other := &bins.BinType{Code: "TRAY", Description: "a carrier PART may not ride"}
	testutil.MustNoErr(t, r.db.CreateBinType(other), "the other carrier")
	own, err := r.db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, err, "the part's carrier")
	part, err := r.db.GetPayloadByCode("PART")
	testutil.MustNoErr(t, err, "the part")
	testutil.MustNoErr(t, r.db.SetPayloadBinTypes(part.ID, []int64{own.ID}), "the part's carriers")
	for _, role := range []string{"consume", "produce"} {
		for i, carrier := range []*bins.BinType{other, own} {
			prefix := fmt.Sprintf("%s-%d-", role, i)
			c := fitCase(t, "sequential/second order, "+role+", steady, line full, spot bare")
			r.lay(prefix, c)
			spot, err := r.db.GetNodeByDotName(prefix + "SPOT")
			testutil.MustNoErr(t, err, "the spot")
			carries := "PART"
			if role == "produce" {
				carries = ""
			}
			b := r.stand(spot, carries)
			_, err = r.db.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, carrier.ID, b.ID)
			testutil.MustNoErr(t, err, "the bin's carrier")
			from := "IN"
			if carrier == own {
				from = "SPOT"
			}
			o := r.send(prefix, c, testEnvelope())[0]
			if got := planWords(storedPlan(t, o), prefix, "PART"); o.VendorOrderID == "" || !strings.HasPrefix(got, "pickup "+from+" ") {
				t.Errorf("%s, a %s on the spot: the order is %s (vendor %q) on %s, want its bin from %s", role, carrier.Code, o.Status, o.VendorOrderID, got, from)
			}
		}
	}
}

// TestFitToFloor_APickedPartialIsTheBinTaken: a fetch names the partial an
// operator picked, and a kept spot. The order takes that bin where it stands,
// at the source or on the spot, whatever else stands on the spot or is on its
// way there.
func TestFitToFloor_APickedPartialIsTheBinTaken(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	for i, tc := range []struct{ name, picked, spot string }{
		{"at the source, the spot bare", "IN", "bare"},
		{"at the source, another right spare on the spot", "IN", "right"},
		{"at the source, another bin on its way to the spot", "IN", "coming"},
		{"on the spot, another right bin at the source", "SPOT", "bare"},
	} {
		prefix := fmt.Sprintf("P%d-", i)
		c := fitCase(t, "sequential/second order, consume, steady, line full, spot "+tc.spot)
		r.lay(prefix, c)
		at, err := r.db.GetNodeByDotName(prefix + tc.picked)
		testutil.MustNoErr(t, err, "where the partial stands")
		picked := createTestBinAtNode(t, r.db, "PART", at.ID, prefix+"PICKED")
		var steps []map[string]any
		testutil.MustNoErr(t, json.Unmarshal(c.Sent[0].Steps, &steps), "decode")
		steps[0]["bin_id"] = picked.ID
		c.Sent[0].Steps, err = json.Marshal(steps)
		testutil.MustNoErr(t, err, "name the partial")
		o := r.send(prefix, c, testEnvelope())[0]
		got, err := r.db.GetBin(picked.ID)
		testutil.MustNoErr(t, err, "the partial")
		if o.VendorOrderID == "" || got.ClaimedBy == nil || *got.ClaimedBy != o.ID {
			t.Errorf("picked %s: the order is %s (%s) and the partial is claimed by %v, want it taken by order %d",
				tc.name, o.Status, o.QueueReason, got.ClaimedBy, o.ID)
		}
		if plan := planWords(storedPlan(t, o), prefix, "PART"); !strings.HasPrefix(plan, "pickup "+tc.picked+" ") {
			t.Errorf("picked %s: the order is on %s", tc.name, plan)
		}
	}
}
