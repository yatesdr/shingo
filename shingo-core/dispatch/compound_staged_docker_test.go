//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// compound_staged_docker_test.go — a staged parent owns its own digs, so a dig leg
// failing is a fact about the demand's own excavation, not about the demand.
// Neither Park (`{staged → queued}` is refused by the state machine) nor Cancel
// (the demand's own work did not fail) fits; the disposition is no transition, a
// cause, and the lane kept while it is still owed one. Then the evaluator re-asks
// and either raises a replacement chapter or appends the tail where the robot
// stands.

// failADigLeg ends a leg the way the fleet would — terminal FAILED with a
// non-config detail — and closes the chapter through the real failure entry, so
// the fork is reached by the machinery that reaches it in production.
func failADigLeg(t *testing.T, db *store.DB, d *Dispatcher, parentID int64) {
	t.Helper()
	legID := openLeg(t, db, parentID)
	ok, err := db.TerminalizeOrder(legID, protocol.StatusFailed, "robot fault mid-dig (test)")
	testutil.MustNoErr(t, err, "terminalize the failed leg")
	if !ok {
		t.Fatalf("leg %d was already terminal — the fixture did not produce an open chapter", legID)
	}
	d.HandleChildOrderFailure(parentID, legID)
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parentID), "the disposition fork")
}

// TestStagedParent_LosesADigLeg_ParksAtTheMark pins the disposition in one
// sequence: the dweller digs its own lane, a leg dies, and the parent takes no
// transition, wears the failed-dig cause, keeps the lane it still owes a drop to
// and appends nothing; re-asked with the wall still standing, it raises a
// replacement chapter rather than a tail.
//
// MUTATION: delete the staged arm in the fork (Park-then-unlock): the cause
// assertion fires (the row keeps the summon's stale staged-own-dig), and the lane
// assertion with it. Keeping the arm but falling through to unlockLaneForCompound
// fires only the lane assertion.
func TestStagedParent_LosesADigLeg_ParksAtTheMark(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, dweller, _ := stageDwellerBehindAWall(t, db, d, "STG-LEG")

	// The dweller summons its own dig and stands at the mark behind it.
	d.EvaluateLaneReleases(wall.ID)
	if !d.hasOpenDigChapter(dweller.ID) {
		t.Fatal("the dweller did not summon a dig — this test is about that chapter failing")
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller received %d tail append(s) with its chapter open", n)
	}

	failADigLeg(t, db, d, dweller.ID)

	after, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if after.Status != protocol.StatusStaged {
		t.Fatalf("parent is %q, want `staged` — a staged parent's successors are all transitions, "+
			"and its dig failing is congestion, not the demand's own failure (§R.91)", after.Status)
	}
	if !IsGateStaged(after) {
		t.Fatalf("parent left the gate-staged shape as %q — the robot is at the mark and the plan "+
			"is still the plan", after.Status)
	}
	if got := QueueCause(after.QueueCause); got != CauseStagedDigFailed {
		t.Fatalf("parent's cause is %q, want %q — the row must say the dig STOPPED, not (as the "+
			"summon's stale cause would) that it is running", got, CauseStagedDigFailed)
	}
	if after.QueueReason == "" {
		t.Fatal("the parent carries a cause and no sentence — the board renders the sentence")
	}
	if !d.laneLock.IsLocked(wall.ID) {
		t.Fatal("the lane lock dropped when the chapter failed — the parent still owes this lane a " +
			"drop (§R.105 item 7: the lock survives chapter close into the append), and releasing it " +
			"readmits traffic into the corridor the robot is standing in")
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller received %d tail append(s) after its dig failed — the robot is parked "+
			"at the mark pending the re-ask, not released into a lane nothing is digging", n)
	}

	// ── THE RE-ASK. The wall never moved, so the honest answer is another dig,
	// not a tail. The failed chapter's legs are terminal, so the open-chapter
	// skip does not hold the dweller back and the episode gate is clear (its
	// non-terminal-child test finds the dead chapter terminal).
	d.EvaluateLaneReleases(wall.ID)
	if !d.hasOpenDigChapter(dweller.ID) {
		t.Fatal("the lane was re-asked with the wall still standing and raised no replacement " +
			"chapter — a parked staged parent with no re-ask is the wedge this cause exists to name")
	}
	fresh, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload after the re-ask")
	if got := QueueCause(fresh.QueueCause); got != CauseStagedOwnDig {
		t.Fatalf("parent's cause is %q after the re-summon, want %q — the wait flipped back to "+
			"\"my dig is running\" the moment a new chapter opened", got, CauseStagedOwnDig)
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller received %d tail append(s) while its replacement chapter runs", n)
	}
}

