package domain

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
)

// TestAutoReorderHeld is the decider's table: what holds an armed position's
// automatic ask, and the board's sentence for it. A retry holds for exactly
// KeeperRetry, ten minutes, and not a second past it; a person's hold has no
// timer; the other kinds hold until a write moves them. The row's hold is
// decided before the line's switch, which holds a position with none.
func TestAutoReorderHeld(t *testing.T) {
	t.Parallel()
	if KeeperRetry != 10*time.Minute {
		t.Errorf("a retry holds for %v, want 10m", KeeperRetry)
	}
	set := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	armed := &NodeClaim{Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot, AutoReorder: true}
	unarmed := &NodeClaim{Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot}
	loader := &NodeClaim{Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeManualSwap, AutoReorder: true}
	row := func(h KeeperHold) *RuntimeState {
		return &RuntimeState{AutoReorder: KeeperState{Held: h, At: set, By: "Pat", Why: "cancelled order 7"}}
	}
	off := &AutoReorderFlip{By: "LINE-OPS", At: set}
	for _, tc := range []struct {
		name    string
		claim   *NodeClaim
		lineOff *AutoReorderFlip
		rt      *RuntimeState
		at      time.Duration // after the hold was set
		want    KeeperHold    // "" = nothing holds
		says    string        // in the sentence
	}{
		{name: "no hold", claim: armed, rt: row(HoldNone)},
		{name: "a retry at its start", claim: armed, rt: row(HoldRetry), want: HoldRetry, says: "paused until"},
		{name: "a retry a second before its end", claim: armed, rt: row(HoldRetry), at: KeeperRetry - time.Second,
			want: HoldRetry, says: "cancelled order 7"},
		{name: "a retry at its end", claim: armed, rt: row(HoldRetry), at: KeeperRetry},
		{name: "idle, a day later", claim: armed, rt: row(HoldIdle), at: 24 * time.Hour, want: HoldIdle, says: "is off"},
		{name: "a person's hold, a week later", claim: armed, rt: row(HoldPerson), at: 7 * 24 * time.Hour,
			want: HoldPerson, says: "stopped here by Pat"},
		{name: "a kind this Edge does not know", claim: armed, rt: row("snoozed"), want: "snoozed", says: "does not know"},
		{name: "the line switched off", claim: armed, lineOff: off, rt: row(HoldNone), want: HoldLineOff,
			says: "switched off by LINE-OPS"},
		{name: "a person's hold under the line switched off", claim: armed, lineOff: off, rt: row(HoldPerson),
			want: HoldPerson, says: "stopped here by Pat"},
		{name: "a retry run out under the line switched off", claim: armed, lineOff: off, rt: row(HoldRetry),
			at: KeeperRetry, want: HoldLineOff},
		{name: "an unarmed claim", claim: unarmed, lineOff: off, rt: row(HoldIdle)},
		{name: "a loader's claim", claim: loader, lineOff: off, rt: row(HoldIdle)},
		{name: "no claim", lineOff: off, rt: row(HoldIdle)},
		{name: "no runtime row", claim: armed, lineOff: off},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := AutoReorderHeld(tc.claim, tc.lineOff, tc.rt, set.Add(tc.at))
			if got.Hold != tc.want || got.Holds() != (tc.want != "") {
				t.Fatalf("held = %+v, want kind %q (holds %v)", got, tc.want, tc.want != "")
			}
			if !strings.Contains(got.Sentence, tc.says) {
				t.Errorf("sentence %q does not say %q", got.Sentence, tc.says)
			}
			if tc.want == HoldRetry && !got.Until.Equal(set.Add(KeeperRetry)) {
				t.Errorf("a retry set at %v ends at %v, want %v", set, got.Until, set.Add(KeeperRetry))
			}
		})
	}
}

