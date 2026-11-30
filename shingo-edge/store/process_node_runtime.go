package store

import (
	"time"

	"shingoedge/store/processes"
)

// EnsureProcessNodeRuntime returns the runtime row for a process_node,
// inserting a fresh row when none exists yet (processes.EnsureRuntime).
func (db *DB) EnsureProcessNodeRuntime(processNodeID int64) (*processes.RuntimeState, error) {
	return processes.EnsureRuntime(db.DB, processNodeID)
}

// GetProcessNodeRuntime returns the runtime row for a process_node.
func (db *DB) GetProcessNodeRuntime(processNodeID int64) (*processes.RuntimeState, error) {
	return processes.GetRuntime(db.DB, processNodeID)
}

// ProcessNodeRuntimes returns the runtime rows for a set of process_nodes in
// one query, keyed by process_node_id, for a node walk. A node with no row is
// absent from the map, where GetProcessNodeRuntime gives sql.ErrNoRows, and
// none is inserted (processes.RuntimesForNodes).
func (db *DB) ProcessNodeRuntimes(processNodeIDs []int64) (map[int64]*processes.RuntimeState, error) {
	return processes.RuntimesForNodes(db.DB, processNodeIDs)
}

// SetProcessNodeRuntime updates the active claim and remaining UOP on a
// runtime row, leaving active_bin_id alone. No production caller; test
// fixtures seed runtime rows with it (processes.SetRuntime).
func (db *DB) SetProcessNodeRuntime(processNodeID int64, activeClaimID *int64, remainingUOP int) error {
	return processes.SetRuntime(db.DB, processNodeID, activeClaimID, remainingUOP)
}

// SetProcessNodeActiveClaim points the runtime row at a claim, leaving the
// count, the pointers and the hold alone. See processes.SetRuntimeClaim.
func (db *DB) SetProcessNodeActiveClaim(processNodeID int64, activeClaimID *int64) error {
	return processes.SetRuntimeClaim(db.DB, processNodeID, activeClaimID)
}

// SetProcessNodeRuntimeClaimCountAndEpoch writes the claim and the count
// and advances the stamp for the carrier the write names, leaving the bin
// pointer alone. The uop Mutator's SetClaimCountAndEpoch calls it for a clear,
// where Core starts the carrier's next life and the carrier stays put.
func (db *DB) SetProcessNodeRuntimeClaimCountAndEpoch(processNodeID int64, activeClaimID *int64, remainingUOP int, binID, deltaEpoch int64) error {
	return processes.SetRuntimeClaimCountAndEpoch(db.DB, processNodeID, activeClaimID, remainingUOP, binID, deltaEpoch)
}

// SetProcessNodeRuntimeWithBin updates active_claim_id, active_bin_id,
// and remaining_uop_cached atomically. No production caller (see
// processes.SetRuntimeWithBin); test fixtures seed runtime rows with it.
func (db *DB) SetProcessNodeRuntimeWithBin(processNodeID int64, activeClaimID, activeBinID *int64, remainingUOP int) error {
	return processes.SetRuntimeWithBin(db.DB, processNodeID, activeClaimID, activeBinID, remainingUOP)
}

// SetProcessNodeActiveBinID writes the active bin pointer alone on a runtime
// row. No production caller (processes.SetActiveBinID): the pickup leaves
// through LeaveProcessNodeAtPickup; test fixtures bind and clear a seat with
// it.
func (db *DB) SetProcessNodeActiveBinID(processNodeID int64, activeBinID *int64) error {
	return processes.SetActiveBinID(db.DB, processNodeID, activeBinID)
}

// ClearProcessNodeActiveBinAndCount clears the bin pointer and zeroes the
// cached count in one statement (processes.ClearActiveBinAndCount). No
// production caller: the carrier-left verb uses ClearProcessNodeCarrier.
func (db *DB) ClearProcessNodeActiveBinAndCount(processNodeID int64) error {
	_, err := processes.ClearActiveBinAndCount(db.DB, processNodeID)
	return err
}

