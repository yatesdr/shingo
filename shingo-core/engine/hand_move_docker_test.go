//go:build docker

package engine

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/eventbus"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// deckAt is a robot at a point with its deck up or down at rest, a person at
// its controls or not.
func deckAt(robot, point string, x, y float64, loaded, held bool) fleet.RobotStatus {
	s := atPoint(robot, point, x, y)
	if loaded {
		s = loadedDeck(robot)
		s.CurrentStation, s.LastStation, s.X, s.Y = point, point, x, y
	}
	if held {
		s.Undispatchable = fleet.Undispatchable{Status: 1, Unlock: 1}
	}
	return s
}

// lifts is a person driving under the bin on a spot and lifting it.
func (r *endingRig) lifts(at string) {
	r.reads(deckAt(r.hand, at, 4, 5, false, true), false)
	r.reads(deckAt(r.hand, at, 4, 5, true, true), false)
}

// putsDown is a person setting down what the robot carries at a point, "" for
// none.
func (r *endingRig) putsDown(at string) {
	r.reads(deckAt(r.hand, "", 6, 7, true, true), false)
	r.reads(deckAt(r.hand, at, 8, 9, false, true), false)
}

// parks is the order's robot setting its bin down at its wait.
func (r *endingRig) parks() {
	r.block("park", "END-STG", "JackUnload")
	r.setsDown("END-STG")
}

// goesOn gives the order's last two steps their block ids.
func (r *endingRig) goesOn() {
	r.t.Helper()
	_, err := r.db.Exec(`UPDATE orders SET block_actions=
		'{"lift":"pickup","park":"dropoff","fetch":"pickup","drop":"dropoff"}' WHERE id=$1`, r.order.ID)
	testutil.MustNoErr(r.t, err, "the order's last two blocks")
}

// moves is the hand moves on record, as "target: sentence".
func (r *endingRig) moves() []string {
	r.t.Helper()
	rows, err := r.db.ListRecoveryActions(50)
	testutil.MustNoErr(r.t, err, "the recovery actions")
	var out []string
	for _, a := range rows {
		if a.Action == service.HandMoveAction {
			out = append(out, a.TargetType+": "+a.Detail)
		}
	}
	return out
}

// sentHome is where a robot was sent with the bin, "" for nowhere.
func (r *endingRig) sentHome() string {
	r.t.Helper()
	ords, err := r.db.ListOrdersByBin(r.bin, 20)
	testutil.MustNoErr(r.t, err, "the bin's orders")
	to := ""
	for _, o := range ords {
		if o.ID != r.order.ID {
			to += o.SourceNode + ">" + o.DeliveryNode
		}
	}
	return to
}

// is fails unless the bin is booked at a node with its order's claim held or
// not.
func (r *endingRig) is(when, at string, claimed bool) {
	r.t.Helper()
	b, err := r.db.GetBin(r.bin)
	testutil.MustNoErr(r.t, err, "the bin")
	if b.NodeName != at || (b.ClaimedBy != nil) != claimed {
		r.t.Errorf("%s: the bin is booked at %q (claimed %v, note %q), want %q (claimed %v)",
			when, b.NodeName, b.ClaimedBy != nil, b.AnomalyNote, at, claimed)
	}
}

