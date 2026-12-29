//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// settle_hold_docker_test.go — a station release Core holds while it settles
// (settle_hold.go). An Edge that keeps a release Core holds
// (OrderRelease.HoldUnsettled) is told Core has it when the fleet does not
// answer; an older Edge is refused as before. One re-driver then reads the
// fleet: held as sent, the row advances; held elsewhere, a person decides; no
// answer, the next ask; held none, the segment is sent again once the call
// that failed is old enough, and only then.
//
// The floor never presses for a station: a wait with no mark is the
// station's, and a floor pass leaves it alone however long it has stood.

// heldPress is a station release, asking (asks) or not to have an unknown
// outcome held, and the refusals it drew.
func heldPress(d *Dispatcher, uuid string, asks bool) (*protocol.Envelope, []protocol.OrderError) {
	env := testEnvelope()
	env.ID = fmt.Sprintf("env-%s-%d", uuid, settleEnvSeq.Add(1))
	r := d.RefusalsFor(env, func() {
		d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: uuid, HoldUnsettled: asks})
	})
	return env, r
}

// settleHeldOrder is settleStation pressed by an asking Edge while the fleet
// takes none of the segment and the call times out: held. The fleet answers
// again afterwards. twoWaits adds a station wait after the segment, so the
// release leaves the order open.
func settleHeldOrder(t *testing.T, uuid string, twoWaits bool) (*store.DB, *Dispatcher, *testdb.MockTrackingBackend, *orders.Order, *protocol.Envelope) {
	t.Helper()
	db, d, backend, order := settleStation(t, uuid)
	if twoWaits {
		steps, ok := decodeSteps(order.StepsJSON)
		if !ok {
			t.Fatal("fixture: the plan does not read")
		}
		last := steps[len(steps)-1].Node
		steps = append(steps, resolvedStep{Action: protocol.ActionWait, Node: last, WaitKind: WaitKindStation},
			resolvedStep{Action: protocol.ActionDropoff, Node: last})
		j, err := json.Marshal(steps)
		testutil.MustNoErr(t, err, "marshal")
		_, err = db.Exec(`UPDATE orders SET steps_json=$2 WHERE id=$1`, order.ID, string(j))
		testutil.MustNoErr(t, err, "a second station wait")
	}
	backend.SetTakeFirstThenFail(0, errTimeout)
	env, r := heldPress(d, uuid, true)
	backend.SetTakeFirstThenFail(0, nil)
	if len(r) != 0 {
		t.Fatalf("fixture: the asking press was refused: %+v", r)
	}
	return db, d, backend, prReload(t, db, order.ID), env
}

// settleMarkOf is the settle mark on the wait the row is at, or nil.
func settleMarkOf(t *testing.T, db *store.DB, id int64) *plan.SettleHold {
	t.Helper()
	o := prReload(t, db, id)
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		t.Fatal("the plan does not read")
	}
	if _, w := settleMarkAt(steps, o.WaitIndex); w != nil {
		return w.Settle
	}
	return nil
}

// ageSettleMark moves the mark's press and its last failed call back.
func ageSettleMark(t *testing.T, db *store.DB, id int64, pressed, asked time.Duration) {
	t.Helper()
	o := prReload(t, db, id)
	steps, _ := decodeSteps(o.StepsJSON)
	_, w := settleMarkAt(steps, o.WaitIndex)
	if w == nil {
		t.Fatal("fixture: no settle mark to age")
	}
	w.Settle.PressedAt = w.Settle.PressedAt.Add(-pressed)
	w.Settle.AskedAt = w.Settle.AskedAt.Add(-asked)
	j, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal")
	_, err = db.Exec(`UPDATE orders SET steps_json=$2 WHERE id=$1`, o.ID, string(j))
	testutil.MustNoErr(t, err, "age the settle mark")
}

// stagedTold is every order.staged queued after outbox row mark for uuid.
func stagedTold(t *testing.T, db *store.DB, mark int64, uuid string) []protocol.OrderStaged {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "list outbox")
	var out []protocol.OrderStaged
	for _, m := range msgs {
		if m.ID <= mark || m.MsgType != protocol.TypeOrderStaged {
			continue
		}
		var env protocol.Envelope
		var s protocol.OrderStaged
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &s) != nil || s.OrderUUID != uuid {
			continue
		}
		out = append(out, s)
	}
	return out
}

