//go:build docker

package engine

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// A restarting robot lowers its deck and says so at once; where it stands comes
// 20 to 36 seconds later (stranded_drop.go, fillBlankDrops). These play the
// readings the plants' robots gave.

// restartRig is one cart lifted by order's robot, which this Core has seen
// loaded, and two real spots.
type restartRig struct {
	t     *testing.T
	db    *store.DB
	eng   *Engine
	bin   *bins.Bin
	order *orders.Order
	robot string
}

// newRestartRig leaves the cart with its live order (live), or on the robot
// after its order ended.
func newRestartRig(t *testing.T, robot string, live bool) *restartRig {
	t.Helper()
	db := testdb.Open(t)
	for spot, point := range map[string]string{"SMN_031": "AP231", "SMN_099": "AP299"} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: spot, Enabled: true}), "spot "+spot)
		testdb.SeedScenePoint(t, db, "Area-01", spot, "GeneralLocation", point)
	}
	r := &restartRig{t: t, db: db, eng: newUnstartedEngine(t, db, simulator.New()), robot: robot}
	r.bin, r.order = seedStranded(t, db, robot)
	if live {
		liveOrderCarries(t, db, r.bin, r.order)
	}
	r.reads(loadedDeck(robot))
	if !live {
		r.eng.inferStrandedTransitBin(r.order.ID)
		r.reads(loadedDeck(robot))
	}
	return r
}

// reads is one poll: the robot's reading, then the watch.
func (r *restartRig) reads(s fleet.RobotStatus) {
	cacheRobot(r.eng, s)
	r.eng.watchDecks()
}

// noPlace is the robot back from its restart: deck down, no station, 0, 0.
func (r *restartRig) noPlace() fleet.RobotStatus { return atPoint(r.robot, "", 0, 0) }

// standsAt is the robot with its place: the point it names ("" for none), the
// last station a restart gives back, which is another place, and x and y.
func (r *restartRig) standsAt(point string, x, y float64) fleet.RobotStatus {
	s := atPoint(r.robot, point, x, y)
	s.LastStation = "AP299"
	return s
}

// silentFor ages what this Core last heard of the robot's deck.
func (r *restartRig) silentFor(d time.Duration) {
	r.eng.dropObsMu.Lock()
	defer r.eng.dropObsMu.Unlock()
	r.eng.deckSeenLoaded[r.bin.ID] = r.eng.deckSeenLoaded[r.bin.ID].Add(-d)
}

// ends ends the live order, and its end asks where the cart went.
func (r *restartRig) ends() {
	orderEnds(r.t, r.db, r.bin, r.order)
	r.eng.inferStrandedTransitBin(r.order.ID)
}

// untouched fails if anything was written about the cart while the robot still
// had no place.
func (r *restartRig) untouched(at string) {
	r.t.Helper()
	if got, note := binNodeName(r.t, r.db, r.bin.ID), binNote(r.t, r.db, r.bin.ID); got != at || note != "" {
		r.t.Fatalf("before the robot had a place: the cart is at %q, note %q; want %q and no note", got, note, at)
	}
}

