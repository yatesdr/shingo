package domain

import (
	"testing"

	"shingo/protocol"
)

// TestKeeperChip: a held keeper stands "off" on its tile, and "paused" where the
// hold ends by itself. The line's switch says nothing where the board's header
// carries it, and says off where it does not.
func TestKeeperChip(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		hold    KeeperHold
		onBoard bool
		want    string
	}{
		{"nothing held", HoldNone, false, ""},
		{"a retry", HoldRetry, false, "paused"},
		{"a person's hold", HoldPerson, true, "off"},
		{"an idle hold", HoldIdle, false, "off"},
		{"a count that cannot be the claim's", HoldCount, false, "off"},
		{"a kind this Edge does not know", KeeperHold("rested"), false, "off"},
		{"the line switched off, the switch on the board", HoldLineOff, true, ""},
		{"the line switched off, no switch on the board", HoldLineOff, false, "off"},
	} {
		if got := KeeperChip(c.hold, c.onBoard); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestReorderPointNote: the level a held position asks at, which its tile no
// longer says, for its panel: the claim's point, its pack where a produce claim
// names none, and UoP with the parts in brackets above a ratio of 1.
func TestReorderPointNote(t *testing.T) {
	t.Parallel()
	for want, c := range map[string]*NodeClaim{
		"Reorder point 110.":                {Role: protocol.ClaimRoleConsume, ReorderPoint: 110, UOPCapacity: 240},
		"Reorder point 20.":                 {Role: protocol.ClaimRoleProduce, UOPCapacity: 20},
		"Reorder point 50 UoP (400 parts).": {Role: protocol.ClaimRoleConsume, ReorderPoint: 400, UOPCapacity: 800, PiecesPerCycle: 8},
	} {
		c.AutoReorder = true
		if got := ReorderPointNote(c); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// TestKeepStagedChip: keep-staged stands as auto-reorder does, and "waiting" when
// nobody holds it and it cannot keep its spot. Only a row's hold is restarted
// from the panel (KeeperHeld.Restartable, the tile's KeepStagedRestart).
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
		{"a robot still coming", KeepStagedWord{Note: "A robot is still on its way to SPOT."}, false, "waiting", false},
		{"a person's hold", KeepStagedWord{Note: "stopped", Hold: HoldPerson, By: "Pat"}, true, "off", true},
		{"a retry", KeepStagedWord{Note: "paused", Hold: HoldRetry, By: KeeperByCore}, false, "paused", true},
		{"the line switched off, the switch on the board", KeepStagedWord{Note: "off", Hold: HoldLineOff}, true, "", false},
		{"the line switched off, no switch on the board", KeepStagedWord{Note: "off", Hold: HoldLineOff}, false, "off", false},
	} {
		got := KeepStagedChip(c.word, c.onBoard)
		restart := KeeperHeld{Hold: c.word.Hold, Sentence: c.word.Note}.Restartable()
		if got != c.want || restart != c.wantRestart {
			t.Errorf("%s: chip %q restart %v, want %q restart %v", c.name, got, restart, c.want, c.wantRestart)
		}
	}
}

// TestBlockedSpot: the bin a person must move, with its spot and the reason, from
// what Core told the keeper or from an order of the line's that waits for the
// spot. What Core is still working on, a person's stop, and another wait's reason
// are no such bin; a reason this Edge does not know is one, in Core's words.
// MUTATION: read every sentence of Core's about the spot as one.
func TestBlockedSpot(t *testing.T) {
	t.Parallel()
	stuck := func(why protocol.StuckWhy) string {
		return protocol.StuckBin{Label: "B-7", Spot: "SPOT-1", Why: why}.Say()
	}
	is := func(why string) *SpotBlocked { return &SpotBlocked{Bin: "B-7", Spot: "SPOT-1", Why: why} }
	waits := func(code protocol.QueueCode, reason string) []Order {
		return []Order{{ID: 1}, {ID: 2, QueueCode: string(code), QueueReason: reason}}
	}
	for _, c := range []struct {
		name string
		word KeepStagedWord
		live []Order
		want *SpotBlocked
	}{
		{name: "nothing said"},
		{name: "locked", word: KeepStagedWord{Note: stuck(protocol.StuckLocked)}, want: is("It is locked.")},
		{name: "on quality hold", word: KeepStagedWord{Note: stuck(protocol.StuckOnHold)}, want: is("It is on quality hold.")},
		{name: "no home", word: KeepStagedWord{Note: stuck(protocol.StuckNoHome)}, want: is("It has nowhere to go.")},
		{name: "not taken", word: KeepStagedWord{Note: stuck(protocol.StuckNotTaken)}, want: is("The robot did not take it.")},
		{name: "a reason this Edge does not know", word: KeepStagedWord{Note: "Bin B-7 on SPOT-1 leaks. Move it by hand."},
			want: &SpotBlocked{Why: "Bin B-7 on SPOT-1 leaks."}},
		{name: "a robot still coming", word: KeepStagedWord{Note: "A robot is still on its way to SPOT-1."}},
		{name: "a person's stop", word: KeepStagedWord{Note: stuck(protocol.StuckNoHome), Hold: HoldPerson}},
		{name: "a swap that waits for the spot", live: waits(protocol.QueueWaitingForOutside, stuck(protocol.StuckNoHome)),
			want: is("It has nowhere to go.")},
		{name: "a swap that waits for a bin to come", live: waits(protocol.QueueWaitingForOutside, "Waiting for outside material: PART-A")},
		{name: "another wait", live: waits(protocol.QueueWaitingForMaterial, stuck(protocol.StuckNoHome))},
	} {
		got := BlockedSpot(c.word, c.live)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
