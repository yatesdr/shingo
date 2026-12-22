package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// requestOrigin opens or joins the demand episode of a request at a node and
// returns the origin its orders carry. It is opened after the plan exists and
// before any order does. The episode is keyed by the claim's role, so a produce
// cell's empty request joins the episode its produce swap opens. expected is
// the number of orders the request makes, the episode's denominator, so it is
// the plan's own count and never a literal. discretionary records that a person
// asked before the system would have; it says nothing about which was right.
// Attribution never blocks transport: an episode that cannot be opened logs and
// returns no origin, and Core classifies the order rather than read a guess.
// PIN: TestRequestEmptyBin_OpensACellEpisodeForTheOperator
func (e *Engine) requestOrigin(node *processes.Node, claim *processes.NodeClaim, trigger string, remaining, expected int, discretionary bool) ordermgr.Origin {
	originID, _, err := e.openCellEpisode(node.ProcessID, claim, trigger, expected, remaining, discretionary)
	if err != nil {
		e.logFn("demand_episode: open %s episode node=%s: %v", claim.Role, node.Name, err)
	}
	if originID == "" {
		return ordermgr.Origin{}
	}
	return ordermgr.Attached(originID)
}

// aboveReorderPoint: the level would not have asked yet.
func aboveReorderPoint(claim *processes.NodeClaim, remaining int) bool {
	return claim.ReorderPoint > 0 && remaining > claim.ReorderPoint
}

// loadablePayloads returns the payload codes an operator may load or request at
// this manual_swap loader node: the Core loader's set at the node, else the
// claim's own list (where the loader names none for the node, or the node is no
// Core loader's). It is the resolver the operator board uses, so the board and
// this gate agree, and it ignores the active style: a loader responds to what
// is called for, and a shared loader accepts every cell's payload. The loader
// is resolved by node (LoaderForNode), not by the claim's copy of its role. At a
// stage-2 window (TakesBare) the set adds every part the lines sourcing from it
// take (Loader.StageTwoParts): one statement, the live claims; no Core read.
// PIN: TestLoadablePayloads_PrefersAggregateOverStaleClaim, TestStageTwo_PartialOnLoadsAPartTheLinesSourceFromHere
func (e *Engine) loadablePayloads(node *processes.Node, claim *processes.NodeClaim) []string {
	if l, err := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName)); err == nil && l != nil {
		// Scoped to THIS node: a dedicated home loads only its own pinned payload,
		// not the loader's other positions' parts; a shared window loads the whole set.
		codes := l.LoadablePayloadCodesAt(domain.NodeID(node.CoreNodeName))
		if l.TakesBare() {
			for _, p := range domain.StageTwoPartCodes(e.stageTwoParts(l), "") {
				if !slices.Contains(codes, p) {
					codes = append(codes, p)
				}
			}
		}
		if len(codes) > 0 {
			return codes
		}
	}
	return claim.AllowedPayloads()
}

// stageTwoParts is Loader.StageTwoParts from this Edge's live claims and the
// node list's group membership: one statement, nil on a read error (the LOAD
// then refuses the part, rather than load what it could not check).
func (e *Engine) stageTwoParts(l *domain.Loader) []domain.StageTwoPart {
	served, err := processes.ListServedClaims(e.db.DB)
	if err != nil {
		log.Printf("bin_ops: read the live claims for %s's partials: %v", l.ID(), err)
		return nil
	}
	claims := make([]processes.NodeClaim, len(served))
	for i := range served {
		claims[i] = served[i].Claim
	}
	return l.StageTwoParts(claims, e.CoreNodeGroups())
}

// errLoadOfZero refuses a LOAD declaring a count under 1, 0 or a negative: a
// carrier holding nothing is an empty bin, which CLEAR records. Core's LOAD doors answer it in
// the same words (shingo-core service.ErrLoadOfZero): both are held to
// shared/testdata/load-refusals.json.
// PIN: TestLoadBin_DeclaredZeroIsRefused
var errLoadOfZero = errors.New("a LOAD needs 1 or more; to mark it empty, CLEAR it")

// LoadBin marks the bin at a manual_swap node as loaded with the given manifest,
// or, when the request carries none, with the one loadManifest builds from this
// Edge's catalog copy. It asks Core to set the manifest on the bin at that node;
// no transport order is created. uopCount is absent-or-value: nil when nobody
// declared a count, and Core answers from the payload's standard pack (or
// refuses, in a partial home of the part and for a part with no standard pack,
// where a count is required); a declared count is 1 or more. Core returns what
// it wrote, and that, not this argument, is seated on the node
// (seatManuallyLoadedBin).
func (e *Engine) LoadBin(nodeID int64, payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	// A typed count is 1 or more (errLoadOfZero, for 0 and for a negative,
	// which the floor keypad cannot type), refused here before the replace
	// branch and before Core is asked.
	if uopCount != nil && *uopCount < 1 {
		return errLoadOfZero
	}
	node, read, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}

	// A paired (on-deck) press-index position holds only an empty, and LOAD
	// stamps a part, so it is refused here, before requireLoaderClaim, so the
	// operator gets this message rather than "not a manual_swap node". A read
	// error lets the load through: the guard is defence in depth.
	// PIN: TestLoadBin_RejectsStampOnPairedNode
	if onDeck, derr := e.db.IsPairedOnDeckNode(node.ProcessID, node.CoreNodeName); derr != nil {
		e.logFn("LoadBin: on-deck check for node %s failed: %v — allowing (fail-open on read error)", node.Name, derr)
	} else if onDeck {
		return fmt.Errorf("%s is an on-deck / paired position — it may hold only an empty carrier, never a stamped part. Load the part at the core (front) position it pairs with instead", node.Name)
	}

	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}

	// A bin must stand here and carry no part: loading over a payload would
	// overwrite the manifest, and a stale card can still be tapped. The bins
	// table answers under the decision rule (BinsNotCurrent when it cannot), and
	// the request names the carrier checked, its generation and that it is bare
	// (protocol.LoadExpectBare), so Core refuses if any of that has changed.
	row, err := e.binsRowAt(node.CoreNodeName)
	if err != nil {
		return err
	}
	if !row.Occupied {
		return fmt.Errorf("no bin at node %s — request an empty bin first", node.Name)
	}
	if row.PayloadCode != "" {
		return e.loadOntoLabelledCarrier(node, read, claim, row, payloadCode, uopCount, manifest)
	}

	// Validate payload code against the loader-wide loadable set (see
	// loadablePayloads) — the loader fills what the system/operator calls for
	// across every cell sharing it, not just this node's running style.
	allowed := e.loadablePayloads(node, claim)
	if payloadCode == "" && len(allowed) > 0 {
		payloadCode = allowed[0]
	}
	if payloadCode == "" {
		return fmt.Errorf("no payload code specified")
	}
	if !slices.Contains(allowed, payloadCode) {
		return fmt.Errorf("payload %q not in allowed list for node %s", payloadCode, node.Name)
	}
	req, err := e.loadRequest(node, row, protocol.LoadExpectBare, payloadCode, uopCount, manifest)
	if err != nil {
		return err
	}
	return e.askLoad(node, read, claim, req)
}

