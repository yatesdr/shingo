package engine

// The release layer's side-effect site: Commit carries out a plan.
// It cannot refuse on policy: a refused plan's refusal is returned before
// anything is touched (commitLeg). What can still fail here is I/O (a flush, a
// write, the outbox), returned in the door's words (release.CommitFailure).
// Its reads serve the effects it was told to perform: the ledger, the seat a
// finalize counts and the claim it declares against, the bin a capture names
// when the order does not, the destination and episode a Material-page
// creation carries. A leg's effects run in the trunk's order: the flip (so no
// tick lands on the departing bin between its count and its clear), the
// produce finalize, then the release.
// PIN: TestReleaseSurfacesStateTheirOrdering

import (
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store"
	storemsg "shingoedge/store/messaging"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// The release disposition types live in shingoedge/uop; the engine names
// them here for its callers.
type (
	ReleaseDisposition     = uop.ReleaseDisposition
	ReleaseDispositionMode = uop.ReleaseDispositionMode
)

const (
	DispositionCaptureLineside  = uop.DispositionCaptureLineside
	DispositionSendPartialBack  = uop.DispositionSendPartialBack
	DispositionReleaseUnderpack = uop.DispositionReleaseUnderpack
)

// emitLogs writes a decision's log lines to their sinks.
func (e *Engine) emitLogs(logs []release.Log) {
	for _, l := range logs {
		switch l.Sink {
		case release.SinkRelease:
			e.logRelease("%s", l.Text)
		case release.SinkEngine:
			e.logFn("%s", l.Text)
		default:
			log.Print(l.Text)
		}
	}
}

// ── A leg ─────────────────────────────────────────────────────────────────

// commitLeg carries out one leg's plan. released reports whether a release
// envelope was queued.
func (e *Engine) commitLeg(act *releaseAct, p release.LegPlan, ll *legLoad) (released bool, err error) {
	e.emitLogs(p.Logs)
	switch p.Verdict {
	case release.Skip:
		return false, nil
	case release.Refuse:
		return false, p.Refusal
	}
	if err := e.applyLeg(act, p, ll); err != nil {
		failed := release.CommitFailure(act.Act, ll.snap, err)
		e.emitLogs(failed.Logs)
		return false, failed.Refusal
	}
	return true, nil
}

func (e *Engine) applyLeg(act *releaseAct, p release.LegPlan, ll *legLoad) error {
	order, disp := ll.order, ll.disp
	if p.Arm == release.ArmPlain {
		// Orders without a process node (threshold replenishment, generic moves) skip the
		// lineside path: Core gets nil remaining_uop and leaves the bin alone.
		// Intentional, and logged so a "the prompt didn't fire" investigation
		// has something to grep for.
		e.logRelease("order=%d disposition=%q — skipping manifest sync: no_process_node",
			order.ID, string(disp.Mode))
		return e.orderMgr.ReleaseOrder(order.ID, nil, disp.CalledBy, ll.echo())
	}
	if p.Flip && !ll.flipped {
		if err := e.commitFlip(ll); err != nil {
			return err
		}
	}
	switch p.Arm {
	case release.ArmNoClaim:
		return e.orderMgr.ReleaseOrder(order.ID, nil, disp.CalledBy, ll.echo())
	case release.ArmDrop:
		if p.Finalize && !ll.finalized {
			if err := e.finalizeDepartingProduce(ll.node, order, byLeg(act, ll)); err != nil {
				return err
			}
		}
		return e.releaseOrderDropFastPath(order.ID, ll.node, ll.runtime, disp, p.Finalize, ll.echo())
	}
	// After the flip: on a sequential press the line is already on the
	// partner, so no tick lands on this bin between its count and its clear.
	if p.Finalize && !ll.finalized {
		if err := e.finalizeDepartingProduce(ll.node, order, byLeg(act, ll)); err != nil {
			return err
		}
	}
	if p.Arm == release.ArmProduce {
		// Produce nodes don't use lineside buckets and carry no count on the
		// release: the ingest is the bin's manifest.
		e.logRelease("order=%d node=%s disposition=%q — skipping manifest sync: produce_role",
			order.ID, ll.node.Name, string(disp.Mode))
		if err := e.orderMgr.ReleaseOrder(order.ID, nil, disp.CalledBy, ll.echo()); err != nil {
			return err
		}
		// U1 AFTER THE RELEASE, NOT BEFORE IT: the side-cycle's premise is "the
		// operator just finished a full bin", so it must not fire for a release
		// that then failed to go out. FROM THE ORDER, NOT THE CLAIM: mid-
		// changeover the claim names the incoming part.
		if p.U1 {
			e.MaybeCreateUnloaderFullIn(order.PayloadCode)
		}
		return nil
	}
	return e.releaseOrderWithFullLineside(order, ll.node, ll.runtime, ll.toClaim, ll.nodeTask, disp, p.SuppressManifest, p.Finalize, ll.echo())
}

// commitFlip moves the line to the partner (the release is the flip): the
// attribution boundary on the partner (flush the outgoing side's residual
// deltas before the new active side starts ticking), the carry of the
// released position's produce hold to the partner (carryFlipBucket), the
// atomic pull-side write, then an immediate level sweep of the position that
// just went dark — the sweep's own decision, taken early for immediacy.
//
// The boundary, the carry and the pull-side write run under countMu (then the
// flush lock, inside the boundary, as everywhere), so no tick lands on either
// seat between the carry and the line moving.
func (e *Engine) commitFlip(ll *legLoad) error {
	node, partner, why := ll.node, ll.partner, ll.snap.Flip.NotReady
	e.countMu.Lock()
	// MarkAttributionBoundary is synchronous — an error means the flush
	// failed, and the pull must not move.
	if sink := e.deltaSink(); sink != nil {
		if err := sink.MarkAttributionBoundary(partner.ID); err != nil {
			e.countMu.Unlock()
			return fmt.Errorf("attribution boundary flush failed: %w", err)
		}
	}
	var orderUUID string
	if ll.order != nil {
		orderUUID = ll.order.UUID
	}
	e.carryFlipBucket(node, partner, orderUUID)
	err := e.writePullSide(partner.ID, node.ID)
	e.countMu.Unlock()
	if err != nil {
		return err
	}
	if why != "" {
		log.Printf("release flip: node %s released — the line is on %s; its parts wait for %s's bin (%s)",
			node.CoreNodeName, partner.CoreNodeName, partner.CoreNodeName, why)
	} else {
		log.Printf("release flip: node %s released — pull side now on partner %s",
			node.CoreNodeName, partner.CoreNodeName)
	}
	e.sweepNodeLevelNow(node.ID)
	return nil
}

// releaseOrderDropFastPath handles the drop-CO release shape. A drop has no
// to-style claim (the new style abandons this node), so the toClaim-based
// bookkeeping doesn't apply, but the operator's disposition still flows to
// Core so the returning bin's manifest reflects the partial count instead of
// arriving empty. finalized: a produce bin's count went to Core as its ingest,
// so the release carries none (the slot's count is already cleared and would
// wipe it). The count write fences the stream as the lineside release's does
// (declareReleaseCount): the generation ends at the lift, not the release, and
// a release declaring 0 marks the seat released-empty in the same statement.
// PIN: TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift, TestPinDropRelease_EmptyIsNotChargedAfter
func (e *Engine) releaseOrderDropFastPath(orderID int64, node *processes.Node, runtime *processes.RuntimeState, disp ReleaseDisposition, finalized bool, echo *int) error {
	// No CaptureToLineside here (no to-style claim to fill buckets against),
	// so resolvedBinID=0: a PULL PARTS LINESIDE shape falls through to the
	// legacy &0 wipe rather than a delta-driven write.
	manifestUOP := computeReleaseRemainingUOP(disp, runtime, 0)
	if finalized {
		manifestUOP = nil
	}
	wireDisposition := buildProtocolDisposition(disp, runtime)
	var fence *protocol.ReleaseFence
	if manifestUOP != nil {
		manifestUOP, fence = e.declareReleaseCount(node, runtime, 0, *manifestUOP, disp, wireDisposition)
	}
	e.logRelease("order=%d node=%s disposition=%q — drop release: passing manifest sync through, skipping toClaim-dependent bookkeeping",
		orderID, node.Name, string(disp.Mode))
	return e.orderMgr.ReleaseOrderWithDisposition(orderID, manifestUOP, wireDisposition, disp.CalledBy, echo, fence)
}

// releaseOrderWithFullLineside is the lineside release: the capture of parts
// pulled to lineside (once per order, through the ledger), the old bin's
// declared count on the seat, the changeover task to "released", the flush,
// and the OrderRelease envelope. finalized: a produce bin finalized at this
// release (a produce press changing over to a consume part); its manifest is
// Core's ingest, so the release carries no count.
//
// isSupply: the supply leg of a two-robot swap; it captures nothing and its
// fresh bin's manifest is not synced.
// PIN: TestReleaseChangeoverWait_SupplyManifestPreserved
func (e *Engine) releaseOrderWithFullLineside(order *storeorders.Order, node *processes.Node, runtime *processes.RuntimeState, toClaim *processes.NodeClaim, nodeTask *processes.NodeTask, disp ReleaseDisposition, isSupply, finalized bool, echo *int) error {
	orderID := order.ID

	// The bin the capture_reduction emit and the manifest-sync fallback name:
	// order.BinID, usually set by Core's OrderDelivered reply; else, for PULL
	// PARTS LINESIDE, the bin the bins table holds at this slot. When neither
	// says, resolvedBinID stays 0 and the legacy-&0 fallback fires, so the bin
	// does not return with its original UOP intact.
	var resolvedBinID int64
	if order.BinID != nil {
		resolvedBinID = *order.BinID
	} else if disp.Mode == uop.DispositionCaptureLineside && len(disp.LinesideCapture) > 0 {
		row, err := e.binsRowAt(node.CoreNodeName)
		switch {
		case err != nil:
			e.logRelease("order=%d node=%s — no bin from the bins table (%s); capture_reduction will skip and manifest-sync fallback will fire",
				orderID, node.Name, binsWhy(err))
		case row.Occupied:
			resolvedBinID = row.BinID
		}
	}

	manifestUOP := computeReleaseRemainingUOP(disp, runtime, resolvedBinID)
	// The protocol disposition rides alongside RemainingUOP for the override
	// audit, built before the supply guard so a supply leg still ships it.
	wireDisposition := buildProtocolDisposition(disp, runtime)

	if manifestUOP != nil && isSupply {
		e.logRelease("order=%d node=%s disposition=%q — skipping manifest sync: supply_bin_guard (two-robot swap)",
			orderID, node.Name, string(disp.Mode))
		manifestUOP = nil
	}
	if finalized {
		manifestUOP = nil
	}

	// The capture: the piles' gain and the bin's capture_reduction, as one
	// verb, against the ORDER's payload (the bin's), not the target claim's.
	if sink := e.deltaSink(); sink != nil {
		var binEpoch int64
		if runtime != nil && runtime.ActiveBinID != nil && *runtime.ActiveBinID == resolvedBinID {
			binEpoch = runtime.ActiveBinEpoch
		}
		// Capture once per order: the capture is the one additive piece of
		// release paperwork, so a repeated release applies what this order has
		// not yet captured (captureOnce), and the ledger row commits in the
		// capture's own transaction. countMu holds the read, the capture and
		// the record as one change to the seat for the lineside report.
		// PIN: TestReleaseLedgerPins
		e.countMu.Lock()
		captureDisp, prior, err := e.captureOnce(order.ID, disp, isSupply)
		if err != nil {
			e.countMu.Unlock()
			return err
		}
		ev := uop.CaptureEvent{
			NodeID:           node.ID,
			CoreNodeName:     node.CoreNodeName,
			Disposition:      captureDisp,
			BinID:            resolvedBinID,
			PayloadCode:      order.PayloadCode,
			BinEpoch:         binEpoch,
			SuppressBinDelta: isSupply,
		}
		if rec, ok := capturedRecord(disp, prior, resolvedBinID, binEpoch, isSupply); ok {
			ev.InTx = func(tx *sql.Tx) error { return store.PutReleaseCapture(tx, order.ID, rec) }
		}
		_, err = sink.CaptureToLineside(ev)
		e.countMu.Unlock()
		if err != nil {
			return err
		}
		e.logCapture(order.ID, disp, captureDisp, prior, resolvedBinID, binEpoch, isSupply)
	}

	// The old bin's count follows what Core was told (declareReleaseCount): a
	// count release charges the bin until the lift, one declaring 0 marks it
	// released-empty in the same statement, and a PULL PARTS LINESIDE that
	// captures the whole bin runs no seat statement (Core zeroes the bin from
	// the capture_reduction), so that bin is charged until the lift.
	// PIN: TestPinR3_ReleasedEmptyIsNotChargedItsStrokesAreLogged
	var fence *protocol.ReleaseFence
	if manifestUOP != nil {
		manifestUOP, fence = e.declareReleaseCount(node, runtime, resolvedBinID, *manifestUOP, disp, wireDisposition)
	}
	if nodeTask != nil {
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskReleased); err != nil {
			e.logRelease("update node task %d to released: %v", nodeTask.ID, err)
		}
	}

	// Flush boundary: the accumulated deltas and pile levels reach the outbox
	// before the OrderRelease envelope.
	if sink := e.deltaSink(); sink != nil {
		sink.Flush()
	}
	return e.orderMgr.ReleaseOrderWithDisposition(orderID, manifestUOP, wireDisposition, disp.CalledBy, echo, fence)
}

