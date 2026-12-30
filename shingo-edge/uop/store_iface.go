package uop

import (
	"database/sql"

	"shingoedge/store/lineside"
	"shingoedge/store/processes"
)

// runtimeWriter is the write surface on process_node_runtime_states the verbs
// need, one method per slot-lifecycle verb. *store.DB satisfies it at the
// composition root; uop imports no engine or service package, so a test can
// fake it.
type runtimeWriter interface {
	// LeaveProcessNodeSeat clears the bin pointer and zeroes the cached
	// count in one statement, only while the seat holds the cart l names, and
	// reports whether it left, on ex. Used by LeaveSeat.
	LeaveProcessNodeSeat(ex processes.DBTX, processNodeID int64, l processes.Leave) (left bool, err error)

	// SetProcessNodeCountFromCoreIn writes a number Core set for a bin to its
	// seat, on ex, and reports whether it landed. Used by CountFromCore.
	SetProcessNodeCountFromCoreIn(ex processes.DBTX, c processes.CoreCount) (bool, error)

	// SetProcessNodeActiveClaim writes active_claim_id and nothing else.
	// Used by SetClaim.
	SetProcessNodeActiveClaim(processNodeID int64, activeClaimID *int64) error

	// BindLandingIn is the landing's bind: its refusals are its WHERE. It
	// reports whether it landed, and the seat's active_pull as the bind left
	// it. Used by Land, on ex (a transaction when the landing ends a hold).
	BindLandingIn(ex processes.DBTX, processNodeID int64, l processes.LandingBind) (landed, activePull bool, err error)
}

// bucketStore is the lineside pile surface uop verbs need.
type bucketStore interface {
	// CaptureLinesideBuckets adds every part's qty, off cart (0 for the
	// seat's), to its active pile (creating it; a stranded row is left as it
	// is) and runs inTx (nil for none), in one transaction. Used by
	// CaptureToLineside.
	CaptureLinesideBuckets(nodeID, cart int64, parts map[string]int, inTx func(tx *sql.Tx) error) error

	// ListLinesidePileKeys returns the key of every pile row at a live node.
	// Used by ResendLevels at boot.
	ListLinesidePileKeys() ([]lineside.Key, error)
}
