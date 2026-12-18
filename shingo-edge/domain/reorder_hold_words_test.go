package domain

import (
	"testing"

	"shingo/protocol"
)

// TestReorderHoldChip: a held tile's chip is the point its claim asks at and
// the cause in two or three words. An idle hold says which of its two writers
// it was, by its who: the idle rule's or Core's give-up. The line's switch
// draws no chip where the board's header carries it, and draws one where it
// does not.
func TestReorderHoldChip(t *testing.T) {
	t.Parallel()
	consume := &NodeClaim{Role: protocol.ClaimRoleConsume, ReorderPoint: 110, UOPCapacity: 240, AutoReorder: true}
	// A produce claim with no reorder point asks at its pack (DemandLevel).
	produce := &NodeClaim{Role: protocol.ClaimRoleProduce, UOPCapacity: 20, AutoReorder: true}
	for _, c := range []struct {
		name    string
		claim   *NodeClaim
		hold    KeeperHold
		by      string
		onBoard bool
		want    string
	}{
		{"nothing held", consume, HoldNone, "", false, ""},
		// Above a ratio of 1 the level reads in UoP, its parts in brackets.
		{"a part at 8 a cycle", &NodeClaim{Role: protocol.ClaimRoleConsume, ReorderPoint: 400, UOPCapacity: 800, AutoReorder: true, PiecesPerCycle: 8},
			HoldIdle, "the idle rule", false, "REORDER AT 50 UoP (400 parts): LINE IDLE"},
		{"a retry", consume, HoldRetry, "Core", false, "REORDER AT 110: PAUSED"},
		{"a person's hold", consume, HoldPerson, "Pat", true, "REORDER AT 110: STOPPED"},
		{"the idle rule's hold", consume, HoldIdle, "the idle rule", false, "REORDER AT 110: LINE IDLE"},
		{"Core's give-up", consume, HoldIdle, "Core", false, "REORDER AT 110: CORE GAVE UP"},
		{"the line switched off, the switch on the board", consume, HoldLineOff, "", true, ""},
		{"the line switched off, no switch on the board", consume, HoldLineOff, "", false, "REORDER AT 110: SWITCHED OFF"},
		{"an idle hold, the switch on the board", consume, HoldIdle, "the idle rule", true, "REORDER AT 110: LINE IDLE"},
		{"a count that cannot be the claim's", consume, HoldCount, "", false, "REORDER AT 110: CHECK COUNT"},
		{"a kind this Edge does not know", consume, KeeperHold("rested"), "", false, "REORDER AT 110: HELD"},
		{"produce, no reorder point: its pack", produce, HoldRetry, "Core", false, "REORDER AT 20: PAUSED"},
	} {
		if got := ReorderHoldChip(c.claim, c.hold, c.by, c.onBoard); got != c.want {
			t.Errorf("%s: chip %q, want %q", c.name, got, c.want)
		}
	}
}

// TestKeepStagedChip: the keep-staged tile's chip names its hold in the
// auto-reorder chip's words, and a spot it cannot keep as blocked; the line's
// switch draws none where the header carries it. Only a row's hold is
// restarted from the chip (KeeperHeld.Restartable, the tile's
// KeepStagedRestart): a blocked spot and the line's switch are not.
func TestKeepStagedChip(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		word        KeepStagedWord
		onBoard     bool
		want        string
		wantRestart bool
	}{
		{"no word", KeepStagedWord{}, false, "", false},
		{"a blocked spot", KeepStagedWord{Note: "a bin of another part sits on the spot"}, false, "SPOT BLOCKED", false},
		{"a person's hold", KeepStagedWord{Note: "stopped", Hold: HoldPerson, By: "Pat"}, true, "KEEP-STAGED: STOPPED", true},
		{"a retry", KeepStagedWord{Note: "paused", Hold: HoldRetry, By: KeeperByCore}, false, "KEEP-STAGED: PAUSED", true},
		{"the line switched off, the switch on the board", KeepStagedWord{Note: "off", Hold: HoldLineOff}, true, "", false},
		{"the line switched off, no switch on the board", KeepStagedWord{Note: "off", Hold: HoldLineOff}, false,
			"KEEP-STAGED: SWITCHED OFF", false},
	} {
		got := KeepStagedChip(c.word, c.onBoard)
		restart := KeeperHeld{Hold: c.word.Hold, Sentence: c.word.Note}.Restartable()
		if got != c.want || restart != c.wantRestart {
			t.Errorf("%s: chip %q restart %v, want %q restart %v", c.name, got, restart, c.want, c.wantRestart)
		}
	}
}
