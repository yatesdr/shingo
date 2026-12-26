//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
)

// missingTaps is an engine whose first misses taps at a window meet a trip
// written while they looked, and counts the runs.
type missingTaps struct {
	EngineOrchestration
	misses, runs int
}

func (m *missingTaps) miss() error {
	if m.runs++; m.runs <= m.misses {
		return dispatch.ErrCartChanged
	}
	return nil
}

func (m *missingTaps) LoadAtWindow(tap engine.WindowTap, manifestJSON, payloadCode string, declared *int64, replace bool) (int64, int, dispatch.Trip, error) {
	if err := m.miss(); err != nil {
		return 0, 0, dispatch.Trip{}, err
	}
	return m.EngineOrchestration.LoadAtWindow(tap, manifestJSON, payloadCode, declared, replace)
}

func (m *missingTaps) ClearAtWindow(tap engine.WindowTap, binTypeID *int64, stamp domain.BareStamp, layers *int) (int64, dispatch.Trip, error) {
	if err := m.miss(); err != nil {
		return 0, dispatch.Trip{}, err
	}
	return m.EngineOrchestration.ClearAtWindow(tap, binTypeID, stamp, layers)
}

func (m *missingTaps) PushAtWindow(tap engine.WindowTap) (dispatch.Trip, error) {
	if err := m.miss(); err != nil {
		return dispatch.Trip{}, err
	}
	return m.EngineOrchestration.PushAtWindow(tap)
}

// TestWindowTapDoors_OnceMoreIsOnce: a LOAD, a CLEAR or a PUSH that met a trip
// written while it looked runs once more, and answers as if it had been first;
// one that meets a second is refused with a sentence. A PUSH of a bin that has
// left the window is refused too.
// MUTATION: drop "&& !again" from a door, which then never ends, or the arm.
func TestWindowTapDoors_OnceMoreIsOnce(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "TAP-TWICE")
	ten := int64(10)
	ask := func(door func(*Doors) asks.Door, body any, misses int) (asks.Result, int) {
		raw, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "the ask")
		m := &missingTaps{EngineOrchestration: h.orchestration, misses: misses}
		d := h.doors()
		d.orchestration = m
		return door(d)("line-1", raw), m.runs
	}
	push := func(d *Doors) asks.Door { return d.AskBinPush }
	for _, tc := range []struct {
		name string
		door func(*Doors) asks.Door
		body any
	}{
		{"LOAD", func(d *Doors) asks.Door { return d.AskBinLoad }, protocol.BinLoadRequest{NodeName: sd.StorageNode.Name,
			BinID: bin.ID, PayloadCode: sd.Payload.Code, UOPCount: &ten, CoreSends: true}},
		{"CLEAR", func(d *Doors) asks.Door { return d.AskBinClear }, protocol.BinClearRequest{NodeName: sd.StorageNode.Name, BinID: bin.ID, CoreSends: true}},
		{"PUSH", push, protocol.BinPushRequest{NodeName: sd.StorageNode.Name, BinID: bin.ID}},
	} {
		if res, runs := ask(tc.door, tc.body, 1); res.Status != http.StatusOK || runs != 2 {
			t.Errorf("%s: one miss answered %d %q after %d run(s), want 200 after 2", tc.name, res.Status, res.Sentence, runs)
		}
		if res, runs := ask(tc.door, tc.body, 2); res.Status != http.StatusConflict || res.Sentence != dispatch.ErrCartChanged.Error() || runs != 2 {
			t.Errorf("%s: two misses answered %d %q after %d run(s), want 409 %q after 2", tc.name, res.Status, res.Sentence, runs, dispatch.ErrCartChanged)
		}
	}
	res, runs := ask(push, protocol.BinPushRequest{NodeName: sd.LineNode.Name, BinID: bin.ID}, 0)
	if res.Status != http.StatusConflict || !strings.Contains(res.Sentence, bin.Label) || runs != 0 {
		t.Errorf("a PUSH at a window the bin is not on answered %d %q after %d run(s), want 409 naming the bin", res.Status, res.Sentence, runs)
	}
}

// pressWindow is a loader's window that holds what it loads, the ask server
// over the doors as Core builds it, and what it has answered.
type pressWindow struct {
	h       *Handlers
	db      *store.DB
	sd      *testdb.StandardData
	srv     *asks.Server
	bin     int64
	answers []int
	last    *protocol.EdgeAnswer
}

