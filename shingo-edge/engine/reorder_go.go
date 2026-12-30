package engine

import (
	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// restartAtRequest is a person's REQUEST restarting the keepers at its
// position (processes.RestartKeepers), in one statement: auto-reorder, and
// keep-staged where the claim keeps a spot. It ends a hold there and stamps
// the restart the idle rule's hour starts from. The sweep's own ask (the
// autoreorder trigger) restarts nothing: an automatic ask is no person's word.
// Called once the request has passed every refusal, so a refused REQUEST says
// nothing. A failed write is logged and does not fail the request: the swap is
// what was asked for, and the next REQUEST or the tile restarts them.
// PIN: TestKeepStagedKeeper_AutoReordersOwnAskRestartsNothing, TestGo_ARequestEndsEveryHoldButTheLines
func (e *Engine) restartAtRequest(node *processes.Node, claim *processes.NodeClaim, trigger string) {
	if trigger == protocol.EpisodeTriggerAutoreorder {
		return
	}
	keepers := []domain.Keeper{domain.KeeperAutoReorder}
	if spotNode(claim) != "" {
		keepers = append(keepers, domain.KeeperKeepStaged)
	}
	if err := processes.RestartKeepers(e.db.DB, node.ID, clock.Now(), keepers...); err != nil {
		e.logFn("keepers: node %s: the restart on REQUEST: %v", node.Name, err)
	}
}