// orderAudit is the order's audit actions, in order.
func orderAudit(t *testing.T, db *store.DB, id int64) []string {
	t.Helper()
	all, err := db.ListEntityAudit("order", id)
	testutil.MustNoErr(t, err, "audit")
	var out []string
	for _, a := range all {
		out = append(out, a.Action)
	}
	return out
}

// TestSettleHold_AnUnknownOutcomeIsHeldForAnEdgeThatAsks: the press's append
// timed out and the fleet holds none of it yet. The asking Edge is refused
// nothing: the wait carries the settle mark naming the press, it is Core's
// now, the row says why, and the station is told the wait is Core's
// (WaitKindSettle).
func TestSettleHold_AnUnknownOutcomeIsHeldForAnEdgeThatAsks(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-sh-held")
	backend.SetTakeFirstThenFail(0, errTimeout)
	mark := outboxMark(t, db)
	env, r := heldPress(d, "uuid-sh-held", true)

	var red []string
	if len(r) != 0 {
		red = append(red, fmt.Sprintf("the press was refused: %+v", r))
	}
	m := settleMarkOf(t, db, order.ID)
	switch {
	case m == nil:
		red = append(red, "the wait carries no settle mark")
	case m.Env != env.ID || m.Station != env.Src.Station || m.PressedAt.IsZero() || !m.AskedAt.Equal(m.PressedAt):
		red = append(red, fmt.Sprintf("the mark is %+v, want the press's envelope %s and station %s, asked at the press",
			*m, env.ID, env.Src.Station))
	}
	o := prReload(t, db, order.ID)
	if o.WaitIndex != 0 || o.Status != StatusStaged || o.QueueCause != string(CauseSegmentUnsettled) {
		red = append(red, fmt.Sprintf("the row is %s at wait %d with cause %q, want staged at 0 with segment-unsettled",
			o.Status, o.WaitIndex, o.QueueCause))
	}
	if !CoreOwnsWaitAt(o.StepsJSON, o.WaitIndex) {
		red = append(red, "the wait is not Core's")
	}
	if told := stagedTold(t, db, mark, "uuid-sh-held"); len(told) != 1 || told[0].WaitKind != protocol.WaitKindSettle ||
		told[0].StationWait != nil {
		red = append(red, fmt.Sprintf("the station was told %+v, want one order.staged of kind settle and no station wait", told))
	}
	if !strings.Contains(strings.Join(orderAudit(t, db, order.ID), ","), "release_unsettled") {
		red = append(red, "no release_unsettled audit row")
	}
	if len(red) != 0 {
		t.Fatalf("an asking press whose outcome is not known:\n  %s", strings.Join(red, "\n  "))
	}
}

// TestSettleHold_AnOlderEdgeIsRefusedAsBefore: a release with no
// HoldUnsettled (an Edge that predates it) whose outcome is not known is
// answered as it always was: invalid_state saying so, no mark, the wait still
// the station's, and no order.staged.
func TestSettleHold_AnOlderEdgeIsRefusedAsBefore(t *testing.T) {
	t.Parallel()
	db, d, backend, order := settleStation(t, "uuid-sh-older")
	backend.SetTakeFirstThenFail(0, errTimeout)
	mark := outboxMark(t, db)
	_, r := heldPress(d, "uuid-sh-older", false)

	var red []string
	if len(r) != 1 || r[0].ErrorCode != "invalid_state" || !strings.Contains(r[0].Detail, "outcome not known yet") {
		red = append(red, fmt.Sprintf("the reply = %+v, want one invalid_state saying the outcome is not known yet", r))
	}
	if m := settleMarkOf(t, db, order.ID); m != nil {
		red = append(red, fmt.Sprintf("the wait carries a settle mark %+v", *m))
	}
	if o := prReload(t, db, order.ID); CoreOwnsWaitAt(o.StepsJSON, o.WaitIndex) {
		red = append(red, "the wait is Core's")
	}
	if told := stagedTold(t, db, mark, "uuid-sh-older"); len(told) != 0 {
		red = append(red, fmt.Sprintf("the station was told %+v", told))
	}
	if len(red) != 0 {
		t.Fatalf("an older Edge's press whose outcome is not known:\n  %s", strings.Join(red, "\n  "))
	}
}

