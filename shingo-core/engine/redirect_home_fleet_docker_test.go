//go:build docker

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingocore/dispatch"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
)

// redirect_home_fleet_docker_test.go — the redirect home
// (dispatch.Dispatcher.RedirectHome) against the simulator: a census case
// driven to a station wait, the act run there on a fleet the test scripts
// (refusing the send, taking it unheard, never answering), and the drive taken
// on to the order's end on the same rig. What the sim cannot show:
//   - whether RDS takes a rest that starts with a drive to another node and a
//     lift (the sim's ReleaseOrder takes any segment);
//   - which robot RDS runs an added segment on, and what a robot does in the
//     seconds after a cancel frees it: here the test reports the robot.

// redirectFleet is the simulator with its appends scripted: release, when set,
// answers ReleaseOrder in the simulator's place, and heldErr, when set,
// answers HeldBlocks. sends counts the appends Core asked for.
type redirectFleet struct {
	*simulator.SimulatorBackend
	mu      sync.Mutex
	release func(vid string, blocks []fleet.OrderBlock, complete bool) error
	heldErr error
	sends   int
}

func (f *redirectFleet) ReleaseOrder(vid string, blocks []fleet.OrderBlock, complete bool) error {
	f.mu.Lock()
	script := f.release
	f.sends++
	f.mu.Unlock()
	if script != nil {
		return script(vid, blocks, complete)
	}
	return f.SimulatorBackend.ReleaseOrder(vid, blocks, complete)
}

func (f *redirectFleet) HeldBlocks(vid string) ([]fleet.HeldBlock, error) {
	f.mu.Lock()
	err := f.heldErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.SimulatorBackend.HeldBlocks(vid)
}

// script sets the fleet's answers; nil, nil is the simulator's own.
func (f *redirectFleet) script(release func(string, []fleet.OrderBlock, bool) error, heldErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.release, f.heldErr = release, heldErr
}

func (f *redirectFleet) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sends
}

// fleetRefusal is the fleet's own no to a segment (a fleet.VendorError).
type fleetRefusal struct{}

func (fleetRefusal) Error() string      { return "sim: the fleet refused the segment" }
func (fleetRefusal) VendorCode() int    { return 0 }
func (fleetRefusal) VendorText() string { return "refused" }

// errUnanswered is a call the fleet never answers.
var errUnanswered = fmt.Errorf("sim: no answer: %w", context.DeadlineExceeded)

var redirectCause = dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "fleet check"}

// The three shapes the fleet checks drive, each at its station wait.
const (
	// setDownHere set its bin down on IN-STG and waits there.
	setDownHere   = "two_robot/consume/steady/A"
	setDownHereAt = "03 waiting at IN-STG for the station"
	// setDownAway set its bin down on IN-STG and waits at LINE: its rest
	// starts with a drive back to IN-STG and a lift.
	setDownAway   = "single_robot/consume/steady/A"
	setDownAwayAt = "03 waiting at LINE for the station"
	// carriedIn waits at IN-STG with its bin on the robot.
	carriedIn   = "tool_change/consume/add, held at staging"
	carriedInAt = "02 waiting at IN-STG for the station"
)

// redirectRun drives census case name on a database of its own (censusDB) and
// an engine over f to the cut named cut (numbered as the census numbers it),
// and runs at there.
func redirectRun(t *testing.T, f *redirectFleet, name, cut string, at func(cr *censusRun) bool) *censusRun {
	t.Helper()
	var c comingvectors.Case
	for _, x := range censusCases(t) {
		if x.Name == name {
			c = x
		}
	}
	if c.Name == "" {
		t.Fatalf("fixture drift: no census case %q", name)
	}
	var cutAt int
	if _, err := fmt.Sscanf(cut, "%d", &cutAt); err != nil {
		t.Fatalf("fixture: cut %q has no number", cut)
	}
	db := censusDB(t, c)
	cr := newCensusRun(t, newPinRig(t, db, f.SimulatorBackend, newTestEngine(t, db, f)), c, cutAt-1)
	cr.at = func(got string) bool {
		if got != cut {
			t.Fatalf("fixture drift: the drive's cut %d is %q, want %q", cutAt, got, cut)
		}
		return at(cr)
	}
	cr.drive()
	return cr
}

