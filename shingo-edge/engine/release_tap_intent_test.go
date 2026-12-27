package engine

// release_tap_intent_test.go — the RELEASE tap on a leg whose status is Core's
// versioned word is an intent, not a status (orders.Manager.
// ReleaseOrderWithDisposition): the leg stays staged with its release sent
// until Core says its robot moves, and every reader of "released" reads that
// sent intent (release.ReleasedFromWait): the act's point, the board's order
// JSON, swap-ready. A Core rejection clears the intent, puts a changeover
// position's task back and offers RELEASE again; a release Core holds while the fleet settles it stays out until Core
// hands it back. An older Core's leg (version 0) still moves to in_transit at
// the tap (orders/status_mirror_pin_test.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/release"
)

// versionedPairAtItsWaits is the second-release pin's two-robot consume swap
// (secondReleaseWorld: 20 on the bin) with both legs at Core's word, staged at
// version 2, and parked at their station wait 0.
func versionedPairAtItsWaits(t *testing.T) *relHarness {
	t.Helper()
	h := secondReleaseWorld(t, protocol.SwapModeTwoRobot, 20)
	for _, leg := range []string{"evac", "supply"} {
		coreWord(h.handler, h.order(leg).UUID, protocol.StatusStaged, 2)
		h.coreStagesAt(leg, 0)
		if o := h.order(leg); o.Status != protocol.StatusStaged || o.CoreVersion != 2 || o.StationWait == nil ||
			*o.StationWait != 0 || o.WaitKind != protocol.WaitKindStation {
			t.Fatalf("fixture: %s reads %s at version %d, wait %v %q; want staged at 2, station wait 0",
				leg, o.Status, o.CoreVersion, o.StationWait, o.WaitKind)
		}
	}
	return h
}

// legTrail is the bus trail of the harness's legs, by name.
func legTrail(h *relHarness) *busTrail {
	names := map[int64]string{}
	for _, l := range h.legs {
		names[l.id] = l.name
	}
	return trailOf(h.eng, names)
}

// pointOf is the act's point for a leg: release.PointOf over its row and the
// waits its plan holds.
func pointOf(t *testing.T, h *relHarness, leg string) release.StaticPoint {
	t.Helper()
	o := h.order(leg)
	in, err := release.DecodeIntent(o.ReleaseIntent)
	testutil.MustNoErr(t, err, "decode "+leg+"'s intent")
	facts, err := release.DecodeFacts(o.ReleaseFacts)
	testutil.MustNoErr(t, err, "decode "+leg+"'s facts")
	return release.PointOf(o.Status, o.StationWait, o.WaitKind, in, facts.Purposes)
}

// board is the station board's tile for the harness's node as the glass reads
// it: swap_ready, and each leg's release_sent from the tile's JSON ("-" when
// the key is absent).
func board(t *testing.T, h *relHarness) (swapReady bool, releaseSent map[string]string) {
	t.Helper()
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(t, err, "BuildView")
	names := map[int64]string{}
	for _, l := range h.legs {
		names[l.id] = l.name
	}
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID != h.nodeID {
			continue
		}
		raw, err := json.Marshal(view.Nodes[i])
		testutil.MustNoErr(t, err, "marshal the tile")
		var tile struct {
			SwapReady bool             `json:"swap_ready"`
			Orders    []map[string]any `json:"orders"`
		}
		testutil.MustNoErr(t, json.Unmarshal(raw, &tile), "decode the tile")
		releaseSent = map[string]string{}
		for _, o := range tile.Orders {
			id, _ := o["id"].(float64)
			v := "-"
			if sent, ok := o["release_sent"]; ok {
				v = strings.TrimSpace(strings.ToLower(jsonText(t, sent)))
			}
			releaseSent[names[int64(id)]] = v
		}
		return tile.SwapReady, releaseSent
	}
	t.Fatalf("the board has no tile for node %d", h.nodeID)
	return false, nil
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal the board's release_sent")
	return string(raw)
}

func expectBoard(t *testing.T, h *relHarness, step string, wantReady bool, want map[string]string) {
	t.Helper()
	ready, sent := board(t, h)
	if ready != wantReady {
		t.Errorf("%s: the tile's swap_ready is %v, want %v", step, ready, wantReady)
	}
	for leg, w := range want {
		if sent[leg] != w {
			t.Errorf("%s: %s's release_sent on the board is %s, want %s", step, leg, sent[leg], w)
		}
	}
}

