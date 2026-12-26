package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/outbox"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// press_test.go: a press is kept until Core takes it or refuses it: what goes
// out, what the tile says while it waits, which press a window holds, a
// restart, an answer that is lost, and the Core that does not check a late one.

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

// pressWindow is a window at a Core that keeps presses and answers none by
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
	coreKeepsPresses(eng, keeps)
}

// sentPress is a press on the outbox: its row, its envelope and what it names.
type sentPress struct {
	id   int64
	key  string
	kind string
	env  protocol.Envelope
	body json.RawMessage
	*press
}

// pressesOut is every press on eng's outbox, sent or not, in order.
func pressesOut(t *testing.T, eng *Engine) (out []*sentPress) {
	t.Helper()
	for _, key := range []string{protocol.OutboxPress, protocol.SubjectEdgeAsk} {
		rows, err := eng.db.ListOutboxByType(key)
		testutil.MustNoErr(t, err, "the outbox")
		for _, m := range rows {
			env, ask, err := askOnRow(m.Payload)
			testutil.MustNoErr(t, err, "read the press")
			p, err := pressOf(ask.Kind, ask.Body, env.Timestamp)
			testutil.MustNoErr(t, err, "read the press's body")
			out = append(out, &sentPress{id: m.ID, key: key, kind: ask.Kind, env: env, body: ask.Body, press: p})
		}
	}
	return out
}

// onePressOut is the one press on eng's outbox.
func onePressOut(t *testing.T, eng *Engine) *sentPress {
	t.Helper()
	out := pressesOut(t, eng)
	if len(out) != 1 {
		t.Fatalf("presses on the outbox = %d, want 1", len(out))
	}
	return out[0]
}

// answerPress is Core's answer to s arriving at eng.
func answerPress(t *testing.T, eng *Engine, s *sentPress, status int, body any, sentence string) {
	t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(t, err, "Core's answer")
	eng.HandleEdgeAnswer(answerTo(&s.env), &protocol.EdgeAnswer{Kind: s.kind, Status: status, Body: raw, Sentence: sentence})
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
// while someone may press, and a CLEAR made then is kept, as the ack said that
// Core checks late presses.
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

	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds(), KeepPresses: true})

	if !made {
		t.Fatal("fixture: the ack asked for no seat repair, so nothing was pressed while it was taken")
	}
	kept, err := eng.db.ListOutboxByType(protocol.OutboxPress)
	testutil.MustNoErr(t, err, "the presses kept")
	if says := tileSays(eng, window); len(kept) != 1 || !errors.Is(pressed, ErrAskPending) || !strings.HasPrefix(says, "CLEAR sent, waiting for Core") {
		t.Errorf("CLEAR as the ack is taken = %v, %d kept, the tile says %q; want it kept and waiting", pressed, len(kept), says)
	}
}

// TestPress_IsKeptUntilCoreAnswers: each press goes with no expiry, naming the
// bin and the load of it the tile showed, and two days later it is still held
// and its tile still says it waits. Core's yes ends both, and its row.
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
			if s.key != protocol.OutboxPress || !s.env.ExpiresAt.IsZero() || s.BinID != 77 || s.Epoch != 5 {
				t.Errorf("sent under %s, expiring %v, naming bin %d load %d; want %s, never, bin 77 load 5",
					s.key, s.env.ExpiresAt, s.BinID, s.Epoch, protocol.OutboxPress)
			}
			eng.asks.mu.Lock()
			eng.forgetExpiredLocked(clock.Now().Add(48 * time.Hour))
			eng.asks.mu.Unlock()
			if got := tileSays(eng, window); got != waits || eng.PendingAsks() != 1 {
				t.Errorf("two days on, the tile says %q with %d asks held, want %q and 1", got, eng.PendingAsks(), waits)
			}

			answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "sent_order": "u"}, "")

			if got := tileSays(eng, window); got != "" || eng.PendingAsks() != 0 || len(pressesOut(t, eng)) != 0 {
				t.Errorf("answered, the tile says %q with %d asks held and %d rows, want nothing, 0 and 0",
					got, eng.PendingAsks(), len(pressesOut(t, eng)))
			}
		})
	}
}

