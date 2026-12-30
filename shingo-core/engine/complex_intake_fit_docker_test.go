//go:build docker

package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// TestComplexIntake_ASwapTheFloorHasGoesAtOnce: a group the plan names cannot
// answer, and the floor has done the step that names it: the market is dry and
// the bin stands on its kept spot, or the outbound group is full and the line
// holds no bin to take there. The robots are sent by the request itself, with no
// scan. A dry market with the spot bare waits, and its station is told once.
func TestComplexIntake_ASwapTheFloorHasGoesAtOnce(t *testing.T) {
	t.Parallel()
	table, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the fit's table")
	for _, tc := range []struct {
		name  string // the table's case
		group string // the node of its plan that is a group: IN dry, OUT full
		goes  bool
	}{
		{"single_robot, consume, steady, line full, spot right", "IN", true},
		{"sequential/second order, consume, steady, line full, spot right", "IN", true},
		{"index/robot 2 refills, consume, steady, line full, spot right, back right", "IN", true},
		{"single_robot, consume, steady, line empty, spot bare", "OUT", true},
		{"single_robot, consume, steady, line full, spot bare", "IN", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var c fitvectors.Case
			for _, row := range table {
				if row.Name == tc.name {
					c = row
				}
			}
			db := testDB(t)
			testdb.SetupStandardData(t, db)
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART", UOPCapacity: 100}), "the part")
			for _, name := range []string{"IN", "OUT", "OUT-STG", "SPOT", "LINE", "B"} {
				n := &nodes.Node{Name: name, Enabled: true}
				if name == tc.group {
					grp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
					testutil.MustNoErr(t, err, "the group's type")
					n.NodeTypeID, n.IsSynthetic = &grp.ID, true
				}
				testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
				if name == tc.group {
					slot := &nodes.Node{Name: name + "-1", ParentID: &n.ID, Enabled: true}
					testutil.MustNoErr(t, db.CreateNode(slot), "the group's one position")
					if name == "OUT" {
						testdb.CreateBinAtNode(t, db, "PART", slot.ID, "FULL")
					}
				}
				if (name == "LINE" && c.Floor.Line == "full") || (name == "SPOT" && c.Floor.Spot == "right") ||
					(name == "B" && c.Floor.Back == "right") || (name == "IN" && name != tc.group) {
					testdb.CreateBinAtNode(t, db, "PART", n.ID, "AT-"+name)
				}
			}
			d := newTestEngine(t, db, simulator.New()).Dispatcher()
			uuids := []string{"leg-0", "leg-1"}[:len(c.Sent)]
			for i, l := range c.Sent {
				req := &protocol.ComplexOrderRequest{OrderUUID: uuids[i], PayloadCode: l.Payload, Quantity: 1, ProcessNode: "LINE"}
				testutil.MustNoErr(t, json.Unmarshal(l.Steps, &req.Steps), "decode the plan")
				if len(uuids) == 2 {
					req.SiblingOrderUUID = uuids[1-i]
				}
				d.HandleComplexOrderRequest(testEnvelope(), req)
			}
			for _, u := range uuids {
				o := testdb.RequireOrder(t, db, u)
				switch {
				case tc.goes && o.Status != dispatch.StatusDispatched:
					t.Errorf("%s is %s (%s, %s), want its robot sent", u, o.Status, o.QueueReason, o.QueueCause)
				case !tc.goes && (o.Status != dispatch.StatusQueued || o.QueueCode != string(protocol.QueueWaitingForMaterial)):
					t.Errorf("%s is %s under %q, want it queued for material", u, o.Status, o.QueueCode)
				}
				if got := queueUpdates(t, db, u); !tc.goes && (len(got) != 1 || got[0] != o.QueueReason) {
					t.Errorf("%s: its station was told %q, want %q once", u, got, o.QueueReason)
				}
			}
		})
	}
}