// TestVersionedRelease_TheTapLeavesTheLegStagedWithItsReleaseSent: the pair's
// RELEASE on two legs Core holds staged at version 2. Each leg gets its one
// order.release for wait 0 and its intent's sent_at, and a history row
// "released from staging" that moves nothing (staged->staged); the board is
// nudged for each, no status event fires, and the legs read staged. The board
// then reads each released (release_sent) and the pair not ready, the act's
// point is past the wait (Driving at 1), and a second press at the last wait
// is refused as released already. Core's in_transit at version 3 is the robot
// moving: the leg moves, and release_sent goes.
func TestVersionedRelease_TheTapLeavesTheLegStagedWithItsReleaseSent(t *testing.T) {
	t.Parallel()
	h := versionedPairAtItsWaits(t)
	expectBoard(t, h, "before the tap", true, map[string]string{"evac": "-", "supply": "-"})
	if p := pointOf(t, h, "evac"); !p.AtWait || p.Driving || p.Ordinal != 0 {
		t.Errorf("before the tap the evac's point is %+v, want at its wait 0", p)
	}
	trail := legTrail(h)
	h.mark()

	err := h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20))
	if got, want := h.outcome(err), "ok | evac=staged supply=staged | rel=evac,supply | ingest=0 capred=-20"; got != want {
		t.Errorf("the tap:\n got  %q\n want %q", got, want)
	}
	trail.expect(t, "the tap", "evac touched", "supply touched")
	expectRows(t, "intents after the tap", pIntents(h), []string{"intent:evac=sent@0", "intent:supply=sent@0"})
	for leg, rels := range h.releaseEnvelopes() {
		if len(rels) != 1 || rels[0].StationWait == nil || *rels[0].StationWait != 0 || rels[0].CalledBy != "operator" {
			t.Errorf("%s's order.release rows %+v, want one for wait 0 by operator", leg, rels)
		}
	}
	for _, leg := range []string{"evac", "supply"} {
		o := h.order(leg)
		in, err := release.DecodeIntent(o.ReleaseIntent)
		testutil.MustNoErr(t, err, "decode "+leg+"'s intent")
		if o.Status != protocol.StatusStaged || o.CoreVersion != 2 || !o.ReleaseSent || in == nil || in.SentAt == "" {
			t.Errorf("after the tap %s reads %s at version %d, release_sent %v, intent %q; want staged at 2, sent, sent_at stamped",
				leg, o.Status, o.CoreVersion, o.ReleaseSent, o.ReleaseIntent)
		}
		expectRows(t, leg+"'s history", orderHistory(t, h.db, h.leg(leg)), []string{
			"pending->submitted: auto-submitted at creation",
			"staged->staged: released from staging",
		})
	}
	expectBoard(t, h, "after the tap", false, map[string]string{"evac": "true", "supply": "true"})
	if p := pointOf(t, h, "evac"); p.AtWait || !p.Driving || p.Ordinal != 1 || p.HasWait || p.NoWaits {
		t.Errorf("after the tap the evac's point is %+v, want Driving to ordinal 1, past its last wait", p)
	}

	// The second press at its last wait: released already, and nothing goes.
	h.mark()
	err = h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPartial(20))
	if err == nil || !strings.Contains(err.Error(), "was released already") {
		t.Errorf("a second press of the released evac returned %v, want it refused as released already", err)
	}
	if got, want := h.outcome(err), "refuse:released | evac=staged supply=staged | rel=- | ingest=0 capred=0"; got != want {
		t.Errorf("the second press:\n got  %q\n want %q", got, want)
	}
	trail.expect(t, "the second press")

	// Core's in_transit at a newer version: the robot moves.
	coreWord(h.handler, h.order("evac").UUID, protocol.StatusInTransit, 3)
	if o := h.order("evac"); o.Status != protocol.StatusInTransit || o.CoreVersion != 3 || o.ReleaseSent {
		t.Errorf("after Core's in_transit the evac reads %s at version %d, release_sent %v; want in_transit at 3, not sent",
			o.Status, o.CoreVersion, o.ReleaseSent)
	}
	trail.expect(t, "in_transit v3", "evac staged->in_transit")
	expectRows(t, "the evac's history after in_transit", orderHistory(t, h.db, h.leg("evac")), []string{
		"pending->submitted: auto-submitted at creation",
		"staged->staged: released from staging",
		"staged->in_transit: core: in_transit (version 3)",
	})
	expectBoard(t, h, "after the evac moves", false, map[string]string{"evac": "-", "supply": "true"})
	if p := pointOf(t, h, "evac"); p.AtWait || !p.Driving || p.Ordinal != 1 {
		t.Errorf("after the evac moves its point is %+v, want Driving to ordinal 1", p)
	}
}

// TestVersionedRelease_CoresRejectionOffersReleaseAgain: the tap wrote no
// status, so Core's rejection of a versioned leg's release keys on the intent
// it sent. order.error invalid_state clears it and writes Core's sentence for
// the chip, the leg still staged: RELEASE is offered again (the point at its
// wait, release_sent gone, the pair ready). A rejection with no release sent,
// none at all or one still held, changes nothing. manifest_sync_failed clears
// the intent and writes its sentence, and writes no status either.
func TestVersionedRelease_CoresRejectionOffersReleaseAgain(t *testing.T) {
	t.Parallel()
	const invalidState = "RELEASE refused: stub: Core refused (invalid_state)"
	tapped := func(t *testing.T) (*relHarness, *busTrail) {
		t.Helper()
		h := versionedPairAtItsWaits(t)
		testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
		trail := legTrail(h)
		h.mark()
		return h, trail
	}
	// rejectedAtItsWait: the evac is back at its wait with the sentence on its
	// chip, its history the tap's row alone; the supply keeps its release.
	rejectedAtItsWait := func(t *testing.T, h *relHarness, step, sentence string) {
		t.Helper()
		o := h.order("evac")
		if o.Status != protocol.StatusStaged || o.CoreVersion != 2 || o.ReleaseIntent != "" || o.ReleaseHeld != sentence || o.ReleaseSent {
			t.Errorf("%s: the evac reads %s at version %d, intent %q, chip %q, release_sent %v; want staged at 2, no intent, chip %q",
				step, o.Status, o.CoreVersion, o.ReleaseIntent, o.ReleaseHeld, o.ReleaseSent, sentence)
		}
		if p := pointOf(t, h, "evac"); !p.AtWait || p.Driving || p.Ordinal != 0 {
			t.Errorf("%s: the evac's point is %+v, want at its wait 0", step, p)
		}
		expectRows(t, step+": the evac's history", orderHistory(t, h.db, h.leg("evac")), []string{
			"pending->submitted: auto-submitted at creation",
			"staged->staged: released from staging",
		})
		expectRows(t, step+": intents", pIntents(h), []string{"intent:evac=-", "intent:supply=sent@0"})
		expectBoard(t, h, step, true, map[string]string{"evac": "-", "supply": "true"})
		if rel := h.releasedSinceMark(); len(rel) != 0 {
			t.Errorf("%s: released %v, want nothing sent", step, rel)
		}
	}

	t.Run("invalid_state after the tap", func(t *testing.T) {
		t.Parallel()
		h, trail := tapped(t)
		h.coreRefuses("evac", "invalid_state")
		trail.expect(t, "invalid_state", "evac touched")
		rejectedAtItsWait(t, h, "invalid_state", invalidState)

		// Again, with no release out now: a stray fan-out.
		h.coreRefuses("evac", "invalid_state")
		trail.expect(t, "invalid_state again")
		rejectedAtItsWait(t, h, "invalid_state again", invalidState)
	})

	t.Run("manifest_sync_failed after the tap", func(t *testing.T) {
		t.Parallel()
		h, trail := tapped(t)
		h.coreRefuses("evac", "manifest_sync_failed")
		trail.expect(t, "manifest_sync_failed", "evac touched")
		rejectedAtItsWait(t, h, "manifest_sync_failed",
			"RELEASE refused: Core could not set the bin's parts: stub: Core refused (manifest_sync_failed)")
	})

	t.Run("invalid_state with no release sent", func(t *testing.T) {
		t.Parallel()
		h := versionedPairAtItsWaits(t)
		trail := legTrail(h)
		h.mark()
		h.coreRefuses("evac", "invalid_state")
		trail.expect(t, "invalid_state, no intent")
		if o := h.order("evac"); o.Status != protocol.StatusStaged || o.CoreVersion != 2 || o.ReleaseIntent != "" || o.ReleaseHeld != "" {
			t.Errorf("the evac reads %s at version %d, intent %q, chip %q; want staged at 2, untouched",
				o.Status, o.CoreVersion, o.ReleaseIntent, o.ReleaseHeld)
		}
		expectRows(t, "the evac's history", orderHistory(t, h.db, h.leg("evac")), []string{
			"pending->submitted: auto-submitted at creation",
		})
	})

	t.Run("invalid_state for a release still held", func(t *testing.T) {
		t.Parallel()
		// The click remembers a supply still driving to its wait (G1): its
		// intent is held, not sent.
		h := newRelHarness(t)
		h.steadyPair(pairSpec{mode: protocol.SwapModeTwoRobot})
		coreWord(h.handler, h.order("evac").UUID, protocol.StatusStaged, 2)
		h.coreStagesAt("evac", 0)
		coreWord(h.handler, h.order("supply").UUID, protocol.StatusDispatched, 2)
		testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispEmpty), "the pair click")
		expectRows(t, "intents after the click", pIntents(h), []string{"intent:evac=sent@0", "intent:supply=held@0"})
		before := h.order("supply")
		history := orderHistory(t, h.db, h.leg("supply"))
		trail := legTrail(h)
		h.mark()

		h.coreRefuses("supply", "invalid_state")
		trail.expect(t, "invalid_state on the held supply")
		after := h.order("supply")
		if after.Status != before.Status || after.CoreVersion != before.CoreVersion ||
			after.ReleaseIntent != before.ReleaseIntent || after.ReleaseHeld != before.ReleaseHeld {
			t.Errorf("the held supply moved: %s at %d, intent %q, chip %q; want %s at %d, intent %q, chip %q",
				after.Status, after.CoreVersion, after.ReleaseIntent, after.ReleaseHeld,
				before.Status, before.CoreVersion, before.ReleaseIntent, before.ReleaseHeld)
		}
		expectRows(t, "the supply's history", orderHistory(t, h.db, h.leg("supply")), history)
	})
}

