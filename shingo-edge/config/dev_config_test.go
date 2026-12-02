package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"shingo/protocol/testutil"
)

// TestDevYAMLParses verifies shingoedge.dev.yaml parses with the expected sim
// knobs (and WarLink off in the sim). Unknown keys are silently ignored, so it
// asserts values, which catches a mistyped key.
func TestDevYAMLParses(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "shingoedge.dev.yaml"))
	testutil.MustNoErr(t, err, "load dev config")
	if !cfg.Sim.Enabled {
		t.Error("sim.enabled should be true")
	}
	if cfg.StationUID != "edge1.line1" {
		t.Errorf("station_uid = %q, want edge1.line1", cfg.StationUID)
	}
	if cfg.WarLink.Enabled {
		t.Error("warlink.enabled must be false in sim (sim starts the poller explicitly)")
	}
	if cfg.WarLink.Mode != "poll" {
		t.Errorf("warlink.mode = %q, want poll", cfg.WarLink.Mode)
	}
	// Shape, not census: the dev plant's process count and rates are fixture
	// values it retunes on every rebalance. A typo'd `tick_intervall` leaves
	// TickInterval zero on every process, and this checks every one.
	if len(cfg.Sim.Processes) == 0 {
		t.Fatal("sim.processes is empty — the sim has nothing to tick")
	}
	for i, pr := range cfg.Sim.Processes {
		if pr.PLCName == "" || pr.TagName == "" {
			t.Errorf("process[%d] = %q/%q, want both plc_name and tag_name set", i, pr.PLCName, pr.TagName)
		}
		if pr.TickInterval <= 0 {
			t.Errorf("process[%d] (%s) tick_interval = %v, want positive — a zero here is a mistyped key, not a paused line",
				i, pr.PLCName, pr.TickInterval)
		}
		if pr.UOPPerTick <= 0 {
			t.Errorf("process[%d] (%s) uop_per_tick = %d, want positive", i, pr.PLCName, pr.UOPPerTick)
		}
	}
	// The headless operator must be on: a sim with no operator loads and
	// clears nothing, and every loop in the plant stalls. The delay is a knob,
	// checked only for being set.
	if !cfg.Sim.Operators.Enabled {
		t.Error("sim.operators.enabled must be true — nothing loads or clears without it")
	}
	if cfg.Sim.Operators.LoaderAutoLoad <= 0 {
		t.Errorf("operators.loader_auto_load = %v, want positive", cfg.Sim.Operators.LoaderAutoLoad)
	}
}

// TestSimProcessLineKeys pins the YAML keys a sim process names its line with.
// Unknown keys are silently ignored, so a renamed tag would leave every dev
// config's line at depth 0 with no station and no program change.
func TestSimProcessLineKeys(t *testing.T) {
	var cfg Config
	doc := `
sim:
  processes:
    - plc_name: WELD-6
      tag_name: WELD-6_COUNTER
      station_tag: WELD-6_STATION
      line_depth: 4
      identity_tag: WELD-6_CATID
`
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil || len(cfg.Sim.Processes) != 1 {
		t.Fatalf("unmarshal = %v, %d processes", err, len(cfg.Sim.Processes))
	}
	if p := cfg.Sim.Processes[0]; p.StationTag != "WELD-6_STATION" || p.LineDepth != 4 || p.IdentityTag != "WELD-6_CATID" {
		t.Errorf("process = %+v; want station_tag, line_depth 4 and identity_tag read", p)
	}
}

// TestHysteresisMargin pins the margin: the default (10% of the reorder
// point), the floor for a small or absent reorder point, a configured value,
// and a nonsense one falling back to the floor rather than going negative.
func TestHysteresisMargin(t *testing.T) {
	var cfg Config

	// Default: 10% of the reorder point.
	if got := cfg.HysteresisMargin(50); got != 5 {
		t.Errorf("default margin for reorder_point=50 = %d, want 5", got)
	}
	// Floored at 1. A reorder point of 5 would otherwise get no hysteresis at
	// all — and a small reorder point is exactly what ordinary tick noise
	// crosses back and forth.
	if got := cfg.HysteresisMargin(5); got != MinHysteresisUOP {
		t.Errorf("margin for reorder_point=5 = %d, want the floor %d", got, MinHysteresisUOP)
	}
	// A claim with no reorder point still gets a margin rather than zero.
	if got := cfg.HysteresisMargin(0); got != MinHysteresisUOP {
		t.Errorf("margin for reorder_point=0 = %d, want the floor %d", got, MinHysteresisUOP)
	}

	// Configured: a plant that reports flapping raises it, without a rebuild.
	pct := 40.0
	cfg.Demand.HysteresisPercent = &pct
	if got := cfg.HysteresisMargin(50); got != 20 {
		t.Errorf("configured 40%% margin for reorder_point=50 = %d, want 20", got)
	}

	// A nonsense value falls back to the floor rather than producing a negative
	// margin, which would make the close condition looser than the open one and
	// leave episodes that can never close.
	neg := -5.0
	cfg.Demand.HysteresisPercent = &neg
	if got := cfg.HysteresisMargin(50); got < MinHysteresisUOP {
		t.Errorf("negative configuration produced margin %d — an episode must never be unclosable", got)
	}
}