// redirectAt runs the act at the cut and sets the row's prefix as the
// census's.
func (cr *censusRun) redirectAt() (dispatch.RedirectVerdict, string) {
	o, err := cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(cr.t, err, "read the order")
	v, why := cr.eng.Dispatcher().RedirectHome(o.ID, redirectCause)
	o, err = cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(cr.t, err, "read the order")
	cr.redirected = "redirect " + string(v) + ", " + censusRowsMatch(o)
	return v, why
}

// editRedirect rewrites the order's redirect mark, as time or a crash leaves it.
func (cr *censusRun) editRedirect(edit func(m *plan.RedirectHold)) {
	t := cr.t
	o, err := cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(t, err, "read the order")
	var steps []plan.Step
	testutil.MustNoErr(t, json.Unmarshal([]byte(o.StepsJSON), &steps), "decode the plan")
	n := 0
	for i := range steps {
		if steps[i].Redirect != nil {
			edit(steps[i].Redirect)
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the plan carries %d redirect marks, want 1", n)
	}
	raw, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "encode the plan")
	testutil.MustNoErr(t, testdb.SeedPlan(cr.db, o.ID, string(raw)), "write the mark")
}

// floor runs the 60 s floor the given number of times.
func (cr *censusRun) floor(times int) {
	for range times {
		cr.eng.Dispatcher().SweepLaneWaiters()
		cr.sync()
	}
}

// appended is the blocks the order's fleet order holds past the first from,
// as "<task>@<location>".
func (cr *censusRun) appended(from int) []string {
	var out []string
	for _, b := range cr.sim.BlocksForOrder(cr.order("order").vid)[from:] {
		out = append(out, b.BinTask+"@"+b.Location)
	}
	return out
}

// TestRedirectHomeFleet_TheSameRobotTakesItsBinsHome: at a station wait the
// rest is added to the fleet order the robot already runs, so the robot that
// stands there takes the bins home: no second fleet order, no other robot, and
// the order ends confirmed with its bins home, as the census's redirect drive
// of the same case ends.
// Set down at the wait, the rest lifts it there; set down short elsewhere, it
// starts with the drive back and a lift (the sim takes any segment, so RDS's
// answer to that rest is the owner's check on a line); waiting loaded, it is
// one drop at home.
func TestRedirectHomeFleet_TheSameRobotTakesItsBinsHome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cut string
		rest      []string
		ends      string
	}{
		{setDownHere, setDownHereAt, []string{"JackLoad@IN-STG", "JackUnload@IN-S1"},
			"redirect sent, rows match its steps | confirmed (asked: not lifted; FRESH set down short) | FRESH@IN-S1 | no other order"},
		{setDownAway, setDownAwayAt, []string{"JackLoad@IN-STG", "JackUnload@IN-S1"},
			"redirect sent, rows match its steps | confirmed (asked: not lifted; FRESH set down short, OLD not lifted) | FRESH@IN-S1 OLD@LINE | no other order"},
		{carriedIn, carriedInAt, []string{"JackUnload@IN-S1"},
			"redirect sent, rows match its steps | confirmed (asked: carried; FRESH carried) | FRESH@IN-S1 | no other order"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &redirectFleet{SimulatorBackend: simulator.New()}
			var vid string
			cr := redirectRun(t, f, tc.name, tc.cut, func(cr *censusRun) bool {
				vid = cr.order("order").vid
				before := len(cr.sim.BlocksForOrder(vid))
				if v, why := cr.redirectAt(); v != dispatch.RedirectSent {
					t.Fatalf("RedirectHome = %s (%s), want sent", v, why)
				}
				cr.sync()
				if got := cr.appended(before); strings.Join(got, " ") != strings.Join(tc.rest, " ") {
					t.Errorf("the fleet order gained %v, want the rest home %v", got, tc.rest)
				}
				return false
			})
			if cr.row != tc.ends {
				t.Errorf("the order ends\n  %s\nwant\n  %s", cr.row, tc.ends)
			}
			for _, l := range cr.lines {
				if strings.Contains(l, "vendor order replaced") {
					t.Errorf("the redirect replaced the fleet order: %s", l)
				}
			}
			if robot, err := cr.sim.OrderVehicle(vid); err != nil || robot != censusRobot {
				t.Errorf("the fleet order ran on %q (%v), want the robot at the wait %s", robot, err, censusRobot)
			}
			o, err := cr.db.GetOrderByUUID(cr.uuid)
			testutil.MustNoErr(t, err, "read the order")
			if o.VendorOrderID != vid || o.RobotID != censusRobot {
				t.Errorf("the order ends on fleet order %s robot %q, want %s on %s", o.VendorOrderID, o.RobotID, vid, censusRobot)
			}
		})
	}
}