// releaseEnvOf is the envelope id of the order.release queued since mark for
// leg.
func releaseEnvOf(t *testing.T, h *relHarness, leg string) string {
	t.Helper()
	uuid := h.order(leg).UUID
	for _, m := range h.sinceMark() {
		if m.MsgType != protocol.TypeOrderRelease {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode the release's envelope")
		if decodeOrderRelease(t, m).OrderUUID == uuid {
			return env.ID
		}
	}
	t.Fatalf("no order.release for %s since the mark", leg)
	return ""
}

// tileOrder is leg's order on the station board's tile, and the tile's release
// sentence (release_press), as the glass reads them.
func tileOrder(t *testing.T, h *relHarness, leg string) (order map[string]any, chip string) {
	t.Helper()
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(t, err, "BuildView")
	for i := range view.Nodes {
		raw, err := json.Marshal(view.Nodes[i])
		testutil.MustNoErr(t, err, "marshal the tile")
		var tile struct {
			Orders []map[string]any `json:"orders"`
			Press  domain.TilePress `json:"release_press"`
		}
		testutil.MustNoErr(t, json.Unmarshal(raw, &tile), "decode the tile")
		for _, o := range tile.Orders {
			if id, _ := o["id"].(float64); int64(id) == h.leg(leg) {
				return o, tile.Press.Text
			}
		}
	}
	t.Fatalf("the board carries no order for %s", leg)
	return nil, ""
}

// TestVersionedRelease_CoreHoldsAnUnsettledRelease: every release asks Core to
// hold it when the fleet does not answer (HoldUnsettled) and records its
// envelope. Core's settle reply to it keeps the release out, unsettled: the
// leg stays at its station wait, released, the tile says it waits on the robot
// system, nothing is sent again, and the leg can be cancelled. Core's
// hand-back, the invalid_state answering the same envelope, rolls the release
// back with the sentence saying why, which the position's panel says beside
// the RELEASE offered again. A hold or a refusal naming another envelope
// changes nothing.
func TestVersionedRelease_CoreHoldsAnUnsettledRelease(t *testing.T) {
	t.Parallel()
	const handBack = "the robot system did not say within 5 minutes whether it took the release, so Core " +
		"stopped asking and sent nothing twice"
	tapped := func(t *testing.T) (*relHarness, string) {
		t.Helper()
		h := versionedPairAtItsWaits(t)
		h.mark()
		testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
		for leg, rels := range h.releaseEnvelopes() {
			for _, r := range rels {
				if !r.HoldUnsettled {
					t.Errorf("%s's release does not ask Core to hold it (hold_unsettled)", leg)
				}
			}
		}
		env := releaseEnvOf(t, h, "evac")
		if in, err := release.DecodeIntent(h.order("evac").ReleaseIntent); err != nil || in == nil || in.Env != env {
			t.Fatalf("the evac's intent is %+v (%v), want it to record the release's envelope %s", in, err, env)
		}
		h.mark()
		return h, env
	}
	hold := func(h *relHarness, corID string) {
		h.handler.HandleOrderStaged(&protocol.Envelope{CorID: corID}, &protocol.OrderStaged{OrderUUID: h.order("evac").UUID,
			Detail: "held by Core until the fleet says whether it took the release", WaitKind: protocol.WaitKindSettle})
	}
	refuse := func(h *relHarness, corID string) {
		h.handler.HandleOrderError(&protocol.Envelope{CorID: corID}, &protocol.OrderError{OrderUUID: h.order("evac").UUID,
			ErrorCode: "invalid_state", Detail: handBack})
	}
	tapRows := []string{"pending->submitted: auto-submitted at creation", "staged->staged: released from staging"}
	holdRow := "staged->staged: Core holds the release until the robot system says whether it took it"

	t.Run("Core holds it", func(t *testing.T) {
		t.Parallel()
		h, env := tapped(t)
		trail := legTrail(h)
		hold(h, env)
		trail.expect(t, "the hold", "evac touched")
		o := h.order("evac")
		if o.Status != protocol.StatusStaged || o.CoreVersion != 2 || !o.ReleaseSent || !o.ReleaseUnsettled ||
			o.StationWait == nil || *o.StationWait != 0 || o.WaitKind != protocol.WaitKindStation {
			t.Errorf("held, the evac reads %s at version %d, sent %v, unsettled %v, wait %v %q; want staged at 2, "+
				"sent and unsettled at station wait 0", o.Status, o.CoreVersion, o.ReleaseSent, o.ReleaseUnsettled,
				o.StationWait, o.WaitKind)
		}
		expectRows(t, "intents", pIntents(h), []string{"intent:evac=sent@0", "intent:supply=sent@0"})
		expectRows(t, "the evac's history", orderHistory(t, h.db, h.leg("evac")), append(tapRows, holdRow))
		if tile, chip := tileOrder(t, h, "evac"); tile["release_unsettled"] != true || tile["release_sent"] != true ||
			chip != "" {
			t.Errorf("the evac on the tile is %v with chip %q, want release_sent and release_unsettled, no chip", tile, chip)
		}
		if rel := h.releasedSinceMark(); len(rel) != 0 {
			t.Errorf("released %v while Core holds it, want nothing sent", rel)
		}

		held := h.order("evac").ReleaseIntent
		err := h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPartial(20))
		if err == nil || !strings.Contains(err.Error(), "was released already") {
			t.Errorf("a second press of the held evac returned %v, want it refused as released already", err)
		}
		if o := h.order("evac"); o.ReleaseIntent != held || !o.ReleaseUnsettled {
			t.Errorf("a second press rewrote the held release's intent:\n got  %s\n want %s", o.ReleaseIntent, held)
		}

		h.mark()
		testutil.MustNoErr(t, h.eng.orderMgr.CancelOrder(h.leg("evac")), "the cancel while Core holds it")
		cancels := 0
		for _, m := range h.sinceMark() {
			if m.MsgType == protocol.TypeOrderCancel {
				cancels++
			}
		}
		if o := h.order("evac"); cancels != 1 || !o.CancelSent {
			t.Errorf("the cancel while Core holds the release queued %d order.cancel, cancel_sent %v; want 1, true",
				cancels, o.CancelSent)
		}
	})

	t.Run("Core hands it back", func(t *testing.T) {
		t.Parallel()
		h, env := tapped(t)
		hold(h, env)
		trail := legTrail(h)
		h.mark()
		refuse(h, env)
		trail.expect(t, "the hand-back", "evac touched")
		said := release.HandedBack(handBack)
		o := h.order("evac")
		if o.Status != protocol.StatusStaged || o.ReleaseIntent != "" || o.ReleaseSent || o.ReleaseUnsettled ||
			o.ReleaseHeld != said {
			t.Errorf("handed back, the evac reads %s, intent %q, sent %v, unsettled %v, held %q; want staged, no "+
				"intent, the sentence %q", o.Status, o.ReleaseIntent, o.ReleaseSent, o.ReleaseUnsettled, o.ReleaseHeld, said)
		}
		if p := pointOf(t, h, "evac"); !p.AtWait || p.Driving || p.Ordinal != 0 {
			t.Errorf("handed back, the evac's point is %+v, want at its wait 0: RELEASE offered", p)
		}
		if tile, chip := tileOrder(t, h, "evac"); chip != said || tile["release_sent"] != nil {
			t.Errorf("the evac on the tile is %v with chip %q, want no release_sent and the chip %q", tile, chip, said)
		}
		expectRows(t, "the evac's history", orderHistory(t, h.db, h.leg("evac")),
			append(tapRows, holdRow, "staged->staged: "+said))
		if rel := h.releasedSinceMark(); len(rel) != 0 {
			t.Errorf("the hand-back released %v, want nothing sent", rel)
		}
	})

	t.Run("a hold or a refusal naming another envelope changes nothing", func(t *testing.T) {
		t.Parallel()
		h, _ := tapped(t)
		before := h.order("evac")
		trail := legTrail(h)
		hold(h, "env-an-earlier-release")
		refuse(h, "env-an-earlier-release")
		trail.expect(t, "replies to another envelope")
		after := h.order("evac")
		if after.ReleaseIntent != before.ReleaseIntent || after.ReleaseHeld != "" || !after.ReleaseSent ||
			after.ReleaseUnsettled {
			t.Errorf("replies to another envelope moved the evac: intent %q (was %q), chip %q, sent %v, unsettled %v",
				after.ReleaseIntent, before.ReleaseIntent, after.ReleaseHeld, after.ReleaseSent, after.ReleaseUnsettled)
		}
	})
}

