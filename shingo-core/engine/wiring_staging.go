// wiring_staging.go — Staging helpers for bin arrival.
//
// resolveNodeStaging decides whether a destination node receives bins
// as "staged" (lineside) or "available" (storage under a LANE).

package engine

import (
	"shingocore/service"
	"shingocore/store/nodes"
)

// resolveNodeStaging determines if a destination node should receive bins
// as "staged" (lineside nodes) or "available" (storage slots under LANEs).
// Staging does not expire: a staged bin was delivered for the node it stands
// on and is not sourceable, so a line's plant-wide pull cannot take a staged
// spare. No arrival stamps an expiry, whatever staging.ttl says; a staged bin
// is released by the next claim on it or by a person.
// PIN: TestStaging_ABinDeliveredToALinesideNodeNeverExpires
func (e *Engine) resolveNodeStaging(destNode *nodes.Node) (staged bool) {
	return !e.isStorageSlot(destNode.ID)
}

// isStorageSlot is service.IsStorageSlot by node id — the one storage rule,
// shared with the hand Move so the two cannot drift. Its callers are
// resolveNodeStaging (arrival staging, this file) and recovery_service.
func (e *Engine) isStorageSlot(nodeID int64) bool {
	node, err := e.db.GetNode(nodeID)
	if err != nil {
		return false
	}
	return service.IsStorageSlot(e.db, node)
}
