//go:build docker

package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/rds"
	"shingocore/store"
	"shingocore/store/orders"
)

// vacate_hold_docker_test.go — the vacate wait against a real database.

// vhLift is the robot's pickup as Core records it: the store's lift, the one
// statement the engine's BinService.Lift runs (bins.LiftToTransitTx).
func vhLift(t *testing.T, db *store.DB, binID int64) {
	t.Helper()
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "transit node")
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin lift")
	defer func(tx *sql.Tx) { _ = tx.Rollback() }(tx)
	_, err = db.LiftBinToTransitTx(tx, binID, transit.ID, time.Now().UTC())
	testutil.MustNoErr(t, err, "lift")
	testutil.MustNoErr(t, tx.Commit(), "commit lift")
}

// vhPlace is an arrival through THE ONE PLACEMENT (PlaceBinTx), which evicts a
// ghost recorded on the node — and never touches last_lift_at.
func vhPlace(t *testing.T, db *store.DB, binID int64, node string) {
	t.Helper()
	n, err := db.GetNodeByDotName(node)
	testutil.MustNoErr(t, err, "node "+node)
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin place")
	defer func(tx *sql.Tx) { _ = tx.Rollback() }(tx)
	_, err = db.PlaceBinTx(tx, store.BinPlacement{BinID: binID, ToNodeID: n.ID})
	testutil.MustNoErr(t, err, "place")
	testutil.MustNoErr(t, tx.Commit(), "commit place")
}

// binOnNode is the one bin standing on a node.
func binOnNode(t *testing.T, db *store.DB, node string) int64 {
	t.Helper()
	n, err := db.GetNodeByDotName(node)
	testutil.MustNoErr(t, err, "node "+node)
	bs, err := db.ListBinsByNode(n.ID)
	testutil.MustNoErr(t, err, "bins on "+node)
	if len(bs) != 1 {
		t.Fatalf("%s holds %d bins, want 1", node, len(bs))
	}
	return bs[0].ID
}

func (r releaseRig) appends() int { return len(r.backend.ReleaseCalls()) }

// TestStationReleaseRefused_OnVacateWait: a station release of a wait Core owns
// on the vacate fact is refused with invalid_state and appends nothing — the
// station release refusal asks coreOwnsWait, and both vacate shapes answer
// true. A refused release writes nothing of Core's (L11): wait_index and status
// stay. Control: the same plan with the stamp not held is the station's and goes.
func TestStationReleaseRefused_OnVacateWait(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	held := vsStagedLeg(t, r.db, "vrr-held", "", "VRR-B1", StatusStaged, []resolvedStep{
		voWait("VRR-LINE", WaitKindStation), vsPick("VRR-LINE"), voDrop("VRR-B1", voHeld("VRR-B1"))})
	stored := vsStagedLeg(t, r.db, "vrr-stored", "", "VRR-B2", StatusStaged, []resolvedStep{
		vsPick("VRR-SRC"), voWait("", WaitKindVacate), voDrop("VRR-B2", nil)})
	for _, uuid := range []string{held.EdgeUUID, stored.EdgeUUID} {
		got := r.outcome(t, uuid)
		if !strings.HasPrefix(got, "appends=0 wait_index=0 status=staged errors=[invalid_state]") {
			t.Errorf("%s: a station release of a vacate wait: %s, want refused with invalid_state and nothing moved",
				uuid, got)
		}
	}
	control := vsStagedLeg(t, r.db, "vrr-control", "", "VRR-B3", StatusStaged, []resolvedStep{
		voWait("VRR-LINE3", WaitKindStation), vsPick("VRR-LINE3"), voDrop("VRR-B3", nil)})
	if got := r.outcome(t, control.EdgeUUID); !strings.HasPrefix(got, "appends=1 wait_index=1") {
		t.Errorf("control: a station wait with no held stamp: %s, want it released", got)
	}
}

// vhHeldReturn stages the swap return to the vacated slot and presses its
// release while the partial still stands: Core takes the release and holds it.
// The stamp carries stamped_at, as a grant written by this tree does.
func vhHeldReturn(t *testing.T, r releaseRig, prefix string) (z int64, partial int64) {
	t.Helper()
	zo, _, _, _, p := swapAtVacatedBuffer(t, r, prefix, StatusDispatched)
	stamped := time.Now().UTC().Add(-time.Minute)
	steps, _ := decodeSteps(zo.StepsJSON)
	steps[2].Vacate.StampedAt = &stamped
	testutil.MustNoErr(t, r.db.UpdateOrderStepsJSON(zo.ID, string(mustJSON(t, steps))), "stamp time")
	if got := r.outcome(t, zo.EdgeUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
		t.Fatalf("fixture: the return's release must be taken and held: %s", got)
	}
	return zo.ID, p
}

