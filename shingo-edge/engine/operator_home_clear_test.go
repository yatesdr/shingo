package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// homeClearCore is a Core that answers the home clear with status and body,
// and counts the requests and every other call (there must be none).
func homeClearCore(t *testing.T, status int, body protocol.ClearHomeResponse) (*httptest.Server, *atomic.Int64, *atomic.Int64, *protocol.ClearHomeRequest) {
	t.Helper()
	var clears, others atomic.Int64
	got := &protocol.ClearHomeRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/telemetry/clear-home" {
			others.Add(1)
			http.NotFound(w, r)
			return
		}
		clears.Add(1)
		if err := json.NewDecoder(r.Body).Decode(got); err != nil {
			t.Errorf("decode the clear request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode the answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &clears, &others, got
}

// seedHome is a process with one position, the home.
func seedHome(t *testing.T, db *store.DB, proc, coreNode string) int64 {
	t.Helper()
	procID, err := db.CreateProcess(proc, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: coreNode, Code: coreNode, Name: coreNode, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create process node")
	return nodeID
}

// TestClearLoaderHome_OneRequestRecordsTheZeroAndCreatesNothing: the Edge
// sends Core one request naming the home and its station, records the zero
// Core answers with (count 0 under the carrier's new stamp, known-empty), and
// creates no order and writes no runtime order pointer: Core authored the
// orders. Every arm records the zero and says what Core is doing in one
// sentence; an arm this Edge does not know is told the opening alone.
// The one-live-clear fence is HomeClearRefused and a node Core cannot clear
// is HomeClearInvalid, each carrying Core's sentence, with nothing recorded.
func TestClearLoaderHome_OneRequestRecordsTheZeroAndCreatesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		status  int
		body    protocol.ClearHomeResponse
		said    string
		refused string // a HomeClearRefused sentence
		invalid string // a HomeClearInvalid sentence
		zeroed  bool
	}{
		{"spot", http.StatusOK, protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmSpot,
			ParentUUID: "core-clear-x", BinID: 41, DeltaEpoch: 7}, homeClearSpot, "", "", true},
		{"demand", http.StatusOK, protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmDemand,
			ParentUUID: "core-clear-y", BinID: 41, DeltaEpoch: 7}, homeClearDemand, "", "", true},
		{"trade", http.StatusOK, protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmTrade,
			ParentUUID: "core-clear-z", BinID: 41, DeltaEpoch: 7}, "Full recorded · two robots trade the empty and the partial", "", "", true},
		{"an arm this Edge does not know", http.StatusOK, protocol.ClearHomeResponse{Status: "ok", Arm: "later",
			ParentUUID: "core-clear-w", BinID: 41, DeltaEpoch: 7}, "Full recorded", "", "", true},
		{"fence", http.StatusConflict, protocol.ClearHomeResponse{Status: "error",
			Error: "CLH-HOME is already being cleared"}, "", "CLH-HOME is already being cleared", "", false},
		{"not a home", http.StatusBadRequest, protocol.ClearHomeResponse{Status: "error",
			Error: "CLH-HOME is a buffer position, not a home"}, "", "", "CLH-HOME is a buffer position, not a home", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			nodeID := seedHome(t, db, "CLH-PROC", "CLH-HOME")
			binID := int64(41)
			_, err := db.EnsureProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "runtime")
			testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &binID, 3, 12), "the home's full carrier")
			srv, clears, others, req := homeClearCore(t, c.status, c.body)
			eng := testEngine(t, db)
			bridgeCore(t, eng, srv.URL)

			said, err := eng.ClearLoaderHome(nodeID)
			var refused *HomeClearRefused
			var invalid *HomeClearInvalid
			switch {
			case c.refused != "":
				if !errors.As(err, &refused) || refused.Sentence != c.refused {
					t.Fatalf("ClearLoaderHome = %v, want HomeClearRefused %q", err, c.refused)
				}
			case c.invalid != "":
				if !errors.As(err, &invalid) || invalid.Sentence != c.invalid {
					t.Fatalf("ClearLoaderHome = %v, want HomeClearInvalid %q", err, c.invalid)
				}
			case err != nil:
				t.Fatalf("ClearLoaderHome: %v", err)
			case said != c.said:
				t.Errorf("the board is told %q, want %q", said, c.said)
			}
			if clears.Load() != 1 || others.Load() != 0 || req.HomeNode != "CLH-HOME" {
				t.Errorf("Core saw %d clears, %d other calls, request %+v; want one clear naming CLH-HOME and the station",
					clears.Load(), others.Load(), *req)
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read runtime")
			if c.zeroed && (rt.RemainingUOPCached != 0 || rt.ActiveBinEpoch != 7 || !rt.LinesidePayloadKnown ||
				rt.LinesidePayloadCode != "" || rt.LinesideSource != "operator") {
				t.Errorf("the zero was not recorded: uop=%d epoch=%d known=%v code=%q said by %q", rt.RemainingUOPCached, rt.ActiveBinEpoch,
					rt.LinesidePayloadKnown, rt.LinesidePayloadCode, rt.LinesideSource)
			}
			if !c.zeroed && (rt.RemainingUOPCached != 12 || rt.ActiveBinEpoch != 3) {
				t.Errorf("a refusal before the zero changed the home: uop=%d epoch=%d", rt.RemainingUOPCached, rt.ActiveBinEpoch)
			}
			if rt.ActiveOrderID != nil || rt.StagedOrderID != nil {
				t.Errorf("runtime order pointers written: active=%v staged=%v", rt.ActiveOrderID, rt.StagedOrderID)
			}
			orders, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "orders")
			if len(orders) != 0 {
				t.Errorf("the Edge created %d order(s); Core authors the clear's", len(orders))
			}
		})
	}
}

// TestClearLoaderHome_ARefusalRedrawsTheHomeFromCoresRow: a refused home clear
// carries Core's row for the home, and the bins copy holds it by the time the
// refusal's sentence returns.
func TestClearLoaderHome_ARefusalRedrawsTheHomeFromCoresRow(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID := seedHome(t, db, "CLR-PROC", "CLR-HOME")
	cores := protocol.NodeBinsRow{Node: "CLR-HOME", State: protocol.BinsStateOccupied, Occupied: true, BinID: 52, Epoch: 4}
	srv, _, _, _ := homeClearCore(t, http.StatusConflict, protocol.ClearHomeResponse{Status: "error",
		Error: "CLR-HOME is already being cleared", Rows: []protocol.NodeBinsRow{cores}})
	eng := testEngine(t, db)
	bridgeCore(t, eng, srv.URL)
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(protocol.NodeBinsSnapshot{Digest: "d-home",
		Rows: []protocol.NodeBinsRow{{Node: "CLR-HOME", State: protocol.BinsStateOccupied, Occupied: true, BinID: 41, Epoch: 3}}}), "hold the copy")

	_, err := eng.ClearLoaderHome(nodeID)
	var refused *HomeClearRefused
	if !errors.As(err, &refused) {
		t.Fatalf("ClearLoaderHome = %v, want the refusal", err)
	}
	if got := eng.LocalNodeBins().Rows["CLR-HOME"]; got.BinID != 52 || got.Epoch != 4 {
		t.Errorf("the home's row = %+v, want Core's (bin 52, epoch 4)", got)
	}
}