// TestPress_AnOlderCoreGetsAQuestion: a Core whose ack does not say it checks a
// late press gets one that expires as a question does, and so does every Core a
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

// TestPress_TheLastOneWinsUntilItHasLeft: a new press at a window takes the
// place of one the broker has not taken, whichever it was. Once that one has
// left, the window takes no other, and says which it waits on, until Core
// answers; a count that has left stops none
// (TestPress_ACountDoesNotStopTheNextPress). Core's refusal stays on the tile
// until the next press there.
func TestPress_TheLastOneWinsUntilItHasLeft(t *testing.T) {
	t.Parallel()
	const window = "PRESS-LAST"
	eng, _, id := pressWindow(t, window, true)
	for _, d := range pressDoors {
		if err := d.press(eng, id); !errors.Is(err, ErrAskPending) {
			t.Fatalf("%s = %v, want sent", d.name, err)
		}
		if s := onePressOut(t, eng); s.kind != d.kind {
			t.Fatalf("after %s the outbox holds %s alone, want %s", d.name, s.kind, d.kind)
		}
	}
	_ = pressDoors[1].press(eng, id)
	clear := onePressOut(t, eng)
	waits := domain.PressWaits("CLEAR", clear.env.Timestamp)
	testutil.MustNoErr(t, eng.db.AckOutbox(clear.id), "the broker takes the CLEAR")

	for _, d := range pressDoors {
		err := d.press(eng, id)
		var out *PressOut
		if !errors.As(err, &out) || errors.Is(err, ErrAskPending) || err.Error() != waits || !out.Advisory() {
			t.Errorf("%s while the CLEAR is with Core = %v, want %q and not sent", d.name, err, waits)
		}
		if s := onePressOut(t, eng); s.id != clear.id {
			t.Errorf("after it the outbox holds %s, want the CLEAR", s.kind)
		}
	}
	if got := tileSays(eng, window); got != waits {
		t.Errorf("the tile says %q, want %q", got, waits)
	}

	answerPress(t, eng, clear, protocol.AnswerRefused, nil, "the bin changed")

	if p := eng.LocalNodeBins().Presses[window]; p == nil || !p.Refused || p.Text != "CLEAR refused: the bin changed" {
		t.Errorf("the tile says %+v, want Core's refusal", p)
	}
	if err := pressDoors[0].press(eng, id); !errors.Is(err, ErrAskPending) {
		t.Errorf("the next LOAD = %v, want sent", err)
	}
	if got, want := tileSays(eng, window), domain.PressWaits("LOAD", onePressOut(t, eng).env.Timestamp); got != want {
		t.Errorf("the tile says %q, want %q", got, want)
	}
}

