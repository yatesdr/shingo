package material

import (
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// Store is the narrow, read-only DB surface the material package depends on,
// declared consumer-side: *store.DB satisfies it structurally, and tests drop a
// hand-rolled fake into any material call to exercise boundary walks and
// movement records without a database. It holds the methods the package calls.
// CMS transactions are persisted by store.DB.CreateCMSTransactions in the engine
// wrapper (engine/cms_transactions.go), not here: material builds records, the
// engine writes and emits them.
type Store interface {
	GetNode(id int64) (*nodes.Node, error)
	// GetNodePropertyOrError, not GetNodeProperty: the boundary walk must be
	// able to tell an untagged node from a failed read. The plain form
	// collapses both to "" and would make a DB hiccup look like "not a
	// boundary", which emits nothing for a real physical move.
	GetNodePropertyOrError(nodeID int64, key string) (string, error)
	GetBin(id int64) (*bins.Bin, error)
	// The payload template. A bin's manifest says which parts it holds; how
	// many of each is decided by the template's lines (postablePerUnit).
	GetPayloadByCode(code string) (*payloads.Payload, error)
	ListPayloadManifest(payloadID int64) ([]*payloads.ManifestItem, error)
}

// Compile-time check that *store.DB satisfies Store. If the store
// package drops or renames one of the methods above, this assertion
// catches it before the build fails somewhere further downstream.
var _ Store = (*store.DB)(nil)
