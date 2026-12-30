package engine

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/corelink"
	"shingoedge/domain"
)

// heldBins is a containment snapshot of rows, under a digest of its own.
func heldBins(t *testing.T, eng *Engine, digest string, rows ...protocol.HeldBinRow) {
	t.Helper()
	testutil.MustNoErr(t, eng.ApplyContainmentSnapshot(protocol.ContainmentSnapshot{Digest: digest,
		Flags: []protocol.PayloadContainmentRow{}, HeldBins: rows, Destinations: []protocol.ContainmentDestination{}}), "the held list")
}

// rowSays is what the containment page's row of bin says of its last UNHOLD.
func rowSays(t *testing.T, eng *Engine, bin int64) string {
	t.Helper()
	st, held := eng.LocalContainment()
	if !held {
		t.Fatal("no containment copy")
	}
	if p := st.Presses[bin]; p != nil {
		return p.Text
	}
	return ""
}

// TestUnhold_SaysWhatBecameOfItOnItsRow: an UNHOLD pressed while Core is silent
// is kept, naming the hold and the load its row showed, and each bin has its
// own. The row says it waits, a second is the same press, Core's refusal stays until
// the next one, and each of them redraws the page. The row says it waits on when its
// bin is held again, and a bin held again later says nothing of a refusal before.
func TestUnhold_SaysWhatBecameOfItOnItsRow(t *testing.T) {
	t.Parallel()
	eng, _, _ := pressWindow(t, "UNHOLD-WINDOW", true)
	at, later := time.Date(2026, 5, 1, 10, 0, 0, 123456000, time.UTC), time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	nine := protocol.HeldBinRow{BinID: 9, Label: "SYN-9", HoldBy: "line-1", HoldAt: &at, Epoch: 4}
	ten := protocol.HeldBinRow{BinID: 10, Label: "SYN-10", HoldBy: "line-1", HoldAt: &at, Epoch: 2}
	heldBins(t, eng, "d1", nine, ten)
	redrawn := countContainmentEvents(eng)
	unhold := func(bin int64) error { return eng.ClearBinQualityHold(drawnHeld(eng, bin), "containment-screen") }

	err := unhold(9)
	s := onePressOut(t, eng)
	waits := domain.PressWaits("UNHOLD", s.env.Timestamp)
	if !errors.Is(err, ErrAskPending) || err.Error() != waits || rowSays(t, eng, 9) != waits || *redrawn != 1 {
		t.Fatalf("pressed = %v, the row says %q, redrawn %d times; want %q in both and once", err, rowSays(t, eng, 9), *redrawn, waits)
	}
	var names protocol.QualityHoldRequest
	testutil.MustNoErr(t, json.Unmarshal(s.body, &names), "what it names")
	if s.key != inLog || names.Epoch != 4 || names.HoldAt == nil || !names.HoldAt.Equal(at) {
		t.Errorf("it is an %s naming load %d held at %v", s.key, names.Epoch, names.HoldAt)
	}
	var out *PressOut
	if err := unhold(9); !errors.As(err, &out) || err.Error() != waits || len(pressesOut(t, eng)) != 1 {
		t.Errorf("a second UNHOLD of the bin = %v with %d waiting, want it to be the first: %q", err, len(pressesOut(t, eng)), waits)
	}
	if err := unhold(10); !errors.Is(err, ErrAskPending) || rowSays(t, eng, 9) != waits || len(pressesOut(t, eng)) != 2 {
		t.Errorf("an UNHOLD of another bin = %v with %d out, and the first row says %q; want both waiting", err, len(pressesOut(t, eng)), rowSays(t, eng, 9))
	}

	was := *redrawn
	answerPress(t, eng, s, protocol.AnswerRefused, nil, "SYN-9 was put on hold again")
	if got := rowSays(t, eng, 9); got != refusedSays(s, "UNHOLD", "SYN-9", "SYN-9 was put on hold again") || *redrawn != was+1 {
		t.Errorf("refused, the row says %q, redrawn %d times", got, *redrawn-was)
	}
	if err := unhold(9); !errors.Is(err, ErrAskPending) {
		t.Errorf("the next UNHOLD = %v, want it sent", err)
	}
	nine.HoldAt = &later
	heldBins(t, eng, "d2", nine, ten)
	again := pressesOut(t, eng)[1]
	if got, want := rowSays(t, eng, 9), domain.PressWaits("UNHOLD", again.env.Timestamp); got != want {
		t.Errorf("with the bin held again since, the row says %q, want %q until Core answers", got, want)
	}
	answerPress(t, eng, again, protocol.AnswerRefused, nil, "no")
	heldBins(t, eng, "d3", ten)
	heldBins(t, eng, "d4", nine, ten)
	if got := rowSays(t, eng, 9); got != "" {
		t.Errorf("held again after it left the list, the row says %q of the last time", got)
	}
}

