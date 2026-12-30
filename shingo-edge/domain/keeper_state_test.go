package domain

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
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
		return &RuntimeState{AutoReorder: KeeperState{Held: h, At: set, By: "Pat", Why: "Core cancelled an order"}}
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
		{name: "a retry at its start", claim: armed, rt: row(HoldRetry), want: HoldRetry,
			says: "Until " + clockTime(set.Add(KeeperRetry)) + ". Core cancelled an order."},
		{name: "a retry a second before its end", claim: armed, rt: row(HoldRetry), at: KeeperRetry - time.Second,
			want: HoldRetry, says: "Core cancelled an order."},
		{name: "a retry at its end", claim: armed, rt: row(HoldRetry), at: KeeperRetry},
		{name: "idle, a day later", claim: armed, rt: row(HoldIdle), at: 24 * time.Hour, want: HoldIdle, says: "Core cancelled an order."},
		{name: "a person's hold, a week later", claim: armed, rt: row(HoldPerson), at: 7 * 24 * time.Hour,
			want: HoldPerson, says: "Stopped by Pat at " + clockTime(set) + "."},
		{name: "a kind this Edge does not know", claim: armed, rt: row("snoozed"), want: "snoozed", says: "does not know"},
		{name: "the line switched off", claim: armed, lineOff: off, rt: row(HoldNone), want: HoldLineOff,
			says: "Switched off for the line by LINE-OPS at "},
		{name: "a person's hold under the line switched off", claim: armed, lineOff: off, rt: row(HoldPerson),
			want: HoldPerson, says: "Stopped by Pat at " + clockTime(set) + "."},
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
			if !strings.Contains(got.Sentence, tc.says) || strings.Contains(got.Sentence, "Auto-reorder") {
				t.Errorf("sentence %q: want %q, and not the keeper's name, which it stands under", got.Sentence, tc.says)
			}
			if tc.want == HoldRetry && !got.Until.Equal(set.Add(KeeperRetry)) {
				t.Errorf("a retry set at %v ends at %v, want %v", set, got.Until, set.Add(KeeperRetry))
			}
		})
	}
}

// TestKeepStagedHeld: the keep-staged keeper is held by its own row, then by
// the line's switch, which stops both keepers; only a row's hold offers the
// restart at the tile.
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
// a hold on the row wins over the count. The count is the claim's part on
// hand: a seat's bin of another part counting past a pack, or a production
// seat's bin holding another part's parts past two, holds nothing; an empty
// carrier being filled past two packs still does.
func TestAutoReorderHeld_Count(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	bin := int64(7)
	for _, tc := range []struct {
		name  string
		role  protocol.ClaimRole
		pack  int
		count int
		bin   string // what the seat's bound bin is known as; none bound when unset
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
		{name: "consume, another part's bin past a pack", role: protocol.ClaimRoleConsume, pack: 40, count: 41, bin: "PART-B"},
		{name: "produce, another part's parts past two packs", role: protocol.ClaimRoleProduce, pack: 40, count: 81, bin: "PART-B"},
		{name: "produce, an empty carrier filled past two packs", role: protocol.ClaimRoleProduce, pack: 40, count: 81,
			bin: "empty", want: HoldCount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &NodeClaim{Role: tc.role, SwapMode: protocol.SwapModeSingleRobot, AutoReorder: true, UOPCapacity: tc.pack,
				PayloadCode: "PART-A"}
			rt := &RuntimeState{RemainingUOPCached: tc.count, AutoReorder: KeeperState{Held: tc.row, At: now}}
			if tc.bin != "" {
				rt.ActiveBinID, rt.LinesidePayloadKnown = &bin, true
				if tc.bin != "empty" {
					rt.LinesidePayloadCode = LinesidePayloadCode(tc.bin)
				}
			}
			if got := AutoReorderHeld(c, nil, rt, now); got.Hold != tc.want {
				t.Fatalf("held by %q (%q), want %q", got.Hold, got.Sentence, tc.want)
			}
		})
	}
}

// TestClaimPartOnHand: what auto-reorder reads as on hand at a seat. A consume
// claim reads the seat's count, unless its bound carrier records a part the
// claim does not take, known or assumed at its bind, a known-empty carrier
// too: then none. A produce claim reads the seat's count, unless its carrier
// holds another part's parts: then none; an empty carrier being filled is the
// claim's. A seat with no carrier bound reads its count.
func TestClaimPartOnHand(t *testing.T) {
	t.Parallel()
	bin := int64(7)
	consume := &NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: "PART-A",
		AllowedPayloadCodes: []string{"PART-A", "PART-ALT"}}
	produce := &NodeClaim{Role: protocol.ClaimRoleProduce, PayloadCode: "PART-A"}
	seat := func(bound bool, part string, known bool, source CarrierSource) *RuntimeState {
		rt := &RuntimeState{RemainingUOPCached: 40, LinesidePayloadCode: LinesidePayloadCode(part),
			LinesidePayloadKnown: known, LinesideSource: string(source)}
		if bound {
			rt.ActiveBinID = &bin
		}
		return rt
	}
	for _, tc := range []struct {
		name  string
		claim *NodeClaim
		rt    *RuntimeState
		want  int
	}{
		{"the claim's part", consume, seat(true, "PART-A", true, ""), 40},
		{"an allowed alternate", consume, seat(true, "PART-ALT", true, ""), 40},
		{"a carrier that records no part", consume, seat(true, "PART-B", false, ""), 40},
		{"no carrier bound", consume, seat(false, "PART-B", true, ""), 40},
		{"another part, known", consume, seat(true, "PART-B", true, ""), 0},
		{"another part, assumed at its bind", consume, seat(true, "PART-B", false, CarrierAssumed), 0},
		{"a known-empty carrier", consume, seat(true, "", true, ""), 0},
		{"produce, another part's parts, known", produce, seat(true, "PART-B", true, ""), 0},
		{"produce, another part's parts, assumed at its bind", produce, seat(true, "PART-B", false, CarrierAssumed), 0},
		{"produce, a known-empty carrier being filled", produce, seat(true, "", true, ""), 40},
		{"produce, a carrier that records no part", produce, seat(true, "PART-B", false, ""), 40},
		{"produce, the claim's part", produce, seat(true, "PART-A", true, ""), 40},
		{"no seat", consume, nil, 0},
	} {
		if got := tc.rt.ClaimPartOnHand(tc.claim); got != tc.want {
			t.Errorf("%s: %d on hand, want %d", tc.name, got, tc.want)
		}
	}
}

