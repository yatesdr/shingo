package uop

import (
	"time"

	"shingo/protocol/types"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// DebugLogFunc is a nil-safe debug logging function (types.DebugLogFunc).
type DebugLogFunc = types.DebugLogFunc

// Mutator is the verb surface (Sink) for the slot-lifecycle writes (the
// active-bin pointer, the cached count, the stamp) and for the accumulator's
// bin deltas and pile levels, over the narrow store surfaces runtimeWriter and
// bucketStore. It is not the only writer of the runtime row: the engine writes
// the order pointers, active_pull, the lineside identity (recordLinesideCarrier),
// the per-tick count and hold (processes.ChargeSeatUOP, HoldSeatUOP), the count
// at release, the record-count fence and the stamp-only epoch refresh. The raw
// pointer, count and stamp setters are called only from the files the pin names.
// PIN: TestArch_ActiveBinPointerWritersAreKnown
type Mutator struct {
	acc     *accumulator
	rw      runtimeWriter
	buckets bucketStore
}

// New constructs a Mutator for the given Edge identity; the caller sets the
// debug log and interval, or leaves the defaults, before Start. rw and buckets
// are the narrow store surfaces, both *store.DB at the composition root. A nil
// one is for a test that calls none of its verbs: a verb that needs it panics.
func New(db *store.DB, stationID string, rw runtimeWriter, buckets bucketStore) *Mutator {
	return &Mutator{
		acc:     newAccumulator(db, stationID),
		rw:      rw,
		buckets: buckets,
	}
}

// SetDebugLog installs a debug logging function. Safe to call before
// Start; not safe to call after.
func (m *Mutator) SetDebugLog(fn DebugLogFunc) {
	m.acc.debugLog = fn
}

// SetInterval overrides the periodic flush cadence (protocol's flush window by
// default); call it before Start. Only tests call it: no config key sets it.
func (m *Mutator) SetInterval(d time.Duration) {
	m.acc.setInterval(d)
}

// Start begins the periodic flush loop.
func (m *Mutator) Start() { m.acc.start() }

// Stop halts the periodic loop and runs one final flush; a second Stop does
// nothing.
func (m *Mutator) Stop() { m.acc.stop() }

// Flush runs one synchronous flush pass. The engine calls it at an order
// release and a loader's load; the other boundaries flush through their verbs.
func (m *Mutator) Flush() { m.acc.flush() }

// OnBinPickedUp flushes at a bin's pickup. Its caller, the engine's
// leaveSeatAtLift, calls it before the seat lets the carrier go
// (LeaveAtPickup), so the ticks counted up to the lift ship against the bin
// that was at the slot. The same flush as MarkAttributionBoundary, at a
// different plant event; nodeID is not read and it returns nil.
func (m *Mutator) OnBinPickedUp(nodeID *int64) error {
	_ = nodeID
	m.acc.flush()
	return nil
}

// TakeAfterLift takes out of the books the windows of (binID, epoch) that
// started at or after liftedAt — the ticks counted after the robot lifted the
// carrier, which Core refuses as after_lift — and returns their signed sum.
// Its caller is the pickup handler, before the pickup's flush, so an unflushed
// window after the lift is never sent. No statement; one outbox read only for
// a lift older than this process.
func (m *Mutator) TakeAfterLift(binID, epoch int64, liftedAt time.Time) (int, error) {
	return m.acc.takeAfterLift(binID, epoch, liftedAt)
}

// LeaveAtPickup is ClearActiveBin for the robot's pickup: the same one
// statement, also stamping the lift's generation as the departed carrier's
// and adding hold ticks (of holdPart) to the seat's hold
// (processes.LeaveAtPickup). Its one caller is Engine.carrierLeftAtPickup.
func (m *Mutator) LeaveAtPickup(nodeID, pickupEpoch int64, hold int, holdPart string) error {
	return m.rw.LeaveProcessNodeAtPickup(nodeID, pickupEpoch, hold, holdPart)
}

// MarkAttributionBoundary flushes, synchronously, before an orchestration
// step changes where ticks attribute. Its caller is the release's commitFlip,
// before writePullSide swaps which side of an A/B pair is active-pull. It
// returns nil (the flush logs a failure and keeps the entry for the next
// flush); a caller should treat an error as "do not make the change". nodeID
// is not read: the flush is global.
func (m *Mutator) MarkAttributionBoundary(nodeID int64) error {
	_ = nodeID
	m.acc.flush()
	return nil
}

// BindActiveBin writes the active bin pointer and epoch on a process node's
// runtime row, and not the count or the claim. Its caller is Engine.afterLoad,
// once Core has loaded the carrier at the loader; deltaEpoch is the bin's
// load-lifecycle epoch from Core's LoadBin answer, which the next BinUOPDelta
// carries.
func (m *Mutator) BindActiveBin(nodeID, binID int64, deltaEpoch int64) error {
	return m.rw.SetProcessNodeActiveBinIDAndEpoch(nodeID, &binID, deltaEpoch)
}

// BindFromCore writes claim, active_bin_id, epoch and count as Core states
// them, for the carrier already bound. Its caller is the count arm of the
// engine's uop adjustment (handler_uop_adjustment.go); the stamp only moves
// forward (the store's epochAssignOnBind). The same statement as ManualLoad,
// named for its plant event. It writes no identity: the caller records it
// through the doorway (recordLinesideCarrier). ex is the store, or the
// transaction of a person's count that clears the hold with it.
func (m *Mutator) BindFromCore(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID *int64, deltaEpoch int64, uop int) error {
	return m.rw.SetProcessNodeRuntimeWithBinAndEpochIn(ex, nodeID, activeClaimID, binID, deltaEpoch, uop)
}

// BindStagedUnlessDeparted binds a staged carrier into a slot read as empty,
// from a person's count correction (handler_uop_adjustment.go), unless it is
// the carrier that last left this slot arriving at an older stamp — a late
// correction for a carrier that has moved on. Reports whether it bound. See
// processes.BindEmptySlotUnlessDeparted for the WHERE-clause guard. ex is the
// store, or the transaction of a count that drops the seat's pile with the
// bind.
func (m *Mutator) BindStagedUnlessDeparted(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID, deltaEpoch int64, uop int) (bool, error) {
	return m.rw.BindEmptySlotUnlessDepartedIn(ex, nodeID, activeClaimID, binID, deltaEpoch, uop)
}

// ClearActiveBin clears the active bin pointer and zeroes the cached count on
// a process node's runtime row, in one statement: the pointer/count half of
// "the carrier left". Its one caller is Engine.carrierLeft, which records the
// identity half through the lineside doorway; uop cannot call into the engine,
// so the verb that composes both lives there. The count goes with the bin: the
// departed carrier's count, held over, reads as stock to every reader until
// the next carrier lands. The claim and ActiveOrderID (the cell-busy pointer,
// freed at terminal or departure: orderWorksTheCell) are left alone. wasBound
// reports whether a carrier was bound before the clear.
// PIN: TestArch_CarrierLeavesThroughOneVerb
func (m *Mutator) ClearActiveBin(nodeID int64) (wasBound bool, err error) {
	return m.rw.ClearProcessNodeCarrier(nodeID)
}

// ClearActiveBinIfBound is ClearActiveBin for one named carrier, in one
// statement: the pointer and the count go only while binID is the one bound,
// and not on a seat bound at a placement stamp newer than endedSeq (0: no
// stamp; processes.ClearActiveBinIfBound). Its one caller is
// Engine.carrierLeftIfBound.
func (m *Mutator) ClearActiveBinIfBound(nodeID, binID, endedSeq int64) (cleared bool, err error) {
	return m.rw.ClearProcessNodeCarrierIfBound(nodeID, binID, endedSeq)
}

// SetClaim points the slot at a claim and writes nothing else: not the count,
// not either bin pointer, not the hold. Its callers are the changeover's claim
// advances: advanceClaimOnRelease, Engine.SwitchNodeToTarget and
// Engine.restoreClaimAdvance. A claim change does not touch the carrier, so a
// count written with it would erase a tick between the caller's read and the
// write.
// PIN: TestPinH_ClaimAdvanceLeavesTheCount, TestPinH_ClaimAdvanceStatementWritesNoCount
func (m *Mutator) SetClaim(nodeID int64, activeClaimID *int64) error {
	return m.rw.SetProcessNodeActiveClaim(nodeID, activeClaimID)
}

// SetClaimCountAndEpoch writes claim and count plus the carrier's new
// generation stamp, and no bin pointer: the shape of a count Core made for a
// carrier that stays (a clear for reuse bumps the stamp and returns it). The
// stamp lands only if binID, the carrier Core's reply named, is the one bound
// here: Core picks the carrier from its own view of the node. Its one caller
// is Engine.setSeatCountLocked (a CLEAR, a home clear, the market pull-back's
// auto-clear, an unfenced Record Count), under the count lock.
// PIN: TestArch_CarrierLeavesThroughOneVerb
func (m *Mutator) SetClaimCountAndEpoch(nodeID int64, activeClaimID *int64, uop int, binID, deltaEpoch int64) error {
	return m.rw.SetProcessNodeRuntimeClaimCountAndEpoch(nodeID, activeClaimID, uop, binID, deltaEpoch)
}

// Land binds the carrier Core placed at the slot: the landing verb. Its one
// caller is Engine.landCarrier. Its refusals are the statement's WHERE
// (processes.BindLanding); it reports whether it landed, and the seat's
// active_pull as the bind left it. A later order.delivered binds nothing, so
// Core's arrival count never overwrites the ticks counted since the landing.
// ex is the store, or the transaction of a landing that ends a hold.
// PIN: TestPinH5_LandingThenDeliveredKeepsTheTicks
func (m *Mutator) Land(ex processes.DBTX, nodeID int64, l processes.LandingBind) (landed, activePull bool, err error) {
	return m.rw.BindLandingIn(ex, nodeID, l)
}

// ManualLoad writes claim, active_bin_id, epoch and count in one statement
// when an operator loads a bin at the seat by hand (Engine.seatManuallyLoadedBin).
// The count and deltaEpoch are Core's, off the LoadBin answer: the number Core
// wrote to its ledger. A nil binID (the answer named no bin) nulls
// active_bin_id rather than leave a stale pointer. ex is the store, or the
// transaction of a hand load that drops the seat's standing hold with it (a
// cart no order of this Edge's delivered).
func (m *Mutator) ManualLoad(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID *int64, deltaEpoch int64, uop int) error {
	return m.rw.SetProcessNodeRuntimeWithBinAndEpochIn(ex, nodeID, activeClaimID, binID, deltaEpoch, uop)
}
