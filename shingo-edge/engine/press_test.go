package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/askbridge"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/processes"
)

// press_test.go: a press is kept until Core takes it or refuses it: what is written
// or goes out, what the tile says while it waits, a restart, and the Core that takes
// no press from the log.

// pressDoors is the four presses at a window whose bin 77 stands empty at its
// fifth load.
var pressDoors = []struct {
	name, kind string
	press      func(e *Engine, id int64) error
}{
	{"LOAD", protocol.AskBinLoad, tapDoors[4].tap},
	{"CLEAR", protocol.AskBinClear, tapDoors[0].tap},
	{"PUSH", protocol.AskBinPush, tapDoors[3].tap},
	{"COUNT", protocol.AskBinCount, func(e *Engine, id int64) error { return e.RecordBinCount(id, drawn(e, id), 31, "pat") }},
}

// pressWindow is a window at a Core that takes presses from the log and answers none by
// itself: each tap's wait has run out. keeps false is a Core older than that.
func pressWindow(t *testing.T, window string, keeps bool) (*Engine, *scCore, int64) {
	t.Helper()
	eng, core, id := tapWindow(t, window)
	core.set(window, true, "")
	coreAnswersNone(eng, keeps)
	return eng, core, id
}

// coreAnswersNone has each tap's wait at eng run out, at a Core that keeps
// presses, or one older than that.
func coreAnswersNone(eng *Engine, keeps bool) {
	eng.asks.mu.Lock()
	eng.asks.waitClock = waitRunOut{clock.Real()}
	eng.asks.mu.Unlock()
	coreTakesPresses(eng, keeps)
}

// sentPress is a press that waits for Core: a row of the station's log (inLog), by
// its uuid, or an ask on the outbox (protocol.SubjectEdgeAsk), by its envelope.
type sentPress struct {
	key  string
	kind string
	env  protocol.Envelope
	body json.RawMessage
	*press
}

// inLog is the key of a press that is a row of the log.
const inLog = "act"

// pressesOut is every press of eng's that waits for Core: those of its log, in order,
// then the asks on its outbox.
func pressesOut(t *testing.T, eng *Engine) (out []*sentPress) {
	t.Helper()
	for _, a := range actsIn(t, eng) {
		if a.Answer != nil {
			continue
		}
		p, err := pressOfAct(&a)
		testutil.MustNoErr(t, err, "read the press")
		out = append(out, &sentPress{key: inLog, kind: a.Kind, env: protocol.Envelope{ID: a.Act, Timestamp: p.at}, body: a.Ask, press: p})
	}
	rows, err := eng.db.ListUnsentOutboxByType([]string{protocol.SubjectEdgeAsk})
	testutil.MustNoErr(t, err, "the outbox")
	for _, m := range rows {
		env, ask, err := askOnRow(m.Payload)
		testutil.MustNoErr(t, err, "read the press")
		p, err := pressOf(ask.Kind, ask.Body, env.Timestamp)
		testutil.MustNoErr(t, err, "read the press's body")
		eng.asks.mu.Lock()
		if held := eng.asks.pending[env.ID]; held != nil && held.press != nil {
			p.row = held.press.row
		}
		eng.asks.mu.Unlock()
		out = append(out, &sentPress{key: protocol.SubjectEdgeAsk, kind: ask.Kind, env: env, body: ask.Body, press: p})
	}
	return out
}

// onePressOut is the one press of eng's that waits for Core.
func onePressOut(t *testing.T, eng *Engine) *sentPress {
	t.Helper()
	out := pressesOut(t, eng)
	if len(out) != 1 {
		t.Fatalf("presses that wait = %d, want 1", len(out))
	}
	return out[0]
}

// answerPress is Core's answer to s arriving at eng (askbridge.OfAct).
func answerPress(t *testing.T, eng *Engine, s *sentPress, status int, body any, sentence string) {
	t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(t, err, "Core's answer")
	a := &protocol.EdgeAnswer{Kind: s.kind, Status: status, Body: raw, Sentence: sentence}
	if s.key == inLog {
		askbridge.OfAct(a, s.env.ID, s.row.Era, s.row.ID)
	}
	eng.HandleEdgeAnswer(answerTo(&s.env), a)
}

// refusedSays is what the screen says of s, made at button on bin, which Core
// refused with why.
func refusedSays(s *sentPress, button, bin, why string) string {
	return domain.PressEnded(button, s.env.Timestamp, bin, true, why)
}