// TestPress_ACountDoesNotStopTheNextPress: with a count at Core and not
// answered, the window takes any next press, and the tile says that one alone,
// whatever Core then answers to the count and across a restart.
func TestPress_ACountDoesNotStopTheNextPress(t *testing.T) {
	t.Parallel()
	const window = "PRESS-COUNTED"
	count := pressDoors[3]
	for _, d := range append(slices.Clone(pressDoors), homeClearDoor) {
		for name, status := range map[string]int{"taken": protocol.AnswerOK, "refused": protocol.AnswerRefused} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, the count %s, restart %t", d.name, name, restart), func(t *testing.T) {
					t.Parallel()
					eng, _, id := pressWindow(t, window, true)
					_ = count.press(eng, id)
					counted := onePressOut(t, eng)
					testutil.MustNoErr(t, eng.db.AckOutbox(counted.id), "the broker takes the count")

					if err := d.press(eng, id); !errors.Is(err, ErrAskPending) {
						t.Fatalf("%s while the count is with Core = %v, want sent", d.name, err)
					}
					out := pressesOut(t, eng)
					next := out[len(out)-1]
					if next.kind != d.kind || next.id == counted.id {
						t.Fatalf("the outbox ends with %s in row %d, want the %s after the count's row %d", next.kind, next.id, d.name, counted.id)
					}
					if restart {
						eng = testEngine(t, eng.db)
						eng.adoptPresses()
					}
					waits := domain.PressWaits(d.name, next.env.Timestamp)
					if got := tileSays(eng, window); got != waits {
						t.Errorf("the tile says %q, want %q", got, waits)
					}
					answerPress(t, eng, counted, status, map[string]any{"bin_id": 77, "delta_epoch": 5, "uop_remaining": 31}, "the bin was counted since")
					if got := tileSays(eng, window); got != waits || onePressOut(t, eng).id != next.id {
						t.Errorf("the count answered, the tile says %q, want %q and the %s still out", got, waits, d.name)
					}
					answerPress(t, eng, next, protocol.AnswerRefused, nil, "the bin changed")
					if got := eng.PendingAsks(); got != 0 || len(pressesOut(t, eng)) != 0 {
						t.Errorf("the %s answered, the station holds %d presses and %d rows, want none", d.name, got, len(pressesOut(t, eng)))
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
}{"BIN OFF HOME", protocol.AskClearHome, func(e *Engine, id int64) error {
	_, err := e.ClearLoaderHome(id, drawn(e, id))
	return err
}}

// TestPress_ACountAPressDoesNotBringGoesFirst: a LOAD or a home's clear brings
// Core no count. One still waiting there, sent or not, stays on the outbox ahead
// of it and reaches Core by itself, and the tile says the last press alone,
// across a restart too. Core's answer to the last one takes both off, whatever
// became of the count's.
func TestPress_ACountAPressDoesNotBringGoesFirst(t *testing.T) {
	t.Parallel()
	const window = "PRESS-COUNT-FIRST"
	for _, d := range append(pressDoors[:1:1], homeClearDoor) {
		for _, sent := range []bool{false, true} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, the count sent %t, restart %t", d.name, sent, restart), func(t *testing.T) {
					t.Parallel()
					eng, _, id := pressWindow(t, window, true)
					_ = pressDoors[3].press(eng, id)
					counted := onePressOut(t, eng)
					if sent {
						testutil.MustNoErr(t, eng.db.AckOutbox(counted.id), "the broker takes the count")
					}

					if err := d.press(eng, id); !errors.Is(err, ErrAskPending) {
						t.Fatalf("%s = %v, want sent", d.name, err)
					}

					out := pressesOut(t, eng)
					if len(out) != 2 || out[0].id != counted.id || out[1].kind != d.kind {
						t.Fatalf("the outbox holds %d presses, the last a %s; want the count's row %d, then the %s", len(out),
							out[len(out)-1].kind, counted.id, d.name)
					}
					if restart {
						eng = testEngine(t, eng.db)
						eng.adoptPresses()
					}
					if got, want := tileSays(eng, window), domain.PressWaits(d.name, out[1].env.Timestamp); got != want {
						t.Errorf("the tile says %q, want %q", got, want)
					}
					answerPress(t, eng, out[1], protocol.AnswerRefused, nil, "the bin changed")
					if got := eng.PendingAsks(); got != 0 || len(pressesOut(t, eng)) != 0 {
						t.Errorf("the %s answered, the station holds %d presses and %d rows, want none", d.name, got, len(pressesOut(t, eng)))
					}
				})
			}
		}
	}
}

