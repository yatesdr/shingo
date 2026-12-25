// A move pressed at the station that Core reads late, after a person has
// swapped the bin it was for. Real: the Edge engine against SQLite, Core's
// engine against Postgres on the fleet simulator (the keep-staged recovery cell
// on a line that keeps no spare). By hand: the swap of the bins at Core.
//
//go:build docker

package scenarios

import (
	"testing"

	corebins "shingocore/store/bins"
)

// TestScenario_ALateMoveLiftsTheBinItWasPressedForOrNone: the Material page's
// RELEASE, and QUALITY HOLD at a curtained line, name the bin on the line when
// they were pressed. Read in time, that bin gets the robot. Read after a person
// took it away and set another bin of the same part down, no robot comes for
// the other one: the RELEASE, a move, is refused, and the hold, a complex order,
// goes for its own bin where that now stands.
// cost: 4 leaves, each its own Core, Edge and databases: the Edge names the bin at the press and Core judges
// it after a move by hand in between.
func TestScenario_ALateMoveLiftsTheBinItWasPressedForOrNone(t *testing.T) {
	t.Parallel()
	for _, press := range []struct {
		name    string
		follows bool // the robot comes for the bin where it was moved to, held there
		do      func(c *ksrCell) error
	}{
		{"Material page RELEASE", false, func(c *ksrCell) error {
			bin, err := c.core.eng.DB().GetBin(c.lineBin())
			mustNil(c.t, err, "the line's bin")
			mustNil(c.t, c.edge.DB.SetProcessNodeRuntimeWithBinAndEpoch(c.nodeID, &c.claimA, &bin.ID, bin.DeltaEpoch, 40), "the seat's bin")
			_, err = c.edge.Engine.ReleaseNodeWithRemainingUOP(c.nodeID, 1, 12, "SYN-OPERATOR")
			return err
		}},
		{"QUALITY HOLD at a curtained line", true, func(c *ksrCell) error {
			safe := true
			mustNil(c.t, c.edge.DB.SetProcessNodeCurtain(c.nodeID, true, "SYN-PLC", "SYN-CURTAIN", &safe), "the curtain")
			_, err := c.edge.DB.Exec(`UPDATE style_node_claims SET containment_destination = ? WHERE core_node_name = ?`, ksrDest, ksrLine)
			mustNil(c.t, err, "the claim's containment")
			_, err = c.edge.Engine.SendBinToQualityHold(c.nodeID, "SYN-OPERATOR")
			return err
		}},
	} {
		for _, swapped := range []bool{false, true} {
			name := press.name + ", read in time"
			if swapped {
				name = press.name + ", the bin swapped by hand first"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				c := newRequestCell(t, false)
				db := c.core.eng.DB()
				before := c.lastID()
				mustNil(t, press.do(c), press.name)
				if got := len(c.newRows(before)); got != 1 {
					t.Fatalf("the press made %d orders, want 1", got)
				}

				bins, err := db.ListBins()
				mustNil(t, err, "bins")
				var onLine, other *corebins.Bin
				for _, b := range bins {
					switch {
					case b.ID == c.lineBin():
						onLine = b
					case other == nil && b.PayloadCode == ksrPartA:
						other = b
					}
				}
				if onLine == nil || other == nil || c.nodeName(onLine.NodeID) != ksrLine {
					t.Fatalf("fixture: line bin %+v, another bin of its part %+v", onLine, other)
				}
				if swapped {
					line := *onLine.NodeID
					away, err := db.GetNodeByName(ksrDest + "-2")
					mustNil(t, err, "a free slot")
					c.moveByHand(onLine, away.ID, "the line's bin taken away")
					c.moveByHand(other, line, "another set down")
				}
				for i := 0; i < 5; i++ {
					c.tick()
				}

				for _, b := range []struct {
					id   int64
					what string
					want bool
				}{
					{onLine.ID, "the bin the press was for", !swapped || press.follows},
					{other.ID, "the other bin of its part", false},
				} {
					now, err := db.GetBin(b.id)
					mustNil(t, err, b.what)
					if got := now.ClaimedBy != nil; got != b.want {
						t.Errorf("%s, at %s: a robot comes for it = %t, want %t", b.what, c.nodeName(now.NodeID), got, b.want)
					}
					held, by, err := db.BinQualityHold(b.id)
					mustNil(t, err, b.what+"'s hold")
					if want := press.follows && b.id == onLine.ID; held != want {
						t.Errorf("%s, at %s: on quality hold = %t (by %q), want %t", b.what, c.nodeName(now.NodeID), held, by, want)
					}
				}
				if t.Failed() {
					c.dump("after the press")
				}
			})
		}
	}
}