func newPressWindow(t *testing.T) *pressWindow {
	t.Helper()
	h, db := testHandlers(t)
	w := &pressWindow{h: h, db: db, sd: testdb.SetupStandardData(t, db)}
	var created struct {
		ID int64 `json:"id"`
	}
	testutil.MustNoErr(t, json.Unmarshal(postJSON(t, h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name": "LATE-PRESS", "role": "produce"}).Body.Bytes(), &created), "the loader")
	postJSON(t, h.apiSetLoaderHome, "/api/loader/set-home", map[string]any{
		"loader_id": created.ID, "position_node_id": w.sd.StorageNode.ID, "payload_code": w.sd.Payload.Code})
	postJSON(t, h.apiUpdateLoader, "/api/loader/update", map[string]any{"id": created.ID, "name": "LATE-PRESS",
		"layout": "shared_window", "replenishment": "operator", "hold_loaded": true, "dwell_minutes": 5})
	w.srv = asks.New(db, func(env *protocol.Envelope, a *protocol.EdgeAnswer) (int64, error) {
		w.answers, w.last = append(w.answers, a.Status), a
		return db.EnqueueOutboxReturningID("dispatch", []byte("{}"), "data.reply."+protocol.SubjectEdgeAnswer, env.Src.Station)
	})
	for _, d := range h.doors().AskDoors() {
		w.srv.Register(d.Kind, d.Door, d.Replay)
	}
	w.bin = testdb.CreateBinAtNode(t, db, "", w.sd.StorageNode.ID, "LATE-1").ID
	return w
}

// handle gives Core the ask id of kind with body.
func (w *pressWindow) handle(t *testing.T, id, kind string, body any) {
	t.Helper()
	w.srv.Handle(&protocol.Envelope{ID: id, Type: protocol.TypeData,
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}}, &protocol.EdgeAsk{Kind: kind, Body: mustJSON(t, body)})
}

func (w *pressWindow) read(t *testing.T) *bins.Bin {
	t.Helper()
	b, err := w.db.GetBin(w.bin)
	testutil.MustNoErr(t, err, "the bin")
	return b
}

// load is another person's LOAD of n at the window, onto the bin emptied first.
func (w *pressWindow) load(t *testing.T, n int64) {
	t.Helper()
	at := w.sd.StorageNode.Name
	if w.read(t).PayloadCode != "" {
		w.handle(t, uuid.NewString(), protocol.AskBinClear, protocol.BinClearRequest{NodeName: at, BinID: w.bin, CoreSends: true})
	}
	w.handle(t, uuid.NewString(), protocol.AskBinLoad, protocol.BinLoadRequest{NodeName: at, BinID: w.bin,
		PayloadCode: w.sd.Payload.Code, UOPCount: &n, CoreSends: true})
	if b := w.read(t); b.UOPRemaining != int(n) || !b.OnHold() {
		t.Fatalf("the LOAD of %d left the bin %+v, answers %v", n, b, w.answers)
	}
}

// holds is what a press writes: the bin's part, count and hold, and how many
// counts of it are recorded.
func (w *pressWindow) holds(t *testing.T) string {
	t.Helper()
	b := w.read(t)
	var counts int
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COUNT(*) FROM bin_uop_ledger WHERE bin_id=$1 AND op='cycle_count'`, w.bin).
		Scan(&counts), "the counts recorded")
	return fmt.Sprintf("part=%q uop=%d held=%v generation=%d counts=%d", b.PayloadCode, b.UOPRemaining, b.OnHold(), b.DeltaEpoch, counts)
}

// TestWindowPressDoors_ACopyThatLandsAnHourLate: a LOAD, CLEAR, count or PUSH
// can reach Core long after it was pressed, as a second copy of one Core
// answered or as one it never had, with nothing changed since, after another
// LOAD, or after the bin left the window. A second copy is answered with the
// first answer and writes nothing; one Core never had is taken only while the
// bin is still under the load it was pressed on. An older station's CLEAR and
// PUSH name no load, and act on what stands there.
// cost: 36 leaves, a press, a copy and a moment each, each its own database: what a late copy writes shows only in the rows its door leaves.
func TestWindowPressDoors_ACopyThatLandsAnHourLate(t *testing.T) {
	t.Parallel()
	const nothing, another, left = "nothing changed since", "another load since", "the bin has left"
	seven := int64(7)
	type late map[string]string
	for _, p := range []struct {
		name, kind string
		full       bool // pressed on a loaded bin, which its window holds
		body       func(w *pressWindow, b *bins.Bin) any
		again      late // a second copy of one Core answered
		first      late // one Core never had
	}{
		{name: "LOAD", kind: protocol.AskBinLoad, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinLoadRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, Epoch: b.DeltaEpoch,
				Expect: protocol.LoadExpectBare, PayloadCode: w.sd.Payload.Code, UOPCount: &seven, CoreSends: true}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "409", left: "400"}},
		{name: "CLEAR", kind: protocol.AskBinClear, full: true, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, Epoch: b.DeltaEpoch, CoreSends: true}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "409", left: "400"}},
		{name: "an older station's CLEAR, naming no generation", kind: protocol.AskBinClear, full: true, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, CoreSends: true}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "200, wrote", left: "400"}},
		{name: "count", kind: protocol.AskBinCount, full: true, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinCountRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, Epoch: b.DeltaEpoch, ActualUOP: 7, Actor: "line-1"}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "409", left: "400"}},
		{name: "PUSH", kind: protocol.AskBinPush, full: true, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinPushRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, Epoch: b.DeltaEpoch}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "409", left: "409"}},
		{name: "an older station's PUSH, naming no generation", kind: protocol.AskBinPush, full: true, body: func(w *pressWindow, b *bins.Bin) any {
			return protocol.BinPushRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID}
		},
			again: late{nothing: "first answer", another: "first answer", left: "first answer"},
			first: late{nothing: "200, wrote", another: "200, wrote", left: "409"}},
	} {
		for _, copyOf := range []string{"a second copy", "one Core never had"} {
			for _, since := range []string{nothing, another, left} {
				t.Run(p.name+", "+copyOf+", "+since, func(t *testing.T) {
					t.Parallel()
					w, want, id := newPressWindow(t), p.first[since], uuid.NewString()
					if p.full {
						w.load(t, 30)
					}
					body := p.body(w, w.read(t))
					if copyOf == "a second copy" {
						want = p.again[since]
						if w.handle(t, id, p.kind, body); w.answers[len(w.answers)-1] != http.StatusOK {
							t.Fatalf("the first copy answered %v", w.answers)
						}
					}
					switch since {
					case another:
						w.load(t, 40)
					case left:
						_, err := w.h.engine.BinService().Lift(w.bin, service.PickupNotice{})
						testutil.MustNoErr(t, err, "the bin leaves")
					}
					before, answered := w.holds(t), len(w.answers)
					w.handle(t, id, p.kind, body)
					got := "first answer"
					if len(w.answers) > answered {
						got = fmt.Sprint(w.answers[answered])
					}
					after := w.holds(t)
					if after != before {
						got += ", wrote"
					}
					if got != want {
						t.Errorf("answered %q, want %q\n before %s\n after  %s", got, want, before, after)
					}
				})
			}
		}
	}
}

// carried is a count of 25 of the bin b, pressed a minute ago at row 1 of
// line-1's log, for the CLEAR or PUSH pressed after it, which used none of it
// since.
func (w *pressWindow) carried(t *testing.T, b *bins.Bin) *protocol.CarriedCount {
	t.Helper()
	_, err := w.db.Exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ('line-1', 0)`)
	testutil.MustNoErr(t, err, "the station and its clock")
	pressed := time.Now().Add(-time.Minute)
	return &protocol.CarriedCount{BinCountRequest: protocol.BinCountRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID,
		Epoch: b.DeltaEpoch, ActualUOP: 25, Again: true, Actor: "window-counter", LogEra: 1, LogID: 1, PressedAt: &pressed}}
}