// TestVacate_HeldAtTheTapReleasedOnTheLift: the event path. The lift of the
// stamped bin re-drives the hold that names it, and the segment goes, once.
// The station is told the leg is Core's while it is held.
func TestVacate_HeldAtTheTapReleasedOnTheLift(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, partial := vhHeldReturn(t, r, "VHE")
	o := prReload(t, r.db, z)
	steps, _ := decodeSteps(o.StepsJSON)
	if at, kind, _ := stationPoint(steps, o.WaitIndex); at != nil || kind != WaitKindVacate {
		t.Errorf("a held leg tells the station %v/%q, want no ordinal and %q", at, kind, WaitKindVacate)
	}
	if !CoreOwnsWaitAt(o.StepsJSON, o.WaitIndex) {
		t.Error("a held leg is not Core's: the hard-release button would not show")
	}
	before := r.appends()
	if got := r.d.RedriveVacateWaits(partial); len(got) != 0 {
		t.Fatalf("released %v before the lift", got)
	}
	vhLift(t, r.db, partial)
	other := makeEmptyBin(t, r.db, prNode(t, r.db, "VHE-ELSEWHERE").ID, "VHE-OTHER")
	if got := r.d.RedriveVacateWaits(other.ID); len(got) != 0 {
		t.Errorf("a lift of a bin no hold names released %v", got)
	}
	if got := r.d.RedriveVacateWaits(partial); len(got) != 1 || got[0] != z {
		t.Fatalf("the lift re-drive released %v, want [%d]", got, z)
	}
	if n := r.appends() - before; n != 1 {
		t.Errorf("%d appends, want 1", n)
	}
	if fresh := prReload(t, r.db, z); fresh.WaitIndex != 1 || fresh.Status != StatusInTransit {
		t.Errorf("after the release: wait_index %d status %s, want 1 in_transit", fresh.WaitIndex, fresh.Status)
	}
}

// TestVacate_TheLiftsAppendMeetsTheFleet: the append after the lift meets the
// fleet. A refusal the fleet answered goes on the row in its words, under the
// hold's code and cause, and the hold stands for the next event; an append that
// landed, Core's own write after it failing, counts as released: the robot has
// the segment.
func TestVacate_TheLiftsAppendMeetsTheFleet(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "VHRF")
		vhLift(t, r.db, partial)
		r.backend.SetReleaseError(fmt.Errorf("append: %w", &rds.APIError{Code: 60009, Msg: "Cannot find path"}))
		if got := r.d.RedriveVacateWaits(partial); len(got) != 0 {
			t.Fatalf("released %v on a refused append", got)
		}
		o := prReload(t, r.db, z)
		const want = "Fleet refused: RDS error 60009: Cannot find path — retrying"
		if QueueCause(o.QueueCause) != CauseVacateWaitingLift || o.QueueReason != want {
			t.Errorf("the row reads %q under %q, want %q under %q", o.QueueReason, o.QueueCause, want, CauseVacateWaitingLift)
		}
		if o.WaitIndex != 0 || o.Status != StatusStaged {
			t.Errorf("wait_index %d status %s, want 0 staged: nothing went", o.WaitIndex, o.Status)
		}
	})
	t.Run("landed", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "VHLD")
		vhLift(t, r.db, partial)
		before := r.appends()
		r.backend.SetOnRelease(func() {
			mustExecDispatch(t, r.db, `UPDATE orders SET status=$1 WHERE id=$2`, string(StatusFaulted), z)
		})
		if got := r.d.RedriveVacateWaits(partial); len(got) != 1 || got[0] != z {
			t.Fatalf("released %v, want [%d]: the fleet took the segment", got, z)
		}
		if n := r.appends() - before; n != 1 {
			t.Errorf("%d appends, want 1", n)
		}
	})
}