// TestHoldsAnotherPartsParts: a production seat's bin holds another part's
// parts when the seat records it by name, known or assumed at its bind, as a
// part the claim does not take, and it counts above 0. Not an empty carrier,
// recorded as empty or as another part at 0; not a carrier of the claim's part
// or an alternate, or one that records no part; not a seat with no bin.
func TestHoldsAnotherPartsParts(t *testing.T) {
	t.Parallel()
	bin := int64(7)
	claim := &NodeClaim{Role: protocol.ClaimRoleProduce, PayloadCode: "PART-A",
		AllowedPayloadCodes: []string{"PART-A", "PART-ALT"}}
	for _, tc := range []struct {
		name   string
		bound  bool
		part   string
		known  bool
		source CarrierSource
		count  int
		want   bool
	}{
		{name: "another part's parts, known", bound: true, part: "PART-B", known: true, count: 10, want: true},
		{name: "another part's parts, assumed at its bind", bound: true, part: "PART-B", source: CarrierAssumed, count: 10,
			want: true},
		{name: "another part's carrier, empty", bound: true, part: "PART-B", known: true},
		{name: "another part's carrier, a count below 0", bound: true, part: "PART-B", known: true, count: -3},
		{name: "a known-empty carrier, being filled", bound: true, part: "", known: true, count: 10},
		{name: "the claim's part", bound: true, part: "PART-A", known: true, count: 10},
		{name: "an allowed alternate", bound: true, part: "PART-ALT", known: true, count: 10},
		{name: "a carrier that records no part", bound: true, part: "PART-B", count: 10},
		{name: "no carrier bound", part: "PART-B", known: true, count: 10},
	} {
		rt := &RuntimeState{RemainingUOPCached: tc.count, LinesidePayloadCode: LinesidePayloadCode(tc.part),
			LinesidePayloadKnown: tc.known, LinesideSource: string(tc.source)}
		if tc.bound {
			rt.ActiveBinID = &bin
		}
		if got := rt.HoldsAnotherPartsParts(claim); got != tc.want {
			t.Errorf("%s: holds another part's parts %v, want %v", tc.name, got, tc.want)
		}
		// The two rules split a carrier recorded by name as another part at 0:
		// one with parts holds that part's, an empty is the claim's at its
		// first stroke.
		wantEmpty := tc.bound && tc.part == "PART-B" && (tc.known || tc.source == CarrierAssumed) && tc.count <= 0
		if got := rt.EmptyOfAnotherPart(claim); got != wantEmpty {
			t.Errorf("%s: an empty of another part %v, want %v", tc.name, got, wantEmpty)
		}
	}
	var none *RuntimeState
	if none.HoldsAnotherPartsParts(claim) || none.EmptyOfAnotherPart(claim) {
		t.Error("no seat: holds another part's parts or is an empty of one, want neither")
	}
}

// TestClockTime_ADayStandsBesideATimeThatIsNotTodays: a sentence of today's says
// the hour, and one of another day says which, a year ago as well as yesterday.
func TestClockTime_ADayStandsBesideATimeThatIsNotTodays(t *testing.T) {
	t.Parallel()
	now := clock.Now().Local()
	at := func(daysAgo int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()-daysAgo, 14, 2, 0, 0, time.Local)
	}
	for daysAgo, want := range map[int]string{0: "14:02", 1: at(1).Format("Jan 2") + " 14:02", 365: at(365).Format("Jan 2") + " 14:02"} {
		if got := PressHeld("RELEASE", at(daysAgo).UTC(), "waiting for Core"); got != "RELEASE at "+want+" held: waiting for Core" {
			t.Errorf("%d days ago reads %q, want the time as %q", daysAgo, got, want)
		}
	}
	if got := PressHeld("RELEASE", time.Time{}, ""); got != "RELEASE held" {
		t.Errorf("with neither the time nor the reason known: %q", got)
	}
	if got := PressEnded("LOAD", time.Time{}, "SYN-7", true, "the bin changed"); got != "LOAD on bin SYN-7 refused: the bin changed" {
		t.Errorf("a refused press whose time is not known says %q", got)
	}
}
