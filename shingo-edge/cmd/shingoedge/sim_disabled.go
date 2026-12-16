//go:build !sim

package main

import (
	"log"

	"shingo/protocol"
	"shingoedge/backup"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/plc"
	"shingoedge/store"
)

// simGuard in a non-sim build: sim.enabled is a misconfiguration, since a
// production binary contains no sim code, so it refuses loudly rather than
// ignoring the flag.
func simGuard() {
	log.Fatal("[sim] sim.enabled=true but this binary was built without -tags sim; rebuild with -tags sim to use simulation mode")
}

// startSimSubsystems is never reached in a !sim build (simGuard fatals first
// when cfg.Sim.Enabled). It exists only so main.go compiles without the tag.
func startSimSubsystems(eng *engine.Engine, cfg *config.Config, _ plc.WarlinkClient) {}

// simWarlinkClient returns nil in a !sim build, so engine.Config.Warlink stays
// nil and the PLC manager builds the real HTTP client. Defined here only so
// main.go compiles without the sim tag.
func simWarlinkClient(cfg *config.Config) plc.WarlinkClient { return nil }

// simInboundHook is next itself in a production build: the words from Core
// reach the router with nothing in between, and no rig is compiled in
// (shingoedge/simrig is sim-only).
// PIN: TestProductionBuild_TheInboundHookIsTheRouter, TestProductionBuild_NoRigIsCompiledIn
func simInboundHook(_ *config.Config, next func(*protocol.Envelope)) func(*protocol.Envelope) {
	return next
}

// simBackupStorage leaves a production build's backups on the S3 storage its
// config names.
func simBackupStorage(*backup.Service, *config.Config) {}

// openDatabase is the store's own Open in a production build.
func openDatabase(path string) (*store.DB, error) { return store.Open(path) }