// TestVacate_FloorReleasesAfterTheBinLandsElsewhere: the floor reads the lift,
// not a record. The partial is lifted and set down on the staging node before
// any re-drive runs, and the 60 s floor still sees the lift (last_lift_at) and
// releases, recording that it did.
func TestVacate_FloorReleasesAfterTheBinLandsElsewhere(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, partial := vhHeldReturn(t, r, "VHF")
	vhLift(t, r.db, partial)
	vhPlace(t, r.db, partial, "VHF-STAGE")
	before := r.appends()
	r.d.SweepLaneWaiters()
	if n := r.appends() - before; n != 1 || prReload(t, r.db, z).WaitIndex != 1 {
		t.Fatalf("the floor did not release a hold whose bin was lifted and landed elsewhere: %d appends", n)
	}
	acts, err := r.db.ListRecoveryActions(50)
	testutil.MustNoErr(t, err, "recovery actions")
	recorded := false
	for _, a := range acts {
		recorded = recorded || (a.TargetID == z && strings.Contains(a.Detail, string(PopVacateHeld)))
	}
	if !recorded {
		t.Error("the floor released a hold without recording it — a release the event path should have made")
	}
}

// TestVacate_GhostEvictionDoesNotRelease: a delivery lands on the buffer while
// the stamped partial is recorded there; the arrival evicts it to _TRANSIT
// (helpers.EvictStaleGhostBinsTx) with no lift. node_id is no longer the
// buffer, and the hold must still stand: the fact is the lift.
func TestVacate_GhostEvictionDoesNotRelease(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, partial := vhHeldReturn(t, r, "VHG")
	intruder := makeEmptyBin(t, r.db, prNode(t, r.db, "VHG-ELSEWHERE").ID, "VHG-INTRUDER")
	vhPlace(t, r.db, intruder.ID, "VHG-B1")
	if b, err := r.db.GetBin(partial); err != nil || b.NodeName == "VHG-B1" {
		t.Fatalf("fixture: the partial was not evicted (%v)", err)
	}
	before := r.appends()
	r.d.RedriveVacateWaits(partial)
	r.d.SweepLaneWaiters()
	if n := r.appends() - before; n != 0 || prReload(t, r.db, z).WaitIndex != 0 {
		t.Fatalf("a ghost eviction released the hold: %d appends", n)
	}
}

// TestVacate_LiftThenReturnDoesNotRelease: the bin is lifted and set back down
// on the node it was to leave. Lifted since the stamp, but standing there.
func TestVacate_LiftThenReturnDoesNotRelease(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, partial := vhHeldReturn(t, r, "VHR")
	vhLift(t, r.db, partial)
	vhPlace(t, r.db, partial, "VHR-B1")
	before := r.appends()
	r.d.SweepLaneWaiters()
	if n := r.appends() - before; n != 0 || prReload(t, r.db, z).WaitIndex != 0 {
		t.Fatalf("a bin lifted and returned to the node released the hold: %d appends", n)
	}
}

// TestVacate_RestartReplayNoDoubleNoFalseRelease: a Core restart forgets the
// poller's block memory and re-fires FINISHED blocks (rds/poller.go). The lift
// event fires again for a bin already at _TRANSIT: the lift writes nothing
// (Moved false, last_lift_at untouched) and the re-drive appends nothing a
// second time (ClaimAppend's CAS on wait_index). And a replay that names the
// stamped bin while it was never lifted — evicted as a ghost, so already at
// _TRANSIT — releases nothing.
func TestVacate_RestartReplayNoDoubleNoFalseRelease(t *testing.T) {
	t.Parallel()
	t.Run("no double release", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "VHD")
		vhLift(t, r.db, partial)
		r.d.RedriveVacateWaits(partial)
		after := r.appends()
		vhLift(t, r.db, partial) // the replayed pickup: already at _TRANSIT
		r.d.RedriveVacateWaits(partial)
		r.d.SweepLaneWaiters()
		if n := r.appends() - after; n != 0 || prReload(t, r.db, z).WaitIndex != 1 {
			t.Fatalf("a replayed lift appended again: %d appends", n)
		}
	})
	t.Run("no false release", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "VHN")
		intruder := makeEmptyBin(t, r.db, prNode(t, r.db, "VHN-ELSEWHERE").ID, "VHN-INTRUDER")
		vhPlace(t, r.db, intruder.ID, "VHN-B1") // the partial goes to _TRANSIT, unlifted
		before := r.appends()
		vhLift(t, r.db, partial) // the replay: already at _TRANSIT, writes nothing
		r.d.RedriveVacateWaits(partial)
		if n := r.appends() - before; n != 0 || prReload(t, r.db, z).WaitIndex != 0 {
			t.Fatalf("a replayed event for a bin never lifted released the hold: %d appends", n)
		}
	})
}

