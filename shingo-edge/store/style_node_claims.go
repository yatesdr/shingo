package store

import (
	"database/sql"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// ListStyleNodeClaims returns a style's live claims, retired ones skipped
// (processes.ListClaims).
func (db *DB) ListStyleNodeClaims(styleID int64) ([]processes.NodeClaim, error) {
	return processes.ListClaims(db.DB, styleID)
}

// GetStyleNodeClaim returns a single claim by id, retired or not
// (processes.GetClaim).
func (db *DB) GetStyleNodeClaim(id int64) (*processes.NodeClaim, error) {
	return processes.GetClaim(db.DB, id)
}

// GetStyleNodeClaimByNode returns the live claim at a (style_id,
// core_node_name) pair; a retired one reads as sql.ErrNoRows
// (processes.GetClaimByNode).
func (db *DB) GetStyleNodeClaimByNode(styleID int64, coreNodeName string) (*processes.NodeClaim, error) {
	return processes.GetClaimByNode(db.DB, styleID, coreNodeName)
}

// IsPairedOnDeckNode reports whether coreNodeName is the paired (on-deck)
// position of a live claim on a live style of the process, where a part-number
// stamp is refused (processes.IsPairedOnDeckNode).
func (db *DB) IsPairedOnDeckNode(processID int64, coreNodeName string) (bool, error) {
	return processes.IsPairedOnDeckNode(db.DB, processID, coreNodeName)
}

// UpsertStyleNodeClaim inserts or updates a claim and returns the row id
// (processes.UpsertClaimChecked). The write and the dedicated-spot check share
// one transaction, so a write the check refuses is rolled back. kinds is Core's
// lane set; a leg naming a lane is refused.
func (db *DB) UpsertStyleNodeClaim(kinds domain.CoreNodeKinds, in processes.NodeClaimInput) (int64, error) {
	var id int64
	err := db.Transaction(func(tx *sql.Tx) error {
		var err error
		id, _, err = processes.UpsertClaimChecked(tx, kinds, in)
		return err
	})
	return id, err
}

// DeleteStyleNodeClaim removes a claim by id in one transaction
// (processes.DeleteClaimChecked): refused while it strands a running style's
// bin or keeps a spot open orders still deliver to, and retired rather than
// deleted while a changeover task names it.
func (db *DB) DeleteStyleNodeClaim(id int64) error {
	return db.Transaction(func(tx *sql.Tx) error {
		_, err := processes.DeleteClaimChecked(tx, id)
		return err
	})
}

// No ListBackPositionNames read: the answer is a fold over the claims the
// caller holds, domain.BackPositionNames.

// ListOneWayPairs returns the process's live claims that name an A/B partner
// whose claim does not name them back (processes.ListOneWayPairs).
func (db *DB) ListOneWayPairs(processID int64) ([]processes.OneWayPair, error) {
	return processes.ListOneWayPairs(db.DB, processID)
}