// TestSettleHold_TheRedriverSettlesWaitsOrSendsAgain: one ask of a held
// release, by what the fleet holds and how old the call that failed is.
func TestSettleHold_TheRedriverSettlesWaitsOrSendsAgain(t *testing.T) {
	t.Parallel()

	t.Run("held as sent: the row advances and the next wait is armed", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-landed", true)
		calls := backend.ReleaseCalls()
		backend.SeedHeldBlocks(order.VendorOrderID, calls[0].Blocks...)
		advanced := d.RedriveUnsettledReleases(0)
		last := calls[0].Blocks[len(calls[0].Blocks)-1].BlockID
		var red []string
		if len(advanced) != 1 || advanced[0] != order.ID {
			red = append(red, fmt.Sprintf("advanced %v, want [%d]", advanced, order.ID))
		}
		if n := len(backend.ReleaseCalls()); n != 1 {
			red = append(red, fmt.Sprintf("the fleet was sent the segment %d times, want 1", n))
		}
		if o := prReload(t, db, order.ID); o.WaitIndex != 1 || o.Status != StatusInTransit {
			red = append(red, fmt.Sprintf("the row is %s at wait %d, want in_transit at 1", o.Status, o.WaitIndex))
		}
		if armed := backend.Armed(); len(armed) != 1 || armed[0] != order.VendorOrderID+"/"+last {
			red = append(red, fmt.Sprintf("armed %v, want [%s/%s]", armed, order.VendorOrderID, last))
		}
		if len(red) != 0 {
			t.Fatalf("held as sent:\n  %s", strings.Join(red, "\n  "))
		}
	})

	t.Run("held elsewhere: refused where a person finds it", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-elsewhere", false)
		ids := tailBlockIDs(t, order, 0)
		last := ids[len(ids)-1]
		backend.SeedHeldBlocks(order.VendorOrderID, fleet.OrderBlock{BlockID: last, Location: "OLD-DEST", BinTask: "JackUnload"})
		ageSettleMark(t, db, order.ID, 2*time.Minute, 2*time.Minute)
		d.RedriveUnsettledReleases(0)
		o := prReload(t, db, order.ID)
		if n := len(backend.ReleaseCalls()); n != 1 || o.WaitIndex != 0 || o.QueueCause != string(CauseSegmentDisagrees) ||
			!strings.Contains(o.QueueReason, last) {
			t.Fatalf("held elsewhere: %d sends, wait %d, cause %q reason %q; want the press's 1, 0, segment-disagrees naming %s",
				n, o.WaitIndex, o.QueueCause, o.QueueReason, last)
		}
	})

	t.Run("no answer: the next ask", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-noanswer", false)
		ageSettleMark(t, db, order.ID, 2*time.Minute, 2*time.Minute)
		before := settleMarkOf(t, db, order.ID)
		backend.SetHeldReadError(errTimeout)
		d.RedriveUnsettledReleases(0)
		after := settleMarkOf(t, db, order.ID)
		o := prReload(t, db, order.ID)
		if n := len(backend.ReleaseCalls()); n != 1 || o.WaitIndex != 0 || after == nil || *after != *before {
			t.Fatalf("no answer: %d sends, wait %d, mark %+v (was %+v); want the press's 1, 0, the mark as it was",
				n, o.WaitIndex, after, *before)
		}
	})

	t.Run("held none, the call that failed is younger than the resend age: nothing sent", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-young", false)
		ageSettleMark(t, db, order.ID, settleResendAfter-10*time.Second, settleResendAfter-10*time.Second)
		d.RedriveUnsettledReleases(0)
		if n, o := len(backend.ReleaseCalls()), prReload(t, db, order.ID); n != 1 || o.WaitIndex != 0 {
			t.Fatalf("a young failed call: %d sends, wait %d; want the press's 1 and 0", n, o.WaitIndex)
		}
	})

	t.Run("held none, the call that failed is old enough: sent again once, with no count", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-resend", false)
		bin := testdb.OnlyCart(t, order)
		testutil.MustNoErr(t, db.SetBinManifest(*bin, `{"items":[]}`, order.PayloadCode, 77), "a count after the press")
		ageSettleMark(t, db, order.ID, settleResendAfter+time.Second, settleResendAfter+time.Second)
		d.RedriveUnsettledReleases(0)
		d.RedriveUnsettledReleases(0)
		var red []string
		if n := len(backend.ReleaseCalls()); n != 2 {
			red = append(red, fmt.Sprintf("the fleet was sent the segment %d times, want 2: the press and one resend", n))
		}
		if o := prReload(t, db, order.ID); o.WaitIndex != 1 || o.Status != StatusInTransit {
			red = append(red, fmt.Sprintf("the row is %s at wait %d, want in_transit at 1", o.Status, o.WaitIndex))
		}
		if b, err := db.GetBin(*bin); err != nil || b.UOPRemaining != 77 {
			red = append(red, fmt.Sprintf("the cart reads %v (%v), want 77: the resend wrote a count", b.UOPRemaining, err))
		}
		if len(red) != 0 {
			t.Fatalf("a resend:\n  %s", strings.Join(red, "\n  "))
		}
	})

	t.Run("sent again and not answered: that send is the last call that failed", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-resend-unknown", false)
		ageSettleMark(t, db, order.ID, settleResendAfter+time.Second, settleResendAfter+time.Second)
		backend.SetTakeFirstThenFail(0, errTimeout)
		at := time.Now().UTC().Add(-time.Second)
		d.RedriveUnsettledReleases(0)
		d.RedriveUnsettledReleases(0)
		m := settleMarkOf(t, db, order.ID)
		if n := len(backend.ReleaseCalls()); n != 2 || m == nil || m.AskedAt.Before(at) {
			t.Fatalf("a resend not answered: %d sends, mark %+v; want 2 and the mark asked at the resend (after %s)",
				n, m, at)
		}
	})
}

