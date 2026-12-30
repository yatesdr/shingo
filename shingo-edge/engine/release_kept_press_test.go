package engine

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/release"
	storeorders "shingoedge/store/orders"
)

// release_kept_press_test.go: a RELEASE a person pressed that has not gone. It
// keeps its first answer at every door until it goes, is refused or is cancelled.

// coreDown leaves Core's point unanswered, so a RELEASE is held (G3).
func coreDown(h *relHarness) error {
	h.core.mu.Lock()
	h.core.pointsDown = true
	h.core.mu.Unlock()
	return nil
}

// keptSays is what a press on a kept release of today's is answered: the time
// of the first one, and what it waits on.
var keptSays = regexp.MustCompile(`^RELEASE at \d\d:\d\d held: waiting for Core$`)

// TestRelease_ASecondPressKeepsTheFirst: with Core away the first RELEASE is
// kept, a cart sent back with 12 parts on it. A second one, BIN EMPTY by another
// person, changes nothing: it is told when the first was made and what it waits
// on, and once Core answers the cart goes with the 12.
func TestRelease_ASecondPressKeepsTheFirst(t *testing.T) {
	t.Parallel()
	const S = protocol.StatusStaged
	consume := protocol.ClaimRoleConsume
	pair := pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: consume}, "evac", S, "supply", S)
	partChange := coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: consume}, "evac", S, "supply", S)
	node := func(h *relHarness, d ReleaseDisposition) error {
		_, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, d)
		return err
	}
	for _, c := range []struct {
		name, lifts string
		build       func(h *relHarness)
		press       func(h *relHarness, d ReleaseDisposition) error
	}{
		{"a pair's RELEASE", "evac", pair, func(h *relHarness, d ReleaseDisposition) error { return pairClick(d)(h) }},
		{"one robot's RELEASE", "swap", func(h *relHarness) { h.singleRobot(consume); statuses(h, "swap", S) },
			func(h *relHarness, d ReleaseDisposition) error { return orderClick("swap", d)(h) }},
		{"a changeover's RELEASE at one position", "evac", partChange, node},
		{"a changeover's RELEASE at every position", "evac", partChange, func(h *relHarness, d ReleaseDisposition) error {
			res, err := h.eng.ReleaseChangeoverWait(h.processID, d)
			if err == nil && len(res.Held) > 0 {
				return release.NewHeldError(res.HeldGate, res.Held)
			}
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			testutil.MustNoErr(t, coreDown(h), "Core away")
			_ = c.press(h, pressedBy(dispPartial(12), "first"))
			kept := map[string]string{}
			for _, l := range h.legs {
				if kept[l.name] = h.order(l.name).ReleaseIntent; kept[l.name] == "" {
					t.Fatalf("fixture: the first RELEASE left %s with no intent", l.name)
				}
				o := h.order(l.name)
				offers, refused := h.eng.stationService.OrderReleaseOffers([]storeorders.Order{*o})
				if !o.ReleaseWaits || offers[o.ID] != nil || !keptSays.MatchString(refused[o.ID]) {
					t.Errorf("the Orders page's row of %s: waits %v, offers %+v, says %q; want its RELEASE dead with the first press's words",
						l.name, o.ReleaseWaits, offers[o.ID], refused[o.ID])
				}
			}

			err := c.press(h, pressedBy(dispEmpty, "second"))

			var held *release.HeldError
			if !errors.As(err, &held) || !keptSays.MatchString(err.Error()) {
				t.Errorf("the second RELEASE is answered %v, want a notice of when the first was pressed and what it waits on", err)
			}
			for _, l := range h.legs {
				if got := h.order(l.name).ReleaseIntent; got != kept[l.name] {
					t.Errorf("%s: the second RELEASE rewrote the first:\n was %s\n is  %s", l.name, kept[l.name], got)
				}
			}
			h.mark()
			testutil.MustNoErr(t, seq(coreBack, floor)(h), "Core back")
			rel := h.releaseEnvelopes()[c.lifts]
			if len(rel) != 1 || rel[0].RemainingUOP == nil || *rel[0].RemainingUOP != 12 {
				t.Errorf("once Core answers %s goes with %+v, want the 12 of the first RELEASE", c.lifts, rel)
			}
		})
	}
}