// TestVersionedRelease_ARestageAfterARestartResendsForTheCartItCaptured pins
// that a release Core staged again at the wait it went out for (its fleet
// refused the segment) is re-sent for the cart its first send captured
// against, by an Edge restarted since and not yet holding the bins copy: the
// seat and the release's paperwork are left as the first send left them, and
// the re-sent release declares what the first declared.
func TestVersionedRelease_ARestageAfterARestartResendsForTheCartItCaptured(t *testing.T) {
	t.Parallel()
	h := versionedPairAtItsWaits(t)
	h.mark()
	testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPull(20)), "the press")
	first := releaseSinceMark(t, h, "evac")

	h.restart()
	if h.eng.copies.Bins() != nil {
		t.Fatal("fixture: the restarted Edge holds a bins copy before Core sent one")
	}
	// Each table's rows as the run-twice census dumps them, a cell a word.
	table := func(name string) string {
		return strings.ReplaceAll(strings.Join(dumpEdgeTable(t, h.db.DB, name, nil), "\n"), twiceSep, " ")
	}
	seatBefore, paperworkBefore := table("process_node_runtime_states"), table("release_paperwork")
	h.mark()
	h.coreStagesAt("evac", 0) // Core's own: no copy of an earlier notice
	resend := releaseSinceMark(t, h, "evac")

	if after := table("process_node_runtime_states"); after != seatBefore {
		t.Errorf("the re-sent release wrote the seat:\n  before %s\n  after  %s", seatBefore, after)
	}
	if after := table("release_paperwork"); after != paperworkBefore {
		t.Errorf("the re-sent release rewrote its paperwork:\n  before %s\n  after  %s", paperworkBefore, after)
	}
	if declared := func(r protocol.OrderRelease) string {
		if r.RemainingUOP == nil {
			return "no count"
		}
		return fmt.Sprintf("count %d", *r.RemainingUOP)
	}; declared(resend) != declared(first) {
		t.Errorf("the re-sent release declares %s, the first declared %s", declared(resend), declared(first))
	}
}