// toldError is one order.error Core queued: the envelope it answers (cor),
// the station it goes to, and its code and sentence.
type toldError struct{ cor, station, code, detail string }

// errorsTold is every order.error queued after outbox row mark for uuid.
func errorsTold(t *testing.T, db *store.DB, mark int64, uuid string) []toldError {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "list outbox")
	var out []toldError
	for _, m := range msgs {
		if m.ID <= mark || m.MsgType != protocol.TypeOrderError {
			continue
		}
		var env protocol.Envelope
		var e protocol.OrderError
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &e) != nil || e.OrderUUID != uuid {
			continue
		}
		out = append(out, toldError{cor: env.CorID, station: m.DstStation, code: e.ErrorCode, detail: e.Detail})
	}
	return out
}

// handedBackRed lists how a held release was not handed back: the wait still
// Core's, the row not staged at its wait under cause, or the press not refused
// once, under its own envelope, saying says.
func handedBackRed(t *testing.T, db *store.DB, order *orders.Order, press *protocol.Envelope, mark int64,
	cause QueueCause, says string) []string {
	t.Helper()
	var red []string
	o := prReload(t, db, order.ID)
	if settleMarkOf(t, db, order.ID) != nil || CoreOwnsWaitAt(o.StepsJSON, o.WaitIndex) {
		red = append(red, "the wait is still Core's")
	}
	if o.Status != StatusStaged || o.WaitIndex != 0 || o.QueueCause != string(cause) {
		red = append(red, fmt.Sprintf("the row is %s at wait %d with cause %q, want staged at 0 with %s",
			o.Status, o.WaitIndex, o.QueueCause, cause))
	}
	told := errorsTold(t, db, mark, order.EdgeUUID)
	if len(told) != 1 || told[0].cor != press.ID || told[0].station != press.Src.Station ||
		told[0].code != "invalid_state" || !strings.Contains(told[0].detail, says) {
		red = append(red, fmt.Sprintf("the station was told %+v, want one invalid_state answering %s at %s saying %q",
			told, press.ID, press.Src.Station, says))
	}
	if !strings.Contains(strings.Join(orderAudit(t, db, order.ID), ","), "release_handed_back") {
		red = append(red, "no release_handed_back audit row")
	}
	return red
}

