package store

import (
	"database/sql"
	"time"

	"shingocore/store/internal/helpers"
)

// The placements and the stations' applied rows, re-exported for the service
// layer and the page apply, which cannot import store/internal. Each is a thin
// delegate of its helpers twin, whose comment carries the contract.
type (
	StationApplied = helpers.StationApplied
	MoveIntent     = helpers.MoveIntent
	Moves          = helpers.Moves
	FromNode       = helpers.FromNode
	Placement      = helpers.Placement
	NodePlaced     = helpers.NodePlaced
)

// The writers a placement row names (bin_placements.source).
const (
	PlacedByHandMove = helpers.PlacedByHandMove
	PlacedByMove     = helpers.PlacedByMove
	PlacedByObserved = helpers.PlacedByObserved
	PlacedByReseat   = helpers.PlacedByReseat
)

// LockMovesTx is a move's half of the lock order (helpers.LockMovesTx).
func LockMovesTx(tx *sql.Tx, intents ...MoveIntent) (*Moves, error) {
	return helpers.LockMovesTx(tx, intents...)
}

// LockBinTx locks a bin's row and says where it stands (helpers.LockBinTx).
func LockBinTx(tx *sql.Tx, binID int64) (node, generation int64, err error) {
	return helpers.LockBinTx(tx, binID)
}

// WritePlacementTx writes a move's placement row (helpers.WritePlacementTx).
func WritePlacementTx(tx *sql.Tx, m *Moves, p Placement) error {
	return helpers.WritePlacementTx(tx, m, p)
}

// LockStationForApplyTx is a page apply's half of the lock order
// (helpers.LockStationForApplyTx).
func LockStationForApplyTx(tx *sql.Tx, station string) (StationApplied, error) {
	return helpers.LockStationForApplyTx(tx, station)
}

// SetStationAppliedTx records a page's apply (helpers.SetStationAppliedTx).
func SetStationAppliedTx(tx *sql.Tx, a StationApplied) error {
	return helpers.SetStationAppliedTx(tx, a)
}

// NodePlacedAt is the latest placement at a node (helpers.NodePlacedAt).
func NodePlacedAt(q helpers.QueryRower, node int64) (NodePlaced, error) {
	return helpers.NodePlacedAt(q, node)
}

// NodesPlacedSeq is each node's latest placement stamp but an upgrade's or a
// claim's (helpers.NodesPlacedSeq).
func NodesPlacedSeq(q helpers.RowsQuerier, nodes []int64) (map[int64]int64, error) {
	return helpers.NodesPlacedSeq(q, nodes)
}

// AnotherBroughtSince reports whether a robot has landed another bin at a node
// since a placement stamp (helpers.AnotherBroughtSince).
func (db *DB) AnotherBroughtSince(nodeID, binID, seq int64) (bool, error) {
	return helpers.AnotherBroughtSince(db.DB, nodeID, binID, seq)
}

// PurgeOldPlacements is the placements' retention (helpers.PurgeOldPlacements).
func (db *DB) PurgeOldPlacements(keepDays int, now time.Time) (int64, error) {
	return helpers.PurgeOldPlacements(db.DB, keepDays, now)
}
