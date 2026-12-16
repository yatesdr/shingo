//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/rds"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// settle_docker_test.go: Core's row is settled against what the fleet holds
// (settle.go). The fleet took the segment and Core's record of it was lost
// (a failed write, a call that errored after the fleet took it, a restart):
// the row advances instead of the segment being sent again. A segment the
// fleet holds elsewhere is refused, and a read that does not answer keeps the
// books.

// errTimeout is a fleet call that failed with no answer: nothing says whether
// the fleet took it.
var errTimeout = errors.New("rds POST /addBlocks: context deadline exceeded")

// errFleetRefused is the fleet answering no (fleet.ClearRefusal): it took
// nothing, so a caller gives back what it booked for the segment.
var errFleetRefused = fmt.Errorf("append: %w", &rds.APIError{Code: 60009, Msg: "Cannot find path"})

// settleStation stages a station release fixture: a complex order parked at
// its station wait, its segment [pickup, dropoff] owed.
func settleStation(t *testing.T, uuid string) (*store.DB, *Dispatcher, *testdb.MockTrackingBackend, *orders.Order) {
	t.Helper()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)
	order, _ := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, uuid, "BIN-"+strings.ToUpper(uuid))
	return db, d, backend, order
}

// settleEnvSeq names each release's envelope: RefusalsFor watches by id.
var settleEnvSeq atomic.Int64

func stationRelease(d *Dispatcher, uuid string) []protocol.OrderError {
	env := testEnvelope()
	env.ID = fmt.Sprintf("env-%s-%d", uuid, settleEnvSeq.Add(1))
	return d.RefusalsFor(env, func() {
		d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: uuid})
	})
}

// loseTheWrite puts the row back where it was before a release the fleet took:
// the stand-in for Core's own write failing after the fleet call.
func loseTheWrite(t *testing.T, db *store.DB, id int64, wait int) {
	t.Helper()
	_, err := db.Exec(`UPDATE orders SET wait_index=$2, status='staged' WHERE id=$1`, id, wait)
	testutil.MustNoErr(t, err, "lose Core's write after the fleet took the segment")
}

func settledAudit(t *testing.T, db *store.DB, id int64) bool {
	t.Helper()
	all, err := db.ListEntityAudit("order", id)
	testutil.MustNoErr(t, err, "audit")
	for _, a := range all {
		if a.Action == "release_settled" {
			return true
		}
	}
	return false
}

func wantRow(t *testing.T, db *store.DB, id int64, wait int, status protocol.Status) {
	t.Helper()
	got, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "reload the order")
	if got.WaitIndex != wait || got.Status != status {
		t.Fatalf("the order is %s at wait index %d, want %s at %d", got.Status, got.WaitIndex, status, wait)
	}
}

// TestSettle_AStationReleaseTheFleetTookIsSettledNotResent: the fleet took the
// release and Core's write after it was lost. The operator's next press is not
// sent again (a real fleet refuses the repeat, and the order stranded): the
// fleet holds the segment as sent, so the row advances as on success, with no
// refusal to the station, and the audit says it was settled.
func TestSettle_AStationReleaseTheFleetTookIsSettledNotResent(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-lost")
	if r := stationRelease(d, "uuid-settle-lost"); len(r) != 0 {
		t.Fatalf("the first release was refused: %+v", r)
	}
	loseTheWrite(t, db, order.ID, 0)

	r := stationRelease(d, "uuid-settle-lost")
	if len(r) != 0 {
		t.Fatalf("the press after a lost write was refused: %+v; the fleet holds the segment", r)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1", n)
	}
	wantRow(t, db, order.ID, 1, StatusInTransit)
	if !settledAudit(t, db, order.ID) {
		t.Fatal("no release_settled audit row: a settled release says so")
	}
}

// TestSettle_AStationReleaseWhoseCallErroredAfterTheFleetTookItIsSent: the
// fleet took the blocks and the call then failed (a timeout). One read of what
// the fleet holds says it landed: the row advances and the station is not told
// "the fleet did not take the release" while the robot moves.
func TestSettle_AStationReleaseWhoseCallErroredAfterTheFleetTookItIsSent(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-timeout")
	backend.SetTakeThenFail(errTimeout)

	if r := stationRelease(d, "uuid-settle-timeout"); len(r) != 0 {
		t.Fatalf("a release the fleet took was refused to the station: %+v", r)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1", n)
	}
	wantRow(t, db, order.ID, 1, StatusInTransit)
}

