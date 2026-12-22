package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/orders"
)

// withCascade gives the fixture the production order emitter, so a status
// change runs the completion cascade (and its kick) as it does in the plant.
func withCascade(fx *coFixture) {
	fx.eng.orderMgr = orders.NewManager(fx.db, &orderEmitter{bus: fx.eng.Events}, "test.station")
}

func seedLanding(t *testing.T, role protocol.ClaimRole, rows map[string]protocol.NodeBinInfo) *coFixture {
	t.Helper()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", role, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", role, protocol.SwapModeTwoRobot, true, false}},
		rows)
	withCascade(fx)
	return fx
}

func lineRows(role protocol.ClaimRole) map[string]protocol.NodeBinInfo {
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}
	if role == protocol.ClaimRoleProduce {
		line = protocol.NodeBinInfo{Occupied: true}
	}
	return map[string]protocol.NodeBinInfo{"L1": line, "SPOT": {}}
}
