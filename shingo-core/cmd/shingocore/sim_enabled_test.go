//go:build sim

package main

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingocore/config"
	"shingocore/simrig"
)

// TestSimBuild_ThePageFaultIsThePageRig: a sim build with the sim off
// installs no page fault; with it on, the fault is the page rig's, so a rig
// armed over the sim route fails the page it names.
// serial: simrig.Pages, the process's one page rig
func TestSimBuild_ThePageFaultIsThePageRig(t *testing.T) {
	cfg := config.Defaults()
	if simLogPageFault(cfg) != nil {
		t.Fatal("the sim is off and a page fault is installed; want none")
	}
	cfg.Sim.Enabled = true
	fault := simLogPageFault(cfg)
	if fault == nil {
		t.Fatal("the sim is on and no page fault is installed")
	}
	if _, err := simrig.Pages.Arm(simrig.PageSpec{Station: "stn-wire", First: 7}); err != nil {
		t.Fatal(err)
	}
	defer simrig.Pages.Disarm()
	if err := fault("stn-wire", 0, 1); err != nil {
		t.Fatalf("the page at 1 failed: %v; the rig names the page at 7", err)
	}
	if err := fault("stn-wire", 0, 7); err == nil {
		t.Fatal("the page at 7 committed; the rig armed for it should fail it")
	}
}

// TestSimClockBanner_TheClampSlowsTheTickersToo: a fast-forward clock's
// banner, synced or not, says that once it has caught up to wall, Now() and
// every ticker clamp to 1× (clock.SimClock.effectiveNowRate, pin
// TestClampedClockSlowsItsWaitsToo), in the words the Edge's banner uses.
func TestSimClockBanner_TheClampSlowsTheTickersToo(t *testing.T) {
	t.Parallel()
	anchor := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	epoch := anchor.Add(-72 * time.Hour)
	const clamp = "then Now() and every ticker clamp to 1×"
	for _, c := range []struct {
		name       string
		anchorWall time.Time
		mode       clock.SimMode
	}{
		{"synced", anchor, clock.SimSyncedFastForward},
		{"unsynced", time.Time{}, clock.SimUnsyncedFastForward},
	} {
		clk, mode := clock.BuildSimClock(epoch, c.anchorWall, 10, 0)
		if mode != c.mode {
			t.Fatalf("%s: BuildSimClock built mode %v, want %v", c.name, mode, c.mode)
		}
		if banner := simClockBanner(mode, clk, epoch, anchor); !strings.Contains(banner, clamp) {
			t.Errorf("%s: the banner %q does not say %q: a clamped clock paces its tickers at 1× too "+
				"(TestClampedClockSlowsItsWaitsToo); say so, in the same words, in Core's and the Edge's simClockBanner",
				c.name, banner, clamp)
		}
	}
}
