package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// A SPARE'S RETURN NAMES THE BIN IT IS FOR.
//
// A changeover's start or cancel decided the return from a read that saw the bin
// standing on the spot, and the return is for that bin. It travels on the
// take-home as the bin's Core id, so a return still waiting when something
// else lifts the spare lifts nothing, instead of the refill that lands after
// it. The line's delivery from the spot names no bin.

// sentMoves is every move request in the outbox, by its source node.
func sentMoves(t *testing.T, db *store.DB) map[string][]protocol.OrderRequest {
	t.Helper()
	return sentRequests(t, db, protocol.OrderTypeMove)
}

// sentTakeHomes is every take-home request in the outbox, by its source node.
func sentTakeHomes(t *testing.T, db *store.DB) map[string][]protocol.OrderRequest {
	t.Helper()
	return sentRequests(t, db, protocol.OrderTypeTakeHome)
}

// sentRequests is every order request of type typ in the outbox, by its
// source node.
func sentRequests(t *testing.T, db *store.DB, typ protocol.OrderType) map[string][]protocol.OrderRequest {
	t.Helper()
	out := map[string][]protocol.OrderRequest{}
	for _, m := range findOutboxByType(t, db, protocol.TypeOrderRequest) {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "envelope")
		var req protocol.OrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "order request")
		if req.OrderType == typ {
			out[req.SourceNode] = append(out[req.SourceNode], req)
		}
	}
	return out
}

func TestKeepStagedReturn_NamesTheBinItWasFor(t *testing.T) {
	t.Parallel()

	t.Run("changeover start", func(t *testing.T) {
		t.Parallel()
		fx := seedKeepStagedChangeover(t,
			[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
			[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
			map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
				"SPOT": {Occupied: true, PayloadCode: "PART-OLD", BinID: 88}})
		startKSChangeover(t, fx)
		if got := sentTakeHomes(t, fx.db)["SPOT"]; len(got) != 1 || got[0].BinID != 88 || got[0].DeliveryNode != "" {
			t.Fatalf("take-homes off the spot = %+v, want one naming bin 88 and no destination", got)
		}
	})

	// The line's delivery from the spot is not a return: it names no bin.
	t.Run("a delivery from the spot names none", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
			map[string]protocol.NodeBinInfo{ksLine: {}, ksSpot: {Occupied: true, PayloadCode: ksPart, BinID: 99}})
		_, err := eng.RequestNodeMaterial(nodeID, 1)
		testutil.MustNoErr(t, err, "request")
		got := sentMoves(t, db)[ksSpot]
		if len(got) != 1 || got[0].DeliveryNode != ksLine || got[0].BinID != 0 {
			t.Fatalf("moves off the spot = %+v, want the one delivery to the line, naming no bin", got)
		}
	})
}
