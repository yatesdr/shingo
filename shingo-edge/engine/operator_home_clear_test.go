package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/uop"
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

			said, err := eng.ClearLoaderHome(nodeID, drawn(eng, nodeID))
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

	_, err := eng.ClearLoaderHome(nodeID, drawn(eng, nodeID))
	var refused *HomeClearRefused
	if !errors.As(err, &refused) {
		t.Fatalf("ClearLoaderHome = %v, want the refusal", err)
	}
	if got := eng.LocalNodeBins().Rows["CLR-HOME"]; got.BinID != 52 || got.Epoch != 4 {
		t.Errorf("the home's row = %+v, want Core's (bin 52, epoch 4)", got)
	}
}

// TestHomeClear_IsKeptUntilCoreAnswers: a home's clear pressed while Core is
// silent is a row of the log, naming the bin and the load the tile showed, and the
// tile says it waits; pressed again it is the same press. Core's answer does here what
// it does for a tap that waits, before a restart and after one: the seat takes the
// zero, and the tile shows a refusal. A seat that has moved on to a later load takes
// nothing.
func TestHomeClear_IsKeptUntilCoreAnswers(t *testing.T) {
	t.Parallel()
	zeroed := protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmSpot, BinID: 41, DeltaEpoch: 7}
	for _, c := range []struct {
		name     string
		status   int
		body     protocol.ClearHomeResponse
		sentence string
		later    bool // the home was loaded again before the answer came
		uop      int
		epoch    int64
	}{
		{name: "yes", status: http.StatusOK, body: zeroed, uop: 0, epoch: 7},
		{name: "yes, and loaded since", status: http.StatusOK, body: zeroed, later: true, uop: 20, epoch: 9},
		{name: "no", status: http.StatusConflict, body: protocol.ClearHomeResponse{Status: "error"}, sentence: "the bin changed",
			uop: 12, epoch: 3},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted %v", c.name, restart), func(t *testing.T) {
				t.Parallel()
				eng, home := homeAtASilentCore(t, true)

				_, err := eng.ClearLoaderHome(home, drawn(eng, home))
				s := onePressOut(t, eng)
				waits := domain.PressWaits("BRING PARTIAL HOME", s.env.Timestamp)
				var out *PressOut
				if !errors.Is(err, ErrAskPending) || !errors.As(err, &out) || err.Error() != waits || tileSays(eng, "HC-HOME") != waits {
					t.Fatalf("pressed = %v and the tile says %q, want %q in both", err, tileSays(eng, "HC-HOME"), waits)
				}
				if s.key != inLog || s.BinID != 41 || s.Epoch != 3 {
					t.Errorf("it is an %s naming bin %d load %d; want a row of the log, bin 41 load 3", s.key, s.BinID, s.Epoch)
				}
				if _, err := eng.ClearLoaderHome(home, drawn(eng, home)); !errors.As(err, &out) || err.Error() != waits || len(pressesOut(t, eng)) != 1 {
					t.Errorf("pressed again = %v with %d waiting, want it to be the first: %q", err, len(pressesOut(t, eng)), waits)
				}
				if c.later {
					bin := int64(41)
					testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(home, nil, &bin, 9, 20), "loaded again")
				}
				if restart {
					db := eng.db
					eng = testEngine(t, db)
					eng.SetInventoryDeltaSink(uop.New(db, "test.station", db, db))
					adoptActs(eng)
					if got := tileSays(eng, "HC-HOME"); got != waits {
						t.Errorf("after the restart the tile says %q, want %q", got, waits)
					}
				}

				answerPress(t, eng, s, c.status, c.body, c.sentence)

				rt, err := eng.db.GetProcessNodeRuntime(home)
				testutil.MustNoErr(t, err, "the seat")
				says := ""
				if c.sentence != "" {
					says = refusedSays(s, "BRING PARTIAL HOME", "41", c.sentence)
				}
				if got := tileSays(eng, "HC-HOME"); got != says || rt.RemainingUOPCached != c.uop || rt.ActiveBinEpoch != c.epoch || len(pressesOut(t, eng)) != 0 {
					t.Errorf("answered, the tile says %q, the seat holds %d of load %d and %d presses are out; want %q, %d, %d and none",
						got, rt.RemainingUOPCached, rt.ActiveBinEpoch, len(pressesOut(t, eng)), says, c.uop, c.epoch)
				}
			})
		}
	}
}

// homeAtASilentCore is a home whose tile shows bin 41 under its third load, 12
// parts on it, at a Core that takes presses from the log (or not) and answers none.
func homeAtASilentCore(t *testing.T, keeps bool) (*Engine, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng, home, bin := testEngine(t, db), seedHome(t, db, "HC-PROC", "HC-HOME"), int64(41)
	eng.SetInventoryDeltaSink(uop.New(db, "test.station", db, db))
	_, err := db.EnsureProcessNodeRuntime(home)
	testutil.MustNoErr(t, err, "the seat")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(home, nil, &bin, 3, 12), "the home's full")
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "HC-HOME", Occupied: true, BinID: bin, Epoch: 3})
	eng.setAskKinds(protocol.AskKinds())
	eng.asks.mu.Lock()
	eng.asks.waitClock = waitRunOut{clock.Real()}
	eng.asks.mu.Unlock()
	coreTakesPresses(eng, keeps)
	return eng, home
}

// TestHomeClear_AnOlderCoreGetsAQuestion: a Core that takes no press from the log is
// asked for AskTTL, as before, and the tile says nothing of it. Its refusal past the
// zero it made has the seat take the zero.
func TestHomeClear_AnOlderCoreGetsAQuestion(t *testing.T) {
	t.Parallel()
	eng, home := homeAtASilentCore(t, false)
	_, err := eng.ClearLoaderHome(home, drawn(eng, home))
	s := onePressOut(t, eng)
	var out *PressOut
	if !errors.Is(err, ErrAskPending) || errors.As(err, &out) || s.key != protocol.SubjectEdgeAsk ||
		s.env.ExpiresAt.Sub(s.env.Timestamp) != protocol.AskTTL || tileSays(eng, "HC-HOME") != "" {
		t.Errorf("asked = %v, under %s until %v, and the tile says %q; want a question", err, s.key, s.env.ExpiresAt, tileSays(eng, "HC-HOME"))
	}
	answerPress(t, eng, s, http.StatusInternalServerError, protocol.ClearHomeResponse{Status: "error", BinID: 41, DeltaEpoch: 7}, "the clear could not choose")
	rt, err := eng.db.GetProcessNodeRuntime(home)
	testutil.MustNoErr(t, err, "the seat")
	if rt.RemainingUOPCached != 0 || rt.ActiveBinEpoch != 7 {
		t.Errorf("after a refusal past the zero the seat holds %d of load %d, want 0 of load 7", rt.RemainingUOPCached, rt.ActiveBinEpoch)
	}
}