// vhHeldSibling presses the supply (Y) first while the return (Z) is staged
// with its grant: Y is taken and held on Z's bin on the line.
func vhHeldSibling(t *testing.T, r releaseRig, prefix string) (z, y, resident int64) {
	t.Helper()
	zo, yo, _, _, _ := swapAtVacatedBuffer(t, r, prefix, StatusStaged)
	if got := r.outcome(t, yo.EdgeUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
		t.Fatalf("fixture: the supply's release must be taken and held on the sibling stamp: %s", got)
	}
	steps, _ := decodeSteps(prReload(t, r.db, yo.ID).StepsJSON)
	st := steps[len(steps)-1].Vacate
	resident = binOnNode(t, r.db, prefix+"-LINE")
	if st == nil || st.Kind != "sibling" || st.Bin != resident || st.Partner != zo.ID || st.HeldAt == nil || st.StampedAt == nil {
		t.Fatalf("fixture: the supply's line drop carries %+v, want a held sibling stamp on bin %d partner %d",
			st, resident, zo.ID)
	}
	return zo.ID, yo.ID, resident
}

// TestVacate_MootPartnerReleasesTheSupply: the return the supply is held on ends
// skipped (it found no bin to lift), and the supply's hold is released, as the
// death rule leaves the supply alive.
func TestVacate_MootPartnerReleasesTheSupply(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, y, _ := vhHeldSibling(t, r, "VHM")
	// The return is the leg that takes the line's bin (legTakesLineBin reads it
	// off the plan against the line, the order's process node).
	mustExecDispatch(t, r.db, `UPDATE orders SET process_node=$1 WHERE id=$2`, "VHM-LINE", z)
	testdb_SeedStatus(t, r.db, z, StatusSkipped)
	before := r.appends()
	r.d.RedriveVacateWaits(0)
	if n := r.appends() - before; n != 1 || prReload(t, r.db, y).WaitIndex != 1 {
		t.Fatalf("the supply was not released on its partner's moot end: %d appends", n)
	}
}

// TestVacate_CancelledPartnerDoesNotRelease (STOP 5): a return cancelled with
// the line's bin still on it does not release the supply. The row says the
// lifter is gone, and the death rule takes the supply down; it is never
// appended onto a line still holding the bin.
func TestVacate_CancelledPartnerDoesNotRelease(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, y, _ := vhHeldSibling(t, r, "VHX")
	testdb_SeedStatus(t, r.db, z, StatusCancelled)
	before := r.appends()
	r.d.RedriveVacateWaits(0)
	if n := r.appends() - before; n != 0 {
		t.Fatalf("a cancelled partner released the supply onto a line still holding its bin: %d appends", n)
	}
	if o := prReload(t, r.db, y); QueueCause(o.QueueCause) != CauseVacateLifterGone ||
		!strings.Contains(o.QueueReason, "has ended") {
		t.Errorf("the row says cause %q reason %q, want %q", o.QueueCause, o.QueueReason, CauseVacateLifterGone)
	}
	r.d.HandleSwapPeerTerminal(z, SwapTerminalCancelled)
	if o := prReload(t, r.db, y); !protocol.IsTerminal(o.Status) {
		t.Errorf("the death rule left the held supply %s", o.Status)
	}
	r.d.RedriveVacateWaits(0)
	r.d.SweepLaneWaiters()
	if n := r.appends() - before; n != 0 {
		t.Errorf("the supply was appended after its partner's cancel: %d appends", n)
	}
}

