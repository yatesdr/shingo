// Package testharness exposes Core test fixtures across module boundaries:
// the integration module (shingo/integration) cannot import shingo-core's
// internal/testdb, so this package re-exports what the integration harness
// needs. Production code should not import it: it pulls in testcontainers and
// the Postgres driver. A cross-module caller imports it as
//
//	import coreharness "shingocore/testharness"
//
// and calls coreharness.OpenDB(t) and the rest as a Core internal test would.
package testharness

import (
	"testing"

	"shingocore/config"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// OpenDB starts (or reuses, via sync.Once) the shared Postgres
// testcontainer and returns a *store.DB connected to a fresh database.
// Skips the test cleanly when Docker isn't available. Mirrors
// internal/testdb.Open exactly — see that doc for details.
func OpenDB(t *testing.T) *store.DB {
	t.Helper()
	return testdb.Open(t)
}

// OpenDBWithConfig is OpenDB plus the config that reaches the same database,
// for a test that migrates it down and opens it again (store.MigrateDown,
// store.Open). Mirrors internal/testdb.OpenWithConfig.
func OpenDBWithConfig(t *testing.T) (*store.DB, *config.DatabaseConfig) {
	t.Helper()
	return testdb.OpenWithConfig(t)
}

// MigrateDownThrough mirrors internal/testdb.MigrateDownThrough: `migrate
// down` on the database cfg names for every version from its newest down to
// version, newest first.
func MigrateDownThrough(cfg *config.DatabaseConfig, version int) error {
	return testdb.MigrateDownThrough(cfg, version)
}

// StandardData mirrors internal/testdb.StandardData. Re-exported so
// cross-module callers don't need to know the wrapped type.
type StandardData = testdb.StandardData

// SetupStandardData creates the standard fixture: one storage node
// (STORAGE-A1, zone A), one line node (LINE1-IN), one payload (PART-A),
// one bin type (DEFAULT). Used by integration tests that don't need a
// custom fixture.
func SetupStandardData(t *testing.T, db *store.DB) *StandardData {
	t.Helper()
	return testdb.SetupStandardData(t, db)
}

// CreateBinAtNode seeds a confirmed-manifest bin at a given node, ready
// to be claimed and dispatched. Wraps the internal testdb helper.
func CreateBinAtNode(t *testing.T, db *store.DB, payloadCode string, nodeID int64, label string) *bins.Bin {
	t.Helper()
	return testdb.CreateBinAtNode(t, db, payloadCode, nodeID, label)
}

// ClaimBinForTest reserves then claims binID for orderID via the production
// reserve→claim→confirm path (a bare db.ClaimBin fails the demoted-CAS seatbelt,
// which requires a pending reservation). orderID must reference a real order.
// Wraps the internal testdb helper so cross-module integration scenarios can
// establish a claimed-bin precondition without importing internal/testdb.
func ClaimBinForTest(t *testing.T, db *store.DB, binID, orderID int64) {
	t.Helper()
	testdb.ClaimBinForTest(t, db, binID, orderID)
}

// MirrorBeforeOneStation runs mirror as Core mirrored a report before one
// node, one station, so the double claim it leaves is one an upgraded plant
// carries. Wraps the internal testdb helper.
func MirrorBeforeOneStation(t *testing.T, db *store.DB, holder string, mirror func()) {
	t.Helper()
	testdb.MirrorBeforeOneStation(t, db, holder, mirror)
}

// NewTrackingBackend returns the fleet.Backend stub that records every fleet
// call (create, release, cancel) for assertion. All calls succeed.
func NewTrackingBackend() *testdb.MockTrackingBackend {
	return testdb.NewTrackingBackend()
}

// (Envelope helper not re-exported — tests build their own via
// protocol.NewEnvelope so the src/dst addresses are explicit at the
// scenario site.)

// Re-export the underlying types so callers don't import store/{bins,nodes,payloads}
// transitively just to declare variables. These aliases keep the harness API surface
// self-contained.
type (
	Node    = nodes.Node
	Payload = payloads.Payload
)
