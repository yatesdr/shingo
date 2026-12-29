package main

import (
	"testing"

	"shingoedge/config"
)

// What the Edge mirrors to stderr, which under systemd is the journal.

// edgeSubsystems is every debuglog subsystem the Edge logs under.
var edgeSubsystems = []string{
	"edge_handler", "engine", "heartbeat", "inventory_delta", "kafka", "orders",
	"outbox", "plant_claims", "plc", "protocol", "release", "station_log",
}

// TestLogGate_DefaultMutesThePerTickSubsystems: under the default config the
// per-tick subsystems (outbox, inventory_delta, kafka, and station_log, one
// line a page) stay out of the journal and every other subsystem reaches it
// (config's TestStderrSubsystems_AbsentUsesDefaults tells the journal story).
func TestLogGate_DefaultMutesThePerTickSubsystems(t *testing.T) {
	dbg := mustInitDebugLog(nil)
	defer dbg.Close()
	applyLogGate(dbg, config.Defaults())
	muted := map[string]bool{"outbox": true, "inventory_delta": true, "kafka": true, "station_log": true}
	for _, s := range edgeSubsystems {
		if got := dbg.StderrMirrors(s); got == muted[s] {
			t.Errorf("%s reaches stderr = %t, want %t", s, got, !muted[s])
		}
	}
}