// TestWindowPressDoors_ARefusedPressLeavesItsCount: Core refuses a CLEAR that
// brings a count of 25. The count is taken by itself, once, whether or not Core
// had it before; a count of a load that has ended is not.
func TestWindowPressDoors_ARefusedPressLeavesItsCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		had  bool // Core had taken the count before the CLEAR came
		over bool // the bin was loaded again since the count
		want string
	}{
		{"one Core never had", false, false, "uop=25 counts=1"},
		{"one Core had taken", true, false, "uop=25 counts=1"},
		{"one of a load that has ended", false, true, "uop=40 counts=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newPressWindow(t)
			w.load(t, 30)
			b := w.read(t)
			count := w.carried(t, b)
			if tc.had {
				w.handle(t, uuid.NewString(), protocol.AskBinCount, count.BinCountRequest)
			}
			if tc.over {
				w.load(t, 40)
			}
			res := w.h.doors().AskBinClear("line-1", mustJSON(t, protocol.BinClearRequest{NodeName: count.NodeName, BinID: b.ID,
				BinTypeCode: "NO-SUCH-TYPE", CoreSends: true, Count: count}))
			if res.Status != http.StatusBadRequest {
				t.Errorf("the CLEAR answered %d %q, want 400", res.Status, res.Sentence)
			}
			var counts int
			testutil.MustNoErr(t, w.db.QueryRow(`SELECT COUNT(*) FROM bin_uop_ledger WHERE bin_id=$1 AND op='cycle_count'`, w.bin).
				Scan(&counts), "the counts recorded")
			if got := fmt.Sprintf("uop=%d counts=%d", w.read(t).UOPRemaining, counts); got != tc.want {
				t.Errorf("Core holds %s, want %s", got, tc.want)
			}
		})
	}
}

// countedMeanwhile is Core's taps with a person's count of 28 made at Core just
// before the first one writes.
type countedMeanwhile struct {
	EngineOrchestration
	count func()
	runs  int
}

