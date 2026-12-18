package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingocore/store/orders"
)

// The six producers of `cancelled`, each as the terminal row it actually
// writes (dispatch/lifecycle.go CancelOrder and its callers), and a failure,
// through the one predicate that decides them. Every one returns: the
// trigger's physical gates are the safety. A cargo mismatch's failure and a
// return's own end do not: Core cannot tell what that robot holds, and a
// return gets one try. A new producer is a new row here.
func TestReturnEligible_TheProducers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	window := 2 * time.Hour
	cancelled := &orders.Order{ID: 7, Status: protocol.StatusCancelled}
	row := func(code protocol.TermCode, detail string, age time.Duration) *orders.History {
		return &orders.History{Status: protocol.StatusCancelled, Code: string(code), Detail: detail, CreatedAt: now.Add(-age)}
	}
	cases := []struct {
		producer string
		hist     *orders.History
		want     bool
	}{
		{"person / station terminate", row(protocol.TermOperatorCancelled, "cancelled by operator", time.Minute), true},
		{"compound child of a person's cancel", row(protocol.TermOperatorCancelled, "parent order cancelled: x", time.Minute), true},
		{"fleet stop", row("", "fleet order stopped", time.Minute), true},
		{"reconciliation abandon", row("", "abandoned: stuck in in_transit past 30m0s", time.Minute), true},
		{"abandon of a child leg", row("", "reshuffle dissolved: a dig leg failed; the demand re-plans", time.Minute), true},
		{"reshuffle dissolve", row("", "reshuffle dissolved: the dig's plan went stale; re-planning", time.Minute), true},
		{"reshuffle leg failed", row("", "reshuffle dissolved: a dig leg failed; the demand re-plans", time.Minute), true},
		{"swap-peer cascade", row(protocol.TermPeerTerminal, "coordinated swap peer failed; cancelling", time.Minute), true},
		{"a cancel whose code the telemetry calls a failure", row(protocol.TermGraceTimeout, "grace timeout", time.Minute), true},
		{"a cancel older than the window", row(protocol.TermOperatorCancelled, "cancelled by operator", 3*time.Hour), false},
		{"no terminal row", nil, false},
	}
	for _, c := range cases {
		if got, why := returnEligible(cancelled, c.hist, window, now); got != c.want {
			t.Errorf("%s: eligible=%v (%s), want %v", c.producer, got, why, c.want)
		}
	}
	// The window's refusal is a held notice's reason on the station's screens:
	// durations as a person reads them (protocol.FormatDuration), not Go's.
	old := row(protocol.TermOperatorCancelled, "cancelled by operator", 3*time.Hour+20*time.Second)
	if _, why := returnEligible(cancelled, old, window, now); why != "order 7 ended 3h 00m ago, outside the 2h 00m window" {
		t.Errorf("the window's refusal reads %q", why)
	}
	failed := &orders.Order{ID: 9, Status: protocol.StatusFailed}
	for _, f := range []struct {
		code string
		want bool
	}{{string(protocol.TermGraceTimeout), true}, {"fleet_failed", true}, {codeCargoLedgerMismatch, false}} {
		h := &orders.History{Status: protocol.StatusFailed, Code: f.code, CreatedAt: now.Add(-time.Minute)}
		if got, why := returnEligible(failed, h, window, now); got != f.want {
			t.Errorf("a failure coded %q: eligible=%v (%s), want %v", f.code, got, why, f.want)
		}
	}
	recovers := int64(7)
	ret := &orders.Order{ID: 10, Status: protocol.StatusCancelled, RecoversOrderID: &recovers}
	if ok, _ := returnEligible(ret, row(protocol.TermOperatorCancelled, "cancelled by operator", time.Minute), window, now); ok {
		t.Error("a cancelled return's bin was eligible — a return gets one try, then a person")
	}
	for _, st := range []protocol.Status{protocol.StatusSkipped, protocol.StatusConfirmed} {
		o := &orders.Order{ID: 8, Status: st}
		if ok, _ := returnEligible(o, &orders.History{Status: st, CreatedAt: now}, window, now); ok {
			t.Errorf("a %s order's bin was eligible — only a cancelled or failed order's bin is returned", st)
		}
	}
}
