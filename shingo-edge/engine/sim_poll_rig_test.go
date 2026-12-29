//go:build sim

package engine

import (
	"strings"
	"sync/atomic"
	"testing"

	"shingoedge/simrig"
)

// TestPollRig_KillsTheCountedPollAfterItsStatementN: the mid-poll kill rig
// armed at N counts the counted poll's own statements from its first (the
// reading's row in the log), its commit last: the pass sends one statement more
// for each N, the process dies
// before the poll's statement N+1 (as the kill pin's death:
// TestCountedPoll_AKillBetweenAnyTwoStatementsLosesNothing), nothing of the
// pass is kept, and the next pass counts the strokes once. Armed at the
// poll's last statement, its commit, it does not fire: the poll is counted
// short and the pass's count stands. Not parallel: the engine tells
// simrig.Default.
func TestPollRig_KillsTheCountedPollAfterItsStatementN(t *testing.T) {
	clean := newKillRig(t, true)
	before := clean.durable(t)
	clean.counter.Reset()
	clean.pass(t, 103)
	statements := int(clean.counter.Count())
	counted := clean.durable(t)
	prev := simrig.Default
	t.Cleanup(func() { simrig.Default = prev })

	var lead int64 // the pass's statements before the poll's first
	for n := 1; ; n++ {
		if n > statements+1 {
			t.Fatalf("the rig fired at every N to %d, past the pass's %d statements", n-1, statements)
		}
		r := newKillRig(t, true)
		var dead atomic.Bool
		var sent, reading atomic.Int64
		rig := simrig.New(t.Logf, func(int) { dead.Store(true) }, nil)
		simrig.Default = rig
		if _, err := rig.Arm(simrig.Spec{Action: simrig.ActionKillMidPoll, Statement: n}); err != nil {
			t.Fatal(err)
		}
		r.counter.SetFault(func(query string) error {
			if !dead.Load() {
				_ = rig.Statement(query)
			}
			if dead.Load() {
				return errKilled
			}
			if query != "COMMIT" {
				if k := sent.Add(1); strings.Contains(query, "INSERT INTO station_log") {
					reading.CompareAndSwap(0, k)
				}
			}
			return nil
		})
		r.pass(t, 103)
		r.counter.SetFault(nil)
		if !dead.Load() {
			if st := rig.Status(); len(st) != 1 || st[0].Short != 1 || r.durable(t) != counted {
				t.Fatalf("armed at %d, past the poll: status %+v, state %s; want one poll short and the pass counted",
					n, st, r.durable(t))
			}
			if n < 2 {
				t.Fatalf("the rig never fired: the poll sent no statement before its commit")
			}
			return
		}
		if n == 1 {
			lead = sent.Load() - 1
			if lead != reading.Load()-1 {
				t.Fatalf("the rig counted from the pass's statement %d; want the poll's first, its reading's row (%d)",
					lead+1, reading.Load())
			}
		}
		if got := sent.Load() - lead; got != int64(n) {
			t.Errorf("armed at %d: the poll sent %d statements before the kill", n, got)
		}
		if got := r.durable(t); got != before {
			t.Errorf("killed after statement %d: %s\nwant the state before the pass: %s", n, got, before)
		}
		r.pass(t, 103)
		if got := r.durable(t); got != counted {
			t.Errorf("the pass after a kill after statement %d left %s\nwant the counted pass's: %s", n, got, counted)
		}
	}
}
