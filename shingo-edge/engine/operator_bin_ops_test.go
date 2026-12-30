package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// TestConfirmUnloaderU1OnClear_HappyPath verifies the helper finds the
// delivered U1 retrieve_full at the unloader and confirms it. This is the
// symmetric piece to the loader-side confirm — without it, the U1 sits at
// `delivered` after the operator's clear tap (the U1-completion handler that
// once reacted to it is removed; the CLEAR itself fires the U2).
func TestConfirmUnloaderU1OnClear_HappyPath(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	unloaderNodeID, _ := seedManualSwapClaim(t, db, "U1-CONF", "consume", "PART-CONF", "STORAGE-NODE")

	// U1 = retrieve order (NOT retrieve_empty) at the unloader for the payload.
	// Seed it at `delivered` — that's the precondition for confirm.
	orderID, err := db.CreateOrder("uuid-u1-conf", orders.TypeRetrieve,
		&unloaderNodeID, false, 1, "U1-CONF-MSWAP-NODE", "", "", protocol.Height{}, false, "PART-CONF", "", "")
	testutil.MustNoErr(t, err, "create U1 order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusDelivered)), "set U1 delivered")

	eng := testEngine(t, db)
	gotID, ok := eng.confirmDeliveredAt("U1-CONF-MSWAP-NODE", false)
	if !ok {
		t.Fatalf("confirmDeliveredAt(U1) returned ok=false; want true (delivered U1 should be found)")
	}
	if gotID != orderID {
		t.Errorf("returned orderID = %d, want %d", gotID, orderID)
	}
	after, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload U1 order")
	if after.Status != orders.StatusConfirmed {
		t.Errorf("U1 status = %q, want %q after clear-confirm", after.Status, orders.StatusConfirmed)
	}
}

// TestConfirmUnloaderU1OnClear_IgnoresL1 verifies the U1/L1 discriminator:
// an L1 retrieve_empty at the same node must NOT be picked up by the
// unloader-side confirm. The filter is `!RetrieveEmpty`.
func TestConfirmUnloaderU1OnClear_IgnoresL1(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	unloaderNodeID, _ := seedManualSwapClaim(t, db, "U1-IGN-L1", "consume", "PART-IGN", "STORAGE-NODE")

	// Seed an L1 (retrieve_empty=true) at delivered — the wrong shape; helper
	// must skip it.
	orderID, err := db.CreateOrder("uuid-l1-ign", orders.TypeRetrieve,
		&unloaderNodeID, true, 1, "U1-IGN-L1-MSWAP-NODE", "", "", protocol.Height{}, false, "PART-IGN", "", "")
	testutil.MustNoErr(t, err, "create L1 order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusDelivered)), "set L1 delivered")

	eng := testEngine(t, db)
	_, ok := eng.confirmDeliveredAt("U1-IGN-L1-MSWAP-NODE", false)
	if ok {
		t.Error("confirmDeliveredAt(U1) returned ok=true on an L1 (retrieve_empty=true); want false")
	}
	after, _ := db.GetOrder(orderID)
	if after.Status != orders.StatusDelivered {
		t.Errorf("L1 status = %q, want unchanged %q", after.Status, orders.StatusDelivered)
	}
}

// TestConfirmUnloaderU1OnClear_RequiresDelivered verifies the helper only
// confirms when the U1 is at `delivered` — not at any other status. Catches
// the rare ordering race where ClearBin is invoked before the fleet's
// delivery event has updated the order row.
func TestConfirmUnloaderU1OnClear_RequiresDelivered(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	unloaderNodeID, _ := seedManualSwapClaim(t, db, "U1-NDLV", "consume", "PART-NDLV", "STORAGE-NODE")

	orderID, err := db.CreateOrder("uuid-u1-ndlv", orders.TypeRetrieve,
		&unloaderNodeID, false, 1, "U1-NDLV-MSWAP-NODE", "", "", protocol.Height{}, false, "PART-NDLV", "", "")
	testutil.MustNoErr(t, err, "create U1 order")
	// Leave it at `in_transit` — pre-delivery.
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusInTransit)), "set U1 in_transit")

	eng := testEngine(t, db)
	_, ok := eng.confirmDeliveredAt("U1-NDLV-MSWAP-NODE", false)
	if ok {
		t.Error("confirmDeliveredAt(U1) returned ok=true on an in_transit U1; want false (only delivered confirms)")
	}
}

