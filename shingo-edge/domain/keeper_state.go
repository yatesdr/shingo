package domain

import (
	"fmt"
	"time"

	"shingo/protocol"
)

// keeper_state.go — keeper state: whether a keeper's automatic asks run at a
// position or are held, and who held them, when and why. Two keepers ask on
// their own at a position: auto-reorder (the demand sweep, for the line) and
// keep-staged (its keeper, for the spare on its spot). Each has one row per
// position (keeper_states, store/processes.HoldKeeper), read by the sweep and
// the keeper in the reads they already make. The line's switch is not a hold
// but the line's setting (Process.AutoReorderOff): turning it off or on writes
// nothing into the rows, so a person's hold outlives it. A hold stops asking;
// it never stops a bin going home.

// Keeper names a keeper with a row per position.
type Keeper string

const (
	KeeperAutoReorder Keeper = "auto_reorder"
	KeeperKeepStaged  Keeper = "keep_staged"
)

// Keepers is every keeper with a row: a changeover's cutover restarts each of
// them at the positions it changed (store/processes.RestartChangedPositions).
var Keepers = []Keeper{KeeperAutoReorder, KeeperKeepStaged}

// Words is the keeper's name on the board.
func (k Keeper) Words() string {
	if k == KeeperKeepStaged {
		return "Keep-staged"
	}
	return "Auto-reorder"
}

// KeeperHold is the kind of hold a keeper's row carries; the zero value is a
// keeper running. HoldLineOff and HoldCount are decided, never stored.
type KeeperHold string

const (
	// HoldNone: the keeper asks as its claim says.
	HoldNone KeeperHold = ""
	// HoldRetry: the system ended an order of the keeper's (a failure, a skip,
	// Core's own cancel). The keeper asks again KeeperRetry after it was set,
	// or sooner on a person's restart.
	HoldRetry KeeperHold = "retry"
	// HoldIdle: the line counted no part for its idle hour and its waiting
	// robots were sent back (engine/idle_cancel.go), or Core gave up on an
	// order that waited. Until the line counts a part after it, or a person's
	// restart.
	HoldIdle KeeperHold = "idle"
	// HoldPerson: a person cancelled an order of the keeper's at the position.
	// No timer: only a person's restart ends it.
	HoldPerson KeeperHold = "person"
	// HoldLineOff: the line's switch is off (Process.AutoReorderOff).
	HoldLineOff KeeperHold = "line_off"
	// HoldCount: the count at the position cannot be its claim's (countHeld).
	HoldCount KeeperHold = "count"
)

// The row's who for the system's holds: Core's (its cancel, a failure, a
// skip, its give-up) and the idle rule's. An idle hold says by them what ends
// it: a part the line counts ends the idle rule's and leaves Core's give-up,
// which the rule takes over once the line has stopped for its hour
// (engine/idle_cancel.go).
const (
	KeeperByCore     = "Core"
	KeeperByIdleRule = "the idle rule"
)

// KeeperHolds is every kind a row stores, lowest rank first: retry < idle <
// a person's, and a write does not step down. Core abandons a two-robot swap
// with two cancels in one call stack; with no rank a later, lower one would
// undo the first. The rank is the WHERE of the one write
// (store/processes.HoldKeeper), built from this list.
var KeeperHolds = []KeeperHold{HoldRetry, HoldIdle, HoldPerson}

// Rank is the kind's place in KeeperHolds, 1 for the lowest; 0 for none, for
// a decided kind and for a word this Edge does not know.
func (h KeeperHold) Rank() int {
	for i, k := range KeeperHolds {
		if h == k {
			return i + 1
		}
	}
	return 0
}

// KeeperRetry is how long a retry holds the ask: long enough that the next
// pass, a minute later, does not re-ask what the system has just ended, short
// enough that a position with little headroom is not starved by it.
const KeeperRetry = 10 * time.Minute

// KeeperState is a keeper's row at a position: the hold, when it was set (the
// engine's clock; zero when running), who set it and why (a retry's and an idle
// hold's why is the board's words; a person's hold shows who and when; an idle
// hold of Core's the idle rule took over has the rule's who and Core's why), and when
// a person last restarted the keeper there (auto-reorder's only, which the idle
// rule's hour starts from; zero on a keep-staged row).
type KeeperState struct {
	Held        KeeperHold
	At          time.Time
	By          string
	Why         string
	RestartedAt time.Time
}

// KeeperHeld is what holds a keeper's ask at a position now, and the reason in
// the board's words. The zero value holds nothing.
type KeeperHeld struct {
	Hold KeeperHold
	// Until is when a retry ends; zero for every other kind.
	Until time.Time
	// Sentence is the reason, one short line under the keeper's name in the
	// tile's panel: it names neither the keeper, whose line it stands under, nor
	// an order, whose number means nothing at the line (the log line has it).
	Sentence string
}

// Holds reports whether the ask is held.
func (h KeeperHeld) Holds() bool { return h.Sentence != "" }