// TestPress_AClearOrAPushBringsTheCountItReplaces: a CLEAR or a PUSH pressed
// before Core has answered a count of the bin takes it to Core, as it was asked and
// marked as asked again, with what the line has used since; so does the press that takes that one's
// place, and one after a restart, and one where the tile shows another load than
// the count names, which is Core's to judge. One after Core's answer brings none.
func TestPress_AClearOrAPushBringsTheCountItReplaces(t *testing.T) {
	t.Parallel()
	const window = "PRESS-BRINGS"
	clear, push, count := pressDoors[1], pressDoors[2], pressDoors[3]
	used := func(t *testing.T, eng *Engine, n int) {
		_, err := stationlog.Append(eng.db.DB, stationlog.KindDraw, json.RawMessage(fmt.Sprintf(
			`{"seat":9,"cart":77,"in":{"role":"consume"},"out":{"kind":"charged","charge":%d}}`, n)))
		testutil.MustNoErr(t, err, "a stroke")
	}
	for _, c := range []struct {
		name string
		run  func(t *testing.T, eng *Engine, id int64)
		none bool
	}{
		{name: "a CLEAR", run: func(_ *testing.T, eng *Engine, id int64) { _ = clear.press(eng, id) }},
		{name: "a PUSH", run: func(_ *testing.T, eng *Engine, id int64) { _ = push.press(eng, id) }},
		{name: "a CLEAR, the count sent", run: func(t *testing.T, eng *Engine, id int64) {
			testutil.MustNoErr(t, eng.db.AckOutbox(onePressOut(t, eng).id), "the broker takes the count")
			_ = clear.press(eng, id)
		}},
		{name: "a PUSH in a CLEAR's place", run: func(_ *testing.T, eng *Engine, id int64) {
			_ = clear.press(eng, id)
			_ = push.press(eng, id)
		}},
		{name: "a PUSH, the station restarted with the count out", run: func(_ *testing.T, eng *Engine, id int64) {
			readBack(eng)
			_ = push.press(eng, id)
		}},
		{name: "a PUSH in a CLEAR's place, the station restarted between", run: func(_ *testing.T, eng *Engine, id int64) {
			_ = clear.press(eng, id)
			readBack(eng)
			_ = push.press(eng, id)
		}},
		{name: "a CLEAR where the tile shows another load", run: func(t *testing.T, eng *Engine, id int64) {
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, Occupied: true, BinID: 77, Epoch: 6})
			_ = clear.press(eng, id)
		}},
		{name: "a CLEAR, the count refused", none: true, run: func(t *testing.T, eng *Engine, id int64) {
			answerPress(t, eng, onePressOut(t, eng), protocol.AnswerRefused, nil, "the bin was counted since")
			_ = clear.press(eng, id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, true)
			used(t, eng, 4)
			_ = count.press(eng, id)
			asked := *eng.asks.presses[window].press.count
			used(t, eng, 2)
			used(t, eng, 1)
			head, err := stationlog.Head(eng.db.DB)
			testutil.MustNoErr(t, err, "the log's head")
			asked.Again = true

			c.run(t, eng, id)

			out := onePressOut(t, eng)
			got := out.count
			if c.none {
				if got != nil {
					t.Errorf("it brings %+v, want no count", got)
				}
				return
			}
			if got == nil {
				t.Fatal("it brings no count")
			}
			if want := (protocol.CarriedCount{BinCountRequest: asked.BinCountRequest, Since: -3}); !reflect.DeepEqual(*got, want) || got.ActualUOP != 31 || got.LogID == 0 {
				t.Errorf("it brings %+v, want %+v", *got, want)
			}
			if at := pressedAtRow(t, out); out.kind == protocol.AskBinClear && at != (protocol.PressRow{LogEra: head.Era, LogID: head.ID}) {
				t.Errorf("the CLEAR says row %+v, want %+v, the one its count is read to", at, head)
			}
		})
	}
}