func computeReleaseRemainingUOP(disp ReleaseDisposition, runtime *processes.RuntimeState, resolvedBinID int64) *int {
	return uop.ComputeReleaseRemainingUOP(disp, runtime, resolvedBinID)
}

func buildProtocolDisposition(disp ReleaseDisposition, runtime *processes.RuntimeState) *protocol.UOPDisposition {
	return uop.BuildProtocolDisposition(disp, runtime)
}

// ── The ledger: capture ───────────────────────────────────────────────────

// captureOnce returns the disposition the capture step should apply for this
// order: the operator's per-part quantities less what an earlier attempt at
// the same release already captured, floored at zero. prior is what had been
// captured (nil when nothing had), for capturedRecord. A release that carries
// no captures does not read the ledger. Keyed by the order, not the bin: the
// bin a release resolves can differ between attempts.
func (e *Engine) captureOnce(orderID int64, disp ReleaseDisposition, isSupply bool) (ReleaseDisposition, *store.ReleaseCaptureRecord, error) {
	if isSupply || disp.Mode != uop.DispositionCaptureLineside || len(disp.LinesideCapture) == 0 {
		return disp, nil, nil
	}
	prior, err := e.db.GetReleaseCapture(orderID)
	if err != nil {
		return disp, nil, fmt.Errorf("order %d: could not read what this release already captured (%w)", orderID, err)
	}
	if prior == nil {
		return disp, nil, nil
	}
	diff := make(map[string]int, len(disp.LinesideCapture))
	for part, qty := range disp.LinesideCapture {
		if extra := qty - prior.Parts[part]; extra > 0 {
			diff[part] = extra
		}
	}
	out := disp
	out.LinesideCapture = diff
	return out, prior, nil
}