// TestRedirectHomeFleet_ReleaseAndRedirectInOneSecondOneWins: the station's
// RELEASE and the redirect arrive at the wait together, the second while the
// first is inside its fleet call. Both take the wait's claim, so the second is
// turned away and exactly one rest reaches the fleet order, the first's: the
// line's (the order ends delivered at LINE) or home's (confirmed at IN-S1).
func TestRedirectHomeFleet_ReleaseAndRedirectInOneSecondOneWins(t *testing.T) {
	t.Parallel()
	for _, redirectFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("redirect first %v", redirectFirst), func(t *testing.T) {
			t.Parallel()
			f := &redirectFleet{SimulatorBackend: simulator.New()}
			var v dispatch.RedirectVerdict
			cr := redirectRun(t, f, setDownHere, setDownHereAt, func(cr *censusRun) bool {
				o, err := cr.db.GetOrderByUUID(cr.uuid)
				testutil.MustNoErr(t, err, "read the order")
				before := len(cr.sim.BlocksForOrder(cr.order("order").vid))
				d := cr.eng.Dispatcher()
				first := func() { d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{OrderUUID: cr.uuid}) }
				second := func() { v, _ = d.RedirectHome(o.ID, redirectCause) }
				if redirectFirst {
					first, second = second, first
				}
				// The first fleet call waits for the second door to answer.
				inside, answered := make(chan struct{}), make(chan struct{})
				var entered atomic.Bool
				f.script(func(vid string, blocks []fleet.OrderBlock, complete bool) error {
					if entered.CompareAndSwap(false, true) {
						close(inside)
						select {
						case <-answered:
						case <-time.After(5 * time.Second):
						}
					}
					return f.SimulatorBackend.ReleaseOrder(vid, blocks, complete)
				}, nil)
				var wg sync.WaitGroup
				wg.Go(first)
				select {
				case <-inside:
				case <-time.After(10 * time.Second):
					t.Fatal("the first door never reached the fleet")
				}
				second()
				close(answered)
				wg.Wait()
				f.script(nil, nil)
				cr.sync()
				want := []string{"JackLoad@IN-STG", "JackUnload@LINE"}
				if redirectFirst {
					want[1] = "JackUnload@IN-S1"
				}
				if got := cr.appended(before); strings.Join(got, " ") != strings.Join(want, " ") {
					t.Errorf("redirect %s: the fleet order gained %v, want one rest %v", v, got, want)
				}
				cr.redirected = "redirect " + string(v)
				return false
			})
			want := "redirect refused | delivered (asked: not lifted; FRESH set down short) | FRESH@LINE | no other order"
			if redirectFirst {
				want = "redirect sent | confirmed (asked: not lifted; FRESH set down short) | FRESH@IN-S1 | no other order"
			}
			if cr.row != want {
				t.Errorf("the order ends %q, want %q", cr.row, want)
			}
		})
	}
}