// ClearProcessNodeCarrier is ClearProcessNodeActiveBinAndCount reporting
// whether a carrier was bound before the clear (the carrier-left verb records
// a departure then). See processes.ClearActiveBinAndCount.
func (db *DB) ClearProcessNodeCarrier(processNodeID int64) (wasBound bool, err error) {
	return processes.ClearActiveBinAndCount(db.DB, processNodeID)
}

// ClearProcessNodeCarrierIfBound is ClearProcessNodeCarrier for one named
// carrier, not past a seat bound at a placement stamp newer than endedSeq: see
// processes.ClearActiveBinIfBound.
func (db *DB) ClearProcessNodeCarrierIfBound(processNodeID, binID, endedSeq int64) (cleared bool, err error) {
	return processes.ClearActiveBinIfBound(db.DB, processNodeID, binID, endedSeq)
}

// LeaveProcessNodeAtPickup is the pickup's carrier-left statement
// (processes.LeaveAtPickup).
func (db *DB) LeaveProcessNodeAtPickup(processNodeID, pickupEpoch int64, hold int, holdPart string) error {
	return processes.LeaveAtPickup(db.DB, processNodeID, pickupEpoch, hold, holdPart)
}

// SetProcessNodeActiveBinIDAndEpoch writes the active bin pointer and epoch
// together. Callers: the uop Mutator's BindActiveBin (a loader confirm, with
// the epoch from Core's LoadBin response) and Engine.HandleBinEpochRefresh.
func (db *DB) SetProcessNodeActiveBinIDAndEpoch(processNodeID int64, activeBinID *int64, deltaEpoch int64) error {
	return processes.SetActiveBinIDAndEpoch(db.DB, processNodeID, activeBinID, deltaEpoch)
}

// SetProcessNodeRuntimeWithBinAndEpoch updates active_claim_id,
// active_bin_id, active_bin_epoch, and remaining_uop_cached in one statement
// on the database. The uop Mutator's ManualLoad and BindFromCore use
// SetProcessNodeRuntimeWithBinAndEpochIn.
func (db *DB) SetProcessNodeRuntimeWithBinAndEpoch(processNodeID int64, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOP int) error {
	return processes.SetRuntimeWithBinAndEpoch(db.DB, processNodeID, activeClaimID, activeBinID, deltaEpoch, remainingUOP)
}

// SetProcessNodeRuntimeWithBinAndEpochIn is the same statement on ex, a
// transaction when the bind ends a hold and *sql.DB otherwise.
func (db *DB) SetProcessNodeRuntimeWithBinAndEpochIn(ex processes.DBTX, processNodeID int64, activeClaimID, activeBinID *int64, deltaEpoch int64, remainingUOP int) error {
	return processes.SetRuntimeWithBinAndEpoch(ex, processNodeID, activeClaimID, activeBinID, deltaEpoch, remainingUOP)
}

// BindEmptySlotUnlessDeparted binds binID at deltaEpoch into a slot read as
// empty, unless binID is the bin that last left the slot and deltaEpoch is
// older than the stamp it left with. Reports whether it bound. See
// processes.BindEmptySlotUnlessDeparted.
func (db *DB) BindEmptySlotUnlessDeparted(processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOP int) (bool, error) {
	return processes.BindEmptySlotUnlessDeparted(db.DB, processNodeID, activeClaimID, binID, deltaEpoch, remainingUOP)
}

// BindEmptySlotUnlessDepartedIn is the same statement on ex, a transaction
// when the bind drops a seat's pile and *sql.DB otherwise.
func (db *DB) BindEmptySlotUnlessDepartedIn(ex processes.DBTX, processNodeID int64, activeClaimID *int64, binID, deltaEpoch int64, remainingUOP int) (bool, error) {
	return processes.BindEmptySlotUnlessDeparted(ex, processNodeID, activeClaimID, binID, deltaEpoch, remainingUOP)
}

// BindLandingAt binds the carrier a landing names at the slot, its refusals
// in its WHERE. Reports whether it landed, and the seat's active_pull as the
// bind left it (processes.BindLanding).
func (db *DB) BindLandingAt(processNodeID int64, l processes.LandingBind) (landed, activePull bool, err error) {
	return processes.BindLanding(db.DB, processNodeID, l)
}