// tileSays is what the tile of window says of its last press, "" for nothing.
func tileSays(eng *Engine, window string) string {
	if p := eng.LocalNodeBins().Presses[window]; p != nil {
		return p.Text
	}
	return ""
}

// TestPress_MadeAsTheFirstAckIsTakenIsKept: what a Core says of itself on one ack
// is read as one word. The ack's own work, here a seat repair owed to it, goes on
// while someone may press, and a CLEAR made then is a row of the log, as the ack said
// that Core takes it so.
// serial: sets the outbox's notifier, which is one for the process
func TestPress_MadeAsTheFirstAckIsTakenIsKept(t *testing.T) {
	const window = "PRESS-AS-ACKED"
	eng, _, id := pressWindow(t, window, false)
	beforeAnyAck(eng)
	node, err := eng.db.GetProcessNode(id)
	testutil.MustNoErr(t, err, "the window")
	eng.askDeliveredSeat(node, runtimeOf(t, eng, id), 4242, "")
	made, pressed := false, error(nil)
	storemsg.SetEnqueueNotifier(func() {
		if !made {
			made = true
			pressed = pressDoors[1].press(eng, id)
		}
	})
	t.Cleanup(func() { storemsg.SetEnqueueNotifier(nil) })

	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds(), Acts: actKinds})

	if !made {
		t.Fatal("fixture: the ack asked for no seat repair, so nothing was pressed while it was taken")
	}
	kept := actsIn(t, eng)
	if says := tileSays(eng, window); len(kept) != 1 || !errors.Is(pressed, ErrAskPending) || !strings.HasPrefix(says, "CLEAR sent, waiting for Core") {
		t.Errorf("CLEAR as the ack is taken = %v, %d kept, the tile says %q; want it kept and waiting", pressed, len(kept), says)
	}
}

// TestPress_IsKeptUntilCoreAnswers: each press names the bin and the load of it the
// tile showed, and two days later it is still held and its tile still says it waits.
// Core's yes ends both.
func TestPress_IsKeptUntilCoreAnswers(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			window := fmt.Sprintf("PRESS-KEPT-%d", i)
			eng, _, id := pressWindow(t, window, true)

			err := d.press(eng, id)

			s := onePressOut(t, eng)
			waits := domain.PressWaits(d.name, s.env.Timestamp)
			var out *PressOut
			if !errors.Is(err, ErrAskPending) || !errors.As(err, &out) || err.Error() != waits {
				t.Errorf("the tap = %v, want %q, pending", err, waits)
			}
			if s.key != inLog || s.BinID != 77 || s.Epoch != 5 {
				t.Errorf("it is an %s naming bin %d load %d; want a row of the log, bin 77 load 5", s.key, s.BinID, s.Epoch)
			}
			eng.asks.mu.Lock()
			eng.asks.forgetExpiredLocked(clock.Now().Add(48 * time.Hour))
			eng.asks.mu.Unlock()
			if got := tileSays(eng, window); got != waits || eng.PendingAsks() != 1 {
				t.Errorf("two days on, the tile says %q with %d asks held, want %q and 1", got, eng.PendingAsks(), waits)
			}

			answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "sent_order": "u"}, "")

			if got := tileSays(eng, window); got != "" || eng.PendingAsks() != 0 || len(pressesOut(t, eng)) != 0 {
				t.Errorf("answered, the tile says %q with %d presses held and %d waiting, want nothing, 0 and 0",
					got, eng.PendingAsks(), len(pressesOut(t, eng)))
			}
		})
	}
}