func (c *countedMeanwhile) ClearAtWindow(tap engine.WindowTap, binTypeID *int64, stamp domain.BareStamp, layers *int) (int64, dispatch.Trip, error) {
	if c.runs++; c.runs == 1 {
		c.count()
	}
	return c.EngineOrchestration.ClearAtWindow(tap, binTypeID, stamp, layers)
}

// TestWindowPressDoors_ACountAtCoreMeanwhileIsTheLast: a person counts the bin
// at Core after the CLEAR's door has looked at the count it brings and before it
// writes. The CLEAR looks again and goes at that person's number.
func TestWindowPressDoors_ACountAtCoreMeanwhileIsTheLast(t *testing.T) {
	t.Parallel()
	w := newPressWindow(t)
	w.load(t, 30)
	b := w.read(t)
	d := w.h.doors()
	taps := &countedMeanwhile{EngineOrchestration: w.h.orchestration, count: func() {
		_, err := w.h.engine.BinService().RecordCount(w.read(t), 28, "core-counter")
		testutil.MustNoErr(t, err, "the count at Core")
	}}
	d.orchestration = taps
	res := d.AskBinClear("line-1", mustJSON(t, protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID,
		Epoch: b.DeltaEpoch, CoreSends: true, Count: w.carried(t, b)}))
	cleared, ok := res.Body.(protocol.BinClearResponse)
	if !ok || res.Status != http.StatusOK || cleared.ClearedUOP != 28 || taps.runs != 2 {
		t.Errorf("the CLEAR answered %d %q %+v after %d run(s), want 200 at 28 after 2", res.Status, res.Sentence, res.Body, taps.runs)
	}
}

// TestWindowPressDoors_ACountOfAnotherLoadIsNotTaken: the bin holds 30, and a
// CLEAR of it brings a count of 25 of another bin, or of this one's load before.
// The count is not taken, and the CLEAR goes at Core's number.
func TestWindowPressDoors_ACountOfAnotherLoadIsNotTaken(t *testing.T) {
	t.Parallel()
	w := newPressWindow(t)
	w.load(t, 30)
	count := w.carried(t, w.read(t))
	for _, of := range []string{"another bin", "the load before"} {
		w.load(t, 30)
		b := w.read(t)
		if count.BinID, count.Epoch = b.ID, b.DeltaEpoch-1; of == "another bin" {
			count.BinID, count.Epoch = b.ID+1, b.DeltaEpoch
		}
		res := w.h.doors().AskBinClear("line-1", mustJSON(t, protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID,
			Epoch: b.DeltaEpoch, CoreSends: true, Count: count}))
		if cleared, ok := res.Body.(protocol.BinClearResponse); !ok || cleared.ClearedUOP != 30 {
			t.Errorf("a count of %s: the CLEAR answered %d %q %+v, want 200 at 30", of, res.Status, res.Sentence, res.Body)
		}
	}
}

// TestWindowPressDoors_ACountIsOfALoadAloneOrBrought: a count is taken by itself
// where it names the bin's load or, as an older station's does, none, and not
// where it names the load before. One a CLEAR brings is taken in the same cases.
func TestWindowPressDoors_ACountIsOfALoadAloneOrBrought(t *testing.T) {
	t.Parallel()
	w := newPressWindow(t)
	w.load(t, 30)
	count := w.carried(t, w.read(t))
	for _, tc := range []struct {
		names string
		epoch func(current int64) int64
		taken bool
	}{
		{"this load", func(n int64) int64 { return n }, true},
		{"no load", func(int64) int64 { return 0 }, true},
		{"the load before", func(n int64) int64 { return n - 1 }, false},
	} {
		w.load(t, 30)
		count.Epoch = tc.epoch(w.read(t).DeltaEpoch)
		alone := w.h.doors().AskBinCount("line-1", mustJSON(t, count.BinCountRequest))
		if got := w.read(t).UOPRemaining == 25; got != tc.taken {
			t.Errorf("a count that names %s: by itself it answered %d and is taken: %t, want %t", tc.names, alone.Status, got, tc.taken)
		}
		w.load(t, 30)
		b := w.read(t)
		count.Epoch = tc.epoch(b.DeltaEpoch)
		res := w.h.doors().AskBinClear("line-1", mustJSON(t, protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID,
			Epoch: b.DeltaEpoch, CoreSends: true, Count: count}))
		if cleared, ok := res.Body.(protocol.BinClearResponse); !ok || (cleared.ClearedUOP == 25) != tc.taken {
			t.Errorf("a count that names %s: the CLEAR that brings it answered %d %+v, want it taken: %t", tc.names, res.Status, res.Body, tc.taken)
		}
	}
}