// loadRequest is a LOAD's request (the bin.load ask's body): the carrier the
// tap read (row: its id and generation) and what it is in the door's terms
// (expect), the part, the count declared and the manifest (loadManifest).
// The bare LOAD and the replace (loadOntoLabelledCarrier) both build it here.
// An undeclared count travels as absence: the standard pack is Core's to
// resolve, from the template it owns.
func (e *Engine) loadRequest(node *processes.Node, row protocol.NodeBinsRow, expect, payloadCode string, uopCount *int64, sent []protocol.IngestManifestItem) (*BinLoadRequest, error) {
	manifest, err := e.loadManifest(payloadCode, uopCount, sent)
	if err != nil {
		return nil, err
	}
	items := make([]BinLoadItem, len(manifest))
	for i, m := range manifest {
		items[i] = BinLoadItem(m)
	}
	return &BinLoadRequest{
		NodeName:    node.CoreNodeName,
		BinID:       row.BinID,
		Epoch:       row.Epoch,
		Expect:      expect,
		PayloadCode: payloadCode,
		UOPCount:    uopCount,
		Manifest:    items,
	}, nil
}

// askLoad sends a LOAD to Core and runs its follow-up (afterLoad) on Core's
// answer. The LOAD is an ask (bin.load). An answer that comes after the tap's
// wait runs the same follow-up then, in this process. read is the seat as the
// tap read it.
func (e *Engine) askLoad(node *processes.Node, read *processes.RuntimeState, claim *processes.NodeClaim, req *BinLoadRequest) error {
	loadResp, err := askLateOrRefuse(e, protocol.AskBinLoad, req,
		func(late *BinLoadResponse, lerr error) {
			if lerr != nil {
				log.Printf("bin_ops: LOAD at node %s, answered late: %v", node.CoreNodeName, e.refused(lerr))
				return
			}
			e.afterLoad(node, read, claim, req.PayloadCode, late)
		})
	if errors.Is(err, ErrAskPending) {
		return fmt.Errorf("load bin: %w", err)
	}
	if err != nil {
		// A refusal redraws the window from Core's rows before its sentence.
		return fmt.Errorf("load bin: %w", e.refused(err))
	}
	e.afterLoad(node, read, claim, req.PayloadCode, loadResp)
	return nil
}

// loadManifest is the manifest a LOAD writes: the one the request carried,
// unchanged, else the payload's template from this Edge's copy of Core's
// catalog (CatalogEntry.TemplateLines, the lines the load modal shows), each
// line's count derived from the declared count by protocol.ManifestItem's count
// rule. The Edge builds it so the load modal need not fetch it. A payload the
// copy has no row for, or a request with no count, is refused: the count
// scales the lines, and the standard pack is Core's to resolve.
// PIN: TestLoadBin_BuildsTheManifestFromTheCatalog
func (e *Engine) loadManifest(payloadCode string, uopCount *int64, sent []protocol.IngestManifestItem) ([]protocol.IngestManifestItem, error) {
	if len(sent) > 0 {
		return sent, nil
	}
	if uopCount == nil {
		return nil, fmt.Errorf("set the UoP count to load %s", payloadCode)
	}
	entry, err := e.db.GetPayloadCatalogByCode(payloadCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no manifest template for %s in this Edge's catalog", payloadCode)
	}
	if err != nil {
		return nil, fmt.Errorf("read the catalog for %s: %w", payloadCode, err)
	}
	lines := entry.TemplateLines()
	out := make([]protocol.IngestManifestItem, len(lines))
	for i, l := range lines {
		out[i] = protocol.IngestManifestItem{
			PartNumber: l.PartNumber, Quantity: protocol.LinePieces(lines, i, *uopCount), Description: l.Description,
		}
	}
	return out, nil
}

