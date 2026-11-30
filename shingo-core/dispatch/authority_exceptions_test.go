package dispatch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// authority_exceptions_test.go — every path that sends a robot into a lane goes
// through admission: the bin-move door, redirect, complex dispatch, and the
// manual robot move (closed by being refused a lane at all). These tests key on
// the structure that makes the rule true (where a fleet order can be created
// from, and who asks admission) rather than on a count of call sites, so a new
// path cannot join silently.

// TestFleetCreate_HasExactlyThreeDoors is the load-bearing one.
//
// A robot moves because a fleet order was created. There are three places in
// Core that can create one:
//
//   - handoverToFleet (dispatch/fleet_handover.go), which every order-backed
//     dispatch funnels through — plain, complex, gated. Admission is asked by
//     each of its callers' paths, which is what the rest of this file checks.
//   - apiRobotMoveTo (www/handlers_robots.go), the manual robot move, which has
//     no order and is therefore refused a lane destination outright.
//   - dispatchCleaning (engine/cleaning.go), the air-knife cleaning order,
//     which has no order row either and is refused a lane the same way: a
//     cleaning point that is a Core lane slot is refused when the mission is
//     saved and re-checked on every tick before anything is sent
//     (engine.CleaningPointProblems; pinned by TestSaveCleaningSetup_Refusals).
//
// A FOURTH would be a path with no established relationship to admission at all,
// and it would be invisible in a review of dispatch/ alone — the second door is
// in www/. That is exactly how the manual robot move stayed off the map.
func TestFleetCreate_HasExactlyThreeDoors(t *testing.T) {
	t.Parallel()

	root := repoRootFor(t)
	// The vendor create call, however it is spelled at the call site.
	create := regexp.MustCompile(`\.CreateOrder\(\s*(fleet\.CreateOrderRequest|req)\b`)

	known := map[string]string{
		filepath.Join("shingo-core", "dispatch", "fleet_handover.go"): "the one order-backed door",
		filepath.Join("shingo-core", "www", "handlers_robots.go"):     "the manual robot move; refuses lane destinations statically",
		filepath.Join("shingo-core", "engine", "cleaning.go"):         "the air-knife cleaning order; refuses a lane-slot point at save and every tick",
	}

	var found []string
	for _, dir := range []string{"shingo-core"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			name := info.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			// The simulator and the fleet adapters IMPLEMENT CreateOrder; they do
			// not decide to send a robot.
			if strings.Contains(rel, string(filepath.Separator)+"fleet"+string(filepath.Separator)) {
				return nil
			}
			// The test doubles in testdb answer a create through a mock; no robot moves.
			if strings.Contains(rel, filepath.Join("internal", "testdb")+string(filepath.Separator)) {
				return nil
			}
			body, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			if create.Match(body) {
				found = append(found, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}

	for _, f := range found {
		if _, ok := known[f]; !ok {
			t.Errorf("%s creates a fleet order and is not one of the three known doors.\n"+
				"A new way to send a robot has to say how it answers the lane question: ask admission "+
				"(and have something to park and something to wake it), or refuse a lane destination "+
				"the way the manual robot move does. Add it to the map in admission.go and to this test.", f)
		}
	}
	if len(found) < len(known) {
		t.Errorf("found %d fleet-create door(s) %v, expected at least the %d known ones — if a door "+
			"was removed, remove it from `known` deliberately rather than leaving this test weaker "+
			"than the map it guards", len(found), found, len(known))
	}
}

// TestManualRobotMove_RefusesLaneDestinations pins, in the source, that the door
// reads the lane and refuses before it reaches the fleet: an ordering property in
// one function, which a behavioural test could only reach through the whole www
// handler stack and a database.
func TestManualRobotMove_RefusesLaneDestinations(t *testing.T) {
	t.Parallel()

	body := readRepoFile(t, filepath.Join("shingo-core", "www", "handlers_robots.go"))
	fn := funcBody(t, body, "func (h *Handlers) apiRobotMoveTo(")

	laneAt := strings.Index(fn, "LaneForNode(")
	if laneAt < 0 {
		t.Fatal("apiRobotMoveTo does not resolve the destination's lane. Without it the door sends a " +
			"bare robot into a corridor with no order, no occupancy row and nothing to release it — " +
			"the one lane entry that keeps no record")
	}
	createAt := strings.Index(fn, "CreateOrder(")
	if createAt < 0 {
		t.Fatal("apiRobotMoveTo no longer creates a fleet order; re-derive this test against whatever " +
			"replaced it rather than deleting it")
	}
	if laneAt > createAt {
		t.Error("the lane check runs AFTER the fleet create — the robot is already going")
	}
	if !strings.Contains(fn, "cannot target lane slots") {
		t.Error("the refusal does not say what it is refusing. An operator who is told only \"bad " +
			"request\" retries it; the message has to name the two things that DO work (a bin move, " +
			"or the vendor console)")
	}
}

// TestBinMoveDoor_AsksAdmission pins that the bin-move door's order asks admission
// (capacity is "is there room", not "is someone digging this lane" or "is a robot
// inside it"), and before the hand (DispatchHand): a refusal must leave the bin
// soft, the state the scanner's held-bin path picks the order up in, so the retry
// is the ordinary machinery. The ask is the verdict with no row written
// (AdmitLanesForOrder); the mouth rows are the hand's.
func TestBinMoveDoor_AsksAdmission(t *testing.T) {
	t.Parallel()

	// The door does not dispatch: it births the move and hands it to
	// acquiring (Scanner.AcquireOne), whose held-bin arm asks admission
	// before the hand, so the question is asked of that arm.
	door := funcBody(t, readRepoFile(t, filepath.Join("shingo-core", "engine", "bin_move.go")),
		"func (e *Engine) CreateBinMove(")
	if !strings.Contains(door, "acquireOne(") || strings.Contains(door, "DispatchHand(") {
		t.Fatal("CreateBinMove must hand the move to acquiring (acquireOne) and must not dispatch it itself")
	}
	// The held-bin arm hands through dispatch.HandHeld, whose sequence is the
	// ask and then the hand.
	arm := funcBody(t, readRepoFile(t, filepath.Join("shingo-core", "fulfillment", "scanner.go")),
		"func (s *Scanner) dispatchHeldBin(")
	if !strings.Contains(arm, "dispatch.HandHeld(") {
		t.Fatal("the held-bin arm no longer hands through dispatch.HandHeld; re-derive where it asks admission")
	}
	fn := funcBody(t, readRepoFile(t, filepath.Join("shingo-core", "dispatch", "hand.go")), "func HandHeld(")
	askAt := strings.Index(fn, "AdmitLanesForOrder(")
	if askAt < 0 {
		t.Fatal("the held-bin arm does not ask admission. A core operator's bin move is a robot in a lane " +
			"exactly as much as a compound leg is")
	}
	handAt := strings.Index(fn, "DispatchHand(")
	if handAt < 0 {
		t.Fatal("the held-bin arm no longer dispatches through the hand; re-derive the ordering rule below")
	}
	if askAt > handAt {
		t.Error("admission is asked AFTER the hand, so a refusal would come after the bin was hard-claimed " +
			"— which is not the state the scanner's held-bin retry expects")
	}
}

// TestRedirect_AsksAdmission — a redirect points a live order at a node its
// original admission said nothing about, and it went straight to the fleet.
func TestRedirect_AsksAdmission(t *testing.T) {
	t.Parallel()

	body := readRepoFile(t, filepath.Join("shingo-core", "dispatch", "dispatcher.go"))
	fn := funcBody(t, body, "func (d *Dispatcher) HandleOrderRedirect(")

	askAt := strings.Index(fn, "AcquireLanesForOrder(")
	if askAt < 0 {
		t.Fatal("HandleOrderRedirect does not ask admission for the NEW destination. The order's " +
			"original admission answered a question about a different node")
	}
	sendAt := strings.Index(fn, "dispatchToFleet(")
	if sendAt < 0 {
		t.Fatal("HandleOrderRedirect no longer dispatches; re-derive this test")
	}
	if askAt > sendAt {
		t.Error("the redirect asks admission after it has already dispatched")
	}
}

// TestComplexDispatch_AsksAdmission pins that complex dispatch asks admission, and
// before the fleet create, across the symbols it lives in: the preparation half
// (prepareComplexHand, ending with the lane verdict and the hand it names) and the
// commit half (the hand and the fleet create). A coordinated order never reaches
// the scanner's admit, and the valve guards only a gated lane. The pair path is
// pinned by behaviour (TestPairRule_BothLegsSourceDispatchInOnePass,
// TestPairRule_BlockedEvacParksThePairHoldingNothing,
// TestPairRule_PressIndexBothOrNeitherInEitherCreationOrder).
func TestComplexDispatch_AsksAdmission(t *testing.T) {
	t.Parallel()

	body := readRepoFile(t, filepath.Join("shingo-core", "dispatch", "complex_dispatch.go"))

	// The solo order and each leg of a pair prepare through prepareComplexHand,
	// each of whose runs (prepareComplexHandWith) asks the verdict.
	prep := funcBody(t, body, "func (d *Dispatcher) prepareComplexHand(")
	run := funcBody(t, body, "func (d *Dispatcher) prepareComplexHandWith(")
	if !strings.Contains(prep, "prepareComplexHandWith(") || !strings.Contains(run, "admitComplexLanesVerdict(") {
		t.Fatal("prepareComplexHand does not ask admission before building the order's hand. The " +
			"gated valve does not cover this: it only stands in front of a gated lane, and neither " +
			"plant has one")
	}
	pair := funcBody(t, readRepoFile(t, filepath.Join("shingo-core", "dispatch", "complex_pair.go")),
		"func (d *Dispatcher) dispatchPairInOnePass(")
	if !strings.Contains(pair, "prepareComplexHand(") {
		t.Fatal("the pair no longer prepares its legs through prepareComplexHand; re-derive this test")
	}

	// Solo path: the hand's preparation (which asks), then the fleet create.
	solo := funcBody(t, body, "func (d *Dispatcher) DispatchPreparedComplex(")
	askAt := strings.Index(solo, "prepareComplexHand(")
	if askAt < 0 {
		t.Fatal("DispatchPreparedComplex no longer prepares the solo order's hand; re-derive this test")
	}
	sendAt := strings.Index(solo, "dispatchComplexToFleet(")
	if sendAt < 0 {
		t.Fatal("DispatchPreparedComplex no longer dispatches; re-derive this test")
	}
	if askAt > sendAt {
		t.Error("the complex tail asks admission after the fleet create")
	}
}

// ── helpers ──────────────────────────────────────────────────────────────────

func repoRootFor(t *testing.T) string {
	t.Helper()
	// This package is <root>/shingo-core/dispatch.
	wd, err := os.Getwd()
	testutil.MustNoErr(t, err, "getwd")
	return filepath.Dir(filepath.Dir(wd))
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRootFor(t), rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// funcBody returns the text from a function's signature to the next top-level
// closing brace. Crude, and sufficient: every function it is used on is
// brace-balanced Go that gofmt has already indented, so a line that is exactly
// "}" ends it.
func funcBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	if start < 0 {
		t.Fatalf("could not find %q — it was renamed or removed; re-derive this test against what "+
			"replaced it rather than deleting the guard", signature)
	}
	rest := src[start:]
	if end := strings.Index(rest, "\n}\n"); end >= 0 {
		return rest[:end]
	}
	return rest
}