// reconciled is Core's answer to the station's ask about the evac: it holds the
// leg in status at version.
func reconciled(h *relHarness, status protocol.Status, version int64) {
	h.eng.HandleOrderStatusSnapshots([]protocol.OrderStatusSnapshot{{
		OrderUUID: h.order("evac").UUID, Found: true, Status: string(status), Version: version}})
}

// releaseIsOld puts the evac's sent release past an ask's whole life.
func releaseIsOld(t *testing.T, h *relHarness) {
	t.Helper()
	_, err := h.db.DB.Exec(`UPDATE orders SET release_intent = json_set(release_intent, '$.sent_at', ?) WHERE id = ?`,
		clock.Now().Add(-2*cancelLife).UTC().Format(time.RFC3339Nano), h.leg("evac"))
	testutil.MustNoErr(t, err, "age the release")
}

// cancelLife is the age an unanswered cancel, and a release, is sent again at.
const cancelLife = protocol.AskTTL + 10*time.Second

// TestVersionedRelease_ALostReleaseIsSentAgain: a RELEASE is out and Core,
// asked about the leg, still holds it staged at the wait it was released from,
// longer than a message can be on its way: Core never got it, and nobody can
// press again, since the board reads it released. It is sent again for the
// same wait, each time Core says so. One Core took (the leg moves, or stands
// at a later wait), one Core holds while it settles, one the station has since
// asked to cancel and one still young are not; nor is it on a live tell.
func TestVersionedRelease_ALostReleaseIsSentAgain(t *testing.T) {
	t.Parallel()
	staged := func(h *relHarness) { reconciled(h, protocol.StatusStaged, 2) }
	for _, c := range []struct {
		name  string
		young bool
		since func(t *testing.T, h *relHarness) // what happened after the tap
		word  func(h *relHarness)
		want  []string
	}{
		{name: "Core still holds it at the wait", word: staged, want: []string{"evac"}},
		{name: "a release still on its way", young: true, word: staged},
		{name: "a live tell at the wait", word: func(h *relHarness) {
			coreWord(h.handler, h.order("evac").UUID, protocol.StatusStaged, 3)
		}},
		{name: "Core took it: the robot moves", word: func(h *relHarness) { reconciled(h, protocol.StatusInTransit, 3) }},
		{name: "Core took it: the robot stands at a later wait", since: func(t *testing.T, h *relHarness) {
			coreWord(h.handler, h.order("evac").UUID, protocol.StatusInTransit, 3)
			coreWord(h.handler, h.order("evac").UUID, protocol.StatusStaged, 4)
			h.coreStagesAt("evac", 1)
		}, word: func(h *relHarness) { reconciled(h, protocol.StatusStaged, 4) }},
		{name: "Core holds it while the fleet settles it", since: func(t *testing.T, h *relHarness) {
			o := h.order("evac")
			in, err := release.DecodeIntent(o.ReleaseIntent)
			testutil.MustNoErr(t, err, "decode the intent")
			h.handler.HandleOrderStaged(&protocol.Envelope{CorID: in.Env}, &protocol.OrderStaged{OrderUUID: o.UUID,
				Detail: "held", WaitKind: protocol.WaitKindSettle})
			if o := h.order("evac"); !o.ReleaseUnsettled {
				t.Fatalf("fixture: the evac's intent is %s, want it held by Core", o.ReleaseIntent)
			}
		}, word: staged},
		{name: "Core's changeover act sends it home", since: func(t *testing.T, h *relHarness) {
			testutil.MustNoErr(t, h.db.MarkOrderSentHome(h.order("evac").UUID), "Core sends it home")
		}, word: staged},
		{name: "the station has asked to cancel it", since: func(t *testing.T, h *relHarness) {
			testutil.MustNoErr(t, h.eng.orderMgr.CancelOrderWithReason(h.leg("evac"), "cancelled by operator"), "CANCEL")
		}, word: staged},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := versionedPairAtItsWaits(t)
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPull(20)), "the tap")
			if c.since != nil {
				c.since(t, h)
			}
			if !c.young && h.order("evac").ReleaseIntent != "" {
				releaseIsOld(t, h)
			}
			h.mark()
			c.word(h)
			expectRows(t, "sent again", h.releasedSinceMark(), c.want)
			if c.want == nil {
				return
			}
			again := releaseSinceMark(t, h, "evac")
			if again.StationWait == nil || *again.StationWait != 0 || again.CalledBy != "operator" {
				t.Errorf("the copy is %+v, want the operator's, for wait 0", again)
			}
			if o := h.order("evac"); !o.ReleaseSent || o.Status != protocol.StatusStaged {
				t.Errorf("after the copy the evac reads %s, release_sent %v; want staged, sent", o.Status, o.ReleaseSent)
			}
			// The copy is a release like the first: young, then lost in its turn.
			h.mark()
			c.word(h)
			expectRows(t, "with the copy on its way", h.releasedSinceMark(), nil)
			releaseIsOld(t, h)
			c.word(h)
			expectRows(t, "with the copy lost too", h.releasedSinceMark(), c.want)
		})
	}
}

