package domain

import (
	"fmt"

	"shingo/protocol"
)

// reorder_hold_words.go — how a held keeper reads on the station board.
//
// THREE CONTROLS SHARE ONE NAME on the Edge's screens: a claim's arm
// (AutoReorder, asking at its reorder point), the line's switch (the line's
// setting, Process.AutoReorderOff) and the station's button for that switch.
// The button is the line's ("LINE AUTO-REORDER: ON", operator-render.js). A
// held tile says the position's: "Auto-reorder off" or "Auto-reorder paused",
// KeeperChip's one word after the keeper's name. Why is a line in the tile's
// panel (KeeperHeld.Sentence).

// KeeperChip is one word for how a held keeper stands: "paused" for a retry,
// which ends by itself, "off" for every other hold. Empty when nothing holds,
// and for the line's switch on a board whose header carries it (switchOnBoard,
// Process.AutoReorderSwitchHMI): the header already reads off, and a tile's
// word marks a position that differs from its line. Where the header carries
// no switch, the word is the board's only one that the line is switched off.
func KeeperChip(hold KeeperHold, switchOnBoard bool) string {
	switch {
	case hold == HoldNone, hold == HoldLineOff && switchOnBoard:
		return ""
	case hold == HoldRetry:
		return "paused"
	}
	return "off"
}

// ReorderPointNote is the level a claim asks at (DemandLevel, the sweep's), for
// the panel of a position whose ask is held: "Reorder point 110." Above a part's
// ratio of 1 it reads in UoP, the parts in brackets.
func ReorderPointNote(c *NodeClaim) string {
	level := c.DemandLevel()
	if c.PiecesPerCycle > 1 {
		u, _ := protocol.SplitUOP(level, c.PiecesPerCycle)
		return fmt.Sprintf("Reorder point %d UoP (%d parts).", u, level)
	}
	return fmt.Sprintf("Reorder point %d.", level)
}

// KeepStagedWord is the keep-staged keeper's word for a line's tile: the
// reason, and the hold behind it with its who (HoldNone when the reason says
// what the keeper waits for: a bin in the way, a leg still bringing one).
type KeepStagedWord struct {
	Note string
	Hold KeeperHold
	By   string
}

// KeepStagedChip is KeeperChip for the keep-staged keeper: "waiting" for one
// that nobody holds and that cannot keep its spot now.
func KeepStagedChip(w KeepStagedWord, switchOnBoard bool) string {
	switch {
	case w.Note == "":
		return ""
	case w.Hold == HoldNone:
		return "waiting"
	}
	return KeeperChip(w.Hold, switchOnBoard)
}

// SpotBlocked is a bin that stays on a line's spot until a person moves it: which
// bin, which spot, and why, in the board's words. Bin and Spot are empty when
// Core says it in words this Edge does not know, and Why is then Core's.
type SpotBlocked struct {
	Bin  string `json:"bin,omitempty"`
	Spot string `json:"spot,omitempty"`
	Why  string `json:"why"`
}

// BlockedSpot is the bin a person must move off the line's spot, nil for none:
// what Core says of it (protocol.ReadStuckBin) to the keep-staged keeper, or in
// the queue reason of an order of the line's that waits for the spot.
// PIN: TestBlockedSpot
func BlockedSpot(w KeepStagedWord, live []Order) *SpotBlocked {
	says := make([]string, 0, 1+len(live))
	if w.Hold == HoldNone {
		says = append(says, w.Note)
	}
	for i := range live {
		if live[i].QueueCode == string(protocol.QueueWaitingForOutside) {
			says = append(says, live[i].QueueReason)
		}
	}
	for _, say := range says {
		stuck, ok := protocol.ReadStuckBin(say)
		switch {
		case !ok:
		case stuck.Label == "":
			return &SpotBlocked{Why: string(stuck.Why) + "."}
		case stuck.Why == protocol.StuckNotTaken:
			return &SpotBlocked{Bin: stuck.Label, Spot: stuck.Spot, Why: "The robot did not take it."}
		default:
			return &SpotBlocked{Bin: stuck.Label, Spot: stuck.Spot, Why: "It " + string(stuck.Why) + "."}
		}
	}
	return nil
}
