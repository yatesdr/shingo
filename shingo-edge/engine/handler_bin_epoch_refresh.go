package engine

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/store/processes"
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
// TestBinEpochRefresh_NeverWalksTheStampBackwards, TestBinEpochRefresh_RebindsNothing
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
	e.adoptEpochRefresh(node, rt, r, adoptRefresh)
}

// adopter is who adopts a generation (adoptEpochRefresh): the prefix of its log
// lines and its name on a refused write (logRefusedCartWrite), so a person
// reading the Edge's log tells Core's refresh from the seat repair's compare.
type adopter struct{ log, writer string }

var (
	// adoptRefresh is Core's BinEpochRefresh (HandleBinEpochRefresh).
	adoptRefresh = adopter{log: "bin_epoch_refresh", writer: "epoch refresh"}
	// adoptCopy is the seat repair's compare against the bins copy
	// (adoptCopyEpochs).
	adoptCopy = adopter{log: "seat repair: bins copy", writer: "bins copy's generation"}
)

// adoptEpochRefresh is the refresh's write for the carrier rt read bound, and
// the seat repair compare's (adoptCopyEpochs), each logged as by names it: a
// stamp only, forward only, while r.BinID is still the carrier bound
// (store.DB.RefreshProcessNodeEpoch), so a carrier that left or was replaced
// since the read is not bound again. A write that does not land costs one
// read, to say whether the seat moved on or already held as new a stamp.
// PIN: TestSeatRepair_TheCompareAdoptionLogsItsOwnLine
func (e *Engine) adoptEpochRefresh(node *processes.Node, rt *processes.RuntimeState, r protocol.BinEpochRefresh, by adopter) {
	landed, err := e.db.RefreshProcessNodeEpoch(node.ID, r.BinID, r.Epoch)
	switch {
	case err != nil:
		log.Printf("%s: write epoch=%d for bin %d at node %s: %v",
			by.log, r.Epoch, r.BinID, r.CoreNodeName, err)
		return
	case !landed:
		now, rerr := e.db.GetProcessNodeRuntime(node.ID)
		if rerr == nil && now.ActiveBinID != nil && *now.ActiveBinID == r.BinID {
			log.Printf("%s: bin %d at node %s already at epoch %d, not older than %d — kept",
				by.log, r.BinID, r.CoreNodeName, now.ActiveBinEpoch, r.Epoch)
			return
		}
		seated := ""
		if rerr == nil {
			seated = processes.CarrierOf(now).String()
		}
		e.logRefusedCartWrite(by.writer, node.ID, r.CoreNodeName, fmt.Sprintf("bin %d", r.BinID), seated)
		return
	}
	log.Printf("%s: bin %d at node %s adopted epoch %d (was %d)",
		by.log, r.BinID, r.CoreNodeName, r.Epoch, rt.ActiveBinEpoch)
}
