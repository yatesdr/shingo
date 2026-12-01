package main

import (
	"os"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/plantspec"
)

func boolp(b bool) *bool { return &b }

// fixturePlant: one press making PANEL-LH, two welds consuming it (WELD-1, WELD-3),
// each also producing ASSY-X — and WELD-3's ASSY-X output is an A/B pair. The A/B
// pair is the trap: the parked side (active_pull=false) must NOT add a second
// produce rate, or ASSY-X reads 18/min instead of 12.
func fixturePlant() *plantspec.Plant {
	return &plantspec.Plant{
		Payloads: []plantspec.Payload{
			{Code: "PANEL-LH", UOPCapacity: 30},
			{Code: "ASSY-X", UOPCapacity: 20},
		},
		Processes: []plantspec.Process{
			{Name: "PRESS-1", ActiveStyle: "P1"},
			{Name: "WELD-1", ActiveStyle: "W1"},
			{Name: "WELD-3", ActiveStyle: "W3"},
		},
		Styles: []plantspec.Style{
			{Name: "P1", Process: "PRESS-1", Payload: "PANEL-LH"},
			{Name: "W1", Process: "WELD-1", Payload: "ASSY-X"},
			{Name: "W3", Process: "WELD-3", Payload: "ASSY-X"},
		},
		Claims: []plantspec.Claim{
			{CoreNode: "PLN1", Style: "P1", Role: "produce", Payload: "PANEL-LH"},
			{CoreNode: "ALN1", Style: "W1", Role: "consume", Payload: "PANEL-LH"},
			{CoreNode: "ALN2", Style: "W1", Role: "produce", Payload: "ASSY-X"},
			{CoreNode: "ALN6", Style: "W3", Role: "consume", Payload: "PANEL-LH"},
			// A/B produce pair: ALN7 active (default), ALN8 parked.
			{CoreNode: "ALN7", Style: "W3", Role: "produce", Payload: "ASSY-X", PairedCoreNode: "ALN8"},
			{CoreNode: "ALN8", Style: "W3", Role: "produce", Payload: "ASSY-X", PairedCoreNode: "ALN7", ActivePull: boolp(false)},
		},
	}
}

func TestWalkClaims_RatesAndABCountedOnce(t *testing.T) {
	rate := map[string]float64{"PRESS-1": 12, "WELD-1": 6, "WELD-3": 6}
	flows := walkClaims(fixturePlant(), rate)

	// PANEL-LH: 1 press @12 vs 2 welds @6 each = balanced.
	if got := flows["PANEL-LH"].produce; got != 12 {
		t.Errorf("PANEL-LH produce = %v, want 12", got)
	}
	if got := flows["PANEL-LH"].consume; got != 12 {
		t.Errorf("PANEL-LH consume = %v, want 12 (WELD-1 + WELD-3)", got)
	}
	// ASSY-X: WELD-1 produce 6 + WELD-3 A/B produce counted ONCE (6), not twice (12).
	if got := flows["ASSY-X"].produce; got != 12 {
		t.Errorf("ASSY-X produce = %v, want 12 (A/B parked side must not double-count)", got)
	}
}

func TestSolveDerivesPressFromLineRate(t *testing.T) {
	rate := solveRates(fixturePlant(), 6.0)
	// PRESS-1 feeds two 6/min consumers → must be derived to 12/min.
	if got := rate["PRESS-1"]; got != 12 {
		t.Errorf("solved PRESS-1 = %v/min, want 12 (2 consumers × 6)", got)
	}
	// The welds stay anchored at the line rate.
	if got := rate["WELD-1"]; got != 6 {
		t.Errorf("solved WELD-1 = %v/min, want 6 (anchor)", got)
	}
}

func TestVerdicts(t *testing.T) {
	cases := []struct {
		name string
		f    flow
		want string
	}{
		{"balanced", flow{produce: 12, consume: 12, bufferUOP: 120}, "BALANCED"},
		{"starve", flow{produce: 6, consume: 12, bufferUOP: 90}, "STARVE"},
		{"overfill", flow{produce: 12, consume: 6}, "OVERFILL"},
		{"no-source", flow{consume: 6}, "NO-SOURCE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, _, _ := c.f.verdict(0, 0); got != c.want {
				t.Errorf("verdict = %q, want %q", got, c.want)
			}
		})
	}
}

