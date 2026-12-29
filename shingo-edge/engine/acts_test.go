package engine

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/logship"
	ordermgr "shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// acts_test.go: a press that is a row of the station's log: read back at boot,
// named to Core while it waits, and ended by its answer's row.

// actAt is an act of kind at the seat of process node id, pressed min minutes past
// ten, as a row of the log: its uuid, and its row. It names the node its ask does.
func actAt(t *testing.T, db *store.DB, id int64, uuid, kind string, bin int64, ask any, min int) stationlog.Ref {
	t.Helper()
	raw, err := json.Marshal(ask)
	testutil.MustNoErr(t, err, "the ask")
	p, err := pressOf(kind, raw, time.Time{})
	testutil.MustNoErr(t, err, "the press")
	ref, err := stationlog.AppendSeat(db.DB, stationlog.KindAct, id, protocol.LogAct{Act: uuid, Kind: kind, Node: p.NodeName, Seat: id, Bin: bin,
		At: stationlog.Stamp(pressedAtTen(min)), Ask: raw})
	testutil.MustNoErr(t, err, "the act's row")
	return ref
}

// pressedAtTen is min minutes past ten.
func pressedAtTen(min int) time.Time { return time.Date(2026, 1, 2, 10, min, 0, 0, time.UTC) }

// answerRow is the row of Core's answer to an act.
func answerRow(t *testing.T, db *store.DB, uuid string, status int, says string) {
	t.Helper()
	_, err := stationlog.Append(db.DB, stationlog.KindAnswer, stationlog.Answer{Act: uuid, Status: status, Sentence: says})
	testutil.MustNoErr(t, err, "the answer's row")
}

// answersIn is every answer the log holds, as "act status sentence", in order.
func answersIn(t *testing.T, db *store.DB) (out []string) {
	t.Helper()
	acts, err := stationlog.ReadActs(db.DB)
	testutil.MustNoErr(t, err, "read the acts")
	for _, a := range acts {
		if a.Answer != nil {
			out = append(out, fmt.Sprintf("%s %d %s", a.Act, a.Answer.Status, a.Answer.Sentence))
		}
	}
	return out
}

// shipsItsLog has eng hold a shipper of its log that sends nowhere, and its book of
// the presses in it as it is now, as a station that has started does.
func shipsItsLog(eng *Engine) {
	eng.SetStationLogShipper(logship.New(eng.db.DB, func([]byte) error { return nil }, "edge.a"))
	eng.asks.mu.Lock()
	eng.asks.read = false // a fixture's ack may have had it read before the rows were there
	eng.asks.mu.Unlock()
	adoptActs(eng)
}

// takesActs is an ack from a Core that takes the acts of kinds.
func takesActs(eng *Engine, kinds ...string) {
	at, _ := eng.link.LastAck()
	ack := coreSaidAck(protocol.AskKinds())
	ack.Acts = kinds
	eng.link.Ack(ack, at, time.Time{})
	if err := eng.link.Keep(); err != nil {
		panic(err) // a fixture's own word
	}
}

// actsIn is every act eng's log holds, with its answer, in order.
func actsIn(t *testing.T, eng *Engine) []stationlog.Act {
	t.Helper()
	acts, err := stationlog.ReadActs(eng.db.DB)
	testutil.MustNoErr(t, err, "read the acts")
	return acts
}

// actKinds is every kind of act.
var actKinds = []string{protocol.AskBinLoad, protocol.AskBinClear, protocol.AskBinPush, protocol.AskBinCount,
	protocol.AskClearHome, protocol.AskQualityHold, protocol.AskLoaderRetrieve}

// TestActs_APressIsOneRowOfTheLog: at a Core that takes it, each press is one row
// of the station's log and nothing else: no message, and no receipt of the bin a
// robot brought, which Core's door gives. The row says what the person's screen
// showed, the seat's count as it stood and the ask that says the same, which names
// no row, time or count of its own, nor what is ahead of it. The person hears that
// it waits, the tile and the heartbeat say so, and it waits on after a restart.
func TestActs_APressIsOneRowOfTheLog(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	const window = "ACTS-PRESS"
	at77 := protocol.LogAct{Node: window, Bin: 77, Placed: 31}
	ofBin := func(ask string) string { return `{"node_name":"` + window + `","bin_id":77,` + ask + `}` }
	for _, c := range []struct {
		name, kind string
		press      func(e *Engine, id int64) error
		want       protocol.LogAct
		ask        string
	}{
		{"LOAD", protocol.AskBinLoad, pressDoors[0].press, at77, ofBin(`"epoch":5,"expect":"bare","payload_code":"PART-W","uop_count":5,"manifest":[{"part_number":"PN-SC","quantity":40,"description":"synthetic"}],"core_sends":true`)},
		{"CLEAR", protocol.AskBinClear, pressDoors[1].press, at77, ofBin(`"epoch":5,"core_sends":true`)},
		{"PUSH", protocol.AskBinPush, pressDoors[2].press, at77, `{"bin_id":77,"node_name":"` + window + `","epoch":5}`},
		{"COUNT", protocol.AskBinCount, pressDoors[3].press, at77, ofBin(`"epoch":5,"actual_uop":31,"actor":"pat"`)},
		{"BRING PARTIAL HOME", protocol.AskClearHome, homeClearDoor.press, protocol.LogAct{Node: window, Bin: 77},
			`{"home_node":"` + window + `","bin_id":77,"epoch":5}`},
		{"UNHOLD", protocol.AskQualityHold, func(e *Engine, _ int64) error {
			return e.ClearBinQualityHold(ordermgr.SeenBin{ID: 9, Epoch: 4, HoldAt: &at}, "pat")
		}, protocol.LogAct{Bin: 9}, `{"bin_id":9,"by":"pat","hold":false,"epoch":4,"hold_at":"2026-05-01T10:00:00Z"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, true)
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 77, Epoch: 5, Occupied: true, PlacedSeq: 31})
			scDeliveredRetrieve(t, eng.db, "acts-brought", protocol.OrderTypeRetrieveEmpty, id, true, window)
			_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET active_bin_id=77, remaining_uop_cached=12 WHERE process_node_id=?`, id)
			testutil.MustNoErr(t, err, "bin 77 at the seat")
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			_, err = eng.db.Exec(`DELETE FROM outbox`)
			testutil.MustNoErr(t, err, "an outbox with nothing on it")
			before, err := stationlog.Head(eng.db.DB)
			testutil.MustNoErr(t, err, "the log's head")

			pressed := c.press(eng, id)

			acts := actsIn(t, eng)
			if len(acts) != 1 {
				t.Fatalf("pressed = %v, and the log holds %d acts, want 1", pressed, len(acts))
			}
			got := acts[0]
			made, err := time.Parse(protocol.LogTimeLayout, got.At)
			testutil.MustNoErr(t, err, "when it was pressed")
			waits := domain.PressWaits(c.name, made)
			if !errors.Is(pressed, ErrAskPending) || pressed.Error() != waits {
				t.Errorf("the person hears %v, want %q", pressed, waits)
			}
			if got.Ref.ID != before.ID+1 {
				t.Errorf("the act is row %d after row %d, want the next one", got.Ref.ID, before.ID)
			}
			if string(got.Ask) != c.ask {
				t.Errorf("its ask is %s, want %s", got.Ask, c.ask)
			}
			want := c.want
			want.Kind, want.Seat, want.Act, want.At, want.Ask = c.kind, id, got.Act, got.At, got.Ask
			if c.kind == protocol.AskQualityHold {
				want.Seat = 0
			}
			if got.Act == "" || !reflect.DeepEqual(got.LogAct, want) {
				t.Errorf("the act is %+v, want %+v", got.LogAct, want)
			}
			var after sql.NullInt64
			testutil.MustNoErr(t, eng.db.QueryRow(`SELECT json_extract(body, '$.after.count') FROM station_log WHERE era=? AND id=?`,
				got.Ref.Era, got.Ref.ID).Scan(&after), "the seat's count on the row")
			if after.Valid != (want.Seat != 0) || (after.Valid && after.Int64 != 12) {
				t.Errorf("the row holds the seat's count %+v, want 12 of a seat and none of none", after)
			}
			msgs, err := eng.db.ListPendingOutbox(10)
			testutil.MustNoErr(t, err, "the outbox")
			if len(msgs) != 0 {
				t.Errorf("the station sent %d messages (%s), want none", len(msgs), msgs[0].MsgType)
			}
			said := func(e *Engine) string {
				if p := e.asks.tilePresses()[cmp.Or(want.Node, binPlace(want.Bin))]; p != nil {
					return p.Text
				}
				return ""
			}
			list := []protocol.LogActWait{{Act: got.Act, Kind: c.kind, Era: got.Ref.Era, Row: got.Ref.ID, Bin: want.Bin}}
			again := silentAfterARestart(t, eng)
			shipsItsLog(again)
			for when, e := range map[string]*Engine{"pressed": eng, "after a restart": again} {
				if l := e.asks.Through(got.Ref); said(e) != waits || !slices.Equal(l.Acts, list) {
					t.Errorf("%s: the screen says %q and Core is told %+v, want %q and %+v", when, said(e), l.Acts, waits, list)
				}
			}
		})
	}
}

// TestActs_WhichCoreGetsThePressAsARow: a press is a row of the log for a Core
// that takes its kind so, by its last ack or, until it is heard, the one before the
// restart. Any other gets what it got before, and so does one that takes it while
// the place has an ask still waiting, which a row cannot name, or while the station
// could not read which presses wait.
func TestActs_WhichCoreGetsThePressAsARow(t *testing.T) {
	t.Parallel()
	const window = "ACTS-WHICH"
	for _, c := range []struct {
		name      string
		before    func(eng *Engine, id int64) *Engine
		acts, out int
	}{
		{"it takes a CLEAR", func(eng *Engine, _ int64) *Engine { takesActs(eng, actKinds...); return eng }, 1, 0},
		{"it takes a LOAD alone", func(eng *Engine, _ int64) *Engine { takesActs(eng, protocol.AskBinLoad); return eng }, 0, 1},
		{"it names none", func(eng *Engine, _ int64) *Engine { return eng }, 0, 1},
		{"silent since a restart, and took it before", func(eng *Engine, _ int64) *Engine {
			ack := coreSaidAck(protocol.AskKinds())
			ack.Acts = actKinds
			eng.OnCoreAck(ack)
			again := silentAfterARestart(t, eng)
			shipsItsLog(again)
			return again
		}, 1, 0},
		{"silent since a restart, and took a LOAD alone", func(eng *Engine, _ int64) *Engine {
			ack := coreSaidAck(protocol.AskKinds())
			ack.Acts = []string{protocol.AskBinLoad}
			eng.OnCoreAck(ack)
			again := silentAfterARestart(t, eng)
			shipsItsLog(again)
			return again
		}, 1, 0},
		{"never heard, and its held list names a load", func(eng *Engine, _ int64) *Engine {
			at := clock.Now()
			heldBins(t, eng, "a checking Core's", protocol.HeldBinRow{BinID: 9, HoldAt: &at, Epoch: 4})
			beforeAnyAck(eng)
			return eng
		}, 1, 0},
		{"the presses of its log not read", func(eng *Engine, _ int64) *Engine {
			takesActs(eng, actKinds...)
			eng.asks.read = false
			return eng
		}, 0, 1},
		{"a log with no shipper", func(eng *Engine, _ int64) *Engine {
			takesActs(eng, actKinds...)
			eng.logShipper.Store(nil)
			return eng
		}, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, false)
			shipsItsLog(eng)
			eng = c.before(eng, id)

			if err := pressDoors[1].press(eng, id); !errors.Is(err, ErrAskPending) {
				t.Fatalf("CLEAR = %v, want it sent", err)
			}

			out := slices.DeleteFunc(pressesOut(t, eng), func(s *sentPress) bool { return s.key == inLog })
			if acts := actsIn(t, eng); len(acts) != c.acts || len(out) != c.out {
				t.Errorf("the log holds %d presses and the outbox %d, want %d and %d", len(acts), len(out), c.acts, c.out)
			}
		})
	}
}

