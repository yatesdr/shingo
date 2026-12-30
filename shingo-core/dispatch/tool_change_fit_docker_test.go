//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// tool_change_fit_docker_test.go: a tool change's trip as the Edge sends it, one
// plan for every floor, on a Core whose rows are that floor.

// toolFloor is a tool change's floor on nodes named with prefix. Each market is
// a group of slots; HOME is where the bin on the spot was fetched from.
type toolFloor struct {
	r      fitRig
	prefix string
	c      fitvectors.Case
	at     map[string]*nodes.Node
	onSpot *bins.Bin
}

// rideTheirOwn gives each part a carrier type of its own, so one part's empty is
// not another's.
func (r fitRig) rideTheirOwn() map[string]int64 {
	r.t.Helper()
	types := map[string]int64{}
	for _, code := range []string{"PART", "NEXT", "OTHER"} {
		bt := &bins.BinType{Code: "T-" + code}
		testutil.MustNoErr(r.t, r.db.CreateBinType(bt), "carrier of "+code)
		p, err := r.db.GetPayloadByCode(code)
		testutil.MustNoErr(r.t, err, "payload "+code)
		testutil.MustNoErr(r.t, r.db.SetPayloadBinTypes(p.ID, []int64{bt.ID}), "what "+code+" rides")
		types[code] = bt.ID
	}
	return types
}

// layTool makes c's nodes and stands on them what its floor says; stocked is
// whether the entering market holds the bin the trip fetches.
func (r fitRig) layTool(prefix string, c fitvectors.Case, types map[string]int64, stocked bool) *toolFloor {
	t := r.t
	t.Helper()
	f := &toolFloor{r: r, prefix: prefix, c: c, at: map[string]*nodes.Node{}}
	for _, name := range []string{"IN-STG", "SPOT", "LINE", "OUT-STG", "HOME", "MARKET"} {
		f.at[name] = prNode(t, r.db, prefix+name)
	}
	for _, name := range []string{"IN", "OUT"} {
		grp, err := r.db.CreateNodeGroup(prefix + name)
		testutil.MustNoErr(t, err, name)
		testdb.MarkGroup(t, r.db, grp)
		for i := range 3 {
			s := &nodes.Node{Name: fmt.Sprintf("%s%s-%d", prefix, name, i+1), Enabled: true, ParentID: &grp}
			testutil.MustNoErr(t, r.db.CreateNode(s), "a slot")
			f.at[fmt.Sprintf("%s-%d", name, i+1)] = s
		}
	}
	produce := c.Role == string(protocol.ClaimRoleProduce)
	stand := func(name, part string, empty bool) *bins.Bin {
		n := f.at[name]
		b := &bins.Bin{BinTypeID: types[part], Label: "B-" + n.Name, NodeID: &n.ID, Status: "available"}
		testutil.MustNoErr(t, r.db.CreateBin(b), "a bin at "+n.Name)
		if !empty {
			testutil.MustNoErr(t, r.db.SetBinManifest(b.ID, `{"items":[]}`, part, 100), "its parts")
			testutil.MustNoErr(t, r.db.ConfirmBinManifest(b.ID, ""), "its count")
		}
		return b
	}
	brings := "NEXT"
	if strings.HasPrefix(c.Tool.Kind, "same part") {
		brings = "PART"
	}
	// brought is an order that lifted b at from and sets it down on the spot.
	brought := func(b *bins.Bin, from, status string) {
		o := &orders.Order{EdgeUUID: prefix + "brought", StationUID: "line-1", OrderType: OrderTypeRetrieve, Status: StatusInTransit,
			Quantity: 1, SourceNode: f.at[from].Name, DeliveryNode: f.at["SPOT"].Name}
		testutil.MustNoErr(t, r.db.CreateOrder(o), "the order that brings it")
		testutil.MustNoErr(t, r.db.ReplaceOrderBins(o.ID, []orders.OrderBinRow{{BinID: b.ID, PickStep: 0, DropStep: 1}}), "its bin")
		if status == "" {
			testdb.ClaimBinForTest(t, r.db, b.ID, o.ID)
			return
		}
		_, err := r.db.Exec(`UPDATE orders SET status = $2 WHERE id = $1`, o.ID, status)
		testutil.MustNoErr(t, err, "its end")
	}
	if c.Floor.Line == "full" {
		stand("LINE", "PART", produce && c.Shape == "sequential parked side")
	}
	switch c.Floor.Spot {
	case "right":
		f.onSpot = stand("SPOT", brings, produce)
	case "leaving":
		f.onSpot = stand("SPOT", "PART", produce)
	case "wrong":
		f.onSpot = stand("SPOT", "OTHER", false)
	case "coming":
		brought(stand("MARKET", brings, produce), "MARKET", "")
	}
	if f.onSpot != nil {
		brought(f.onSpot, "HOME", string(protocol.StatusConfirmed))
	}
	if stocked {
		stand("IN-1", brings, produce)
	}
	return f
}