// TestStagedParent_StaleChapter_WatchdogSeesIt pins that a staged parent with an
// open leg is inside the stalled-chapter population, and a live mission on the leg
// makes it wait visibly rather than dissolve.
//
// MUTATION: narrow the SQL to `p.status = 'reshuffling'`: the sweep returns all
// zeroes and the "one waiting" assertion fires.
func TestStagedParent_StaleChapter_WatchdogSeesIt(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, dweller, _ := stageDwellerBehindAWall(t, db, d, "STG-WATCH")
	d.EvaluateLaneReleases(wall.ID)
	if !d.hasOpenDigChapter(dweller.ID) {
		t.Fatal("the dweller did not summon a dig")
	}

	// A live mission on the open leg: the fleet holds it, RUNNING.
	legID := openLeg(t, db, dweller.ID)
	testutil.MustNoErr(t, db.UpdateOrderVendor(legID, "sg-stgw-1", "RUNNING", "AMR-07"), "hand the leg to the fleet")
	_, err := db.DB.Exec(`UPDATE orders SET status='in_transit' WHERE id=$1`, legID)
	testutil.MustNoErr(t, err, "the fleet took it")

	// A staged parent whose legs are all terminal is NOT in the population —
	// the widened SQL must not swallow the whole status, only the gate-staged
	// half. Asserted by construction: this fixture has an open leg.
	quiesce(t, db, dweller.ID)
	r := d.SweepStalledChapters()
	if r.Waiting != 1 || r.Dissolved != 0 || r.Residue != 0 {
		t.Fatalf("watchdog returned %+v, want one waiting — a staged parent's chapter is a chapter; "+
			"a live mission on its leg outranks every Core-side clock (R.30)", r)
	}
	after, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if got := QueueCause(after.QueueCause); got != CauseChapterLegInFlight {
		t.Fatalf("parent's cause is %q, want %q — the visible-wait arm must stamp the staged row "+
			"too, or the board renders a parked robot with no reason", got, CauseChapterLegInFlight)
	}
	if after.Status != protocol.StatusStaged {
		t.Fatalf("the watchdog moved the parent to %q — its arms move legs and stamp causes, never "+
			"the parent's status", after.Status)
	}
}

// TestStagedParent_DissolverNotRefused pins that the dissolver accepts a
// gate-staged parent (the IsGateStaged carve-out): reading "not `reshuffling`" as
// "being torn down" would refuse the one shape whose only way out of a stale plan
// is a dissolve, since the evaluator will not touch a parent whose chapter is
// open.
//
// MUTATION: restore `parent.Status != StatusReshuffling` without the carve-out: the
// dissolve becomes a no-op and the assertion fires.
func TestStagedParent_DissolverNotRefused(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, dweller, _ := stageDwellerBehindAWall(t, db, d, "STG-DISS")
	d.EvaluateLaneReleases(wall.ID)
	if !d.hasOpenDigChapter(dweller.ID) {
		t.Fatal("the dweller did not summon a dig")
	}

	testutil.MustNoErr(t, d.dissolveCompound(dweller.ID, "test: the plan went stale"), "the dissolve")

	if n := dissolvedLegCount(t, db, dweller.ID); n == 0 {
		t.Fatal("no leg carries the dissolve marker — the dissolver refused a staged parent, and a " +
			"stale staged chapter has no other way out: the evaluator skips it while its chapter is " +
			"open, so the wedge is permanent")
	}
	after, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if after.Status != protocol.StatusStaged {
		t.Fatalf("the dissolve moved the parent to %q — a dissolve never transitions the parent; "+
			"that is what makes it safe for the staged shape", after.Status)
	}

	// And the dissolved chapter's terminal legs reach the fork, which parks the
	// parent with the failed-dig cause rather than a transition. This is the
	// dissolve-triggered twin of the failure path in the first test.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(dweller.ID), "the disposition fork")
	parked, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload after the fork")
	if got := QueueCause(parked.QueueCause); got != CauseStagedDigFailed {
		t.Fatalf("parent's cause is %q, want %q — a dissolved staged chapter parks exactly like a "+
			"failed one: no transition, a cause, the re-ask", got, CauseStagedDigFailed)
	}
}

// TestStagedParent_OperatorStagedRow_StaysWithAPerson pins the other edge:
// `staged` is also the operator's word for a robot staged at a station wait, a
// person's row that waits on RELEASE. The watchdog's Go-side filter reads
// IsGateStaged, the owner line, so it never acts on a row a person owns.
//
// MUTATION: delete the filter's `continue`: the sweep dissolves a wait a person owes a RELEASE.
func TestStagedParent_OperatorStagedRow_StaysWithAPerson(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// A staged row with NO lane wait — no steps_json, so not gate-staged — and a
	// quiet open child. This is a person's population, not the watchdog's.
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Status = protocol.StatusQueued
	})
	if IsGateStaged(parent) {
		t.Fatal("fixture bug: an order with no steps_json cannot be gate-staged")
	}
	quiesce(t, db, parent.ID)

	if r := d.SweepStalledChapters(); r.Dissolved+r.Waiting+r.Residue != 0 {
		t.Fatalf("watchdog returned %+v on an OPERATOR-staged row — `staged` is two populations and "+
			"this one is a person's (it waits on RELEASE); the watchdog dissolving it takes a "+
			"robot-holding wait from them", r)
	}
	_ = child
}
