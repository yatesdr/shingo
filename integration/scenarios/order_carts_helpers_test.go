//go:build docker

package scenarios

import (
	coreorders "shingocore/store/orders"
	edgeengine "shingoedge/engine"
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
// seat's. None of it is the zero BinSeen, which the station refuses.
func drawnAt(e *edgeengine.Engine, nodeID int64) edgeengine.BinSeen {
	if node, err := e.ProcessService().GetNode(nodeID); err == nil {
		if row, ok := e.LocalNodeBins().Rows[node.CoreNodeName]; ok && row.Occupied {
			return edgeengine.BinSeen{BinID: row.BinID, Epoch: row.Epoch}
		}
	}
	if rt, err := e.ProcessService().EnsureNodeRuntime(nodeID); err == nil && rt.ActiveBinID != nil {
		return edgeengine.BinSeen{BinID: *rt.ActiveBinID, Epoch: rt.ActiveBinEpoch}
	}
	return edgeengine.BinSeen{}
}