// words is the order's plan in words, a slot by its market.
func (f *toolFloor) words(o *orders.Order) string {
	steps := storedPlan(f.r.t, o)
	for i := range steps {
		if steps[i].Group != "" {
			steps[i].Node = steps[i].Group
		}
		for _, market := range []string{"IN", "OUT"} { // a wait under the bin it fetches stands at that bin's slot
			if steps[i].Action == protocol.ActionWait && strings.HasPrefix(steps[i].Node, f.prefix+market+"-") && f.at[market+"-1"] != nil &&
				len(steps[i].Node) == len(f.at[market+"-1"].Name) {
				steps[i].Node = f.prefix + market
			}
		}
	}
	return planWords(steps, f.prefix, f.c.Sent[0].Payload)
}

// fits is the fit of c's trip on its floor, in the same words.
func (f *toolFloor) fits(sent []plan.Step) (words, waitsAt string) {
	floor := plan.Floor{Line: "LINE", LineBare: f.c.Floor.Line == "empty", Part: f.c.Sent[0].Payload, Spares: map[string]plan.Spare{
		"SPOT": map[string]plan.Spare{"right": plan.SpareStands, "coming": plan.SpareComes}[f.c.Floor.Spot]}}
	if f.onSpot != nil && f.c.Floor.Spot != "right" {
		floor.InTheWay = map[string]plan.InTheWay{"SPOT": {Bin: f.onSpot.ID, Home: "HOME"}}
	}
	fitted, at := plan.Fit(sent, nil, floor)
	return planWords(fitted, "", f.c.Sent[0].Payload), at
}

// TestFitToFloor_AToolChangeGoesOnEveryFloor: every tool change of the table,
// sent as START sends it. The robot goes on the plan the floor wants; the bin
// that stood in its way is taken where it was fetched from; an order that waits
// for a bin on its way to the spot keeps the plan as sent.
// cost: every tool change of the table, shared out over 8 databases, laid out, sent and read back: the fit's
// own table shows the plan, not that Core reads the floor right and sends it.
func TestFitToFloor_AToolChangeGoesOnEveryFloor(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the table")
	const rigs = 8
	var by [rigs][]fitvectors.Case
	n := 0
	for _, c := range cases {
		if c.Tool != nil {
			by[n%rigs] = append(by[n%rigs], c)
			n++
		}
	}
	for k, cases := range by {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			types := r.rideTheirOwn()
			for i, c := range cases {
				f := r.layTool(fmt.Sprintf("T%d-", i), c, types, true)
				var sent []plan.Step
				testutil.MustNoErr(t, json.Unmarshal(c.Sent[0].Steps, &sent), "decode "+c.Name)
				want, waitsAt := f.fits(sent)
				o := r.send(f.prefix, c, testEnvelope())[0]
				got := f.words(o)
				switch {
				case want == "":
					if o.Status != protocol.StatusSkipped {
						t.Errorf("%s: nothing to lift, and it is %s (%s), want skipped", c.Name, o.Status, o.QueueReason)
					}
				case waitsAt != "":
					if asSent := planWords(sent, "", c.Sent[0].Payload); o.QueueCause != string(CauseHoldingForOutside) || got != asSent {
						t.Errorf("%s: it is %s under %q on\n got  %s\n want it waiting on %s", c.Name, o.Status, o.QueueCause, got, asSent)
					}
				case o.VendorOrderID == "":
					t.Errorf("%s did not go: %s, %s (%s) on %s", c.Name, o.Status, o.QueueReason, o.QueueCause, got)
				case got != want:
					t.Errorf("%s went on\n got  %s\n want %s", c.Name, got, want)
				}
			}
		})
	}
}

// toolCase is a consume line's part change of the table, its spot kept by both
// styles, on the floor given.
func toolCase(t *testing.T, line, spot string) fitvectors.Case {
	t.Helper()
	return fitCase(t, "single_robot, two_robot, sequential, index front, consume, tool change, part changes, line "+line+
		", spot "+spot+", kept by both, held at spot, markets two")
}

