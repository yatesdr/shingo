package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol"
	ordermgr "shingoedge/orders"
)

// operator_bin_ops_no_outbound_test.go — what the operator is told when a CLEAR
// at an unloader window cannot send the carrier anywhere.
//
// Two ways that happens. Core refuses the clear before doing it (a stage 1
// with no destination: "this station has nowhere to send the cart"), and the
// refusal has to reach the operator as a refusal with nothing done on the Edge.
// Or the clear commits and Core answers that the bin has no trip out, and why.
// Silent, that read as a successful CLEAR while the carrier sat in the window.

// TestClearBin_NoOutboundTellsTheOperator: an unloader with no outbound clears
// on Core and returns a TripError that says the bin WAS cleared, names the
// window and asks for somebody, so a retry is not the operator's next move.
func TestClearBin_NoOutboundTellsTheOperator(t *testing.T) {
	t.Parallel()
	eng, core, nodeID := sayingWindow(t, "NOB-W1", func(l *protocol.LoaderInfo) { l.OutboundDest = "" })

	err := eng.ClearBin(nodeID, drawn(eng, nodeID), "", false, nil)

	if core.clearCount() != 1 {
		t.Fatalf("clears Core took = %d, want 1 (the clear itself still happens)", core.clearCount())
	}
	var said *TripError
	if !errors.As(err, &said) || !said.Warn {
		t.Fatalf("ClearBin = %v, want a TripError that warns: the carrier did not leave", err)
	}
	want := "bin cleared, but NOB-W1 has nowhere to send its bins: it stays in the window until it is moved by hand"
	if said.Error() != want {
		t.Errorf("the operator reads %q, want %q", said.Error(), want)
	}
}

// TestClearBin_PulledDirectlyLeavesTheCartQuietly: a window whose finished carts
// the process pulls straight off it (LoaderInfo.PulledDirectly). The cart stays
// for the line: nowhere is where it is meant to go, so nothing is said.
func TestClearBin_PulledDirectlyLeavesTheCartQuietly(t *testing.T) {
	t.Parallel()
	eng, core, nodeID := sayingWindow(t, "PD-W1", func(l *protocol.LoaderInfo) {
		l.OutboundDest, l.PulledDirectly = "", true
	})
	if err := eng.ClearBin(nodeID, drawn(eng, nodeID), "", false, nil); err != nil {
		t.Errorf("ClearBin = %v, want nil: the cart staying is the setting, not a fault", err)
	}
	if core.clearCount() != 1 {
		t.Fatalf("clears Core took = %d, want 1", core.clearCount())
	}
	if moves := scMovesFrom(t, eng.db, "PD-W1"); len(moves) != 0 {
		t.Errorf("trips out of PD-W1 = %d, want 0: the line pulls the cart off the window", len(moves))
	}
}

// sayingWindow is an unloader's window holding a full, its loader set by set, at
// a Core that answers each tap with the trip out or why there is none (scCore).
func sayingWindow(t *testing.T, window string, set func(*protocol.LoaderInfo)) (*Engine, *scCore, int64) {
	t.Helper()
	eng := testEngine(t, testEngineDB(t))
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)
	info := sharedLoaderInfo(window, "consume", "operator", "PART-HL", 0, 0)
	info.InboundSource = ""
	set(&info)
	nodeID := coreUnloaderWindow(t, eng, window, info)
	core.set(window, true, "PART-HL")
	return eng, core, nodeID
}

// TestClearBin_CoreRefusalReachesTheOperator: a clear Core refuses (409, before
// clearing) comes back as ClearBin's error with Core's own sentence.
// Characterises the tree: this path already surfaced Core's
// refusal; the pin holds it while the stage-1 409 is added on Core.
func TestClearBin_CoreRefusalReachesTheOperator(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	const refusal = "this station has nowhere to send the cart"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/telemetry/bin-clear" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": refusal})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)
	info := sharedLoaderInfo("NOB-R1", "consume", "operator", "PART-HL", 0, 0)
	info.InboundSource = ""
	info.OutboundDest = "EMPTY-TOTES"
	nodeID := coreUnloaderWindow(t, eng, "NOB-R1", info)

	err := eng.ClearBin(nodeID, ordermgr.SeenBin{ID: 91, Epoch: 1}, "", false, nil)
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("ClearBin error = %v, want Core's refusal %q", err, refusal)
	}
	if moves := scMovesFrom(t, eng.db, "NOB-R1"); len(moves) != 0 {
		t.Errorf("U2s leaving NOB-R1 = %d, want 0 (Core refused the clear)", len(moves))
	}
}