// TestDefaultsSnapshotIsCurrent renders the shipped defaults (RenderDefaults)
// and compares them with the committed file, naming the regeneration command
// when they differ: a retuned default shows as a changed line. It pins the
// shipped default, not a plant's yaml: a plant's own override touches nothing
// here.
//
// Scar: an engine hysteresis test once pinned 10%; at a margin of 0 it would
// have stayed green while asserting nothing, since the band it checked would
// not exist. A test leaning on a default goes vacuous when it is retuned, and
// this file is the backstop for every default no property test holds.
func TestDefaultsSnapshotIsCurrent(t *testing.T) {
	// DefaultsSnapshotPath is module-root relative; the test runs in config/.
	path := filepath.Join("..", filepath.FromSlash(DefaultsSnapshotPath))
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v\n\nrun `%s` and commit the result", DefaultsSnapshotPath, err, DefaultsRegenCommand)
	}
	want := strings.ReplaceAll(string(committed), "\r\n", "\n")
	got := RenderDefaults()
	if got == want {
		return
	}
	t.Fatalf("the shipped defaults have changed and the snapshot has not — run `%s` and commit it.\n\n"+
		"If this is deliberate, the diff is the point: somebody should be able to ask what depended on the old value.\n\n%s",
		DefaultsRegenCommand, firstDefaultsDiff(want, got))
}

// TestRenderDefaults_IsDeterministicAndRedactsSecrets: the rendering is
// identical run to run, or the staleness test fails on a tree nobody touched.
// Defaults() generates a random session secret, so secrets are redacted, for
// that and because a snapshot that renders them commits them.
func TestRenderDefaults_IsDeterministicAndRedactsSecrets(t *testing.T) {
	first, second := RenderDefaults(), RenderDefaults()
	if first != second {
		t.Fatalf("RenderDefaults is not deterministic:\n%s", firstDefaultsDiff(first, second))
	}
	// Defaults() generates a session secret; it must never reach the file.
	cfg := Defaults()
	if cfg.Web.SessionSecret == "" {
		t.Skip("no generated session secret in this build — nothing to leak")
	}
	if strings.Contains(first, cfg.Web.SessionSecret) {
		t.Error("the generated session secret was rendered into the snapshot — it would be committed to git")
	}
}

func firstDefaultsDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) && i < len(bl); i++ {
		if al[i] != bl[i] {
			return "- committed: " + al[i] + "\n+ built:     " + bl[i]
		}
	}
	if len(al) != len(bl) {
		return "(the two renderings have different lengths: " +
			strconv.Itoa(len(al)) + " vs " + strconv.Itoa(len(bl)) + " lines)"
	}
	return "(identical)"
}

// TestRenderDefaults_Deterministic renders twice and compares, which catches a
// random value, a timestamp and map-iteration order alike, whatever the
// source: a generator that drifts fails the staleness test on a tree nobody
// touched.
func TestRenderDefaults_Deterministic(t *testing.T) {
	first, second := RenderDefaults(), RenderDefaults()
	if first != second {
		t.Fatalf("RenderDefaults is not deterministic — the staleness test would fail forever:\n%s",
			firstDefaultsDiff(first, second))
	}
}

// TestRenderDefaults_NoUnredactedSecrets runs the output scan, the backstop
// behind the struct tag and the name heuristic, over the real rendering.
func TestRenderDefaults_NoUnredactedSecrets(t *testing.T) {
	if bad := ScanForUnredactedSecrets(RenderDefaults()); len(bad) > 0 {
		t.Errorf("credential-shaped values reached the snapshot — these would be committed to git:\n  %s",
			strings.Join(bad, "\n  "))
	}
}

// TestScanForUnredactedSecrets_CatchesALeak: the scan fails on a generated
// secret rendered verbatim, the thing it exists to catch, and does not fire on
// ordinary config.
func TestScanForUnredactedSecrets_CatchesALeak(t *testing.T) {
	leaked := "web.session_secret = d9c7c94ef0d19db0f5be0f88f44494d3456162d74abcafc507d38e2c5d8db10e"
	if bad := ScanForUnredactedSecrets(leaked); len(bad) == 0 {
		t.Error("the scan did not catch a rendered 64-char secret — it would pass anything")
	}
	// And it must not cry wolf on ordinary config.
	ordinary := "backup.s3.region = us-east-1\nmessaging.orders_topic = shingo.orders\nposll_rate = 1s"
	if bad := ScanForUnredactedSecrets(ordinary); len(bad) > 0 {
		t.Errorf("the scan flagged ordinary values, which would make it noise: %v", bad)
	}
}