// afterLoad is a LOAD's follow-up once Core has loaded the carrier: the
// carrier's identity, the L1's confirm and the move out (the L2; at a stage 2
// the CLEAR's send-out, loadedSendOut), the seat bound to Core's
// count and stamp, the refusal it ends. Run when the answer comes, whether
// inside the tap's wait or after it. read is the seat as the tap read it.
func (e *Engine) afterLoad(node *processes.Node, read *processes.RuntimeState, claim *processes.NodeClaim, payloadCode string, loadResp *BinLoadResponse) {
	nodeID := node.ID
	// Core's answer is the count from here on: it is what Core wrote to the
	// ledger (the declared count, or the standard pack), so seating anything
	// else would put the Edge and the ledger at odds about one carrier.
	seatedUOP := int64(loadResp.UOPRemaining)
	// The carrier Core loaded, which a stage 2's send-out names (loadedSendOut).
	cart := loadResp.BinID

	// The LOAD tap confirms the delivered L1 (delivered to confirmed, with a
	// receipt to Core); an L1 Core already confirmed takes the branch below.
	// Either way the L2 is filed after the confirm (loadedSendOut). The loaded
	// part goes on the seat before the confirm, whose completion reads it, and
	// comes off if the confirm fails; the hand load records it if it lands.
	// PIN: TestPinD3a_LoadAfterEcho_ConfirmsTheL1AndFilesOneL2, TestLoadBin_ARefusedLoadRecordsNoIdentity
	if l1ID, l1Confirmed := e.confirmDeliveredAtWith(node.CoreNodeName, true, seatedUOP, func() func() {
		return e.recordLinesideCarrierUndoably(node.ID, node.CoreNodeName,
			domain.KnownCarrier(domain.LinesidePayloadCode(payloadCode)), domain.CarrierFromOperator)
	}); l1Confirmed {
		log.Printf("bin_ops: confirmed L1 order %d on operator load at node %d", l1ID, nodeID)
		// The L1's completion left the runtime pointer to this LOAD
		// (applyLoaderEmptyIn): onto the L2 (at a stage 2, the CLEAR's send-out;
		// loadedSendOut), or off the confirmed L1 when none is filed (no
		// outbound, pulled directly, or one already owed).
		if !e.loadedSendOut(node, claim, payloadCode, 0, cart) {
			if err := e.db.ClearProcessNodeRuntimeOrderRefs(l1ID); err != nil {
				log.Printf("bin_ops: clear runtime pointers to L1 %d: %v", l1ID, err)
			}
		}
		// Bind active_bin_id from Core's LoadBin answer too: the delivered
		// handler sets it from the L1's BinID, which a delivered envelope may
		// lack, and this answer is the pointer at this moment.
		if loadResp != nil && loadResp.BinID > 0 {
			e.bindLoadedCart(nodeID, loadResp.BinID, loadResp.DeltaEpoch)
		}
		// Flush at the loader-side boundary, so the outgoing bin's deltas ship
		// before the new bin drives counts and the audit trail lines up with
		// the operator's tap.
		if sink := e.deltaSink(); sink != nil {
			sink.Flush()
		}
		e.clearRefusalOnLoad(node.CoreNodeName, payloadCode)
		return
	}

	// No delivered L1 here: the bin was placed by hand, or Core already
	// confirmed the empty that brought it. Seat it from Core's answer and file
	// the L2 (loadedSendOut) so it still goes to outbound.
	claimIDPtr := persistedClaimID(claim)
	var activeBinID *int64
	var deltaEpoch int64
	if loadResp != nil && loadResp.BinID > 0 {
		v := loadResp.BinID
		activeBinID = &v
		deltaEpoch = loadResp.DeltaEpoch
	}
	e.seatManuallyLoadedBin(node, read, claimIDPtr, activeBinID, deltaEpoch, int(seatedUOP), payloadCode)
	e.loadedSendOut(node, claim, payloadCode, 0, cart)

	e.clearRefusalOnLoad(node.CoreNodeName, payloadCode)
}

