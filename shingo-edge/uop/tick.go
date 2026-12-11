package uop

import "shingo/protocol"

// TickEvent carries a tick the engine has already resolved to the tick verbs
// (Consumed, Produced, Fallthrough), each of which names its own delta reason.
// The verbs write no row: the engine drains the piles (drainLinesideFirst
// writes them), resolves the bin (binAtNode), and holds a tick with no bin
// bound in pending_uop_delta for the next carrier of the part. A drain is
// consumption: the pile's level goes out on the next flush, with the window's
// drains in LinesideBucketLevel.Drained for Core's drain ledger.
type TickEvent struct {
	NodeID int64

	// CoreNodeName is the name Core keys a pile level by, from the process
	// node row the tick drives.
	CoreNodeName string

	// BinID and PayloadCode are the bin at the slot (engine binAtNode). BinID
	// 0 means no bin is bound: the bin delta is skipped and the pile drains
	// still go out, since the parts left the bench either way.
	BinID       int64
	PayloadCode string

	// BinEpoch is the bin's load-lifecycle epoch, stamped on the outgoing
	// BinUOPDelta; 0 when unknown.
	BinEpoch int64

	// Drains is the per-part qty engine.drainLinesideFirst took from the
	// node's active piles this tick. Each non-zero entry marks that pile's
	// level dirty with the drain.
	Drains map[string]int

	// BinRemainder is the portion of the tick delta that flows to the
	// bin counter after lineside drain. Emits one bin delta when > 0.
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

// Consumed marks the tick's pile drains and records BinRemainder against the
// bin as a negative consume_tick delta. Callers: the engine's consume tick
// (emitConsumeTickDeltas) and the ticks counted after a lift, drained from the
// piles at the pickup (handler_bin_picked_up.go). No bin (BinID 0): only the
// drains. It returns nil.
func (m *Mutator) Consumed(ev TickEvent) error {
	m.markDrains(ev)
	if ev.BinRemainder > 0 && ev.BinID > 0 {
		m.acc.recordBin(ev.BinID, ev.PayloadCode, -ev.BinRemainder, protocol.ReasonConsumeTick, ev.BinEpoch)
	}
	return nil
}

// Produced records BinRemainder, the parts the tick added, as a positive
// produce_tick delta. A produce node has no pile, so Drains is not read.
// Callers: the engine's produce tick (handleProduceTick) and a hold carried to
// the partner at a release flip (produce_hold.go). Nothing is recorded for
// BinID 0 or a remainder of 0. It returns nil.
func (m *Mutator) Produced(ev TickEvent) error {
	if ev.BinRemainder > 0 && ev.BinID > 0 {
		m.acc.recordBin(ev.BinID, ev.PayloadCode, ev.BinRemainder, protocol.ReasonProduceTick, ev.BinEpoch)
	}
	return nil
}

// Fallthrough is Consumed for a tick with no active-pull consume node visible
// (the engine's emitFallthroughDeltas): the same drains, and the bin delta
// tagged ab_fallthrough so Core can tell that condition from a consume tick.
func (m *Mutator) Fallthrough(ev TickEvent) error {
	m.markDrains(ev)
	if ev.BinRemainder > 0 && ev.BinID > 0 {
		m.acc.recordBin(ev.BinID, ev.PayloadCode, -ev.BinRemainder, protocol.ReasonABFallthrough, ev.BinEpoch)
	}
	return nil
}