// TestSettleHold_NothingSettledInFiveMinutesHandsTheReleaseBack: five minutes
// from the press with nothing settled, Core stops asking and sends nothing:
// the mark comes off, so the wait is the station's again (no floor touches
// it), the row carries release-handed-back, and the press is refused under
// its own envelope with a sentence. Held as sent at that ask, the row advances
// instead; held elsewhere, it is handed back at once. The station's next press
// goes.
func TestSettleHold_NothingSettledInFiveMinutesHandsTheReleaseBack(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ name, uuid string }{
		{"held none", "uuid-sh-hb-none"},
		{"no answer", "uuid-sh-hb-noanswer"},
	} {
		t.Run(c.name+" five minutes from the press: handed back, nothing sent", func(t *testing.T) {
			t.Parallel()
			db, d, backend, order, press := settleHeldOrder(t, c.uuid, false)
			ageSettleMark(t, db, order.ID, settleHandBackAfter+time.Second, settleResendAfter+time.Second)
			if c.name == "no answer" {
				backend.SetHeldReadError(errTimeout)
			}
			mark := outboxMark(t, db)
			d.RedriveUnsettledReleases(0)
			d.SweepLaneWaiters()
			red := handedBackRed(t, db, order, press, mark, CauseReleaseHandedBack, "within 5 minutes")
			if n := len(backend.ReleaseCalls()); n != 1 {
				red = append(red, fmt.Sprintf("the fleet was sent the segment %d times, want the press's 1", n))
			}
			if len(red) != 0 {
				t.Fatalf("%s five minutes from the press:\n  %s", c.name, strings.Join(red, "\n  "))
			}
		})
	}

	t.Run("held as sent five minutes from the press: the row advances", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-hb-landed", false)
		backend.SeedHeldBlocks(order.VendorOrderID, backend.ReleaseCalls()[0].Blocks...)
		ageSettleMark(t, db, order.ID, settleHandBackAfter+time.Second, settleResendAfter+time.Second)
		mark := outboxMark(t, db)
		d.RedriveUnsettledReleases(0)
		o := prReload(t, db, order.ID)
		if told := errorsTold(t, db, mark, order.EdgeUUID); len(told) != 0 || o.WaitIndex != 1 {
			t.Fatalf("held as sent at five minutes: told %+v, wait %d; want nothing told and wait 1", told, o.WaitIndex)
		}
	})

	t.Run("held elsewhere: handed back at once", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, press := settleHeldOrder(t, "uuid-sh-hb-elsewhere", false)
		ids := tailBlockIDs(t, order, 0)
		backend.SeedHeldBlocks(order.VendorOrderID,
			fleet.OrderBlock{BlockID: ids[len(ids)-1], Location: "OLD-DEST", BinTask: "JackUnload"})
		mark := outboxMark(t, db)
		d.RedriveUnsettledReleases(0)
		d.RedriveUnsettledReleases(0)
		if red := handedBackRed(t, db, order, press, mark, CauseSegmentDisagrees, "a person decides"); len(red) != 0 {
			t.Fatalf("held elsewhere:\n  %s", strings.Join(red, "\n  "))
		}
	})

	t.Run("handed back, the station's next press goes", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-hb-again", false)
		ageSettleMark(t, db, order.ID, settleHandBackAfter+time.Second, settleResendAfter+time.Second)
		d.RedriveUnsettledReleases(0)
		_, r := heldPress(d, order.EdgeUUID, true)
		o := prReload(t, db, order.ID)
		if n := len(backend.ReleaseCalls()); len(r) != 0 || n != 2 || o.WaitIndex != 1 || o.Status != StatusInTransit {
			t.Fatalf("the press after a hand-back: refused %+v, %d sends, %s at wait %d; want none, 2, in_transit at 1",
				r, n, o.Status, o.WaitIndex)
		}
	})
}

// TestSettleHold_ACancelEndsTheHold: a station's cancel of a held release
// ends the order, and the re-driver sends nothing for it afterwards, however
// old the call that failed.
func TestSettleHold_ACancelEndsTheHold(t *testing.T) {
	t.Parallel()
	db, d, backend, order, _ := settleHeldOrder(t, "uuid-sh-cancel", false)
	ageSettleMark(t, db, order.ID, settleResendAfter+time.Second, settleResendAfter+time.Second)
	d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: order.EdgeUUID, Reason: "operator"})
	if o := prReload(t, db, order.ID); o.Status != StatusCancelled {
		t.Fatalf("the cancel left the order %s, want cancelled", o.Status)
	}
	d.RedriveUnsettledReleases(0)
	d.RedriveUnsettledReleases(order.ID)
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want the press's 1: a cancelled hold was sent again", n)
	}
}