// TestActs_TheSamePressAgainIsThatPress: the same button with the same content,
// while the press before it waits, is that press: one row, and the person reads
// that it waits. Another number is another press and names the one it waits behind,
// and so is the first number again after it. A restart changes nothing of that.
func TestActs_TheSamePressAgainIsThatPress(t *testing.T) {
	t.Parallel()
	const window = "ACTS-AGAIN"
	eng, _, id := pressWindow(t, window, true)
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	press := func(what string, door func() error, rows int, behind int) {
		t.Helper()
		err := door()
		var out *PressOut
		if !errors.As(err, &out) || !out.Sent {
			t.Fatalf("%s = %v, want it sent", what, err)
		}
		acts := actsIn(t, eng)
		if len(acts) != rows {
			t.Fatalf("%s: the log holds %d presses, want %d", what, len(acts), rows)
		}
		last, want := acts[rows-1], ""
		if behind > 0 {
			want = acts[behind-1].Act
		}
		if last.Behind != want {
			t.Errorf("%s: the last press waits behind %q, want %q", what, last.Behind, want)
		}
	}
	count := func(n int) func() error {
		return func() error { return eng.RecordBinCount(id, drawn(eng, id), n, "pat") }
	}
	load := func() error {
		return eng.LoadBin(id, drawn(eng, id), "PART-W", declaredUOP(5), []protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 5, Description: `"A" & <B>`}})
	}
	press("COUNT 31", count(31), 1, 0)
	press("COUNT 31 again", count(31), 1, 0)
	press("COUNT 33", count(33), 2, 1)
	press("COUNT 31 after it", count(31), 3, 2)
	press("LOAD", load, 4, 3)
	eng = silentAfterARestart(t, eng)
	shipsItsLog(eng)
	press("LOAD again after a restart", load, 4, 3)
	press("CLEAR", func() error { return pressDoors[1].press(eng, id) }, 5, 4)

	eng, at := requestStation(t, "consume", true)
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	full := func(part string, bin int64) func() error {
		return func() error {
			_, err := eng.RequestFullBin(at["RQ-W1"], part, []domain.TileSeen{{NodeID: at["RQ-W1"], Node: "RQ-W1", BinID: &bin}})
			return err
		}
	}
	press("REQUEST FULL", full("PART-A", 9), 1, 0)
	press("REQUEST FULL again, the bin gone from its tile", full("PART-A", 0), 1, 0)
	press("REQUEST FULL of another part", full("PART-B", 0), 2, 0)
	for _, a := range actsIn(t, eng) {
		if strings.Contains(string(a.Ask), "ahead") || a.Bin != 0 || a.Placed != 0 || a.Node != "RQ-W1" {
			t.Errorf("the request is %+v with the ask %s, want its window, no bin and nothing ahead", a.LogAct, a.Ask)
		}
	}
}

// TestActs_ACountAgainOnceTheBinMovedIsANewCount: a person counts the bin at 14, the
// line draws 2, and the person counts it at 14 again before Core has answered. That is
// a new count behind the first, and the tile reads 14, also where the station started
// again between them, or Core's word of the first came and the 2 bring the seat back to
// where it stood. With nothing drawn it is the first count; a LOAD again is the first
// LOAD whatever was drawn.
func TestActs_ACountAgainOnceTheBinMovedIsANewCount(t *testing.T) {
	t.Parallel()
	const window = "ACTS-RECOUNT"
	count := func(e *Engine, id int64) error { return e.RecordBinCount(id, drawn(e, id), 14, "pat") }
	for _, c := range []struct {
		name    string
		press   func(e *Engine, id int64) error
		said    bool // Core announces the first
		used    int
		restart bool
		acts    int
		reads   int
	}{
		{"nothing drawn", count, false, 0, false, 1, 14},
		{"nothing drawn, and a restart", count, false, 0, true, 1, 14},
		{"2 drawn", count, false, 2, false, 2, 14},
		{"2 drawn, and a restart", count, false, 2, true, 2, 14},
		{"Core's word, and 2 drawn", count, true, 2, false, 2, 14},
		{"a LOAD of 60, 2 drawn", seatLoad, false, 2, false, 1, 58},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, id := seatHolding(t, window, false)
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			first := waitingAct(t, eng, id, c.press)
			if c.said {
				eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: first.Bin, CoreNodeName: window, NewRemaining: 14, Epoch: 5,
					Actor: "pat", LogEra: first.Ref.Era, LogID: first.Ref.ID})
			}
			drawsFrom(t, eng, id)(c.used)
			if c.restart {
				eng = silentAfterARestart(t, eng)
				shipsItsLog(eng)
			}

			if err := c.press(eng, id); !errors.Is(err, ErrAskPending) {
				t.Fatalf("pressed again = %v, want it waiting", err)
			}

			acts := actsIn(t, eng)
			if got := asPressed(eng, runtimeOf(t, eng, id)).RemainingUOPCached; len(acts) != c.acts || got != c.reads {
				t.Errorf("the log holds %d presses and the tile reads %d, want %d and %d", len(acts), got, c.acts, c.reads)
			}
			if last := acts[len(acts)-1]; len(acts) == 2 && last.Behind != first.Act {
				t.Errorf("the second count waits behind %q, want the first, %q", last.Behind, first.Act)
			}
		})
	}
}

// loadedWindow is a loader's window whose bin 77 holds count of 100 of PART-W, at a
// station that ships its log to a Core that answers no press by itself.
func loadedWindow(t *testing.T, window string, count int) (*Engine, int64) {
	t.Helper()
	eng, core, id := sayingWindow(t, window, func(l *protocol.LoaderInfo) { l.Payloads = []protocol.LoaderPayloadInfo{{PayloadCode: "PART-W"}} })
	core.setPartial(window, "PART-W", count, 100)
	coreAnswersNone(eng, true)
	shipsItsLog(eng)
	return eng, id
}

// TestActs_ALoadBehindAClearIsSent: a person empties a bin, presses CLEAR, fills it
// and presses LOAD before Core has done the CLEAR. From the CLEAR on the screen
// draws the bin empty, so it offers the LOAD, which goes as the LOAD of an empty bin
// and names the CLEAR, whatever stood in the bin before and also after a restart.
// Once the LOAD waits too the bin is drawn with what that puts in it, and once Core has
// refused the CLEAR as Core has it.
func TestActs_ALoadBehindAClearIsSent(t *testing.T) {
	t.Parallel()
	const window = "ACTS-REFILL"
	for _, c := range []struct {
		name    string
		count   int  // of 100
		unload  bool // the CLEAR by the button that takes a held partial off
		between bool // a COUNT between the two
		restart bool
	}{
		{name: "a full bin", count: 100},
		{name: "a partial of the part", count: 30},
		{name: "a partial of the part, taken off by its own button", count: 30, unload: true},
		{name: "with a COUNT between them", count: 30, between: true},
		{name: "after a restart", count: 30, restart: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, id := loadedWindow(t, window, c.count)
			takesActs(eng, actKinds...)
			testutil.MustNoErr(t, eng.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 9101, Name: "PART-W", Code: "PART-W", UOPCapacity: 100}), "the part's pack")
			drawnAs := func(when string, count int) {
				t.Helper()
				part := ""
				if count > 0 {
					part = "PART-W"
				}
				if row := eng.LocalNodeBins().Rows[window]; row.PayloadCode != part || row.Stocked != (part != "") || row.Partial != (part != "" && count < 100) || row.BinID != 77 {
					t.Errorf("%s the screen draws %+v, want bin 77 with %d of %q in it", when, row, count, part)
				}
			}
			drawnAs("before any press", c.count)
			waits := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, ErrAskPending) {
					t.Fatalf("the %s = %v, want it waiting for Core", what, err)
				}
			}
			waits("CLEAR", eng.ClearBin(id, drawn(eng, id), "", c.unload, nil))
			drawnAs("behind the CLEAR", 0)
			for _, other := range []protocol.NodeBinsRow{{BinID: 88, Epoch: 5}, {BinID: 77, Epoch: 6}} {
				other.Node, other.PayloadCode = window, "PART-W"
				if row, _ := eng.asks.asPressed(other); row.PayloadCode != "PART-W" {
					t.Errorf("bin %d at its load %d is drawn empty, want it as Core has it: the CLEAR was of another", other.BinID, other.Epoch)
				}
			}
			if c.between {
				waits("COUNT", pressDoors[3].press(eng, id))
			}
			if c.restart {
				eng = silentAfterARestart(t, eng)
				shipsItsLog(eng)
				drawnAs("after a restart", 0)
			}

			waits("LOAD", eng.LoadBin(id, drawn(eng, id), "PART-W", declaredUOP(60), scManifest))

			acts := actsIn(t, eng)
			load, last := acts[len(acts)-1], acts[len(acts)-2]
			var req protocol.BinLoadRequest
			testutil.MustNoErr(t, json.Unmarshal(load.Ask, &req), "the LOAD")
			if load.Kind != protocol.AskBinLoad || req.Expect != protocol.LoadExpectBare || load.Behind != last.Act {
				t.Errorf("it is a %s of a bin that is %q behind %q, want the LOAD of a bare one behind %q", load.Kind, req.Expect, load.Behind, last.Act)
			}
			drawnAs("with the LOAD behind it", 60)
		})
	}
	t.Run("the CLEAR refused", func(t *testing.T) {
		t.Parallel()
		eng, id := loadedWindow(t, window, 100)
		takesActs(eng, actKinds...)
		act := waitingAct(t, eng, id, pressDoors[1].press)
		actAnswered(t, eng, act, protocol.AnswerRefused, nil, "the bin changed", nil, act.Ref)
		if row := eng.LocalNodeBins().Rows[window]; row.PayloadCode != "PART-W" {
			t.Errorf("the screen draws %q in the bin, want PART-W", row.PayloadCode)
		}
		err := eng.LoadBin(id, drawn(eng, id), "PART-W", declaredUOP(60), scManifest)
		if err == nil || errors.Is(err, ErrAskPending) || len(actsIn(t, eng)) != 1 {
			t.Errorf("a LOAD then = %v, want it refused at the window: the bin is loaded", err)
		}
	})
}

// TestActs_AWaitingLoadIsDrawnLoaded: while a LOAD of a bin waits, the bins list draws the
// bin with the LOAD's part and the count declared, or the part's pack where none was, and
// nothing of what stood in it before, on a restarted station too. A cart that was bare has
// a bin on it. Refused, the bin is drawn as Core has it.
func TestActs_AWaitingLoadIsDrawnLoaded(t *testing.T) {
	t.Parallel()
	const window = "ACTS-DRAWN"
	count := func(n int) *int { return &n }
	for _, c := range []struct {
		name            string
		holds           string // what Core has in the bin, 30 of 100, "" for nothing
		declared        *int64
		pack            int // PART-W's in the station's catalog, 0 for a part that is not in it
		count, capacity *int
		partial         bool
	}{
		{name: "an empty bin", declared: declaredUOP(60), pack: 100, count: count(60), capacity: count(100), partial: true},
		{name: "an empty bin, a full pack", declared: declaredUOP(100), pack: 100, count: count(100), capacity: count(100)},
		{name: "no count declared", pack: 100, count: count(100), capacity: count(100)},
		{name: "a part with no pack", declared: declaredUOP(60), count: count(60), capacity: count(0)},
		{name: "no count and no pack", capacity: count(0)},
		{name: "a partial of the part, replaced", holds: "PART-W", declared: declaredUOP(100), pack: 100, count: count(100), capacity: count(100)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, core, id := sayingWindow(t, window, func(l *protocol.LoaderInfo) { l.Payloads = []protocol.LoaderPayloadInfo{{PayloadCode: "PART-W"}} })
			core.set(window, true, "")
			if c.holds != "" {
				core.setPartial(window, c.holds, 30, 100)
			}
			coreAnswersNone(eng, true)
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			if c.pack > 0 {
				testutil.MustNoErr(t, eng.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 9101, Name: "PART-W", Code: "PART-W", UOPCapacity: c.pack}), "the part's pack")
			}
			before := eng.LocalNodeBins().Rows[window]
			act := waitingAct(t, eng, id, func(e *Engine, id int64) error { return e.LoadBin(id, drawn(e, id), "PART-W", c.declared, scManifest) })

			drawnLoaded := func(when string) {
				t.Helper()
				held := eng.LocalNodeBins()
				row := held.Rows[window]
				if !held.Loading[window] || row.PayloadCode != "PART-W" || !row.Stocked || row.Partial != c.partial || row.UOPCapacity != *c.capacity || row.BinID != before.BinID || row.Epoch != before.Epoch {
					t.Errorf("%s the bin is drawn as %+v, want bin %d with PART-W in it, stocked, partial %t, of %d", when, row, before.BinID, c.partial, *c.capacity)
				}
				if (row.DisplayUOP == nil) != (c.count == nil) || (c.count != nil && *row.DisplayUOP != *c.count) {
					t.Errorf("%s it is drawn with %s parts, want %s", when, countSaid(row.DisplayUOP), countSaid(c.count))
				}
			}
			drawnLoaded("pressed,")
			eng = silentAfterARestart(t, eng)
			shipsItsLog(eng)
			drawnLoaded("after a restart")
			cart := before
			cart.Bare, cart.BinTypeCode, cart.HeldSince, cart.LockedAt = true, "KD-1-BARE", "2026-01-02T10:00:00Z", "2026-01-02T10:00:00Z"
			if got, _ := eng.asks.asPressed(cart); got.Bare || got.BinTypeCode != "" || got.PayloadCode != "PART-W" || got.HeldSince != "" || got.LockedAt != "" {
				t.Errorf("a bare cart with the LOAD waiting is drawn as %+v, want a bin of PART-W on it, of no type said, held for nothing", got)
			}

			actAnswered(t, eng, act, protocol.AnswerRefused, nil, "the bin changed", nil, act.Ref)
			if held := eng.LocalNodeBins(); held.Loading[window] || held.Rows[window].PayloadCode != before.PayloadCode || held.Rows[window].Stocked != before.Stocked {
				t.Errorf("the LOAD refused, the bin is drawn as %+v, want %+v as Core has it", held.Rows[window], before)
			}
		})
	}
}

