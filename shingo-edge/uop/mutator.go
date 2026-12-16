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
// pile levels, over the narrow store surfaces runtimeWriter and bucketStore. It is not the only writer of the runtime row: the engine writes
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
// (LeaveSeat), so the ticks counted up to the lift ship against the bin
// that was at the slot. The same flush as MarkAttributionBoundary, at a
// different plant event; nodeID is not read and it returns nil.
func (m *Mutator) OnBinPickedUp(nodeID *int64) error {
	_ = nodeID
	m.acc.flush()
	return nil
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
// runtime row, and not the count or the claim. Its caller is
// Engine.bindLoadedCart, once Core has loaded the carrier at the loader;
// deltaEpoch is the bin's load-lifecycle epoch from Core's LoadBin answer,
// the seat's generation (active_bin_epoch).
func (m *Mutator) BindActiveBin(nodeID, binID int64, deltaEpoch int64) error {
	return m.rw.SetProcessNodeActiveBinIDAndEpoch(nodeID, &binID, deltaEpoch)
}

// CountFromCore writes claim, epoch and count as Core states them for binID,
// the carrier Core named, only while it is the one bound; it binds nothing
// (processes.SetCountFromCore). Its caller is the count arm of the engine's
// uop adjustment (Engine.writeCoreCount); the stamp only moves forward. It
// writes no identity: the caller records it through the doorway
// (recordLinesideCarrier). ex is the store, or the transaction of a person's
// count that clears the hold with it. Reports whether it landed.
func (m *Mutator) CountFromCore(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID, deltaEpoch int64, uop int, by string) (bool, error) {
	return m.rw.SetProcessNodeCountFromCoreIn(ex, nodeID, activeClaimID, binID, deltaEpoch, uop, by)
}

// BindStagedUnlessDeparted binds a staged carrier into a slot read as empty,
// from a person's count correction (handler_uop_adjustment.go), unless it is
// the carrier that last left this slot arriving at the stamp it left at or an
// older one — a late correction, or a copy, for a carrier that has moved on. Reports whether it bound. See
// processes.BindEmptySlotUnlessDeparted for the WHERE-clause guard. ex is the
// store, or the transaction of a count that drops the seat's pile with the
// bind.
func (m *Mutator) BindStagedUnlessDeparted(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID, deltaEpoch int64, uop int, by string) (bool, error) {
	return m.rw.BindEmptySlotUnlessDepartedIn(ex, nodeID, activeClaimID, binID, deltaEpoch, uop, by)
}

// LeaveSeat clears the active bin pointer and zeroes the cached count in one
// statement, only while the seat holds the cart l names (processes.LeaveSeat):
// the pointer/count half of "the carrier left", whose callers,
// Engine.leaveSeat and Engine.closeSeatIn, record the identity half. The count
// goes with the bin: a departed carrier's count reads as stock until the next
// carrier lands. The claim and ActiveOrderID (the cell-busy pointer,
// orderWorksTheCell) are left alone. landed is false when the seat no longer
// holds the cart named; wasBound is a cart left, which the engine records as a
// departure. ex is the store, or the produce RELEASE's transaction, which
// closes the cart with the count it ships (processes.Leave.Close).
// PIN: TestArch_CarrierLeavesThroughOneVerb
func (m *Mutator) LeaveSeat(ex processes.DBTX, nodeID int64, l processes.Leave) (landed, wasBound bool, err error) {
	landed, err = m.rw.LeaveProcessNodeSeat(ex, nodeID, l)
	return landed, landed && l.BinID != nil, err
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
// carrier that stays (a clear for reuse bumps the stamp and returns it). It
// lands only while binID, the carrier Core's reply named, is the one bound
// here, or the seat holds no cart as the act read it (read): Core picks the
// carrier from its own view of the node. Its one caller is
// Engine.setSeatCountLocked (a CLEAR, a home clear, the market pull-back's
// auto-clear, an unfenced Record Count), under the count lock. Reports
// whether it landed.
// PIN: TestArch_CarrierLeavesThroughOneVerb
func (m *Mutator) SetClaimCountAndEpoch(read processes.Carrier, activeClaimID *int64, uop int, binID, deltaEpoch int64, by string) (bool, error) {
	return m.rw.SetProcessNodeRuntimeClaimCountAndEpoch(read, activeClaimID, uop, binID, deltaEpoch, by)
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
// active_bin_id rather than leave a stale pointer, and only while the seat
// holds the cart the tap read (read); it reports whether it landed
// (processes.SetRuntimeForLoad). ex is the store, or the transaction of a
// hand load that drops the seat's standing hold with it (a cart no order of
// this Edge's delivered).
func (m *Mutator) ManualLoad(ex processes.DBTX, read processes.Carrier, activeClaimID *int64, binID *int64, deltaEpoch int64, uop int) (bool, error) {
	return m.rw.SetProcessNodeRuntimeForLoadIn(ex, read, activeClaimID, binID, deltaEpoch, uop)
}
