// catid_holds.go — a counted stroke no cart takes. A held tick's draw, an
// off-plan tick's share at a node whose part differs under the running style,
// and a consume stroke with no cart of its part at its position (logNoCart)
// charge no cart and no seat hold: the stroke's draw row (drawRow,
// stationlog) is its record, and its production record still ships, under
// the style attributeTick stamps. The hold ledger the strokes once went to
// (catid_holds) is gone (Edge migration v73).
//
// PIN: TestHold_HeldTickStillShipsUnderTodaysStyle

package engine

import (
	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// logNoCart writes a consume stroke with no cart of its part at the position
// on the seat as the stroke read it. Inside a count the stroke's draw row
// (drawRow, after the arm) is its record, so it only asks whether the seat is
// still as read (processes.SeatStillAsRead); in a word (the strokes after a
// lift, in the pickup's) it writes the draw row itself, outcome no cart, the
// strokes logged, and a failure fails the word. Reports whether the seat was
// still as read: false, the caller re-reads it. Caller holds countMu.
// PIN: TestNoCart_AStrokeOnASeatChangedSinceItsReadReReadsIt
func (e *Engine) logNoCart(node *processes.Node, qty int, seat processes.SeatAsRead) (bool, error) {
	if ct := e.countTx; ct != nil && ct.word == "" {
		return processes.SeatStillAsRead(e.countDB(), seat)
	}
	var still bool
	err := e.inWord("no cart", func() error {
		var err error
		if still, err = processes.SeatStillAsRead(e.countDB(), seat); err != nil || !still {
			return err
		}
		_, err = stationlog.AppendDraw(e.countDB(), stationlog.Draw{Seat: node.ID, Rule: protocol.CountRuleVersion,
			Out: protocol.StrokeOutcome{Kind: protocol.StrokeNoCart, Logged: qty}})
		return err
	})
	return still, err
}
