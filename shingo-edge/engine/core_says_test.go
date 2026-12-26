package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/corelink"
	"shingoedge/domain"
	"shingoedge/store"
)

// coreSaidAck is an ack in which Core says kinds, that it keeps presses, and
// the station's name.
func coreSaidAck(kinds []string) *protocol.EdgeHeartbeatAck {
	name := "SYN STATION"
	return &protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: kinds, KeepPresses: true, DisplayName: &name}
}

// silentAfterARestart is eng's database read by the next run, with every tap's
// wait for Core run out.
func silentAfterARestart(t *testing.T, eng *Engine) *Engine {
	t.Helper()
	again := restartedEdge(t, eng)
	again.asks.mu.Lock()
	defer again.asks.mu.Unlock()
	again.asks.waitClock = waitRunOut{clock.Real()}
	return again
}

// TestCoreSays_APressAfterARestartWaitsForCore: a restarted station still knows
// what Core answered, that Core checks a late press, and the station's name. So
// a press made before Core is heard goes with no expiry and waits, as one made
// while a running station's Core is silent does.
func TestCoreSays_APressAfterARestartWaitsForCore(t *testing.T) {
	t.Parallel()
	for i, d := range pressDoors {
		before, _, id := pressWindow(t, "SAYS-"+string(rune('A'+i)), false)
		before.OnCoreAck(coreSaidAck(protocol.AskKinds()))
		eng := silentAfterARestart(t, before)

		err := d.press(eng, id)

		out := pressesOut(t, eng)
		if len(out) != 1 || out[0].kind != d.kind || out[0].key != protocol.OutboxPress {
			t.Errorf("%s after a restart = %v with %+v on the outbox, want it there and kept", d.name, err, out)
			continue
		}
		if waits := domain.PressWaits(out[0].what(), out[0].env.Timestamp); !errors.Is(err, ErrAskPending) || err.Error() != waits {
			t.Errorf("%s after a restart = %v, want %q", d.name, err, waits)
		}
		if got := eng.StationName(); got != "SYN STATION" {
			t.Errorf("after a restart the station's name is %q, want the one Core last sent", got)
		}
	}
}

// TestCoreSays_AnOlderCoresAnswerEndsThePress: Core was put back to a version
// that does not answer a CLEAR while the station was down. The press the station
// still took is refused in that Core's words and leaves the outbox; from its
// first ack on none is sent, and the next restart knows it.
func TestCoreSays_AnOlderCoresAnswerEndsThePress(t *testing.T) {
	t.Parallel()
	before, _, id := pressWindow(t, "SAYS-OLD", false)
	before.OnCoreAck(coreSaidAck(protocol.AskKinds()))
	eng := silentAfterARestart(t, before)
	clear := pressDoors[1]
	if err := clear.press(eng, id); !errors.Is(err, ErrAskPending) {
		t.Fatalf("fixture: the CLEAR = %v, want it waiting", err)
	}
	const says = "this Core does not answer it"
	sent := pressesOut(t, eng)[0]
	eng.HandleEdgeAnswer(&protocol.Envelope{CorID: sent.env.ID},
		&protocol.EdgeAnswer{Kind: sent.kind, Status: protocol.AnswerUnknownKind, Sentence: says})
	if tile := eng.tilePresses()["SAYS-OLD"]; tile == nil || !tile.Refused || !strings.Contains(tile.Text, says) {
		t.Errorf("the tile says %+v, want the CLEAR refused in Core's words", tile)
	}
	if out := pressesOut(t, eng); len(out) != 0 {
		t.Errorf("%d presses left on the outbox, want none", len(out))
	}

	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: []string{protocol.AskBinLoad}})
	if err := clear.press(eng, id); !errors.Is(err, corelink.ErrCoreOlder) {
		t.Errorf("a CLEAR once Core said it answers none = %v, want it refused", err)
	}
	if err := clear.press(silentAfterARestart(t, eng), id); !errors.Is(err, corelink.ErrCoreNotHeard) {
		t.Errorf("a CLEAR in the run after, at a Core that did not check a late press = %v, want it refused", err)
	}
}