// bindLoadedCart binds the carrier Core's LoadBin answer names, at its stamp
// (uop.Mutator.BindActiveBin), at a loader whose L1 the LOAD confirmed. Under
// the count lock, as the hand load's bind is (seatManuallyLoadedBin).
// PIN: TestSeatWriters_TakeTheCountLock
func (e *Engine) bindLoadedCart(nodeID, binID, deltaEpoch int64) {
	sink := e.deltaSink()
	if sink == nil {
		return
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	if err := sink.BindActiveBin(nodeID, binID, deltaEpoch); err != nil {
		log.Printf("bin_ops: bind active bin for node %d: %v", nodeID, err)
	}
}

// clearRefusalOnLoad ends a supply refusal at LOAD, its normal end: the parts
// arrived and the operator loaded them, by either LOAD path. It runs at the
// load rather than at the order's end, which lags it, so the card stops
// reading REFUSED about material the operator holds. Closed goes to Core and
// the other Edges only when a row was deleted. Best-effort: a failed delete
// does not fail the load.
func (e *Engine) clearRefusalOnLoad(loaderNode, payloadCode string) {
	cleared, err := e.db.DeleteSupplyRefusal(loaderNode, payloadCode)
	if err != nil {
		log.Printf("bin_ops: clear supply refusal on load at %s: %v", loaderNode, err)
		return
	}
	if cleared {
		e.announceRefusal(loaderNode, payloadCode)
		e.emitSupplyRefusal(protocol.SupplyRefusalState{Action: protocol.SupplyRefusalClosed, LoaderNode: loaderNode, PayloadCode: payloadCode})
	}
}

// confirmDeliveredAt confirms the oldest delivered side-cycle retrieve at this
// core node, the operator's tap as the receipt: LOAD at a loader confirms the
// empty-in (L1, retrieveEmpty=true) with the count Core seated, CLEAR at an
// unloader the full-in (U1, retrieveEmpty=false) with 0. It returns the order
// and true when one was confirmed. It looks the order up by core node
// (delivery_node), not by process node: a loader shared across cells has
// several process_node rows for one slot. Either spelling of the empty-in's
// type matches (ListDeliveredRetrieveByDeliveryNode).
// PIN: TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount, TestPinConfirmL1_FindsTheEchoedTypeSpelling
func (e *Engine) confirmDeliveredAt(coreNodeName string, retrieveEmpty bool, finalCount int64) (int64, bool) {
	return e.confirmDeliveredAtWith(coreNodeName, retrieveEmpty, finalCount, nil)
}

// confirmDeliveredAtWith is confirmDeliveredAt that runs first (nil: nothing)
// once it has found an order to confirm, before the confirm: what the
// completion inside the confirm reads (afterLoad's loaded part). What first
// writes does not outlive a confirm that fails: the undo it returns (nil:
// none) runs then. PIN: TestLoadBin_ARefusedLoadRecordsNoIdentity
func (e *Engine) confirmDeliveredAtWith(coreNodeName string, retrieveEmpty bool, finalCount int64, first func() (undo func())) (int64, bool) {
	what, tap := "full-ins", "clear"
	leg := "U1"
	if retrieveEmpty {
		what, tap, leg = "empties", "load", "L1"
	}
	delivered, err := e.db.ListDeliveredRetrieveByDeliveryNode(coreNodeName, retrieveEmpty)
	if err != nil {
		log.Printf("bin_ops: list delivered %s for node %s: %v", what, coreNodeName, err)
		return 0, false
	}
	if len(delivered) == 0 {
		return 0, false
	}
	id := delivered[0].ID // oldest delivered at this slot
	var undo func()
	if first != nil {
		undo = first()
	}
	if err := e.orderMgr.ConfirmDelivery(id, finalCount); err != nil {
		log.Printf("bin_ops: confirm %s %d on %s: %v", leg, id, tap, err)
		if undo != nil {
			undo()
		}
		return 0, false
	}
	return id, true
}

// seatManuallyLoadedBin writes what a hand-load just put on a node: the runtime
// binding and what the carrier is, with the operator as the instrument (a
// manual load has no delivery envelope behind it). A hand load is no cart this
// Edge's order delivered: the seat's standing hold is dropped in the load's own
// transaction, with one hold_dropped (no_carrier) row by edge:manual-load, and a
// stopped seat's stop is lifted (bindEndingHold). Under the count lock. A load
// naming no bin writes only over the cart the tap read (read; uop ManualLoad),
// and a refused one writes nothing, the identity included.
func (e *Engine) seatManuallyLoadedBin(node *processes.Node, read *processes.RuntimeState, claimIDPtr, activeBinID *int64, deltaEpoch int64, uopCount int, payloadCode string) {
	if sink := e.deltaSink(); sink != nil {
		e.countMu.Lock()
		landed, err := e.bindEndingHold(node, nil, activeBinID, holdDropByManualLoad, holdDropByManualLoad, true, func(ex processes.DBTX) (bool, error) {
			return sink.ManualLoad(ex, processes.CarrierOf(read), claimIDPtr, activeBinID, deltaEpoch, uopCount)
		})
		e.countMu.Unlock()
		if err != nil {
			log.Printf("bin_ops: set runtime for node %d: %v", node.ID, err)
		} else if !landed {
			e.logRefusedCartWrite("LOAD with no bin", node.ID, node.CoreNodeName, processes.CarrierOf(read).String(), "")
			return
		}
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(payloadCode)), domain.CarrierFromOperator)
}

// ClearBin clears the bin at a manual_swap node. At a window worked as an
// unloader's it confirms a delivered U1 (the tap is the receipt) and, once
// Core's clear has committed, sends the now-empty carrier out (the U2,
// sendCartOut), so a drain the press feeds directly, with no U1, gets its U2
// too. Core refuses to clear a node with no bin, so a clear that succeeds
// proves a carrier was there. binTypeCode (the dunnage type picked at the tap)
// and layers (the declared height) go to Core as given; unload clears an
// unfinished partial Core would refuse. A clear with nowhere to send the
// carrier returns an error saying the bin was cleared.
// PIN: TestPinFold_ClearWhenThePreReadFails, TestClearBin_BinTypeCodeAtACoreOwnedUnloader, TestClearBin_DeclaredLayersReachCore, TestClearBin_NoOutboundTellsTheOperator
func (e *Engine) ClearBin(nodeID int64, binTypeCode string, unload bool, layers *int) error {
	node, read, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}
	if claim.ActsAsUnloader() {
		// The CLEAR tap is the receipt of an AMR-fed U1; a drain with no U1 goes
		// on to the empty-out regardless. A stage-2 window is worked the same.
		if u1ID, ok := e.confirmDeliveredAt(node.CoreNodeName, false, 0); ok {
			log.Printf("bin_ops: confirmed U1 order %d on operator clear at node %s", u1ID, node.CoreNodeName)
		}
	}
	// The CLEAR names the carrier the operator saw on the tile (boardBinID):
	// Core refuses it when another stands there, rather than clearing that one.
	req := protocol.BinClearRequest{NodeName: node.CoreNodeName,
		BinID: e.boardBinID(node.CoreNodeName), BinTypeCode: binTypeCode, Unload: unload, Layers: layers}
	// The CLEAR is an ask (bin.clear). An answer that comes after the tap's
	// wait runs the same follow-up then (afterClear), in this process.
	cleared, err := askLateOrRefuse(e, protocol.AskBinClear, req,
		func(late *BinClearResponse, lerr error) {
			if lerr != nil {
				log.Printf("bin_ops: CLEAR at node %s, answered late: %v", node.CoreNodeName, e.refused(lerr))
				return
			}
			if ferr := e.afterClear(node, read, claim, late); ferr != nil {
				log.Printf("bin_ops: CLEAR at node %s, answered late: %v", node.CoreNodeName, ferr)
			}
		})
	if errors.Is(err, ErrAskPending) {
		return fmt.Errorf("clear bin: %w", err)
	}
	if err != nil {
		// A refusal redraws the window from Core's rows before its sentence.
		return fmt.Errorf("clear bin: %w", e.refused(err))
	}
	return e.afterClear(node, read, claim, cleared)
}