// TestKeepStagedHeld: the keep-staged keeper is held by its own row, then by
// the line's switch, which stops both keepers; the sentence names the keeper,
// and only a row's hold offers the restart at the tile.
func TestKeepStagedHeld(t *testing.T) {
	t.Parallel()
	set := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	off := &AutoReorderFlip{By: "LINE-OPS", At: set}
	for _, tc := range []struct {
		name    string
		st      KeeperState
		lineOff *AutoReorderFlip
		want    KeeperHold
		restart bool
	}{
		{name: "running"},
		{name: "a person's hold", st: KeeperState{Held: HoldPerson, At: set, By: "Pat"}, want: HoldPerson, restart: true},
		{name: "the line switched off", lineOff: off, want: HoldLineOff},
		{name: "a person's hold under the line switched off", st: KeeperState{Held: HoldPerson, At: set, By: "Pat"},
			lineOff: off, want: HoldPerson, restart: true},
	} {
		got := KeepStagedHeld(tc.st, tc.lineOff, set.Add(time.Minute))
		if got.Hold != tc.want || got.Restartable() != tc.restart {
			t.Errorf("%s: held %q (restart %v), want %q (restart %v)", tc.name, got.Hold, got.Restartable(), tc.want, tc.restart)
		}
		if tc.want != "" && !strings.HasPrefix(got.Sentence, "Keep-staged ") {
			t.Errorf("%s: sentence %q does not name the keeper", tc.name, got.Sentence)
		}
	}
}

// TestKeeperHold_Rank pins the order the write guards on: every stored kind
// ranks above none, and above the one before it in KeeperHolds; a decided
// kind is never stored, so it ranks 0.
func TestKeeperHold_Rank(t *testing.T) {
	t.Parallel()
	for _, k := range []KeeperHold{HoldNone, "snoozed", HoldLineOff, HoldCount} {
		if k.Rank() != 0 {
			t.Errorf("%q ranks %d, want 0", k, k.Rank())
		}
	}
	want := []KeeperHold{HoldRetry, HoldIdle, HoldPerson}
	for i, k := range want {
		if k.Rank() != i+1 {
			t.Errorf("%q ranks %d, want %d (retry < idle < a person's)", k, k.Rank(), i+1)
		}
	}
}

// TestAutoReorderHeld_Count is the arming check's boundaries: produce holds
// below 0 and past two packs, consume past one pack, nothing with no pack, and
// a hold on the row wins over the count.
func TestAutoReorderHeld_Count(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		role  protocol.ClaimRole
		pack  int
		count int
		row   KeeperHold
		want  KeeperHold
	}{
		{name: "produce at zero", role: protocol.ClaimRoleProduce, pack: 40, count: 0},
		{name: "produce below zero", role: protocol.ClaimRoleProduce, pack: 40, count: -1, want: HoldCount},
		{name: "produce at two packs", role: protocol.ClaimRoleProduce, pack: 40, count: 80},
		{name: "produce past two packs", role: protocol.ClaimRoleProduce, pack: 40, count: 81, want: HoldCount},
		{name: "consume below zero", role: protocol.ClaimRoleConsume, pack: 40, count: -1650},
		{name: "consume at a pack", role: protocol.ClaimRoleConsume, pack: 40, count: 40},
		{name: "consume past a pack", role: protocol.ClaimRoleConsume, pack: 40, count: 41, want: HoldCount},
		{name: "no pack known", role: protocol.ClaimRoleProduce, count: 44640},
		{name: "a hold on the row wins", role: protocol.ClaimRoleProduce, pack: 40, count: 81, row: HoldIdle, want: HoldIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &NodeClaim{Role: tc.role, SwapMode: protocol.SwapModeSingleRobot, AutoReorder: true, UOPCapacity: tc.pack}
			rt := &RuntimeState{RemainingUOPCached: tc.count, AutoReorder: KeeperState{Held: tc.row, At: now}}
			if got := AutoReorderHeld(c, nil, rt, now); got.Hold != tc.want {
				t.Fatalf("held by %q (%q), want %q", got.Hold, got.Sentence, tc.want)
			}
		})
	}
}
