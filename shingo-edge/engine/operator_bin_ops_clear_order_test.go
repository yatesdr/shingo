package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
)

// operator_bin_ops_clear_order_test.go: the empty-out (U2) is created after the
// manifest clear commits, and once. Everything the U2 needs from Core's bin
// record is captured into locals first; created before the bin-clear round
// trip, the U2 would name a carrier that still carries its payload on Core's
// side, and a mover reading the bin in that window would carry a labelled
// carrier to the empty-totes destination. The U2 still fires for a press-fed
// drain with no inbound U1 (it hangs off the CLEAR) and fires once, pinned in
// operator_bin_ops_test.go; it names no part (createUnloaderEmptyOut).

// clearOrderServer records, at the moment Core is asked to clear the bin,
// whether an empty-out move already exists at the node. That is the ordering
// assertion: a move present at clear time means the U2 was created first.
func clearOrderServer(t *testing.T, db *store.DB, nodeID int64, payload string) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	movesAtClearTime := -1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/telemetry/node-bins":
			json.NewEncoder(w).Encode([]map[string]any{{"occupied": true, "payload_code": payload}})
		case "/api/telemetry/bin-clear":
			mu.Lock()
			all, err := db.ListActiveOrdersByProcessNode(nodeID)
			if err != nil {
				t.Errorf("ListActiveOrdersByProcessNode during clear: %v", err)
			}
			n := 0
			for _, o := range all {
				if o.OrderType == orders.TypeMove {
					n++
				}
			}
			movesAtClearTime = n
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		default:
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return movesAtClearTime
	}
}

// TestClearBin_EmptyOutIsCreatedAfterTheClearCommits is the ordering pin.
func TestClearBin_EmptyOutIsCreatedAfterTheClearCommits(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "U2-ORDER", "consume", "ORD-PART", "EMPTY-TOTES")

	srv, movesAtClear := clearOrderServer(t, db, nodeID, "ORD-PART")
	eng := testEngine(t, db)
	bridgeCore(t, eng, srv.URL)

	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin")

	if got := movesAtClear(); got != 0 {
		t.Errorf("%d empty-out move(s) already existed when Core was asked to clear the bin; "+
			"want 0. A U2 minted before the clear commits names a carrier that still "+
			"carries its payload on Core's side, and a mover reading it in that window "+
			"delivers a LABELLED carrier into the empties destination", got)
	}
	// And it did still fire — the reorder must not turn the U2 off.
	if n, payload := countMovesTo(t, db, nodeID, "EMPTY-TOTES"); n != 1 {
		t.Errorf("empty-out moves after the clear = %d, want exactly 1", n)
	} else if payload != "" {
		t.Errorf("empty-out payload = %q, want \"\" — the U2 is a removal and names no part", payload)
	}
}

// TestClearBin_DoubleTapCreatesOneEmptyOut pins the guard the reorder made
// necessary. PushEmptyOut has carried this guard all along ("the order layer has
// no dedup for move orders"); ClearBin had none, and moving the create after a
// round trip to Core widened the window a second tap can land in.
func TestClearBin_DoubleTapCreatesOneEmptyOut(t *testing.T) {
	t.Parallel()
	srv := fakeCoreBinServer(t, true, "TAP-PART")

	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "U2-TAP", "consume", "TAP-PART", "EMPTY-TOTES")

	eng := testEngine(t, db)
	bridgeCore(t, eng, srv.URL)
	holdProcessNodes(t, eng, true, "TAP-PART")

	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin first tap")
	// The second tap must not mint a second move for one physical carrier — and
	// must NOT report an error either. The clear itself succeeded; telling the
	// operator their CLEAR failed would be a lie, and a retry would then find no
	// bin and create nothing at all. That is why this guard SKIPS where
	// PushEmptyOut's refuses.
	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin second tap")

	if n, _ := countMovesTo(t, db, nodeID, "EMPTY-TOTES"); n != 1 {
		t.Errorf("empty-out moves after two CLEAR taps = %d, want exactly 1. Two robots "+
			"would be sent for one carrier and the second would find nothing there", n)
	}
}
