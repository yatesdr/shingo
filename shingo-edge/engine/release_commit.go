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
	"cmp"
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
	"shingoedge/store/stationlog"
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
	if p.CountNotApplied != "" {
		e.noteRelease(ll.order.ID, p.CountNotApplied)
	}
	return true, nil
}

// applyLeg releases the leg as its plan says. A count the plan did not apply
// (LegPlan.CountNotApplied) is dropped here, so the leg goes with none.
func (e *Engine) applyLeg(act *releaseAct, p release.LegPlan, ll *legLoad) error {
	order, disp := ll.order, ll.disp
	if p.CountNotApplied != "" {
		disp = ReleaseDisposition{CalledBy: disp.CalledBy}
	}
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
			if err := e.finalizeDepartingProduce(ll.node, order, byAct(act)); err != nil {
				return err
			}
		}
		return e.releaseOrderDropFastPath(order.ID, ll.node, ll.runtime, disp, p.Finalize, ll.echo())
	}
	// After the flip: on a sequential press the line is already on the
	// partner, so no tick lands on this bin between its count and its clear.
	if p.Finalize && !ll.finalized {
		if err := e.finalizeDepartingProduce(ll.node, order, byAct(act)); err != nil {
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
	var err error
	underCount(e, func() {
		// MarkAttributionBoundary is synchronous — an error means the flush
		// failed, and the pull must not move.
		if sink := e.deltaSink(); sink != nil {
			if err = sink.MarkAttributionBoundary(partner.ID); err != nil {
				err = fmt.Errorf("attribution boundary flush failed: %w", err)
				return
			}
		}
		e.carryFlipBucket(node, partner)
		err = e.writePullSide(partner.ID, node.ID)
	})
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
// wipe it). The count is written as the lineside release's is
// (declareReleaseCount), at its RELEASE row: the cart is charged until its
// lift.
// PIN: TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift
func (e *Engine) releaseOrderDropFastPath(orderID int64, node *processes.Node, runtime *processes.RuntimeState, disp ReleaseDisposition, finalized bool, echo *int) error {
	// No CaptureToLineside here (no to-style claim to fill buckets against),
	// so resolvedBinID=0: a PULL PARTS LINESIDE shape falls through to the
	// legacy &0 wipe rather than a delta-driven write.
	manifestUOP := computeReleaseRemainingUOP(disp, runtime, 0)
	if finalized {
		manifestUOP = nil
	}
	wireDisposition := buildProtocolDisposition(disp, runtime)
	if manifestUOP != nil {
		manifestUOP = e.declareReleaseCount(orderID, node, runtime, 0, *manifestUOP, disp, wireDisposition)
	}
	e.logRelease("order=%d node=%s disposition=%q — drop release: passing manifest sync through, skipping toClaim-dependent bookkeeping",
		orderID, node.Name, string(disp.Mode))
	return e.orderMgr.ReleaseOrderWithDisposition(orderID, manifestUOP, wireDisposition, disp.CalledBy, echo)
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
	// order.BinID (Core's OrderDelivered); else, for PULL PARTS LINESIDE, the
	// bin the bins table holds at this slot, or the one this release's capture
	// recorded while the table cannot answer (recordedCart). When none says,
	// the legacy-&0 fallback fires, so the bin does not return full.
	var resolvedBinID int64
	var recorded *store.ReleaseCaptureRecord
	if order.BinID != nil {
		resolvedBinID = *order.BinID
	} else if disp.Mode == uop.DispositionCaptureLineside && len(disp.LinesideCapture) > 0 {
		row, err := e.binsRowAt(node.CoreNodeName)
		switch {
		case err != nil:
			rec, rerr := e.recordedCart(orderID, isSupply)
			if rerr != nil {
				return rerr
			}
			if rec != nil {
				recorded, resolvedBinID = rec, rec.BinID
				e.logRelease("order=%d node=%s — no bin from the bins table (%s); naming bin %d, the cart this release captured against",
					orderID, node.Name, binsWhy(err), rec.BinID)
				break
			}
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
		switch {
		case recorded != nil:
			binEpoch = recorded.Epoch
		case runtime != nil && runtime.ActiveBinID != nil && *runtime.ActiveBinID == resolvedBinID:
			binEpoch = runtime.ActiveBinEpoch
		}
		// Capture once per order: the capture is the one additive piece of
		// release paperwork, so a repeated release applies what this order has
		// not yet captured (captureOnce), and the ledger row commits in the
		// capture's own transaction. countMu holds the read, the capture and
		// the record as one change to the seat for the lineside report.
		// PIN: TestReleaseLedgerPins
		var captureDisp ReleaseDisposition
		var prior *store.ReleaseCaptureRecord
		var err error
		underCount(e, func() {
			if captureDisp, prior, err = e.captureOnce(order.ID, disp, isSupply); err != nil {
				return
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
		})
		if err != nil {
			return err
		}
		e.logCapture(order.ID, disp, captureDisp, prior, resolvedBinID, binEpoch, isSupply)
	}

	// The old bin's count follows what Core was told (declareReleaseCount): a
	// release, at any count, charges the bin until the lift, and a PULL PARTS
	// LINESIDE that captures the whole bin runs no seat statement (Core zeroes
	// the bin from the release's capture row), so that bin is charged until
	// the lift too.
	if manifestUOP != nil {
		manifestUOP = e.declareReleaseCount(orderID, node, runtime, resolvedBinID, *manifestUOP, disp, wireDisposition)
	}
	if nodeTask != nil {
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskReleased); err != nil {
			e.logRelease("update node task %d to released: %v", nodeTask.ID, err)
		}
	}

	// Flush boundary: the pile levels reach the outbox before the
	// OrderRelease envelope.
	if sink := e.deltaSink(); sink != nil {
		sink.Flush()
	}
	return e.orderMgr.ReleaseOrderWithDisposition(orderID, manifestUOP, wireDisposition, disp.CalledBy, echo)
}

func computeReleaseRemainingUOP(disp ReleaseDisposition, runtime *processes.RuntimeState, resolvedBinID int64) *int {
	return uop.ComputeReleaseRemainingUOP(disp, runtime, resolvedBinID)
}

func buildProtocolDisposition(disp ReleaseDisposition, runtime *processes.RuntimeState) *protocol.UOPDisposition {
	return uop.BuildProtocolDisposition(disp, runtime)
}

// ── The ledger: capture ───────────────────────────────────────────────────

// recordedCart is the cart a release names while the bins table cannot answer
// for its slot (an Edge restarted before Core's snapshot, for one) and Core's
// word names none: the bin its own capture recorded when it was first sent,
// the cart it was meant for. So a release re-sent (Core staged its leg again
// at the same wait) declares what its first send declared, writes no count to
// the seat, and its paperwork keeps naming that cart. nil when the release has
// captured nothing yet or captured against no bin: it takes the legacy &0.
// PIN: TestVersionedRelease_ARestageAfterARestartResendsForTheCartItCaptured
func (e *Engine) recordedCart(orderID int64, isSupply bool) (*store.ReleaseCaptureRecord, error) {
	if isSupply {
		return nil, nil
	}
	rec, err := e.db.GetReleaseCapture(orderID)
	if err != nil {
		return nil, fmt.Errorf("order %d: could not read the bin this release captured against (%w)", orderID, err)
	}
	if rec == nil || rec.BinID == 0 {
		return nil, nil
	}
	return rec, nil
}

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
//   - in one transaction, close the seat (closeSeatIn): the pointer and the
//     count go, so later ticks hold and replay onto the next bin, and the
//     seat keeps the cart closed until it leaves;
//   - and queue the ingest: the count, the bin and its epoch, the departing
//     ORDER's payload (for a changeover evac, the outgoing style's), with no
//     manifest lines, and the station log's head after the close as the row
//     the count was read at; a short strict bin may also declare its pack
//     (declaredFull), but the count itself is not clamped.
//
// The count is read from the seat, and the presses that wait there (pressedCount),
// under the lock that clears it, not from the act's earlier read, so a tick ships or
// is held for the next bin. Lock order: countMu, then the flush lock; the caller holds
// neither. Once per departing order, through the ledger (release_paperwork, ingest).
// PIN: TestFinalize_ATickRacingTheReleaseIsCountedOnce, TestReleaseStagedOrders_RetrySkipsSecondIngest
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
// PIN: TestFinalize_TheIngestIsAnchoredAtTheRowThatClosedTheSeat
func (e *Engine) finalizeDepartingProduce(node *processes.Node, departing *storeorders.Order, by finalizeBy) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	runtime, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil {
		return fmt.Errorf("node %s: read the seat to finalize its bin: %w", node.Name, err)
	}
	pressed, err := pressedCount(e, e.db.DB, node, runtime)
	if err != nil {
		return err
	}
	if pressed != nil {
		runtime.RemainingUOPCached = *pressed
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
	row, err := e.declaredFull(node, runtime, departing.ID, by)
	if err != nil {
		return fmt.Errorf("node %s: %w", node.Name, err)
	}
	if pack := row.Declared; pack > 0 {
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
	// part counts its pieces). The seat's close, the outbox row and its
	// ledger row commit together: a crash between them leaves none, and the
	// release is retried.
	producedAt := time.Now().UTC().Format(time.RFC3339)
	refused := false
	if err := e.db.Transaction(func(tx *sql.Tx) error {
		// The count now belongs to the departing bin: the seat closes it. Its
		// hold stays: parts set aside before the release carry to the next
		// cart, and the strokes from here join them, up to one pack
		// (throwAwayPile). A seat that bound another cart since keeps it.
		var err error
		if refused, err = e.closeSeatIn(tx, node.ID, runtime.ActiveBinID, row); err != nil {
			return fmt.Errorf("close the seat of node %s: %w", node.Name, err)
		}
		// The count was read under countMu, which every draw is written
		// under: the log's head after the close is the row it was read at.
		at, err := stationlog.Head(tx)
		if err != nil {
			return fmt.Errorf("the row node %s's count was read at: %w", node.Name, err)
		}
		envelope, msgType, err := e.orderMgr.IngestEnvelope(payload, "", binID, runtime.ActiveBinEpoch, node.CoreNodeName, qty,
			producedAt, declared, at)
		if err != nil {
			return fmt.Errorf("queue release-time ingest for node %s: %w", node.Name, err)
		}
		if _, err := store.EnqueueOutboxIn(tx, envelope, msgType); err != nil {
			return fmt.Errorf("queue release-time ingest for node %s: %w", node.Name, err)
		}
		return store.MarkReleaseIngestShipped(tx, departing.ID, binID, qty)
	}); err != nil {
		return err
	}
	storemsg.NotifyEnqueued()
	if refused {
		e.logRefusedCartWrite("produce release's leave", node.ID, node.CoreNodeName,
			leavePlanned(processes.Leave{BinID: runtime.ActiveBinID}), "")
	}
	return nil
}

// finalizeBy is what the finalize knows of the act that let the bin go, for
// the declaration: the door, who pressed it, and the claims the door already
// read.
type finalizeBy struct {
	origin   release.Origin
	calledBy string
	// claim is the node's claim as a tick resolves it (store.ActiveStyleFirst),
	// when the door read it (the pair door's). nil: declaredFull reads it.
	claim *processes.NodeClaim
	// declareFull: the press was RELEASE FULL, the person declaring the bin
	// full however short its count (protocol.ReleaseOutcome.DeclaredAt).
	declareFull bool
}

// byAct is the finalize's account of an act.
func byAct(act *releaseAct) finalizeBy {
	return finalizeBy{origin: act.Origin, calledBy: act.CalledBy, declareFull: act.declareFull}
}

// declaredFull is the produce RELEASE's row (stationlog.Release): the count
// rule's outcome (protocol.Release) for the seat's count as the finalize read
// it (seatInput), against the node's claim as a tick resolves it, and the pack
// the release declares the departing bin full at (Declared; 0: none, the count
// ships alone). It declares for a station's RELEASE (doors 1 and 2, the sim's
// auto-operator among them), as the rule says: RELEASE FULL any short strict
// cart, any other inside the tolerance. An order the changeover changes the
// position with ships the real count: changeoverLeg, asked only where there is
// a pack to declare. closeSeatIn writes the row with the seat's close.
// PIN: TestStrictPack_TheStampIsAStationsAlone
// PIN: TestProduceRelease_TheReleaseRowReachesCoreWhenTheReleaseRings
func (e *Engine) declaredFull(node *processes.Node, rt *processes.RuntimeState, departing int64, by finalizeBy) (stationlog.Release, error) {
	claim := by.claim
	if claim == nil {
		// The door's own claim (the per-order door's toClaim, the seat
		// pointer's) is not the tick's: a tick matches the active style's
		// claim whatever the seat names, so that is the one read.
		claim = requestedClaimAtNode(e.db, node)
	}
	row := stationlog.Release{Node: node.CoreNodeName, Count: seatInput(rt).Count, Settings: claim.CountSettings(),
		ReleaseFull: by.declareFull, Rule: protocol.CountRuleVersion}
	if rt != nil {
		row.Gen = rt.ActiveBinEpoch
	}
	row.Out = protocol.Release(row.Settings, row.Count)
	pack := row.Out.DeclaredAt(by.declareFull)
	if pack == 0 || (by.origin != release.OriginStationPair && by.origin != release.OriginStationOrder) {
		return row, nil
	}
	changes, err := e.changeoverLeg(departing)
	if err == nil && !changes {
		row.Declared = pack
	}
	return row, err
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
// is full (the held press). An evac an earlier press released was declared by
// that one.
// PIN: TestRelease_ASecondPressRunsNoPaperwork
func (e *Engine) commitPairPaperwork(act *releaseAct, p release.PairPlan, pl *pairLoad) error {
	if !p.Finalize {
		return nil
	}
	if in, _ := release.DecodeIntent(pl.evac.ReleaseIntent); in.Kept() {
		return nil
	}
	by := byAct(act)
	by.claim = pl.claim
	return e.finalizeDepartingProduce(pl.node, pl.evac, by)
}

// noteRelease records a count the release did not apply in the order's history
// (orders.Manager.NoteRelease), so it is never dropped in silence.
func (e *Engine) noteRelease(orderID int64, sentence string) {
	if err := e.orderMgr.NoteRelease(orderID, sentence); err != nil {
		e.logFn("order %d released (%s) but the note could not be written: %v", orderID, sentence, err)
	}
}

// noteReleaseHeld records a curtain hold's sentence (the robot goes when the
// curtain clears) in the order's history (orders.Manager.NoteReleaseHeld). The
// position's panel reads orders.release_held, which setReleaseHeld writes.
func (e *Engine) noteReleaseHeld(orderID int64, sentence string) {
	if err := e.orderMgr.NoteReleaseHeld(orderID, sentence); err != nil {
		e.logFn("release held for order %d (%s) but the note could not be written: %v", orderID, sentence, err)
	}
}

// ── Door 3: the creation ──────────────────────────────────────────────────

// commitMaterial creates the move that carries the node's bin to its outbound
// destination, for a plan that let it go.
func (e *Engine) commitMaterial(p release.MaterialPlan, ml *materialLoad, qty int64, overrideRemainingUOP *int, actor string) (*storeorders.Order, error) {
	if p.Verdict == release.Refuse {
		return nil, p.Refusal
	}
	nodeID, node, runtime, claim := ml.nodeID, ml.node, ml.runtime, ml.claim
	// The move is aimed at the claim's outbound and carries the carrier's own
	// part as Core told it (Core's by-contents choice may send it to its own
	// claim's outbound), joins the cell's episode the inbound delivery opened
	// (cellEpisodeOrigin) and carries its count as a row of the log written
	// with it, and the seat's bin (materialCount).
	order, err := e.orderMgr.CreateMoveOrderWithUOP(&nodeID, qty, claim.CoreNodeName, claim.OutboundDestination,
		string(runtime.LinesidePayloadCode), e.materialCount(node, overrideRemainingUOP, actor), claim.AutoConfirm || e.cfg.AutoConfirm(),
		e.cellEpisodeOrigin(node, claim))
	if err != nil {
		return nil, err
	}
	e.asks.forgetRefused(requestsAt(node.CoreNodeName))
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

// materialCount is the cart on the seat node, which the Material page's move
// names, and the count it carries for it, written as a count row about the seat
// in the transaction that creates the move (orders.CountRow), naming the seat's
// cart and generation. At a seat holding no cart the move names none, and Core
// lifts what stands there when it sends the robot. The count is:
//   - typed, a person's count by actor, as the count door's: at a seat holding
//     a cart it sets the seat's count at the cart's generation, with no new
//     one, before the row, so the row's after carries it
//     (processes.SetCountAtRow), then drops the seat's hold and lifts its stop
//     by edge:recount (writeEndingHold), all under the count lock, taken
//     before the create's transaction; after the commit the screens hear of it
//     (EventUOPAdjusted). At a seat holding no cart it sets nothing and names
//     no one: the move lifts the cart away, so it binds nothing.
//   - else the seat's own count as it stands in that transaction, or what a
//     press that waits left in the bin (pressedCount), so it holds every
//     stroke at or below the row, naming no one and setting nothing;
//     none, and no row, for a seat counted at no number (below 0).
//
// Pre-flip the claim at Core still sets the cart's count with a new
// generation and announces it back.
// PIN: TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
func (e *Engine) materialCount(node *processes.Node, typed *int, actor string) *ordermgr.CountRow {
	var person *int
	if typed != nil {
		v := *typed
		person = &v
	}
	var (
		after []func()
		heard *UOPAdjustedEvent
	)
	return &ordermgr.CountRow{
		Write: func(tx *sql.Tx) (int64, *int, stationlog.Ref, error) {
			rt, err := processes.GetRuntime(tx, node.ID)
			if err != nil {
				return 0, nil, stationlog.Ref{}, fmt.Errorf("read seat %d: %w", node.ID, err)
			}
			var cart int64
			if rt.ActiveBinID != nil {
				cart = *rt.ActiveBinID
			}
			if person != nil && cart != 0 {
				at, deferred, told, err := e.personsMaterialCount(tx, node, rt, *person, actor)
				if err != nil {
					return 0, nil, stationlog.Ref{}, err
				}
				after, heard = deferred, told
				return cart, person, at, nil
			}
			count := person
			if count == nil {
				if count, err = pressedCount(e, tx, node, rt); err != nil {
					return 0, nil, stationlog.Ref{}, err
				}
				if count = cmp.Or(count, &rt.RemainingUOPCached); *count < 0 {
					return cart, nil, stationlog.Ref{}, nil
				}
			}
			at, err := stationlog.AppendSeat(tx, stationlog.KindCount, node.ID, stationlog.Change{Seat: node.ID, Cart: cart,
				Gen: rt.ActiveBinEpoch, Count: count, Reason: "material_page"})
			if err != nil {
				return 0, nil, stationlog.Ref{}, err
			}
			return cart, count, at, nil
		},
		Under: func(create func() error) error {
			err := func() error {
				e.countMu.Lock()
				defer e.countMu.Unlock()
				if err := create(); err != nil {
					return err
				}
				for _, f := range after {
					f()
				}
				return nil
			}()
			if err == nil && heard != nil {
				e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: *heard})
			}
			return err
		},
	}
}

// personsMaterialCount is materialCount's person's count at a seat holding a
// cart (rt, as read in tx), a count inside tx (countInTx): the seat's count
// set at the cart's generation with its row by actor (processes.SetCountAtRow),
// then its hold dropped and its stop lifted (writeEndingHold). It
// answers the row, the memory changes to run after tx commits, and what the
// screens should hear then. A seat that no longer holds the cart in tx is an
// error, which rolls the create back. Caller holds countMu (CountRow.Under).
func (e *Engine) personsMaterialCount(tx *sql.Tx, node *processes.Node, rt *processes.RuntimeState, count int, actor string) (stationlog.Ref, []func(), *UOPAdjustedEvent, error) {
	cart, gen := *rt.ActiveBinID, rt.ActiveBinEpoch
	var at stationlog.Ref
	after, err := e.countInTx(tx, func() error {
		landed, err := e.writeEndingHold(node, nil, cart, byRecount, func(ex processes.DBTX) (bool, error) {
			var landed bool
			var err error
			at, landed, err = processes.SetCountAtRow(ex, node.ID, cart, gen, count, "material_page", actor)
			return landed, err
		})
		if err == nil && !landed {
			err = fmt.Errorf("seat %d no longer holds bin %d at generation %d", node.ID, cart, gen)
		}
		return err
	})
	if err != nil {
		return stationlog.Ref{}, nil, nil, err
	}
	return at, after, &UOPAdjustedEvent{ProcessNodeID: node.ID, CoreNodeName: node.CoreNodeName, BinID: cart,
		NewRemaining: count, Actor: actor}, nil
}