// fakeCoreBinServer stands in for Core's telemetry API in the ClearBin tests.
// It serves /api/telemetry/node-bins with one row per requested node, each
// carrying its node_name and the given occupancy and payload, and
// /api/telemetry/bin-clear with Core's answer for a window that holds a bin or
// its refusal for one that does not. Everything else gets {"status":"ok"}.
func fakeCoreBinServer(t *testing.T, occupied bool, payload string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/telemetry/node-bins" {
			var rows []map[string]any
			for _, node := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				bin := map[string]any{"node_name": node, "occupied": occupied}
				if occupied {
					bin["payload_code"] = payload
				}
				rows = append(rows, bin)
			}
			json.NewEncoder(w).Encode(rows)
			return
		}
		if r.URL.Path == "/api/telemetry/bin-clear" && !occupied {
			// Core refuses to clear a bin that has left the node
			// (TestWindowPressDoors_ACopyThatLandsAnHourLate).
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": "Core has bin 91 on a robot"})
			return
		}
		if r.URL.Path == "/api/telemetry/bin-clear" {
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": 77, "cleared_payload_code": payload})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestClearBin_ConfirmsTheFullItEmptied: an AMR-fed unloader (a delivered U1
// brought the full) is cleared by the operator, which is the U1's receipt. The
// U1's confirm goes through the live completion chain, which files no move:
// the bin's trip out is Core's, made with the CLEAR.
func TestClearBin_ConfirmsTheFullItEmptied(t *testing.T) {
	t.Parallel()
	srv := fakeCoreBinServer(t, true, "PART-CLR")

	db := testEngineDB(t)
	unloaderNodeID, _ := seedManualSwapClaim(t, db, "U2-VIA-CLR", "consume", "PART-CLR", "STORAGE-NODE")

	orderID, err := db.CreateOrder("uuid-u1-clr", orders.TypeRetrieve,
		&unloaderNodeID, false, 1, "U2-VIA-CLR-MSWAP-NODE", "", "", protocol.Height{}, false, "PART-CLR", "", "")
	testutil.MustNoErr(t, err, "create U1 order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusDelivered)), "set U1 delivered")

	eng := testEngine(t, db)
	// Bridged emitter and wired handlers, so ConfirmDelivery's terminal
	// transition fires EventOrderCompleted through the live completion chain.
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	bridgeCore(t, eng, srv.URL)
	holdProcessNodes(t, eng, true, "PART-CLR")
	eng.wireEventHandlers()

	testutil.MustNoErr(t, eng.ClearBin(unloaderNodeID, drawn(eng, unloaderNodeID), "", false, nil), "ClearBin")

	after, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload U1")
	if after.Status != orders.StatusConfirmed {
		t.Errorf("U1 status = %q, want %q (ClearBin should confirm the inbound U1)", after.Status, orders.StatusConfirmed)
	}

	if moves := scMovesFrom(t, db, "U2-VIA-CLR-MSWAP-NODE"); len(moves) != 0 {
		t.Errorf("moves the station filed = %d, want 0: the trip out is Core's", len(moves))
	}
}

// TestClearBin_NoEmptyOut_WhenWindowEmpty: Core refuses to clear a bin that has
// left the window, and the operator gets Core's sentence.
func TestClearBin_NoEmptyOut_WhenWindowEmpty(t *testing.T) {
	t.Parallel()
	srv := fakeCoreBinServer(t, false, "")

	db := testEngineDB(t)
	unloaderNodeID, _ := seedManualSwapClaim(t, db, "U2-EMPTY", "consume", "PART-X", "EMPTY-TOTES")

	eng := testEngine(t, db)
	bridgeCore(t, eng, srv.URL)
	holdProcessNodes(t, eng, false, "")

	if err := eng.ClearBin(unloaderNodeID, orders.SeenBin{ID: 91, Epoch: 1}, "", false, nil); err == nil || !strings.Contains(err.Error(), "Core has bin 91 on a robot") {
		t.Errorf("ClearBin on an empty window = %v, want Core's refusal", err)
	}
}