// capturedRecord is what this order will have captured once the capture
// commits — per part, the larger of the earlier record and this attempt — the
// ledger row written in the capture's transaction. ok is false for a release
// that carries no captures, which writes no row.
func capturedRecord(requested ReleaseDisposition, prior *store.ReleaseCaptureRecord, binID, epoch int64, isSupply bool) (store.ReleaseCaptureRecord, bool) {
	if isSupply || requested.Mode != uop.DispositionCaptureLineside || len(requested.LinesideCapture) == 0 {
		return store.ReleaseCaptureRecord{}, false
	}
	merged := map[string]int{}
	if prior != nil {
		for part, qty := range prior.Parts {
			merged[part] = qty
		}
	}
	for part, qty := range requested.LinesideCapture {
		if qty > merged[part] {
			merged[part] = qty
		}
	}
	return store.ReleaseCaptureRecord{BinID: binID, Epoch: epoch, Parts: merged}, true
}

// logCapture says what a capture applied and what it skipped as a repeat.
func (e *Engine) logCapture(orderID int64, requested, applied ReleaseDisposition, prior *store.ReleaseCaptureRecord,
	binID, epoch int64, isSupply bool) {
	if isSupply || requested.Mode != uop.DispositionCaptureLineside || len(requested.LinesideCapture) == 0 {
		return
	}
	parts := make([]string, 0, len(requested.LinesideCapture))
	for part := range requested.LinesideCapture {
		parts = append(parts, part)
	}
	sort.Strings(parts)
	var lines []string
	for _, part := range parts {
		asked, got := requested.LinesideCapture[part], applied.LinesideCapture[part]
		switch {
		case prior == nil:
			lines = append(lines, fmt.Sprintf("%s=%d applied", part, asked))
		case got == 0:
			lines = append(lines, fmt.Sprintf("%s=%d skipped as a repeat (already %d)", part, asked, prior.Parts[part]))
		default:
			lines = append(lines, fmt.Sprintf("%s=%d applied %d (already %d)", part, asked, got, prior.Parts[part]))
		}
	}
	e.logRelease("order=%d bin=%d epoch=%d capture: %s", orderID, binID, epoch, strings.Join(lines, ", "))
}