// TestUnhold_AnOlderCoreGetsAQuestion: a Core that says nothing of keeping a
// press, or whose held row names no load, is asked as before, for AskTTL, and
// the row says nothing of it.
func TestUnhold_AnOlderCoreGetsAQuestion(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		keeps bool
		epoch int64
	}{{"keeps no press", false, 4}, {"names no load", true, 0}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, _ := pressWindow(t, "UNHOLD-OLD", c.keeps)
			heldBins(t, eng, "d1", protocol.HeldBinRow{BinID: 9, HoldAt: &at, Epoch: c.epoch})
			err := eng.ClearBinQualityHold(drawnHeld(eng, 9), "containment-screen")
			s := onePressOut(t, eng)
			var out *PressOut
			if !errors.Is(err, ErrAskPending) || errors.As(err, &out) || s.key != protocol.SubjectEdgeAsk ||
				s.env.ExpiresAt.Sub(s.env.Timestamp) != protocol.AskTTL || rowSays(t, eng, 9) != "" {
				t.Errorf("pressed = %v, under %s until %v, and the row says %q; want a question", err, s.key, s.env.ExpiresAt, rowSays(t, eng, 9))
			}
		})
	}
}

// TestUnhold_IsTakenBeforeCoresFirstAck: a station that has just started holds
// the held list it stopped with, and a row there that names its load came from a
// Core that checks a late UNHOLD. So one is taken before Core has been heard
// from, though the run before kept no word of what Core answers, and its row
// says it waits. A row that names no load, an older Core's, is refused, with
// nothing sent.
func TestUnhold_IsTakenBeforeCoresFirstAck(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		epoch int64
		taken bool
	}{{"a row that names its load", 4, true}, {"an older Core's row", 0, false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, _, _ := pressWindow(t, "UNHOLD-BOOT", true)
			heldBins(t, before, "d1", protocol.HeldBinRow{BinID: 9, HoldAt: &at, Epoch: c.epoch})
			eng := testEngine(t, before.db)
			shipsItsLog(eng)
			eng.copies.Load()
			beforeAnyAck(eng)
			eng.asks.mu.Lock()
			eng.asks.waitClock = waitRunOut{clock.Real()}
			eng.asks.mu.Unlock()

			err := eng.ClearBinQualityHold(drawnHeld(eng, 9), "containment-screen")

			sent := pressesOut(t, eng)
			if !c.taken {
				if !errors.Is(err, corelink.ErrCoreNotHeard) || len(sent) != 0 {
					t.Errorf("pressed = %v with %d sent, want it refused and none", err, len(sent))
				}
				return
			}
			if len(sent) != 1 || sent[0].key != inLog || sent[0].Epoch != 4 {
				t.Fatalf("pressed = %v with %+v waiting, want one in the log, naming load 4", err, sent)
			}
			if waits := domain.PressWaits("UNHOLD", sent[0].env.Timestamp); !errors.Is(err, ErrAskPending) || err.Error() != waits || rowSays(t, eng, 9) != waits {
				t.Errorf("pressed = %v and the row says %q, want %q in both", err, rowSays(t, eng, 9), waits)
			}
		})
	}
}