// TestSettle_AnUnansweredStationReleaseSaysOutcomeNotKnown: the call failed and
// the read does not answer either. The station is told the outcome is not
// known, never "nothing went to the robot"; the row stays owed; and the next
// press, with the fleet answering, settles it without a second send.
func TestSettle_AnUnansweredStationReleaseSaysOutcomeNotKnown(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-unknown")
	backend.SetTakeThenFail(errTimeout)
	backend.SetHeldReadError(errors.New("rds GET /orderDetails: connection reset"))

	r := stationRelease(d, "uuid-settle-unknown")
	if len(r) != 1 || !strings.Contains(r[0].Detail, "outcome not known yet") {
		t.Fatalf("the station's reply = %+v, want one saying the outcome is not known yet", r)
	}
	// It names what settles it: the next press, not the robot's report.
	if want := "the fleet did not answer whether it took the release: outcome not known yet. The next press " +
		"asks the fleet what it holds first, so it cannot send the release twice"; r[0].Detail != want {
		t.Errorf("the station's reply = %q, want %q", r[0].Detail, want)
	}
	wantRow(t, db, order.ID, 0, StatusStaged)

	backend.SetTakeThenFail(nil)
	backend.SetHeldReadError(nil)
	if r := stationRelease(d, "uuid-settle-unknown"); len(r) != 0 {
		t.Fatalf("the next press was refused: %+v", r)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1: the next press settles it", n)
	}
	wantRow(t, db, order.ID, 1, StatusInTransit)
}

