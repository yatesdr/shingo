package binresolver

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// A loader's group with a lane in it, asked for a cart of P1 with the spots a
// swap's return could land on (LiftFrom): the cart on such a spot is taken over
// an older one on a home or in the lane, and the bin FIFO would have taken is
// named; where no cart stands on such a spot, FIFO's answer stands.
func TestScanLoaderGroup_TakesTheCartWhereTheReturnLands(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const home, buffer, laneSlot = 20, 21, 100
	for _, c := range []struct {
		name                       string
		homeAge, bufferAge, inLane time.Duration // the age of the cart there; 0 for none
		lift                       []int64
		want, passed               int64 // node ids; passed 0 for none
	}{
		{name: "nothing asked: the oldest, in the lane", homeAge: 2 * time.Hour, bufferAge: time.Hour, inLane: 3 * time.Hour, want: laneSlot},
		{name: "over the older cart on the home", homeAge: 2 * time.Hour, bufferAge: time.Hour, lift: []int64{buffer}, want: buffer, passed: home},
		{name: "over the oldest cart, in the lane", homeAge: 2 * time.Hour, bufferAge: time.Hour, inLane: 3 * time.Hour, lift: []int64{buffer}, want: buffer, passed: laneSlot},
		{name: "FIFO's own cart stands there", homeAge: time.Hour, bufferAge: 2 * time.Hour, inLane: time.Hour, lift: []int64{buffer}, want: buffer},
		{name: "no cart stands there", homeAge: 2 * time.Hour, inLane: 3 * time.Hour, lift: []int64{buffer}, want: laneSlot},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeStore()
			group := ngrpNode(1, "grp")
			lane, slot := laneChild(10, "lane"), slotInLane(laneSlot, "lane-1")
			h, b := directChild(home, "home"), directChild(buffer, "buffer")
			h.LoaderHome, h.Pin = true, "P1"
			f.children[group.ID] = []*nodes.Node{h, b, lane}
			f.nodes[slot.ID] = slot
			stand := func(id int64, age time.Duration, n *nodes.Node) *bins.Bin {
				bin := availBin(id, "P1", now.Add(-age))
				bin.UOPCapacity = 10
				attachSlot(bin, n)
				return bin
			}
			if c.homeAge > 0 {
				f.bins[h.ID] = []*bins.Bin{stand(1000, c.homeAge, h)}
			}
			if c.bufferAge > 0 {
				f.bins[b.ID] = []*bins.Bin{stand(1001, c.bufferAge, b)}
			}
			if c.inLane > 0 {
				f.sourceInLane[lane.ID] = stand(1002, c.inLane, slot)
			}
			gr := &GroupResolver{DB: f, LiftFrom: c.lift}
			got, err := gr.ResolveRetrieve(group, "P1", reservations.Anyone, nil)
			testutil.MustNoErr(t, err, "resolve")
			if got.Node.ID != c.want {
				t.Errorf("takes the cart on %s, want node %d", got.Node.Name, c.want)
			}
			passed := int64(0)
			if got.PassedOver != nil {
				passed = *got.PassedOver.NodeID
			}
			if passed != c.passed {
				t.Errorf("passed over the cart on node %d, want %d", passed, c.passed)
			}
		})
	}
}