// TestRedirectHomeFleet_ARestartBetweenTheSaveAndTheSendSendsItOnce: Core
// stops with the rest saved and the send not known to have landed, and a new
// Core starts on the same database and fleet. Its boot and two floor passes
// send a rest that never left once, and a rest the fleet took unheard not
// again: the fleet's read says it landed.
func TestRedirectHomeFleet_ARestartBetweenTheSaveAndTheSendSendsItOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		release func(f *redirectFleet) func(string, []fleet.OrderBlock, bool) error
		sends   int // the new Core's asks of the fleet
	}{
		{"the send never left", func(*redirectFleet) func(string, []fleet.OrderBlock, bool) error {
			return func(string, []fleet.OrderBlock, bool) error {
				return fleet.NotSent(errors.New("sim: Core stopped before the send"))
			}
		}, 1},
		{"the fleet took it unheard", func(f *redirectFleet) func(string, []fleet.OrderBlock, bool) error {
			return func(vid string, blocks []fleet.OrderBlock, complete bool) error {
				testutil.MustNoErr(t, f.SimulatorBackend.ReleaseOrder(vid, blocks, complete), "the fleet takes it")
				return errUnanswered
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &redirectFleet{SimulatorBackend: simulator.New()}
			cr := redirectRun(t, f, setDownHere, setDownHereAt, func(cr *censusRun) bool {
				before := len(cr.sim.BlocksForOrder(cr.order("order").vid))
				f.script(tc.release(f), errUnanswered)
				if v, why := cr.redirectAt(); v != dispatch.RedirectHeld {
					t.Fatalf("RedirectHome = %s (%s), want held", v, why)
				}
				cr.editRedirect(func(m *plan.RedirectHold) { m.AskedAt = time.Time{} })
				f.script(nil, nil)
				asked := f.asked()
				cr.eng.Stop()
				cr.eng = newTestEngine(t, cr.db, f)
				cr.floor(2)
				if got := f.asked() - asked; got != tc.sends {
					t.Errorf("the new Core asked the fleet %d times, want %d", got, tc.sends)
				}
				if got := cr.appended(before); strings.Join(got, " ") != "JackLoad@IN-STG JackUnload@IN-S1" {
					t.Errorf("the fleet order gained %v, want the rest home once", got)
				}
				return false
			})
			if want := "redirect held, rows match its steps | confirmed (asked: not lifted; FRESH set down short) | FRESH@IN-S1 | no other order"; cr.row != want {
				t.Errorf("the order ends %q, want %q", cr.row, want)
			}
		})
	}
}

// TestRedirectHomeFleet_ARefusedSendIsSentAgain: the fleet refuses the rest;
// the order is held at its wait, the floor does not ask again inside the
// resend interval, and once past it sends the rest again, which the fleet
// takes: the order ends confirmed at home.
func TestRedirectHomeFleet_ARefusedSendIsSentAgain(t *testing.T) {
	t.Parallel()
	f := &redirectFleet{SimulatorBackend: simulator.New()}
	cr := redirectRun(t, f, setDownHere, setDownHereAt, func(cr *censusRun) bool {
		before := len(cr.sim.BlocksForOrder(cr.order("order").vid))
		f.script(func(string, []fleet.OrderBlock, bool) error { return fleetRefusal{} }, nil)
		if v, why := cr.redirectAt(); v != dispatch.RedirectHeld {
			t.Fatalf("RedirectHome = %s (%s), want held", v, why)
		}
		f.script(nil, nil)
		asked := f.asked()
		cr.floor(1)
		if f.asked() != asked {
			t.Error("the floor sent the rest again inside the resend interval")
		}
		cr.editRedirect(func(m *plan.RedirectHold) { m.AskedAt = m.AskedAt.Add(-71 * time.Second) })
		cr.floor(2)
		if got := f.asked() - asked; got != 1 {
			t.Errorf("past the resend interval the floor asked %d times, want once", got)
		}
		if got := cr.appended(before); strings.Join(got, " ") != "JackLoad@IN-STG JackUnload@IN-S1" {
			t.Errorf("the fleet order gained %v, want the rest home once", got)
		}
		return false
	})
	if want := "redirect held, rows match its steps | confirmed (asked: not lifted; FRESH set down short) | FRESH@IN-S1 | no other order"; cr.row != want {
		t.Errorf("the order ends %q, want %q", cr.row, want)
	}
}