// TestRelease_ASecondPressRunsNoPaperwork: a produce line's bin is declared at
// the first RELEASE. Three parts counted while it is held are not declared by a
// second press: they are when the bin goes.
func TestRelease_ASecondPressRunsNoPaperwork(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	atCount(0, pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged))(h)
	testutil.MustNoErr(t, seq(coreDown, held(pairClick(dispEmpty)), ticks(3), remarks, held(pairClick(dispEmpty)))(h), "two RELEASEs, three parts between them")
	if ingest, _ := h.paperworkSinceMark(); ingest != 0 {
		t.Errorf("the second RELEASE declared the bin: %d ingest, want none until it goes", ingest)
	}
	testutil.MustNoErr(t, seq(remarks, coreBack, floor)(h), "Core back")
	if ingest, _ := h.paperworkSinceMark(); ingest != 1 {
		t.Errorf("the bin went with %d ingest, want 1", ingest)
	}
}

// TestRelease_APressBesideAKeptOneReleasesTheOtherRobot: the evac's own RELEASE
// was pressed (the Orders page), and is held. The supply stands there
// now, unpressed: the tile still invites the tap, which releases the supply and
// leaves the evac its first answer. With both pressed it invites none.
func TestRelease_APressBesideAKeptOneReleasesTheOtherRobot(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume},
		"evac", protocol.StatusStaged, "supply", protocol.StatusDispatched)(h)
	testutil.MustNoErr(t, seq(coreDown, held(orderClick("evac", pressedBy(dispPartial(12), "first"))), stagesAt("supply", 0))(h), "the evac's RELEASE, then the supply")
	kept := h.order("evac").ReleaseIntent
	if h.order("supply").ReleaseIntent != "" {
		t.Fatal("fixture: the first RELEASE was to leave the supply unpressed")
	}
	invites := func(want bool, when string) {
		t.Helper()
		ready, err := h.eng.stationService.NodeSwapReady(h.nodeID)
		testutil.MustNoErr(t, err, "NodeSwapReady")
		if ready != want {
			t.Errorf("%s the tile invites the tap: %v, want %v", when, ready, want)
		}
	}
	invites(true, "with the supply unpressed")

	testutil.MustNoErr(t, held(pairClick(pressedBy(dispEmpty, "second")))(h), "the second RELEASE")

	if got := h.order("evac").ReleaseIntent; got != kept {
		t.Errorf("the second RELEASE rewrote the evac's:\n was %s\n is  %s", kept, got)
	}
	if got := pSupplyPressedBy(h)[0]; got != "supply-pressed-by=second" {
		t.Errorf("the supply's RELEASE reads %s, want the second press's", got)
	}
	invites(false, "with both pressed")
	h.mark()
	testutil.MustNoErr(t, seq(coreBack, floor, lifts("evac", fxPress))(h), "Core back")
	if got := h.releasedSinceMark(); len(got) != 2 {
		t.Errorf("once Core answers %v went, want both robots", got)
	}
}

// TestRelease_AKeptOnesLegCanBeCancelled: a robot whose RELEASE is held can be
// called off: the cancel goes to Core, and the RELEASE does not while Core has it.
func TestRelease_AKeptOnesLegCanBeCancelled(t *testing.T) {
	t.Parallel()
	h := versionedPairAtItsWaits(t)
	testutil.MustNoErr(t, seq(coreDown, held(pairClick(dispPartial(12))), remarks)(h), "the held RELEASE")
	testutil.MustNoErr(t, h.eng.orderMgr.CancelOrder(h.leg("evac")), "cancel")
	cancels := 0
	for _, m := range h.sinceMark() {
		if m.MsgType == protocol.TypeOrderCancel {
			cancels++
		}
	}
	if o := h.order("evac"); cancels != 1 || !o.CancelSent {
		t.Errorf("the cancel queued %d order.cancel, cancel_sent %v; want 1, true", cancels, o.CancelSent)
	}
	testutil.MustNoErr(t, seq(coreBack, floor)(h), "Core back")
	if got := h.releasedSinceMark(); len(got) != 0 {
		t.Errorf("released %v while the cancel is out, want none", got)
	}
}

