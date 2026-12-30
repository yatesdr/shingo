// The four buttons that send an order for a bin (QUALITY HOLD, VERIFY GOOD, a
// recall, SEND BACK), read by Core an hour after they were pressed. Real: the
// Edge engine against SQLite, Core's engine against Postgres on the fleet
// simulator (the produce press cell). By hand: the hour (each order's message is
// dated back by one), what happened to the bin in it, and the station's copy of
// what stands in containment.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol"
	corebins "shingocore/store/bins"
	"shingoedge/domain"
	edgemessaging "shingoedge/messaging"
	edgeorder "shingoedge/orders"
	"shingoedge/store/processes"
)

// anHourAgo dates an order's message as one made an hour before Core reads it.
func anHourAgo(raw []byte) []byte {
	var env protocol.Envelope
	if json.Unmarshal(raw, &env) != nil || (env.Type != protocol.TypeOrderRequest && env.Type != protocol.TypeComplexOrderRequest) {
		return raw
	}
	env.Timestamp = env.Timestamp.Add(-time.Hour)
	if !env.ExpiresAt.IsZero() {
		env.ExpiresAt = env.ExpiresAt.Add(-time.Hour)
	}
	out, err := json.Marshal(env)
	if err != nil {
		return raw
	}
	return out
}