// TestPress_AnOlderCoreGetsAQuestion: a Core whose ack does not say it takes a press
// from the log gets one that expires as a question does, and so does every Core a
// press that cannot name the load it means. The tile says nothing of either and
// the window takes the next press.
func TestPress_AnOlderCoreGetsAQuestion(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		for _, c := range []struct {
			name  string
			keeps bool
			row   protocol.NodeBinsRow
		}{
			{"an older Core", false, protocol.NodeBinsRow{Occupied: true, BinID: 77, Epoch: 5}},
			{"a bin with no load", true, protocol.NodeBinsRow{Occupied: true, BinID: 77}},
		} {
			t.Run(d.name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				window := fmt.Sprintf("PRESS-OLD-%d", i)
				eng, _, id := pressWindow(t, window, c.keeps)
				c.row.Node = window
				holdActableBins(t, eng, c.row)

				for range 2 {
					err := d.press(eng, id)
					var out *PressOut
					if !errors.Is(err, ErrAskPending) || errors.As(err, &out) {
						t.Fatalf("the tap = %v, want pending as any ask", err)
					}
				}

				sent := pressesOut(t, eng)
				if len(sent) != 2 {
					t.Fatalf("presses on the outbox = %d, want both", len(sent))
				}
				for _, s := range sent {
					if life := s.env.ExpiresAt.Sub(s.env.Timestamp); s.key != protocol.SubjectEdgeAsk || life != protocol.AskTTL {
						t.Errorf("sent under %s for %v, want %s for %v", s.key, life, protocol.SubjectEdgeAsk, protocol.AskTTL)
					}
				}
				if got := tileSays(eng, window); got != "" {
					t.Errorf("the tile says %q, want nothing", got)
				}
			})
		}
	}
}

// TestPress_ACountDoesNotStopTheNextPress: behind a COUNT that waits, the window takes
// any next press, and the tile says both, in the order made, also after a restart.
// Core's answer to the COUNT, yes or no, leaves the next one waiting.
func TestPress_ACountDoesNotStopTheNextPress(t *testing.T) {
	t.Parallel()
	const window = "PRESS-COUNTED"
	count := pressDoors[3]
	for _, d := range append(slices.Clone(pressDoors[:3]), homeClearDoor) {
		for name, status := range map[string]int{"taken": protocol.AnswerOK, "refused": protocol.AnswerRefused} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, the count %s, restart %t", d.name, name, restart), func(t *testing.T) {
					t.Parallel()
					eng, _, id := pressWindow(t, window, true)
					_ = count.press(eng, id)
					if err := d.press(eng, id); !errors.Is(err, ErrAskPending) {
						t.Fatalf("%s behind the COUNT = %v, want it waiting", d.name, err)
					}
					out := pressesOut(t, eng)
					if len(out) != 2 || out[0].kind != count.kind || out[1].kind != d.kind || out[1].act.Behind != out[0].env.ID {
						t.Fatalf("%d presses wait, want the COUNT and the %s behind it", len(out), d.name)
					}
					counted, next := out[0], out[1]
					if restart {
						eng = startedSince(t, eng)
					}
					waits := domain.PressWaits(d.name, next.env.Timestamp)
					if got, want := tileSays(eng, window), domain.PressWaits("COUNT", counted.env.Timestamp)+"; "+waits; got != want {
						t.Errorf("the tile says %q, want %q", got, want)
					}

					answerPress(t, eng, counted, status, map[string]any{"bin_id": 77, "delta_epoch": 5, "uop_remaining": 31}, "the bin was counted since")

					if status != protocol.AnswerOK {
						waits = refusedSays(counted, "COUNT", "77", "the bin was counted since") + "; " + waits
					}
					if got := tileSays(eng, window); got != waits || onePressOut(t, eng).env.ID != next.env.ID {
						t.Errorf("the COUNT answered, the tile says %q, want %q and the %s still waiting", got, waits, d.name)
					}
				})
			}
		}
	}
}

// homeClearDoor is a home's clear, as pressDoors.
var homeClearDoor = struct {
	name, kind string
	press      func(e *Engine, id int64) error
}{"BRING PARTIAL HOME", protocol.AskClearHome, func(e *Engine, id int64) error {
	_, err := e.ClearLoaderHome(id, drawn(e, id))
	return err
}}

// TestPress_IsReadBackAtBoot: a station started since the press says the same line,
// from the same time, and shows Core's refusal of it.
func TestPress_IsReadBackAtBoot(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			window := fmt.Sprintf("PRESS-BOOT-%d", i)
			first, _, id := pressWindow(t, window, true)
			_ = d.press(first, id)
			s := onePressOut(t, first)

			eng := startedSince(t, first)

			if got, want := tileSays(eng, window), domain.PressWaits(d.name, s.env.Timestamp); got != want {
				t.Errorf("after the restart the tile says %q, want %q", got, want)
			}
			answerPress(t, eng, s, protocol.AnswerRefused, nil, "the bin changed")
			if got, want := tileSays(eng, window), refusedSays(s, d.name, "77", "the bin changed"); got != want || len(pressesOut(t, eng)) != 0 {
				t.Errorf("answered, the tile says %q with %d waiting, want %q and none", got, len(pressesOut(t, eng)), want)
			}
		})
	}
}

