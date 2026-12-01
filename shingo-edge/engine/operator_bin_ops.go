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

// operatorRequestOrigin opens — or joins — the cell demand episode for an
// operator asking for material at a node, and returns the origin to stamp on
// the order that request creates.
//
// THIS PATH HAD NO EPISODE AT ALL. The button an operator presses at a node to
// ask for parts is the plainest demand the plant has, and it created its order
// without opening anything, so every one of those orders reached Core with no
// origin and was classified — correctly, given what it carried — as an orphan.
// The effect was that ordinary cell demand did not appear on the episode
// surface: not mislabelled, absent. The only episodes anyone ever saw were
// changeovers, which are long-lived, and thresholds.
//
// openCellEpisode was built for this. Its own doc names "an operator push" as
// the common case for JOINING, and EpisodeTriggerOperator is described as "the
// HMI button" — the machinery was written and never wired to the door it
// describes.
//
// Attribution never blocks transport. An episode that cannot be opened logs and
// returns an empty origin, and the order is created unattributed exactly as it
// is today — the same posture operator_stations and operator_produce take, for
// the reason stated there: a wrong class here is indistinguishable from a real
// answer, so say nothing and let Core classify.
// ── AND IT NO LONGER TAKES A DIRECTION ────────────────────────────────────
//
// It used to, and both callers passed the SUPPLY spelling. That was right for
// RequestFullBin, whose claim is guarded to consume. It was WRONG for
// RequestEmptyBin, whose claim is guarded to produce (`only produce nodes
// request empty bins`) — so a produce cell asking for an empty opened a second
// episode in the consume vocabulary, alongside the one RequestProduceSwap opens
// for the very same cell and payload. One cell, one circle, two open episodes,
// and neither could see the other's orders.
//
// Under §R.87 that is the defect, not the labelling: the episode IS the circle,
// and a produce cell's circle is empty in, fill, full out. Taking the role off
// the claim collapses those two rows into the one episode that was always meant
// to be there, and removes the parameter a caller could get wrong.
//
// expected is the number of orders this press creates, the episode's
// denominator: one for a loader's empty or full, the plan's own count for a
// produce line's empty-bin request, which can be a swap of two legs or an empty
// with a prime for each vacant paired position.
func (e *Engine) operatorRequestOrigin(node *processes.Node, claim *processes.NodeClaim, remaining, expected int) ordermgr.Origin {
	// Discretionary means the operator asked while still above the reorder
	// point — a pull they chose rather than one the level forced. Same
	// predicate as the produce and station paths so the flag means one thing.
	discretionary := claim != nil && claim.ReorderPoint > 0 && remaining > claim.ReorderPoint

	originID, _, err := e.openCellEpisode(
		node.ProcessID, claim,
		protocol.EpisodeTriggerOperator,
		expected,
		remaining,
		discretionary,
	)
	if err != nil {
		e.logFn("demand_episode: open episode for operator request node=%s: %v", node.Name, err)
	}
	if originID == "" {
		return ordermgr.Origin{}
	}
	return ordermgr.Attached(originID)
}

// loadablePayloads returns the payload codes an operator may load or request at
// this manual_swap loader node: the Core loader's set at the node, else the
// claim's own list. Resolved from the loader store — the SAME resolver the
// operator board uses in station_service — so the board and this gate never
// disagree: the operator must be able to load every payload their board offers.
//
// It is deliberately NOT gated by which style is active — a loader responds to
// what is called for, not the running style: a shared loader (e.g. SNF2 + SNF3)
// must accept either cell's payload, and an operator-driven loader stages ahead
// for upcoming styles. The loader's set is style-agnostic by construction.
//
// The claim's own list answers only where the loader names no payload for the
// node, or the node is no Core loader's (a stored claim before the first
// non-empty loader sync). Pinned by TestLoadablePayloads_PrefersAggregateOverStaleClaim.
//
// RESOLVED BY NODE, NOT BY THE CLAIM'S ROLE. Which role a loader is, is Core's
// fact, and asking the loader store for it through a claim's copy of it is how
// a live loader becomes invisible. LoaderForNode cannot be ambiguous —
// bin_loader_homes is UNIQUE on position_node_id, so a node belongs to exactly
// one loader whatever its role.
//
// AT A STAGE-2 WINDOW (TakesBare) the set adds every part the lines that source
// from this stage 2 take (Loader.StageTwoParts): what PARTIAL ON and FULL ON
// put on, which its own payload set (SPR's is empty) does not list. That costs
// one statement, the live claims, at a stage-2 window only; no Core read.
// Pinned by TestStageTwo_PartialOnLoadsAPartTheLinesSourceFromHere.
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