// TestRestart_TheCartIsBookedWhereTheRobotComesBack: a cart a restart set down
// is booked at the place the robot reports once it has one, whether its order
// still runs, ended in the gap, or ended before; and never at last_station, at
// a place the robot drove to since, or over another cart's record.
func TestRestart_TheCartIsBookedWhereTheRobotComesBack(t *testing.T) {
	t.Parallel()
	const spotX, spotY = -7.50, -17.79
	onDeck := func(robot string) string { return bins.CarrierNodePrefix + robot }
	cases := []struct {
		name  string
		live  bool
		steps func(r *restartRig)
		want  string // the node the cart is booked at
		note  string // what its note says, "" for none
	}{
		{"off a minute, back on a spot", false, func(r *restartRig) {
			off := loadedDeck(r.robot)
			off.Connected = false
			r.reads(off)
			r.reads(r.noPlace())
			r.reads(r.noPlace())
			r.untouched(onDeck(r.robot))
			r.reads(r.standsAt("AP231", spotX, spotY))
		}, "SMN_031", ""},
		{"the name one reading after the place", false, func(r *restartRig) {
			r.reads(r.noPlace())
			r.reads(r.standsAt("", spotX, spotY))
			r.reads(r.standsAt("AP231", spotX, spotY))
			r.eng.sweepStrandedBins()
		}, "SMN_031", ""},
		{"in an aisle", false, func(r *restartRig) {
			r.reads(r.noPlace())
			r.reads(r.standsAt("", spotX, spotY))
			r.reads(r.standsAt("AP299", 3.1, 4.2)) // driven on
			r.eng.sweepStrandedBins()
		}, "_TRANSIT", "x=-7.50 y=-17.79"},
		{"lifted again off the first place", false, func(r *restartRig) {
			r.reads(r.noPlace())
			r.reads(loadedDeck(r.robot))
			r.reads(atPoint(r.robot, "AP231", spotX, spotY))
		}, "SMN_031", ""},
		{"lifted again by its order, and set down again", true, func(r *restartRig) {
			r.reads(r.noPlace())
			r.reads(r.standsAt("AP299", 3.1, 4.2))
			r.reads(loadedDeck(r.robot))
			r.reads(atPoint(r.robot, "AP231", spotX, spotY))
			r.ends()
		}, "SMN_031", ""},
		{"its order ends while the robot has no place", true, func(r *restartRig) {
			r.reads(r.noPlace())
			r.ends()
			r.eng.sweepStrandedBins()
			r.untouched("_TRANSIT")
			r.reads(r.standsAt("AP231", spotX, spotY))
			r.reads(r.standsAt("", 3.1, 4.2)) // driven on, the name gone
			r.eng.sweepStrandedBins()
		}, "SMN_031", ""},
		{"off for 32 minutes", false, func(r *restartRig) {
			r.silentFor(32 * time.Minute)
			r.reads(r.noPlace())
			r.reads(r.standsAt("AP231", spotX, spotY))
		}, "SMN_031", ""},
		{"off for 32 minutes, back on a spot Core shows full", false, func(r *restartRig) {
			spot, err := r.db.GetNodeByName("SMN_031")
			testutil.MustNoErr(r.t, err, "the spot")
			other := &bins.Bin{BinTypeID: r.bin.BinTypeID, Label: "another cart", NodeID: &spot.ID, Status: "available"}
			testutil.MustNoErr(r.t, r.db.CreateBin(other), "another cart on the spot")
			r.silentFor(32 * time.Minute)
			r.reads(r.noPlace())
			r.reads(r.standsAt("AP231", spotX, spotY))
			if got := binNodeName(r.t, r.db, other.ID); got != "SMN_031" {
				r.t.Errorf("the cart booked on the spot was moved to %q by a set-down nobody watched", got)
			}
		}, "_TRANSIT", "SMN_031"},
		{"off for longer than the window", false, func(r *restartRig) {
			r.silentFor(3 * time.Hour)
			r.reads(r.noPlace())
			r.reads(r.standsAt("AP231", spotX, spotY))
		}, "_TRANSIT", "last read loaded"},
		{"this Core restarted inside the gap", false, func(r *restartRig) {
			r.eng = newUnstartedEngine(r.t, r.db, simulator.New())
			r.reads(r.noPlace())
			r.reads(r.standsAt("AP231", spotX, spotY))
		}, "_TRANSIT", "Core restarted"},
		{"another cart lifted before Core read a place", true, func(r *restartRig) {
			r.reads(r.noPlace())
			r.ends()
			r.reads(loadedDeck(r.robot))
			r.reads(r.standsAt("AP231", spotX, spotY))
			r.eng.sweepStrandedBins()
		}, "_TRANSIT", "no station"},
		{"silent again before Core read a place", true, func(r *restartRig) {
			r.reads(r.noPlace())
			r.ends()
			r.eng.dropObsMu.Lock()
			d := r.eng.dropObs[r.bin.ID]
			d.At, d.Blank = d.At.Add(-time.Hour), d.Blank.Add(-time.Hour)
			r.eng.dropObs[r.bin.ID] = d
			r.eng.dropObsMu.Unlock()
			r.reads(r.standsAt("AP231", spotX, spotY))
			r.eng.sweepStrandedBins()
		}, "_TRANSIT", "no station"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRestartRig(t, "AMR-R"+string(rune('A'+i)), tc.live)
			tc.steps(r)
			note := binNote(t, r.db, r.bin.ID)
			if got := binNodeName(t, r.db, r.bin.ID); got != tc.want {
				t.Errorf("the cart is booked at %q (note %q), want %q", got, note, tc.want)
			}
			if (tc.note == "") != (note == "") || !strings.Contains(note, tc.note) {
				t.Errorf("note %q, want it to say %q", note, tc.note)
			}
		})
	}
}