// TestLoadEdge_SeveralFilesTickTogether: a plant on two Edges is rated on both
// Edges' processes, and the cadence is the first file's. RED while -edge read
// one file, so a process on the second Edge had no rate at all.
func TestLoadEdge_SeveralFilesTickTogether(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one.yaml"), filepath.Join(dir, "two.yaml")
	for path, body := range map[string]string{
		one: "sim:\n  processes:\n    - {plc_name: A, tag_name: A_C, tick_interval: 10s, uop_per_tick: 1}\n  operators:\n    loader_auto_load: 5s\n",
		two: "sim:\n  processes:\n    - {plc_name: B, tag_name: B_C, tick_interval: 30s, uop_per_tick: 1}\n  operators:\n    loader_auto_load: 30s\n",
	} {
		testutil.MustNoErr(t, os.WriteFile(path, []byte(body), 0o600), "")
	}
	edge, err := loadEdge(one + "," + two)
	testutil.MustNoErr(t, err, "load")
	rate := edgeRates(edge)
	if rate["A"] != 6 || rate["B"] != 2 {
		t.Errorf("rates = %v, want A 6/min and B 2/min", rate)
	}
	if edge.Sim.Operators.LoaderAutoLoad != "5s" {
		t.Errorf("loader cadence = %q, want the first file's 5s", edge.Sim.Operators.LoaderAutoLoad)
	}
}

// TestProcessRates_APLCNamedForTheMachineRatesItsProcess: the claims are walked
// by process, and a process takes the rate of the PLC its reporting point names.
// RED while the rate map was keyed by PLC alone: LINE-2, counted by PRESS-10,
// read as never ticking and its parts as consumed by nothing.
func TestProcessRates_APLCNamedForTheMachineRatesItsProcess(t *testing.T) {
	t.Parallel()
	p := &plantspec.Plant{
		Styles:          []plantspec.Style{{Name: "L2-A", Process: "LINE-2"}, {Name: "P1", Process: "PRESS-1"}},
		ReportingPoints: []plantspec.ReportingPoint{{PLCName: "PRESS-10", TagName: "C", Style: "L2-A"}, {PLCName: "PRESS-1", TagName: "C1", Style: "P1"}},
	}
	rate := processRates(p, map[string]float64{"PRESS-10": 2, "PRESS-1": 3})
	if rate["LINE-2"] != 2 || rate["PRESS-1"] != 3 || rate["PRESS-10"] != 2 {
		t.Errorf("rates = %v, want LINE-2 at PRESS-10's 2/min and PRESS-1 at its own 3", rate)
	}
}

// TestVerdict_ATickConsumerAndAnUnloaderAreContested pins the arm for a payload
// a press makes, a weld consumes and an unloader also drains: the verdict is an
// unhealthy CONTESTED, not the press-versus-weld parity, and the consume side
// prints the unloader beside the weld. The fixture's press out-makes the weld,
// the shape that read OVERFILL when the unloader was left out.
//
// Scar: on a demo plant whose two unloaders each out-took their press, the
// check reported one payload OVERFILL and the other BALANCED, and the table
// printed only the weld on the consume side, so the drain that took four times
// the weld's carriers was on no line.
func TestVerdict_ATickConsumerAndAnUnloaderAreContested(t *testing.T) {
	t.Parallel()
	f := flow{produce: 12, consume: 4, producers: []string{"PRESS-1"},
		consumers: []string{"WELD-1"}, unloaders: []string{"UNLOADER-B"}}
	if got, healthy, _ := f.verdict(12, 12); got != "CONTESTED" || healthy {
		t.Errorf("verdict = %s (healthy %v), want an unhealthy CONTESTED", got, healthy)
	}
	if got := sideStr(f.consume, f.consumers, f.unloaders, "drain"); got != "4 (WELD-1) + drain (UNLOADER-B)" {
		t.Errorf("consume side = %q, want the weld and the unloader both on it", got)
	}
}

// TestVerdict_ALoaderForAnIdleStylesPartIsIdle: a loader whose part only a style
// not running consumes waits on its threshold; that is not a part with no drain.
// RED while it read NO-DRAIN, and a two-style cell's alternate loader failed the plant.
func TestVerdict_ALoaderForAnIdleStylesPartIsIdle(t *testing.T) {
	t.Parallel()
	idle := flow{loaders: []string{"LOADER-MIRROR-R"}, idle: []string{"WELD-6"}}
	if got, healthy, _ := idle.verdict(12, 12); got != "IDLE" || !healthy {
		t.Errorf("verdict = %s (healthy %v), want a healthy IDLE", got, healthy)
	}
	stray := flow{loaders: []string{"LOADER-X"}}
	if got, healthy, _ := stray.verdict(12, 12); got != "NO-DRAIN" || healthy {
		t.Errorf("a loader nothing consumes under any style = %s (healthy %v), want NO-DRAIN", got, healthy)
	}
}