// TestVacate_TheEngineersReleaseLeavesAHoldHeldAndSaysWhy: the engineer's
// release of a leg held for a bin that has not left asks the vacate re-driver
// and appends nothing: the leg stays held, and the engineer is told the hold's
// cause and the bin it waits on. Once the bin has lifted, the same release
// sends the leg, once.
func TestVacate_TheEngineersReleaseLeavesAHoldHeldAndSaysWhy(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	z, partial := vhHeldReturn(t, r, "VHH")
	bin, err := r.db.GetBin(partial)
	testutil.MustNoErr(t, err, "read the stamped bin")
	before := r.appends()
	held := r.d.HardReleaseStagedOrder(z, "test-engineer")
	var answer StillHeldError
	if !errors.As(held, &answer) || answer.Cause != string(CauseVacateWaitingLift) ||
		!strings.Contains(answer.Answer, "still held ("+string(CauseVacateWaitingLift)+")") ||
		!strings.Contains(answer.Answer, bin.Label) || r.appends() != before {
		t.Fatalf("the engineer's release before the lift: err %v (%+v), %d appends; want a StillHeldError under %s "+
			"naming %s, nothing appended", held, answer, r.appends()-before, CauseVacateWaitingLift, bin.Label)
	}

	vhLift(t, r.db, partial)
	testutil.MustNoErr(t, r.d.HardReleaseStagedOrder(z, "test-engineer"), "the engineer's release after the lift")
	if again := r.d.HardReleaseStagedOrder(z, "test-engineer"); again == nil {
		t.Errorf("a second press after the leg went answered nil, want it told the order is past its wait")
	}
	if n := r.appends() - before; n != 1 {
		t.Errorf("%d appends after the lift, want the leg once", n)
	}
}

// TestHardRelease_TheAuditRowSaysWhoAskedAndWhatTheReleaserAnswered: the
// engineer's release writes one audit row naming who asked and what the
// wait's releaser answered: still held in the hold's words, the fleet's
// refusal in its own, turned away while another release of the order is at
// the fleet, and released, Core's own status write after it failing included.
func TestHardRelease_TheAuditRowSaysWhoAskedAndWhatTheReleaserAnswered(t *testing.T) {
	t.Parallel()
	rows := func(t *testing.T, r releaseRig, id int64) []string {
		t.Helper()
		all, err := r.db.ListEntityAudit("order", id)
		testutil.MustNoErr(t, err, "audit")
		var out []string
		for _, a := range all {
			if a.Action == "hard_release" {
				out = append(out, a.NewValue)
			}
		}
		return out
	}
	asked := func(row, actor, answer string) bool {
		return strings.HasPrefix(row, "HARD RELEASE asked by "+actor+" at a vacate-owned wait") &&
			strings.Contains(row, "its releaser answered: "+answer)
	}

	t.Run("held", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, _ := vhHeldReturn(t, r, "HRH")
		if err := r.d.HardReleaseStagedOrder(z, "test-engineer"); err == nil {
			t.Fatal("the engineer's release of a hold not met reported released")
		}
		if got := rows(t, r, z); len(got) != 1 ||
			!asked(got[0], "test-engineer", "still held ("+string(CauseVacateWaitingLift)+")") {
			t.Errorf("hard_release rows = %q, want one saying who asked and that the hold still holds", got)
		}
	})

	t.Run("the fleet refuses", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "HRF")
		vhLift(t, r.db, partial)
		r.backend.SetReleaseError(fmt.Errorf("append: %w", &rds.APIError{Code: 60009, Msg: "Cannot find path"}))
		if err := r.d.HardReleaseStagedOrder(z, "test-engineer"); err == nil {
			t.Fatal("an engineer's release the fleet refused reported released")
		}
		if got := rows(t, r, z); len(got) != 1 || !asked(got[0], "test-engineer", "still held (") ||
			!strings.Contains(got[0], "Cannot find path") {
			t.Errorf("hard_release rows = %q, want one saying still held with the fleet's reason", got)
		}
	})

	t.Run("a second release at the wait is turned away", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "HRT")
		vhLift(t, r.db, partial)
		var inner error
		fired := false
		r.backend.SetOnRelease(func() {
			if !fired {
				fired = true
				inner = r.d.HardReleaseStagedOrder(z, "second-engineer")
			}
		})
		testutil.MustNoErr(t, r.d.HardReleaseStagedOrder(z, "test-engineer"), "the first engineer's release")
		if !errors.Is(inner, errAppendInFlight) {
			t.Fatalf("the second engineer's release error = %v, want errAppendInFlight", inner)
		}
		got := rows(t, r, z)
		by := func(actor string) string {
			for _, row := range got {
				if strings.HasPrefix(row, "HARD RELEASE asked by "+actor+" ") {
					return row
				}
			}
			return ""
		}
		if len(got) != 2 ||
			!asked(by("second-engineer"), "second-engineer", "turned away: another release of this order at this wait is at the fleet now") ||
			!asked(by("test-engineer"), "test-engineer", "released: the robot has the segment") {
			t.Errorf("hard_release rows = %q, want the second turned away and the first released", got)
		}
	})

	t.Run("the fleet took it and Core's status write after it failed", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		z, partial := vhHeldReturn(t, r, "HRL")
		vhLift(t, r.db, partial)
		r.backend.SetOnRelease(func() { concurrentWriter(t, r.db, r.d.lifecycle, z, protocol.StatusCancelled) })
		testutil.MustNoErr(t, r.d.HardReleaseStagedOrder(z, "test-engineer"), "an engineer's release the fleet took")
		if got := rows(t, r, z); len(got) != 1 ||
			!asked(got[0], "test-engineer", "released: the robot has the segment") {
			t.Errorf("hard_release rows = %q, want one saying released: the robot has the segment", got)
		}
	})
}

