package uop

import "shingo/protocol"

// TickEvent carries a tick the engine has already resolved to the tick verbs
// (Consumed, Produced, Fallthrough). The verbs write no row and send no bin
// delta: a stroke reaches Core as its draw row in the station log. The engine
// drains the piles (drainLinesideFirst writes them) and resolves the bin
// (binAtNode). A drain is consumption: the pile's level goes out on the next
// flush, with the window's drains in LinesideBucketLevel.Drained for Core's
// drain ledger.
type TickEvent struct {
	NodeID int64

	// CoreNodeName is the name Core keys a pile level by, from the process
	// node row the tick drives.
	CoreNodeName string

	// BinID and PayloadCode are the bin at the slot (engine binAtNode); BinID
	// 0 means no bin is bound. The pile drains go out either way.
	BinID       int64
	PayloadCode string

	// BinEpoch is the bin's load-lifecycle epoch; 0 when unknown.
	BinEpoch int64

	// Drains is the per-part qty engine.drainLinesideFirst took from the
	// node's active piles this tick. Each non-zero entry marks that pile's
	// level dirty with the drain.
	Drains map[string]int

	// BinRemainder is the portion of the tick delta that flows to the
	// bin counter after lineside drain.
	BinRemainder int
}

// markDrains marks each drained pile's level dirty with its drain.
func (m *Mutator) markDrains(ev TickEvent) {
	for part, qty := range ev.Drains {
		if qty > 0 {
			m.acc.markBucket(ev.NodeID, ev.CoreNodeName, part, protocol.LinesideBucketActive, qty)
		}
	}
}

// Consumed marks the tick's pile drains. Its caller is the engine's consume
// tick (emitConsumeTickDeltas). It returns nil.
func (m *Mutator) Consumed(ev TickEvent) error {
	m.markDrains(ev)
	return nil
}

// Produced records nothing: a produce node has no pile, and the parts the
// tick added reach Core as its draw row. Callers: the engine's produce tick
// (handleProduceTick) and a hold carried to the partner at a release flip
// (produce_hold.go). It returns nil.
func (m *Mutator) Produced(TickEvent) error {
	return nil
}

// Fallthrough is Consumed for a tick with no active-pull consume node visible
// (the engine's emitFallthroughDeltas): the same drains.
func (m *Mutator) Fallthrough(ev TickEvent) error {
	m.markDrains(ev)
	return nil
}