// ── The ledger: the produce finalize ──────────────────────────────────────

// finalizeDepartingProduce is the one finalize of a produce bin, run at the
// operator's RELEASE of the leg that takes the bin away (every mode, every
// door) and at a changeover's START for a count it locks (lockClearingCount).
// The count splits at that press and, as the operator's declaration, stands
// through a Core refusal; a zero count ships nothing. In order, under countMu:
//   - flush the accumulator, so the last window's ticks reach Core before the
//     ingest bumps the bin's epoch;
//   - queue the ingest: the count, the bin and its epoch, and the departing
//     ORDER's payload (for a changeover evac, the outgoing style's), with no
//     manifest lines; a short strict bin may also declare its pack
//     (declaredFull), but the count itself is not clamped;
//   - clear the slot (carrierLeft), so later ticks hold and replay onto the
//     next bin.
//
// The count is read from the seat under the lock that clears it, not from the
// act's earlier read, so a tick ships or is held for the next bin. Lock order:
// countMu, then the flush lock; the caller holds neither. Once per departing
// order, through the ledger (release_paperwork, kind ingest).
// PIN: TestFinalize_ATickRacingTheReleaseIsCountedOnce, TestReleaseStagedOrders_RetrySkipsSecondIngest
func (e *Engine) finalizeDepartingProduce(node *processes.Node, departing *storeorders.Order, by finalizeBy) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	runtime, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil {
		return fmt.Errorf("node %s: read the seat to finalize its bin: %w", node.Name, err)
	}
	if runtime == nil || runtime.RemainingUOPCached <= 0 {
		e.logFn("produce release: node %s remaining=%d — no release-time manifest to stamp",
			node.Name, runtimeRemaining(runtime))
		return nil
	}
	shipped, err := e.db.ReleaseIngestShipped(departing.ID)
	if err != nil {
		return fmt.Errorf("node %s: %w", node.Name, err)
	}
	if shipped {
		e.logFn("produce release: node %s order %d — its ingest already shipped; not again",
			node.Name, departing.ID)
		return nil
	}
	payload := departing.PayloadCode
	if payload == "" {
		if resident, rerr := e.residentClaim(node, runtime); rerr == nil && resident != nil {
			payload = resident.PayloadCode
		}
	}
	qty := int64(runtime.RemainingUOPCached)
	var binID int64
	if runtime.ActiveBinID != nil {
		binID = *runtime.ActiveBinID
	}
	var declared ordermgr.IngestDeclaration
	if pack := e.declaredFull(node, runtime, by); pack > 0 {
		declared = ordermgr.IngestDeclaration{Qty: int64(pack), CalledBy: by.calledBy, OrderID: departing.UUID}
		how := "within the pack tolerance"
		if by.declareFull {
			how = "RELEASE FULL"
		}
		e.logRelease("order=%d node=%s — counted %d of a strict pack of %d; declared full by %q (%s)",
			departing.ID, node.Name, qty, pack, by.calledBy, how)
	}
	if sink := e.deltaSink(); sink != nil {
		sink.Flush()
	}
	// Quantity is the bin's count: Core writes it to uop_remaining, and what
	// that is in pieces is protocol.ManifestItem's count rule (a bin of one
	// part counts its pieces). The outbox row and its ledger row commit
	// together: a crash between them leaves neither, and the release is
	// retried.
	envelope, msgType, err := e.orderMgr.IngestEnvelope(payload, "", binID, runtime.ActiveBinEpoch, node.CoreNodeName, qty,
		time.Now().UTC().Format(time.RFC3339), declared)
	if err != nil {
		return fmt.Errorf("queue release-time ingest for node %s: %w", node.Name, err)
	}
	if err := e.db.InTx(func(tx *sql.Tx) error {
		if _, err := store.EnqueueOutboxIn(tx, envelope, msgType); err != nil {
			return fmt.Errorf("queue release-time ingest for node %s: %w", node.Name, err)
		}
		return store.MarkReleaseIngestShipped(tx, departing.ID, binID, qty)
	}); err != nil {
		return err
	}
	storemsg.NotifyEnqueued()
	// The count now belongs to the departing bin: clear the slot. The seat's
	// hold is not touched: parts set aside beside the full bin before the
	// release carry to the next delivered cart, and the strokes from here join
	// them, up to one pack (throwAwayPile). Log-only on failure: the ingest
	// already shipped.
	if err := e.carrierLeft(node.ID, node.CoreNodeName); err != nil {
		log.Printf("produce release: clear active bin for node %d: %v", node.ID, err)
	}
	return nil
}