// TestSettle_ASecondPressAfterAnUnclearAppendWritesNothing: the first press's
// append is unclear (the fleet took it, the call and the read failed), so the
// station hears "outcome not known yet". The operator presses again with
// another count, one that would send the drained cart to the kanban instead.
// The fleet holds the first segment: the second press is settled before it
// writes, so the cart keeps the first press's count, the plan keeps the drop
// the robot is driving to, nothing is sent again and nothing is refused, and
// the station is told the order is in transit.
func TestSettle_ASecondPressAfterAnUnclearAppendWritesNothing(t *testing.T) {
	t.Parallel()
	cell := newMTCell(t, "STSP", protocol.ClaimRoleConsume)
	tellToStations(cell.db)
	cell.keep(cell.kd, 2, nil)
	b := cell.cart(cell.press, cell.kd, "STSP-BIN", nil)
	testutil.MustNoErr(t, cell.db.SetBinManifest(b.ID, `{"items":[]}`, cell.part, 40), "a count on it")
	o := cell.mtLeg("stsp-leg", b)
	_, err := cell.db.Exec(`UPDATE orders SET block_actions='{}'::jsonb WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "an order sent since the block record")
	backend := cell.d.backend.(*testdb.MockTrackingBackend)
	press := func(count int) []protocol.OrderError {
		env := cell.d.syntheticEnvelope("line-1")
		env.ID = fmt.Sprintf("env-stsp-%d", settleEnvSeq.Add(1))
		return cell.d.RefusalsFor(env, func() {
			cell.d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: o.EdgeUUID, RemainingUOP: &count})
		})
	}

	backend.SetTakeThenFail(errTimeout)
	backend.SetHeldReadError(errors.New("rds GET /orderDetails: connection reset"))
	if r := press(30); len(r) != 1 || !strings.Contains(r[0].Detail, "outcome not known yet") {
		t.Fatalf("the first press's reply = %+v, want one saying the outcome is not known yet", r)
	}
	backend.SetTakeThenFail(nil)
	backend.SetHeldReadError(nil)

	r := press(0)
	var faults []string
	if len(r) != 0 {
		faults = append(faults, fmt.Sprintf("the second press was refused: %+v", r))
	}
	if got, gErr := cell.db.GetBin(b.ID); gErr != nil || got.UOPRemaining != 30 {
		faults = append(faults, fmt.Sprintf("the cart reads %d (%v), want the first press's 30: the second press's "+
			"count was written over a release that went", got.UOPRemaining, gErr))
	}
	steps, ok := decodeSteps(prReload(t, cell.db, o.ID).StepsJSON)
	if !ok || cell.where(steps[2].Node) != cell.out.Name {
		faults = append(faults, fmt.Sprintf("the plan drops at %v, want %s, where the robot is driving", steps, cell.out.Name))
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		faults = append(faults, fmt.Sprintf("the fleet was sent %d releases, want 1", n))
	}
	if tells := stationTellsOf(t, cell.db, o.EdgeUUID); !slices.ContainsFunc(tells, func(s string) bool {
		return strings.HasPrefix(s, string(StatusInTransit))
	}) {
		faults = append(faults, fmt.Sprintf("the station was told %v, want in_transit", tells))
	}
	if len(faults) > 0 {
		t.Fatal(strings.Join(faults, "; "))
	}
	wantRow(t, cell.db, o.ID, 1, StatusInTransit)
}

// TestSettle_AFreshDispatcherSettlesWhatTheFleetTook: a restart between the
// fleet taking the segment and Core's write. A dispatcher with nothing in
// memory settles it from the fleet's record, at boot.
func TestSettle_AFreshDispatcherSettlesWhatTheFleetTook(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-restart")
	if r := stationRelease(d, "uuid-settle-restart"); len(r) != 0 {
		t.Fatalf("the first release was refused: %+v", r)
	}
	loseTheWrite(t, db, order.ID, 0)

	restarted, _ := newTestDispatcher(t, db, backend)
	restarted.SettleAtBoot(order.ID)
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1", n)
	}
	wantRow(t, db, order.ID, 1, StatusInTransit)
	if !settledAudit(t, db, order.ID) {
		t.Fatal("no release_settled audit row from the boot settle")
	}
}

// TestSettle_ABootSettleOfASegmentNeverSentChangesNothing: a segment whose ids
// the row never claimed was never sent; boot reads nothing and moves nothing.
func TestSettle_ABootSettleOfASegmentNeverSentChangesNothing(t *testing.T) {
	t.Parallel()
	db, _, backend, order := settleStation(t, "uuid-settle-never")
	backend.SetHeldReadError(errors.New("the boot settle must not read a segment never claimed"))
	restarted, _ := newTestDispatcher(t, db, backend)
	restarted.SettleAtBoot(order.ID)
	wantRow(t, db, order.ID, 0, StatusStaged)
}

// tailBlockIDs is the block ids an order's segment at wait would carry.
func tailBlockIDs(t *testing.T, o *orders.Order, wait int) []string {
	t.Helper()
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		t.Fatal("the plan does not read")
	}
	segment, _, offset := splitSegment(steps, wait)
	var ids []string
	for _, b := range stepsToBlocks(o.VendorOrderID, segment, nil, offset, nil) {
		ids = append(ids, b.BlockID)
	}
	return ids
}

// TestSettle_ARecutSegmentHeldElsewhereIsRefused: block ids are positional, so
// a segment re-cut at other locations re-uses the ids the fleet holds. That is
// a disagreement, not a landing: nothing is sent, the row does not advance,
// and the refusal names the block.
func TestSettle_ARecutSegmentHeldElsewhereIsRefused(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-recut")
	ids := tailBlockIDs(t, order, 0)
	last := ids[len(ids)-1]
	backend.SeedHeldBlocks(order.VendorOrderID, fleet.OrderBlock{BlockID: last, Location: "OLD-DEST", BinTask: "JackUnload"})

	r := stationRelease(d, "uuid-settle-recut")
	if len(r) != 1 || !strings.Contains(r[0].Detail, last) {
		t.Fatalf("the station's reply = %+v, want a refusal naming block %s", r, last)
	}
	if !strings.HasPrefix(r[0].Detail, "the release was not sent: ") {
		t.Errorf("the station's reply = %q, want it to say the release was not sent", r[0].Detail)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("%d append(s) reached the fleet; a disagreement sends nothing", n)
	}
	wantRow(t, db, order.ID, 0, StatusStaged)
}

// TestSettle_AStationReleaseTheFleetRefusedSaysSo: the fleet answered no
// (fleet.ClearRefusal): the station is told the fleet refused the release, in
// the fleet's words, and the row stays owed.
func TestSettle_AStationReleaseTheFleetRefusedSaysSo(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-settle-refused")
	backend.SetReleaseError(errFleetRefused)

	r := stationRelease(d, "uuid-settle-refused")
	if len(r) != 1 || !strings.HasPrefix(r[0].Detail, "the fleet refused the release: ") ||
		!strings.Contains(r[0].Detail, "Cannot find path") {
		t.Fatalf("the station's reply = %+v, want the fleet's refusal in its words", r)
	}
	wantRow(t, db, order.ID, 0, StatusStaged)
}

// settleLane stands a coordinated swap at its group's spot holding paper on a
// slot, ready for the pass to release it into the group (the c2c fixture).
func settleLane(t *testing.T, prefix string) (*store.DB, *Dispatcher, *testdb.MockTrackingBackend, c2cGroup, *orders.Order) {
	t.Helper()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, backend := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, prefix, 2, 2)
	press, press2 := lineNode(t, db, prefix+"-PRESS"), lineNode(t, db, prefix+"-PRESS2")
	elsewhere := lineNode(t, db, prefix+"-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, prefix+"-EMPTY")
	swap := c2cAtSpot(t, db, strings.ToLower(prefix)+"-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])
	return db, d, backend, g, swap
}

// laneBooks reads what a lane release booked for the swap: the slot its plan
// drops into and whether it holds it as armor, and its occupancy rows.
func laneBooks(t *testing.T, db *store.DB, swap *orders.Order) (slot string, armored bool, occupancy int) {
	t.Helper()
	_, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	n, err := db.GetNodeByDotName(drop.Node)
	testutil.MustNoErr(t, err, "read the chosen slot")
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE order_id=$1
		AND resource_kind='occupancy' AND state <> 'released'`, swap.ID).Scan(&occupancy), "count occupancy")
	return n.Name, n.ClaimedBy != nil && *n.ClaimedBy == swap.ID, occupancy
}