// countSaid is a count a row may not have.
func countSaid(n *int) string {
	if n == nil {
		return "no count of"
	}
	return strconv.Itoa(*n)
}

// TestActs_OneThatIsNotWrittenDoesNotWait: a press whose row cannot be written is
// no press. The person reads that, Core is told of none, and the tile goes on
// saying what Core refused there before.
func TestActs_OneThatIsNotWrittenDoesNotWait(t *testing.T) {
	t.Parallel()
	const window = "ACTS-FAILED"
	eng, _, id := pressWindow(t, window, true)
	actAt(t, eng.db, id, "a1", protocol.AskBinClear, 77, protocol.BinClearRequest{NodeName: window, BinID: 77, Epoch: 5}, 1)
	answerRow(t, eng.db, "a1", protocol.AnswerRefused, "the bin changed")
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	_, err := eng.db.Exec(`CREATE TRIGGER no_act BEFORE INSERT ON station_log WHEN NEW.kind = 'act' BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	testutil.MustNoErr(t, err, "a log that takes no act")

	err = pressDoors[0].press(eng, id)

	if err == nil || errors.Is(err, ErrAskPending) || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("LOAD = %v, want why it was not saved", err)
	}
	if l := eng.asks.Through(stationlog.Ref{Era: 9}); len(l.Acts) != 0 || eng.PendingAsks() != 0 {
		t.Errorf("Core is told that %+v wait, with %d held, want none", l.Acts, eng.PendingAsks())
	}
	if got := tileSays(eng, window); !strings.HasSuffix(got, "refused: the bin changed") {
		t.Errorf("the tile says %q, want what Core refused before", got)
	}
}

// TestActs_AreReadBackAtBoot: a station started since says of each window what it
// said before: every press that waits, in the order made, and Core's refusal until
// the next press made there after it. A press whose number Core's own word has brought
// to the seat waits on: its answer has not come, and Core alone gives it.
func TestActs_AreReadBackAtBoot(t *testing.T) {
	t.Parallel()
	const window = "ACTS-BOOT"
	clear := protocol.BinClearRequest{NodeName: window, BinID: 77, Epoch: 5, CoreSends: true}
	load := protocol.BinLoadRequest{NodeName: window, BinID: 77, Epoch: 5, PayloadCode: "PART-W", CoreSends: true}
	count := protocol.BinCountRequest{NodeName: window, BinID: 77, Epoch: 5, ActualUOP: 31, Actor: "pat"}
	clearWaits, loadWaits := domain.PressWaits("CLEAR", pressedAtTen(1)), domain.PressWaits("LOAD", pressedAtTen(2))
	clearRefused := "CLEAR at " + pressedAtTen(1).Local().Format("Jan 2 15:04") + " on bin 77 refused: the bin changed"
	// told is Core's own word of bin 77 at load, as of the act's row, with 2 parts
	// drawn between the press and it.
	told := func(t *testing.T, db *store.DB, id int64, at stationlog.Ref, load int64, n int, onto processes.CountOnto) {
		_, err := db.Exec(`UPDATE process_node_runtime_states SET active_bin_id=77, active_bin_epoch=5 WHERE process_node_id=?`, id)
		testutil.MustNoErr(t, err, "bin 77 at the seat")
		_, err = stationlog.Append(db.DB, stationlog.KindDraw, json.RawMessage(fmt.Sprintf(
			`{"seat":%d,"cart":77,"in":{"role":"consume"},"out":{"kind":"charged","charge":2}}`, id)))
		testutil.MustNoErr(t, err, "a stroke")
		_, err = processes.SetCountFromCore(db.DB, processes.CoreCount{Seat: processes.CarrierOf(&processes.RuntimeState{ProcessNodeID: id}),
			Bin: 77, Epoch: load, Count: n - 2, Parts: -2, At: at, By: "pat", Onto: onto})
		testutil.MustNoErr(t, err, "Core's word")
	}
	for _, c := range []struct {
		name    string
		log     func(t *testing.T, db *store.DB, id int64)
		says    string
		waits   int
		answers []string
	}{
		{name: "two wait", says: clearWaits + "; " + loadWaits, waits: 2, log: func(t *testing.T, db *store.DB, id int64) {
			actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
			actAt(t, db, id, "a2", protocol.AskBinLoad, 77, load, 2)
		}},
		{name: "done", answers: []string{"a1 200 "}, log: func(t *testing.T, db *store.DB, id int64) {
			actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
			answerRow(t, db, "a1", protocol.AnswerOK, "")
		}},
		{name: "refused", says: clearRefused, answers: []string{"a1 409 the bin changed"}, log: func(t *testing.T, db *store.DB, id int64) {
			actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
			answerRow(t, db, "a1", protocol.AnswerRefused, "the bin changed")
		}},
		{name: "Core could not", says: strings.TrimSuffix(clearRefused, " refused: the bin changed") + ": Core could not do this. Press again.",
			answers: []string{"a1 500 Core could not do this. Press again."}, log: func(t *testing.T, db *store.DB, id int64) {
				actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
				answerRow(t, db, "a1", protocol.AnswerFailed, "Core could not do this. Press again.")
			}},
		{name: "refused, and one pressed since", says: loadWaits, waits: 1, answers: []string{"a1 409 the bin changed"}, log: func(t *testing.T, db *store.DB, id int64) {
			actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
			answerRow(t, db, "a1", protocol.AnswerRefused, "the bin changed")
			actAt(t, db, id, "a2", protocol.AskBinLoad, 77, load, 2)
		}},
		{name: "refused after another was pressed", says: clearRefused + "; " + loadWaits, waits: 1, answers: []string{"a1 409 the bin changed"}, log: func(t *testing.T, db *store.DB, id int64) {
			actAt(t, db, id, "a1", protocol.AskBinClear, 77, clear, 1)
			actAt(t, db, id, "a2", protocol.AskBinLoad, 77, load, 2)
			answerRow(t, db, "a1", protocol.AnswerRefused, "the bin changed")
		}},
		{name: "a LOAD's number at the seat", says: loadWaits, waits: 1, log: func(t *testing.T, db *store.DB, id int64) {
			told(t, db, id, actAt(t, db, id, "a2", protocol.AskBinLoad, 77, load, 2), 6, 60, processes.OntoAny)
		}},
		{name: "a count at Core as of a LOAD's row", says: loadWaits, waits: 1, log: func(t *testing.T, db *store.DB, id int64) {
			told(t, db, id, actAt(t, db, id, "a2", protocol.AskBinLoad, 77, load, 2), 5, 60, processes.OntoHeld)
		}},
		{name: "a COUNT's number at the seat", says: domain.PressWaits("COUNT", pressedAtTen(3)), waits: 1, log: func(t *testing.T, db *store.DB, id int64) {
			told(t, db, id, actAt(t, db, id, "a3", protocol.AskBinCount, 77, count, 3), 5, 31, processes.OntoHeld)
		}},
		{name: "another number at a COUNT's row", says: domain.PressWaits("COUNT", pressedAtTen(3)), waits: 1, log: func(t *testing.T, db *store.DB, id int64) {
			told(t, db, id, actAt(t, db, id, "a3", protocol.AskBinCount, 77, count, 3), 5, 40, processes.OntoHeld)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, _, id := pressWindow(t, window, true)
			c.log(t, before.db, id)

			eng := New(Config{AppConfig: &config.Config{}, DB: before.db, LogFunc: t.Logf})
			eng.Start()
			t.Cleanup(eng.Stop)

			if got := tileSays(eng, window); got != c.says || eng.PendingAsks() != c.waits {
				t.Errorf("after the start the tile says %q with %d presses held, want %q and %d", got, eng.PendingAsks(), c.says, c.waits)
			}
			if got := answersIn(t, before.db); fmt.Sprint(got) != fmt.Sprint(c.answers) {
				t.Errorf("the log holds the answers %q, want %q", got, c.answers)
			}
		})
	}
}

// TestActs_AnAnswerLostWithTheStationIsCoresAgain: a LOAD's number comes to the seat by
// Core's announcement, and the station stops before Core's answer. Started again, the
// press waits and the list names it, however often it starts. Core, told so, sends its
// answer again, and that does what it would have: the supply refusal of the part ends,
// the bin's trip out is the window's, and the seat keeps the number, less what was drawn.
func TestActs_AnAnswerLostWithTheStationIsCoresAgain(t *testing.T) {
	t.Parallel()
	const window = "ACTS-LOST"
	eng, id := seatHolding(t, window, false)
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	testutil.MustNoErr(t, eng.db.OpenSupplyRefusal(window, "PART-W", "pat"), "the part is refused at the window")
	trip, err := eng.db.CreateOrder("u", protocol.OrderTypeMove, nil, false, 1, "SUPER", "", window, protocol.Height{}, false, "PART-W", "", "")
	testutil.MustNoErr(t, err, "the trip Core wrote with the LOAD")
	act := waitingAct(t, eng, id, seatLoad)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: 77, CoreNodeName: window, NewRemaining: 60, Epoch: 6,
		Actor: protocol.ActorCoreLifecycle, LogEra: act.Ref.Era, LogID: act.Ref.ID})
	drawsFrom(t, eng, id)(2)

	for range 2 {
		eng = startedSince(t, eng)
	}
	if l := eng.asks.Through(logHead(t, eng)); len(l.Acts) != 1 || l.Acts[0].Act != act.Act || len(answersIn(t, eng.db)) != 0 {
		t.Errorf("started again, Core is told that %+v wait and the log holds the answers %q, want the LOAD and none", l.Acts, answersIn(t, eng.db))
	}

	sixty := 60
	actAnswered(t, eng, act, protocol.AnswerOK, loadedSixty(77, 6), "", &sixty, act.Ref)

	if _, err := eng.db.GetSupplyRefusal(window, "PART-W"); !errors.Is(err, store.ErrNoOpenRefusal) {
		t.Errorf("the supply refusal reads %v, want it ended: the part was loaded", err)
	}
	rt := runtimeOf(t, eng, id)
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != trip {
		t.Errorf("the window's order is %s, want the bin's trip out, %d", orderRef(rt.ActiveOrderID), trip)
	}
	if rt.RemainingUOPCached != 58 || rt.ActiveBinEpoch != 6 {
		t.Errorf("the seat reads %d of load %d, want 58 of load 6", rt.RemainingUOPCached, rt.ActiveBinEpoch)
	}
	if got := answersIn(t, eng.db); fmt.Sprint(got) != fmt.Sprint([]string{act.Act + " 200 "}) || eng.PendingAsks() != 0 || tileSays(eng, window) != "" {
		t.Errorf("the log holds the answers %q with %d waiting and the tile says %q, want Core's yes alone", got, eng.PendingAsks(), tileSays(eng, window))
	}
}

// TestActs_AReadThatFailedAtTheStartIsDoneAtAnAck: a station whose first read of the
// presses in its log failed reads them again at each ack until it can. Until then it
// tells Core of no list, holds no press, and drops Core's answer to one. From then on it
// is as one that read them at its start: the LOAD is listed, the tile says it waits and
// counts the strokes since it, and Core's answer, sent again, is taken once. Core's
// refusal of an older press is said then, but not where a person has pressed since.
func TestActs_AReadThatFailedAtTheStartIsDoneAtAnAck(t *testing.T) {
	t.Parallel()
	const window = "ACTS-UNREAD"
	clear := protocol.BinClearRequest{NodeName: window, BinID: 77, Epoch: 5, CoreSends: true}
	for _, c := range []struct {
		name    string
		refused bool                                                           // the log holds a CLEAR that Core refused, and no LOAD
		between func(t *testing.T, eng *Engine, id int64, load stationlog.Act) // the start and the read that succeeds
		reads   int                                                            // the tile's count after it, with 60 loaded
		says    string                                                         // and what it says of the refused CLEAR
	}{
		{name: "strokes between", reads: 55, between: func(t *testing.T, eng *Engine, id int64, _ stationlog.Act) {
			drawsFrom(t, eng, id)(5)
		}},
		{name: "Core's answer between", reads: 60, between: func(t *testing.T, eng *Engine, _ int64, load stationlog.Act) {
			sixty := 60
			actAnswered(t, eng, load, protocol.AnswerOK, loadedSixty(77, 6), "", &sixty, load.Ref)
		}},
		{name: "strokes, Core's answer and strokes between", reads: 55, between: func(t *testing.T, eng *Engine, id int64, load stationlog.Act) {
			sixty := 60
			drawsFrom(t, eng, id)(2)
			actAnswered(t, eng, load, protocol.AnswerOK, loadedSixty(77, 6), "", &sixty, load.Ref)
			drawsFrom(t, eng, id)(3)
		}},
		{name: "a refusal, and nothing between", refused: true, between: func(*testing.T, *Engine, int64, stationlog.Act) {},
			says: domain.PressEnded("CLEAR", pressedAtTen(1), "77", true, "the bin changed")},
		{name: "a refusal, and a press between", refused: true, between: func(t *testing.T, eng *Engine, id int64, _ stationlog.Act) {
			if err := pressDoors[1].press(eng, id); !errors.Is(err, ErrAskPending) {
				t.Errorf("CLEAR = %v, want it sent", err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, id := seatHolding(t, window, false)
			var load stationlog.Act
			if c.refused {
				actAt(t, before.db, id, "a1", protocol.AskBinClear, 77, clear, 1)
				answerRow(t, before.db, "a1", protocol.AnswerRefused, "the bin changed")
			} else {
				shipsItsLog(before)
				takesActs(before, actKinds...)
				load = waitingAct(t, before, id, seatLoad)
			}
			held := len(actsIn(t, before))
			var file string
			testutil.MustNoErr(t, before.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file), "the station's file")
			db, statements, err := store.OpenCounting(file)
			testutil.MustNoErr(t, err, "the station's file, opened again")
			t.Cleanup(func() { _ = db.Close() })
			statements.SetFault(func(query string) error {
				if strings.Contains(query, "LEFT JOIN station_log a") {
					return errKilled
				}
				return nil
			})
			eng := silentAfterARestart(t, &Engine{db: db})
			eng.SetInventoryDeltaSink(uop.New(db, "test.station", db, db))
			ack := coreSaidAck(protocol.AskKinds())
			ack.Acts = actKinds
			eng.OnCoreAck(ack)
			shipsItsLog(eng)
			says := func(when string, listed int, tile string) {
				t.Helper()
				l := eng.asks.Through(logHead(t, eng))
				if (l == nil) != (listed < 0) || l != nil && len(l.Acts) != listed {
					t.Errorf("%s: Core is told %+v, want %d presses (-1: no word)", when, l, listed)
				}
				if got := tileSays(eng, window); got != tile {
					t.Errorf("%s: the tile says %q, want %q", when, got, tile)
				}
			}
			says("started", -1, "")
			eng.OnCoreAck(ack)
			c.between(t, eng, id, load)
			eng.OnCoreAck(ack)
			says("the read failing still", -1, "")

			statements.SetFault(nil)
			nudged := boardNudges(eng)
			eng.OnCoreAck(ack)

			if says := !c.refused || c.says != ""; (*nudged > 0) != says {
				t.Errorf("the boards were told %d times to draw again, want it only where a tile says more", *nudged)
			}
			if n := len(actsIn(t, eng)); n != held {
				t.Errorf("the log holds %d presses, want the %d it held: the others go the old road", n, held)
			}
			if c.refused {
				says("read", 0, c.says)
				return
			}
			says("read", 1, domain.PressWaits("LOAD", pressedOf(t, load)))
			if got := asPressed(eng, runtimeOf(t, eng, id)); got.RemainingUOPCached != c.reads {
				t.Errorf("the tile counts %d in the bin, want %d", got.RemainingUOPCached, c.reads)
			}
			if got := answersIn(t, db); len(got) != 0 {
				t.Errorf("the log holds the answers %q to a press the station did not hold, want none", got)
			}
			sixty := 60
			for range 2 {
				actAnswered(t, eng, load, protocol.AnswerOK, loadedSixty(77, 6), "", &sixty, load.Ref)
			}
			eng.OnCoreAck(ack)
			says("answered", 0, "")
			if rt := runtimeOf(t, eng, id); rt.RemainingUOPCached != c.reads || rt.ActiveBinEpoch != 6 {
				t.Errorf("the seat reads %d of load %d, want %d of load 6", rt.RemainingUOPCached, rt.ActiveBinEpoch, c.reads)
			}
			if got := answersIn(t, db); fmt.Sprint(got) != fmt.Sprint([]string{load.Act + " 200 "}) {
				t.Errorf("the log holds the answers %q, want Core's yes once", got)
			}
		})
	}
}

// changeRow sets field of the body of the log's row at to value, as JSON.
func changeRow(t *testing.T, db *store.DB, at stationlog.Ref, field, value string) {
	t.Helper()
	_, err := db.Exec(`UPDATE station_log SET body = json_set(body, '$.' || ?, json(?)) WHERE era = ? AND id = ?`, field, value, at.Era, at.ID)
	testutil.MustNoErr(t, err, "a row that says "+field+" "+value)
}

// TestActs_ARowThatDoesNotReadHidesNoOther: a station starts on a log in which a CLEAR, a
// LOAD and a COUNT wait and one field of the LOAD's row does not read. The other two are
// held and listed, and the LOAD with them where its uuid and its kind read: the tile
// says that it waits. Each press keeps its own answer: of the two answered, one before
// the LOAD and one after it, the tile says the refusal of the second, and the answer of
// the first, which does not read either, hides nothing.
func TestActs_ARowThatDoesNotReadHidesNoOther(t *testing.T) {
	t.Parallel()
	const window = "ACTS-BAD"
	waits, noTime := domain.PressWaits("LOAD", pressedAtTen(2)), "LOAD sent, waiting for Core"
	for _, c := range []struct {
		name, field, value string
		says               string // of the LOAD, "" for one that is not held
	}{
		{"a time that is none", "at", `"noon"`, noTime},
		{"a number for its time", "at", `10`, noTime},
		{"a word for its request", "ask", `"LOAD"`, waits},
		{"no request", "ask", `null`, waits},
		{"a word for its seat", "seat", `"one"`, waits},
		{"a word for its seat's count", "after", `{"count":"twelve"}`, waits},
		{"a number for its kind", "kind", `7`, ""},
		{"no kind", "kind", `""`, ""},
		{"no uuid", "act", `null`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, id := seatHolding(t, window, false)
			db := before.db
			at := func(uuid, kind string, min int, ask any) stationlog.Ref {
				return actAt(t, db, id, uuid, kind, 77, ask, min)
			}
			at("a0", protocol.AskBinPush, 0, protocol.BinPushRequest{NodeName: window, BinID: 77, Epoch: 5})
			_, err := stationlog.Append(db.DB, stationlog.KindAnswer, map[string]any{"act": "a0", "status": "no"})
			testutil.MustNoErr(t, err, "an answer whose status is a word")
			at("a1", protocol.AskBinClear, 1, protocol.BinClearRequest{NodeName: window, BinID: 77, Epoch: 5, CoreSends: true})
			bad := at("a2", protocol.AskBinLoad, 2, protocol.BinLoadRequest{NodeName: window, BinID: 77, Epoch: 5, PayloadCode: "PART-W", CoreSends: true})
			at("a3", protocol.AskBinCount, 3, protocol.BinCountRequest{NodeName: window, BinID: 77, Epoch: 5, ActualUOP: 31, Actor: "pat"})
			at("a4", protocol.AskBinPush, 4, protocol.BinPushRequest{NodeName: window, BinID: 77, Epoch: 5})
			answerRow(t, db, "a4", protocol.AnswerRefused, "the bin changed")
			changeRow(t, db, bad, c.field, c.value)

			eng := startedSince(t, before)

			listed, says := []string{"a1 bin.clear 77"}, []string{domain.PressWaits("CLEAR", pressedAtTen(1))}
			switch {
			case c.says == noTime: // said first: the tile's order is by time
				says = append([]string{c.says}, says...)
			case c.says != "":
				says = append(says, c.says)
			}
			if c.says != "" {
				listed = append(listed, "a2 bin.load 77")
			}
			listed = append(listed, "a3 bin.count 77")
			says = append(says, domain.PressWaits("COUNT", pressedAtTen(3)),
				domain.PressEnded("PUSH", pressedAtTen(4), "77", true, "the bin changed"))
			l := eng.asks.Through(stationlog.Ref{Era: 9})
			if l == nil {
				t.Fatal("Core is told nothing of the presses that wait")
			}
			var got []string
			for _, a := range l.Acts {
				got = append(got, fmt.Sprintf("%s %s %d", a.Act, a.Kind, a.Bin))
			}
			if !slices.Equal(got, listed) {
				t.Errorf("Core is told that %q wait, want %q", got, listed)
			}
			if got, want := tileSays(eng, window), strings.Join(says, "; "); got != want {
				t.Errorf("the tile says %q\nwant %q", got, want)
			}
		})
	}
}

// TestActs_ARowThatDoesNotReadIsSaidWithItsNumber: the journal of a station's start names,
// once each, the rows of its log that do not read whole, one it holds and one that reads
// as nothing, and no row that does.
// serial: the stdlib logger (captureLog)
func TestActs_ARowThatDoesNotReadIsSaidWithItsNumber(t *testing.T) {
	const window = "ACTS-SAID"
	before, id := seatHolding(t, window, false)
	clears := func(uuid string, min int) stationlog.Ref {
		return actAt(t, before.db, id, uuid, protocol.AskBinClear, 77, protocol.BinClearRequest{NodeName: window, BinID: 77, Epoch: 5, CoreSends: true}, min)
	}
	good, held := clears("a1", 1), clears("a2", 2)
	changeRow(t, before.db, held, "ask", `7`)
	nothing, err := stationlog.Append(before.db.DB, stationlog.KindAct, map[string]any{"kind": protocol.AskBinClear})
	testutil.MustNoErr(t, err, "an act with no uuid")

	journal := captureLog(t)
	startedSince(t, before)
	said := journal.String()

	for _, c := range []struct {
		row  stationlog.Ref
		want int
	}{{good, 0}, {held, 1}, {nothing, 1}} {
		if got := strings.Count(said, fmt.Sprintf("row %d/%d of the log does not read whole", c.row.Era, c.row.ID)); got != c.want {
			t.Errorf("the journal names row %d/%d %d times, want %d:\n%s", c.row.Era, c.row.ID, got, c.want, said)
		}
	}
}

// TestActs_AnAnswerToAPressTheStationCannotReadIsWritten: Core's answer to a press of each
// kind that a started station holds by its uuid, kind and place alone, its request not
// reading, is a row of the log, and ends it: a refusal is said at its place. A yes sets
// nothing at the seat, which Core's own announcements tell. One whose time alone does not
// read is a press like any other, and Core's yes to it sets the seat.
func TestActs_AnAnswerToAPressTheStationCannotReadIsWritten(t *testing.T) {
	t.Parallel()
	const window = "ACTS-STUB"
	yes := map[string]any{"status": "ok", "bin_id": 77, "delta_epoch": 6, "uop_remaining": 60, "created": []string{"u"}, "sent_order": "u"}
	start := func(t *testing.T, kind, field, value string) (*Engine, int64, stationlog.Act) {
		t.Helper()
		before, id := seatHolding(t, window, false)
		at := map[string]any{"node_name": window, "home_node": window, "member_node": window, "bin_id": 77, "epoch": 5, "payload_code": "PART-W"}
		if kind == protocol.AskQualityHold {
			delete(at, "node_name") // pressed on its bin's row, at no node
		}
		row := actAt(t, before.db, id, "bad", kind, 77, at, 1)
		changeRow(t, before.db, row, field, value)
		eng := startedSince(t, before)
		return eng, id, actsIn(t, eng)[0]
	}
	sixty := 60
	for _, kind := range actKinds {
		for _, status := range []int{protocol.AnswerOK, protocol.AnswerRefused} {
			t.Run(fmt.Sprintf("%s, answered %d", kind, status), func(t *testing.T) {
				t.Parallel()
				eng, id, act := start(t, kind, "ask", `"?"`)
				before := seatSays(t, eng, id)
				sentence := ""
				if status != protocol.AnswerOK {
					sentence = "Core could not read this press. Press again."
				}

				actAnswered(t, eng, act, status, yes, sentence, &sixty, act.Ref)

				if got, want := answersIn(t, eng.db), fmt.Sprintf("bad %d %s", status, sentence); len(got) != 1 || got[0] != want || eng.PendingAsks() != 0 {
					t.Errorf("the log holds the answers %q with %d waiting, want %q and none", got, eng.PendingAsks(), want)
				}
				if got := seatSays(t, eng, id); got != before {
					t.Errorf("the seat holds %s, want %s as it was", got, before)
				}
				said := ""
				for _, p := range eng.LocalNodeBins().Presses {
					said += p.Text
				}
				if (sentence == "") != (said == "") || !strings.HasSuffix(said, sentence) {
					t.Errorf("the screens say %q of it, want Core's sentence %q", said, sentence)
				}
			})
		}
	}
	t.Run("its time alone does not read", func(t *testing.T) {
		t.Parallel()
		eng, id, act := start(t, protocol.AskBinLoad, "at", `"noon"`)
		actAnswered(t, eng, act, protocol.AnswerOK, yes, "", &sixty, act.Ref)
		if rt := runtimeOf(t, eng, id); rt.RemainingUOPCached != 60 || rt.ActiveBinEpoch != 6 || eng.PendingAsks() != 0 {
			t.Errorf("the seat reads %d of load %d with %d waiting, want 60 of load 6 and none", rt.RemainingUOPCached, rt.ActiveBinEpoch, eng.PendingAsks())
		}
	})
}

// pressedOf is when act was pressed.
func pressedOf(t *testing.T, act stationlog.Act) time.Time {
	t.Helper()
	at, err := time.Parse(protocol.LogTimeLayout, act.At)
	testutil.MustNoErr(t, err, "when it was pressed")
	return at
}

// TestActs_TheTileSaysWhatBecameOfEach: a tile says every press that waits there, in
// the order made, with its time, and of one that was not done when it was made, on
// which bin, and Core's reason: that it was refused, or, where Core could not, what
// became of it. Two in a row are both said, also after a restart, until the next
// press there; the bin keeps its name when it has left. A hold's is on its bin's row.
func TestActs_TheTileSaysWhatBecameOfEach(t *testing.T) {
	t.Parallel()
	const window = "ACTS-SAYS"
	eng, _, id := pressWindow(t, window, true)
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 77, BinLabel: "SYN-77", Epoch: 5, Occupied: true})
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	clear := waitingAct(t, eng, id, pressDoors[1].press)
	load := waitingAct(t, eng, id, pressDoors[0].press)
	at := func(what string, act stationlog.Act) string {
		return what + " at " + pressedOf(t, act).Local().Format("15:04") + " on bin "
	}
	says := func(when, want string) {
		t.Helper()
		if p := eng.LocalNodeBins().Presses[window]; p == nil || p.Text != want || p.Refused != strings.Contains(want, " on bin ") {
			t.Errorf("%s the tile says %+v\nwant %q", when, p, want)
		}
	}
	loadWaits := domain.PressWaits("LOAD", pressedOf(t, load))
	says("with both waiting", domain.PressWaits("CLEAR", pressedOf(t, clear))+"; "+loadWaits)

	actAnswered(t, eng, clear, protocol.AnswerRefused, nil, "the bin was counted at 40 at Core at 10:05", nil, clear.Ref)
	clearRefused := at("CLEAR", clear) + "SYN-77 refused: the bin was counted at 40 at Core at 10:05"
	says("with the CLEAR refused", clearRefused+"; "+loadWaits)
	actAnswered(t, eng, load, protocol.AnswerRefused, nil, "the CLEAR before it was not done", nil, load.Ref)
	both := clearRefused + "; " + at("LOAD", load) + "SYN-77 refused: the CLEAR before it was not done"
	says("with the LOAD refused for it", both)
	eng = silentAfterARestart(t, eng)
	shipsItsLog(eng)
	says("after a restart", both)
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 88, BinLabel: "SYN-88", Epoch: 1, Occupied: true})
	takesActs(eng, actKinds...)
	says("once the bin has left", both)

	for status, why := range map[int]string{protocol.AnswerFailed: "Core could not do this. Press again.",
		protocol.AnswerExpired: "the request reached Core too late", protocol.AnswerUnknownKind: "Not done, press again"} {
		count := waitingAct(t, eng, id, pressDoors[3].press)
		actAnswered(t, eng, count, status, nil, why, nil, count.Ref)
		says(fmt.Sprintf("answered %d", status), at("COUNT", count)+"SYN-88: "+why)
	}

	hold := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	heldBins(t, eng, "held", protocol.HeldBinRow{BinID: 9, Label: "SYN-9", HoldAt: &hold, Epoch: 4})
	unhold := waitingAct(t, eng, id, func(e *Engine, _ int64) error { return e.ClearBinQualityHold(drawnHeld(e, 9), "pat") })
	actAnswered(t, eng, unhold, protocol.AnswerRefused, nil, "a robot has the bin", nil, unhold.Ref)
	if state, _ := eng.LocalContainment(); state.Presses[9] == nil || state.Presses[9].Text != at("UNHOLD", unhold)+"SYN-9 refused: a robot has the bin" {
		t.Errorf("the held bin's row says %+v, want why its UNHOLD was refused", state.Presses[9])
	}
}

// TestActs_ACoreThatTakesNoneIsAnsweredForHere: a Core put back to an older version
// while two presses wait never answers them, so the station does, at the first word
// from it. A press Core's log had come to may have been done by the newer one: the
// person is sent to look at the bin. One it had not come to was not, and is pressed
// again. A press of a kind that Core still takes waits on. The words are the same
// after a restart, a tap that still waits hears them, and the next press ends them.
func TestActs_ACoreThatTakesNoneIsAnsweredForHere(t *testing.T) {
	t.Parallel()
	const window, look, again = "ACTS-OLD", "Core may have done this: look at the bin.", "Not done, press again."
	for _, c := range []struct {
		name    string
		takes   []string
		applied func(clear, load stationlog.Ref) *protocol.LogAnswer
		clear   string // what becomes of the CLEAR, "" for one that waits on
		load    string // and of the LOAD behind it
	}{
		{"it had come to neither", nil, func(clear, _ stationlog.Ref) *protocol.LogAnswer {
			return &protocol.LogAnswer{Era: clear.Era, Applied: clear.ID - 1}
		}, again, again},
		{"it had come to the first", nil, func(clear, _ stationlog.Ref) *protocol.LogAnswer {
			return &protocol.LogAnswer{Era: clear.Era, Applied: clear.ID}
		}, look, again},
		{"it had come to the first, in an era it has left", nil, func(clear, _ stationlog.Ref) *protocol.LogAnswer {
			return &protocol.LogAnswer{Era: clear.Era + 1, Applied: clear.ID + 4, Eras: []protocol.LogEraApplied{{Era: clear.Era, Applied: clear.ID}}}
		}, look, again},
		{"it names another era alone", nil, func(clear, _ stationlog.Ref) *protocol.LogAnswer {
			return &protocol.LogAnswer{Era: clear.Era + 1}
		}, look, look},
		{"it says nothing of the station's log", nil, func(_, _ stationlog.Ref) *protocol.LogAnswer { return nil }, look, look},
		{"it takes a LOAD still", []string{protocol.AskBinLoad}, func(clear, _ stationlog.Ref) *protocol.LogAnswer {
			return &protocol.LogAnswer{Era: clear.Era, Applied: clear.ID - 1}
		}, again, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, true)
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 77, BinLabel: "SYN-77", Epoch: 5, Occupied: true})
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			clear := waitingAct(t, eng, id, pressDoors[1].press)
			load := waitingAct(t, eng, id, pressDoors[0].press)
			ack := coreSaidAck(protocol.AskKinds())
			ack.Acts = actKinds
			eng.OnCoreAck(ack)
			waits := domain.PressWaits("CLEAR", pressedOf(t, clear)) + "; " + domain.PressWaits("LOAD", pressedOf(t, load))
			if p := eng.LocalNodeBins().Presses[window]; p == nil || p.Text != waits {
				t.Fatalf("at a Core that takes both the tile says %+v, want %q", p, waits)
			}

			ack.Acts, ack.Log = c.takes, c.applied(clear.Ref, load.Ref)
			if ack.Log != nil {
				ack.Log.Capability = protocol.LogCapability
			}
			eng.OnCoreAck(ack)
			said := func(button string, act stationlog.Act, became string) string {
				if became == "" {
					return domain.PressWaits(button, pressedOf(t, act))
				}
				return domain.PressEnded(button, pressedOf(t, act), "SYN-77", false, became)
			}
			want := said("CLEAR", clear, c.clear) + "; " + said("LOAD", load, c.load)
			if p := eng.LocalNodeBins().Presses[window]; p == nil || p.Text != want {
				t.Errorf("the tile says %+v\nwant %q", p, want)
			}
			eng.OnCoreAck(ack)
			waiting := 0
			for _, act := range actsIn(t, eng) {
				if act.Answer == nil {
					waiting++
				} else if act.Answer.Status != protocol.AnswerFailed {
					t.Errorf("the log says %d of the %s, want that Core could not", act.Answer.Status, act.Kind)
				}
			}
			listed := len(eng.asks.Through(logHead(t, eng)).Acts)
			if waiting != len(c.takes) || listed != waiting || len(answersIn(t, eng.db)) != 2-waiting {
				t.Errorf("%d wait in the log and %d are listed, with the answers %v; want %d", waiting, listed, answersIn(t, eng.db), len(c.takes))
			}
			since := silentAfterARestart(t, eng)
			shipsItsLog(since)
			if p := since.LocalNodeBins().Presses[window]; p == nil || p.Text != strings.ReplaceAll(want, "SYN-77", "77") && p.Text != want {
				t.Errorf("after a restart the tile says %+v\nwant %q", p, want)
			}
			if len(c.takes) > 0 {
				return
			}
			if err := pressDoors[1].press(eng, id); !errors.Is(err, ErrAskPending) {
				t.Fatalf("the CLEAR again = %v, want it asked of the older Core", err)
			}
			if p := eng.LocalNodeBins().Presses[window]; p != nil {
				t.Errorf("pressed again the tile still says %+v", p)
			}
		})
	}
}

// TestActs_TheListIsTheOnesThatWait: the heartbeat of a station started since
// lists the presses of its log that have no answer, in row order, each with its
// kind, its row and its bin, and none that is answered. One whose log could not
// be read lists nothing at all, which is not a list of none: Core ends each press
// a list leaves out.
func TestActs_TheListIsTheOnesThatWait(t *testing.T) {
	t.Parallel()
	list := func(t *testing.T, log func(db *store.DB, id int64), start func(eng *Engine)) *protocol.LogActs {
		t.Helper()
		before, _, id := pressWindow(t, "ACTS-LIST", true)
		log(before.db, id)
		eng := New(Config{AppConfig: &config.Config{}, DB: before.db, LogFunc: t.Logf})
		start(eng)
		sh := logship.New(before.db.DB, func([]byte) error { return nil }, "edge.a")
		eng.SetStationLogShipper(sh)
		testutil.MustNoErr(t, sh.ShipPending(), "the shipper's walk")
		var head *protocol.LogHead
		testutil.MustNoErr(t, eng.StationLogBeat(func(h *protocol.LogHead) error { head = h; return nil }), "a beat")
		if head == nil {
			t.Fatal("the heartbeat names no log")
		}
		return head.Acts
	}
	clear := protocol.BinClearRequest{NodeName: "ACTS-LIST", BinID: 77, Epoch: 5, CoreSends: true}
	var first, last stationlog.Ref
	got := list(t, func(db *store.DB, id int64) {
		first = actAt(t, db, id, "b", protocol.AskBinClear, 77, clear, 1)
		actAt(t, db, id, "c", protocol.AskBinClear, 77, clear, 2)
		answerRow(t, db, "c", protocol.AnswerOK, "")
		last = actAt(t, db, id, "a", protocol.AskBinClear, 77, clear, 3)
	}, func(eng *Engine) { eng.Start(); t.Cleanup(eng.Stop) })
	if got == nil || got.Row < last.ID {
		t.Fatalf("the list is %+v, want one through row %d or later", got, last.ID)
	}
	want := []protocol.LogActWait{{Act: "b", Kind: protocol.AskBinClear, Era: first.Era, Row: first.ID, Bin: 77},
		{Act: "a", Kind: protocol.AskBinClear, Era: last.Era, Row: last.ID, Bin: 77}}
	if !slices.Equal(got.Acts, want) {
		t.Errorf("the list names %+v, want %+v", got.Acts, want)
	}
	if got := list(t, func(db *store.DB, id int64) {
		actAt(t, db, id, "b", protocol.AskBinClear, 77, clear, 1)
	}, func(eng *Engine) {
		_, err := eng.db.Exec(`ALTER TABLE station_log RENAME COLUMN body TO away`)
		testutil.MustNoErr(t, err, "a log whose rows cannot be read")
		adoptActs(eng)
		_, err = eng.db.Exec(`ALTER TABLE station_log RENAME COLUMN away TO body`)
		testutil.MustNoErr(t, err, "the log as it was")
	}); got != nil {
		t.Errorf("a station that could not read its presses lists %+v, want no list", got)
	}
}

// actPresses are the presses whose answer sets the seat's number, each made as an
// act: those of seatPresses, and a COUNT of 31.
func actPresses() []seatPress {
	return append(slices.Clone(seatPresses), seatPress{"COUNT", "PART-W", false, pressDoors[3].press, func(bin, epoch int64) any {
		return protocol.BinCountResponse{Status: "ok", BinID: bin, DeltaEpoch: epoch - 1, UOPRemaining: 31, Expected: 12}
	}, []int{31}})
}

// actAnswered is Core's answer to act arriving at eng: status with body and
// sentence, and the number told as of row at, nil for one that tells none.
func actAnswered(t *testing.T, eng *Engine, act stationlog.Act, status int, body any, sentence string, told *int, at stationlog.Ref) {
	t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(t, err, "Core's answer")
	eng.HandleEdgeAnswer(&protocol.Envelope{CorID: act.Act}, &protocol.EdgeAnswer{Kind: act.Kind, Status: status, Body: raw,
		Sentence: sentence, Act: &protocol.ActAnswer{Act: act.Act, Count: told, AsOfEra: at.Era, AsOf: at.ID}})
}

// waitingAct is the press door makes at the seat id, as the one act that waits.
func waitingAct(t *testing.T, eng *Engine, id int64, door func(e *Engine, id int64) error) stationlog.Act {
	t.Helper()
	if err := door(eng, id); !errors.Is(err, ErrAskPending) {
		t.Fatalf("pressed = %v, want it waiting", err)
	}
	for _, a := range slices.Backward(actsIn(t, eng)) {
		if a.Answer == nil {
			return a
		}
	}
	t.Fatal("the log holds no press that waits")
	return stationlog.Act{}
}

// actLoad is the load of its bin that act names.
func actLoad(t *testing.T, act stationlog.Act) int64 {
	t.Helper()
	p, err := pressOfAct(&act)
	testutil.MustNoErr(t, err, "the press")
	return p.Epoch
}

// logHead is the last row of eng's log.
func logHead(t *testing.T, eng *Engine) stationlog.Ref {
	t.Helper()
	at, err := stationlog.Head(eng.db.DB)
	testutil.MustNoErr(t, err, "the log's head")
	return at
}

// drawsFrom is the seat id's strokes, one part each, of the part its bin holds now.
func drawsFrom(t *testing.T, eng *Engine, id int64) func(n int) {
	t.Helper()
	node, err := eng.db.GetProcessNode(id)
	testutil.MustNoErr(t, err, "the node")
	claim := &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: string(runtimeOf(t, eng, id).LinesidePayloadCode)}
	return func(n int) {
		for range n {
			eng.handleConsumeTick(node, runtimeOf(t, eng, id), claim, windowTick(node, 1))
		}
	}
}

// TestActs_TheSeatTakesTheNumberOnce: a press that sets the bin's number is made
// and five parts are drawn before Core hears of it. The seat reads the number less
// the five whichever of Core's announcement and its answer comes first, at a seat
// that holds the bin and at one it only stands at. So it does where Core tells the
// number as of a later row, with two of the five in it. The answer is one row of
// the log, the tile then says nothing of the press, and the heartbeat names none.
// cost: 28 leaves, each its own Edge and database: which of the two came first is told apart by the seat's row and
// the log's, as both writers leave them.
func TestActs_TheSeatTakesTheNumberOnce(t *testing.T) {
	t.Parallel()
	for i, c := range actPresses() {
		for _, bound := range []bool{true, false} {
			for _, later := range []bool{false, true} {
				for at := range len(c.says) + 1 {
					if !bound && (c.home || later || len(c.says) > 1) {
						continue // the bin of a home, and strokes of a bin, are at a seat that holds it
					}
					t.Run(fmt.Sprintf("%s, bound %t, as of a later row %t, %d announced before the answer", c.name, bound, later, at), func(t *testing.T) {
						t.Parallel()
						eng, id := seatHolding(t, fmt.Sprintf("ACT-ROW-%d", i), c.home)
						node, err := eng.db.GetProcessNode(id)
						testutil.MustNoErr(t, err, "the node")
						if !bound {
							_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET active_bin_id=NULL, active_bin_epoch=0, remaining_uop_cached=0 WHERE process_node_id=?`, id)
							testutil.MustNoErr(t, err, "a seat that holds no bin")
						}
						shipsItsLog(eng)
						takesActs(eng, actKinds...)
						act := waitingAct(t, eng, id, c.press)
						stroke, row, drawn, had := drawsFrom(t, eng, id), act.Ref, 5, 0
						if !bound {
							drawn = 0
						}
						if later {
							had = 2
							stroke(had)
							row, err = stationlog.Head(eng.db.DB)
							testutil.MustNoErr(t, err, "the row Core has")
						}
						stroke(drawn - had)

						load, person := actLoad(t, act)+int64(len(c.says)), protocol.ActorCoreLifecycle
						if act.Kind == protocol.AskBinCount {
							load, person = actLoad(t, act), "pat"
						}
						answer := func() {
							actAnswered(t, eng, act, protocol.AnswerOK, c.yes(act.Bin, actLoad(t, act)+int64(len(c.says))), "", &c.says[len(c.says)-1], row)
						}
						want := c.says[len(c.says)-1] - (drawn - had)
						for n, says := range c.says {
							if n == at {
								answer()
							}
							if got := runtimeCount(t, eng, id); at == 0 && got != want {
								t.Errorf("answered, the seat reads %d, want %d", got, want)
							}
							eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: act.Bin, CoreNodeName: node.CoreNodeName, NewRemaining: says,
								Epoch: load - int64(len(c.says)-1-n), Actor: person, LogEra: row.Era, LogID: row.ID})
						}
						if at == len(c.says) {
							answer()
						}

						rt := runtimeOf(t, eng, id)
						holds := bound || act.Kind != protocol.AskBinClear // a CLEAR binds no bin
						if rt.RemainingUOPCached != want || (rt.ActiveBinID != nil) != holds || (holds && rt.ActiveBinEpoch != load) {
							t.Errorf("the seat reads %d of load %d (bin %s), want %d of load %d", rt.RemainingUOPCached, rt.ActiveBinEpoch,
								orderRef(rt.ActiveBinID), want, load)
						}
						stated, ok, err := stationlog.StatedAt(eng.db.DB, id, act.Bin, row)
						testutil.MustNoErr(t, err, "what Core said")
						if says := c.says[len(c.says)-1]; holds && (!ok || stated != says) {
							t.Errorf("the log has Core saying %d (%t), want %d", stated, ok, says)
						}
						var twice int
						testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COUNT(*) - COUNT(DISTINCT json_extract(body, '$.gen')) FROM station_log
							WHERE kind IN ('count', 'bind') AND json_extract(body, '$.as_of.id') = ?`, row.ID).Scan(&twice), "the rows of the number")
						more := 0
						if !bound && act.Kind == protocol.AskBinCount && at == 0 {
							more = 1 // the answer sets the number of a seat that holds no bin, and the announcement binds it
						}
						if twice != more {
							t.Errorf("the log holds %d more rows of the number than one a load, want %d", twice, more)
						}
						if bound && string(rt.LinesidePayloadCode) != c.part {
							t.Errorf("the seat's bin holds %q, want %q", rt.LinesidePayloadCode, c.part)
						}
						if got := answersIn(t, eng.db); len(got) != 1 || got[0] != act.Act+" 200 " {
							t.Errorf("the log holds the answers %q, want the one to %s", got, act.Act)
						}
						if l := eng.asks.Through(stationlog.Ref{Era: 9}); len(l.Acts) != 0 || eng.PendingAsks() != 0 || tileSays(eng, node.CoreNodeName) != "" {
							t.Errorf("Core is told that %+v wait and the tile says %q, want none and nothing", l.Acts, tileSays(eng, node.CoreNodeName))
						}
						stroke(1)
						reads, head := runtimeCount(t, eng, id), logHead(t, eng)
						answer()
						if got := runtimeCount(t, eng, id); got != reads || logHead(t, eng) != head {
							t.Errorf("the same answer again: the seat reads %d and the log is at %v, want %d and %v", got, logHead(t, eng), reads, head)
						}
					})
				}
			}
		}
	}
}

// TestActs_AnAnswerThatCouldNotBeSavedComesAgain: where the number, the part or the
// answer's own row cannot be written, the seat is as it was, the log has no answer,
// and the press waits on, on the tile, in the bin's number there, and on the heartbeat.
// So does one whose seat could not be read. Core, told that it waits, sends the answer again, and that one
// is taken whole.
func TestActs_AnAnswerThatCouldNotBeSavedComesAgain(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"the number":        `CREATE TRIGGER broken BEFORE UPDATE OF remaining_uop_cached ON process_node_runtime_states BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		"the part":          `CREATE TRIGGER broken BEFORE UPDATE OF lineside_payload_code ON process_node_runtime_states BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		"the answer's row":  `CREATE TRIGGER broken BEFORE INSERT ON station_log WHEN NEW.kind = 'answer' BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		"the seat not read": `ALTER TABLE process_node_runtime_states RENAME COLUMN active_pull TO broken`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, id := seatHolding(t, "ACT-UNSAVED", false)
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			act := waitingAct(t, eng, id, seatLoad)
			sixty := 60
			answer := func() {
				actAnswered(t, eng, act, protocol.AnswerOK, loadedSixty(act.Bin, 6), "", &sixty, act.Ref)
			}
			before, head, waits := seatSays(t, eng, id), logHead(t, eng), tileSays(eng, "ACT-UNSAVED")
			drawn := asPressed(eng, runtimeOf(t, eng, id)).RemainingUOPCached
			_, err := eng.db.Exec(sql)
			testutil.MustNoErr(t, err, "a database that takes no "+name)

			answer()

			heal := `DROP TRIGGER broken`
			if name == "the seat not read" {
				heal = `ALTER TABLE process_node_runtime_states RENAME COLUMN broken TO active_pull`
			}
			_, err = eng.db.Exec(heal)
			testutil.MustNoErr(t, err, "the database whole again")
			if got := seatSays(t, eng, id); got != before || logHead(t, eng) != head {
				t.Errorf("the seat holds %s and the log is at %v, want %s and %v", got, logHead(t, eng), before, head)
			}
			if l := eng.asks.Through(act.Ref); len(l.Acts) != 1 || tileSays(eng, "ACT-UNSAVED") != waits {
				t.Errorf("Core is told that %+v wait and the tile says %q, want the press and %q", l.Acts, tileSays(eng, "ACT-UNSAVED"), waits)
			}
			if got := asPressed(eng, runtimeOf(t, eng, id)).RemainingUOPCached; got != drawn || drawn != 60 {
				t.Errorf("the tile draws the bin at %d, want the 60 pressed (%d before the answer)", got, drawn)
			}
			answer()
			if rt := runtimeOf(t, eng, id); rt.RemainingUOPCached != 60 || rt.LinesidePayloadCode != "PART-W" || tileSays(eng, "ACT-UNSAVED") != "" {
				t.Errorf("sent again, the seat reads %d of %q and the tile says %q, want 60 of PART-W and nothing",
					rt.RemainingUOPCached, rt.LinesidePayloadCode, tileSays(eng, "ACT-UNSAVED"))
			}
		})
	}
}

