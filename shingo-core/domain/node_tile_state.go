package domain

// NodeTileState is the summary flags a node's tile renders in the
// nodes-overview UI, each aggregated over the node's bins that are not retired
// (bins.NodeTileStates): HasPayload for a bin with a confirmed manifest,
// HasEmptyBin for one with none or an unconfirmed one, and Claimed, Staged and
// Maintenance from the bins' own state. It is a derived view, not a persisted
// row; store/bins re-exports it as bins.NodeTileState.
type NodeTileState struct {
	HasPayload  bool // bin with a confirmed manifest
	HasEmptyBin bool // bin with no manifest or an unconfirmed one
	Claimed     bool
	Staged      bool
	Maintenance bool // bin in maintenance or flagged
}
