package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"shingo/protocol/testutil"
)

// The four YAML shapes of logging.stderr_subsystems, with Core's semantics
// (shingo-core/config/logging_test.go): absent is the defaults, [all] is no
// restriction, [] and null mute the mirror.

func loadYAML(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	testutil.MustNoErr(t, os.WriteFile(path, []byte(body), 0o644), "write config")
	cfg, err := Load(path)
	testutil.MustNoErr(t, err, "Load")
	return cfg
}

// TestStderrSubsystems_AbsentUsesDefaults: with no logging key the default
// allow-list applies, and it leaves out the subsystems that log per tick and
// per flush (outbox, inventory_delta, kafka).
//
// Scar: with nothing restricting the mirror, a Hopkinsville Edge wrote about
// 13,000 journal lines an hour, 82% of them from those subsystems (and the
// since-deleted reporter); journald was the Pi's largest SD writer and rsyslog
// stored every line again.
func TestStderrSubsystems_AbsentUsesDefaults(t *testing.T) {
	cfg := loadYAML(t, "poll_rate: 1s\n")

	got := cfg.Logging.ResolveStderrSubsystems()
	if !reflect.DeepEqual(got, DefaultStderrSubsystems()) {
		t.Fatalf("absent key should fall back to defaults, got %v", got)
	}
	for _, s := range []string{"outbox", "inventory_delta", "kafka"} {
		if slices.Contains(got, s) {
			t.Errorf("%q must be off the default allow-list, got %v", s, got)
		}
	}
}

func TestStderrSubsystems_ExplicitList(t *testing.T) {
	cfg := loadYAML(t, "logging:\n  stderr_subsystems: [plc, outbox]\n")

	if got := cfg.Logging.ResolveStderrSubsystems(); !reflect.DeepEqual(got, []string{"plc", "outbox"}) {
		t.Fatalf("explicit list not honoured, got %v", got)
	}
}

// TestStderrSubsystems_ARetiredNameStillLoads: a shingoedge.yaml written from
// an older example names production_ticks, the tick shipper's subsystem, which
// nothing logs under since the shipper went. It loads, the name inert in the
// allow-list, so an upgrade needs no config edit.
func TestStderrSubsystems_ARetiredNameStillLoads(t *testing.T) {
	cfg := loadYAML(t, "logging:\n  stderr_subsystems: [plc, production_ticks, release]\n")

	want := []string{"plc", "production_ticks", "release"}
	if got := cfg.Logging.ResolveStderrSubsystems(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a list naming a retired subsystem: got %v, want %v", got, want)
	}
}

func TestStderrSubsystems_AllMeansNoRestriction(t *testing.T) {
	cfg := loadYAML(t, "logging:\n  stderr_subsystems: [all]\n")

	if got := cfg.Logging.ResolveStderrSubsystems(); got != nil {
		t.Fatalf(`"all" must resolve to nil (no restriction), got %v`, got)
	}
}

func TestStderrSubsystems_EmptyAndNullMuteTheMirror(t *testing.T) {
	for name, body := range map[string]string{
		"empty list": "logging:\n  stderr_subsystems: []\n",
		"null":       "logging:\n  stderr_subsystems:\n",
	} {
		t.Run(name, func(t *testing.T) {
			got := loadYAML(t, body).Logging.ResolveStderrSubsystems()
			if got == nil {
				t.Fatal("must not resolve to nil — nil means mirror everything")
			}
			if len(got) != 0 {
				t.Fatalf("expected an empty allow-list, got %v", got)
			}
		})
	}
}