// LoadBin marks a bin at a manual_swap node as loaded with the given manifest,
// or, when the request carries none, with the one loadManifest builds from
// this Edge's catalog copy (the operator station sends none). Calls Core's
// HTTP API directly to set the manifest on the existing bin at that node. No
// transport order is created — the bin stays in place until a move order
// sends it to OutboundDestination.
//
// uopCount is absent-or-value: nil when nobody declared a count, in which case
// Core answers from the payload's standard pack. Core resolves it either way
// and returns what it wrote, and that answer — not this argument — is what
// gets seated on the node. See seatManuallyLoadedBin.
func (e *Engine) LoadBin(nodeID int64, payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	// A typed count is never negative (owner, 2026-11-19); Core refuses one
	// at bin.load too, and the floor keypad has no sign.
	if uopCount != nil && *uopCount < 0 {
		return fmt.Errorf("the count must be 0 or more (got %d)", *uopCount)
	}
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}

	// A1 (hop 2026-07-23): a paired / on-deck press-index position holds ONLY an
	// empty carrier — it is the slot a fresh empty waits on to be indexed onto
	// the core (front) position. LOAD always stamps a part number, and a stamped
	// part on a paired node is exactly what hung the Hopkinsville press-index
	// swap (KK21 stamped on PLN_02/05): the evac legs cleared the presses but the
	// index legs then saw the wrong-part on-deck bins as unavailable and hung.
	// Refuse the stamp on any node another claim names as a paired/on-deck
	// position, with a clear operator-facing message (surfaced as a toast). Runs
	// before requireLoaderClaim so a paired node gets THIS message, not the
	// generic "not a manual_swap node" — which is why that helper takes an
	// already-loaded claim instead of resolving one itself, and why moving this
	// check below it would silently swap the operator's diagnosis for a worse
	// one. Fail-open on a read error — a local
	// SQLite blip must not block a legitimate loader load; the guard is defense
	// in depth, not the only backstop.
	if onDeck, derr := e.db.IsPairedOnDeckNode(node.ProcessID, node.CoreNodeName); derr != nil {
		e.logFn("LoadBin: on-deck check for node %s failed: %v — allowing (fail-open on read error)", node.Name, derr)
	} else if onDeck {
		return fmt.Errorf("%s is an on-deck / paired position — it may hold only an empty carrier, never a stamped part. Load the part at the press's core (front) position instead", node.Name)
	}

	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}

	// Check that a bin is actually at this node and that it's empty.
	// Loading on top of an existing payload would silently overwrite the
	// manifest and double-trigger the side-cycle (bin already in flight to
	// outbound). The card stays clickable in stale views — server has to
	// refuse rather than rely on the UI gate.
	//
	// FROM THE BINS TABLE (site 4 of the reads), under the decision rule. A
	// table that may not be decided from, or a window it holds no row for,
	// refuses with its own sentence (BinsNotCurrent), never "no bin at node X —
	// request an empty bin first": that is a positive claim about the physical
	// world the Edge did not verify, told to an operator standing in front of
	// the bin, and it prescribes a corrective action that the request path then
	// refuses too.
	//
	// THE BIN IT CHECKED IS THE BIN IT LOADS: its id rides the load request, so
	// Core writes the carrier this check found empty rather than whichever one
	// its own query returns first.
	//
	// AND IT SAYS WHAT IT READ: the carrier's generation and that it carries no
	// part (protocol.LoadExpectBare; a labelled carrier is loadOntoLabelledCarrier's:
	// a replace, or a refusal). Core refuses the LOAD when either has changed
	// since, rather than loading over what stands there now, and its refusal's
	// rows redraw the table before its sentence shows.
	row, err := e.binsRowAt(node.CoreNodeName)
	if err != nil {
		return err
	}
	if !row.Occupied {
		return fmt.Errorf("no bin at node %s — request an empty bin first", node.Name)
	}
	if row.PayloadCode != "" {
		return e.loadOntoLabelledCarrier(nodeID, node, claim, row, payloadCode, uopCount, manifest)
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
	return e.askLoad(nodeID, node, claim, req)
}

// loadRequest is a LOAD's request (the bin.load ask's body): the carrier the
// tap read (row: its id and generation) and what it is in the door's terms
// (expect), the part, the count declared and the manifest (loadManifest).
// The bare LOAD and the replace (loadOntoLabelledCarrier) both build it here.
//
// NO LOCAL FALLBACK. An undeclared count travels as absence and Core
// resolves it from the payload's standard pack — the same template this
// used to fetch, read by the side that owns the ledger. Resolving it here
// as well meant two answers to one question, and the Edge's was the one
// with no way to say "I could not reach the template": the fetch reports
// every failure as a nil result, so the fallback quietly produced 0 and
// then wrote that 0 onto the node as if somebody had counted it.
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
// wait runs the same follow-up then, in this process.
func (e *Engine) askLoad(nodeID int64, node *processes.Node, claim *processes.NodeClaim, req *BinLoadRequest) error {
	loadResp, err := askLateOrRefuse(e, protocol.AskBinLoad, req,
		func(late *BinLoadResponse, lerr error) {
			if lerr != nil {
				log.Printf("bin_ops: LOAD at node %s, answered late: %v", node.CoreNodeName, e.refused(lerr))
				return
			}
			e.afterLoad(nodeID, node, claim, req.PayloadCode, late)
		})
	if errors.Is(err, ErrAskPending) {
		return fmt.Errorf("load bin: %w", err)
	}
	if err != nil {
		// A refusal redraws the window from Core's rows before its sentence.
		return fmt.Errorf("load bin: %w", e.refused(err))
	}
	e.afterLoad(nodeID, node, claim, req.PayloadCode, loadResp)
	return nil
}

