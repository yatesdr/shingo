package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// A BIN LEFT ON OUTBOUND STAGING. A cancelled single-robot changeover can leave
// the line's bin parked on outbound staging, set down short of its last drop.
// Core takes such a bin home (its set-down return), so a single-robot request
// neither asks about outbound staging nor moves what stands there: the swap is
// built as at any line.

const ksOut = "KS-OUT"

// countingNodeBinsStub is ksNodeBinsStub that records every node-bins call,
// and holds the same answer as eng's bins table for every place in its store
// (the REQUEST reads the table, site 11 of the reads).
func countingNodeBinsStub(t *testing.T, eng *Engine, rows map[string]protocol.NodeBinInfo) (*httptest.Server, func() [][]string) {
	t.Helper()
	holdPlaces(t, eng, func(n string) (protocol.NodeBinInfo, bool) { return rows[n], true })
	var mu sync.Mutex
	var calls [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := []protocol.NodeBinInfo{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			names := strings.Split(r.URL.Query().Get("nodes"), ",")
			mu.Lock()
			calls = append(calls, names)
			mu.Unlock()
			for _, n := range names {
				if n == "" {
					continue
				}
				row := rows[n]
				row.NodeName = n
				out = append(out, row)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][]string(nil), calls...)
	}
}

// movesOff is every live plain move off a node on the line.
func movesOff(t *testing.T, eng *Engine, nodeID int64, from string) []domain.Order {
	t.Helper()
	rows, err := eng.db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	var out []domain.Order
	for _, o := range rows {
		if o.OrderType == orders.TypeMove && o.SourceNode == from {
			out = append(out, o)
		}
	}
	return out
}

func requestFor(eng *Engine, role protocol.ClaimRole, nodeID int64) error {
	if role == protocol.ClaimRoleProduce {
		_, err := eng.RequestProduceSwap(nodeID, 0)
		return err
	}
	_, err := eng.RequestNodeMaterial(nodeID, 1)
	return err
}

// TestSingleRobotRequest_LeavesOutboundStagingToCore: with a bin standing on
// outbound staging, each request builds its swap as at any line and makes no
// move off outbound staging, and reads Core for nothing.
func TestSingleRobotRequest_LeavesOutboundStagingToCore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		role     protocol.ClaimRole
		line     protocol.NodeBinInfo
		wantLegs int
	}{
		{"consume", protocol.ClaimRoleConsume, protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, 1},
		{"produce", protocol.ClaimRoleProduce, protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, 1},
		{"consume, line empty", protocol.ClaimRoleConsume, protocol.NodeBinInfo{}, 0},
		{"produce, line empty", protocol.ClaimRoleProduce, protocol.NodeBinInfo{}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID, _ := seedCell(t, c.role, protocol.SwapModeSingleRobot, false, nil)
			srv, calls := countingNodeBinsStub(t, eng, map[string]protocol.NodeBinInfo{
				ksLine: c.line, ksOut: {Occupied: true, PayloadCode: "PART-PARKED"}})
			bridgeCore(t, eng, srv.URL)

			testutil.MustNoErr(t, requestFor(eng, c.role, nodeID), "request")

			if moves := movesOff(t, eng, nodeID, ksOut); len(moves) != 0 {
				t.Errorf("the request moved %v: the Edge makes no move for a bin left on staging, Core takes it home",
					moveNames(moves))
			}
			if legs, _ := liveLineRows(t, eng, nodeID); len(legs) != c.wantLegs {
				t.Errorf("swap legs = %d, want %d", len(legs), c.wantLegs)
			}
			if got := calls(); len(got) != 0 {
				t.Errorf("node-bins calls = %v, want none: the request reads the bins table", got)
			}
		})
	}
}