// TestRunTwice_HeldRelease: the press Core holds, delivered again (a crash
// before the inbox row), does nothing and tells nothing: Core has it.
func TestRunTwice_HeldRelease(t *testing.T) {
	t.Parallel()
	db, d, backend, order, env := settleHeldOrder(t, "uuid-sh-twice", false)
	tellToStations(db)
	before := prReload(t, db, order.ID)
	mark := outboxMark(t, db)
	r := d.RefusalsFor(env, func() {
		d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: order.EdgeUUID, HoldUnsettled: true})
	})
	after := prReload(t, db, order.ID)
	var red []string
	if len(r) != 0 {
		red = append(red, fmt.Sprintf("the repeat was refused: %+v", r))
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		red = append(red, fmt.Sprintf("the fleet was sent the segment %d times, want 1", n))
	}
	if told := toldSince(t, db, mark); len(told) != 0 {
		red = append(red, fmt.Sprintf("the repeat told the station %v", told))
	}
	if after.StepsJSON != before.StepsJSON || after.WaitIndex != before.WaitIndex {
		red = append(red, "the repeat changed the row")
	}
	if len(red) != 0 {
		t.Fatalf("the held press again:\n  %s", strings.Join(red, "\n  "))
	}
}

// floorRow is what a floor pass could change on an order's row.
type floorRow struct {
	wait   int
	status string
	cause  string
	steps  string
}

func readFloorRow(t *testing.T, db *store.DB, id int64) floorRow {
	t.Helper()
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "reload the order")
	return floorRow{wait: o.WaitIndex, status: string(o.Status), cause: o.QueueCause, steps: o.StepsJSON}
}

// ageOrder moves an order's clocks a day back: a wait that has stood a long
// time.
func ageOrder(t *testing.T, db *store.DB, o *orders.Order) {
	t.Helper()
	_, err := db.Exec(`UPDATE orders SET created_at = created_at - interval '1 day',
		updated_at = updated_at - interval '1 day' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "age the order")
}

// TestSettleHold_AFloorPassNeverTouchesAStationWaitWithNoMark: a station wait
// nobody pressed, and one an older Edge pressed whose outcome the fleet did not
// answer (Core refused it, marked nothing, and the station presses again), are
// left as they stand by floor passes a day after they staged: nothing sent to
// the fleet, nothing on the row changed.
func TestSettleHold_AFloorPassNeverTouchesAStationWaitWithNoMark(t *testing.T) {
	t.Parallel()
	t.Run("nobody pressed", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order := settleStation(t, "uuid-sf-unpressed")
		ageOrder(t, db, order)
		before := readFloorRow(t, db, order.ID)
		d.SweepLaneWaiters()
		d.SweepLaneWaiters()
		if n := len(backend.ReleaseCalls()); n != 0 {
			t.Errorf("the floor sent %d segment(s) for a wait nobody pressed, want none", n)
		}
		if after := readFloorRow(t, db, order.ID); after != before {
			t.Errorf("a floor pass changed a wait with no mark:\n before %+v\n after  %+v", before, after)
		}
	})
	t.Run("an older Edge pressed and the outcome is not known", func(t *testing.T) {
		t.Parallel()
		db, d, backend, order := settleStation(t, "uuid-sf-older")
		backend.SetTakeFirstThenFail(0, errTimeout)
		if r := stationRelease(d, "uuid-sf-older"); len(r) != 1 || !strings.Contains(r[0].Detail, "outcome not known yet") {
			t.Fatalf("fixture: the press's reply = %+v, want one saying the outcome is not known yet", r)
		}
		backend.SetTakeFirstThenFail(0, nil)
		ageOrder(t, db, order)
		before := readFloorRow(t, db, order.ID)
		d.SweepLaneWaiters()
		d.SweepLaneWaiters()
		if n := len(backend.ReleaseCalls()); n != 1 {
			t.Errorf("the fleet was sent %d segment(s), want the press's 1: the floor pressed for the station", n)
		}
		if after := readFloorRow(t, db, order.ID); after != before {
			t.Errorf("a floor pass changed a wait with no mark:\n before %+v\n after  %+v", before, after)
		}
	})
}
