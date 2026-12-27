//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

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

func (m *missingTaps) LoadAtWindow(tap engine.WindowTap, manifestJSON, payloadCode string, declared *int64, replace bool) (dispatch.Trip, error) {
	if err := m.miss(); err != nil {
		return dispatch.Trip{}, err
	}
	return m.EngineOrchestration.LoadAtWindow(tap, manifestJSON, payloadCode, declared, replace)
}

func (m *missingTaps) ClearAtWindow(tap engine.WindowTap, binTypeID *int64, stamp domain.BareStamp, layers *int) (dispatch.Trip, error) {
	if err := m.miss(); err != nil {
		return dispatch.Trip{}, err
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
	return pressWindowOver(t, testdb.Open(t))
}

// pressWindowOver is newPressWindow over a store the test opened.
func pressWindowOver(t *testing.T, db *store.DB) *pressWindow {
	t.Helper()
	h := handlersOver(t, db)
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