// TestPress_ACountGoesByItselfWhenThePressBringingItIsTakenBack: a CLEAR or a
// PUSH that was to bring a count gives its place to a LOAD or a home's clear,
// which brings none. The count goes on the outbox by itself, ahead of that press,
// as it was asked, whether the station restarted before that press, after it or
// not; the tile says the last press alone, and Core's answer to that one takes
// both off.
func TestPress_ACountGoesByItselfWhenThePressBringingItIsTakenBack(t *testing.T) {
	t.Parallel()
	const window = "PRESS-TAKEN-BACK"
	for _, brings := range pressDoors[1:3] {
		for _, d := range append(pressDoors[:1:1], homeClearDoor) {
			for _, restart := range []string{"none", "before it", "after it"} {
				t.Run(fmt.Sprintf("%s in a %s's place, restart %s", d.name, brings.name, restart), func(t *testing.T) {
					t.Parallel()
					eng, _, id := pressWindow(t, window, true)
					_, err := stationlog.Append(eng.db.DB, stationlog.KindDraw, json.RawMessage(`{"seat":9}`))
					testutil.MustNoErr(t, err, "a stroke")
					_ = pressDoors[3].press(eng, id)
					asked := onePressOut(t, eng).count.BinCountRequest
					_ = brings.press(eng, id)
					if restart == "before it" {
						readBack(eng)
					}

					if err := d.press(eng, id); !errors.Is(err, ErrAskPending) {
						t.Fatalf("%s = %v, want sent", d.name, err)
					}

					if restart == "after it" {
						readBack(eng)
					}
					out := pressesOut(t, eng)
					if len(out) != 2 || out[0].kind != protocol.AskBinCount || out[1].kind != d.kind {
						t.Fatalf("the outbox holds %d presses, the first a %s; want the count, then the %s", len(out), out[0].kind, d.name)
					}
					asked.Again = true
					if got := out[0].count.BinCountRequest; !reflect.DeepEqual(got, asked) || got.LogID == 0 || got.PressedAt == nil {
						t.Errorf("the count goes as %+v, want it as it was asked and marked as asked again: %+v", got, asked)
					}
					if got, want := tileSays(eng, window), domain.PressWaits(d.name, out[1].env.Timestamp); got != want {
						t.Errorf("the tile says %q, want %q", got, want)
					}
					answerPress(t, eng, out[1], protocol.AnswerRefused, nil, "the bin changed")
					if got := len(pressesOut(t, eng)); got != 0 {
						t.Errorf("the %s answered, the station holds %d rows, want none", d.name, got)
					}
				})
			}
		}
	}
}

// TestPress_ACountWhoseLoadHasEndedDoesNotGoAgain: the CLEAR that brought a count
// has left and the window shows the bin at a later load, so the count went with
// it: a LOAD that takes the window next goes alone.
func TestPress_ACountWhoseLoadHasEndedDoesNotGoAgain(t *testing.T) {
	t.Parallel()
	const window = "PRESS-LANDED"
	eng, _, id := pressWindow(t, window, true)
	_ = pressDoors[3].press(eng, id)
	_ = pressDoors[1].press(eng, id)
	testutil.MustNoErr(t, eng.db.AckOutbox(onePressOut(t, eng).id), "the broker takes the CLEAR")
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, Occupied: true, BinID: 77, Epoch: 6})

	_ = pressDoors[0].press(eng, id)

	if out := onePressOut(t, eng); out.kind != protocol.AskBinLoad {
		t.Errorf("the outbox holds a %s, want the LOAD alone", out.kind)
	}
}

// TestPress_TheRowItWasPressedAtGoesWithIt: a LOAD, a CLEAR and a home's clear say
// which row of the station's log they were pressed at, whatever is written while
// they wait. One that takes another's place says its own.
func TestPress_TheRowItWasPressedAtGoesWithIt(t *testing.T) {
	t.Parallel()
	const window = "PRESS-ROW"
	for _, d := range append(pressDoors[:2:2], homeClearDoor) {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, true)
			stroke := func() (at stationlog.Ref) {
				at, err := stationlog.Append(eng.db.DB, stationlog.KindDraw, json.RawMessage(`{"seat":9}`))
				testutil.MustNoErr(t, err, "a stroke")
				return at
			}
			for range 2 {
				at := stroke()
				_ = d.press(eng, id)
				stroke()
				if said, want := pressedAtRow(t, onePressOut(t, eng)), (protocol.PressRow{LogEra: at.Era, LogID: at.ID}); said != want {
					t.Errorf("it says row %+v, want %+v, the last as it was pressed", said, want)
				}
			}
		})
	}
}

// pressedAtRow is the row s says it was pressed at.
func pressedAtRow(t *testing.T, s *sentPress) (row protocol.PressRow) {
	t.Helper()
	testutil.MustNoErr(t, json.Unmarshal(s.body, &row), "the press's body")
	return row
}

