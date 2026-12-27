// What a press does to a bin's quality hold, when the station's second message
// is lost. Real: the Edge engine against SQLite, Core's engine against Postgres
// on the fleet simulator (the keep-staged recovery cell on a line that keeps no
// spare). By hand: the bin's walk to containment, and the station's copy of what
// stands there.
//
//go:build docker

package scenarios

import (
	"strings"
	"testing"

	"shingo/protocol"
	corebins "shingocore/store/bins"
	"shingoedge/store/processes"
)

// TestScenario_AQualityHoldRidesItsOrder: QUALITY HOLD at a line with a light
// curtain sets the bin's hold, and VERIFY GOOD at containment takes it off, by
// the order alone. Nothing else the station sends reaches Core: its asks are
// lost, and the robot comes either way.
// cost: 2 leaves, each its own Core, Edge and databases: the station's press
// writes the order that Core makes.
func TestScenario_AQualityHoldRidesItsOrder(t *testing.T) {
	t.Parallel()
	for _, press := range []struct {
		name string
		held bool // the bin's hold once Core has made the order
		do   func(c *ksrCell, bin *corebins.Bin) error
	}{
		{"QUALITY HOLD at a curtained line", true, func(c *ksrCell, _ *corebins.Bin) error {
			safe := true
			mustNil(c.t, c.edge.DB.SetProcessNodeCurtain(c.nodeID, true, "SYN-PLC", "SYN-CURTAIN", &safe), "the curtain")
			_, err := c.edge.Engine.SendBinToQualityHold(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), "SYN-OPERATOR")
			return err
		}},
		{"VERIFY GOOD at containment", false, func(c *ksrCell, bin *corebins.Bin) error {
			spot := ksrDest + "-2"
			away, err := c.core.eng.DB().GetNodeByName(spot)
			mustNil(c.t, err, "the containment spot")
			c.moveByHand(bin, away.ID, "the bin stands in containment")
			mustNil(c.t, c.core.eng.DB().SetBinQualityHold(bin.ID, true, "SYN-OPERATOR"), "held")
			_, err = c.edge.DB.CreateProcessNode(processes.NodeInput{ProcessID: c.processID, CoreNodeName: spot,
				Code: "KSRQ", Name: spot, Sequence: 9, Enabled: true})
			mustNil(c.t, err, "containment on the station")
			snap := protocol.ContainmentSnapshot{Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{},
				Destinations: []protocol.ContainmentDestination{{Node: ksrDest, Children: []string{ksrDest + "." + spot},
					Bins: []protocol.ContainmentBin{{Node: spot, BinID: bin.ID, PayloadCode: ksrPartA}}}}}
			snap.Digest, err = protocol.ContainmentDigest(snap)
			mustNil(c.t, err, "digest")
			mustNil(c.t, c.edge.Engine.ApplyContainmentSnapshot(snap), "the station's copy of containment")
			c.edge.Engine.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds(),
				Feeds: map[string]string{protocol.FeedContainment: snap.Digest}})
			_, err = c.edge.Engine.ReleaseFromContainment(spot, drawnHeldAt(c.edge.Engine, bin.ID), "SYN-OPERATOR")
			return err
		}},
	} {
		t.Run(press.name, func(t *testing.T) {
			t.Parallel()
			c := newRequestCell(t, false)
			_, err := c.edge.DB.Exec(`UPDATE style_node_claims SET containment_destination = ?, outbound_destination = ? WHERE core_node_name = ?`,
				ksrDest, ksrMktA, ksrLine)
			mustNil(t, err, "the claim's containment and outbound")
			db := c.core.eng.DB()
			bin, err := db.GetBin(c.lineBin())
			mustNil(t, err, "the line's bin")
			before := c.lastID()
			c.bus.RewriteEdgeToCore(func(raw []byte) []byte {
				if strings.Contains(string(raw), `"subject":"`+protocol.SubjectEdgeAsk+`"`) {
					return []byte("lost") // a header Core's reader cannot read: dropped
				}
				return raw
			})
			mustNil(t, press.do(c, bin), press.name)
			if made := c.newRows(before); len(made) != 1 {
				t.Fatalf("the press made %d orders, want 1", len(made))
			}
			for i := 0; i < 5; i++ {
				c.tick()
			}
			now, err := db.GetBin(bin.ID)
			mustNil(t, err, "the bin")
			if now.ClaimedBy == nil {
				t.Errorf("no robot comes for the bin, at %s", c.nodeName(now.NodeID))
			}
			if held, by, err := db.BinQualityHold(bin.ID); err != nil || held != press.held {
				t.Errorf("the bin's hold is %t (by %q, %v), want %t: its order was made without it", held, by, err, press.held)
			}
			if t.Failed() {
				c.dump("after " + press.name)
			}
		})
	}
}