// TestScenario_AQualityButtonCoreReadsAnHourLate: a bin loaded or cleared in the
// hour gets no robot and keeps its hold as it was, and the tile the button was
// pressed on says Core's refusal. Pressed again on what the station now shows,
// and read an hour late too, the bin gets its robot and the tile says nothing.
// cost: 4 leaves, each its own Core, Edge and databases: the station names what it
// saw and Core judges it, for each button's own route.
func TestScenario_AQualityButtonCoreReadsAnHourLate(t *testing.T) {
	t.Parallel()
	const fg, hold = ksrDest + "-2", ksrDest + "-3"
	spot := func(c *ksrCell, name string) int64 {
		n, err := c.core.eng.DB().GetNodeByName(name)
		mustNil(c.t, err, name)
		return n.ID
	}
	// onStation puts a node of Core's on the station, as a tile of its own.
	onStation := func(c *ksrCell, name string) {
		_, err := c.edge.DB.CreateProcessNode(processes.NodeInput{ProcessID: c.processID, CoreNodeName: name, Code: name, Name: name, Sequence: 9, Enabled: true})
		mustNil(c.t, err, name+" on the station")
	}
	for _, b := range []struct {
		button, at string // the tile it is pressed on
		held       bool   // the bin's hold before the press, and after a refusal
		seed       func(c *ksrCell, bin *corebins.Bin) *corebins.Bin
		press      func(c *ksrCell, bin int64) error
	}{
		{domain.ButtonQualityHold, ksrLine, false, func(_ *ksrCell, bin *corebins.Bin) *corebins.Bin { return bin }, func(c *ksrCell, _ int64) error {
			_, err := c.edge.Engine.SendBinToQualityHold(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), "SYN-OPERATOR")
			return err
		}},
		{domain.ButtonVerifyGood, hold, true, func(c *ksrCell, bin *corebins.Bin) *corebins.Bin {
			onStation(c, hold)
			c.moveByHand(bin, spot(c, hold), "the bin stands in containment")
			mustNil(c.t, c.core.eng.DB().SetBinQualityHold(bin.ID, true, "SYN-OPERATOR"), "held")
			return bin
		}, func(c *ksrCell, bin int64) error {
			_, err := c.edge.Engine.ReleaseFromContainment(hold, drawnHeldAt(c.edge.Engine, bin), "SYN-OPERATOR")
			return err
		}},
		{domain.ButtonRecall, fg, false, func(c *ksrCell, bin *corebins.Bin) *corebins.Bin {
			onStation(c, fg)
			c.moveByHand(bin, spot(c, fg), "the bin stands at the outbound")
			return bin
		}, func(c *ksrCell, _ int64) error {
			n, refused, err := c.edge.Engine.RecallContainedPayload(ksrPartA, "SYN-OPERATOR")
			if n != 1 || len(refused) != 0 {
				c.t.Errorf("the recall sent %d, and not %q", n, refused)
			}
			return err
		}},
		{domain.ButtonSendBack, ksrLine, false, func(c *ksrCell, bin *corebins.Bin) *corebins.Bin {
			onStation(c, ksrDeck)
			db := c.core.eng.DB()
			_, err := db.Exec(`UPDATE payloads SET tote_layers = 5, uop_per_tote = 8 WHERE code = $1`, ksrPartA)
			mustNil(c.t, err, "the part's totes")
			_, err = db.Exec(`UPDATE bin_types SET totes_per_layer = 8 WHERE id = $1`, c.typeA.ID)
			mustNil(c.t, err, "a layer's totes")
			var id int64
			mustNil(c.t, db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, status, totes_on_cart)
				VALUES ($1, 'KSR-SB-CART', $2, 'available', 24) RETURNING id`, c.typeA.ID, spot(c, ksrDeck)).Scan(&id), "a cart 3 high outside")
			cart, err := db.GetBin(id)
			mustNil(c.t, err, "the cart")
			return cart
		}, func(c *ksrCell, _ int64) error {
			row := c.edge.Engine.LocalNodeBins().Rows[ksrDeck] // the cart its line draws outside
			_, err := c.edge.Engine.SendBack(c.nodeID, edgeorder.SeenBin{ID: row.BinID, Epoch: row.Epoch})
			return err
		}},
	} {
		t.Run(b.button, func(t *testing.T) {
			t.Parallel()
			c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleProduce, mode: protocol.SwapModeTwoRobotPressIndex, plain: true, mirror: true})
			db := c.core.eng.DB()
			_, err := c.edge.DB.Exec(`UPDATE style_node_claims SET containment_destination = ?, outbound_destination = ? WHERE core_node_name = ?`, hold, fg, ksrLine)
			mustNil(t, err, "the claim's containment and outbound")
			bin, err := db.GetBin(c.lineBin())
			mustNil(t, err, "the line's bin")
			bin = b.seed(c, bin)
			mustNil(t, edgemessaging.NewPlantClaimsPublisher(c.edge.DB, "edge.test", 0).PublishChanged(c.processID), "publish the claims")
			// sees is the station shown what Core has: its bins, and containment.
			sees := func() {
				c.bus.PushBins()
				dests, err := db.ListContainmentDestinations()
				mustNil(t, err, "containment")
				snap := protocol.ContainmentSnapshot{Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{}, Destinations: dests}
				snap.Digest, err = protocol.ContainmentDigest(snap)
				mustNil(t, err, "digest")
				mustNil(t, c.edge.Engine.ApplyContainmentSnapshot(snap), "the station's copy of containment")
				c.edge.Engine.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds(), Acts: []string{protocol.AskBinLoad},
					Feeds: map[string]string{protocol.FeedContainment: snap.Digest}})
				c.settle()
			}
			says := func() string {
				if p := c.edge.Engine.LocalNodeBins().Presses[b.at]; p != nil {
					return p.Text
				}
				return ""
			}
			robotComes := func() bool {
				now, err := db.GetBin(bin.ID)
				mustNil(t, err, "the bin")
				return now.ClaimedBy != nil
			}
			sees()

			c.bus.RewriteEdgeToCore(anHourAgo)
			mustNil(t, b.press(c, bin.ID), b.button)
			_, err = db.Exec(`UPDATE bins SET delta_epoch = delta_epoch + 1 WHERE id = $1`, bin.ID)
			mustNil(t, err, "the bin is cleared and loaded again")
			c.tick()
			if got, want := says(), b.button+" refused: "+bin.ChangedSentence(); got != want {
				t.Errorf("the tile says %q, want %q", got, want)
			}
			if held, _, err := db.BinQualityHold(bin.ID); err != nil || held != b.held || robotComes() {
				t.Errorf("refused, the bin's hold is %t (%v) and a robot comes: %t; want %t and none", held, err, robotComes(), b.held)
			}

			sees()
			mustNil(t, b.press(c, bin.ID), b.button+" again")
			for i := 0; i < 5; i++ {
				c.tick()
			}
			if got := says(); got != "" || !robotComes() {
				t.Errorf("pressed again, a robot comes: %t, and the tile says %q", robotComes(), got)
			}
			if t.Failed() {
				c.dump("after " + b.button)
			}
		})
	}
}
