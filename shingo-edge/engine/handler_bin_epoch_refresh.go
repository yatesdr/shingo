package engine

import (
	"log"

	"shingo/protocol"
)

// HandleBinEpochRefresh adopts the generation stamp Core names for the
// carrier bound at a node, and writes nothing else. Core sends it when it
// discards a count stamped with an ended generation (protocol.BinEpochRefresh),
// the one moment that knows the carrier, its current generation and that this
// station is behind; the Edge's next count then lands. The count stays the
// Edge's: Core's copy is behind by the counts it discarded, so writing it back
// would replace the good number with the bad. A refresh naming a carrier not
// bound here is ignored, and an older stamp never walks the node's back.
// PIN: TestBinEpochRefresh_AdvancesTheStampAndLeavesTheCountAlone, TestBinEpochRefresh_IgnoredWhenTheCarrierIsNotBoundHere,
// TestBinEpochRefresh_NeverWalksTheStampBackwards
func (e *Engine) HandleBinEpochRefresh(r protocol.BinEpochRefresh) {
	node, err := e.db.GetProcessNodeByCoreNodeName(r.CoreNodeName)
	if err != nil || node == nil {
		log.Printf("bin_epoch_refresh: process node %q not found: %v", r.CoreNodeName, err)
		return
	}
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		log.Printf("bin_epoch_refresh: runtime for node %s (id=%d) not found: %v", r.CoreNodeName, node.ID, err)
		return
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != r.BinID {
		// The refresh is about a carrier that is not here. Never rebind a slot
		// off this message: it carries no count, so binding would leave the new
		// carrier showing the departed one's number.
		log.Printf("bin_epoch_refresh: bin %d not active at node %s (active_bin_id=%v) — ignoring",
			r.BinID, r.CoreNodeName, rt.ActiveBinID)
		return
	}
	// Bin pointer passed back unchanged — the write names the carrier so the
	// store's monotonicity rule has something to compare against, and so a
	// refresh that lost a race to a newer stamp leaves the newer one alone.
	if err := e.db.SetProcessNodeActiveBinIDAndEpoch(node.ID, rt.ActiveBinID, r.Epoch); err != nil {
		log.Printf("bin_epoch_refresh: write epoch=%d for bin %d at node %s: %v",
			r.Epoch, r.BinID, r.CoreNodeName, err)
		return
	}
	log.Printf("bin_epoch_refresh: bin %d at node %s adopted epoch %d (was %d)",
		r.BinID, r.CoreNodeName, r.Epoch, rt.ActiveBinEpoch)
}
