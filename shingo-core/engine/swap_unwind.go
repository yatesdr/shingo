package engine

import (
	"time"
)

// swapPeerPace is how long a dead swap leg's partner waits for the next asking when
// Core's database did not answer the last.
const swapPeerPace = time.Second

// unwindSwapPeer asks the death rule of a leg that has ended
// (dispatch.Dispatcher.HandleSwapPeerTerminal, which answers at once for an order of
// no pair), and asks again, from the after-queue, until it is answered: the partner's
// robot is on its way, and no sweep asks for it. A stopped engine asks no more
// (afterQueue.run). PIN: TestSwapDeathRule_AnUnreadPartnerIsAskedForUntilItReads
func (e *Engine) unwindSwapPeer(deadID int64, kind string) {
	if e.dispatcher == nil {
		return
	}
	err := e.dispatcher.HandleSwapPeerTerminal(deadID, kind)
	if err == nil {
		return
	}
	e.logFn("engine: order %d ended %s and its swap partner is not settled: %v (asked again in %s)", deadID, kind, err, swapPeerPace)
	e.loops.spawn(func() {
		pace := time.NewTimer(swapPeerPace)
		defer pace.Stop()
		select {
		case <-e.stopChan:
		case <-pace.C:
			e.after.later(func() { e.unwindSwapPeer(deadID, kind) })
		}
	})
}
