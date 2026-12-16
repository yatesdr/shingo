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

	// SetProcessNodeActiveBinIDAndEpoch writes active_bin_id and
	// active_bin_epoch together. Used by BindActiveBin.
	SetProcessNodeActiveBinIDAndEpoch(processNodeID int64, activeBinID *int64, deltaEpoch int64) error

	// SetProcessNodeRuntimeForLoadIn writes active_claim_id, active_bin_id,
	// active_bin_epoch and remaining_uop_cached in one statement, on ex (a
	// transaction when the bind ends a hold); one naming no bin lands only
	// over the cart read, and it reports whether it landed. Used by
	// ManualLoad.
	SetProcessNodeRuntimeForLoadIn(ex processes.DBTX, read processes.Carrier, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOP int) (bool, error)

	// SetProcessNodeCountFromCoreIn writes Core's count, the claim and Core's
	// stamp for the carrier it names, only while that carrier is bound, and
	// reports whether it landed. Used by CountFromCore, on ex.
	SetProcessNodeCountFromCoreIn(ex processes.DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOP int, by string) (bool, error)

	// SetProcessNodeActiveClaim writes active_claim_id and nothing else.
	// Used by SetClaim.
	SetProcessNodeActiveClaim(processNodeID int64, activeClaimID *int64) error

	// SetProcessNodeRuntimeClaimCountAndEpoch writes claim and count and
	// advances the stamp for the carrier it names, only while that carrier is
	// bound or the seat holds none as read, without touching either bin
	// pointer, and reports whether it landed. Used by SetClaimCountAndEpoch.
	SetProcessNodeRuntimeClaimCountAndEpoch(read processes.Carrier, activeClaimID *int64, remainingUOP int, binID, deltaEpoch int64, by string) (bool, error)

	// BindEmptySlotUnlessDepartedIn binds a carrier into a slot read as
	// empty, refusing in its own WHERE when it is the carrier that last left
	// the slot, arriving at the stamp it left at or an older one. Used by BindStagedUnlessDeparted,
	// on ex (a transaction when the bind drops a seat's pile).
	BindEmptySlotUnlessDepartedIn(ex processes.DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOP int, by string) (bool, error)

	// BindLandingIn is the landing's bind: its refusals are its WHERE. It
	// reports whether it landed, and the seat's active_pull as the bind left
	// it. Used by Land, on ex (a transaction when the landing ends a hold).
	BindLandingIn(ex processes.DBTX, processNodeID int64, l processes.LandingBind) (landed, activePull bool, err error)
}

// bucketStore is the lineside pile surface uop verbs need.
type bucketStore interface {
	// CaptureLinesideBucket adds qty to the node's active pile of the
	// payload (creating it) and returns the pile's new qty. Never touches a
	// stranded row. Used by CaptureToLineside.
	CaptureLinesideBucket(nodeID int64, payloadCode string, qty int) (int, error)

	// CaptureLinesideBuckets adds every part's qty to its active pile and
	// runs inTx, in one transaction. Used by CaptureToLineside when the
	// caller records the capture (CaptureEvent.InTx).
	CaptureLinesideBuckets(nodeID int64, parts map[string]int, inTx func(tx *sql.Tx) error) error

	// ListLinesidePileKeys returns the key of every pile row at a live node.
	// Used by ResendLevels at boot.
	ListLinesidePileKeys() ([]lineside.Key, error)
}
