package plan

import (
	"shingocore/dispatch/binresolver"
	"shingocore/store/nodes"
)

// Reader is the planner's only store type: the reads its parts make, and no
// write. *store.DB satisfies it (dispatch passes one to NewPlanner), nothing in
// this package reaches a writer through it, and the planner-purity depguard
// rule (.golangci.yml) stops the package importing one by another road. It is
// the union of the parts' own read surfaces below, each declared where it is
// used.
type Reader interface {
	FinderDB
	binresolver.Store
	CapacityDB
	LoaderWindowsDB
	SlotBookDB
	DigDB
	ChooseDropDB
	nodes.OverflowReader
	PushDB
	StepNodesDB
}
