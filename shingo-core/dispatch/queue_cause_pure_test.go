package dispatch

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// queue_cause_pure_test.go — the two things that can go wrong when literals
// become constants, neither of which the compiler catches.

// TestQueueCause_ValuesAreUnchanged pins every lane/gate cause to its exact
// string. queue_cause is what an engineer groups by when a queue code trends
// wrong, so a value shifted by one character splits one population in two in
// every query, while the rows on disk keep the old spelling; nothing fails or
// logs. The right-hand sides are literals on purpose: deriving them from the
// constants would pass against any value at all.
//
// MUTATION: change CauseLaneDigActive to "lane-dig-actice": this fires naming both
// spellings, and nothing else in the suite does.
func TestQueueCause_ValuesAreUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		got  QueueCause
		want string
	}{
		{CauseLaneDeeperPending, "lane-deeper-pending"},
		{CauseLaneGroupActive, "lane-group-active"},
		{CauseLaneDigActive, "lane-dig-active"},
		{CauseLaneTargetBuried, "lane-target-buried"},
		{CauseLaneHeldDig, "lane-held-dig"},
		{CauseLaneHeldTraffic, "lane-held-traffic"},
		{CauseLaneHeldUnreadable, "lane-held-unreadable"},
		{CauseLaneOccupied, "lane-occupied"},
		{CauseLaneLocked, "lane-locked"},
		{CauseIntakeBuried, "intake-buried"},
		{CauseGateRebindUnavailable, "gate-rebind-unavailable"},
		{CauseGateAppendFailed, "gate-append-failed"},
		{CauseLaneAcquireError, "lane-acquire-error"},
		// Read by value outside this module: store/reconciliation classifies
		// a dwelling station wait by the cause string and cannot import this
		// package (a cycle). Its copies, causeStationWaitLiteral and
		// causeSwapPartnerFinishedLiteral, are pinned to the same strings by
		// TestStationDwellCauseLiteralsMatchDispatch.
		{CauseStationWait, "station-wait"},
		{CauseSwapPartnerFinished, "swap-partner-finished"},
	} {
		if string(tc.got) != tc.want {
			t.Errorf("queue cause = %q, want %q — this value is already written on rows in the "+
				"plant's orders table and is grouped by in forensic queries; changing it splits one "+
				"population into two and nothing anywhere reports that it happened", tc.got, tc.want)
		}
	}
}

// TestQueueCause_NoFamilyLiteralsRemain pins that no QueueCause("...") literal of
// the lane/gate family remains: the type makes a typo a compile error but not a
// literal, which is how the family would converge back one call site at a time.
// The conversion form stays legal for the causes outside this family, so the
// boundary is enforced here, over the family's own values only.
//
// MUTATION: put `QueueCause("lane-held-dig")` back at causeForLaneHolds: this
// fires naming the file and the value.
func TestQueueCause_NoFamilyLiteralsRemain(t *testing.T) {
	t.Parallel()
	family := []string{
		"lane-deeper-pending", "lane-group-active", "lane-dig-active", "lane-target-buried",
		"lane-held-dig", "lane-held-traffic", "lane-held-unreadable", "lane-occupied", "lane-locked", "intake-buried",
		"gate-rebind-unavailable", "gate-append-failed", "lane-acquire-error", "lane-entry-error",
		// "lock-race" is NOT here: fulfillment sets that same literal for an
		// unrelated bin race, so its presence as a literal is correct there. See
		// the type doc.
	}

	// Both modules — the family spans dispatch/ and fulfillment/, which is why
	// the constants are exported.
	for _, dir := range []string{".", "../fulfillment"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") ||
				strings.HasSuffix(name, "_test.go") || name == "queue_cause.go" {
				continue
			}
			path := filepath.Join(dir, name)
			b, rErr := os.ReadFile(path)
			if rErr != nil {
				t.Fatalf("read %s: %v", path, rErr)
			}
			src := string(b)
			for _, v := range family {
				if strings.Contains(src, `"`+v+`"`) {
					t.Errorf("%s still contains the literal %q — use the constant. A literal here "+
						"compiles, so nothing else catches it, and it is how the set stops being "+
						"enumerable", path, v)
				}
			}
		}
	}
}

// TestCauseForStorageDropoff_AFailedReadIsNoShortage: a settle that was refused
// says which refusal it was, and a read that failed is none of them, though a
// group's own refusal is what carries it.
func TestCauseForStorageDropoff_AFailedReadIsNoShortage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"a full group":              {SyntheticUnresolved{Err: errors.New("no available slot")}, "ngrp-resolve"},
		"a group that did not read": {SyntheticUnresolved{Err: notRead("the group", driver.ErrBadConn)}, "capacity-check-failed"},
		"a taken slot":              {fmt.Errorf("%w: occupied", ErrSlotContended), "slot-reserved"},
		"a slot that did not read":  {errRead(driver.ErrBadConn), "capacity-check-failed"},
		"no such node":              {fmt.Errorf("X: %w", ErrNoSuchDrop), "dest-node-unresolved"},
	} {
		if got := string(causeForStorageDropoff(tc.err)); got != tc.want {
			t.Errorf("%s: cause = %q, want %q", name, got, tc.want)
		}
	}
}

// TestCauseForGateRebind_DefersToTheCallee pins that the release-time re-bind
// keeps the callee's cause rather than stamping CauseGateRebindUnavailable ("no
// slot in this lane to rebind to") on any error: a contended slot clears when a
// carrier drives away and an unreadable one when the database answers
// (claimStoreSlot's doc), and the order row is what a board renders and a
// forensic query groups by. The right-hand sides are literals on purpose.
//
// MUTATION: return CauseGateRebindUnavailable unconditionally: the contended and unreadable rows both fire.
func TestCauseForGateRebind_DefersToTheCallee(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a carrier is standing on the slot", fmt.Errorf("%w: occupied", ErrSlotContended), "slot-reserved"},
		{"the database did not answer", errRead(errors.New("conn reset")), "read-failed"},
		{"the database did not answer, under a group's refusal", fmt.Errorf("no slot: %w", notRead("the slots", driver.ErrBadConn)), "read-failed"},
		{"no slot at all — the cause this was written for", errors.New("no reachable empty slot"), "gate-rebind-unavailable"},
		{"no error is not a refusal", nil, "gate-rebind-unavailable"},
	} {
		if got := string(causeForGateRebind(tc.err)); got != tc.want {
			t.Errorf("%s: cause = %q, want %q — a wait whose releaser differs must not be reported "+
				"under a name that names a different releaser", tc.name, got, tc.want)
		}
	}
}
