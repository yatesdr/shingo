//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/eventbus"
	"shingo/protocol/testutil"

	"shingocore/asks"
	"shingocore/engine"
	"shingocore/internal/testdb"
)

// bin_hold_doors_test.go — the bin hold's whole ride through its real doors,
// not the store functions beneath them: the LOAD locks (the loader's toggle
// decides), the PUSH unlocks, the loader save's toggle-off clears everything
// the loader holds. The dwell timer is engine's (bin_hold_docker_test.go) and
// the lock's effect on sourcing is dispatch's (bin_hold_docker_test.go there).
//
//	LOAD (apiBinLoad)              → locked by 'hold', a timestamp set
//	PUSH (AskBinPush door)         → unlocked, announced
//	LOAD again, CLEAR (AskBinClear door) → unlocked in the clear's write (UnlockHoldTx)
//	LOAD again                     → locked again
//	the loader save (apiUpdateLoader, hold off) → cleared (ClearHoldsForLoader), announced
//
// Announced: each unlock emits the bin's unlocked event, the one the
// fulfillment scanner's trigger and the bins feed subscribe to, so a line
// waiting for the cart and the station's tile hear at once.
func TestBinHold_TheRideThroughTheDoors(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-HOLD-RIDE-1")

	var evMu sync.Mutex
	var unlocks []engine.BinUpdatedEvent
	eventbus.SubscribeTyped(h.engine.EventBus(), func(evt eventbus.TypedEvent[engine.EventType, engine.BinUpdatedEvent]) {
		if evt.Payload.BinID == bin.ID && evt.Payload.Action == engine.BinActionUnlocked {
			evMu.Lock()
			unlocks = append(unlocks, evt.Payload)
			evMu.Unlock()
		}
	}, engine.EventBinUpdated)
	announced := func(step string, want int) {
		t.Helper()
		evMu.Lock()
		defer evMu.Unlock()
		if len(unlocks) != want {
			t.Fatalf("after %s: %d unlocked events for the bin, want %d: the scanner and the bins feed hear nothing", step, len(unlocks), want)
		}
		if ev := unlocks[want-1]; ev.NodeID != sd.StorageNode.ID || ev.PayloadCode != sd.Payload.Code {
			t.Fatalf("after %s: the event names node %d and payload %q, want the window %d and %q",
				step, ev.NodeID, ev.PayloadCode, sd.StorageNode.ID, sd.Payload.Code)
		}
	}

	// The loader and its home at the window, through the real doors.
	var created struct {
		ID int64 `json:"id"`
	}
	testutil.MustNoErr(t, json.Unmarshal(postJSON(t, h.apiCreateLoader, "/api/loader/create", map[string]any{
		"name": "HOLD-RIDE", "role": "produce",
	}).Body.Bytes(), &created), "decode create")
	testutil.MustNoErr(t, json.Unmarshal(postJSON(t, h.apiSetLoaderHome, "/api/loader/set-home", map[string]any{
		"loader_id": created.ID, "position_node_id": sd.StorageNode.ID, "payload_code": sd.Payload.Code,
	}).Body.Bytes(), &struct{}{}), "set home")
	fullRow := func(hold bool) map[string]any {
		return map[string]any{
			"id": created.ID, "name": "HOLD-RIDE", "layout": "shared_window",
			"replenishment": "operator", "hold_loaded": hold, "dwell_minutes": 5,
		}
	}
	if rec := postJSON(t, h.apiUpdateLoader, "/api/loader/update", fullRow(true)); rec.Code != http.StatusOK {
		t.Fatalf("hold on: %d %s", rec.Code, rec.Body.String())
	}

	locked := func() (bool, string) {
		var locked bool
		var by string
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT locked, COALESCE(locked_by,'') FROM bins WHERE id=$1`, bin.ID).
			Scan(&locked, &by), "read the lock")
		return locked, by
	}

	// THE LOAD HOLDS. A hold-enabled loader's loaded cart is locked the
	// moment the load lands.
	load := func() {
		if rec := postJSON(t, h.apiBinLoad, "/api/telemetry/bin-load", map[string]any{
			"node_name": sd.StorageNode.Name, "bin_id": bin.ID, "payload_code": sd.Payload.Code,
			"uop_count": 12, "manifest": []map[string]any{{"part_number": "P1"}},
		}); rec.Code != http.StatusOK {
			t.Fatalf("load: %d %s", rec.Code, rec.Body.String())
		}
	}
	load()
	if got, by := locked(); !got || by != "hold" {
		t.Fatalf("after LOAD the cart is locked=%v by %q, want locked by hold", got, by)
	}

	// THE PUSH RELEASES. The door the tile's PUSH panel taps.
	doors := h.doors()
	push := func() asks.Result {
		raw, err := json.Marshal(protocol.BinPushRequest{BinID: bin.ID})
		testutil.MustNoErr(t, err, "marshal push")
		return doors.AskBinPush("", raw)
	}
	if res := push(); res.Status != http.StatusOK {
		t.Fatalf("PUSH: %d %s", res.Status, res.Sentence)
	}
	if got, _ := locked(); got {
		t.Fatal("after PUSH the cart is still locked, want unlocked")
	}
	announced("PUSH", 1)

	// THE CLEAR RELEASES. A held cart cleared at the station is empty and for
	// reuse: the hold leaves with the manifest, in the clear's own write.
	load()
	if got, by := locked(); !got || by != "hold" {
		t.Fatalf("after the LOAD before CLEAR the cart is locked=%v by %q, want locked by hold", got, by)
	}
	raw, err := json.Marshal(protocol.BinClearRequest{NodeName: sd.StorageNode.Name, BinID: bin.ID})
	testutil.MustNoErr(t, err, "marshal clear")
	if res := doors.AskBinClear("", raw); res.Status != http.StatusOK {
		t.Fatalf("CLEAR: %d %s", res.Status, res.Sentence)
	}
	if got, by := locked(); got {
		t.Fatalf("after CLEAR the cart is still locked by %q, want unlocked: a cleared cart must not sit unsourced", by)
	}

	// THE LOADER SAVE CLEARS. LOAD again to hold the cart, then the toggle
	// goes off through the update door: everything the loader holds is
	// released (ClearHoldsForLoader), not just this cart.
	load()
	if got, by := locked(); !got || by != "hold" {
		t.Fatalf("after the second LOAD the cart is locked=%v by %q, want locked by hold", got, by)
	}
	if rec := postJSON(t, h.apiUpdateLoader, "/api/loader/update", fullRow(false)); rec.Code != http.StatusOK {
		t.Fatalf("hold off: %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := locked(); got {
		t.Fatal("after the hold went off the cart is still locked, want cleared")
	}
	announced("the hold went off", 2)
}
