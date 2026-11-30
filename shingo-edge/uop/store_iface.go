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
	// ClearProcessNodeCarrier clears the bin pointer and zeroes the cached
	// count in one statement, and reports whether a carrier was bound. Used
	// by ClearActiveBin; ClearProcessNodeCarrierIfBound by its one-carrier form.
	ClearProcessNodeCarrier(processNodeID int64) (wasBound bool, err error)
	ClearProcessNodeCarrierIfBound(processNodeID, binID, endedSeq int64) (cleared bool, err error)

	// LeaveProcessNodeAtPickup is the same statement at the robot's pickup,
	// also stamping the lift's generation and adding the ticks after the
	// lift to the hold. Used by LeaveAtPickup.
	LeaveProcessNodeAtPickup(processNodeID, pickupEpoch int64, hold int, holdPart string) error

	// SetProcessNodeActiveBinIDAndEpoch writes active_bin_id and
	// active_bin_epoch together. Used by BindActiveBin.
	SetProcessNodeActiveBinIDAndEpoch(processNodeID int64, activeBinID *int64, deltaEpoch int64) error

	// SetProcessNodeRuntimeWithBinAndEpochIn writes active_claim_id,
	// active_bin_id, active_bin_epoch and remaining_uop_cached in one
	// statement, on ex (a transaction when the bind ends a hold). Used by
	// ManualLoad and BindFromCore.
	SetProcessNodeRuntimeWithBinAndEpochIn(ex processes.DBTX, processNodeID int64, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOP int) error

	// SetProcessNodeActiveClaim writes active_claim_id and nothing else.
	// Used by SetClaim.
	SetProcessNodeActiveClaim(processNodeID int64, activeClaimID *int64) error

	// SetProcessNodeRuntimeClaimCountAndEpoch writes claim and count and
	// advances the stamp for the carrier it names, without touching either
	// bin pointer. Used by SetClaimCountAndEpoch.
	SetProcessNodeRuntimeClaimCountAndEpoch(processNodeID int64, activeClaimID *int64, remainingUOP int, binID, deltaEpoch int64) error

	// BindEmptySlotUnlessDepartedIn binds a carrier into a slot read as
	// empty, refusing in its own WHERE when it is the carrier that last left
	// the slot, arriving at an older stamp. Used by BindStagedUnlessDeparted,
	// on ex (a transaction when the bind drops a seat's pile).
	BindEmptySlotUnlessDepartedIn(ex processes.DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOP int) (bool, error)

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