// readBack is what a restart does to the presses eng holds: what memory had of
// them goes, and boot reads them back from the outbox.
func readBack(eng *Engine) {
	eng.asks.mu.Lock()
	eng.asks.presses, eng.asks.pending = nil, nil
	eng.asks.mu.Unlock()
	eng.adoptPresses()
}

// TestPress_BothLeaveWhenTheDrainerHadReadTheFirst: the drainer has read a LOAD
// before a CLEAR takes its place, and sends it: Core loads the bin, and refuses
// the CLEAR, which names the load before. The station does what the LOAD's yes
// asks, and the tile says the CLEAR was refused.
func TestPress_BothLeaveWhenTheDrainerHadReadTheFirst(t *testing.T) {
	t.Parallel()
	const window = "PRESS-BOTH"
	eng, _, id := pressWindow(t, window, true)
	_ = pressDoors[0].press(eng, id)
	load := onePressOut(t, eng)
	_ = pressDoors[1].press(eng, id)
	clear := onePressOut(t, eng)
	if clear.Epoch != load.Epoch {
		t.Fatalf("the CLEAR names load %d and the LOAD %d: Core would take both", clear.Epoch, load.Epoch)
	}

	answerPress(t, eng, load, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "uop_remaining": 5, "sent_order": "u"}, "")
	if got, want := tileSays(eng, window), domain.PressWaits("CLEAR", clear.env.Timestamp); got != want {
		t.Errorf("after the LOAD's yes the tile says %q, want %q", got, want)
	}
	answerPress(t, eng, clear, protocol.AnswerRefused, nil, "the bin changed")

	rt, err := eng.db.GetProcessNodeRuntime(id)
	testutil.MustNoErr(t, err, "read the seat")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 77 || rt.ActiveBinEpoch != 6 || rt.RemainingUOPCached != 5 {
		t.Errorf("the seat holds %+v, want bin 77 load 6 at 5", rt)
	}
	if got := tileSays(eng, window); got != "CLEAR refused: the bin changed" || eng.PendingAsks() != 0 {
		t.Errorf("the tile says %q with %d asks held, want the CLEAR's refusal and 0", got, eng.PendingAsks())
	}
}

// TestPress_IsReadBackAtBoot: a station started since the press says the same
// line, from the same time, whether or not the broker had taken the press, and
// shows Core's refusal of it.
func TestPress_IsReadBackAtBoot(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		for name, sent := range map[string]bool{"not sent": false, "sent": true} {
			t.Run(d.name+", "+name, func(t *testing.T) {
				t.Parallel()
				window := fmt.Sprintf("PRESS-BOOT-%d", i)
				first, _, id := pressWindow(t, window, true)
				_ = d.press(first, id)
				s := onePressOut(t, first)
				if sent {
					testutil.MustNoErr(t, first.db.AckOutbox(s.id), "the broker takes it")
				}

				eng := testEngine(t, first.db)
				eng.adoptPresses()

				if got, want := tileSays(eng, window), domain.PressWaits(d.name, s.env.Timestamp); got != want {
					t.Errorf("after the restart the tile says %q, want %q", got, want)
				}
				answerPress(t, eng, s, protocol.AnswerRefused, nil, "the bin changed")
				if got := tileSays(eng, window); got != d.name+" refused: the bin changed" || len(pressesOut(t, eng)) != 0 {
					t.Errorf("answered, the tile says %q with %d rows out, want Core's refusal and none", got, len(pressesOut(t, eng)))
				}
			})
		}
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
				eng = testEngine(t, eng.db)
				eng.adoptPresses()
			}
			answerPress(t, eng, s, protocol.AnswerRefused, nil, "the bin changed")
			if got, want := tileSays(eng, window), button+" refused: the bin changed"; got != want {
				t.Errorf("refused, the tile says %q, want %q", got, want)
			}
		})
	}
}