// TestHardRelease_AnEmptySegmentIsRefused: a dig leg dwelling in its lane with
// no destination yet ([pickup, wait]) has nothing after its wait. The
// engineer's release there sends nothing (it appends nothing of its own, and
// the dweller's release gives it a destination first, releaseDwellingDigLeg):
// an empty final append would seal the fleet order with the robot in the lane.
func TestHardRelease_AnEmptySegmentIsRefused(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	o := vsStagedLeg(t, r.db, "hre-dwell", "", "", StatusInTransit, []resolvedStep{vsPick("HRE-S0"), vsLane("HRE-S0")})
	before := r.appends()
	err := r.d.HardReleaseStagedOrder(o.ID, "test-engineer")
	after := prReload(t, r.db, o.ID)
	if err == nil || r.appends() != before || after.WaitIndex != 0 {
		t.Fatalf("a hard release with nothing after the wait: err %v, %d appends, wait_index %d; want it "+
			"refused, nothing sent, the row at wait_index 0", err, r.appends()-before, after.WaitIndex)
	}
}

// TestVacate_StoredWaitFenceHoldsBothWays is TestSplice_FenceHoldsOnASplicedPlan's
// vacate direction, on a plan of the shape Core will author for P2's children
// ([pickup, wait(vacate), drop{stamp}]; no splice produces one). The station
// must not advance it; the re-drive does, once the stamped bin has lifted.
func TestVacate_StoredWaitFenceHoldsBothWays(t *testing.T) {
	t.Parallel()
	r := newReleaseRig(t)
	home := prNode(t, r.db, "VHS-HOME")
	empty := makeEmptyBin(t, r.db, home.ID, "VHS-EMPTY")
	stamped := time.Now().UTC().Add(-time.Minute)
	o := vsStagedLeg(t, r.db, "vhs-move", "", home.Name, StatusStaged, []resolvedStep{
		vsPick("VHS-SRC"), voWait("", WaitKindVacate),
		voDrop(home.Name, &vacateStamp{Node: home.Name, Bin: empty.ID, StampedAt: &stamped})})
	if got := r.outcome(t, o.EdgeUUID); !strings.HasPrefix(got, "appends=0 wait_index=0 status=staged errors=[invalid_state]") {
		t.Fatalf("a station released a stored vacate wait: %s", got)
	}
	before := r.appends()
	vhLift(t, r.db, empty.ID)
	r.d.RedriveVacateWaits(empty.ID)
	if n := r.appends() - before; n != 1 || prReload(t, r.db, o.ID).WaitIndex != 1 {
		t.Fatalf("the re-drive did not release the stored vacate wait on the lift: %d appends", n)
	}
}

// testdb_SeedStatus writes a terminal status straight onto a row, as the
// partner's own end would have left it.
func testdb_SeedStatus(t *testing.T, db *store.DB, id int64, st protocol.Status) {
	t.Helper()
	mustExecDispatch(t, db, `UPDATE orders SET status=$1 WHERE id=$2`, string(st), id)
}