// TestVersionedRelease_ALostReleaseWaitsForItsGates: a lost release is a robot
// let go minutes after the press, so it is asked of the line again before it
// goes: a light curtain broken since holds it, says so on the board, and it
// goes by itself when the curtain clears.
func TestVersionedRelease_ALostReleaseWaitsForItsGates(t *testing.T) {
	t.Parallel()
	h := versionedPairAtItsWaits(t)
	h.armCurtain(curtainSafe)
	testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPull(20)), "the tap")
	releaseIsOld(t, h)
	h.wl.set(curtainLive)
	h.mark()

	reconciled(h, protocol.StatusStaged, 2)
	expectRows(t, "released into a broken curtain", h.releasedSinceMark(), nil)
	if o := h.order("evac"); o.ReleaseSent || !strings.Contains(o.ReleaseHeld, "curtain") {
		t.Errorf("held at the curtain the evac reads release_sent %v, chip %q; want not sent, the curtain named",
			o.ReleaseSent, o.ReleaseHeld)
	}

	h.wl.set(curtainSafe)
	testutil.MustNoErr(t, floor(h), "the intent worker's floor")
	expectRows(t, "released once the curtain clears", h.releasedSinceMark(), []string{"evac"})
}

// TestVersionedRelease_ACopyDeclaresWhatTheBinHoldsNow: a person sent the bin
// back with 15 in it, and the line drew 3 more while the release was out. The
// release goes again, lost or refused by the robot system, with the seat's 12:
// the 15 typed are already on the seat, and declared again they would put back
// the parts drawn since. A bin sent back empty is still sent back empty.
func TestVersionedRelease_ACopyDeclaresWhatTheBinHoldsNow(t *testing.T) {
	t.Parallel()
	for _, again := range []struct {
		name string
		do   func(t *testing.T, h *relHarness)
	}{
		{"lost", func(t *testing.T, h *relHarness) {
			releaseIsOld(t, h)
			reconciled(h, protocol.StatusStaged, 2)
		}},
		{"staged again at its wait", func(t *testing.T, h *relHarness) { h.coreStagesAt("evac", 0) }},
	} {
		for _, c := range []struct{ typed, drawn, want int }{{15, 3, 12}, {15, 0, 15}, {0, 0, 0}} {
			t.Run(fmt.Sprintf("%s, %d typed and %d drawn", again.name, c.typed, c.drawn), func(t *testing.T) {
				t.Parallel()
				h := versionedPairAtItsWaits(t)
				h.mark()
				testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPartial(c.typed)), "the tap")
				if first := releaseSinceMark(t, h, "evac"); first.RemainingUOP == nil || *first.RemainingUOP != c.typed {
					t.Fatalf("fixture: the release declares %v, want %d", first.RemainingUOP, c.typed)
				}
				style, err := h.db.GetActiveStyleID(h.processID)
				testutil.MustNoErr(t, err, "read the active style")
				if c.drawn > 0 {
					countStrokes(h.eng, CounterDeltaEvent{ProcessID: h.processID, StyleID: *style, Delta: int64(c.drawn)})
				}
				h.mark()
				again.do(t, h)
				if copied := releaseSinceMark(t, h, "evac"); copied.RemainingUOP == nil || *copied.RemainingUOP != c.want {
					t.Errorf("the copy declares %v, want %d", deref(copied.RemainingUOP), c.want)
				}
				rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
				testutil.MustNoErr(t, err, "the seat")
				if rt.RemainingUOPCached != c.want {
					t.Errorf("the seat reads %d after the copy, want %d", rt.RemainingUOPCached, c.want)
				}
			})
		}
	}
}

// releaseSinceMark is the order.release queued since mark for leg.
func releaseSinceMark(t *testing.T, h *relHarness, leg string) protocol.OrderRelease {
	t.Helper()
	uuid := h.order(leg).UUID
	for _, m := range h.sinceMark() {
		if m.MsgType == protocol.TypeOrderRelease {
			if r := decodeOrderRelease(t, m); r.OrderUUID == uuid {
				return r
			}
		}
	}
	t.Fatalf("no order.release for %s since the mark", leg)
	return protocol.OrderRelease{}
}