// TestPress_AnOldAnswersRowsAreNotTaken: the bins rows of Core's refusal are
// the bins copy's at once; not those of one to a press old enough to have been
// asked again, which Core may be repeating from before the window changed.
func TestPress_AnOldAnswersRowsAreNotTaken(t *testing.T) {
	t.Parallel()
	for age, want := range map[time.Duration]int64{0: 0, time.Minute: 77} {
		eng, _, id := pressWindow(t, "PRESS-ROWS", true)
		_ = pressDoors[1].press(eng, id)
		s := onePressOut(t, eng)
		ageOutbox(t, eng, age)
		eng.HandleEdgeAnswer(answerTo(&s.env), &protocol.EdgeAnswer{Kind: s.kind, Status: protocol.AnswerRefused,
			Sentence: "the bin changed", Rows: []protocol.NodeBinsRow{{Node: "PRESS-ROWS", State: protocol.BinsStateEmpty}}})
		if got := heldBin(eng, "PRESS-ROWS"); got != want {
			t.Errorf("refused %v after the press, the tile draws bin %d, want %d", age, got, want)
		}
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
		_, err = eng.setSeatCountLocked(processes.CarrierOf(rt), nil, 3, 77, rt.ActiveBinEpoch, "")
		testutil.MustNoErr(t, err, "the seat counts down since")
		before := windowSays(t, eng, id, window)

		answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "uop_remaining": 5, "sent_order": "u2"}, "")

		if got := windowSays(t, eng, id, window); got != before {
			t.Errorf("%s answered twice: the station holds\n %s\nwant\n %s", d.name, got, before)
		}
	}
}