// TestCoreSays_IsWrittenOnlyWhenItChanges: an ack that says of Core what the
// last one did writes nothing; one that says another thing writes one row.
func TestCoreSays_IsWrittenOnlyWhenItChanges(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	eng.OnCoreAck(coreSaidAck([]string{protocol.AskBinLoad, protocol.AskBinClear}))
	again := restartedEdge(t, eng)
	for _, c := range []struct {
		say  string
		on   *Engine
		ack  *protocol.EdgeHeartbeatAck
		rows int64
	}{
		{"the same", eng, coreSaidAck([]string{protocol.AskBinLoad, protocol.AskBinClear}), 0},
		{"the same, to the run that read it back", again, coreSaidAck([]string{protocol.AskBinLoad, protocol.AskBinClear}), 0},
		{"one kind more", eng, coreSaidAck([]string{protocol.AskBinLoad, protocol.AskBinClear, protocol.AskBinPush}), 1},
	} {
		ackSays(c.on, kindsNow(c.on), true) // the log's own row for the link goes with this one
		before := totalChanges(t, c.on.db)
		c.on.OnCoreAck(c.ack)
		if got := totalChanges(t, c.on.db) - before; got != c.rows {
			t.Errorf("an ack saying %s wrote %d rows, want %d", c.say, got, c.rows)
		}
	}
}

// TestCoreSays_OneThatCannotBeReadIsDropped: the station starts, takes no press
// Core may not know, and the next ack writes it again.
func TestCoreSays_OneThatCannotBeReadIsDropped(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"cut off":                 `{"asks":["bin.lo`,
		"a later version's shape": `{"asks":{"bin.load":1},"keep_presses":true}`,
	} {
		db := testEngineDB(t)
		testutil.MustNoErr(t, db.SaveFeedCopy(store.FeedCopy{Feed: corelink.Key, Body: body}), "the kept row")
		eng := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
		eng.Start()
		if eng.CoreAnswers(protocol.AskBinLoad) || eng.link.ChecksLate() {
			t.Errorf("%s: something of it is held", name)
		}
		eng.OnCoreAck(coreSaidAck([]string{protocol.AskBinLoad}))
		eng.Stop()
		if again := restartedEdge(t, eng); !again.CoreAnswers(protocol.AskBinLoad) {
			t.Errorf("%s: the next ack's word was not kept", name)
		}
	}
}

// askingButton is a button whose press asks Core, by the words its refusal names
// it with: on a station of its own, at a Core that keeps presses and answers none.
type askingButton struct {
	says, kind string
	on         func(t *testing.T) (eng *Engine, press func(*Engine) error)
}

// askingButtons has one button for every kind of press
// (TestCoreAnswers_AnOlderCoreGetsNoPress checks that none is left out).
var askingButtons = append(windowButtons(),
	askingButton{"UNHOLD", protocol.AskQualityHold, func(t *testing.T) (*Engine, func(*Engine) error) {
		at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		eng, _, _ := pressWindow(t, "ASKS-UNHOLD", true)
		heldBins(t, eng, "d1", protocol.HeldBinRow{BinID: 9, HoldAt: &at, Epoch: 4})
		return eng, func(e *Engine) error { return e.ClearBinQualityHold(9, "SYN-OPERATOR") }
	}},
	askingButton{"BIN OFF HOME", protocol.AskClearHome, func(t *testing.T) (*Engine, func(*Engine) error) {
		eng, home := homeAtASilentCore(t, true)
		return eng, func(e *Engine) error { _, err := e.ClearLoaderHome(home, drawn(e, home)); return err }
	}},
	askingButton{"REQUEST EMPTY PART-A", protocol.AskLoaderRetrieve, func(t *testing.T) (*Engine, func(*Engine) error) {
		eng, at := requestStation(t, "produce", true)
		return eng, func(e *Engine) error { _, err := e.RequestEmptyBin(at["RQ-W1"], "PART-A"); return err }
	}},
	askingButton{"REQUEST FULL PART-A", protocol.AskLoaderRetrieve, func(t *testing.T) (*Engine, func(*Engine) error) {
		eng, at := requestStation(t, "consume", true)
		return eng, func(e *Engine) error { _, err := e.RequestFullBin(at["RQ-W1"], "PART-A"); return err }
	}},
)

// windowButtons is the four presses at a window (pressDoors).
func windowButtons() (out []askingButton) {
	for i, d := range pressDoors {
		out = append(out, askingButton{d.name, d.kind, func(t *testing.T) (*Engine, func(*Engine) error) {
			eng, _, id := pressWindow(t, fmt.Sprintf("ASKS-%d", i), true)
			return eng, func(e *Engine) error { return d.press(e, id) }
		}})
	}
	return out
}