// TestPress_AHeldPartialsClearIsSaidByItsButton: the tap that takes a held
// partial off is said by the button the panel draws (confirmUnloadHeld), UNLOAD
// or a stage 2's PARTIAL OFF · EMPTY ON: while it waits, after a restart, and
// when Core refuses it.
func TestPress_AHeldPartialsClearIsSaidByItsButton(t *testing.T) {
	t.Parallel()
	panel, err := os.ReadFile("../www/static/operator-station/operator-render.js")
	testutil.MustNoErr(t, err, "the panel's page")
	for button, stageTwo := range map[string]bool{"UNLOAD": false, "PARTIAL OFF · EMPTY ON": true} {
		t.Run(button, func(t *testing.T) {
			t.Parallel()
			if !strings.Contains(string(panel), "'"+button+"'") {
				t.Errorf("no button of the panel says %q", button)
			}
			const window = "PRESS-HELD"
			eng, _, id := sayingWindow(t, window, func(l *protocol.LoaderInfo) { l.TakesBare = stageTwo })
			coreAnswersNone(eng, true)

			err := eng.ClearBin(id, drawn(eng, id), "", true, nil)

			s := onePressOut(t, eng)
			waits := domain.PressWaits(button, s.env.Timestamp)
			if !errors.Is(err, ErrAskPending) || err.Error() != waits {
				t.Errorf("the tap = %v, want %q, pending", err, waits)
			}
			for _, at := range []string{"the tile", "after a restart the tile"} {
				if got := tileSays(eng, window); got != waits {
					t.Errorf("%s says %q, want %q", at, got, waits)
				}
				eng = startedSince(t, eng)
			}
			answerPress(t, eng, s, protocol.AnswerRefused, nil, "the bin changed")
			if got, want := tileSays(eng, window), refusedSays(s, button, "77", "the bin changed"); got != want {
				t.Errorf("refused, the tile says %q, want %q", got, want)
			}
		})
	}
}

// TestPress_AnAnswerToNoPressChangesNoSeat: Core's yes to a LOAD, a CLEAR or a
// PUSH this station does not hold (a second copy of one already taken, or the
// sim operator's own clear) runs no tap's follow-up.
func TestPress_AnAnswerToNoPressChangesNoSeat(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		window := fmt.Sprintf("PRESS-NONE-%d", i)
		eng, _, id := pressWindow(t, window, true)
		_ = d.press(eng, id)
		s := onePressOut(t, eng)
		answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "uop_remaining": 5, "sent_order": "u"}, "")
		rt, err := eng.db.GetProcessNodeRuntime(id)
		testutil.MustNoErr(t, err, "read the seat")
		_, _, err = eng.countAtRow(atSeat(eng, id, answered(77, rt.ActiveBinEpoch, 3)))
		testutil.MustNoErr(t, err, "the seat counts down since")
		before := windowSays(t, eng, id, window)

		answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "uop_remaining": 5, "sent_order": "u2"}, "")

		if got := windowSays(t, eng, id, window); got != before {
			t.Errorf("%s answered twice: the station holds\n %s\nwant\n %s", d.name, got, before)
		}
	}
}

// TestPress_AfterARestartTheSeatTappedTakesTheAnswer: a window worked by two lines has
// a seat for each, and a press read back at boot says which was tapped. That one takes
// the answer, whether or not it holds the bin.
func TestPress_AfterARestartTheSeatTappedTakesTheAnswer(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"the seat tapped holds it": true, "neither seat holds it": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const window = "PRESS-SHARED"
			first, _, one := pressWindow(t, window, true)
			pid, err := first.db.CreateProcess("PRESS-SECOND", "a second line at the window", "", "", false)
			testutil.MustNoErr(t, err, "the second line")
			two, err := first.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: window, Code: "P2",
				Name: "the second line's window", Sequence: 1, Enabled: true})
			testutil.MustNoErr(t, err, "its node at the window")
			_, err = first.db.EnsureProcessNodeRuntime(two)
			testutil.MustNoErr(t, err, "its seat")
			if held {
				bin := int64(77)
				testutil.MustNoErr(t, first.db.SetProcessNodeRuntimeWithBinAndEpoch(two, nil, &bin, 5, 9), "the bin at its seat")
			}
			_ = pressDoors[1].press(first, two)
			s := onePressOut(t, first)

			eng := startedSince(t, first)
			answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "sent_order": "u"}, "")

			for id, want := range map[int64]bool{two: true, one: false} {
				rt, err := eng.db.GetProcessNodeRuntime(id)
				testutil.MustNoErr(t, err, "the seat")
				if got := rt.LinesideSource == string(domain.CarrierFromOperator); got != want {
					t.Errorf("the seat of node %d says a person emptied its bin: %v, want %v", id, got, want)
				}
				if held && want && (rt.ActiveBinEpoch != 6 || rt.RemainingUOPCached != 0) {
					t.Errorf("the seat holds load %d at %d, want load 6 at 0", rt.ActiveBinEpoch, rt.RemainingUOPCached)
				}
			}
		})
	}
}