// TestPress_AfterARestartTheSeatThatHoldsTheBinTakesTheAnswer: a window worked
// by two lines has a seat for each, and a press read back at boot does not say
// which was tapped. The one whose seat holds the bin takes the answer; with
// none, the one every message from Core that names no order goes to.
func TestPress_AfterARestartTheSeatThatHoldsTheBinTakesTheAnswer(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"the second line's seat holds it": true, "neither seat holds it": false} {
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
			took, other := one, two
			if held {
				bin := int64(77)
				testutil.MustNoErr(t, first.db.SetProcessNodeRuntimeWithBinAndEpoch(two, nil, &bin, 5, 9), "the bin at its seat")
				took, other = two, one
			}
			_ = pressDoors[1].press(first, two)
			s := onePressOut(t, first)

			eng := testEngine(t, first.db)
			eng.adoptPresses()
			answerPress(t, eng, s, protocol.AnswerOK, map[string]any{"bin_id": 77, "delta_epoch": 6, "sent_order": "u"}, "")

			for id, want := range map[int64]bool{took: true, other: false} {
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

// ageOutbox puts eng's outbox rows back by age: when written, and when sent.
func ageOutbox(t *testing.T, eng *Engine, age time.Duration) {
	t.Helper()
	at := time.Now().UTC().Add(-age).Format("2006-01-02 15:04:05")
	_, err := eng.db.Exec(`UPDATE outbox SET created_at = ?, sent_at = CASE WHEN sent_at IS NULL THEN NULL ELSE ? END`, at, at)
	testutil.MustNoErr(t, err, "age the outbox")
	eng.asks.mu.Lock()
	defer eng.asks.mu.Unlock()
	for _, p := range eng.asks.pending {
		p.press.at = p.press.at.Add(-age)
	}
}

// TestPress_ASecondCopyGoesOnlyWhileCoreKeepsItsAnswer: a press sent and not
// answered goes again on an ack, the same message, before a restart and after
// one: Core repeats the answer it gave. Not one just sent, whose answer is on
// its way; not to a Core that does not check late presses; and not one made a
// day ago, whose answer Core may have dropped: Core would act on the copy, and a
// count would put back the old number.
//
// Scar: a station that asked again at boot with no such limit would have undone
// a day's draws on a line with a day-old count.
func TestPress_ASecondCopyGoesOnlyWhileCoreKeepsItsAnswer(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		age   time.Duration
		sent  bool
		keeps bool
		again bool
	}{
		{"sent a moment ago", protocol.AskTTL / 2, true, true, false},
		{"sent a minute ago", time.Minute, true, true, true},
		{"not sent", time.Minute, false, true, true},
		{"sent an hour ago, and Core is an older one now", time.Hour, true, false, false},
		{"sent an hour before Core drops its answer", outbox.MessageRetentionPeriod - time.Hour, true, true, true},
		{"sent when Core may have dropped its answer", outbox.MessageRetentionPeriod + time.Minute, true, true, false},
	} {
		for name, restart := range map[string]bool{"": false, ", after a restart": true} {
			t.Run(c.name+name, func(t *testing.T) {
				t.Parallel()
				eng, _, id := pressWindow(t, "PRESS-AGAIN", true)
				_ = pressDoors[3].press(eng, id)
				s := onePressOut(t, eng)
				if c.sent {
					testutil.MustNoErr(t, eng.db.AckOutbox(s.id), "the broker takes it")
				}
				ageOutbox(t, eng, c.age)
				if restart {
					made := eng.asks.presses["PRESS-AGAIN"].press.at
					eng = testEngine(t, eng.db)
					eng.adoptPresses()
					eng.asks.presses["PRESS-AGAIN"].press.at = made
				}

				coreKeepsPresses(eng, c.keeps)

				waiting, err := eng.db.ListPendingOutbox(10)
				testutil.MustNoErr(t, err, "the outbox")
				if (len(waiting) == 1) != c.again {
					t.Errorf("presses to send after the ack = %d, want one: %v", len(waiting), c.again)
				}
				if got := onePressOut(t, eng); got.env.ID != s.env.ID {
					t.Errorf("it goes as message %s, want the first copy's %s", got.env.ID, s.env.ID)
				}
			})
		}
	}
}

// TestPress_WhatEndsAWaitWithNoAnswer: a press the broker took, whose answer
// never comes. The line goes, and the window takes the next press, when the bins
// copy shows the load pressed on has gone from the window; and the window takes
// the next press once Core would no longer repeat its answer. A copy that shows
// that load, or cannot say, changes neither. A count stops no next press.
func TestPress_WhatEndsAWaitWithNoAnswer(t *testing.T) {
	t.Parallel()
	const window = "PRESS-LANDED"
	for _, d := range pressDoors {
		for _, c := range []struct {
			name        string
			row         protocol.NodeBinsRow
			age         time.Duration
			says, takes bool
		}{
			{"the same load", protocol.NodeBinsRow{Occupied: true, BinID: 77, Epoch: 5}, 0, true, false},
			{"a node Core does not know", protocol.NodeBinsRow{State: protocol.BinsStateUnknown}, 0, true, false},
			{"a later load of the bin", protocol.NodeBinsRow{Occupied: true, BinID: 77, Epoch: 6}, 0, false, true},
			{"another bin", protocol.NodeBinsRow{Occupied: true, BinID: 78, Epoch: 5}, 0, false, true},
			{"no bin", protocol.NodeBinsRow{}, 0, false, true},
			{"the same load, a day on", protocol.NodeBinsRow{Occupied: true, BinID: 77, Epoch: 5}, outbox.MessageRetentionPeriod, true, true},
		} {
			t.Run(d.name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				eng, _, id := pressWindow(t, window, true)
				_ = d.press(eng, id)
				s := onePressOut(t, eng)
				testutil.MustNoErr(t, eng.db.AckOutbox(s.id), "the broker takes it")
				ageOutbox(t, eng, c.age)
				c.row.Node = window
				holdActableBins(t, eng, c.row)

				if got := tileSays(eng, window) != ""; got != c.says {
					t.Errorf("the tile says it waits: %v, want %v", got, c.says)
				}
				_, _, err := eng.askPress(id, protocol.AskBinPush, protocol.BinPushRequest{NodeName: window, BinID: 90, Epoch: 1})
				takes, stay := c.takes, 0
				if d.kind == protocol.AskBinCount { // it stops none, and stays ahead of one that does not bring it
					takes, stay = true, 1
				}
				if got := errors.Is(err, ErrAskPending); got != takes {
					t.Errorf("the next press = %v, taken want %v", err, takes)
				}
				if out := pressesOut(t, eng); len(out) != 1+stay || (out[stay].id != s.id) != takes {
					t.Errorf("the outbox holds %d presses, the first's row being %d; want %d, taken %v", len(out), s.id, 1+stay, takes)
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