// TestSettle_ALaneReleaseWhoseCallErroredAfterTheFleetTookItKeepsItsBooks: the
// fleet took the tail and the call failed. Read as a refusal, the slot and the
// occupancy row were given back while the robot drove in, and the next pass
// could send a second robot. Settled, the books stand and the row advances.
func TestSettle_ALaneReleaseWhoseCallErroredAfterTheFleetTookItKeepsItsBooks(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLTO")
	backend.SetTakeThenFail(errTimeout)

	c2cGatePass(d, g)

	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the tail %d times, want 1", n)
	}
	slot, armored, occ := laneBooks(t, db, swap)
	if !armored || occ == 0 {
		t.Fatalf("the swap's books after a tail the fleet took: armor on %s=%v, occupancy rows=%d; want both kept",
			slot, armored, occ)
	}
	if after, _ := c2cReload(t, db, swap); after.WaitIndex != 2 {
		t.Fatalf("the swap is at wait index %d, want 2: the fleet holds its tail", after.WaitIndex)
	}
}

// TestSettle_ALaneReleaseTheFleetTookIsSettledNotResent: the fleet took the
// tail and Core's write was lost. The next pass settles it: no second send,
// the books stand, the row advances.
func TestSettle_ALaneReleaseTheFleetTookIsSettledNotResent(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLLW")
	c2cGatePass(d, g)
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("fixture: the first pass appended %d tails, want 1", n)
	}
	loseTheWrite(t, db, swap.ID, 1)

	c2cGatePass(d, g)

	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the tail %d times, want 1", n)
	}
	slot, armored, occ := laneBooks(t, db, swap)
	if !armored || occ == 0 {
		t.Fatalf("after the settle: armor on %s=%v, occupancy rows=%d; want both kept", slot, armored, occ)
	}
	if after, _ := c2cReload(t, db, swap); after.WaitIndex != 2 {
		t.Fatalf("the swap is at wait index %d, want 2", after.WaitIndex)
	}
}

