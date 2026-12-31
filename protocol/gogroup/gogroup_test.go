package gogroup

import (
	"testing"
	"testing/synctest"
)

// rank is a lock rank of the test's own.
type rank struct{}

func (rank) Rank() int    { return 1 }
func (rank) Name() string { return "gogroup test" }

// TestGroup_StopWaitsForWhatRuns: Stop returns only once a spawned goroutine
// and a Run on the caller's goroutine have returned.
func TestGroup_StopWaitsForWhatRuns(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"Spawn", "Run"} {
		synctest.Test(t, func(t *testing.T) {
			var g Group[rank]
			out, stopped := make(chan struct{}), false
			work := func() { <-out }
			if how == "Spawn" {
				g.Spawn(work)
			} else {
				go g.Run(work)
			}
			synctest.Wait()
			go func() {
				g.Stop()
				stopped = true
			}()
			synctest.Wait()
			if stopped {
				t.Errorf("%s: Stop returned while the work was running", how)
			}
			close(out)
			synctest.Wait()
			if !stopped {
				t.Errorf("%s: Stop did not return once the work had", how)
			}
		})
	}
}

// TestGroup_NothingRunsOnceStopped: after Stop, Spawn starts nothing and Run
// runs nothing and says so.
func TestGroup_NothingRunsOnceStopped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var g Group[rank]
		g.Stop()
		ran := make(chan string, 2)
		g.Spawn(func() { ran <- "Spawn" })
		if g.Run(func() { ran <- "Run" }) {
			t.Error("Run on a stopped group returned true")
		}
		synctest.Wait()
		if len(ran) > 0 {
			t.Errorf("%s ran on a stopped group", <-ran)
		}
		g.Stop() // a second one that did not return would be the bubble's deadlock
	})
}

// TestGroup_APanicInRunStillLeaves: a Run whose work panics is no longer
// waited for: the panic goes on up the caller's stack, and Stop returns.
func TestGroup_APanicInRunStillLeaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var g Group[rank]
		func() {
			defer func() { _ = recover() }()
			g.Run(func() { panic("the work") })
		}()
		g.Stop() // waiting on that Run would be the bubble's deadlock
	})
}