// finalizeBy is what the finalize knows of the act that let the bin go, for
// the declaration: the door, who pressed it, whether the bin leaves on a
// changeover's evac, and the claims the door already read.
type finalizeBy struct {
	origin   release.Origin
	calledBy string
	// changeover: the bin leaves on a changeover's evac (a drop's included),
	// at whatever door. A changeover ships the real count.
	changeover bool
	// claim is the node's claim as a tick resolves it (store.ActiveStyleFirst),
	// when the door read it (the pair door's). nil: declaredFull reads it.
	claim *processes.NodeClaim
	// declareFull: the press was RELEASE FULL, the person declaring the bin
	// full however short its count (NodeClaim.ReleaseFullAt).
	declareFull bool
}

// byLeg is the finalize's account of a leg's act.
func byLeg(act *releaseAct, ll *legLoad) finalizeBy {
	return finalizeBy{origin: act.Origin, calledBy: act.CalledBy,
		changeover: ll.nodeTask != nil || ll.snap.Drop, declareFull: act.declareFull}
}

// declaredFull is the pack a release declares the departing bin full at, or
// 0 for none (the count ships alone). It declares for a station's RELEASE
// (doors 1 and 2, the sim's auto-operator among them) that is not a
// changeover's evac: RELEASE FULL as domain.NodeClaim.ReleaseFullAt says, any
// other as domain.NodeClaim.DeclaresFullAt says, each against the node's claim
// as a tick resolves it and the seat's count as the finalize read it.
func (e *Engine) declaredFull(node *processes.Node, rt *processes.RuntimeState, by finalizeBy) int {
	if (by.origin != release.OriginStationPair && by.origin != release.OriginStationOrder) || by.changeover {
		return 0
	}
	claim := by.claim
	if claim == nil {
		// The door's own claim (the per-order door's toClaim, the seat
		// pointer's) is not the tick's: a tick matches the active style's
		// claim whatever the seat names, so that is the one read.
		claim = requestedClaimAtNode(e.db, node)
	}
	if by.declareFull {
		return claim.ReleaseFullAt(rt.RemainingUOPCached)
	}
	return claim.DeclaresFullAt(rt.RemainingUOPCached)
}