// loadManifest is the manifest a LOAD writes: the one the request carried,
// unchanged, else the payload's template from this Edge's copy of Core's
// catalog (CatalogEntry.TemplateLines, the lines the load modal shows), each
// line's count derived from the declared count by protocol.ManifestItem's
// count rule (a template of one line is the declared count itself), with its
// description.
//
// THE EDGE BUILDS IT SO THE MODAL NEED NOT FETCH IT. The operator station used
// to build this in the browser from a per-tap manifest read, and on the
// Hopkinsville loader's Wi-Fi (1-2 s round trips with loss, 2026-11) that read
// failed as "Manifest timed out" before LOAD could be pressed. The arithmetic
// is the one the station's submitLoadBin did, so a bin loaded either way
// carries the same lines. A request with a manifest (the Production page,
// whose counts a person may edit; the sim; a screen still on the old script)
// is not rebuilt. Pinned by TestLoadBin_BuildsTheManifestFromTheCatalog.
//
// A payload the copy has no row for has no template and is refused, as the
// modal said "No manifest template for this payload"; a request with no count
// is refused too, because the count is what the lines are scaled by and the
// standard pack is Core's to resolve, not this copy's.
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
// inside the tap's wait or after it.
func (e *Engine) afterLoad(nodeID int64, node *processes.Node, claim *processes.NodeClaim, payloadCode string, loadResp *BinLoadResponse) {
	// CORE'S ANSWER IS THE COUNT, and everything downstream of here uses it
	// rather than the argument. Core resolved the number it actually wrote to
	// the ledger — the operator's when they declared one, the standard pack
	// when they did not — so this is the same value the bin now carries, and
	// seating anything else puts the Edge and the ledger into disagreement
	// about a carrier both of them can see.
	seatedUOP := int64(loadResp.UOPRemaining)
	// The carrier Core loaded, which a stage 2's send-out names (loadedSendOut).
	cart := loadResp.BinID

	// The operator's tap on LOAD is the explicit confirmation that the L1
	// retrieve_empty arrived and has been filled. Confirming the L1 here
	// transitions it delivered → confirmed and sends a delivery receipt to Core.
	// An L1 Core already confirmed (its auto-confirm sweep, for a Core-born
	// empty) is not found here and takes the branch below; either way the L2 is
	// filed by this LOAD, after the confirm (loadedSendOut).
	//
	// The operator is the instrument for what the window now holds: the same
	// write the branch below makes through seatManuallyLoadedBin. Pinned by
	// TestPinD3a_LoadAfterEcho_ConfirmsTheL1AndFilesOneL2.
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(payloadCode)), domain.CarrierFromOperator)
	if l1ID, l1Confirmed := e.confirmDeliveredAt(node.CoreNodeName, true, seatedUOP); l1Confirmed {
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
		// Belt-and-suspenders: set active_bin_id directly from Core's LoadBin
		// response. The delivered handler also sets it
		// from the L1 order's BinID, but if Core's order.delivered envelope
		// arrived without bin_id (multi-bin order, or pre-fix Core build)
		// the event handler ends up with nil. The LoadBin response is the
		// authoritative pointer at this exact moment.
		if loadResp != nil && loadResp.BinID > 0 {
			if e.inventoryDelta != nil {
				if err := e.inventoryDelta.BindActiveBin(nodeID, loadResp.BinID, loadResp.DeltaEpoch); err != nil {
					log.Printf("bin_ops: bind active bin for node %d: %v", nodeID, err)
				}
			}
		}
		// Flush trigger: bin-loader confirm is the produce/manual_swap
		// loader-side boundary at which the outgoing bin is "done" —
		// any accumulated deltas attributed to that bin should ship
		// before the new bin starts driving counts. Periodic 5s flush
		// would catch them eventually, but firing here makes the audit
		// trail align with the operator action.
		if e.inventoryDelta != nil {
			e.inventoryDelta.Flush()
		}
		e.clearRefusalOnLoad(node.CoreNodeName, payloadCode)
		return
	}

	// No delivered L1 here: the operator loaded a bin placed at the loader by
	// hand, or Core already confirmed the empty that brought it (its auto-confirm
	// sweep, for a Core-born L1). Seat the bin and file the L2 (loadedSendOut)
	// so it still goes to outbound. active_bin_id comes from Core's LoadBin
	// response — that's the authoritative pointer to the bin physically at this
	// slot, regardless of whether any order was tracking it.
	claimIDPtr := persistedClaimID(claim)
	var activeBinID *int64
	var deltaEpoch int64
	if loadResp != nil && loadResp.BinID > 0 {
		v := loadResp.BinID
		activeBinID = &v
		deltaEpoch = loadResp.DeltaEpoch
	}
	e.seatManuallyLoadedBin(node, claimIDPtr, activeBinID, deltaEpoch, int(seatedUOP), payloadCode)
	e.loadedSendOut(node, claim, payloadCode, 0, cart)

	e.clearRefusalOnLoad(node.CoreNodeName, payloadCode)
}

