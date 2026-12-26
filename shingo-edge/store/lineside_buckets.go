package store

// Delegate file: lineside pile persistence lives in store/lineside/. This
// file keeps the *store.DB method surface so callers outside the store do not
// import the sub-package for the common calls.

import (
	"database/sql"

	"shingoedge/store/lineside"
)

// GetLinesideBucket returns one pile by id.
func (db *DB) GetLinesideBucket(id int64) (*lineside.Bucket, error) {
	return lineside.GetByID(db.DB, id)
}

// ListLinesideBuckets returns every pile on a node, active-first.
func (db *DB) ListLinesideBuckets(nodeID int64) ([]lineside.Bucket, error) {
	return lineside.ListForNode(db.DB, nodeID)
}

// CaptureLinesideBucket adds qty to the node's active pile of the payload
// (creating it) and returns the pile's new qty; a stranded row is left as it
// is (lineside.Capture). No production caller: a RELEASE captures through
// CaptureLinesideBuckets, naming its bin; test fixtures make a pile with it.
func (db *DB) CaptureLinesideBucket(nodeID int64, payloadCode string, qty int) (int, error) {
	return lineside.Capture(db.DB, nodeID, 0, payloadCode, qty)
}

// DeleteLinesideBucket removes one pile by id (the admin Clear).
func (db *DB) DeleteLinesideBucket(id int64) error {
	return lineside.DeleteByID(db.DB, id)
}

// StrandLinesidePiles folds every active pile at the process's nodes into
// its stranded row, in one transaction, and runs also (nil for none) on that
// transaction before it commits. See lineside.StrandProcess.
func (db *DB) StrandLinesidePiles(processID int64, also func(tx *sql.Tx) error) ([]lineside.Stranded, error) {
	return lineside.StrandProcess(db.DB, processID, also)
}

// ListLinesidePileKeys returns the Key of every pile row at a live node, for
// the boot resend (lineside.ListKeys).
func (db *DB) ListLinesidePileKeys() ([]lineside.Key, error) {
	return lineside.ListKeys(db.DB)
}

// ListLinesidePileKeysForNode returns the Key of every pile row at the node:
// what a node retire takes with it, read before the delete so each level can
// be sent as 0 after it.
func (db *DB) ListLinesidePileKeysForNode(nodeID int64) ([]lineside.Key, error) {
	return lineside.ListKeysForNode(db.DB, nodeID)
}

// LinesidePileLevel returns the summed qty Core mirrors for one
// (core node, payload, state). See lineside.Level.
func (db *DB) LinesidePileLevel(coreNodeName, payloadCode, state string) (int, error) {
	return lineside.Level(db.DB, coreNodeName, payloadCode, state)
}