// seatSays is what the seat id holds: its bin, load, number and part.
func seatSays(t *testing.T, eng *Engine, id int64) string {
	t.Helper()
	var says string
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COALESCE(active_bin_id, 0) || '/' || active_bin_epoch || '/' || remaining_uop_cached || '/' ||
		lineside_payload_code || '/' || COALESCE(active_order_id, 0) FROM process_node_runtime_states WHERE process_node_id=?`, id).Scan(&says), "the seat")
	return says
}

// TestActs_AnAnswerIsTakenOnce: every answer to a press that waits is a row of the
// log, whatever it finds to set: an hour late, with another bin at the seat or none
// of the station's windows left there, it sets no seat, and the rows a refusal
// brings are read as Core sends them. A refusal, or a request that Core made no
// order for, is said at the window, after a restart too. An answer to a press that
// does not wait does nothing at all.
func TestActs_AnAnswerIsTakenOnce(t *testing.T) {
	t.Parallel()
	const window = "ACT-ENDS"
	sixty := 60
	loaded := func(a stationlog.Act) any { return loadedSixty(a.Bin, 6) }
	gone := func(t *testing.T, eng *Engine, id int64) {
		holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 88, Epoch: 2, Occupied: true})
		_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET active_bin_id=88, active_bin_epoch=2, remaining_uop_cached=7 WHERE process_node_id=?`, id)
		testutil.MustNoErr(t, err, "another bin at the seat")
	}
	for _, c := range []struct {
		name   string
		since  func(t *testing.T, eng *Engine, id int64)
		status int
		says   string
		body   func(a stationlog.Act) any
		told   *int
		want   string
		tile   string
	}{
		{"another bin at the seat", gone, protocol.AnswerOK, "", loaded, &sixty, " 200 ", ""},
		{"the window taken off the station", func(t *testing.T, eng *Engine, id int64) {
			_, err := eng.db.Exec(`DELETE FROM process_nodes WHERE id=?`, id)
			testutil.MustNoErr(t, err, "the window's node gone")
		}, protocol.AnswerOK, "", loaded, &sixty, " 200 ", ""},
		{"refused", nil, protocol.AnswerRefused, "the bin changed", nil, nil, " 409 the bin changed", "on bin 77 refused: the bin changed"},
		{"no number told", nil, protocol.AnswerOK, "", loaded, nil, " 200 ", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, id := seatHolding(t, window, false)
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			act := waitingAct(t, eng, id, seatLoad)
			eng.asks.pending[act.Act].press.at = time.Now().Add(-time.Hour)
			if c.since != nil {
				c.since(t, eng, id)
			}
			var before string
			if c.name != "the window taken off the station" {
				before = seatSays(t, eng, id)
			}
			var body any
			if c.body != nil {
				body = c.body(act)
			}

			actAnswered(t, eng, act, c.status, body, c.says, c.told, act.Ref)

			if got := answersIn(t, eng.db); len(got) != 1 || got[0] != act.Act+c.want {
				t.Errorf("the log holds the answers %q, want %q", got, act.Act+c.want)
			}
			again := silentAfterARestart(t, eng)
			shipsItsLog(again)
			says := func(e *Engine) bool { // its time apart
				got := tileSays(e, window)
				return strings.HasSuffix(got, c.tile) && (got == "") == (c.tile == "")
			}
			for when, e := range map[string]*Engine{"answered": eng, "after a restart": again} {
				if !says(e) || e.PendingAsks() != 0 {
					t.Errorf("%s: the tile says %q with %d presses held, want %q and none", when, tileSays(e, window), e.PendingAsks(), c.tile)
				}
			}
			if before != "" && seatSays(t, eng, id) != before {
				t.Errorf("the seat holds %s, want %s as it was", seatSays(t, eng, id), before)
			}

			head := logHead(t, eng)
			eng.HandleEdgeAnswer(&protocol.Envelope{CorID: act.Act}, &protocol.EdgeAnswer{Kind: act.Kind, Status: protocol.AnswerRefused,
				Sentence: "again", Act: &protocol.ActAnswer{Act: act.Act}, Rows: []protocol.NodeBinsRow{{Node: window, State: protocol.BinsStateEmpty}}})
			if !says(eng) || logHead(t, eng) != head || heldBin(eng, window) == 0 {
				t.Errorf("answered again: the tile says %q, the log is at %v and the tile draws bin %d, want nothing changed",
					tileSays(eng, window), logHead(t, eng), heldBin(eng, window))
			}
		})
	}

	t.Run("a refusal's rows, an hour late", func(t *testing.T) {
		t.Parallel()
		eng, id := seatHolding(t, window, false)
		shipsItsLog(eng)
		takesActs(eng, actKinds...)
		act := waitingAct(t, eng, id, seatLoad)
		eng.asks.pending[act.Act].press.at = time.Now().Add(-time.Hour)
		eng.HandleEdgeAnswer(&protocol.Envelope{CorID: act.Act}, &protocol.EdgeAnswer{Kind: act.Kind, Status: protocol.AnswerRefused,
			Sentence: "the bin changed", Act: &protocol.ActAnswer{Act: act.Act}, Rows: []protocol.NodeBinsRow{{Node: window, State: protocol.BinsStateEmpty}}})
		if got := heldBin(eng, window); got != 0 {
			t.Errorf("the tile draws bin %d, want none, as Core says now", got)
		}
	})

	t.Run("a request with no order made", func(t *testing.T) {
		t.Parallel()
		eng, at := requestStation(t, "consume", true)
		shipsItsLog(eng)
		takesActs(eng, actKinds...)
		act := waitingAct(t, eng, at["RQ-W1"], func(e *Engine, id int64) error {
			_, err := e.RequestFullBin(id, "PART-A", nil)
			return err
		})
		actAnswered(t, eng, act, protocol.AnswerOK, protocol.LoaderRetrieveResponse{Want: 1, Skipped: "no full of PART-A is free"}, "", nil, stationlog.Ref{})
		again := silentAfterARestart(t, eng)
		shipsItsLog(again)
		if got := answersIn(t, eng.db); len(got) != 1 || got[0] != act.Act+" 409 no full of PART-A is free" {
			t.Errorf("the log holds the answers %q, want why none was made", got)
		}
		for when, e := range map[string]*Engine{"answered": eng, "after a restart": again} {
			if p := e.asks.tilePresses()[requestsAt("RQ-W1")]; p == nil || p.Text != "REQUEST FULL PART-A at "+pressedOf(t, act).Local().Format("15:04")+" refused: no full of PART-A is free" {
				t.Errorf("%s: the window says %+v, want why none was made", when, p)
			}
		}
	})
}