// clearRefusalOnLoad is CLEAR-ON-LOAD, the NORMAL end of a supply refusal. The
// parts arrived, the operator loads them, and the card goes back to normal
// without anyone having to remember to undo anything. Both LOAD paths run it —
// the side cycle confirming its L1 and the fallback with none in flight — since
// the operator loaded the part either way.
//
// It has to be explicit rather than left to the order going terminal: the
// order lags the load, and in that gap the card would still read REFUSED
// about material the operator is standing there holding. They just fixed it;
// the screen should say so.
//
// Closed goes to Core and the other Edges only when a row was deleted. Best-
// effort and last: a failed delete must not fail the load, and a stale refusal
// is visible and undoable, where a lost load is neither.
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
// core node, treating the operator's tap as the receipt acknowledgement: LOAD at
// a loader confirms the empty-in (L1, retrieveEmpty=true) with the count Core
// seated, CLEAR at an unloader confirms the full-in (U1, retrieveEmpty=false)
// with 0 — the bin is empty once the operator has processed the contents.
// Direction and count are the caller's, stated at the call, because the two taps
// differ in exactly those two facts and nothing else.
//
// Returns (orderID, true) when an order was actually confirmed; (0, false)
// otherwise (none delivered, or the confirm transition itself failed).
//
// Looks the order up by the CORE NODE (delivery_node), NOT by the process_node
// the operator acted at. On a loader shared across styles/cells one core node
// has many process_node rows, and the staged order may be tracked against a
// different row than the operator's station — a process-node-scoped query then
// misses it, the tap falls through, and the order orphans at `delivered` while
// the bin still ships (plant 2026-06-01). A core node is one physical slot, so
// there is at most one delivered bin there to confirm. Querying delivery_node
// also sidesteps a drifted runtime.ActiveOrderID (a prior fallback overwrites it
// with the L2 move ID).
//
// The lookup matches either spelling of the empty-in's type — Core's echo
// rewrites retrieve to retrieve_empty (see ListDeliveredRetrieveByDeliveryNode).
// Pinned by TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount,
// TestPinConfirmL1_FindsTheEchoedTypeSpelling and the TestConfirmUnloaderU1OnClear_*
// family.
func (e *Engine) confirmDeliveredAt(coreNodeName string, retrieveEmpty bool, finalCount int64) (int64, bool) {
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
	if err := e.orderMgr.ConfirmDelivery(id, finalCount); err != nil {
		log.Printf("bin_ops: confirm %s %d on %s: %v", leg, id, tap, err)
		return 0, false
	}
	return id, true
}

// seatManuallyLoadedBin writes what a hand-load just put on a node: the runtime
// binding, and what the carrier is.
//
// THE OPERATOR IS THE INSTRUMENT HERE. A manual load has no delivery envelope
// behind it, so their selection is not a weaker answer than Core's — it is the
// only one. They chose payloadCode and it was validated against what this node
// accepts, which makes it exactly the statement the resident identity is for.
//
// A HAND LOAD IS NOT A CART AN ORDER OF THIS EDGE'S DELIVERED (D4): the seat's
// standing hold is dropped in the load's own transaction, with one
// hold_dropped (no_carrier) row by edge:manual-load, the no-cart stretch ends
// with it, and a stopped seat's stop is lifted (U1), all in the load's own
// transaction (bindEndingHold). Under the count lock, as every seat write.
func (e *Engine) seatManuallyLoadedBin(node *processes.Node, claimIDPtr, activeBinID *int64, deltaEpoch int64, uopCount int, payloadCode string) {
	if e.inventoryDelta != nil {
		e.countMu.Lock()
		_, err := e.bindEndingHold(node, nil, activeBinID, holdDropByManualLoad, holdDropByManualLoad, true, func(ex processes.DBTX) (bool, error) {
			return true, e.inventoryDelta.ManualLoad(ex, node.ID, claimIDPtr, activeBinID, deltaEpoch, uopCount)
		})
		e.countMu.Unlock()
		if err != nil {
			log.Printf("bin_ops: set runtime for node %d: %v", node.ID, err)
		}
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(payloadCode)), domain.CarrierFromOperator)
}

