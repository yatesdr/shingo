package store

import (
	"database/sql"

	"shingocore/store/bins"
	"shingocore/store/internal/helpers"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// querier is a read that *sql.DB and *sql.Tx both answer.
type querier interface {
	helpers.QueryRower
	helpers.RowsQuerier
}

// KanbanTxReads is the reads the kanban rules take (service.ValidateKanbanTx),
// sent through a caller's transaction: the rules then judge what that
// transaction has written and not yet committed. Each method is *DB's method
// of the same name over the same function, with the transaction for the pool.
// PIN: TestValidateKanbanTx_JudgesTheTransactionsLayout
type KanbanTxReads struct{ tx *sql.Tx }

// KanbanReadsIn reads through tx.
func KanbanReadsIn(tx *sql.Tx) KanbanTxReads { return KanbanTxReads{tx: tx} }

func (r KanbanTxReads) GetNode(id int64) (*nodes.Node, error) { return nodes.Get(r.tx, id) }

func (r KanbanTxReads) ListKanbanSlots(groupNodeID int64) ([]*nodes.Node, error) {
	return nodes.ListSlots(r.tx, groupNodeID)
}

func (r KanbanTxReads) GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error) {
	return effectiveBinTypes(r.tx, nodeID)
}

func (r KanbanTxReads) ListBinTypesForNode(nodeID int64) ([]*bins.BinType, error) {
	return bins.ListTypesForNode(r.tx, nodeID)
}

func (r KanbanTxReads) GetKanban(nodeID int64) (*Kanban, error) { return nodes.GetKanban(r.tx, nodeID) }

func (r KanbanTxReads) ListDeclaredLevels(groupNodeID int64) ([]KanbanLevel, error) {
	return nodes.ListKanbanLevels(r.tx, groupNodeID)
}

func (r KanbanTxReads) ListBinTypes() ([]*bins.BinType, error) { return bins.ListTypes(r.tx) }

func (r KanbanTxReads) ListLoaders() ([]loaders.Loader, error) { return loaders.ListLoaders(r.tx) }

func (r KanbanTxReads) KanbansLevellingAFamilyOn(kanbanNodeID int64, types, supports []int64) ([]KanbanFamilyClash, error) {
	return kanbansLevellingAFamilyOn(r.tx, kanbanNodeID, types, supports)
}