// TestActs_ALateYesSaysWhyTheBinStays: Core did the press after the tap had stopped
// waiting, and the bin has no trip out of the window. The tile says when it was
// pressed, on which bin and why the bin stays, also after a restart, until the next
// press there. A reason no person has to act on is not said, and none is said of a
// press whose tap heard it.
func TestActs_ALateYesSaysWhyTheBinStays(t *testing.T) {
	t.Parallel()
	const window = "ACTS-STAYS"
	push, clear := pressDoors[2], pressDoors[1]
	for _, c := range []struct {
		name string
		door func(e *Engine, id int64) error
		body any
		says string // after the press's name, its time and its bin
	}{
		{push.name, push.press, protocol.BinPushResponse{Status: "ok", NoTrip: protocol.NoTripEmpty}, "the bin at " + window + " is empty: LOAD it and it goes"},
		{clear.name, clear.press, protocol.BinClearResponse{Status: "ok", BinID: 77, DeltaEpoch: 6, NoTrip: protocol.NoTripNoOutbound},
			"bin cleared, but " + protocol.NoTripNoOutbound.Say(window)},
		{clear.name, clear.press, protocol.BinClearResponse{Status: "ok", BinID: 77, DeltaEpoch: 6, NoTrip: protocol.NoTripPulled}, ""},
	} {
		t.Run(fmt.Sprintf("%s, %q", c.name, c.says), func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, window, true)
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 77, BinLabel: "SYN-77", Epoch: 5, Occupied: true})
			act := waitingAct(t, eng, id, c.door)
			want := ""
			if c.says != "" {
				want = domain.PressEnded(c.name, pressedOf(t, act), "SYN-77", false, c.says)
			}

			actAnswered(t, eng, act, protocol.AnswerOK, c.body, "", nil, act.Ref)

			if got := tileSays(eng, window); got != want {
				t.Errorf("the tile says %q\nwant %q", got, want)
			}
			if got := tileSays(startedSince(t, eng), window); got != strings.ReplaceAll(want, "SYN-77", "77") {
				t.Errorf("after a restart the tile says %q\nwant %q", got, want)
			}
			next := waitingAct(t, eng, id, push.press)
			if got, waits := tileSays(eng, window), domain.PressWaits("PUSH", pressedOf(t, next)); got != waits {
				t.Errorf("after the next press the tile says %q\nwant %q", got, waits)
			}
		})
	}
}