// afterClear is a CLEAR's follow-up once Core has cleared the carrier: the
// empty-out at a consume window, the seat's zero under Core's new stamp, the
// carrier's identity, the push-driven re-offers. Run when the answer comes,
// whether inside the tap's wait or after it. read is the seat as the tap
// read it, which the zero is guarded by (setSeatCountLocked).
func (e *Engine) afterClear(node *processes.Node, read *processes.RuntimeState, claim *processes.NodeClaim, cleared *BinClearResponse) error {
	nodeID := node.ID
	// What the carrier held, for the log line only (the U2 names no part);
	// blank from a Core that predates the field.
	clearedPayload := cleared.ClearedPayloadCode
	// The U2 goes only after Core's clear has committed, so the carrier it
	// names is empty on Core's side too.
	var notSent error
	if claim.ActsAsUnloader() {
		_, notSent = e.sendCartOut(node, claim, cleared.BinID)
	}
	claimIDPtr := persistedClaimID(claim)
	// Core's zero with its new stamp (an old stamp discards every count after),
	// then the identity: a known empty, or binAtNode's claim fallback puts the
	// claim's part back on it. A seat that no longer holds the carrier Core
	// cleared takes neither.
	switch landed, err := e.setSeatCountLocked(processes.CarrierOf(read), claimIDPtr, 0, cleared.BinID, cleared.DeltaEpoch, byClear); {
	case err != nil:
		log.Printf("bin_ops: set runtime for node %d: %v", nodeID, err)
		e.recordLinesideCarrier(nodeID, node.CoreNodeName, domain.KnownCarrier(""), domain.CarrierFromOperator)
	case !landed:
		e.logRefusedCartWrite("CLEAR's zero", nodeID, node.CoreNodeName, fmt.Sprintf("bin %d", cleared.BinID), "")
	default:
		e.recordLinesideCarrier(nodeID, node.CoreNodeName, domain.KnownCarrier(""), domain.CarrierFromOperator)
	}
	// The count that just went away, as Core counted it; Core holds the ledger
	// row (clear_for_reuse), and this line lets a reader of the Edge log find it.
	discarded := cleared.ClearedUOP
	log.Printf("bin_ops: CLEAR at node %s discarded %d parts on bin %d (payload=%q, type=%q, new epoch=%d) — "+
		"Core holds the ledger row (clear_for_reuse)",
		node.CoreNodeName, discarded, cleared.BinID, clearedPayload, cleared.ClearedBinTypeCode, cleared.DeltaEpoch)
	// Push-driven unloader: offer the next pull at the unloader this window
	// belongs to. The AutoPush gate is this condition. The carrier is still on the
	// window (it leaves at the U2's pickup), so it is counted held and the ask
	// goes to Core only when the order table shows a pull Core could make —
	// see rePushOwnUnloaderIfUncovered.
	if claim.Role == protocol.ClaimRoleConsume && claim.AutoPush {
		e.rePushOwnUnloaderIfUncovered(node, node.CoreNodeName)
	}
	// Push-driven loader (operator-staged): stage the next empty at the loader
	// this window belongs to only (rePushOwnLoader).
	if claim.Role == protocol.ClaimRoleProduce {
		e.rePushOwnLoader(node)
	}
	if notSent != nil {
		return fmt.Errorf("bin cleared, but %w", notSent)
	}
	return nil
}

// sendCartOut is the CLEAR's send-out at a window worked as an unloader's: the
// U2 of the carrier binID off the window (createUnloaderEmptyOut), or nothing
// at a stage 2 pulled directly by the process. A stage 2's LOAD (PARTIAL ON)
// sends its cart out by the same rule (loadedSendOut). filed reports whether a
// move was made; notSent is the operator's "nowhere to send it". A live move
// already carrying this cart, or a read that cannot say, skips the U2 rather
// than failing: the clear has committed, so an error would tell the operator
// their CLEAR failed, and a duplicate sends two robots for one bin.
func (e *Engine) sendCartOut(node *processes.Node, claim *processes.NodeClaim, binID int64) (filed bool, notSent error) {
	if claim.PulledDirectly {
		// A stage 2 pulled directly by the process: the finished cart stays on
		// the window for the line to take, so there is no empty-out and nothing
		// to tell the operator.
		log.Printf("bin_ops: %s is pulled directly by the process — the cart waits on the window for the line",
			node.Name)
		return false, nil
	}
	existingID, inFlight, lerr := e.emptyOutInFlight(binID)
	switch {
	case lerr != nil:
		log.Printf("bin_ops: check in-flight move for node %s: %v", node.Name, lerr)
		return false, nil
	case inFlight:
		log.Printf("bin_ops: skipping empty-out at node %s — order %d is already moving this carrier out",
			node.Name, existingID)
		return false, nil
	}
	return e.createUnloaderEmptyOut(node, claim, binID)
}

// loadedSendOut is the move a LOAD owes the carrier it loaded, and reports
// whether it filed one: at a loader's window the L2 (fileLoadedOutbound,
// naming l2Bin, 0 after a LOAD Core answered); at a stage-2 window (TakesBare,
// the LOAD is PARTIAL ON) the CLEAR's rule (sendCartOut, naming cart).
// PIN: TestStageTwo_PartialOnLoadsAPartTheLinesSourceFromHere
func (e *Engine) loadedSendOut(node *processes.Node, claim *processes.NodeClaim, payloadCode string, l2Bin, cart int64) bool {
	if !claim.TakesBare {
		return e.fileLoadedOutbound(node, claim, payloadCode, l2Bin)
	}
	filed, notSent := e.sendCartOut(node, claim, cart)
	if notSent != nil {
		log.Printf("bin_ops: LOAD at %s: %v", node.Name, notSent)
	}
	return filed
}