// TestHandMove_ALiftIsRememberedOnlyWhereOneBinStands: which deck going up is a
// person lifting a bin Core can name. Each row is one robot's readings.
func TestHandMove_ALiftIsRememberedOnlyWhereOneBinStands(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newUnstartedEngine(t, db, simulator.New())
	at := map[string]int64{}
	for _, name := range []string{"HL-ONE", "HL-NEXT", "HL-NONE", "HL-TWO", "HL-ORDER"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
		at[name] = n.ID
	}
	one := testdb.CreateBinAtNode(t, db, sd.Payload.Code, at["HL-ONE"], "HL-BIN")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, at["HL-NEXT"], "HL-BESIDE")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, at["HL-TWO"], "HL-TWO-A")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, at["HL-TWO"], "HL-TWO-B")
	claimed := testdb.CreateBinAtNode(t, db, sd.Payload.Code, at["HL-ORDER"], "HL-CLAIMED")
	o := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID, o.Status = "hl-order", protocol.StatusInTransit })
	testdb.ClaimBinForTest(t, db, claimed.ID, o.ID)
	_, err := db.Exec(`UPDATE orders SET robot_id='HL-CARRIER' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "the order's robot")
	cacheRobot(eng, loadedDeck("HL-CARRIER"))

	const held, free, up, down = true, false, true, false
	onItsWay := func(point string, x float64) fleet.RobotStatus {
		s := deckAt("HL-HAND", point, x, 5, down, held)
		s.JackState = 0
		s.LiftHeight = 0
		return s
	}
	read := func(point string, x float64, loaded, by bool) fleet.RobotStatus {
		return deckAt("HL-HAND", point, x, 5, loaded, by)
	}
	for _, tc := range []struct {
		name     string
		readings []fleet.RobotStatus
		want     int64
	}{
		{"on its spot", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("HL-ONE", 4, up, held)}, one.ID},
		{"off already at the first loaded reading", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("", 6, up, held)}, one.ID},
		{"past a point that is no spot", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("CP37", 6, up, held)}, one.ID},
		{"the controls given back before the next reading", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("HL-ONE", 4, up, free)}, one.ID},
		{"the spot's name gone as the deck goes up", []fleet.RobotStatus{read("HL-ONE", 4, down, held), onItsWay("", 4), read("", 4, up, held)}, one.ID},
		{"on the next spot by the first loaded reading", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("HL-NEXT", 6, up, held)}, 0},
		{"the fleet's own lift", []fleet.RobotStatus{read("HL-ONE", 4, down, free), read("HL-ONE", 4, up, free)}, 0},
		{"the controls taken after the lift", []fleet.RobotStatus{read("HL-ONE", 4, down, free), read("HL-ONE", 4, up, held)}, 0},
		{"in an aisle, past the full spot", []fleet.RobotStatus{read("HL-ONE", 4, down, held), read("", 6, down, held), read("", 6, up, held)}, 0},
		{"in an aisle, the deck going up as it stops", []fleet.RobotStatus{read("HL-ONE", 4, down, held), onItsWay("", 6), read("", 6, up, held)}, 0},
		{"on a spot Core shows empty", []fleet.RobotStatus{read("HL-NONE", 4, down, held), read("HL-NONE", 4, up, held)}, 0},
		{"on a spot Core shows two on", []fleet.RobotStatus{read("HL-TWO", 4, down, held), read("HL-TWO", 4, up, held)}, 0},
		{"where a bin on its order's robot stood", []fleet.RobotStatus{read("HL-ORDER", 4, down, held), read("HL-ORDER", 4, up, held)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng.deckReads, eng.handLifts = nil, nil
			for _, s := range tc.readings {
				cacheRobot(eng, s)
				eng.followHandMoves()
			}
			if got := eng.handLifts["HL-HAND"].BinID; got != tc.want {
				t.Errorf("remembered bin %d, want %d (0 is none)", got, tc.want)
			}
		})
	}
	t.Run("silent for longer than the witness between the two", func(t *testing.T) {
		eng.deckReads, eng.handLifts = nil, nil
		cacheRobot(eng, read("HL-ONE", 4, down, held))
		eng.followHandMoves()
		was := eng.deckReads["HL-HAND"]
		was.At = was.At.Add(-eng.deckWitnessRecency() - time.Minute)
		eng.deckReads["HL-HAND"] = was
		cacheRobot(eng, read("HL-ONE", 4, up, held))
		eng.followHandMoves()
		if got := eng.handLifts["HL-HAND"].BinID; got != 0 {
			t.Errorf("remembered bin %d after a silence, want none", got)
		}
	})
}

// heard is what every station was told of the bin's leaving and landing since
// the outbox's row after, as "subject node order".
func (r *endingRig) heard(after int) []string {
	r.t.Helper()
	var out []string
	for _, n := range materialNotices(r.t, r.db)[after:] {
		if n.bin == r.bin && strings.HasPrefix(n.kind, "transit.") {
			out = append(out, strings.TrimSpace(n.kind+" "+n.node+" "+n.uuid))
		}
	}
	return out
}

// TestHandMove_EachPlaceItComesDown: where a bin a person lifted is booked, by
// where its deck comes down and who has the controls; its order keeps it, and
// the landing is the order's only on the bin's own last drop.
func TestHandMove_EachPlaceItComesDown(t *testing.T) {
	t.Parallel()
	const left, landed = protocol.SubjectBinPickedUp, protocol.SubjectBinLanded
	for _, tc := range []struct {
		name  string
		steps func(r *endingRig)
		at    string
		said  string   // the record
		heard []string // what the stations hear
		event string
	}{
		{"on another spot", func(r *endingRig) {
			r.lifts("END-STG")
			r.putsDown("END-OTHER")
		}, "END-OTHER", "order: bin END-BIN was moved by hand to END-OTHER (from END-STG, AMR-END)",
			[]string{left + " END-STG", landed + " END-OTHER"}, "moved END-STG>END-OTHER"},
		// A page's move there is refused; a bin that stands there is booked, so no
		// robot is sent to it.
		{"where another order's robot is to stand with its bin", func(r *endingRig) {
			r.takesSpot("END-OTHER")
			r.lifts("END-STG")
			r.putsDown("END-OTHER")
		}, "END-OTHER", "order: bin END-BIN was moved by hand to END-OTHER (from END-STG, AMR-END)",
			[]string{left + " END-STG", landed + " END-OTHER"}, "moved END-STG>END-OTHER"},
		{"on its order's last drop", func(r *endingRig) {
			r.lifts("END-STG")
			r.putsDown("END-LINE")
		}, "END-LINE", "order: bin END-BIN was moved by hand to END-LINE (from END-STG, AMR-END)",
			[]string{left + " END-STG", landed + " END-LINE ending"}, "moved END-STG>END-LINE"},
		{"on the spot it was lifted from", func(r *endingRig) {
			r.lifts("END-STG")
			r.putsDown("END-STG")
		}, "END-STG", "", nil, ""},
		{"by its order, the controls given back", func(r *endingRig) {
			r.lifts("END-STG")
			r.reads(deckAt(r.hand, "", 6, 7, true, false), true)
			r.setsDown("END-OTHER")
		}, "END-STG", "", nil, ""},
		{"booked elsewhere since", func(r *endingRig) {
			r.lifts("END-STG")
			spot, err := r.db.GetNodeByName("END-SPOT")
			testutil.MustNoErr(r.t, err, "the spot")
			_, err = r.db.Exec(`UPDATE bins SET node_id=$1 WHERE id=$2`, spot.ID, r.bin)
			testutil.MustNoErr(r.t, err, "book it elsewhere")
			r.putsDown("END-OTHER")
		}, "END-SPOT", "", nil, ""},
		{"in the air for longer than the window", func(r *endingRig) {
			r.lifts("END-STG")
			r.eng.dropObsMu.Lock()
			l := r.eng.handLifts[r.hand]
			l.At = l.At.Add(-r.eng.strandedSweepWindow() - time.Minute)
			r.eng.handLifts[r.hand] = l
			r.eng.dropObsMu.Unlock()
			r.putsDown("END-OTHER")
		}, "END-STG", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			registerActiveEdge(t, r.db, "edge.end")
			r.parks()
			var events []string
			eventbus.SubscribeTyped(r.eng.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
				if p := evt.Payload; p.BinID == r.bin {
					events = append(events, string(p.Action)+" "+r.node(p.FromNodeID)+">"+r.node(p.ToNodeID))
				}
			}, EventBinUpdated)
			before := len(materialNotices(t, r.db))
			tc.steps(r)
			r.is("set down", tc.at, true)
			if got := strings.Join(r.moves(), "; "); got != tc.said {
				t.Errorf("recorded %q, want %q", got, tc.said)
			}
			if got := r.heard(before); !slices.Equal(got, tc.heard) {
				t.Errorf("the stations heard %q, want %q", got, tc.heard)
			}
			if got := strings.Join(events, "; "); got != tc.event {
				t.Errorf("events %q, want %q", got, tc.event)
			}
			r.eng.dropObsMu.Lock()
			defer r.eng.dropObsMu.Unlock()
			if n := len(r.eng.handLifts); n != 0 {
				t.Errorf("%d lifts remembered once the bin is down, want none", n)
			}
		})
	}
}

// takesSpot is another order under way whose robot is to wait at a spot holding
// its bin, which the dropoff gate counts as taking it.
func (r *endingRig) takesSpot(name string) {
	r.t.Helper()
	o := testdb.CreateOrder(r.t, r.db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.Status, o.DeliveryNode = "ending-other", "edge.end", protocol.StatusInTransit, "END-LINE"
		o.StepsJSON = `[{"action":"pickup","node":"END-SPOT"},{"action":"wait","node":"` + name + `"},{"action":"dropoff","node":"END-LINE"}]`
	})
	spot, err := r.db.GetNodeByName("END-SPOT")
	testutil.MustNoErr(r.t, err, "the other order's source")
	first, err := r.db.GetBin(r.bin)
	testutil.MustNoErr(r.t, err, "the bin")
	b := testdb.CreateBinAtNode(r.t, r.db, first.PayloadCode, spot.ID, "END-HELD")
	testdb.ClaimBinForTest(r.t, r.db, b.ID, o.ID)
	if n, err := r.db.CountInFlightOrdersByDeliveryNodeExcluding(name, r.order.ID); err != nil || n != 1 {
		r.t.Fatalf("fixture: %d orders take %s (%v), want the other one", n, name, err)
	}
}

func (r *endingRig) node(id int64) string {
	r.t.Helper()
	if id == 0 {
		return ""
	}
	n, err := r.db.GetNode(id)
	testutil.MustNoErr(r.t, err, "the node")
	return n.Name
}

// TestHandMove_AFullSpotIsLostWithTheNote: a bin set down where Core cannot book
// it is off its old spot and lost, and stays lost, its note with it, however its
// order ends and wherever that order's robot stops: no pass books it onto the
// full spot by moving the other bin's record aside.
func TestHandMove_AFullSpotIsLostWithTheNote(t *testing.T) {
	t.Parallel()
	full := func(r *endingRig) { r.putsDown("END-OTHER") }
	noName := func(r *endingRig) { r.putsDown("") }
	silent := func(r *endingRig) {
		r.eng.dropObsMu.Lock()
		was := r.eng.deckReads[r.hand]
		was.At = was.At.Add(-r.eng.deckWitnessRecency() - time.Minute)
		r.eng.deckReads[r.hand] = was
		r.eng.dropObsMu.Unlock()
		r.reads(deckAt(r.hand, "END-SPOT", 8, 9, false, true), false)
	}
	cancel := func(r *endingRig) { r.cancel(r.order) }
	fail := (*endingRig).fail
	finish := func(r *endingRig) {
		r.goesOn()
		r.block("drop", "END-LINE", "JackUnload")
		r.setsDown("END-LINE")
		r.finishes(r.order)
	}
	for _, tc := range []struct {
		name string
		down func(r *endingRig)
		ends func(r *endingRig)
		note string
	}{
		{"on a full spot, then cancelled", full, cancel, "set down by hand at END-OTHER, where Core shows another bin; "},
		{"on a full spot, then failed", full, fail, "END-OTHER"},
		{"on a full spot, then finished", full, finish, "END-OTHER"},
		{"away from any spot, then cancelled", noName, cancel, "set down by hand at no known spot; "},
		{"away from any spot, then finished", noName, finish, "x=8.00 y=9.00"},
		{"its robot silent, then cancelled", silent, cancel, "set down by hand while Core heard nothing from its robot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			r.parks()
			other, err := r.db.GetNodeByName("END-OTHER")
			testutil.MustNoErr(t, err, "the full spot")
			sd, err := r.db.GetBin(r.bin)
			testutil.MustNoErr(t, err, "the bin")
			there := testdb.CreateBinAtNode(t, r.db, sd.PayloadCode, other.ID, "END-THERE")
			r.lifts("END-STG")
			tc.down(r)
			r.is("set down", "_TRANSIT", true)
			note := binNote(t, r.db, r.bin)
			if !strings.Contains(note, tc.note) || !strings.Contains(note, "lifted at END-STG") {
				t.Errorf("note %q, want it to say %q and where it was lifted", note, tc.note)
			}
			if got := r.moves(); len(got) != 1 || !strings.HasPrefix(got[0], "order: bin END-BIN was moved by hand and set down ") {
				t.Errorf("recorded %q, want one sentence on the order", got)
			}
			trips, err := r.db.OrderCartTrips([]*orders.Order{r.order})
			testutil.MustNoErr(t, err, "the bin's trip")
			if got := trips[r.order.ID]; len(got) != 1 || got[0].Trip == domain.TripCarried {
				t.Errorf("the order's trip reads %+v, want its bin on no robot", got)
			}
			r.setsDown("END-SPOT")
			tc.ends(r)
			r.setsDown("END-SPOT")
			r.eng.sweepStrandedBins()
			r.eng.sweepStrandedBins()
			if got := binNote(t, r.db, r.bin); got != note {
				t.Errorf("note %q once its order ended, want it unchanged: %q", got, note)
			}
			b, err := r.db.GetBin(r.bin)
			testutil.MustNoErr(t, err, "the bin")
			o, err := r.db.GetOrder(r.order.ID)
			testutil.MustNoErr(t, err, "the order")
			r.is("its order ended ("+string(o.Status)+")", "_TRANSIT", !protocol.IsTerminal(o.Status))
			if !b.LostByHand {
				t.Error("the bin no longer reads left lost by a person")
			}
			if at := binNodeName(t, r.db, there.ID); at != "END-OTHER" {
				t.Errorf("the other bin's record moved to %q, want it left at END-OTHER", at)
			}
			if to := r.sentHome(); to != "" {
				t.Errorf("a robot was sent for it, %q, want none", to)
			}
		})
	}
}

// TestHandMove_ItsOrdersNextSetDownIsItsOtherBins: a two-bin order's robot has
// one bin on its deck while a person, with another robot, leaves the other one
// lost. The robot's next set-down, on a spot both bins have a drop at, is the
// bin it has.
func TestHandMove_ItsOrdersNextSetDownIsItsOtherBins(t *testing.T) {
	t.Parallel()
	r := newEndingRig(t, true)
	r.parks()
	two := r.takesASecond("END-STG")
	r.hand = "AMR-HAND"
	r.lifts("END-STG")
	r.putsDown("")
	r.is("left away from any spot", "_TRANSIT", true)
	r.block("drop2", "END-STG", "JackUnload")
	if at := binNodeName(t, r.db, two); at != "END-STG" {
		t.Errorf("the bin on the robot's deck is booked at %q, want END-STG, where the robot set it down", at)
	}
	r.is("its robot's next set-down", "_TRANSIT", true)
}

// takesASecond adds a second bin to the order, from END-SPOT to a drop, and has
// its robot lift it.
func (r *endingRig) takesASecond(to string) int64 {
	r.t.Helper()
	spot, err := r.db.GetNodeByName("END-SPOT")
	testutil.MustNoErr(r.t, err, "the second bin's spot")
	first, err := r.db.GetBin(r.bin)
	testutil.MustNoErr(r.t, err, "the first bin")
	b := testdb.CreateBinAtNode(r.t, r.db, first.PayloadCode, spot.ID, "END-TWO")
	_, err = r.db.Exec(`UPDATE orders SET block_actions=
			'{"lift":"pickup","park":"dropoff","lift2":"pickup","drop2":"dropoff","fetch":"pickup","drop":"dropoff"}',
		steps_json=$1 WHERE id=$2`,
		`[{"action":"pickup","node":"END-SRC"},{"action":"dropoff","node":"END-STG"},{"action":"wait","node":"END-STG"},`+
			`{"action":"pickup","node":"END-STG"},{"action":"dropoff","node":"END-LINE"},`+
			`{"action":"pickup","node":"END-SPOT"},{"action":"dropoff","node":"`+to+`"}]`, r.order.ID)
	testutil.MustNoErr(r.t, err, "the order's second bin")
	testdb.SeedCartRow(r.t, r.db, r.order.ID, b.ID, 5, 6)
	testdb.ClaimBinForTest(r.t, r.db, b.ID, r.order.ID)
	r.block("lift2", "END-SPOT", "JackLoad")
	r.reread()
	return b.ID
}

// TestHandMove_NoRobotIsSentForABinInTheAir: an ended order's bin is not asked
// after while a person has it up, and afterwards goes by where it stands: on
// its order's last drop it stays, on the order's staging spot it goes home as
// any bin parked there.
func TestHandMove_NoRobotIsSentForABinInTheAir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		lifted bool
		steps  func(r *endingRig)
		at     string
		sent   string
	}{
		{"set down on the line, then cancelled", true, func(r *endingRig) {
			r.parks()
			r.lifts("END-STG")
			r.putsDown("END-LINE")
			r.cancel(r.order)
		}, "END-LINE", ""},
		{"cancelled in the air, then set down on the line", true, func(r *endingRig) {
			r.parks()
			r.lifts("END-STG")
			r.cancel(r.order)
			r.eng.sweepStrandedBins()
			r.is("in the air", "END-STG", false)
			if to := r.sentHome(); to != "" {
				r.t.Errorf("in the air: a robot was sent for it, %q, want none", to)
			}
			r.putsDown("END-LINE")
		}, "END-LINE", ""},
		{"cancelled in the air, then put back on the staging spot", true, func(r *endingRig) {
			r.parks()
			r.lifts("END-STG")
			r.cancel(r.order)
			r.putsDown("END-STG")
		}, "END-STG", "END-STG>END-SRC"},
		{"set down on the staging spot by hand, then cancelled", false, func(r *endingRig) {
			r.lifts("END-SRC")
			r.putsDown("END-STG")
			r.cancel(r.order)
		}, "END-STG", "END-STG>END-SRC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, tc.lifted)
			tc.steps(r)
			r.eng.sweepStrandedBins()
			r.eng.sweepStrandedBins()
			b, err := r.db.GetBin(r.bin)
			testutil.MustNoErr(t, err, "the bin")
			if to := r.sentHome(); b.NodeName != tc.at || to != tc.sent {
				t.Errorf("the bin is at %q and a robot was sent %q, want %q and %q", b.NodeName, to, tc.at, tc.sent)
			}
		})
	}
}

// TestHandMove_ABinSetDownOnItsOrdersSpotGoesHomeWhenTheOrderEnds: a person takes
// the line's bin off the line and sets it down where its waiting order was to.
// Core plans the rest of the trip for that bin, whatever the source holds, and
// when the order ends short the bin goes home as one its robot had set down
// there: at once, after passes the fleet refused, and with a robot sent.
// cost: 12 leaves, each its own cloned database: the plan, the bin rows and the way home are read off what intake, the pass and the end write between them.
func TestHandMove_ABinSetDownOnItsOrdersSpotGoesHomeWhenTheOrderEnds(t *testing.T) {
	t.Parallel()
	back := func(from string) []protocol.ComplexOrderStep {
		lift := holdStep(protocol.ActionPickup, "STG", protocol.TakesOwn)
		lift.PayloadCode, lift.ElseFrom = "PART-A", from
		return []protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, "LINE", protocol.TakesOld), pinDrop("STG"),
			pinStationWait("STG"), lift, pinDrop("LINE")}
	}
	aside := func(node string) protocol.ComplexOrderStep {
		return protocol.ComplexOrderStep{Action: protocol.ActionDropoff, Node: node, ExclusiveSlot: true}
	}
	trips := []struct {
		name  string
		steps []protocol.ComplexOrderStep
		stock []string
		rest  string // what is left to do for the moved bin, as it lifts and sets down
		home  string
	}{
		{"out and back, no source", back(""), []string{"LINE"}, "STG>LINE", "LINE"},
		{"out and back, a source with stock", back("MKT"), []string{"LINE", "MKT"}, "STG>LINE", "LINE"},
		{"a swap's old bin", []protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, "MKT", protocol.TakesNew), aside("OUT-2"), pinStationWait("OUT-2"),
			holdStep(protocol.ActionPickup, "LINE", protocol.TakesOld), aside("STG"), holdStep(protocol.ActionPickup, "OUT-2", protocol.TakesOwn), pinDrop("LINE"),
			holdStep(protocol.ActionPickup, "STG", protocol.TakesOwn), pinDrop("OUT")}, []string{"LINE", "MKT"}, "STG>OUT", "HOME-S1"},
	}
	ends := []struct {
		name           string
		passes, answer bool
		end            func(r *endingRig)
	}{
		{"cancelled at once", false, false, func(r *endingRig) { r.cancel(r.order) }},
		{"cancelled, the fleet refusing", true, false, func(r *endingRig) { r.cancel(r.order) }},
		{"cancelled with a robot sent", true, true, func(r *endingRig) { r.cancel(r.order) }},
		{"failed with a robot sent, which reads idle later", true, true, func(r *endingRig) {
			_, err := r.db.Exec(`UPDATE orders SET robot_id=$1 WHERE id=$2`, endingRobot, r.order.ID)
			testutil.MustNoErr(r.t, err, "its robot")
			r.reread()
			busy := dispatchableRobot(endingRobot)
			busy.Busy = true
			cacheRobot(r.eng, busy)
			r.fail()
			cacheRobot(r.eng, dispatchableRobot(endingRobot))
		}},
	}
	for _, trip := range trips {
		for _, end := range ends {
			t.Run(trip.name+"/"+end.name, func(t *testing.T) {
				t.Parallel()
				h := newHoldRig(t)
				h.eng.fulfillment.Stop() // the passes are this test's
				grp, _ := storeGroupWithSlot(t, h.db, "HOME")
				seedClaim(t, h.db, "PROC", "STY", "LINE", h.part, grp.Name, true)
				h.stand(trip.stock...)
				h.fleet.SetFail(true)
				h.trip("trip", "LINE", trip.steps)
				bin, err := h.db.GetBinByLabel("AT-LINE")
				testutil.MustNoErr(t, err, "the line's bin")
				if !bin.HasPendingReservation {
					t.Fatalf("fixture: the order waits under %q without holding the line's bin", h.order("trip").QueueCause)
				}
				r := &endingRig{t: t, db: h.db, eng: h.eng, bin: bin.ID, order: h.order("trip"), hand: endingRobot}
				r.lifts("LINE")
				r.putsDown("STG")
				h.fleet.SetFail(!end.answer)
				if end.passes {
					h.eng.RunFulfillmentScan()
					h.eng.RunFulfillmentScan()
				}
				if end.answer {
					h.went("trip", "the bin on its spot")
					rest := ""
					for _, l := range testdb.CartLifts(t, h.db, r.order.ID) {
						if l.BinID == bin.ID {
							rest += l.From + ">" + l.To
						}
					}
					if rest != trip.rest {
						t.Errorf("the robot is sent to take the moved bin %q, want %q (it lifts at %v)", rest, trip.rest, h.lifts("trip"))
					}
				}
				h.fleet.SetFail(false)
				r.reread()
				end.end(r)
				h.eng.sweepStrandedBins()
				if at, to := binNodeName(t, h.db, bin.ID), r.sentHome(); at != "STG" || to != "STG>"+trip.home {
					t.Errorf("the order ended with the bin at %q and a robot was sent %q, want STG>%s", at, to, trip.home)
				}
			})
		}
	}
}

// TestHandMove_ItsOrdersLiftFindsALostBin: a bin put back too far off its spot
// to name it is lost until its order's robot lifts it there, and is then on the
// robot. A block reported again finds nothing.
func TestHandMove_ItsOrdersLiftFindsALostBin(t *testing.T) {
	t.Parallel()
	t.Run("its lift", func(t *testing.T) {
		t.Parallel()
		r := newEndingRig(t, true)
		r.parks()
		r.goesOn()
		r.lifts("END-STG")
		r.putsDown("")
		r.block("fetch", "END-STG", "JackLoad")
		r.is("lifted by its order's robot", "_TRANSIT", true)
		b, err := r.db.GetBin(r.bin)
		testutil.MustNoErr(t, err, "the bin")
		if b.LostByHand || b.AnomalyAt != nil {
			t.Errorf("the bin still reads lost (since %v) on its order's robot", b.AnomalyAt)
		}
		r.finishes(r.order)
		if at := binNodeName(t, r.db, r.bin); at != "END-LINE" {
			t.Errorf("the bin is booked at %q once its order finished, want END-LINE", at)
		}
	})
	t.Run("the same lift reported again", func(t *testing.T) {
		t.Parallel()
		r := newEndingRig(t, true)
		r.parks()
		r.lifts("END-STG")
		r.putsDown("")
		r.block("lift", "END-SRC", "JackLoad")
		b, err := r.db.GetBin(r.bin)
		testutil.MustNoErr(t, err, "the bin")
		if !b.LostByHand {
			t.Errorf("a lift reported again found the lost bin (at %q, note %q)", b.NodeName, b.AnomalyNote)
		}
	})
}

// TestHandMove_ItsOrderIsLeftAlone is what an order does today when a person
// moves its bin, by where the bin comes down and by what its robot does next.
// Core books the move and does nothing to the order. fetch is a robot that has
// still to lift the bin; carries is the order's own robot, driven by a person
// with the bin on it, which is no lift by hand. Each row says where the bin is
// booked at the end; the wrong ones say so.
// cost: 12 leaves, each its own cloned database, driven block by block: where a bin and its order end is read off their rows.
func TestHandMove_ItsOrderIsLeftAlone(t *testing.T) {
	t.Parallel()
	const fetch, carries = true, false
	noCart := (*endingRig).fail // its robot finds no bin to lift
	finish := func(r *endingRig) { r.finishes(r.order) }
	onward := func(r *endingRig) {
		r.block("fetch", "END-STG", "JackLoad")
		r.reads(deckAt(endingRobot, "", 6, 7, true, false), true)
		r.finishes(r.order)
	}
	for _, tc := range []struct {
		name  string
		next  bool
		down  func(r *endingRig)
		mid   string // where it is booked with the order still going
		then  func(r *endingRig)
		at    string
		ended protocol.Status
		sent  string
	}{
		{"to be lifted; on its last drop", fetch, func(r *endingRig) { r.putsDown("END-LINE") },
			"END-LINE", noCart, "END-LINE", protocol.StatusFailed, ""},
		{"to be lifted; put back where it stood", fetch, func(r *endingRig) { r.putsDown("END-STG") },
			"END-STG", onward, "END-LINE", protocol.StatusDelivered, ""},
		{"to be lifted; on a spot that is none of its order's", fetch, func(r *endingRig) { r.putsDown("END-OTHER") },
			"END-OTHER", noCart, "END-OTHER", protocol.StatusFailed, ""},
		{"to be lifted; away from any spot", fetch, func(r *endingRig) { r.putsDown("") },
			"_TRANSIT", noCart, "_TRANSIT", protocol.StatusFailed, ""},
		{"to be lifted; the controls given back with it up", fetch, func(r *endingRig) {
			r.reads(deckAt(endingRobot, "", 6, 7, true, false), true)
		}, "END-STG", finish, "END-LINE", protocol.StatusDelivered, ""},
		{"carried; on its last drop", carries, func(r *endingRig) { r.putsDown("END-LINE") },
			"_TRANSIT", finish, "END-LINE", protocol.StatusDelivered, ""},
		{"carried; on the drop that is next", carries, func(r *endingRig) {
			r.putsDown("END-STG")
			r.block("park", "END-STG", "JackUnload")
		}, "END-STG", onward, "END-LINE", protocol.StatusDelivered, ""},
		// Wrong: it stands at END-STG.
		{"carried; on an earlier drop, its order finishing past it", carries, func(r *endingRig) { r.putsDown("END-STG") },
			"_TRANSIT", finish, "END-LINE", protocol.StatusDelivered, ""},
		// Wrong: it stands at END-OTHER.
		{"carried; on a spot that is none of its order's", carries, func(r *endingRig) { r.putsDown("END-OTHER") },
			"_TRANSIT", finish, "END-LINE", protocol.StatusDelivered, ""},
		// Wrong: it stands away from any spot.
		{"carried; away from any spot, its order's next drop reported", carries, func(r *endingRig) {
			r.putsDown("")
			r.block("park", "END-STG", "JackUnload")
		}, "END-STG", finish, "END-LINE", protocol.StatusDelivered, ""},
		{"carried; the controls given back with it up", carries, func(r *endingRig) {
			r.reads(deckAt(endingRobot, "", 6, 7, true, true), false)
			r.reads(deckAt(endingRobot, "", 6, 7, true, false), true)
		}, "_TRANSIT", finish, "END-LINE", protocol.StatusDelivered, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			r.goesOn()
			if tc.next == fetch {
				r.parks()
				r.lifts("END-STG")
			}
			tc.down(r)
			r.is("set down", tc.mid, true)
			o, err := r.db.GetOrder(r.order.ID)
			testutil.MustNoErr(t, err, "the order")
			if o.Status != protocol.StatusInTransit {
				t.Errorf("the order reads %q once the bin is down, want it left in_transit", o.Status)
			}
			tc.then(r)
			r.eng.sweepStrandedBins()
			o, err = r.db.GetOrder(r.order.ID)
			testutil.MustNoErr(t, err, "the order")
			at, to := binNodeName(t, r.db, r.bin), r.sentHome()
			if at != tc.at || o.Status != tc.ended || to != tc.sent {
				t.Errorf("the bin is at %q, its order %q, a robot sent %q; want %q, %q and %q",
					at, o.Status, to, tc.at, tc.ended, tc.sent)
			}
		})
	}
	t.Run("two bins, one moved to its last drop and the other on the staging spot", func(t *testing.T) {
		t.Parallel()
		r := newEndingRig(t, true)
		r.parks()
		two := r.takesASecond("END-OTHER")
		r.hand = "AMR-HAND"
		r.lifts("END-STG")
		r.putsDown("END-LINE")
		r.block("drop2", "END-OTHER", "JackUnload")
		r.fail()
		r.eng.sweepStrandedBins()
		r.is("its order failed", "END-LINE", false)
		if at := binNodeName(t, r.db, two); at != "END-OTHER" {
			t.Errorf("the other bin is booked at %q, want END-OTHER, where the robot set it down", at)
		}
	})
}

// TestHandMove_AnEndedOrdersOtherBinIsBooked: a person puts one bin of a
// two-bin order on a spot that is not its last drop; the robot has set the other
// one down. However the order ends, the other bin is booked where it was set
// down, and the moved one where the person left it, but for a finish, which
// books it at its drop as it does any bin its order still has (today's).
func TestHandMove_AnEndedOrdersOtherBinIsBooked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ends func(r *endingRig)
		at   string
	}{
		{"cancelled", func(r *endingRig) { r.cancel(r.order) }, "END-SRC"},
		{"failed", func(r *endingRig) { r.fail() }, "END-SRC"},
		{"finished", func(r *endingRig) { r.finishes(r.order) }, "END-LINE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			r.parks()
			two := r.takesASecond("END-OTHER")
			r.hand = "AMR-HAND"
			r.lifts("END-STG")
			r.putsDown("END-SRC")
			r.block("drop2", "END-OTHER", "JackUnload")
			tc.ends(r)
			r.eng.sweepStrandedBins()
			if at, other := binNodeName(t, r.db, r.bin), binNodeName(t, r.db, two); at != tc.at || other != "END-OTHER" {
				t.Errorf("the moved bin is at %q and the other at %q, want %q and END-OTHER", at, other, tc.at)
			}
		})
	}
}

// TestHandMove_AWaitingOrderLooksAgain: an order that only waits for the bin has
// no claim on it, so the move gives up its hold, as any placement of an
// unclaimed bin does, and it waits on at its source; a bin left lost stays held.
// Once another bin stands there, an order that names the moved bin ends, its
// work gone, and one that names none takes the bin it finds.
func TestHandMove_AWaitingOrderLooksAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		named bool
		down  string
		at    string
		held  bool
		ends  protocol.Status
	}{
		{"naming the bin, moved to another spot", true, "END-OTHER", "END-OTHER", false, protocol.StatusSkipped},
		{"naming no bin, moved to another spot", false, "END-OTHER", "END-OTHER", false, protocol.StatusDispatched},
		{"naming the bin, left lost", true, "", "_TRANSIT", true, protocol.StatusSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			r.setsDown("END-LINE")
			r.finishes(r.order)
			bin, err := r.db.GetBin(r.bin)
			testutil.MustNoErr(t, err, "the bin")
			// Queued only once the bin is down, so no pass of the engine's own
			// takes the bin first.
			waiting := testdb.CreateOrder(t, r.db, func(o *orders.Order) {
				o.EdgeUUID, o.StationUID, o.Status, o.OrderType = "waiting", "edge.end", protocol.StatusStaged, protocol.OrderTypeMove
				o.SourceNode, o.DeliveryNode, o.PayloadCode = "END-LINE", "END-SPOT", bin.PayloadCode
				if tc.named {
					o.NamedBinID = &r.bin
				}
			})
			testdb.ReserveBin(t, r.db, waiting.ID, r.bin)
			r.lifts("END-LINE")
			r.putsDown(tc.down)
			r.is("set down", tc.at, false)
			if bin, err = r.db.GetBin(r.bin); err != nil || bin.HasPendingReservation != tc.held {
				t.Errorf("a waiting order holds the bin: %v (%v), want %v", bin.HasPendingReservation, err, tc.held)
			}
			testdb.SeedOrderStatus(t, r.db, waiting.ID, string(protocol.StatusQueued), "waiting")
			reads := func(when string, want protocol.Status) {
				t.Helper()
				r.eng.fulfillment.RunOnce()
				o, err := r.db.GetOrder(waiting.ID)
				testutil.MustNoErr(t, err, "the waiting order")
				if o.Status != want {
					t.Errorf("%s: the waiting order reads %q (%s), want %q", when, o.Status, o.ErrorDetail, want)
				}
				r.is(when, tc.at, false)
			}
			reads("its spot empty", protocol.StatusQueued)
			line, err := r.db.GetNodeByName("END-LINE")
			testutil.MustNoErr(t, err, "the spot")
			testdb.CreateBinAtNode(t, r.db, bin.PayloadCode, line.ID, "END-NEXT")
			reads("another bin on its spot", tc.ends)
		})
	}
}

// TestHandMove_ReadsTheDatabaseOnlyAtADeckChange counts the statements of a poll
// (store.OpenCounting) with a person at a robot's controls: none while no deck
// changes, two at a lift (the spot and what stands on it), and the lift and the
// placement in the books at a set-down. Pinned exactly, so a new read is a
// decision.
func TestHandMove_ReadsTheDatabaseOnlyAtADeckChange(t *testing.T) {
	t.Parallel()
	db, cfgDB := testdb.OpenWithConfig(t)
	sd := testdb.SetupStandardData(t, db)
	from, to := &nodes.Node{Name: "HC-FROM", Enabled: true}, &nodes.Node{Name: "HC-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "the spot lifted from")
	testutil.MustNoErr(t, db.CreateNode(to), "the spot set down on")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, from.ID, "HC-BIN")
	cdb, counter, err := store.OpenCounting(cfgDB)
	testutil.MustNoErr(t, err, "counting db")
	t.Cleanup(func() { cdb.Close() })
	eng := newUnstartedEngine(t, cdb, simulator.New())
	const hand = "AMR-COUNT"
	for _, tc := range []struct {
		name string
		s    fleet.RobotStatus
		want int64
	}{
		{"the first reading", deckAt(hand, "HC-FROM", 4, 5, false, true), 0},
		{"under the bin", deckAt(hand, "HC-FROM", 4, 5, false, true), 0},
		{"the lift", deckAt(hand, "HC-FROM", 4, 5, true, true), 2},
		{"driving", deckAt(hand, "", 6, 7, true, true), 0},
		{"the set-down", deckAt(hand, "HC-TO", 8, 9, false, true), 26},
		{"driving off empty", deckAt(hand, "", 9, 9, false, true), 0},
		{"the fleet's lift", deckAt(hand, "HC-TO", 8, 9, false, false), 0},
		{"the fleet's lift, up", deckAt(hand, "HC-TO", 8, 9, true, false), 0},
		{"the fleet's set-down", deckAt(hand, "HC-FROM", 4, 5, false, false), 0},
	} {
		cacheRobot(eng, tc.s)
		counter.Reset()
		eng.followHandMoves()
		if got := counter.Count(); got != tc.want {
			t.Errorf("%s: %d statements, want %d\n%s", tc.name, got, tc.want, testutil.StatementBreakdown(counter.Statements()))
		}
	}
}

// handLifts is a person lifting the bin off its window with a robot.
func (r *tripRig) handLifts(t *testing.T) {
	t.Helper()
	win := r.read(t).NodeName
	for _, up := range []bool{false, true} {
		cacheRobot(r.eng, deckAt("AMR-HAND", win, 4, 5, up, true))
		r.eng.followHandMoves()
	}
}

// handPutsDown is that person setting it down at a point, "" for none.
func (r *tripRig) handPutsDown(at string) {
	cacheRobot(r.eng, deckAt("AMR-HAND", "", 6, 7, true, true))
	r.eng.followHandMoves()
	cacheRobot(r.eng, deckAt("AMR-HAND", at, 8, 9, false, true))
	r.eng.followHandMoves()
}

// elsewhere is a free spot that is no loader's window.
func (r *tripRig) elsewhere(t *testing.T) string {
	t.Helper()
	testutil.MustNoErr(t, r.db.CreateNode(&nodes.Node{Name: "SO-ELSEWHERE", Enabled: true}), "a spot elsewhere")
	return "SO-ELSEWHERE"
}

// TestHandMove_EndsTheWaitingWindowTrip: a bin a person moves off a loader's
// window needs its trip out no longer: the trip that waits ends with the
// set-down, wherever the bin came down, its station is told and no robot goes to
// the window. A trip a robot has is left alone, as every order that holds the
// bin is.
// MUTATION: have handSetDown give the set-down no EndTrips.
func TestHandMove_EndsTheWaitingWindowTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		robot   bool
		down    string
		at      string
		claimed bool
		status  protocol.Status
	}{
		{"the bin on a free spot", false, "SO-ELSEWHERE", "SO-ELSEWHERE", false, protocol.StatusSkipped},
		{"the bin left lost", false, "", "_TRANSIT", false, protocol.StatusSkipped},
		{"a trip a robot has", true, "SO-ELSEWHERE", "SO-ELSEWHERE", true, protocol.StatusDispatched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newTripRig(t, false)
			r.elsewhere(t)
			trip, err := r.load(t, r.part, 10)
			o := r.oneTrip(t, "the LOAD", trip, err)
			if tc.robot {
				r.goes(t, "the pass")
			}
			sent := r.eng.fleet.(*simulator.SimulatorBackend).OrderCount()
			skipped := 0
			eventbus.SubscribeTyped(r.eng.Events, func(evt eventbus.TypedEvent[EventType, OrderSkippedEvent]) {
				skipped++
			}, EventOrderSkipped)

			r.handLifts(t)
			r.handPutsDown(tc.down)
			o, err = r.db.GetOrder(o.ID)
			testutil.MustNoErr(t, err, "the trip")
			b := r.read(t)
			if b.NodeName != tc.at || (b.ClaimedBy != nil) != tc.claimed || o.Status != tc.status {
				t.Errorf("set down: the bin is at %q (claimed %v) and its trip reads %q; want %q (claimed %v) and %q",
					b.NodeName, b.ClaimedBy != nil, o.Status, tc.at, tc.claimed, tc.status)
			}
			// The status, in the set-down's commit, and order.skipped after it.
			told := 0
			testutil.MustNoErr(t, r.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE msg_type IN ($1, $2) AND dst_station = 'line-1'
				AND convert_from(payload, 'UTF8') LIKE '%' || $3 || '%' AND convert_from(payload, 'UTF8') LIKE '%skipped%'`, protocol.TypeOrderUpdate, protocol.TypeOrderSkipped, o.EdgeUUID).Scan(&told), "the station's word")
			if ends := tc.status == protocol.StatusSkipped; ends {
				r.ended(t, "set down", o.EdgeUUID)
				if want := "bin SO-BIN was moved by hand off LINE1-IN (AMR-HAND)"; told != 2 || skipped != 1 || o.ErrorDetail != want {
					t.Errorf("the station was told %d time(s), Core %d, and the trip says %q; want its two messages, one and %q", told, skipped, o.ErrorDetail, want)
				}
			} else if told != 0 || skipped != 0 {
				t.Errorf("the station was told %d time(s) that the trip ended, Core %d, want never", told, skipped)
			}
			r.pass()
			if n := r.eng.fleet.(*simulator.SimulatorBackend).OrderCount(); n != sent {
				t.Errorf("a pass after the set-down sent %d robot(s) more, want none", n-sent)
			}
		})
	}
}