// TestActs_TheTapHearsItsAnswer: a person whose tap still waits is told what Core
// did, as with an ask: nothing more for a COUNT, whose number the seat took once;
// why the bin has no trip; or Core's refusal.
func TestActs_TheTapHearsItsAnswer(t *testing.T) {
	t.Parallel()
	thirty := 31
	for _, c := range []struct {
		name   string
		press  func(e *Engine, id int64) error
		status int
		body   any
		says   string
		told   *int
		want   string
	}{
		{"COUNT", pressDoors[3].press, protocol.AnswerOK, protocol.BinCountResponse{Status: "ok", BinID: 77, DeltaEpoch: 5, UOPRemaining: 31}, "", &thirty, "<nil>"},
		{"PUSH", pressDoors[2].press, protocol.AnswerOK, protocol.BinPushResponse{NoTrip: protocol.NoTripNoOutbound}, "", nil, protocol.NoTripNoOutbound.Say("ACT-TAP")},
		{"LOAD refused", seatLoad, protocol.AnswerRefused, nil, "the bin changed", nil, "load bin: the bin changed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, id := seatHolding(t, "ACT-TAP", false)
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			eng.asks.waitClock = nil
			heard := make(chan error, 1)
			go func() { heard <- c.press(eng, id) }()
			var acts []stationlog.Act
			for start := time.Now(); len(acts) == 0 || eng.PendingAsks() == 0; acts = actsIn(t, eng) {
				if time.Since(start) > 10*time.Second {
					t.Fatal("the press is not in the log")
				}
			}

			actAnswered(t, eng, acts[0], c.status, c.body, c.says, c.told, acts[0].Ref)

			if got := fmt.Sprint(<-heard); got != c.want {
				t.Errorf("the person hears %q, want %q", got, c.want)
			}
			if refused := c.status == protocol.AnswerRefused; (tileSays(startedSince(t, eng), "ACT-TAP") != "") != refused || (tileSays(eng, "ACT-TAP") != "") != refused {
				t.Errorf("the tile says %q, want a refusal alone said there too", tileSays(eng, "ACT-TAP"))
			}
			var counts int
			testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COUNT(*) FROM station_log WHERE kind = 'count'`).Scan(&counts), "the counts")
			if (counts == 1) != (c.told != nil) {
				t.Errorf("the log holds %d counts of the bin, want one for the number told", counts)
			}
		})
	}
}

// TestActs_ThePartsSinceAreReadOffTheCount: the seat takes the number of a LOAD
// that waited to what it drew since, whatever happened there: the count it reads now
// less the one the press's row holds is the sum of its strokes, and is not asked
// where the count was set since. A station started since adds the strokes up and
// ends on the same number.
func TestActs_ThePartsSinceAreReadOffTheCount(t *testing.T) {
	t.Parallel()
	const window = "ACT-SINCE"
	type rig struct {
		eng     *Engine
		id      int64
		node    *processes.Node
		stroke  func(n int)
		produce func(n int)
		act     stationlog.Act
	}
	must := func(t *testing.T, err error) { t.Helper(); testutil.MustNoErr(t, err, "what happened since") }
	says := func(r *rig, n int, at stationlog.Ref) {
		r.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: r.act.Bin, CoreNodeName: window, NewRemaining: n, Epoch: 5,
			Actor: protocol.ActorCoreLifecycle, LogEra: at.Era, LogID: at.ID})
	}
	lands := func(t *testing.T, r *rig, seq int64) {
		landed, _, err := processes.BindLanding(r.eng.db.DB, r.id, processes.LandingBind{BinID: r.act.Bin, Epoch: 5, Count: 20, PlacedSeq: &seq})
		if err == nil && !landed {
			err = errors.New("the bin did not land")
		}
		must(t, err)
	}
	for _, c := range []struct {
		name  string
		since func(t *testing.T, r *rig)
		off   bool // the count says it
		reads int  // the seat, once the LOAD of 60 is answered
	}{
		{"nothing", func(*testing.T, *rig) {}, true, 60},
		{"5 used", func(_ *testing.T, r *rig) { r.stroke(5) }, true, 55},
		{"3 made", func(_ *testing.T, r *rig) { r.produce(3) }, true, 63},
		{"3 made into a bin of one pack", func(t *testing.T, r *rig) {
			seat, err := processes.GetRuntime(r.eng.db.DB, r.id)
			must(t, err)
			_, err = processes.ChargeSeatUOPStrict(r.eng.db.DB, 3, seat.RemainingUOPCached+3, 0, "", processes.SeatAsReadOf(seat))
			must(t, err)
			drawn := stationlog.Draw{Seat: r.id, Out: protocol.StrokeOutcome{Kind: protocol.StrokeStrict, Charge: 3}}
			drawn.In.Role = protocol.ClaimRoleProduce
			_, err = stationlog.AppendDraw(r.eng.db.DB, drawn)
			must(t, err)
		}, true, 63},
		{"a hold of 4 put on it", func(t *testing.T, r *rig) {
			four := 4
			_, err := r.eng.db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached = remaining_uop_cached + 4 WHERE process_node_id=?`, r.id)
			must(t, err)
			_, err = stationlog.AppendSeat(r.eng.db.DB, stationlog.KindHoldCarried, r.id, stationlog.Change{Seat: r.id, Count: &four})
			must(t, err)
		}, true, 64},
		{"2 used, counted at Core, 3 used", func(t *testing.T, r *rig) { r.stroke(2); says(r, 40, logHead(t, r.eng)); r.stroke(3) }, false, 37},
		{"2 used, counted at Core before the press, 3 used", func(_ *testing.T, r *rig) {
			r.stroke(2)
			says(r, 40, stationlog.Ref{Era: r.act.Ref.Era, ID: r.act.Ref.ID - 1})
			r.stroke(3)
		}, false, 55},
		{"2 used, a correction of Core's, 3 used", func(t *testing.T, r *rig) {
			r.stroke(2)
			r.eng.HandleLogCorrection(&protocol.Envelope{}, countAsOf(1, window, r.act.Bin, 40, logHead(t, r.eng)))
			r.stroke(3)
		}, false, 37},
		{"2 used, its landing told again, 3 used", func(t *testing.T, r *rig) { r.stroke(2); lands(t, r, 40); r.stroke(3) }, false, 55},
		{"2 used, taken away and set down again, 3 used", func(t *testing.T, r *rig) {
			r.stroke(2)
			left, err := r.eng.carrierLeftIfBound(r.id, window, r.act.Bin, 0)
			if err == nil && !left {
				err = errors.New("the bin did not leave")
			}
			must(t, err)
			lands(t, r, 41)
			r.stroke(3)
		}, false, 55},
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted %t", c.name, restarted), func(t *testing.T) {
				t.Parallel()
				eng, id := seatHolding(t, window, false)
				shipsItsLog(eng)
				takesActs(eng, actKinds...)
				node, err := eng.db.GetProcessNode(id)
				testutil.MustNoErr(t, err, "the node")
				r := &rig{eng: eng, id: id, node: node, stroke: drawsFrom(t, eng, id), produce: func(n int) {
					eng.handleProduceTick(node, runtimeOf(t, eng, id), &processes.NodeClaim{Role: protocol.ClaimRoleProduce, PayloadCode: "PART-W"}, n)
				}}
				r.act = waitingAct(t, eng, id, seatLoad)
				c.since(t, r)

				parts, ok, err := stationlog.SeatPartsSinceAct(eng.db.DB, id, r.act.Bin, r.act.Ref)
				testutil.MustNoErr(t, err, "off the count")
				ok = ok && eng.asks.uncorrected(r.act.Ref)
				sum, later, err := stationlog.SeatPartsAfter(eng.db.DB, id, r.act.Bin, r.act.Ref, nil)
				testutil.MustNoErr(t, err, "off the strokes")
				if ok != c.off || (ok && (later || parts != sum)) {
					t.Errorf("the count says %d since (%t), its strokes %d (a later count %t), want the count asked %t and the two the same",
						parts, ok, sum, later, c.off)
				}
				sixty, answered := 60, eng
				if restarted {
					answered = startedSince(t, eng)
					if answered.asks.uncorrected(r.act.Ref) {
						t.Error("a station started since says that no correction came before it did")
					}
				}
				actAnswered(t, answered, r.act, protocol.AnswerOK, loadedSixty(r.act.Bin, 6), "", &sixty, r.act.Ref)
				if got := runtimeCount(t, eng, id); got != c.reads {
					t.Errorf("answered, the seat reads %d, want %d", got, c.reads)
				}
			})
		}
	}
}