// TestRedirectHomeFleet_ASendNeverAnsweredIsCancelledAndRecovered: the fleet
// answers neither the send nor the read of what it holds. The order stays
// held to five minutes from the act, then the floor cancels it as Core giving
// up, and the recovery takes the bin as the census checks a station's cancel
// at that wait (censusRun.cancelled). The robot the cancel frees then runs the
// recovery; what it does in between, a real fleet decides, and the sim cannot
// show.
func TestRedirectHomeFleet_ASendNeverAnsweredIsCancelledAndRecovered(t *testing.T) {
	t.Parallel()
	f := &redirectFleet{SimulatorBackend: simulator.New()}
	cr := redirectRun(t, f, setDownAway, setDownAwayAt, func(cr *censusRun) bool {
		f.script(func(string, []fleet.OrderBlock, bool) error { return errUnanswered }, errUnanswered)
		if v, why := cr.redirectAt(); v != dispatch.RedirectHeld {
			t.Fatalf("RedirectHome = %s (%s), want held", v, why)
		}
		cr.editRedirect(func(m *plan.RedirectHold) {
			m.At, m.AskedAt = m.At.Add(-4*time.Minute), m.AskedAt.Add(-4*time.Minute)
		})
		cr.floor(1)
		if o := testdb.RequireOrder(t, cr.db, cr.uuid); o.Status != protocol.StatusStaged {
			t.Fatalf("four minutes from the act the order is %s, want staged, held", o.Status)
		}
		cr.editRedirect(func(m *plan.RedirectHold) { m.At = m.At.Add(-time.Minute) })
		cr.floor(1)
		if o := testdb.RequireOrder(t, cr.db, cr.uuid); o.Status != protocol.StatusCancelled {
			t.Fatalf("five minutes from the act the order is %s, want cancelled", o.Status)
		}
		f.script(nil, nil)
		cr.afterStop()
		return true
	})
	o := testdb.RequireOrder(t, cr.db, cr.uuid)
	h, err := cr.db.LatestOrderHistoryForStatus(o.ID, protocol.StatusCancelled)
	testutil.MustNoErr(t, err, "the cancel's history")
	if fmt.Sprint(h.Code) != string(protocol.TermAbandoned) {
		t.Errorf("cancelled with code %v, want %s: Core gave up", h.Code, protocol.TermAbandoned)
	}
	if want := "redirect held, rows match its steps | cancelled (asked: not lifted; FRESH set down short, OLD not lifted) | " +
		"FRESH@IN-STG[move] OLD@LINE | move IN-STG->IN-S1 dispatched recovers it"; cr.row != want {
		t.Errorf("the order ends\n  %s\nwant\n  %s", cr.row, want)
	}
	if bad, _ := cr.cancelled(); len(bad) > 0 {
		t.Errorf("not as a station's cancel at that wait leaves its bins:\n  %s", strings.Join(bad, "\n  "))
	}

	all, err := cr.db.ListOrders("", 50)
	testutil.MustNoErr(t, err, "list orders")
	var recovery int64
	for _, x := range all {
		if x.RecoversOrderID != nil && *x.RecoversOrderID == o.ID {
			recovery = x.ID
		}
	}
	if recovery == 0 {
		t.Fatal("no recovery order takes the bin")
	}
	cr.track("recovery", recovery)
	po := cr.order("recovery")
	cr.robot.Busy, cr.robot.Available = true, false
	cr.sim.DriveStateWithRobot(po.vid, "RUNNING", censusRobot)
	for po.done < po.sent {
		cr.finish("recovery")
	}
	cr.sim.DriveStateWithRobot(po.vid, "FINISHED", censusRobot)
	cr.sync()
	if got := cr.record(); !strings.Contains(got, "FRESH@IN-S1 ") || !strings.Contains(got, "recovers it on "+censusRobot) {
		t.Errorf("after the freed robot ran the recovery: %s; want FRESH@IN-S1, recovered on %s", got, censusRobot)
	}
}