// runtimeRemaining is a nil-safe read for log lines.
func runtimeRemaining(runtime *processes.RuntimeState) int {
	if runtime == nil {
		return 0
	}
	return runtime.RemainingUOPCached
}

// ── Door 1's paperwork ────────────────────────────────────────────────────

// commitPairPaperwork is the pair click's press paperwork: the departing bin
// is finalized FIRST, before either release envelope, whether its legs go on
// this click or hold — the operator's RELEASE is the declaration that the bin
// is full (the held press). A changeover task at the node makes it a
// changeover's evac.
func (e *Engine) commitPairPaperwork(act *releaseAct, p release.PairPlan, pl *pairLoad) error {
	if p.Finalize {
		return e.finalizeDepartingProduce(pl.node, pl.evac, finalizeBy{origin: act.Origin, calledBy: act.CalledBy,
			changeover: pl.task != nil, claim: pl.claim, declareFull: act.declareFull})
	}
	return nil
}

// noteReleaseHeld puts a curtain hold's sentence (the robot goes when the
// curtain clears) on the order, for the board's chip.
func (e *Engine) noteReleaseHeld(orderID int64, sentence string) {
	if err := e.orderMgr.NoteReleaseHeld(orderID, sentence); err != nil {
		e.logFn("release held for order %d (%s) but the note could not be written: %v", orderID, sentence, err)
	}
}

