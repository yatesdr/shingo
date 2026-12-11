//go:build docker

package www

import (
	"net/http"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestBinMove_RefusesMovingABinToWhereItAlreadyIs pins that asking to move a
// bin to the node it is already sitting on is refused, and says so, at the
// operator's door as at the engineer's. The occupancy gate would catch most of
// it (the bin's node counts as occupied), but its message, "that spot is
// taken", sends someone to clear a node that needs no clearing: the specific
// check runs first so the specific message wins.
func TestBinMove_RefusesMovingABinToWhereItAlreadyIs(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-SAMENODE")

	resp, status := submitRetrieveSpecific(t, h, bin.Label, sd.StorageNode.Name)

	if status == http.StatusOK {
		t.Fatalf("moving a bin to its own node returned 200 — a robot would be dispatched to carry a bin nowhere. body=%+v", resp)
	}
	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want %d: nothing about the plant is in the way, the request itself is the problem", status, http.StatusBadRequest)
	}
	if !strings.Contains(resp.Error, bin.Label) || !strings.Contains(resp.Error, sd.StorageNode.Name) {
		t.Errorf("message %q should name the bin and the node so the operator can see what they asked for", resp.Error)
	}
	if strings.Contains(strings.ToLower(resp.Error), "occupied") {
		t.Errorf("message %q is the occupancy gate's — it tells someone to clear a node whose only occupant is the bin they were moving", resp.Error)
	}
}

// TestBinMove_RefusesSameNodeEvenInsideALane is the hole the incidental block
// leaves open.
//
// The occupancy gate defers on synthetic lane nodes — lane depth is the
// planners' business, so it reports "not blocked" and moves on. A bin sitting in
// a lane therefore passes the gate, and before this check the request went
// straight to the fleet with no guard at all. This is the case that made the
// explicit check necessary rather than merely tidier.
func TestBinMove_RefusesSameNodeEvenInsideALane(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	laneType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "get LANE node type")
	lane := &nodes.Node{Name: "SAMENODE-LANE", IsSynthetic: true, NodeTypeID: &laneType.ID, Enabled: true, ParentID: testdb.MarkedGroup(t, db, "SAMENODE-LANE-GRP")}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, lane.ID, "BIN-SAMENODE-LANE")

	resp, status := submitRetrieveSpecific(t, h, bin.Label, lane.Name)

	if status == http.StatusOK {
		t.Fatalf("same-node move inside a lane returned 200 — the occupancy gate defers on lanes, so nothing stopped this. body=%+v", resp)
	}
	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", status, http.StatusBadRequest)
	}
}