// PushEmptyOut sends the empty bin currently sitting in a drain window outbound
// without waiting for the next full-bin delivery. Used when the slot holds an
// empty (payload_code=="") and the operator taps PUSH EMPTY on the unloader
// board — the carrier exits immediately so the AMR can bring a fresh full bin.
//
// Delegates to createUnloaderEmptyOut so all the same routing/logging rules
// apply (outbound from loader aggregate, auto-confirms, runtime order updated).
func (e *Engine) PushEmptyOut(nodeID int64) error {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	// Mirror ClearBin: PushEmptyOut is for loader windows worked as an
	// unloader's only (a consume window, or a stage 2 whatever its role).
	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}
	if !claim.ActsAsUnloader() {
		return fmt.Errorf("node %s is not a consume node", node.Name)
	}
	// Fails closed: no bin, or a bins table that cannot answer
	// (BinsNotCurrent), refuses, and nothing is pushed.
	row, err := e.binsRowAt(node.CoreNodeName)
	if err != nil {
		return err
	}
	if !row.Occupied {
		return fmt.Errorf("node %s has no bin to push", node.Name)
	}
	// Only push if the bin is actually empty (no payload). A full bin sitting
	// in the window means the operator confirmed earlier but the AMR is still
	// staging — don't evict it.
	if row.PayloadCode != "" {
		return fmt.Errorf("node %s bin is not empty (payload=%q)", node.Name, row.PayloadCode)
	}
	// Two rapid taps would each create a U2 (move orders have no dedup), so a
	// live move carrying this cart, or a read that cannot say, refuses here;
	// ClearBin skips instead (emptyOutInFlight).
	if _, inFlight, err := e.emptyOutInFlight(row.BinID); err != nil {
		return fmt.Errorf("check in-flight move for node %s: %w", node.Name, err)
	} else if inFlight {
		return fmt.Errorf("node %s already has an empty-out in flight", node.Name)
	}
	// Same empty-out as ClearBin's door, and it names no part either: the U2 is a
	// removal of whatever carrier stands on the window, never a fetch for a part.
	// See createUnloaderEmptyOut. Nowhere to send it is a refusal here: the
	// push is the whole operation and nothing has been committed.
	if _, err := e.createUnloaderEmptyOut(node, claim, row.BinID); err != nil {
		return err
	}
	// Ask for the next pull — mirrors ClearBin's gate at its tail, with the
	// tapped window counted held for the same reason.
	if claim.AutoPush {
		e.rePushOwnUnloaderIfUncovered(node, node.CoreNodeName)
	}
	return nil
}

// emptyOutInFlight is the double-tap check of ClearBin (sendCartOut) and
// PushEmptyOut: is a non-terminal move carrying this cart live? binID is Core's
// id for the carrier, which a move naming its bin records from its birth. It
// keys on the cart, not the window: the previous cart's empty-out may still be
// live at a lane gate when the next one is cleared. It returns the oldest
// one's ID for the log line; the callers decide what a hit means. A bin id of
// 0 keys no row.
// PIN: TestPinDoubleTapGuard_KeysOnTheCart
func (e *Engine) emptyOutInFlight(binID int64) (existingID int64, inFlight bool, err error) {
	existing, err := e.db.ListActiveOrdersByBinAndType(binID, protocol.OrderTypeMove)
	if err != nil {
		return 0, false, err
	}
	if len(existing) == 0 {
		return 0, false, nil
	}
	return existing[0].ID, true, nil
}

// createUnloaderEmptyOut files the side-cycle empty-out (U2): a move of the
// now-empty carrier binID from the window to the unloader's outbound
// (outboundFor, the loader aggregate first). It auto-confirms, as the L2 does:
// outbound is unattended. The move names no part, because Core reads a part on
// a move as a fetch for that part (judged by its carrier rule, turned into a
// pool drain at a dedicated unloader); it names its bin, so Core lifts that
// carrier and no other. No outbound is an error the operator sees; a failure
// to create the move is only logged. The bool reports whether it was made.
// PIN: TestEmptyOut_EnvelopeNamesNoPart, TestPayloadlessEmptyOut_SourcesAResidentThePartCouldNotCarry, TestEmptyOut_ClearNamesTheBinItCleared, TestEmptyOut_PushEmptyNamesTheBinItRead, TestClearBin_NoOutboundTellsTheOperator
func (e *Engine) createUnloaderEmptyOut(node *processes.Node, claim *processes.NodeClaim, binID int64) (bool, error) {
	outbound, ok := e.outboundFor(node, claim, domain.RoleConsume)
	if !ok {
		return false, fmt.Errorf("%s has nowhere to send the empty carrier: it stays in the window until it is moved by hand", node.Name)
	}
	nodeID := node.ID
	// NoDemand: the side-cycle's empty-out is the system's own consequence of a
	// clear, not a demand anybody expressed.
	order, err := e.orderMgr.CreateMoveOrderForBin(&nodeID, node.CoreNodeName, outbound, "", binID,
		ordermgr.NoDemand())
	if err != nil {
		e.logFn("side-cycle: create U2 (empty-out) for unloader %s: %v", node.Name, err)
		return false, nil
	}
	log.Printf("side-cycle: U2 (empty-out) order %d for unloader %s → %s (names no part)", order.ID, node.Name, outbound)
	// Point the runtime active order at U2 so the unloader UI shows the empty-out next.
	// (ClearBin's SetClaimCountAndEpoch zeroes the count but leaves this pointer.)
	if err := e.db.SetProcessNodeRuntimeActiveOrder(node.ID, &order.ID); err != nil {
		log.Printf("side-cycle: update runtime orders for unloader %d: %v", node.ID, err)
	}
	return true, nil
}