// ── Doors 3 and 4: the creation ───────────────────────────────────────────

// commitMaterial creates the move that carries the node's bin to its outbound
// destination, for a plan that let it go.
func (e *Engine) commitMaterial(p release.MaterialPlan, ml *materialLoad, qty int64, overrideRemainingUOP *int) (*storeorders.Order, error) {
	if p.Verdict == release.Refuse {
		return nil, p.Refusal
	}
	nodeID, node, runtime, claim := ml.nodeID, ml.node, ml.runtime, ml.claim
	// The move is aimed at the claim's outbound and carries the carrier's own
	// part: Core holds the bin and sends a carrier of another part to its own
	// claim's outbound (dispatch's by-contents choice).
	// The operator's count (the Material page's prompt) supersedes the cache.
	var remainingUOP *int
	if overrideRemainingUOP != nil {
		v := *overrideRemainingUOP
		remainingUOP = &v
	} else if runtime.RemainingUOPCached >= 0 {
		v := runtime.RemainingUOPCached
		remainingUOP = &v
	}
	// The release is the return leg of the circle the inbound delivery opened:
	// it joins that cell's episode (cellEpisodeOrigin) rather than minting
	// one. The carrier's OWN payload, when Core has told us what it is.
	order, err := e.orderMgr.CreateMoveOrderWithUOP(&nodeID, qty, claim.CoreNodeName, claim.OutboundDestination,
		string(runtime.LinesidePayloadCode), remainingUOP, claim.AutoConfirm || e.cfg.AutoConfirm(),
		e.cellEpisodeOrigin(node, claim))
	if err != nil {
		return nil, err
	}
	if err := e.db.SetProcessNodeRuntimeActiveOrder(nodeID, &order.ID); err != nil {
		e.logFn("station: update runtime orders for node %d: %v", nodeID, err)
	}
	refreshed, err := e.db.GetOrder(order.ID)
	if err != nil {
		e.logFn("station: re-read order %d after runtime update: %v", order.ID, err)
		return order, nil
	}
	return refreshed, nil
}