// TestSettle_AnUnansweredLaneReadKeepsTheBooks: the call failed and the read
// did not answer. Never guess: the slot and the occupancy row are kept, the
// row stays owed with a cause that says so, and the next pass with the fleet
// answering settles it.
func TestSettle_AnUnansweredLaneReadKeepsTheBooks(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLUN")
	backend.SetTakeThenFail(errTimeout)
	backend.SetHeldReadError(errors.New("rds GET /orderDetails: connection reset"))

	c2cGatePass(d, g)

	slot, armored, occ := laneBooks(t, db, swap)
	after, _ := c2cReload(t, db, swap)
	var red []string
	if !armored || occ == 0 {
		red = append(red, fmt.Sprintf("armor on %s=%v, occupancy rows=%d; want both kept", slot, armored, occ))
	}
	if after.WaitIndex != 1 {
		red = append(red, fmt.Sprintf("wait index %d, want 1: the row stays owed", after.WaitIndex))
	}
	if after.QueueCause != "segment-unsettled" {
		red = append(red, fmt.Sprintf("cause %q, want segment-unsettled", after.QueueCause))
	}
	if len(red) != 0 {
		t.Fatalf("an outcome not known yet: %v", red)
	}

	backend.SetTakeThenFail(nil)
	backend.SetHeldReadError(nil)
	c2cGatePass(d, g)
	if after, _ := c2cReload(t, db, swap); after.WaitIndex != 2 {
		t.Fatalf("with the fleet answering, the next pass leaves wait index %d (cause %q), want 2",
			after.WaitIndex, after.QueueCause)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the tail %d times, want 1", n)
	}
}

// TestSettle_ALaneTailHeldElsewhereIsRefusedAndBooksNothing: the fleet holds
// the tail's id at another location. Nothing is sent, the release's books are
// given back, the row does not advance, and the cause names the disagreement.
func TestSettle_ALaneTailHeldElsewhereIsRefusedAndBooksNothing(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLMM")
	ids := tailBlockIDs(t, swap, 1)
	backend.SeedHeldBlocks(swap.VendorOrderID, fleet.OrderBlock{BlockID: ids[0], Location: "ELSEWHERE", BinTask: "JackUnload"})

	c2cGatePass(d, g)

	slot, armored, occ := laneBooks(t, db, swap)
	after, _ := c2cReload(t, db, swap)
	var red []string
	if n := len(backend.ReleaseCalls()); n != 0 {
		red = append(red, fmt.Sprintf("%d append(s) reached the fleet", n))
	}
	if armored || occ != 0 {
		red = append(red, fmt.Sprintf("armor on %s=%v, occupancy rows=%d; want neither", slot, armored, occ))
	}
	if after.WaitIndex != 1 {
		red = append(red, fmt.Sprintf("wait index %d, want 1", after.WaitIndex))
	}
	if after.QueueCause != "segment-disagrees" || !strings.Contains(after.QueueReason, ids[0]) {
		red = append(red, fmt.Sprintf("cause %q reason %q, want segment-disagrees naming %s",
			after.QueueCause, after.QueueReason, ids[0]))
	}
	if len(red) != 0 {
		t.Fatalf("a tail the fleet holds elsewhere: %v", red)
	}
}

// TestSettle_ALaneRetrySettlesBeforeItDecides: a lane release whose outcome was
// not known kept its books, and the fleet had taken the tail. A robot enters
// the chosen lane before the retry. Deciding first, the retry is refused that
// lane, takes the other one, and meets a tail the robot is driving to the
// first: a disagreement, with the robot's slot given up. Settling first, the
// row advances on what the fleet holds and nothing is decided again.
func TestSettle_ALaneRetrySettlesBeforeItDecides(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLSF")
	backend.SetTakeThenFail(errTimeout)
	backend.SetHeldReadError(errors.New("rds GET /orderDetails: connection reset"))
	c2cGatePass(d, g)
	slot, armored, _ := laneBooks(t, db, swap)
	if after, _ := c2cReload(t, db, swap); !armored || after.WaitIndex != 1 {
		t.Fatalf("fixture: after an outcome not known, armor on %s=%v at wait index %d; want kept at 1",
			slot, armored, after.WaitIndex)
	}
	chosen, err := db.GetNodeByDotName(slot)
	testutil.MustNoErr(t, err, "read the chosen slot")
	lane := g.laneA
	if chosen.ParentID != nil && *chosen.ParentID == g.laneB.ID {
		lane = g.laneB
	}
	c2cOccupy(t, db, "stlsf-in", lane, lineNode(t, db, "STLSF-AWAY"))

	backend.SetTakeThenFail(nil)
	backend.SetHeldReadError(nil)
	c2cGatePass(d, g)

	after, _ := c2cReload(t, db, swap)
	slotAfter, armoredAfter, _ := laneBooks(t, db, swap)
	var red []string
	if n := len(backend.ReleaseCalls()); n != 1 {
		red = append(red, fmt.Sprintf("the fleet was sent the tail %d times, want 1", n))
	}
	if after.WaitIndex != 2 || after.QueueCause != "" {
		red = append(red, fmt.Sprintf("wait index %d cause %q, want 2 and none", after.WaitIndex, after.QueueCause))
	}
	if slotAfter != slot || !armoredAfter {
		red = append(red, fmt.Sprintf("the plan drops on %s (armor %v), want %s, where the robot is going, kept",
			slotAfter, armoredAfter, slot))
	}
	if len(red) != 0 {
		t.Fatalf("a retry after an outcome not known: %v", red)
	}
}