// ClearBin clears the manifest on the bin at a manual_swap node. For consume-role
// nodes (unloaders) it ALSO drives the side-cycle's empty-out (U2): the operator's
// CLEAR tap means "I processed this bin's contents; the now-empty bin is ready to
// go back." Used by unloaders after physical removal and for fixing mis-loads.
//
// The empty-out is driven by the CLEAR itself (createUnloaderEmptyOut), not by a U1
// retrieve completing. That is the whole point: a press/forklift-fed drain has NO
// inbound U1 (the press delivers the full directly), so the old U1-completion trigger
// never fired and the empty bin stranded at the window. Driving off the clear fires
// the U2 for an AMR-fed unloader (which still confirms its U1 here, receipt-ack style)
// and a directly-fed drain alike — one path, no double-fire.
//
// The empty-out is created AFTER the manifest clear has committed on Core. It used to
// be created before, on the reasoning that Core's bin record was "still coherent" — but
// the ordering bought nothing and cost a race: between the create and the clear, the
// bin Core hands the U2 still carries its payload, and a mover that reads it in that
// window carries a labelled carrier to the empty-totes destination. Creating it after
// the clear commits means the carrier a U2 ever names is already empty.
//
// It is still gated on a bin actually being present, and the clear itself is the
// answer: Core refuses to clear a node that holds no bin (400 "no bin at node",
// TestApiBinClear_NodeWithoutBin_Refuses) before it clears anything, so clearing an
// already-empty window returns that refusal and creates nothing — and a clear that
// succeeds proves a carrier was there. It still fires for EVERY consume drain, not
// just AMR-fed ones, which was the reason the create sat on the CLEAR in the first
// place.
//
// THE PRE-READ IS GONE. ClearBin used to read node-bins before the clear only to
// learn "was there a bin, and what did it hold". That was a Core round trip per CLEAR
// at every consume station, and it was wrong on a failed read: an unreachable
// node-bins answered "no bin", the clear then committed anyway, and the cleared
// carrier got no U2 (TestPinFold_ClearWhenThePreReadFails). The payload for the log
// line now rides the clear's own answer (cleared_payload_code); a Core too old to
// send it leaves the line blank and changes nothing else
// (TestPinFold_ClearAgainstTodaysCoreResponse).
//
// Post-clear, if the claim has AutoPush enabled, rePushOwnUnloaderIfUncovered asks
// Core for the next pull at this node's own unloader — a no-inbound drain asks
// nothing, so it's a no-op.
// ClearBin clears the bin at the consume-unloader window. binTypeCode is the
// dunnage type the operator selected at the confirm tap, sent as given; empty
// string sends none. The Edge never fills it in. At a two-stage unloader Core
// stamps the cart itself from the cart's own type — the stage-1 marker on a
// Full off, the carrier back on a stage-2 Send on — so the board posts a blank
// code there and the Edge passes it through
// (TestClearBin_BinTypeCodeAtACoreOwnedUnloader). layers is the height the
// operator declared with the CLEAR (the panel's height button), passed to Core
// as given; nil declares none (TestClearBin_DeclaredLayersReachCore).
//
// When the clear commits but the unloader has nowhere to send the carrier
// (createUnloaderEmptyOut finds no outbound), the bookkeeping below still runs
// and ClearBin returns an error that says the bin WAS cleared: the operator has
// to learn the carrier is staying, and a retry is not the fix
// (TestClearBin_NoOutboundTellsTheOperator).
//
// unload is the person's second tap on a carrier Core holds as an unfinished
// partial in its home: it is cleared anyway, booked as any clear. Without it
// Core refuses to clear one.
func (e *Engine) ClearBin(nodeID int64, binTypeCode string, unload bool, layers *int) error {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}
	if claim.ActsAsUnloader() {
		// Confirm any AMR-fed inbound (U1) — the operator's CLEAR tap IS the receipt
		// ack. A press/forklift-fed drain has no U1; the helper returns ok=false and
		// we proceed to the empty-out regardless (it no longer depends on a U1).
		// A stage-2 window (TakesBare, a produce loader) is worked as an unloader's
		// and confirms the same way (TestStageTwoPin_G2_...).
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
			if ferr := e.afterClear(nodeID, node, claim, late); ferr != nil {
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
	return e.afterClear(nodeID, node, claim, cleared)
}

// afterClear is a CLEAR's follow-up once Core has cleared the carrier: the
// empty-out at a consume window, the seat's zero under Core's new stamp, the
// carrier's identity, the push-driven re-offers. Run when the answer comes,
// whether inside the tap's wait or after it.
func (e *Engine) afterClear(nodeID int64, node *processes.Node, claim *processes.NodeClaim, cleared *BinClearResponse) error {
	// What the carrier held, for the CLEAR log line only — it does NOT ride the
	// empty-out (see createUnloaderEmptyOut for why the U2 names no part). Blank
	// from a Core that predates the field.
	clearedPayload := cleared.ClearedPayloadCode
	// Empty-out (U2): send the now-empty bin to the unloader's outbound (empty
	// totes). Fired off the CLEAR — so it runs for every window worked as an
	// unloader's (a consume drain, or a stage 2 whatever its role), not just ones
	// an AMR fed — but only after the clear has COMMITTED on Core, so the
	// carrier the U2 names is empty on Core's side too and not merely about to be.
	// The clear succeeding is what says a carrier was there (see the doc above).
	var notSent error
	if claim.ActsAsUnloader() {
		_, notSent = e.sendCartOut(node, claim, cleared.BinID)
	}
	claimIDPtr := persistedClaimID(claim)
	// Take the new generation stamp with the zeroed count, under the count
	// lock. The clear ended this carrier's life on Core and started the next
	// one; keeping the old stamp means every count reported for it from here
	// on is discarded.
	if err := e.setSeatCountLocked(nodeID, claimIDPtr, 0, cleared.BinID, cleared.DeltaEpoch); err != nil {
		log.Printf("bin_ops: set runtime for node %d: %v", nodeID, err)
	}
	// THE CLEAR IS AN IDENTITY EVENT, and it was not going through the doorway.
	// The three writers were delivery, hand-load and departure; CLEAR left the
	// previous occupant's part number standing on a carrier the operator had
	// just emptied, and the doorway's own header names that as the failure mode
	// — "a value held over from the previous occupant is a confident wrong
	// answer about this one".
	//
	// A KNOWN EMPTY carrier, not an unknown one. The operator is looking at it.
	// That distinction is why lineside_payload_known has to exist before this
	// call can be made: writing "" without the known bit would re-arm
	// binAtNode's claim fallback and put the claim's part number straight back
	// on the carrier, which is the cross product this pair was split to end.
	e.recordLinesideCarrier(nodeID, node.CoreNodeName, domain.KnownCarrier(""), domain.CarrierFromOperator)
	// The count that just went away, as Core counted it. Core records it durably
	// (ClearForReuseTx writes a bin_uop_ledger row with before->0 and op
	// clear_for_reuse, in the clear's own transaction); this line is what lets
	// somebody reading the Edge log find that row. It used to print this Edge's
	// runtime cache, which a window never learns, so every clear read 0.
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
	// Push-driven loader (operator-staged): the operator cleared the window, so
	// stage the next empty at the loader this window belongs to — only that one,
	// and only if it is operator-staged and not a stage 2 (rePushOwnLoader). The
	// walk over every operator-staged loader this replaced read Core once per
	// loader and could stage an empty at a loader whose window this tap did not
	// free.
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
// sends its cart out by the same rule (loadedSendOut). filed reports whether
// a move was made; notSent is the operator's "nowhere to send it".
//
// Double-tap guard, the same one PushEmptyOut carries: the order layer has no
// dedup for move orders, so a second CLEAR tap on the same carrier would mint a
// second U2 for it. Moving the create after the clear widened the window for
// that, because the clear is a round trip to Core. It asks for a live move
// carrying the cart the clear cleared, not for any move at the window: the
// previous cart's empty-out may still be live (waiting at a lane gate) when the
// next full lands and is cleared.
//
// It SKIPS the U2 rather than failing, which is where it differs from
// PushEmptyOut. There the empty-out IS the operation, so refusing it is the
// honest answer. Here the clear has already committed; returning an error
// would tell the operator their CLEAR failed when it did not, and a retry
// would then find no bin and create nothing at all.
//
// A read error skips the U2 too, matching PushEmptyOut's direction: a
// duplicate sends two robots for one bin, and the second finds nothing there.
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
// whether it filed one. At a loader's window it is the L2
// (fileLoadedOutbound), naming l2Bin (0 after a LOAD Core answered, as
// before). At a stage-2 window (TakesBare: the LOAD is PARTIAL ON) the cart
// leaves by the CLEAR's rule instead (sendCartOut, naming cart, Core's id for
// it): nothing where the stage is pulled directly, the line takes it off the
// window; else the move off the window to stage 2's outbound, naming no part.
// Pinned by TestStageTwo_PartialOnLoadsAPartTheLinesSourceFromHere.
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
	// FAILS CLOSED — no bin means refuse, never "push anyway". The window is
	// read from the bins table (site 5 of the reads): a table that may not be
	// decided from, or a window it holds no row for, refuses with its own
	// sentence (BinsNotCurrent), never "no bin": the carrier may still be there,
	// and nothing is pushed.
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
	// Double-tap guard: the order layer has no dedup for move orders, so two
	// rapid taps would each call createUnloaderEmptyOut and create two U2
	// orders for the same physical bin. Here the empty-out IS the operation, so
	// a live move carrying this cart — or a read that could not say — refuses
	// it; ClearBin runs the same check and skips instead. See emptyOutInFlight
	// for what it keys on.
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

// emptyOutInFlight is the double-tap check shared by ClearBin (sendCartOut, and
// so a stage 2's LOAD) and PushEmptyOut: is a non-terminal MOVE carrying this
// cart live? binID is Core's id for the
// carrier (the one the clear cleared, or the one PUSH EMPTY read on the window),
// and a move naming its bin records it from its birth (createMoveOrder). It
// returns the oldest one's ID for the log line. The CALLERS decide what a hit
// means — PushEmptyOut refuses, ClearBin skips its U2 (its clear has already
// committed) — and both treat a read error as "do not create".
//
// KEYED ON THE CART, not the window. It was keyed on any move at the process
// node, so a CLEAR skipped its empty-out while the previous cart's was still
// live, waiting at a lane gate after its lift, and the cleared cart stayed on
// the window with no move owed: the unloader pulled no more, and the plant ran
// out of empties (press-tranche2 round 3's sim, on main since 2026-09-22). A
// bin id of 0 (a Core that names none) keys no row, and the move it makes names
// no bin either. Pinned by TestPinDoubleTapGuard_KeysOnTheCart.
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

// createUnloaderEmptyOut fires the side-cycle empty-out (U2): a move of the now-empty
// bin from the unloader window to the unloader's outbound destination (e.g. empty
// totes). Called from ClearBin once the operator confirms a processed bin, so it fires
// for an AMR-fed unloader AND a press/forklift-fed drain — the latter has no inbound
// U1, so the old order-completion trigger (handleUnloaderFullInCompletion, now removed)
// never fired for it. A stage 2's PARTIAL ON (a LOAD at a TakesBare window not
// pulled directly) sends its cart out the same way (sendCartOut), so that move
// carries a partial and still names no part.
//
// Outbound resolves from the loader AGGREGATE (consume role), falling back to the
// claim — the same severing-the-legacy-claim source the old handler used. U2
// auto-confirms: outbound is an unattended supermarket node with no operator to tap
// CONFIRM (same rule as L2).
//
// THE U2 NAMES NO PART. Core reads a part on a move as "this carrier is fetched for
// part X", and three things follow from that, all wrong for a removal:
//
//   - tier 4 judges the resident carrier against the part's carrier rule
//     (binresolver BinUnavailableReason). A shared window's CLEAR picker offers the
//     union of its payloads' carrier types, so the operator can declare a type the
//     cleared part may not travel in; the U2 is then refused its own carrier and
//     parks as finder-node-empty while the carrier stands there;
//   - at a home-location (dedicated) unloader, tier 2 turns the move into a pool
//     Drain selection (sourceFromDedicatedLoader), rejects the just-cleared empty,
//     and drives out the oldest bin of that part anywhere in the pool;
//   - the destination is gated through payloadAllowedAt for a part the carrier no
//     longer holds.
//
// The carrier rule's own doc says a removal leg passes payloadCode "", and the
// ALN_006 removal ruling (allocator) binds by node, never by the order's payload
// tag. CreateMoveOrderForBin sends the carried payload as given and never
// back-fills it from a claim, so "" reaches the wire. The operator board
// attributes the move by source_node instead (cardModel in
// operator-window-state.js, and the modal's demand queue). Pinned by
// TestEmptyOut_EnvelopeNamesNoPart and, Core side,
// TestPayloadlessEmptyOut_SourcesAResidentThePartCouldNotCarry.
//
// IT NAMES ITS BIN. binID is Core's id for the carrier: the one the CLEAR's
// reply says it cleared, or the one PUSH EMPTY's own read found on the window.
// Core then lifts that carrier and no other, ends the move skipped once it has
// left the window, and types the order by it before dispatch claims it (Core's
// orders.named_bin_id: counted as coming into a levelled group, judged on its
// own type's level). 0 from a Core that sends no id moves whatever stands
// there, as before. Pinned by TestEmptyOut_ClearNamesTheBinItCleared and
// TestEmptyOut_PushEmptyNamesTheBinItRead.
//
// NO OUTBOUND IS AN ERROR, not a quiet return. It used to return nothing, so a
// CLEAR at an unloader with no outbound (or one pointing at itself) told the
// operator it worked while the carrier stayed in the window with no move owed.
// outboundFor logs the reason; the error is what reaches the operator, through
// ClearBin (which has already cleared, and says so) and PushEmptyOut (where the
// move is the whole operation, so it is a refusal). A failure to CREATE the move
// is still only logged.
//
// The bool reports whether the move was made (sendCartOut's filed).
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
// it asks Core for one (the loader retrieve ask, askLoaderEmpties); the swap modes
// (single_robot, two_robot, two_robot_press_index, sequential) plan and apply
// exactly what the produce request would, without its guards about the parts,
// so the robot choreography and the checks on the line are the produce
// request's. Any other mode is refused, and so is a stage-2 window (TakesBare,
// a produce loader): nothing is asked into it. Returns the primary order (the plain empty, the first swap leg, or
// the first prime); a second leg is tracked on the runtime row.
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
	// A SWAP-MODE LINE ASKS WHAT THE PRODUCE REQUEST ASKS, and nothing more: the
	// same guards on the line (guardLineRequest, under the cell's lock), the
	// same plan, the same orders. It used to ask CanAcceptOrders and count the
	// empties already inbound first, and those refused what the produce request
	// allowed: a line whose own changeover leg had landed, and a line holding a
	// bin another station had delivered. Both buttons on one line give one
	// answer.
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

	// Payload handling splits by mode:
	//
	//   - manual_swap (bin loader): an empty is a generic carrier, so the
	//     operator-initiated request is payload-AGNOSTIC. A blank payloadCode is
	//     the normal case — the order ships untagged, Core's planTransport
	//     sources any compatible empty, and LoadBin binds the real payload when
	//     the operator fills it. A non-blank code (direct API caller, or a
	//     future carrier picker) is still validated against the loadable set.
	//
	//     Blank sourcing assumes the loader is SINGLE-CARRIER unless it declares
	//     a carrier mix. Which carrier type an empty going to a loader window
	//     should be is Core's call, from the loader's declared mix and the
	//     window's capability (wantedBinType, dispatch/source_finder_want.go), so
	//     the order needs no carrier field. A loader that declares no mix — every
	//     loader today — gets "" from wantedBinType and takes the first compatible
	//     empty, which on a loader spanning several carrier types can be the
	//     wrong container.
	//
	//   - a swap-mode line (above): the empty is the claim's, planned and
	//     created by the produce request's own path, which reads the claim and
	//     not this argument. The code is neither required nor checked there: a
	//     check of an argument nothing reads refuses requests for no reason.
	if claim.IsLoaderNode() {
		if payloadCode != "" && !slices.Contains(e.loadablePayloads(node, claim), payloadCode) {
			return nil, fmt.Errorf("payload %q not in allowed list for node %s", payloadCode, node.Name)
		}
		// The operator asking for an empty IS the demand, so the cell episode opens
		// (or is joined) before anything is created and the order can name its cause.
		reqOrigin := e.operatorRequestOrigin(node, claim, runtime.RemainingUOPCached, 1)
		return e.requestEmptyAtManualSwapLoader(nodeID, node, claim, payloadCode, reqOrigin)
	}
	// A mode outside the configurable set: the retired "simple", or blank. No
	// door stores one and neither plant holds one; it had an arm of its own
	// here, a plain retrieve. Pinned by
	// TestRequestEmptyBin_AModeOutsideTheConfigurableSetIsRefused.
	return nil, fmt.Errorf("node %s: swap mode %q takes no request; set the line's swap mode", node.Name, claim.SwapMode)
}

// requestEmptyAtManualSwapLoader is RequestEmptyBin's manual_swap arm, lifted out
// whole. It returns on every path, which is what made it liftable — and the same
// property dc97331c relied on when it found the two blocks below this one were
// unreachable.
//
// EXTRACTED FOR THE CEILING, and the ceiling is real. dc97331c trimmed
// RequestEmptyBin from 65 to 60 statements and wrote down that the file then held
// two functions sitting at exactly 60 — "both one statement from the ceiling".
// d030a8ca added the press-index prime guard, which is correct and belongs there,
// and the function went to 64. Shaving it back to exactly 60 would have restored
// the same trap for the next person with a legitimate guard to add, so the arm
// moves out instead and the caller gets headroom rather than a fresh tripwire.
//
// CORE ORDERS THE EMPTY. The operator asks for one (want=1) through the
// loader.retrieve ask (askLoaderEmpties): Core counts what is in flight across the
// loader, what stands on its windows and which are spoken for, and makes the
// order or says why not (Skipped, or HeldBy per window). The order is Core's,
// projected here; the node's runtime points at it when the projection is in
// (it is enqueued before the answer, on the same stream). A manual_swap
// loader's empty never auto-confirms on Core's side either: the operator
// confirms after loading.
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

// RequestFullBin asks Core for a full bin of the given payload at a
// manual_swap consume node, never a stage 2's. Core queues the order if no full bins of that
// payload are available. It is the loader retrieve ask, as the unloader's
// automatic U1 is, so both are counted by the one decision on Core.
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
	// A stage 2 is refused whatever its role: a consume one listing a part
	// used to ask Core for a full into a window stage 1 feeds
	// (TestStageTwoPin_G4_RequestsAtAStageTwoWindow).
	if claim.TakesBare {
		return nil, errStageTwoAsksNothing(node.Name)
	}
	if ok, reason := e.CanAcceptOrders(nodeID); !ok {
		return nil, fmt.Errorf("node %s unavailable: %s", node.Name, reason)
	}

	// Same for a full-carrier request on the consume side: the press asking to
	// be fed is cell demand, and it had no episode either.
	reqOrigin := e.operatorRequestOrigin(node, claim, runtime.RemainingUOPCached, 1)

	// Validate payload code against the loader's Core-owned payload set — same
	// aggregate-first resolution as the produce side (see loadablePayloads), so a
	// consume loader's board and gate agree on what may be requested.
	if payloadCode == "" {
		return nil, fmt.Errorf("no payload code specified")
	}
	if !slices.Contains(e.loadablePayloads(node, claim), payloadCode) {
		return nil, fmt.Errorf("payload %q not in allowed list for node %s", payloadCode, node.Name)
	}

	// CORE ORDERS THE FULL (the loader retrieve ask, a person's full): Core
	// counts the unloader's fulls in flight, what stands on its windows and
	// which are spoken for, plant-wide and under its per-loader lock, and makes
	// the order or says why not. This button and the automatic U1 are one
	// decision there.
	//
	// member = the operator's node. A dedicated unloader routes the full to that
	// position; a shared unloader ignores member and Core assigns a FREE window.
	//
	// Source is the unloader's inbound source, Core's own copy (the ask names
	// none): the FG supermarket it pulls from, not a stored claim's
	// inbound_source authored on another screen (the shape of Hopkinsville
	// 2026-05-14). An unloader with none has Core search the plant (AnySource),
	// as the Edge's own order with no source did. Pinned by
	// TestRequestFullBin_PullsFromTheUnloadersInboundSource.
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
func (e *Engine) loadOntoLabelledCarrier(nodeID int64, node *processes.Node, claim *processes.NodeClaim, b protocol.NodeBinsRow,
	payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	// A LABELLED CARRIER AT 0 has no outbound move coming: Core will not send a
	// carrier with no units, and LOAD will not fill one with a label. The
	// operator clears it, then loads (row L item 5). (Not stocked: at or below
	// 0, as a ledger can go negative.) With units it is stock, and waits.
	if !b.Stocked {
		return fmt.Errorf("bin at node %s is labelled %s but holds 0 — confirm it is empty, CLEAR it, then load", node.Name, b.PayloadCode)
	}
	loadable := slices.Contains(e.loadablePayloads(node, claim), b.PayloadCode)
	// A PARTIAL OF ITS PART IS REPLACED. The floor takes the partial tote off
	// and sets a full one on, then taps LOAD (REPLACE PARTIAL on the board).
	// Core clears the carrier and loads the new count in one transaction
	// (protocol.LoadExpectReplace), so the record says the partial's count left
	// the spot and a new tote arrived. Below its capacity only (Core's Partial;
	// false with no capacity), so a full carrier, and a LOAD whose reply was
	// lost at a full count, keep the arms below. Not at a stage 2, whose
	// partials are PARTIAL ON's. Pinned by TestPin_ALoadOnAPartialOfItsPartReplacesIt.
	if b.Partial && loadable && !claim.TakesBare && (payloadCode == "" || payloadCode == b.PayloadCode) {
		req, err := e.loadRequest(node, b, protocol.LoadExpectReplace, b.PayloadCode, uopCount, manifest)
		if err != nil {
			return err
		}
		return e.askLoad(nodeID, node, claim, req)
	}
	// A LOAD WHOSE REPLY WAS LOST. Core loaded the carrier and the reply timed
	// out, so the Edge never filed the loader's outbound move; the retry lands
	// here, and a refusal naming "wait for outbound move" waits for a move
	// nothing will file (Lane 0 calibration run, PLK_X2). A carrier of a part
	// this loader loads, with units, at a window that owes no outbound, is that
	// carrier: file its outbound now (loadedSendOut). fileLoadedOutbound owns
	// the owed-move guard, and at a stage 2 sendCartOut's guard on the cart
	// does, so a window whose outbound is already filed still refuses; a stage
	// 2 pulled directly files none and refuses too.
	if loadable && e.loadedSendOut(node, claim, b.PayloadCode, b.BinID, b.BinID) {
		log.Printf("bin_ops: LOAD at %s found %s already loaded with no outbound owed (a lost reply); outbound filed",
			node.Name, b.PayloadCode)
		return nil
	}
	// A HOME HAS NO OUTBOUND MOVE TO WAIT FOR, so it is not told to wait for
	// one (SPR SMN_029, 2026-11-17: nine taps, each "wait for outbound move").
	// It says what stands there.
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
