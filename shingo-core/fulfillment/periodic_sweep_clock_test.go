package fulfillment

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"shingo/protocol/clock"
)

// TestPeriodicSweep_FollowsTheSimClock pins that the scanner's periodic sweep is
// paced by protocol/clock, not by the wall: under a 10x sim clock a sweep of
// interval d fires every d/10 of wall time, and under 1x every d. On a plant the
// default clock is the real one, so nothing there changes.
//
// A wait served only by the sweep would read ten times longer in the sim if the
// ticker ran on the wall. The sweep takes clock.Default() when its goroutine
// starts, and the sim backend installs its clock (cmd/shingocore/sim_enabled.go)
// first. Not parallel: it swaps the process default clock and restores it on
// return, before any parallel test in this package runs.
func TestPeriodicSweep_FollowsTheSimClock(t *testing.T) {
	const interval = time.Minute // simulated
	const window = 20 * time.Minute
	for _, tc := range []struct {
		speed float64
		want  int32 // sweeps in the wall window
	}{
		{speed: 10, want: 200},
		{speed: 1, want: 20},
	} {
		synctest.Test(t, func(t *testing.T) {
			prev := clock.Default()
			clock.SetDefault(clock.NewRunningClock(tc.speed))
			defer clock.SetDefault(prev)

			f := newFakeStore()
			var sweeps atomic.Int32
			f.onListQueuedOrders = func() { sweeps.Add(1) }
			s := newTestScanner(t, f)
			s.StartPeriodicSweep(interval)
			time.Sleep(window)
			synctest.Wait()
			s.Stop()

			if got := sweeps.Load(); got != tc.want {
				t.Errorf("at %.0fx a %s sweep fired %d times in %s of wall, want %d — the ticker is not "+
					"following the sim clock", tc.speed, interval, got, window, tc.want)
			}
		})
	}
}

// TestPeriodicSweep_StopWaitsForAPassInFlight: Stop returns only once a sweep
// pass it had started has finished (Engine.Stop calls it).
//
// Scar: Stop once returned at once, and the pass went on against a database the
// engine's caller was about to close, logging through a logger whose owner could
// be gone, which failed a CI run.
func TestPeriodicSweep_StopWaitsForAPassInFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFakeStore()
		release := make(chan struct{})
		letGo := sync.OnceFunc(func() { close(release) })
		defer letGo()
		var passes, finished, stopped atomic.Bool
		f.onListQueuedOrders = func() {
			passes.Store(true)
			<-release
			finished.Store(true)
		}
		s := newTestScanner(t, f)
		s.StartPeriodicSweep(time.Minute)
		time.Sleep(time.Minute)
		synctest.Wait()
		if !passes.Load() {
			t.Fatal("the sweep started no pass at its interval")
		}

		go func() {
			s.Stop()
			stopped.Store(true)
		}()
		time.Sleep(s.stopWait - 1)
		synctest.Wait()
		if stopped.Load() {
			t.Fatal("Stop returned while a sweep pass it had started was still running")
		}
		letGo()
		synctest.Wait()
		if !stopped.Load() || !finished.Load() {
			t.Fatalf("the pass let go: Stop returned %v, the pass finished %v; want both", stopped.Load(), finished.Load())
		}
	})
}