// TestSettle_ALaneTailNotYetHeldAfterATimeoutKeepsItsBooks: the tail's append
// timed out and the read found none of it held, then the fleet applied it
// late. Read as "not taken", the slot and the occupancy row went back while
// the robot drove in, and a second robot was let into its lane. Not known yet:
// the books stand, the second robot is refused, and the next pass settles the
// landed tail on them with no second send.
func TestSettle_ALaneTailNotYetHeldAfterATimeoutKeepsItsBooks(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLNY")
	backend.SetTakeFirstThenFail(0, errTimeout)
	c2cGatePass(d, g)

	var red []string
	slot, armored, occ := laneBooks(t, db, swap)
	if after, _ := c2cReload(t, db, swap); !armored || occ == 0 || after.WaitIndex != 1 || after.QueueCause != "segment-unsettled" {
		red = append(red, fmt.Sprintf("after the timeout: armor on %s=%v, occupancy rows=%d, wait index %d, cause %q; "+
			"want both kept, 1 and segment-unsettled", slot, armored, occ, after.WaitIndex, after.QueueCause))
	}
	calls := backend.ReleaseCalls()
	if len(calls) != 1 {
		t.Fatalf("fixture: %d appends, want the one that timed out", len(calls))
	}
	backend.SetTakeFirstThenFail(0, nil)
	backend.SeedHeldBlocks(swap.VendorOrderID, calls[0].Blocks...)

	// A second robot at the spot, pencilled into the first's lane; a robot
	// inside the other lane leaves it nowhere else.
	chosen, err := db.GetNodeByDotName(slot)
	testutil.MustNoErr(t, err, "read the chosen slot")
	lane, other, slots := g.laneA, g.laneB, g.a
	if chosen.ParentID != nil && *chosen.ParentID == g.laneB.ID {
		lane, other, slots = g.laneB, g.laneA, g.b
	}
	pencil := slots[0]
	if pencil.ID == chosen.ID {
		pencil = slots[1]
	}
	c2cOccupy(t, db, "stlny-in", other, lineNode(t, db, "STLNY-AWAY"))
	empty := lineNode(t, db, "STLNY-EMPTYSRC-2")
	testdb.CreateBinAtNode(t, db, "", empty.ID, "STLNY-EMPTY-2")
	second := c2cAtSpot(t, db, "stlny-second", swap.PayloadCode, 0, c2cSwapPlan(g, lineNode(t, db, "STLNY-PRESS-2").Name,
		pencil.Name, empty.Name, lineNode(t, db, "STLNY-PRESS2-2").Name, true))
	c2cPaper(t, db, second.ID, pencil)

	c2cGatePass(d, g)

	if n := len(backend.ReleaseCalls()); n != 1 {
		red = append(red, fmt.Sprintf("%d appends reached the fleet, want the first only: no second send, no second robot", n))
	}
	slotAfter, armoredAfter, occAfter := laneBooks(t, db, swap)
	if after, _ := c2cReload(t, db, swap); after.WaitIndex != 2 || slotAfter != slot || !armoredAfter || occAfter == 0 {
		red = append(red, fmt.Sprintf("once landed: wait index %d, armor on %s=%v, occupancy rows=%d; want 2 on %s, both kept",
			after.WaitIndex, slotAfter, armoredAfter, occAfter, slot))
	}
	if s, _ := c2cReload(t, db, second); !IsGateStaged(s) {
		red = append(red, fmt.Sprintf("the second robot left the spot (wait index %d): its lane holds the first", s.WaitIndex))
	}
	if holders, err := reservations.OccupantsOf(db.DB, lane.ID); err != nil || len(holders) != 1 || holders[0] != swap.ID {
		red = append(red, fmt.Sprintf("lane %s's occupants %v (%v), want the first robot alone", lane.Name, holders, err))
	}
	if len(red) != 0 {
		t.Fatalf("a tail not yet held after a timeout, then landed:\n  %s", strings.Join(red, "\n  "))
	}
}