// TestVacate_AStampAtTheHome_HoldsOnlyWhatItShould pins that a stamp on a return's
// drop at its home arms Core's release hold and the sibling hold together, and
// whether that wedges the pair. The return waits at the line and sets the old cart
// down on HOME; the supply lifts HOME's full and delivers to the line.
//
//	b1  the supply lifts HOME before its first wait: the return released first is
//	    held until the lift and then sent; the supply released after is not held
//	    (its sibling is no longer staged). Nothing wedges.
//	b2  a stamp on a sibling waiting standing on HOME: the supply's lift comes after
//	    its own release, so both stay held through the floor, which is why
//	    plan.StampOf never stamps a Standing credit.
func TestVacate_AStampAtTheHome_HoldsOnlyWhatItShould(t *testing.T) {
	t.Parallel()
	t.Run("b1: a supply that lifts before its wait", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		home, line, stage := prNode(t, r.db, "B3S-HOME"), prNode(t, r.db, "B3S-LINE"), prNode(t, r.db, "B3S-STAGE")
		supply := vsStagedLeg(t, r.db, "b3s-supply", "b3s-return", line.Name, StatusDispatched,
			[]resolvedStep{vsPick(home.Name), vsDrop(stage.Name), voWait(stage.Name, WaitKindStation),
				vsPick(stage.Name), vsDrop(line.Name)})
		full := makeLoaderBin(t, r.db, "PART-X", home.ID, "B3S-FULL", 10, time.Now().UTC())
		testdb.ClaimBinForTest(t, r.db, full.ID, supply.ID)
		stamped := time.Now().UTC().Add(-time.Minute)
		ret := vsStagedLeg(t, r.db, "b3s-return", "b3s-supply", home.Name, StatusStaged,
			[]resolvedStep{voWait(line.Name, WaitKindStation), vsPick(line.Name),
				voDrop(home.Name, &vacateStamp{Node: home.Name, Bin: full.ID, Partner: supply.ID, StampedAt: &stamped})})
		old := makeEmptyBin(t, r.db, line.ID, "B3S-OLD")
		testdb.ClaimBinForTest(t, r.db, old.ID, ret.ID)

		if got := r.outcome(t, ret.EdgeUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
			t.Fatalf("the return released before the supply's lift: %s, want held", got)
		}
		vhLift(t, r.db, full.ID)
		if got := r.d.RedriveVacateWaits(full.ID); len(got) != 1 || got[0] != ret.ID {
			t.Fatalf("the supply's lift released %v, want the return [%d]", got, ret.ID)
		}
		// The supply's robot reaches its wait at staging only after that lift.
		mustExecDispatch(t, r.db, `UPDATE orders SET status=$2 WHERE id=$1`, supply.ID, string(StatusStaged))
		if got := r.outcome(t, supply.EdgeUUID); !strings.HasPrefix(got, "appends=1 wait_index=1") {
			t.Fatalf("the supply released after its lift: %s, want sent (no sibling hold: the return is not staged)", got)
		}
	})
	t.Run("a stamp on a sibling standing on the home (never written)", func(t *testing.T) {
		t.Parallel()
		r := newReleaseRig(t)
		home, line := prNode(t, r.db, "B3W-HOME"), prNode(t, r.db, "B3W-LINE")
		supply := vsStagedLeg(t, r.db, "b3w-supply", "b3w-return", line.Name, StatusStaged,
			[]resolvedStep{voWait(home.Name, WaitKindStation), vsPick(home.Name), vsDrop(line.Name)})
		full := makeLoaderBin(t, r.db, "PART-X", home.ID, "B3W-FULL", 10, time.Now().UTC())
		testdb.ClaimBinForTest(t, r.db, full.ID, supply.ID)
		stamped := time.Now().UTC().Add(-time.Minute)
		ret := vsStagedLeg(t, r.db, "b3w-return", "b3w-supply", home.Name, StatusStaged,
			[]resolvedStep{voWait(line.Name, WaitKindStation), vsPick(line.Name),
				voDrop(home.Name, &vacateStamp{Node: home.Name, Bin: full.ID, Partner: supply.ID, StampedAt: &stamped})})
		old := makeEmptyBin(t, r.db, line.ID, "B3W-OLD")
		testdb.ClaimBinForTest(t, r.db, old.ID, ret.ID)

		if got := r.outcome(t, ret.EdgeUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
			t.Fatalf("the return: %s, want held for the supply's lift", got)
		}
		if got := r.outcome(t, supply.EdgeUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
			t.Fatalf("the supply: %s, want held by arm Y for the return's lift of the line's cart", got)
		}
		r.d.SweepLaneWaiters()
		for _, o := range []*orders.Order{ret, supply} {
			if fresh := prReload(t, r.db, o.ID); fresh.WaitIndex != 0 || fresh.Status != StatusStaged {
				t.Errorf("%s after the floor: wait_index %d %s, want still held (the wedge)", o.EdgeUUID,
					fresh.WaitIndex, fresh.Status)
			}
		}
		if n := len(r.backend.ReleaseCalls()); n != 0 {
			t.Errorf("%d appends, want none: each leg's release waits on the other's lift", n)
		}
	})
}