// TestVersionedRelease_WhatCoresRejectionPutsBack: once Core rejects a RELEASE
// (invalid_state) or hands back one it held while it settled, a changeover
// position's task the tap marked released goes back to its state before the tap
// (released lets the changeover cut over with the old bin on the line), and so
// does the count of a bin that still stands on its seat, which Core never took.
// What Core has taken, or a person has done, stands: the parts pulled and their
// ledger row, a produce bin's finalize, and a flip. The rejection writes those,
// the order row (TestVersionedRelease_CoresRejectionOffersReleaseAgain) and a
// hand-back's history row, nothing else. Each case lists the tables its tap
// wrote, so the rejection is shown to have had something to leave.
func TestVersionedRelease_WhatCoresRejectionPutsBack(t *testing.T) {
	t.Parallel()
	// atCoresWord puts each leg at Core's word, staged at version 2 and parked
	// at its station wait 0, as versionedPairAtItsWaits does.
	atCoresWord := func(h *relHarness, legs ...string) {
		h.t.Helper()
		for _, leg := range legs {
			coreWord(h.handler, h.order(leg).UUID, protocol.StatusStaged, 2)
			h.coreStagesAt(leg, 0)
		}
	}
	// changed names the tables whose rows differ between two dumps.
	changed := func(a, b map[string][]string) []string {
		var out []string
		for table, rows := range b {
			if strings.Join(rows, "\n") != strings.Join(a[table], "\n") {
				out = append(out, table)
			}
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		name    string
		build   func(t *testing.T) *relHarness
		tap     func(h *relHarness) error
		refused string
		// probe renders the Edge's own facts the tap wrote: wantProbe after
		// the tap, wantRefused after the rejection.
		probe       func(h *relHarness) string
		wantProbe   string
		wantRefused string
		// wantTapped is every table the tap wrote, and wantPutBack every one
		// the rejection wrote beside the order row and a hand-back's history.
		wantTapped  []string
		wantPutBack []string
	}{
		{
			name:    "consume two_robot pair, PULL PARTS 20",
			build:   versionedPairAtItsWaits,
			tap:     func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)) },
			refused: "evac",
			probe: func(h *relHarness) string {
				rec, err := h.db.GetReleaseCapture(h.leg("evac"))
				testutil.MustNoErr(h.t, err, "the evac's capture")
				captured := "-"
				if rec != nil {
					captured = fmt.Sprint(rec.Parts[fxPart])
				}
				return fmt.Sprintf("pile=%d %s captured=%s", h.pile(fxPart), uopOf(h), captured)
			},
			wantProbe:   "pile=20 uop=20 captured=20",
			wantRefused: "pile=20 uop=20 captured=20",
			wantTapped: []string{"inventory_delta_seq", "node_lineside_bucket", "order_history", "orders", "outbox",
				"release_paperwork", "station_log"},
		},
		{
			name: "produce two_robot pair, RELEASE EMPTY",
			build: func(t *testing.T) *relHarness {
				h := newRelHarness(t)
				h.steadyPair(pairSpec{mode: protocol.SwapModeTwoRobot})
				statuses(h, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)
				atCoresWord(h, "evac", "supply")
				return h
			},
			tap:     func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.nodeID, dispEmpty) },
			refused: "evac",
			probe: func(h *relHarness) string {
				shipped, err := h.db.ReleaseIngestShipped(h.leg("evac"))
				testutil.MustNoErr(h.t, err, "the evac's ingest")
				return fmt.Sprintf("%s %s ingest shipped=%v", uopOf(h), pBin(h)[0], shipped)
			},
			wantProbe:   "uop=0 bin=nil ingest shipped=true",
			wantRefused: "uop=0 bin=nil ingest shipped=true",
			wantTapped: []string{"order_history", "orders", "outbox", "process_node_runtime_states", "release_paperwork",
				"station_log"},
		},
		{
			name: "changeover, consume two_robot, the node's RELEASE EMPTY",
			build: func(t *testing.T) *relHarness {
				h := newRelHarness(t)
				h.coID = h.changeover(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})
				statuses(h, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)
				atCoresWord(h, "evac", "supply")
				return h
			},
			tap: func(h *relHarness) error {
				_, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, dispEmpty)
				return err
			},
			refused: "evac",
			probe: func(h *relHarness) string {
				task, err := h.db.GetChangeoverNodeTaskByNode(h.coID, h.nodeID)
				testutil.MustNoErr(h.t, err, "the front node's task")
				return fmt.Sprintf("task=%s %s", task.State, uopOf(h))
			},
			wantProbe:   "task=released uop=0",
			wantRefused: "task=staging_requested uop=42",
			wantTapped: []string{"changeover_node_tasks", "order_history", "orders", "outbox", "process_node_runtime_states",
				"station_log"},
			wantPutBack: []string{"changeover_node_tasks", "process_node_runtime_states", "station_log"},
		},
		{
			name: "sequential produce, the removal's RELEASE EMPTY flips the line",
			build: func(t *testing.T) *relHarness {
				h := newRelHarness(t)
				h.sequentialAB(protocol.ClaimRoleProduce, true)
				statuses(h, "removal", protocol.StatusStaged)
				atCoresWord(h, "removal")
				return h
			},
			tap:     func(h *relHarness) error { return h.eng.ReleaseOrderWithLineside(h.leg("removal"), dispEmpty) },
			refused: "removal",
			probe: func(h *relHarness) string {
				return fmt.Sprintf("%s %s", h.activePull(), uopOf(h))
			},
			wantProbe:   "pull=SYN-PRESS-B uop=0",
			wantRefused: "pull=SYN-PRESS-B uop=0",
			wantTapped: []string{"order_history", "orders", "outbox", "process_node_runtime_states", "release_paperwork",
				"station_log"},
		},
	} {
		for _, handBack := range []bool{false, true} {
			name := c.name + ", refused"
			if handBack {
				name = c.name + ", handed back"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				h := c.build(t)
				before := dumpEdgeTables(t, h.db, nil)
				testutil.MustNoErr(t, c.tap(h), "the tap")
				tapped := dumpEdgeTables(t, h.db, nil)
				if o := h.order(c.refused); o.ReleaseIntent == "" || !o.ReleaseSent {
					t.Fatalf("fixture: the tap sent no release for %s (intent %q)", c.refused, o.ReleaseIntent)
				}
				probed := c.probe(h)
				if probed != c.wantProbe {
					t.Errorf("after the tap: %q, want %q", probed, c.wantProbe)
				}
				if got := changed(before, tapped); !slices.Equal(got, c.wantTapped) {
					t.Errorf("the tap wrote %q, want %q", got, c.wantTapped)
				}

				wrote := append([]string{"orders"}, c.wantPutBack...)
				if handBack {
					tapped = h.coreHoldsThenHandsBack(c.refused)
					wrote = append(wrote, "order_history")
				} else {
					h.coreRefuses(c.refused, "invalid_state")
				}
				slices.Sort(wrote)
				if o := h.order(c.refused); o.ReleaseIntent != "" || o.ReleaseHeld == "" {
					t.Fatalf("Core's rejection did not land: %s's intent %q, chip %q", c.refused, o.ReleaseIntent, o.ReleaseHeld)
				}
				if got := c.probe(h); got != c.wantRefused {
					t.Errorf("after Core's rejection: %q, want %q", got, c.wantRefused)
				}
				if got := changed(tapped, dumpEdgeTables(t, h.db, nil)); !slices.Equal(got, wrote) {
					t.Errorf("Core's rejection wrote %q, want %q", got, wrote)
				}
			})
		}
	}
}