// TestActs_ThePileKeepsWhatWasMadeSinceThePress: a person counts 67 in a full bin
// beside which the machine has set 40 aside, and makes 3 more before Core's word
// comes: the 40 are in the person's count and go, and the 3 are not and land on the
// bin with the next stroke, whichever of the announcement and the answer comes
// first, and also where the person counts at Core, as of a row that is no row of the
// seat's. A count of a bin with nothing set aside as it was made drops none.
func TestActs_ThePileKeepsWhatWasMadeSinceThePress(t *testing.T) {
	t.Parallel()
	const bin, node = 7301, "PRODUCE-NODE"
	for _, held := range []int{40, 0} {
		for _, order := range []string{"announced", "answered", "announced, answered", "answered, announced", "announced, 2 made, answered", "announced: counted at Core"} {
			t.Run(fmt.Sprintf("%d set aside, %s", held, order), func(t *testing.T) {
				t.Parallel()
				eng, _, processID, id, styleID, claimID := strictSeatOn(t, testEngineDB(t), betweenBinsPack, betweenBinsPack, held, "WIDGET-A", true)
				cart := int64(bin)
				testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(id, &claimID, &cart, 3, betweenBinsPack), "load 3")
				eng.SetInventoryDeltaSink(&fakeDeltaSink{db: eng.db})
				setAskClock(eng, waitRunOut{clock.Real()})
				shipsItsLog(eng)
				takesActs(eng, actKinds...)
				comes := order
				var act stationlog.Act
				if order, _, core := strings.Cut(order, ": "); core {
					_, err := stationlog.Append(eng.db.DB, stationlog.KindReading, stationlog.Change{})
					testutil.MustNoErr(t, err, "the last row Core has")
					act.Ref = logHead(t, eng)
					comes = order
				} else {
					act = waitingAct(t, eng, id, func(e *Engine, id int64) error { return e.RecordBinCount(id, drawn(e, id), 67, "pat") })
				}
				charSPTick(eng, processID, styleID, 3)
				counted, made := 67, 3

				for _, word := range strings.Split(comes, ", ") {
					switch word {
					case "announced":
						eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: bin, CoreNodeName: node, NewRemaining: counted, Epoch: 3,
							Actor: "pat", LogEra: act.Ref.Era, LogID: act.Ref.ID})
					case "answered":
						actAnswered(t, eng, act, protocol.AnswerOK, protocol.BinCountResponse{Status: "ok", BinID: bin, DeltaEpoch: 3,
							UOPRemaining: counted}, "", &counted, act.Ref)
					default:
						charSPTick(eng, processID, styleID, 2)
						made += 2
					}
				}
				charSPTick(eng, processID, styleID, 1)

				assertSeat(t, eng, id, counted+made+1, 0, "")
				var drops []protocol.HoldDropped
				if held != 0 {
					drops = append(drops, protocol.HoldDropped{Reason: protocol.HoldDropNoCarrier, Qty: int64(held), PayloadCode: "WIDGET-A",
						Node: node, CalledBy: "edge:recount"})
				}
				assertDrops(t, eng.db, drops...)
			})
		}
	}
}