// kindsBut is every ask kind of this build but kind.
func kindsBut(kind string) []string {
	return slices.DeleteFunc(protocol.AskKinds(), func(k string) bool { return k == kind })
}

// TestCoreAnswers_AnOlderCoreGetsNoPress: at a Core whose ack does not name its
// kind, every button that asks Core says that Core must be updated, in the same
// words and with no kind's name in them. Nothing is sent and nothing waits.
func TestCoreAnswers_AnOlderCoreGetsNoPress(t *testing.T) {
	t.Parallel()
	left := slices.DeleteFunc(protocol.AskKinds(), func(k string) bool { return !protocol.AskIsPress(k) })
	for _, b := range askingButtons {
		left = slices.DeleteFunc(left, func(k string) bool { return k == b.kind })
		t.Run(b.says, func(t *testing.T) {
			t.Parallel()
			eng, press := b.on(t)
			eng.setAskKinds(kindsBut(b.kind))

			err := press(eng)

			if want := "cannot " + b.says + " — Core must be updated, nothing was done"; err == nil || err.Error() != want || WaitsOnCore(err) {
				t.Errorf("pressed = %v, want %q, as a refusal that does not end by itself", err, want)
			}
			if out, says := pressesOut(t, eng), eng.tilePresses(); len(out) != 0 || len(says) != 0 {
				t.Errorf("%d presses on the outbox and %d said on the screens, want none", len(out), len(says))
			}
		})
	}
	if len(left) != 0 {
		t.Errorf("no button here sends %v: add one for each", left)
	}
}

// TestCoreAnswers_NotHeardYetWaits: a station that has just started, and knows
// from the run before that Core checks a late press, takes one of a kind that
// Core did not answer then: it may have been updated since. The press waits, as
// any other.
func TestCoreAnswers_NotHeardYetWaits(t *testing.T) {
	t.Parallel()
	for _, b := range askingButtons {
		t.Run(b.says, func(t *testing.T) {
			t.Parallel()
			eng, press := b.on(t)
			lastRunsWord(t, eng, kindsBut(b.kind)...)
			wantKept(t, eng, b, press(eng))
		})
	}
}

// wantKept fails the test unless b's press is the one on the outbox, with no
// expiry, and the tap says it waits.
func wantKept(t *testing.T, eng *Engine, b askingButton, err error) {
	t.Helper()
	out := pressesOut(t, eng)
	if len(out) != 1 || out[0].kind != b.kind || out[0].key != protocol.OutboxPress {
		t.Fatalf("%s = %v with %+v on the outbox, want it there and kept", b.says, err, out)
	}
	if waits := domain.PressWaits(b.says, out[0].env.Timestamp); !errors.Is(err, ErrAskPending) || err.Error() != waits {
		t.Errorf("%s = %v, want %q", b.says, err, waits)
	}
}

// TestCoreAnswers_WithNoWordOfCore: a station that no ack has reached, or that
// lost what the last one said, takes no press on what the bins copy shows: an
// older Core names the load there too, and acts on a late CLEAR. It says that
// Core has not answered, as a notice. A held list that names a load came from a
// Core that checks one, so with one every button's press waits.
func TestCoreAnswers_WithNoWordOfCore(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	for _, b := range askingButtons {
		t.Run(b.says, func(t *testing.T) {
			t.Parallel()
			eng, press := b.on(t)
			beforeAnyAck(eng)
			if b.kind != protocol.AskQualityHold { // its own row names one
				err := press(eng)
				if want := "cannot " + b.says + " — Core has not answered, nothing was done"; err == nil || err.Error() != want || !WaitsOnCore(err) {
					t.Errorf("pressed = %v, want the notice %q", err, want)
				}
				if out := pressesOut(t, eng); len(out) != 0 {
					t.Fatalf("%d presses on the outbox, want none", len(out))
				}
				heldBins(t, eng, "an older Core's", protocol.HeldBinRow{BinID: 9, HoldAt: &at})
				if err := press(eng); !WaitsOnCore(err) || errors.Is(err, ErrAskPending) {
					t.Errorf("with a held list that names no load = %v, want the same notice", err)
				}
				heldBins(t, eng, "a checking Core's", protocol.HeldBinRow{BinID: 9, HoldAt: &at, Epoch: 4})
			}
			wantKept(t, eng, b, press(eng))
		})
	}
}