// RequestEmptyBin delivers an empty bin to a produce node. At a loader window
// it asks Core for one (askLoaderEmpties); a swap-mode line plans and applies
// exactly what the produce request would. Any other mode is refused, and so
// is a stage-2 window (TakesBare). It returns the primary order (the plain
// empty, or the first swap leg); a second leg is tracked on the runtime row.
func (e *Engine) RequestEmptyBin(nodeID int64, payloadCode string) (*orders.Order, error) {
	node, runtime, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return nil, err
	}
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	if claim.Role != protocol.ClaimRoleProduce {
		return nil, fmt.Errorf("node %s: only produce nodes request empty bins", node.Name)
	}
	if claim.TakesBare {
		return nil, errStageTwoAsksNothing(node.Name)
	}
	// A swap-mode line asks what the produce request asks, under the same
	// guards (guardLineRequest) and plan, so both buttons on one line give
	// one answer.
	if slices.Contains(protocol.ConfigurableSwapModes(), claim.SwapMode) {
		res, err := e.produceRequest(node, runtime, claim, produceAsk{})
		if err != nil {
			return nil, err
		}
		return res.primary(), nil
	}
	if ok, reason := e.CanAcceptOrders(nodeID); !ok {
		return nil, fmt.Errorf("node %s unavailable: %s", node.Name, reason)
	}

	// At a manual_swap loader the empty is a generic carrier: a blank
	// payloadCode is the normal case, Core sources any compatible empty (its
	// carrier type from the loader's declared mix, Finder.wantedEmpty), and
	// LoadBin binds the part. A non-blank code is checked against the
	// loadable set.
	if claim.IsLoaderNode() {
		if payloadCode != "" && !slices.Contains(e.loadablePayloads(node, claim), payloadCode) {
			return nil, fmt.Errorf("payload %q not in allowed list for node %s", payloadCode, node.Name)
		}
		// The operator asking for an empty IS the demand, so the cell episode opens
		// (or is joined) before anything is created and the order can name its cause.
		reqOrigin := e.requestOrigin(node, claim, protocol.EpisodeTriggerOperator, runtime.RemainingUOPCached, 1,
			aboveReorderPoint(claim, runtime.RemainingUOPCached))
		return e.requestEmptyAtManualSwapLoader(nodeID, node, claim, payloadCode, reqOrigin)
	}
	// A mode outside the configurable set (the retired "simple", or blank)
	// takes no request.
	// PIN: TestRequestEmptyBin_AModeOutsideTheConfigurableSetIsRefused
	return nil, fmt.Errorf("node %s: swap mode %q takes no request; set the line's swap mode", node.Name, claim.SwapMode)
}

// requestEmptyAtManualSwapLoader is RequestEmptyBin's manual_swap arm. The
// operator asks for one empty (want=1) through the loader.retrieve ask
// (askLoaderEmpties): Core counts what is in flight across the loader, what
// stands on its windows and which are spoken for, and makes the order or says
// why not (Skipped, or HeldBy per window). The order is Core's, projected
// here; the node's runtime points at it once the projection is in. The
// operator confirms it after loading.
func (e *Engine) requestEmptyAtManualSwapLoader(
	nodeID int64,
	node *processes.Node,
	claim *processes.NodeClaim,
	payloadCode string,
	reqOrigin ordermgr.Origin,
) (*orders.Order, error) {
	// Resolve the loader from the Core aggregate — the SAME read-model the
	// demand/threshold path uses — so the ask names the loader_key every entry
	// point shares. LoaderAt resolves a manual_swap node via Contains (window or
	// position).
	dl, lerr := e.loaders().LoaderAt(domain.NodeID(node.CoreNodeName), domain.RoleProduce)
	if lerr != nil || dl == nil {
		return nil, fmt.Errorf("node %s: not a configured loader: %w", node.Name, lerr)
	}
	// member = the operator's node. A dedicated loader routes the empty to that
	// position; a shared loader orders to a free window.
	res, err := e.askLoaderEmpties(dl, domain.PayloadCode(payloadCode), 1, domain.NodeID(node.CoreNodeName), reqOrigin)
	if err != nil {
		return nil, fmt.Errorf("node %s: request empty: %w", node.Name, err)
	}
	if len(res.Created) == 0 {
		return nil, fmt.Errorf("%s", noEmptiesSentence(node.Name, res))
	}
	// The asker's tile tracks it.
	return e.trackAskedOrder(nodeID, node, res.Created[0], true), nil
}

// RequestFullBin asks Core for a full bin of the given payload at a manual_swap
// consume node, never a stage 2's. Core queues the order if no full of the
// payload is available. It is the loader retrieve ask, as the unloader's
// automatic U1 is, so Core counts both in one decision.
func (e *Engine) RequestFullBin(nodeID int64, payloadCode string) (*orders.Order, error) {
	node, runtime, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return nil, err
	}
	if err := requireLoaderClaim(node, claim); err != nil {
		return nil, err
	}
	if claim.Role != protocol.ClaimRoleConsume {
		return nil, fmt.Errorf("node %s: only consume nodes request full bins", node.Name)
	}
	// A stage 2 is refused whatever its role.
	// PIN: TestStageTwoPin_G4_RequestsAtAStageTwoWindow
	if claim.TakesBare {
		return nil, errStageTwoAsksNothing(node.Name)
	}
	if ok, reason := e.CanAcceptOrders(nodeID); !ok {
		return nil, fmt.Errorf("node %s unavailable: %s", node.Name, reason)
	}

	// Same for a full-carrier request on the consume side: the press asking to
	// be fed is cell demand, and it had no episode either.
	reqOrigin := e.requestOrigin(node, claim, protocol.EpisodeTriggerOperator, runtime.RemainingUOPCached, 1,
		aboveReorderPoint(claim, runtime.RemainingUOPCached))

	// Validate payload code against the loader's Core-owned payload set — same
	// aggregate-first resolution as the produce side (see loadablePayloads), so a
	// consume loader's board and gate agree on what may be requested.
	if payloadCode == "" {
		return nil, fmt.Errorf("no payload code specified")
	}
	if !slices.Contains(e.loadablePayloads(node, claim), payloadCode) {
		return nil, fmt.Errorf("payload %q not in allowed list for node %s", payloadCode, node.Name)
	}

	// Core orders the full under its per-loader lock, counting the unloader's
	// fulls in flight and on its windows. member is the operator's node: a
	// dedicated unloader routes to it, a shared one to a free window. The
	// source is the unloader's own inbound source, Core's copy (AnySource when
	// it has none).
	// PIN: TestRequestFullBin_PullsFromTheUnloadersInboundSource
	dl, lerr := e.loaders().LoaderAt(domain.NodeID(node.CoreNodeName), domain.RoleConsume)
	if lerr != nil {
		return nil, fmt.Errorf("node %s: resolve unloader: %w", node.Name, lerr)
	}
	if dl == nil {
		return nil, fmt.Errorf("node %s: not a configured unloader", node.Name)
	}
	res, err := askOrRefuse[protocol.LoaderRetrieveResponse](e, protocol.AskLoaderRetrieve, protocol.LoaderRetrieveRequest{
		LoaderKey: string(dl.ID()), Direction: protocol.LoaderRetrieveFull, Origin: protocol.LoaderAskOperator,
		PayloadCode: payloadCode, MemberNode: node.CoreNodeName, Count: 1,
		OriginID: reqOrigin.ID, OriginClass: reqOrigin.Class,
		AnySource: dl.InboundSource() == "",
		// The operator confirms after processing the bin: Core's sweep must not
		// confirm it on arrival.
		SkipAutoConfirm: true,
	})
	if err != nil {
		return nil, fmt.Errorf("node %s: request full: %w", node.Name, err)
	}
	if len(res.Created) == 0 {
		return nil, fmt.Errorf("%s", noneOrderedSentence(node.Name, "full", res))
	}
	return e.trackAskedOrder(nodeID, node, res.Created[0], false), nil
}

