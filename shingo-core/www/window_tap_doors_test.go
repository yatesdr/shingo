//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/internal/testdb"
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