// TestHandMove_ASetDownMeetsAPushOrTheHand: the set-down of a bin lifted off a
// window meets a PUSH, which makes the bin's trip or keeps it, or the scanner's
// hand, which gives it a robot, many times and both ways round. Neither errs and
// none is a deadlock's loser: the bin is where the person set it down, and what
// is left of its trip is the robot's or nothing. The bin's row is held by the
// test until both wait, so they do meet.
// MUTATION: lock the bin FOR UPDATE in Moves.HoldTx.
// cost: 6 leaves, each its own database and five meetings of two transactions: only Postgres picks a deadlock's loser.
func TestHandMove_ASetDownMeetsAPushOrTheHand(t *testing.T) {
	t.Parallel()
	const rounds = 5
	for _, tc := range []struct {
		name string
		// loads leaves the bin loaded at its window, meets is what the set-down
		// meets, and robot whether that may leave a robot with the trip.
		loads func(t *testing.T, r *tripRig)
		meets func(t *testing.T, r *tripRig) error
		robot bool
	}{
		{"a PUSH that makes the trip", func(t *testing.T, r *tripRig) {
			r.sendsTo(t, "")
			trip, err := r.load(t, r.part, 10)
			r.noTrip(t, "the LOAD", protocol.NoTripNoOutbound, trip, err)
			r.sendsTo(t, r.out.Name)
		}, func(t *testing.T, r *tripRig) error { _, err := r.push(t); return err }, false},
		{"a PUSH that keeps the trip", func(t *testing.T, r *tripRig) {
			r.holdsWhatItLoads(t)
			trip, err := r.load(t, r.part, 10)
			r.oneTrip(t, "the LOAD", trip, err)
		}, func(t *testing.T, r *tripRig) error { _, err := r.push(t); return err }, false},
		{"the hand", func(t *testing.T, r *tripRig) {
			trip, err := r.load(t, r.part, 10)
			r.oneTrip(t, "the LOAD", trip, err)
		}, func(t *testing.T, r *tripRig) error { r.pass(); return nil }, true},
	} {
		for name, setDownFirst := range map[string]bool{"the set-down first": true, "the set-down second": false} {
			t.Run(tc.name+", "+name, func(t *testing.T) {
				t.Parallel()
				r := newTripRig(t, false)
				at := r.elsewhere(t)
				for round := range rounds {
					tc.loads(t, r)
					r.handLifts(t)
					tx, err := r.db.Begin()
					testutil.MustNoErr(t, err, "begin")
					var id int64
					testutil.MustNoErr(t, tx.QueryRow(`SELECT id FROM bins WHERE id = $1 FOR NO KEY UPDATE`, r.bin).Scan(&id), "hold the bin's row")
					var wg sync.WaitGroup
					var other error
					first := func() { defer wg.Done(); r.handPutsDown(at) }
					second := func() { defer wg.Done(); other = tc.meets(t, r) }
					if !setDownFirst {
						first, second = second, first
					}
					wg.Add(2)
					go first()
					waitForLockWaiters(t, r.db, 1)
					go second()
					waitForLockWaiters(t, r.db, 2)
					testutil.MustNoErr(t, tx.Rollback(), "let them go")
					wg.Wait()

					var gone *dispatch.NotAtSourceError
					if other != nil && !errors.As(other, &gone) {
						t.Fatalf("round %d: the set-down met an error: %v", round, other)
					}
					live, b := r.live(t), r.read(t)
					robots := tc.robot && !setDownFirst
					if b.NodeName != at || (b.ClaimedBy != nil) != robots || (len(live) == 1 && atTheFleet(live[0])) != robots || len(live) > 1 || (len(live) == 1) != robots {
						t.Fatalf("round %d: the bin is at %q (claimed %v) and %s; want it at %q, and a robot with its trip %v",
							round, b.NodeName, b.ClaimedBy != nil, said(live), at, robots)
					}
					r.startOver(t)
					_, err = r.db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, r.bin, r.win)
					testutil.MustNoErr(t, err, "the bin back at its window")
				}
				var deadlocks int
				testutil.MustNoErr(t, r.db.QueryRow(`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&deadlocks), "deadlocks")
				if deadlocks != 0 {
					t.Errorf("the two deadlocked %d time(s)", deadlocks)
				}
			})
		}
	}
}