// TestSettle_AReadBetweenTwoBlocksIsNotADisagreement: the tail's append timed
// out while the fleet was applying it, and the read landed between two of its
// blocks. That is not known yet, not a disagreement: the books stand, the
// cause is segment-unsettled, and once the fleet holds the rest the next pass
// settles it on them with no second send.
func TestSettle_AReadBetweenTwoBlocksIsNotADisagreement(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLHF")
	backend.SetTakeFirstThenFail(1, errTimeout)
	c2cGatePass(d, g)

	var red []string
	slot, armored, occ := laneBooks(t, db, swap)
	if after, _ := c2cReload(t, db, swap); !armored || occ == 0 || after.WaitIndex != 1 || after.QueueCause != "segment-unsettled" {
		red = append(red, fmt.Sprintf("after a read between blocks: armor on %s=%v, occupancy rows=%d, wait index %d, "+
			"cause %q; want both kept, 1 and segment-unsettled", slot, armored, occ, after.WaitIndex, after.QueueCause))
	}
	calls := backend.ReleaseCalls()
	if len(calls) != 1 || len(calls[0].Blocks) < 2 {
		t.Fatalf("fixture: want one append of two blocks or more, got %+v", calls)
	}
	backend.SetTakeFirstThenFail(0, nil)
	backend.SeedHeldBlocks(swap.VendorOrderID, calls[0].Blocks[1:]...)

	c2cGatePass(d, g)

	slotAfter, armoredAfter, occAfter := laneBooks(t, db, swap)
	after, _ := c2cReload(t, db, swap)
	if n := len(backend.ReleaseCalls()); n != 1 || after.WaitIndex != 2 || after.QueueCause != "" {
		red = append(red, fmt.Sprintf("once the fleet holds the rest: %d appends, wait index %d, cause %q; want 1, 2, none",
			n, after.WaitIndex, after.QueueCause))
	}
	if slotAfter != slot || !armoredAfter || occAfter == 0 {
		red = append(red, fmt.Sprintf("once settled: armor on %s=%v, occupancy rows=%d; want %s, both kept",
			slotAfter, armoredAfter, occAfter, slot))
	}
	if len(red) != 0 {
		t.Fatalf("a read between two blocks:\n  %s", strings.Join(red, "\n  "))
	}
}

// TestSettle_ALaneTailStillNotHeldIsSentAgainOnItsBooks: the tail's append
// timed out, none of it held, and the fleet never applied it. The next pass
// reads none held again and sends it again on the books the first kept: one
// slot, one occupancy row, the row advanced.
func TestSettle_ALaneTailStillNotHeldIsSentAgainOnItsBooks(t *testing.T) {
	t.Parallel()
	db, d, backend, g, swap := settleLane(t, "STLSA")
	backend.SetTakeFirstThenFail(0, errTimeout)
	c2cGatePass(d, g)
	slot, _, _ := laneBooks(t, db, swap)
	backend.SetTakeFirstThenFail(0, nil)

	c2cGatePass(d, g)

	slotAfter, armored, occ := laneBooks(t, db, swap)
	after, _ := c2cReload(t, db, swap)
	if n := len(backend.ReleaseCalls()); n != 2 || after.WaitIndex != 2 || slotAfter != slot || !armored || occ != 1 {
		t.Fatalf("sent again: %d appends, wait index %d, armor on %s=%v, occupancy rows=%d; want 2, 2, %s held, 1",
			n, after.WaitIndex, slotAfter, armored, occ, slot)
	}
}
