// InventoryDeltaService lives in shingocore/uop (uop/applier.go); this file
// keeps the service package's surface through type aliases and a thin
// constructor, so its callers (engine, messaging, www) import one package.

package service

import (
	"shingocore/store"
	"shingocore/uop"
)

// InventoryDeltaService is an alias for the canonical type in
// shingocore/uop. Re-exported so existing callers continue to work
// without import churn; new code should reference uop.InventoryDeltaService
// directly.
type InventoryDeltaService = uop.InventoryDeltaService

// ErrInventoryDeltaSkipped re-exports the canonical sentinel error
// from uop. Callers comparing via errors.Is keep working unchanged.
var ErrInventoryDeltaSkipped = uop.ErrInventoryDeltaSkipped

// NewInventoryDeltaService wraps uop.NewInventoryDeltaService.
// binManifest may be nil; *BinManifestService satisfies
// uop.ManifestClearer via its ClearForReuseAtTx method.
func NewInventoryDeltaService(db *store.DB, binManifest *BinManifestService) *InventoryDeltaService {
	var clearer uop.ManifestClearer
	if binManifest != nil {
		clearer = binManifest
	}
	return uop.NewInventoryDeltaService(db, clearer)
}