// TestPress_NothingButCoresAnswerEndsAWait: the bins copy that shows the load pressed
// on gone from the window, or cannot say, ends no wait: Core has the press to answer
// yet. The tile says so on, and the next press waits behind it.
func TestPress_NothingButCoresAnswerEndsAWait(t *testing.T) {
	t.Parallel()
	const window = "PRESS-LANDED"
	for _, d := range pressDoors {
		for name, row := range map[string]protocol.NodeBinsRow{
			"a node Core does not know": {State: protocol.BinsStateUnknown},
			"a later load of the bin":   {Occupied: true, BinID: 77, Epoch: 6},
			"another bin":               {Occupied: true, BinID: 78, Epoch: 5},
			"no bin":                    {},
		} {
			t.Run(d.name+", "+name, func(t *testing.T) {
				t.Parallel()
				eng, _, id := pressWindow(t, window, true)
				_ = d.press(eng, id)
				s := onePressOut(t, eng)
				row.Node = window
				holdActableBins(t, eng, row)

				if got, want := tileSays(eng, window), domain.PressWaits(d.name, s.env.Timestamp); got != want {
					t.Errorf("the tile says %q, want %q", got, want)
				}
				_, _, err := askPress(eng, id, protocol.AskBinPush, protocol.BinPushRequest{NodeName: window, BinID: 90, Epoch: 1}, nil)
				if out := pressesOut(t, eng); !errors.Is(err, ErrAskPending) || len(out) != 2 || out[1].act.Behind != s.env.ID {
					t.Errorf("the next press = %v, with %d waiting; want it behind the first", err, len(out))
				}
			})
		}
	}
}

// TestLoadBin_AnOldCopyIsSentAndCoreDecides: with Core silent long enough that
// the bins copy may not be decided from, a LOAD goes naming the bin and the load
// the station last saw, and Core decides. Refused as before where the station
// has never seen a bin there, and at a Core that would not check what it names.
func TestLoadBin_AnOldCopyIsSentAndCoreDecides(t *testing.T) {
	t.Parallel()
	const window = "PRESS-STALE"
	for _, c := range []struct {
		name  string
		keeps bool
		row   protocol.NodeBinsRow
		sent  bool
	}{
		{"the bin last seen", true, protocol.NodeBinsRow{Node: window, Occupied: true, BinID: 77, Epoch: 5}, true},
		{"no bin last seen", true, protocol.NodeBinsRow{Node: window}, false},
		{"no row for the window", true, protocol.NodeBinsRow{Node: "ELSEWHERE", Occupied: true, BinID: 77, Epoch: 5}, false},
		{"an older Core", false, protocol.NodeBinsRow{Node: window, Occupied: true, BinID: 77, Epoch: 5}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, c.keeps)
			holdActableBins(t, eng, c.row)
			coreSilent(eng)
			if ok, _ := eng.BinsActable(); ok {
				t.Fatal("the bins copy may still be decided from: the case has no input")
			}

			err := pressDoors[0].press(eng, id)

			var silent *BinsNotCurrent
			if got := errors.Is(err, ErrAskPending); got != c.sent || (!c.sent && !errors.As(err, &silent)) {
				t.Errorf("the LOAD = %v, sent want %v", err, c.sent)
			}
			if out := pressesOut(t, eng); (len(out) == 1) != c.sent || (c.sent && (out[0].BinID != 77 || out[0].Epoch != 5)) {
				t.Errorf("presses out = %d, want one of bin 77 load 5: %v", len(out), c.sent)
			}
		})
	}
}