// TestClearingLift_WhatStandsOnTheSpotIsSeenTo: a bin in the way that Core cannot move
// yet holds the order under spare.keep's own sentence, and the order goes once it
// can. One another order is taking off is waited for, and then nothing is carried
// out. A home chosen on an earlier pass is not read as full by the order's own
// hold on it.
func TestClearingLift_WhatStandsOnTheSpotIsSeenTo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		unstock  bool // the entering market is dry at first
		before   func(t *testing.T, f *toolFloor)
		say      string // the wait's sentence, with the bin's label left as %s
		then     func(t *testing.T, f *toolFloor)
		carries  bool
		waitsFor QueueCause
	}{
		{name: "locked", before: func(t *testing.T, f *toolFloor) { testutil.MustNoErr(t, f.r.db.LockBin(f.onSpot.ID, "pat"), "lock") },
			say: "Bin %s on SPOT is locked. Move it by hand.", waitsFor: CauseHoldingForOutside, carries: true,
			then: func(t *testing.T, f *toolFloor) { testutil.MustNoErr(t, f.r.db.UnlockBin(f.onSpot.ID), "unlock") }},
		{name: "no home with room", before: func(t *testing.T, f *toolFloor) { f.r.stand(f.at["HOME"], "OTHER") },
			say: "Bin %s on SPOT has nowhere to go. Move it by hand.", waitsFor: CauseHoldingForOutside, carries: true,
			then: func(t *testing.T, f *toolFloor) { f.emptied(t, "HOME") }},
		{name: "another order takes it off", waitsFor: CauseHoldingForOutside, say: "An order is taking bin %s off SPOT.",
			before: func(t *testing.T, f *toolFloor) {
				o := &orders.Order{EdgeUUID: f.prefix + "take-home", StationUID: "line-1", OrderType: OrderTypeMove, Status: StatusInTransit,
					Quantity: 1, SourceNode: f.at["SPOT"].Name, DeliveryNode: f.at["HOME"].Name}
				testutil.MustNoErr(t, f.r.db.CreateOrder(o), "the take-home")
				testdb.ClaimBinForTest(t, f.r.db, f.onSpot.ID, o.ID)
			},
			then: func(t *testing.T, f *toolFloor) {
				_, err := f.r.db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, f.onSpot.ID, f.at["HOME"].ID)
				testutil.MustNoErr(t, err, "the bin at home")
				_, err = f.r.db.Exec(`UPDATE orders SET status = 'confirmed' WHERE edge_uuid = $1`, f.prefix+"take-home")
				testutil.MustNoErr(t, err, "the take-home landed")
			}},
		{name: "its home held from an earlier pass", unstock: true, carries: true,
			then: func(t *testing.T, f *toolFloor) { f.r.stand(f.at["IN-2"], "NEXT") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			c := toolCase(t, "full", "wrong")
			f := r.layTool("", c, map[string]int64{"PART": 1, "NEXT": 1, "OTHER": 1}, !tc.unstock)
			if tc.before != nil {
				tc.before(t, f)
			}
			o := r.send("", c, testEnvelope())[0]
			if o.VendorOrderID != "" {
				t.Fatalf("the order went on %s, want it waiting", f.words(o))
			}
			if want := strings.ReplaceAll(tc.say, "%s", f.onSpot.Label); tc.say != "" && (o.QueueCause != string(tc.waitsFor) || o.QueueReason != want) {
				t.Errorf("it waits under %q: %q, want %q: %q", o.QueueCause, o.QueueReason, tc.waitsFor, want)
			}
			tc.then(t, f)
			prScanPass(t, r.d, r.db, o.EdgeUUID)
			o = prReload(t, r.db, o.ID)
			got := f.words(o)
			if o.VendorOrderID == "" {
				t.Fatalf("it did not go: %s, %s (%s) on %s", o.Status, o.QueueReason, o.QueueCause, got)
			}
			if carries := strings.Contains(got, "pickup SPOT PART, dropoff HOME"); carries != tc.carries || strings.Contains(got, "pickup SPOT") != carries {
				t.Errorf("it carries the bin out: %v, want %v: %s", carries, tc.carries, got)
			}
		})
	}
}