// BindLandingIn is BindLandingAt on ex, a transaction when the landing ends a
// hold and *sql.DB otherwise.
func (db *DB) BindLandingIn(ex processes.DBTX, processNodeID int64, l processes.LandingBind) (landed, activePull bool, err error) {
	return processes.BindLanding(ex, processNodeID, l)
}

// SetProcessNodeRuntimeLinesidePayload records the identity of the carrier
// standing at this node, whether that identity could be established at all,
// who asserted it, and when. known is not derivable from payloadCode: a
// carrier known to carry nothing and one nobody could read both spell "", and
// a reader fails open on the first and should not act on the second. Its
// caller is Engine.recordLinesideCarrier, which takes a domain.LinesideCarrier.
func (db *DB) SetProcessNodeRuntimeLinesidePayload(processNodeID int64, payloadCode string, known bool, source string) error {
	return processes.SetRuntimeLinesidePayload(db.DB, processNodeID, payloadCode, known, source)
}

// UpdateProcessNodeRuntimeOrders writes both order pointers on a runtime row,
// nil included, for a caller that decides both slots at once
// (processes.UpdateRuntimeOrders). To set one pointer, use the partial setters
// below: nil here for the slot you are not changing clears it.
func (db *DB) UpdateProcessNodeRuntimeOrders(processNodeID int64, activeOrderID, stagedOrderID *int64) error {
	return processes.UpdateRuntimeOrders(db.DB, processNodeID, activeOrderID, stagedOrderID)
}

// SetProcessNodeRuntimeActiveOrder writes the active order pointer, leaving
// staged alone.
func (db *DB) SetProcessNodeRuntimeActiveOrder(processNodeID int64, activeOrderID *int64) error {
	return processes.SetRuntimeActiveOrder(db.DB, processNodeID, activeOrderID)
}

// SetProcessNodeRuntimeStagedOrder writes the staged order pointer, leaving
// active alone.
func (db *DB) SetProcessNodeRuntimeStagedOrder(processNodeID int64, stagedOrderID *int64) error {
	return processes.SetRuntimeStagedOrder(db.DB, processNodeID, stagedOrderID)
}

// ClearProcessNodeRuntimeOrders drops both order pointers on one node.
func (db *DB) ClearProcessNodeRuntimeOrders(processNodeID int64) error {
	return processes.ClearRuntimeOrders(db.DB, processNodeID)
}

// ClearProcessNodeRuntimeOrderRefs nulls every runtime order pointer that
// references orderID, on whichever node rows hold it.
func (db *DB) ClearProcessNodeRuntimeOrderRefs(orderID int64) error {
	return processes.ClearRuntimeOrderRefs(db.DB, orderID)
}

// UpdateProcessNodeUOP writes the remaining UOP on a runtime row.
func (db *DB) UpdateProcessNodeUOP(processNodeID int64, remainingUOP int) error {
	return processes.UpdateRuntimeUOP(db.DB, processNodeID, remainingUOP)
}

// SetProcessNodeReleaseCount writes the outgoing carrier's count at its
// release, marks it released-empty when the count is 0 or below, and records
// the release (at). See processes.SetRuntimeReleaseCount.
func (db *DB) SetProcessNodeReleaseCount(processNodeID int64, remainingUOP int, at time.Time) error {
	return processes.SetRuntimeReleaseCount(db.DB, processNodeID, remainingUOP, at)
}

// AddPendingUOPDelta seeds a hold of no known part. No production caller: the
// tick path holds through processes.HoldSeatUOP, which records the part; test
// fixtures seed holds with this.
func (db *DB) AddPendingUOPDelta(processNodeID int64, delta int) error {
	return processes.AddPendingUOPDelta(db.DB, processNodeID, delta, "")
}

// SetActivePull marks a node as the active pull point for A/B cycling. The
// PLC tick does not charge a node with an A/B partner whose flag is off; a
// node with no partner is charged either way (processes.SetActivePull).
func (db *DB) SetActivePull(processNodeID int64, active bool) error {
	return processes.SetActivePull(db.DB, processNodeID, active)
}
