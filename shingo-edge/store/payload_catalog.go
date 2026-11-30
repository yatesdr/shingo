package store

// payload_catalog.go: the *DB doors onto store/catalog, the payload catalog
// synced from Core (table payload_catalog).

import (
	"shingoedge/store/catalog"
	"shingoedge/store/internal/capacity"
)

// UpsertPayloadCatalog inserts or updates a payload_catalog row.
func (db *DB) UpsertPayloadCatalog(entry *catalog.CatalogEntry) error {
	return catalog.UpsertCatalog(db.DB, entry)
}

// SyncPayloadCatalog upserts the full Core catalog and prunes stale entries
// in one transaction, for the catalog feed (Engine.HandlePayloadCatalog). See
// catalog.SyncCatalog.
func (db *DB) SyncPayloadCatalog(entries []*catalog.CatalogEntry) error {
	return catalog.SyncCatalog(db.DB, entries)
}

// ListPayloadCatalog returns every payload_catalog row sorted by name.
func (db *DB) ListPayloadCatalog() ([]*catalog.CatalogEntry, error) {
	return catalog.ListCatalog(db.DB)
}

// GetPayloadCatalogByCode returns a single payload_catalog row by code.
func (db *DB) GetPayloadCatalogByCode(code string) (*catalog.CatalogEntry, error) {
	return catalog.GetCatalogByCode(db.DB, code)
}

// DeleteStalePayloadCatalogEntries removes local catalog entries whose
// IDs are not in activeIDs. If activeIDs is empty, no entries are
// removed.
func (db *DB) DeleteStalePayloadCatalogEntries(activeIDs []int64) error {
	return catalog.DeleteStaleCatalogEntries(db.DB, activeIDs)
}

// ClaimCapacitySQL is capacity.SQL re-exported at the outer store level.
//
// A claim's UOP capacity is resolved from payload_catalog on read rather than
// stored on the claim (see store/internal/capacity). The claim reads in
// store/processes use the primitive directly; the sim's machine-readiness query
// (engine.SimMachineReady) builds its own SELECT over style_node_claims and
// lives outside store/, which cannot reach an internal package — so it comes
// through here.
func ClaimCapacitySQL(table string) string { return capacity.SQL(table) }