// TestClearingLift_TwoSetDownsInOneMarketTakeTwoSlots: the bin on the spot was fetched
// from the market the line's old bin goes to. The trip sets the two down on slots
// of their own, in a lane the first of them deeper, and where the market has room
// for one it waits and goes once there is room for both.
func TestClearingLift_TwoSetDownsInOneMarketTakeTwoSlots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lane bool
		full []string // slots of the market that are taken at first
	}{
		{name: "flat market"},
		{name: "one lane", lane: true},
		{name: "room for one", full: []string{"OUT-2", "OUT-3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			c := toolCase(t, "full", "wrong")
			f := r.layTool("", c, map[string]int64{"PART": 1, "NEXT": 1, "OTHER": 1}, true)
			if tc.lane {
				laneType, err := r.db.GetNodeTypeByCode(protocol.NodeClassLANE)
				testutil.MustNoErr(t, err, "the lane type")
				lane := &nodes.Node{Name: "OUT-LANE", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: f.at["OUT-1"].ParentID}
				testutil.MustNoErr(t, r.db.CreateNode(lane), "the lane")
				for depth := 1; depth <= 3; depth++ {
					_, err := r.db.Exec(`UPDATE nodes SET parent_id = $2, depth = $3 WHERE id = $1`, f.at[fmt.Sprintf("OUT-%d", depth)].ID, lane.ID, depth)
					testutil.MustNoErr(t, err, "a slot of the lane")
				}
			}
			_, err := r.db.Exec(`UPDATE orders SET source_node = 'OUT-1' WHERE edge_uuid = 'brought'`)
			testutil.MustNoErr(t, err, "where the bin on the spot was fetched from")
			for _, slot := range tc.full {
				r.stand(f.at[slot], "OTHER")
			}
			o := r.send("", c, testEnvelope())[0]
			prScanPass(t, r.d, r.db, o.EdgeUUID)
			if tc.full != nil {
				o = prReload(t, r.db, o.ID)
				if want := "Bin " + f.onSpot.Label + " on SPOT has nowhere to go. Move it by hand."; o.VendorOrderID != "" || o.QueueReason != want {
					t.Errorf("with room for one it is %s: %q, want it waiting: %q", o.Status, o.QueueReason, want)
				}
				f.emptied(t, tc.full[0])
				prScanPass(t, r.d, r.db, o.EdgeUUID)
			}
			o = prReload(t, r.db, o.ID)
			var set []string
			for _, s := range storedPlan(t, o) {
				if s.Action == protocol.ActionDropoff && strings.HasPrefix(s.Node, "OUT-") {
					set = append(set, s.Node)
				}
			}
			if o.VendorOrderID == "" || len(set) != 2 || set[0] == set[1] {
				t.Fatalf("it is %s (%s, %s) with set-downs in the market at %v, want it sent with two of their own", o.Status, o.QueueReason, o.QueueCause, set)
			}
			if tc.lane && set[0] < set[1] {
				t.Errorf("the first bin is set down at %s, in front of the second's %s", set[0], set[1])
			}
		})
	}
}

// emptied takes every bin off one of the floor's nodes.
func (f *toolFloor) emptied(t *testing.T, name string) {
	t.Helper()
	standing, err := f.r.db.ListBinsByNode(f.at[name].ID)
	testutil.MustNoErr(t, err, "what stands on "+name)
	for _, b := range standing {
		testutil.MustNoErr(t, f.r.db.DeleteBin(b.ID), "take it off "+name)
	}
}

// TestSpareKeep_ARobotThatIsToHoldAtTheSpotKeepsTheRefillOff: a tool change's
// robot that brings its bin to the bare spot stands on it until Tooling done. From
// the moment it is sent no refill is made for the spot, and once it has gone on to
// the line one is.
func TestSpareKeep_ARobotThatIsToHoldAtTheSpotKeepsTheRefillOff(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	c := toolCase(t, "full", "bare")
	f := r.layTool("", c, map[string]int64{"PART": 1, "NEXT": 1, "OTHER": 1}, true)
	r.stand(f.at["MARKET"], "NEXT")
	o := r.send("", c, testEnvelope())[0]
	if o.VendorOrderID == "" {
		t.Fatalf("the trip did not go: %s", o.QueueReason)
	}
	const holds = "A robot waits at SPOT with a bin, or is on its way there."
	for _, at := range []struct {
		name, set, say string
		made           bool
	}{
		{name: "on its way", set: `steps_done = 0`, say: holds},
		{name: "with its bin", set: `steps_done = 3`, say: holds},
		{name: "at the spot", set: `steps_done = 3, status = 'staged'`, say: holds},
		{name: "released to the line", set: `wait_index = 1, status = 'in_transit'`, made: true},
	} {
		_, err := r.db.Exec(`UPDATE orders SET `+at.set+` WHERE id = $1`, o.ID)
		testutil.MustNoErr(t, err, at.name)
		did, err := r.d.KeepSpare("line-1", protocol.SpareKeepRequest{Spot: "SPOT", Line: "LINE", PayloadCode: "NEXT", Fill: true, Source: "MARKET"})
		testutil.MustNoErr(t, err, "ask")
		if (len(did.Made) == 1) != at.made || did.Say != at.say {
			t.Errorf("%s: Core made %v and says %q, want one made %v, %q", at.name, did.Made, did.Say, at.made, at.say)
		}
	}
}