// TestRelease_AVersionZeroRefusalPutsTheTaskBackToo: an older Core's refusal
// rolls the leg back from in_transit (Manager.rollbackRelease), and the
// changeover position's task the tap marked released goes back with it, as
// for a versioned order.
func TestRelease_AVersionZeroRefusalPutsTheTaskBackToo(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	h.coID = h.changeover(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})
	statuses(h, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)
	h.coreStagesAt("evac", 0)
	h.coreStagesAt("supply", 0)
	task := func() domain.NodeTaskState {
		tk, err := h.db.GetChangeoverNodeTaskByNode(h.coID, h.nodeID)
		testutil.MustNoErr(t, err, "the front node's task")
		return tk.State
	}
	was := task()
	_, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, dispEmpty)
	testutil.MustNoErr(t, err, "the tap")
	if o := h.order("evac"); o.CoreVersion != 0 || o.Status != protocol.StatusInTransit || task() != domain.NodeTaskReleased {
		t.Fatalf("fixture: after the tap the evac is %s at version %d and the task %s, want in_transit at 0 and released",
			o.Status, o.CoreVersion, task())
	}
	h.coreRefuses("evac", "invalid_state")
	if o := h.order("evac"); o.Status != protocol.StatusStaged || task() != was {
		t.Errorf("after Core's refusal the evac is %s and the task %s, want staged and %s as before the tap",
			o.Status, task(), was)
	}
}

// TestRelease_ARefusalLeavesATaskAPartnersCompletionReleased: the put-back
// undoes only the tap's mark. Of a two-robot pair released together, the evac's
// release is taken and its completion releases the position's task; a later
// refusal or hand-back of the supply's release leaves the task released.
func TestRelease_ARefusalLeavesATaskAPartnersCompletionReleased(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	h.coID = h.changeover(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})
	statuses(h, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)
	for _, leg := range []string{"evac", "supply"} {
		coreWord(h.handler, h.order(leg).UUID, protocol.StatusStaged, 2)
		h.coreStagesAt(leg, 0)
	}
	_, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, dispEmpty)
	testutil.MustNoErr(t, err, "the tap")
	h.coreConfirms("evac")
	task := func() domain.NodeTaskState {
		tk, err := h.db.GetChangeoverNodeTaskByNode(h.coID, h.nodeID)
		testutil.MustNoErr(t, err, "the front node's task")
		return tk.State
	}
	if o := h.order("supply"); task() != domain.NodeTaskReleased || !o.ReleaseSent {
		t.Fatalf("fixture: after the evac's completion the task is %s and the supply's release sent %v, "+
			"want released and sent", task(), o.ReleaseSent)
	}
	h.coreRefuses("supply", "invalid_state")
	if got := task(); got != domain.NodeTaskReleased {
		t.Errorf("the supply's refusal put the task to %s, want it left released by the evac's completion", got)
	}
}

// TestReleaseRefused_PutsTheSeatsCountBack: the seat of a bin whose release Core
// refused counts it as Core does: what it held before the RELEASE, less what it
// drew since, however often the release went out or was refused. A count a person
// made since stands, and so does the count of another bin that has come.
func TestReleaseRefused_PutsTheSeatsCountBack(t *testing.T) {
	t.Parallel()
	refused, again := refuse("evac", "invalid_state"), stagesAt("evac", 0)
	for _, c := range []struct {
		name  string
		typed int
		then  func(h *relHarness) error
		want  string
	}{
		{"refused", 0, refused, "uop=20"},
		{"parts drawn since", 0, seq(ticks(3), refused), "uop=17"},
		{"sent again", 0, seq(ticks(3), again, refused), "uop=17"},
		{"a count typed, sent again", 15, seq(ticks(3), again, refused), "uop=17"},
		{"lost, and pressed again", 0, seq(func(h *relHarness) error {
			in, err := release.DecodeIntent(h.order("evac").ReleaseIntent)
			testutil.MustNoErr(h.t, err, "the intent")
			h.eng.holdAgain(h.leg("evac"), in)
			return h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispEmpty)
		}, refused), "uop=20"},
		{"refused twice", 0, seq(refused, ticks(3), refused), "uop=17"},
		{"counted since", 0, seq(func(h *relHarness) error {
			h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{CoreNodeName: fxPress, BinID: fxBin, NewRemaining: 11, Actor: "operator"})
			return nil
		}, refused), "uop=11"},
		{"another bin since", 0, seq(lands("supply", 40), refused), "uop=40"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := versionedPairAtItsWaits(t)
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPartial(c.typed)), "the tap")
			if got, want := uopOf(h), fmt.Sprintf("uop=%d", c.typed); got != want {
				t.Fatalf("after the RELEASE the seat reads %s, want %s", got, want)
			}
			testutil.MustNoErr(t, c.then(h), "what came after")
			if got := uopOf(h); got != c.want {
				t.Errorf("the seat reads %s, want %s", got, c.want)
			}
		})
	}
}

// coreHoldsThenHandsBack is Core holding a leg's sent release while it
// settles, then handing it back under the release's envelope, as a redirect
// home that wins over the release does. It returns the tables as they stood
// once the hold was taken.
func (h *relHarness) coreHoldsThenHandsBack(leg string) map[string][]string {
	h.t.Helper()
	in, err := release.DecodeIntent(h.order(leg).ReleaseIntent)
	if err != nil || in == nil || in.Env == "" {
		h.t.Fatalf("fixture: %s's release out names no envelope (%+v, %v)", leg, in, err)
	}
	env := &protocol.Envelope{CorID: in.Env}
	h.handler.HandleOrderStaged(env, &protocol.OrderStaged{OrderUUID: h.order(leg).UUID,
		Detail: "held by Core until the fleet says whether it took the release", WaitKind: protocol.WaitKindSettle})
	if !h.order(leg).ReleaseUnsettled {
		h.t.Fatalf("fixture: Core's hold of %s's release did not land", leg)
	}
	held := dumpEdgeTables(h.t, h.db, nil)
	h.handler.HandleOrderError(env, &protocol.OrderError{OrderUUID: h.order(leg).UUID, ErrorCode: "invalid_state",
		Detail: "Core is sending this robot home with its bins; the station's release no longer applies"})
	return held
}