// errStageTwoAsksNothing is the refusal of every door that would ask a carrier
// into a window of a two-stage unloader's stage 2 (TakesBare): REQUEST EMPTY,
// REQUEST FULL and PULL FROM MARKET. Stage 1, or Core's stage-2 pull, brings
// every cart there.
func errStageTwoAsksNothing(node string) error {
	return fmt.Errorf("node %s is a stage 2: its carts come from stage 1, so nothing is asked into it", node)
}

// loadOntoLabelledCarrier answers a LOAD at a window whose carrier already
// carries a label: a replace when it is a partial of the part (Core's answer
// is the LOAD's), nil when the load is in fact done, else the refusal that
// names what frees the window or says what stands there.
func (e *Engine) loadOntoLabelledCarrier(node *processes.Node, read *processes.RuntimeState, claim *processes.NodeClaim, b protocol.NodeBinsRow,
	payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	// A LABELLED CARRIER AT 0 has no outbound move coming: Core will not send a
	// carrier with no units, and LOAD will not fill one with a label. The
	// operator clears it, then loads (row L item 5). (Not stocked: at or below
	// 0, as a ledger can go negative.) With units it is stock, and waits.
	if !b.Stocked {
		return fmt.Errorf("bin at node %s is labelled %s but holds 0 — confirm it is empty, CLEAR it, then load", node.Name, b.PayloadCode)
	}
	loadable := slices.Contains(e.loadablePayloads(node, claim), b.PayloadCode)
	// A partial of its part is replaced (REPLACE PARTIAL): Core clears the
	// carrier and loads the new count in one transaction
	// (protocol.LoadExpectReplace). Below capacity only, and not at a stage 2.
	// PIN: TestPin_ALoadOnAPartialOfItsPartReplacesIt
	if b.Partial && loadable && !claim.TakesBare && (payloadCode == "" || payloadCode == b.PayloadCode) {
		req, err := e.loadRequest(node, b, protocol.LoadExpectReplace, b.PayloadCode, uopCount, manifest)
		if err != nil {
			return err
		}
		return e.askLoad(node, read, claim, req)
	}
	// A LOAD whose reply was lost: Core loaded the carrier, so file the
	// outbound now (loadedSendOut, whose guards refuse a move already owed).
	// PIN: TestPin_ALoadWhoseReplyWasLostFilesItsOutboundOnTheRetry
	if loadable && e.loadedSendOut(node, claim, b.PayloadCode, b.BinID, b.BinID) {
		log.Printf("bin_ops: LOAD at %s found %s already loaded with no outbound owed (a lost reply); outbound filed",
			node.Name, b.PayloadCode)
		return nil
	}
	// A home has no outbound move to wait for: say what stands there.
	// PIN: TestPin_AHomeSaysWhatStandsThere
	if !claim.TakesBare && !e.hasOutbound(node, claim) {
		switch {
		case payloadCode != "" && payloadCode != b.PayloadCode:
			return fmt.Errorf("%s holds %s, not %s", node.Name, b.PayloadCode, payloadCode)
		case b.UOPCapacity > 0 && !b.Partial:
			return fmt.Errorf("%s already holds a full bin of %s", node.Name, b.PayloadCode)
		default:
			return fmt.Errorf("%s already holds a bin of %s", node.Name, b.PayloadCode)
		}
	}
	return fmt.Errorf("bin at node %s already loaded with %s — wait for outbound move", node.Name, b.PayloadCode)
}

// PushBin releases a held cart: the operator sent it on its way. The ask is
// bin.push; Core clears the hold and the demand resolver finds the bin
// sourceable on its next pass. A refused push redraws the window from Core's
// rows before its sentence shows - the same courtesy a LOAD's refusal gets.
func (e *Engine) PushBin(binID int64) error {
	_, err := askLateOrRefuse(e, protocol.AskBinPush, protocol.BinPushRequest{BinID: binID},
		func(late *protocol.BinPushResponse, lerr error) {
			if lerr != nil {
				log.Printf("bin_ops: PUSH bin %d, answered late: %v", binID, lerr)
			}
		})
	if errors.Is(err, ErrAskPending) {
		return fmt.Errorf("push bin: %w", err)
	}
	if err != nil {
		return fmt.Errorf("push bin: %w", e.refused(err))
	}
	return nil
}
