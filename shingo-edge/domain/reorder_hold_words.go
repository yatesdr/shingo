package domain

import (
	"fmt"

	"shingo/protocol"
)

// reorder_hold_words.go — a held position's chip on the station board.
//
// THREE CONTROLS SHARE ONE NAME on the Edge's screens: a claim's arm
// (AutoReorder, asking at its reorder point), the line's switch (the line's
// setting, Process.AutoReorderOff) and the station's button for that switch.
// The board names each in the repo's terms (docs/terminology.md): the arm by
// the reorder point it asks at, the switch as the line's ("LINE AUTO-REORDER:
// ON", operator-render.js). A held tile's chip is the arm's: its point and why
// it is not asking, in two or three words. The decider's sentence
// (KeeperHeld.Sentence) is the tile's panel.

// ReorderHoldCause is why an armed position's automatic ask is held, in the
// chip's words. An idle hold says which of its two writers it was, by its
// who: the idle rule, or Core giving up on an order that waited.
func ReorderHoldCause(hold KeeperHold, by string) string {
	switch hold {
	case HoldRetry:
		return "PAUSED"
	case HoldIdle:
		if by == KeeperByCore {
			return "CORE GAVE UP"
		}
		return "LINE IDLE"
	case HoldPerson:
		return "STOPPED"
	case HoldLineOff:
		return "SWITCHED OFF"
	case HoldCount:
		return "CHECK COUNT"
	}
	return "HELD"
}

// ReorderHoldChip is a held tile's chip, "REORDER AT 110: LINE IDLE": the
// level the claim asks at (DemandLevel, the sweep's) and the cause (by is the
// row's who: ReorderHoldCause). Empty when nothing holds, and for the line's
// switch on a board whose header carries it (switchOnBoard,
// Process.AutoReorderSwitchHMI): the header already reads off, and a tile's
// chip marks a position that differs from its line. Where the header carries
// no switch, the chip is the board's only word that the line is switched off.
// Above a part's ratio of 1 the level reads in UoP, the parts in brackets:
// "REORDER AT 50 UoP (400 parts): LINE IDLE".
func ReorderHoldChip(c *NodeClaim, hold KeeperHold, by string, switchOnBoard bool) string {
	if hold == HoldNone || (hold == HoldLineOff && switchOnBoard) {
		return ""
	}
	level := c.DemandLevel()
	if c.PiecesPerCycle > 1 {
		u, _ := protocol.SplitUOP(level, c.PiecesPerCycle)
		return fmt.Sprintf("REORDER AT %d UoP (%d parts): %s", u, level, ReorderHoldCause(hold, by))
	}
	return fmt.Sprintf("REORDER AT %d: %s", level, ReorderHoldCause(hold, by))
}

// KeepStagedWord is the keep-staged keeper's word for a line's tile: the
// sentence, and the hold behind it with its who (HoldNone when the sentence
// says why the keeper cannot keep its spot: a bin in the way, a leg still
// bringing one).
type KeepStagedWord struct {
	Note string
	Hold KeeperHold
	By   string
}

// KeepStagedChip is the keep-staged tile's chip: "KEEP-STAGED: STOPPED" and
// the cause's words for a hold (ReorderHoldCause), "SPOT BLOCKED" for a spot
// it cannot keep; empty for none, and for the line's switch on a board whose
// header carries it, as ReorderHoldChip.
func KeepStagedChip(w KeepStagedWord, switchOnBoard bool) string {
	switch {
	case w.Note == "", w.Hold == HoldLineOff && switchOnBoard:
		return ""
	case w.Hold == HoldNone:
		return "SPOT BLOCKED"
	}
	return "KEEP-STAGED: " + ReorderHoldCause(w.Hold, w.By)
}