// TestRelease_OneNobodyPressedStillInvitesTheTap: the Edge's own release of an
// order it created, held at its wait, is no press: RELEASE is still offered.
func TestRelease_OneNobodyPressedStillInvitesTheTap(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		in   release.Intent
	}{
		{"the station's own order", release.Intent{System: true, Origin: release.OriginCreation}},
		{"a changeover's START, standing", release.Intent{Standing: true, Origin: release.OriginCreation, CalledBy: "operator"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})(h)
			testutil.MustNoErr(t, seq(coreDown, stagesAt("evac", 0), stagesAt("supply", 0))(h), "both robots parked")
			for _, l := range h.legs {
				raw, err := c.in.Encode()
				testutil.MustNoErr(t, err, "encode")
				testutil.MustNoErr(t, h.db.SetOrderReleaseIntent(l.id, raw), "the intent")
			}
			if ready, err := h.eng.stationService.NodeSwapReady(h.nodeID); err != nil || !ready {
				t.Errorf("the tile invites the tap: %v (%v), want true", ready, err)
			}
			testutil.MustNoErr(t, held(pairClick(pressedBy(dispEmpty, "first")))(h), "the first person's RELEASE")
			if in, err := release.DecodeIntent(h.order("evac").ReleaseIntent); in == nil || in.CalledBy != "first" {
				t.Errorf("the evac's release is %+v (%v), want the person's", in, err)
			}
		})
	}
}

// TestRelease_AKeptPullTheReleaseNoLongerOffersIsRefused: a RELEASE that pulls
// parts is held, and a changeover takes the robot before it goes. No wait mends
// it, so it is refused and RELEASE is offered again.
func TestRelease_AKeptPullTheReleaseNoLongerOffersIsRefused(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	in := release.Intent{Origin: release.OriginStationPair, CalledBy: "operator", PressedAt: time.Now(),
		Choices: release.Choices{Mode: string(DispositionCaptureLineside), Captures: map[string]int{fxPart: 5}}}
	raw, err := in.Encode()
	testutil.MustNoErr(t, err, "encode")
	testutil.MustNoErr(t, h.db.SetOrderReleaseIntent(h.leg("evac"), raw), "the kept pull")
	if o := h.order("evac"); !o.ReleaseWaits {
		t.Fatalf("fixture: the evac reads %+v, want its release waiting", o)
	}

	testutil.MustNoErr(t, floor(h), "the worker's round")

	o := h.order("evac")
	if o.ReleaseIntent != "" || o.ReleaseWaits || o.ReleaseHeld != "RELEASE refused: this release pulls no parts: release without PULL PARTS" {
		t.Errorf("after the round: intent %q, waits %v, says %q; want none, false, and why it was refused", o.ReleaseIntent, o.ReleaseWaits, o.ReleaseHeld)
	}
}

// TestRelease_OneThatFailsToGoSaysWhy: a kept release whose write fails at every
// round stays with the worker, and the tile says why.
func TestRelease_OneThatFailsToGoSaysWhy(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	h.singleRobot(protocol.ClaimRoleConsume)
	statuses(h, "swap", protocol.StatusStaged)
	h.counter.SetFault(func(query string) error {
		if strings.Contains(query, "INSERT INTO outbox") {
			return errors.New("disk I/O error")
		}
		return nil
	})
	if err := orderClick("swap", dispPartial(12))(h); err == nil {
		t.Fatal("fixture: the RELEASE's write was to fail")
	}
	for range 2 {
		testutil.MustNoErr(t, floor(h), "the worker's round")
		if o := h.order("swap"); !o.ReleaseWaits || !strings.Contains(o.ReleaseHeld, "disk I/O error") {
			t.Errorf("a release that fails to go: waits %v, says %q; want true and why", o.ReleaseWaits, o.ReleaseHeld)
		}
	}
	h.counter.SetFault(nil)
	h.mark()
	testutil.MustNoErr(t, floor(h), "the worker's round")
	if o := h.order("swap"); len(h.releasedSinceMark()) != 1 || o.ReleaseHeld != "" {
		t.Errorf("once the write is taken: released %v, says %q; want the robot gone and nothing said", h.releasedSinceMark(), o.ReleaseHeld)
	}
}
