//go:build docker

package scenarios

import (
	coreorders "shingocore/store/orders"
	edgeengine "shingoedge/engine"
	edgeorder "shingoedge/orders"
)

// coreCart is the one cart a Core order carries (its rows, Order.OnlyBin), nil
// when it carries none or several: these scenarios ask it of single-cart
// orders.
func coreCart(o *coreorders.Order) *int64 {
	b, err := o.OnlyBin()
	if err != nil {
		return nil
	}
	return b
}

// drawnAt is the bin the station's tile draws at nodeID, which the page names in
// a press there: the bin Core's feed shows standing there, else, at a line, the
// seat's. None of it is the zero SeenBin, which the station refuses.
func drawnAt(e *edgeengine.Engine, nodeID int64) edgeorder.SeenBin {
	if node, err := e.ProcessService().GetNode(nodeID); err == nil {
		if row, ok := e.LocalNodeBins().Rows[node.CoreNodeName]; ok && row.Occupied {
			return edgeorder.SeenBin{ID: row.BinID, Epoch: row.Epoch}
		}
	}
	if rt, err := e.ProcessService().EnsureNodeRuntime(nodeID); err == nil && rt.ActiveBinID != nil {
		return edgeorder.SeenBin{ID: *rt.ActiveBinID, Epoch: rt.ActiveBinEpoch}
	}
	return edgeorder.SeenBin{}
}

// drawnHeldAt is the bin the containment page draws on a hold spot, which it names
// in a VERIFY GOOD: the bin, its load and its hold.
func drawnHeldAt(e *edgeengine.Engine, bin int64) edgeorder.SeenBin {
	seen := edgeorder.SeenBin{ID: bin}
	if at, held := e.LocalContainment(); held {
		for _, d := range at.Destinations {
			for _, b := range d.Bins {
				if b.BinID == bin {
					seen.Epoch, seen.HoldAt = b.Epoch, b.HoldAt
				}
			}
		}
	}
	return seen
}