// Restartable reports whether a person restarts the hold at the tile: a row's
// hold. The line's switch is restarted by the switch, a count by correcting it;
// a sentence with no hold (the keep-staged keeper's blocked spot) has nothing
// to restart.
func (h KeeperHeld) Restartable() bool {
	return h.Holds() && h.Hold != HoldNone && h.Hold != HoldLineOff && h.Hold != HoldCount
}

// AutoReorderHeld is the one decider of whether an armed position's automatic
// ask is held at now, read by the demand sweep (after its auto_reorder gate)
// and by the station view: the position's row, then the line's switch
// (lineOff, nil when on), then the count, the claim's part on hand
// (RuntimeState.ClaimPartOnHand) as the sweep reads it. A claim that is not
// armed, or a loader's, holds nothing: the sweep does not ask for it.
// PIN: TestAutoReorderHeld
func AutoReorderHeld(c *NodeClaim, lineOff *AutoReorderFlip, rt *RuntimeState, now time.Time) KeeperHeld {
	if c == nil || rt == nil || !c.AutoReorder || c.IsLoaderNode() {
		return KeeperHeld{}
	}
	if h := keeperRowHeld(rt.AutoReorder, now); h.Holds() {
		return h
	}
	if h := lineOffHeld(lineOff); h.Holds() {
		return h
	}
	return countHeld(c, rt.ClaimPartOnHand(c))
}

// KeepStagedHeld is whether the keep-staged keeper's ask at a position is held
// at now: its row, then the line's switch. Read by the keeper's pass.
func KeepStagedHeld(st KeeperState, lineOff *AutoReorderFlip, now time.Time) KeeperHeld {
	if h := keeperRowHeld(st, now); h.Holds() {
		return h
	}
	return lineOffHeld(lineOff)
}

// keeperRowHeld is the hold a keeper's row carries, in force at now. A retry
// past KeeperRetry holds nothing and is left on the row, since the next write
// over it is allowed by rank. A kind this Edge does not know (written by a
// newer Edge since rolled back) holds, and a restart clears it.
func keeperRowHeld(st KeeperState, now time.Time) KeeperHeld {
	switch st.Held {
	case HoldNone:
		return KeeperHeld{}
	case HoldRetry:
		until := st.At.Add(KeeperRetry)
		if !now.Before(until) {
			return KeeperHeld{}
		}
		return KeeperHeld{Hold: HoldRetry, Until: until, Sentence: fmt.Sprintf("Until %s. %s.", clockTime(until), st.Why)}
	case HoldIdle:
		return KeeperHeld{Hold: HoldIdle, Sentence: st.Why + "."}
	case HoldPerson:
		return KeeperHeld{Hold: HoldPerson, Sentence: fmt.Sprintf("Stopped by %s at %s.", st.By, clockTime(st.At))}
	default:
		return KeeperHeld{Hold: st.Held, Sentence: fmt.Sprintf("Held (%q), which this station does not know.", string(st.Held))}
	}
}

// lineOffHeld is the line's switch, off (lineOff names its flip) or on (nil).
func lineOffHeld(lineOff *AutoReorderFlip) KeeperHeld {
	if lineOff == nil {
		return KeeperHeld{}
	}
	return KeeperHeld{Hold: HoldLineOff, Sentence: fmt.Sprintf(
		"Switched off for the line by %s at %s.", lineOff.By, clockTime(lineOff.At))}
}

// IdleOffNote is the idle rule's why for its hold (HoldIdle): the line counted
// no part for idleWords, its hour as the board says it.
func IdleOffNote(idleWords string) string {
	if idleWords == "1 h" {
		idleWords = "an hour"
	}
	return "No parts counted for " + idleWords
}

// countHeld is the arming check: the sweep does not ask on a count that cannot
// be this claim's, and says so. It refuses nothing: the claim still saves,
// REQUEST still asks, and a corrected count lifts it.
//
//   - Produce: below 0, or past two packs. Two, not one: a strict-pack seat's
//     set-aside parts are charged to the next cart when it binds, so a count
//     can honestly run up to a pack past the pack.
//   - Consume: past one pack. Below 0 still asks: a consume count runs
//     negative honestly when the line draws more than was booked onto its
//     cart, and that line needs material most.
//
// A claim whose pack is not known (0) is not checked: there is nothing to
// measure the count against.
func countHeld(c *NodeClaim, count int) KeeperHeld {
	pack := c.UOPCapacity
	if pack <= 0 {
		return KeeperHeld{}
	}
	switch {
	case c.Role == protocol.ClaimRoleProduce && (count < 0 || count > 2*pack):
		return KeeperHeld{Hold: HoldCount, Sentence: fmt.Sprintf(
			"A count of %d cannot be right at a pack of %d. Correct the count.", count, pack)}
	case c.Role == protocol.ClaimRoleConsume && count > pack:
		return KeeperHeld{Hold: HoldCount, Sentence: fmt.Sprintf(
			"A count of %d is more than a pack of %d. Correct the count.", count, pack)}
	}
	return KeeperHeld{}
}

// clockTime is a time of day as the board shows one, in the Edge's zone.
func clockTime(t time.Time) string {
	return t.Local().Format("15:04")
}