// TestActs_ALoadThatWaitsTakesTheStrokes: from a LOAD's press the line draws what
// was put in, so its strokes are the bin's, whatever the seat held, at the ratio of
// the part loaded, and also after a restart. Core's 60 then stands at 60 less those;
// where it refuses the LOAD they stay on the bin as it was. A LOAD of a part the
// line does not draw there, or of a bin no longer there, changes no stroke.
func TestActs_ALoadThatWaitsTakesTheStrokes(t *testing.T) {
	t.Parallel()
	const window = "ACT-BEHIND"
	for _, c := range []struct {
		name, part string
		seat       domain.LinesideCarrier
		count      int
		left       bool // the bin has gone and another stands there
		behind     int  // the seat, five strokes after the press
		done       int  // and once the LOAD of 60 is done
	}{
		{"a known empty", "PART-W", domain.KnownCarrier(""), 0, false, -5, 55},
		{"an empty of no known part", "PART-W", domain.UnknownCarrier(), 0, false, -5, 55},
		{"a partial of the part", "PART-W", domain.KnownCarrier("PART-W"), 12, false, 7, 55},
		{"a known empty, LOAD of a part that goes two at a time", "PART-2", domain.KnownCarrier(""), 0, false, -10, 50},
		{"a known empty, LOAD of a part not drawn there", "PART-X", domain.KnownCarrier(""), 0, false, 0, 60},
		{"another known empty since", "PART-W", domain.KnownCarrier(""), 0, true, 0, 0},
		{"a known empty, LOAD of a part not drawn there before it", "PART-W", domain.KnownCarrier(""), 0, false, -5, 55},
	} {
		for _, end := range []string{"done", "refused", "done after a restart"} {
			t.Run(c.name+", "+end, func(t *testing.T) {
				t.Parallel()
				eng, id := seatHolding(t, window, false)
				testutil.MustNoErr(t, eng.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 9102, Name: "PART-2", Code: "PART-2", UOPCapacity: 100,
					Manifest: []protocol.ManifestItem{{PartNumber: "PART-2", PartsPerCycle: 2}}}), "PART-2 in the catalog")
				_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=? WHERE process_node_id=?`, c.count, id)
				testutil.MustNoErr(t, err, "the seat's count")
				eng.recordLinesideCarrier(id, window, c.seat, domain.CarrierFromOperator)
				if strings.HasSuffix(c.name, "before it") {
					actAt(t, eng.db, id, "a0", protocol.AskBinLoad, 77, protocol.BinLoadRequest{NodeName: window, BinID: 77, PayloadCode: "PART-X"}, 0)
				}
				shipsItsLog(eng)
				takesActs(eng, actKinds...)
				node, err := eng.db.GetProcessNode(id)
				testutil.MustNoErr(t, err, "the node")
				claim := &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: "PART-W", AllowedPayloadCodes: []string{"PART-W", "PART-2"},
					PiecesPerCycle: 1}
				act := waitingAct(t, eng, id, seatLoad)
				if c.part != "PART-W" { // the window loads no other: the same press, of another part
					_, err := eng.db.Exec(`UPDATE station_log SET body = json_set(body, '$.ask.payload_code', ?) WHERE kind = 'act'`, c.part)
					testutil.MustNoErr(t, err, "the part")
				}
				if c.part != "PART-W" || end == "done after a restart" {
					eng = startedSince(t, eng)
				}
				if c.left {
					holdActableBins(t, eng, protocol.NodeBinsRow{Node: window, BinID: 88, Epoch: 1, Occupied: true})
					other := int64(88)
					testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(id, nil, &other, 1, 0), "another bin")
					eng.recordLinesideCarrier(id, window, c.seat, domain.CarrierFromOperator)
				}

				for range 5 {
					eng.handleConsumeTick(node, runtimeOf(t, eng, id), claim, windowTick(node, 1))
				}

				if got := runtimeCount(t, eng, id); got != c.behind {
					t.Errorf("five strokes after the press the seat reads %d, want %d", got, c.behind)
				}
				want, sixty := c.done, 60
				if end == "refused" {
					want = c.behind
					actAnswered(t, eng, act, protocol.AnswerRefused, nil, "the bin changed", nil, act.Ref)
				} else {
					actAnswered(t, eng, act, protocol.AnswerOK, loadedSixty(act.Bin, 6), "", &sixty, act.Ref)
				}
				if got := runtimeCount(t, eng, id); got != want {
					t.Errorf("the LOAD %s, the seat reads %d, want %d", end, got, want)
				}
			})
		}
	}
}

// TestActs_ASeatReadsThePressesThatWait: until Core answers, a seat's tile and its
// RELEASE read the bin there as the people at it left it: the part and the number of
// the presses that wait, in the order made, less what the line drew since. One Core
// refused is not read, nor is one of another bin; the seat's own record is as it was.
// So it is after a restart.
func TestActs_ASeatReadsThePressesThatWait(t *testing.T) {
	t.Parallel()
	const window = "ACTS-READ"
	load, clear, push, count := seatLoad, pressDoors[1].press, pressDoors[2].press, pressDoors[3].press
	type doors = []func(e *Engine, id int64) error
	for _, c := range []struct {
		name    string
		presses doors
		refused bool // the last one
		want    string
	}{
		{"none", nil, false, "PART-W 10"},
		{"LOAD", doors{load}, false, "PART-W 58"},
		{"CLEAR", doors{clear}, false, " -2"},
		{"COUNT", doors{count}, false, "PART-W 29"},
		{"PUSH", doors{push}, false, "PART-W 10"},
		{"LOAD, COUNT", doors{load, count}, false, "PART-W 29"},
		{"COUNT, LOAD that says no number", doors{count, func(e *Engine, id int64) error {
			return e.LoadBin(id, drawn(e, id), "PART-W", nil, scManifest)
		}}, false, "PART-W 10"},
		{"COUNT, LOAD, PUSH", doors{count, load, push}, false, "PART-W 58"},
		{"LOAD, CLEAR refused", doors{load, clear}, true, "PART-W 58"},
		{"COUNT refused", doors{count}, true, "PART-W 10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, id := seatHolding(t, window, false)
			_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=12 WHERE process_node_id=?`, id)
			testutil.MustNoErr(t, err, "the seat's count")
			shipsItsLog(eng)
			takesActs(eng, actKinds...)
			var last stationlog.Act
			for _, press := range c.presses {
				last = waitingAct(t, eng, id, press)
			}
			drawsFrom(t, eng, id)(2)
			if c.refused {
				actAnswered(t, eng, last, protocol.AnswerRefused, nil, "the bin changed", nil, last.Ref)
			}
			node, err := eng.db.GetProcessNode(id)
			testutil.MustNoErr(t, err, "the node")
			reads := func(e *Engine) string {
				rt := runtimeOf(t, e, id)
				as := asPressed(e, rt)
				e.countMu.Lock()
				defer e.countMu.Unlock()
				exact, err := pressedCount(e, e.db.DB, node, rt)
				if exact == nil {
					exact = &rt.RemainingUOPCached
				}
				if err != nil || *exact != as.RemainingUOPCached || rt.RemainingUOPCached != 10 {
					t.Errorf("a RELEASE reads %d (%v) and the tile %d; the seat holds %d, want 10", *exact, err, as.RemainingUOPCached, rt.RemainingUOPCached)
				}
				return as.SeatPart("") + " " + strconv.Itoa(as.RemainingUOPCached)
			}
			if got := reads(eng); got != c.want {
				t.Errorf("the seat reads %q, want %q", got, c.want)
			}
			if got := reads(startedSince(t, eng)); got != c.want {
				t.Errorf("the station started again, the seat reads %q, want %q", got, c.want)
			}
		})
	}
	eng, id := seatHolding(t, window, false)
	shipsItsLog(eng)
	takesActs(eng, actKinds...)
	waitingAct(t, eng, id, load)
	other := int64(88)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(id, nil, &other, 1, 7), "another bin")
	if as := asPressed(eng, runtimeOf(t, eng, id)); as.RemainingUOPCached != 7 {
		t.Errorf("the bin loaded has left: the seat reads %d in the one there, want 7", as.RemainingUOPCached)
	}
}
