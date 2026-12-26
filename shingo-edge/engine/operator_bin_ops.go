package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingoedge/corelink"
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
// Attribution should never block transport: an episode that cannot be opened
// logs and returns no origin, and Core classifies the order.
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

// BinSeen is the bin a press was made on, as the page drew it when the person
// opened the button: which bin, and which load of it (bins.delta_epoch). The
// press names it whatever stands at the node by now, and Core refuses one that is
// no longer there, or that has been loaded or emptied since.
type BinSeen struct{ BinID, Epoch int64 }

// drewNoBin refuses a press made where the page drew no bin. It could name none,
// and Core reads that as whichever bin stands there. While the station cannot
// say what does, its refusal is that Core has not answered.
// PIN: TestBinPress_FromATileThatDrewNoBin
func (e *Engine) drewNoBin(node *processes.Node, seen BinSeen) error {
	if seen.BinID != 0 {
		return nil
	}
	if _, err := e.pressedRow(node.CoreNodeName); err != nil {
		return err
	}
	return fmt.Errorf("the screen showed no bin at %s: look again, then press", node.Name)
}

// LoadBin marks the bin seen at a manual_swap node as loaded with the given
// manifest, or, when the request carries none, with the one loadManifest builds
// from this Edge's catalog copy. It asks Core to set the manifest on that bin; no
// transport order is created. uopCount is absent-or-value: nil when nobody
// declared a count, and Core answers from the payload's standard pack (or
// refuses, in a partial home of the part and for a part with no standard pack,
// where a count is required); a declared count is 1 or more. Core returns what
// it wrote, and that, not this argument, is seated on the node
// (seatManuallyLoadedBin).
func (e *Engine) LoadBin(nodeID int64, seen BinSeen, payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	// A typed count is 1 or more (errLoadOfZero, for 0 and for a negative,
	// which the floor keypad cannot type), refused here before the replace
	// branch and before Core is asked.
	if uopCount != nil && *uopCount < 1 {
		return errLoadOfZero
	}
	node, _, claim, err := e.loadActiveNode(nodeID)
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

	// The bin must carry no part: loading over one would overwrite the manifest.
	// The station's row says so only while it is of the bin and load the person
	// saw; of any other it says nothing about theirs, which goes to Core as a
	// bare bin (protocol.LoadExpectBare) for Core to refuse.
	row, err := e.pressedRow(node.CoreNodeName)
	if err != nil {
		return err
	}
	if !row.Occupied {
		return fmt.Errorf("no bin at node %s — request an empty bin first", node.Name)
	}
	if err := e.drewNoBin(node, seen); err != nil {
		return err
	}
	if row.PayloadCode != "" && seen == (BinSeen{row.BinID, row.Epoch}) {
		return e.loadOntoLabelledCarrier(node, claim, row, payloadCode, uopCount, manifest)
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
	req, err := e.loadRequest(node, seen, protocol.LoadExpectBare, payloadCode, uopCount, manifest)
	if err != nil {
		return err
	}
	return e.askLoad(node, req)
}

// loadRequest is a LOAD's request (the bin.load ask's body): the bin the person
// saw (its id and generation) and what it is in the door's terms
// (expect), the part, the count declared, the manifest (loadManifest) and the
// row it is pressed at. Core sends the bin on (CoreSends).
// The bare LOAD and the replace (loadOntoLabelledCarrier) both build it here.
// An undeclared count travels as absence: the standard pack is Core's to
// resolve, from the template it owns.
func (e *Engine) loadRequest(node *processes.Node, seen BinSeen, expect, payloadCode string, uopCount *int64, sent []protocol.IngestManifestItem) (*BinLoadRequest, error) {
	manifest, err := e.loadManifest(payloadCode, uopCount, sent)
	if err != nil {
		return nil, err
	}
	items := make([]BinLoadItem, len(manifest))
	for i, m := range manifest {
		items[i] = BinLoadItem(m)
	}
	pressed, err := e.pressRow(nil)
	if err != nil {
		return nil, err
	}
	return &BinLoadRequest{
		NodeName:    node.CoreNodeName,
		BinID:       seen.BinID,
		Epoch:       seen.Epoch,
		Expect:      expect,
		PayloadCode: payloadCode,
		UOPCount:    uopCount,
		Manifest:    items,
		CoreSends:   true,
		PressRow:    pressed,
	}, nil
}

// askLoad sends a LOAD to Core. The tap is the receipt of the delivered empty
// (L1), queued ahead of the press, so a LOAD Core refuses, or one whose answer
// is never heard, has received the empty that stands there.
// PIN: TestLoadBin_TheEmptysReceiptGoesAheadOfTheAsk
func (e *Engine) askLoad(node *processes.Node, req *BinLoadRequest) error {
	e.confirmDeliveredAt(node.CoreNodeName, true)
	a, p, err := e.askPress(node.ID, protocol.AskBinLoad, req)
	return tapSays("load bin", a, p, err)
}

// tapSays is what a LOAD, a CLEAR or a PUSH returns to the tap: its error
// (tapError), Core's refusal under what the tap was doing, else what its
// follow-up said (press.said).
func tapSays(doing string, a *protocol.EdgeAnswer, p *press, err error) error {
	switch {
	case err != nil:
		return tapError(doing, err)
	case !a.OK():
		return fmt.Errorf("%s: %w", doing, refusalOf(a))
	}
	return p.said
}

// tapError is a press's error as its tap returns it. A sentence that names its
// own button, of a press still waiting for Core (PressOut) or one Core does not
// get (corelink.NotTaken), stands alone; any other goes under what the tap was
// doing.
// PIN: TestCoreAnswers_AnOlderCoreGetsNoPress, TestPress_IsKeptUntilCoreAnswers
func tapError(doing string, err error) error {
	var out *PressOut
	var not *corelink.NotTaken
	switch {
	case errors.As(err, &out):
		return out
	case errors.As(err, &not):
		return not
	}
	return fmt.Errorf("%s: %w", doing, err)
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

// afterLoad is a LOAD's follow-up once Core has loaded the carrier: the seat
// bound to Core's count and stamp and the carrier's identity, while the seat may
// take them (takesAnswer), the supply refusal it ends, and the bin's trip out as
// Core wrote it (tookTrip, whose error it returns). The count is Core's, the one
// it wrote to the ledger (the declared count, or the standard pack).
func (e *Engine) afterLoad(at pressedAt, p *press, loaded *BinLoadResponse) error {
	if e.takesAnswer(at, loaded.BinID, loaded.DeltaEpoch) {
		e.seatManuallyLoadedBin(at.node, persistedClaimID(at.claim), loaded.BinID, loaded.DeltaEpoch, loaded.UOPRemaining, p.PayloadCode)
	} else {
		e.logRefusedCartWrite("LOAD's count", at.node.ID, at.node.CoreNodeName, fmt.Sprintf("bin %d", loaded.BinID), "")
	}
	e.clearRefusalOnLoad(at.node.CoreNodeName, p.PayloadCode)
	return e.tookTrip(at.node, "bin loaded", loaded.SentOrder, loaded.NoTrip)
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
// empty-in (L1, retrieveEmpty=true), CLEAR at an unloader the full-in (U1,
// retrieveEmpty=false), each before it asks Core. Neither knows a count then,
// so the receipt says 0. It returns the order and true when one was confirmed.
// It looks the order up by core node (delivery_node), not by process node: a
// loader shared across cells has several process_node rows for one slot. Either
// spelling of the empty-in's type matches (ListDeliveredRetrieveByDeliveryNode).
// PIN: TestPinConfirmL1_OldestDeliveredAtTheCoreNode, TestPinConfirmL1_FindsTheEchoedTypeSpelling
func (e *Engine) confirmDeliveredAt(coreNodeName string, retrieveEmpty bool) (int64, bool) {
	what, tap, leg := "full-ins", "clear", "U1"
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
	if err := e.orderMgr.ConfirmDelivery(id, 0); err != nil {
		log.Printf("bin_ops: confirm %s %d on %s: %v", leg, id, tap, err)
		return 0, false
	}
	log.Printf("bin_ops: confirmed %s order %d on operator %s at node %s", leg, id, tap, coreNodeName)
	return id, true
}

// seatManuallyLoadedBin writes what a hand-load just put on a node: the runtime
// binding and what the carrier is, with the operator as the instrument (a
// manual load has no delivery envelope behind it). A hand load is no cart this
// Edge's order delivered: the seat's standing hold is dropped in the load's own
// transaction, with one hold_dropped (no_carrier) row by edge:manual-load, and a
// stopped seat's stop is lifted (bindEndingHold). Under the count lock.
func (e *Engine) seatManuallyLoadedBin(node *processes.Node, claimIDPtr *int64, binID, deltaEpoch int64, uopCount int, payloadCode string) {
	if sink := e.deltaSink(); sink != nil {
		e.countMu.Lock()
		_, err := e.bindEndingHold(node, nil, &binID, holdDropByManualLoad, holdDropByManualLoad, true, func(ex processes.DBTX) (bool, error) {
			return sink.ManualLoad(ex, node.ID, claimIDPtr, binID, deltaEpoch, uopCount)
		})
		e.countMu.Unlock()
		if err != nil {
			log.Printf("bin_ops: set runtime for node %d: %v", node.ID, err)
		}
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(payloadCode)), domain.CarrierFromOperator)
}

// ClearBin clears the bin seen at a manual_swap node. At a window worked as an
// unloader's it confirms a delivered U1 (the tap is the receipt). Core writes
// the now-empty carrier's trip out (the U2) with the clear, one with no U1 too,
// as at a drain the line feeds directly. Core refuses to clear a node with no
// bin, so a clear that succeeds proves a carrier was there. binTypeCode (the
// dunnage type picked at the tap) and layers (the declared height) go to Core as
// given; unload clears an unfinished partial Core would refuse. A clear that
// stood while the carrier cannot leave returns a TripError saying so.
// PIN: TestPinFold_ClearAgainstTodaysCoreResponse, TestClearBin_BinTypeCodeAtACoreOwnedUnloader, TestClearBin_DeclaredLayersReachCore, TestClearBin_NoOutboundTellsTheOperator
func (e *Engine) ClearBin(nodeID int64, seen BinSeen, binTypeCode string, unload bool, layers *int) error {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}
	if err := e.drewNoBin(node, seen); err != nil {
		return err
	}
	if claim.ActsAsUnloader() {
		// The CLEAR tap is the receipt of an AMR-fed U1. A stage-2 window is
		// worked the same.
		e.confirmDeliveredAt(node.CoreNodeName, false)
	}
	count := e.countWaiting(node.CoreNodeName)
	row, err := e.pressRow(count)
	if err != nil {
		return fmt.Errorf("clear bin: %w", err)
	}
	a, p, err := e.askPress(node.ID, protocol.AskBinClear, protocol.BinClearRequest{NodeName: node.CoreNodeName,
		BinID: seen.BinID, Epoch: seen.Epoch, BinTypeCode: binTypeCode, Unload: unload, Layers: layers, CoreSends: true,
		PressRow: row, Count: count})
	return tapSays("clear bin", a, p, err)
}

// afterClear is a CLEAR's follow-up once Core has cleared the carrier: its trip
// out as Core wrote it (tookTrip, whose error it returns), the seat's zero under
// Core's new stamp and the carrier's identity, while the seat may take them
// (takesAnswer), and the push-driven re-offers.
func (e *Engine) afterClear(at pressedAt, _ *press, cleared *BinClearResponse) error {
	node, claim, nodeID := at.node, at.claim, at.node.ID
	// What the carrier held, for the log line only (the U2 names no part);
	// blank from a Core that predates the field.
	clearedPayload := cleared.ClearedPayloadCode
	notSent := e.tookTrip(node, "bin cleared", cleared.SentOrder, cleared.NoTrip)
	claimIDPtr := persistedClaimID(claim)
	// Core's zero with its new stamp (an old stamp discards every count after),
	// then the identity: a known empty, or binAtNode's claim fallback puts the
	// claim's part back on it. A seat that no longer holds the carrier Core
	// cleared takes neither.
	landed, err := false, error(nil)
	if e.takesAnswer(at, cleared.BinID, cleared.DeltaEpoch) {
		landed, err = e.setSeatCountLocked(processes.CarrierOf(at.seat), claimIDPtr, 0, cleared.BinID, cleared.DeltaEpoch, byClear)
	}
	switch {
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
	if claim != nil && claim.Role == protocol.ClaimRoleConsume && claim.AutoPush {
		e.rePushOwnUnloaderIfUncovered(node, node.CoreNodeName)
	}
	// Push-driven loader (operator-staged): stage the next empty at the loader
	// this window belongs to only (rePushOwnLoader).
	if claim != nil && claim.Role == protocol.ClaimRoleProduce {
		e.rePushOwnLoader(node)
	}
	return notSent
}

// TripError is a tap Core did while the bin has no trip out of its window: a
// LOAD or a CLEAR that stood, or a PUSH with nothing to send. The page shows it
// beside the tap's success (www writeTap), not as a refusal.
type TripError struct {
	Done string // what the tap did: "bin loaded", "bin cleared"; blank for a PUSH
	Why  string // Core's reason, in words (protocol.NoTrip.Say)
	Warn bool   // a person has something to do about it
}

func (t *TripError) Error() string {
	if t.Done == "" {
		return t.Why
	}
	return t.Done + ", but " + t.Why
}

// tookTrip takes Core's word on the trip out of node after a tap that did done
// (blank for a PUSH): the order it names is shown as the window's next; else why
// there is none, as a TripError where a person hears of it (NoTrip.Told, and any
// reason after a PUSH). Neither is an older Core, which left the move to the
// station.
// PIN: TestTap_ACoreThatAnswersNoTripAndNoReasonIsOlder, TestClearBin_NoOutboundTellsTheOperator
func (e *Engine) tookTrip(node *processes.Node, done, order string, none protocol.NoTrip) error {
	switch {
	case order != "":
		e.trackAskedOrder(node.ID, node, order, false)
		return nil
	case none == "":
		return &TripError{Done: done, Warn: true, Why: fmt.Sprintf(
			"Core is older than this station and sends no bins from %s: it stays there until it is moved by hand", node.CoreNodeName)}
	case done != "" && !none.Told():
		return nil
	}
	return &TripError{Done: done, Why: none.Say(node.CoreNodeName), Warn: none.Told()}
}

// PushBin sends the bin seen on its way from the loader window nodeID: PUSH and
// PUSH EMPTY. Core takes the window's hold off it and answers with the bin's trip
// out, which it makes if there is none, so a second tap answers the first's; one
// that owes none comes back as a TripError.
// Core refuses a bin that has left the window, or been loaded or emptied since
// the tile drew it.
// PIN: TestPush_AfterARestartMakesTheTrip
func (e *Engine) PushBin(nodeID int64, seen BinSeen) error {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	if err := requireLoaderClaim(node, claim); err != nil {
		return err
	}
	if err := e.drewNoBin(node, seen); err != nil {
		return err
	}
	count := e.countWaiting(node.CoreNodeName)
	if count != nil {
		if _, err := e.pressRow(count); err != nil {
			return fmt.Errorf("push bin: %w", err)
		}
	}
	a, p, err := e.askPress(node.ID, protocol.AskBinPush, protocol.BinPushRequest{BinID: seen.BinID, NodeName: node.CoreNodeName,
		Epoch: seen.Epoch, Count: count})
	return tapSays("push bin", a, p, err)
}

// afterPush is a PUSH's follow-up once Core has answered: the trip (tookTrip),
// and the next pull asked for as a CLEAR asks, with the window counted held
// until the bin is lifted.
func (e *Engine) afterPush(at pressedAt, _ *press, pushed *protocol.BinPushResponse) error {
	noTrip := e.tookTrip(at.node, "", pushed.SentOrder, pushed.NoTrip)
	if noTrip == nil && at.claim != nil && at.claim.Role == protocol.ClaimRoleConsume && at.claim.AutoPush {
		e.rePushOwnUnloaderIfUncovered(at.node, at.node.CoreNodeName)
	}
	return noTrip
}

// RequestEmptyBin delivers an empty bin to a produce node. At a loader window
// it asks Core for one (loaderEmptiesAsk); a swap-mode line plans and applies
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
		return e.requestEmptyAtManualSwapLoader(node, claim, payloadCode, reqOrigin)
	}
	// A mode outside the configurable set (the retired "simple", or blank)
	// takes no request.
	// PIN: TestRequestEmptyBin_AModeOutsideTheConfigurableSetIsRefused
	return nil, fmt.Errorf("node %s: swap mode %q takes no request; set the line's swap mode", node.Name, claim.SwapMode)
}

// requestEmptyAtManualSwapLoader is RequestEmptyBin's manual_swap arm. The
// operator asks for one empty (want=1) through the loader.retrieve ask
// (loaderEmptiesAsk): Core counts what is in flight across the loader, what
// stands on its windows and which are spoken for, and makes the order or says
// why not (Skipped, or HeldBy per window). The order is Core's, projected
// here; the node's runtime points at it once the projection is in. The
// operator confirms it after loading.
func (e *Engine) requestEmptyAtManualSwapLoader(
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
	return e.requestOne(node, "empty", dl, loaderEmptiesAsk(dl, domain.PayloadCode(payloadCode), domain.NodeID(node.CoreNodeName), reqOrigin))
}

// requestOne sends node's request for one carrier at dl (requestAt), whose
// order the node's tile tracks.
func (e *Engine) requestOne(node *processes.Node, carrier string, dl *domain.Loader, req protocol.LoaderRetrieveRequest) (*orders.Order, error) {
	made, err := e.requestAt(node.ID, dl, req, func(uuid string) *orders.Order {
		return e.trackAskedOrder(node.ID, node, uuid, req.Direction == protocol.LoaderRetrieveEmpty)
	})
	var none *LoaderRetrieveRefused
	switch {
	case errors.As(err, &none):
		return nil, err
	case err != nil:
		return nil, tapError("node "+node.Name+": request "+carrier, err)
	}
	return made[0], nil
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
	return e.requestOne(node, "full", dl, protocol.LoaderRetrieveRequest{
		LoaderKey: string(dl.ID()), Direction: protocol.LoaderRetrieveFull, Origin: protocol.LoaderAskOperator,
		PayloadCode: payloadCode, MemberNode: node.CoreNodeName, Count: 1,
		OriginID: reqOrigin.ID, OriginClass: reqOrigin.Class,
		AnySource: dl.InboundSource() == "",
		// The operator confirms after processing the bin: Core's sweep must not
		// confirm it on arrival.
		SkipAutoConfirm: true,
	})
}

// errStageTwoAsksNothing is the refusal of every door that would ask a carrier
// into a window of a two-stage unloader's stage 2 (TakesBare): REQUEST EMPTY
// and REQUEST FULL. Stage 1, or Core's stage-2 pull, brings every cart there.
func errStageTwoAsksNothing(node string) error {
	return fmt.Errorf("node %s is a stage 2: its carts come from stage 1, so nothing is asked into it", node)
}

// loadOntoLabelledCarrier answers a LOAD at a window whose carrier already
// carries a label: a replace when it is a partial of the part (Core's answer
// is the LOAD's), else the refusal that names what frees the window or says
// what stands there.
func (e *Engine) loadOntoLabelledCarrier(node *processes.Node, claim *processes.NodeClaim, b protocol.NodeBinsRow,
	payloadCode string, uopCount *int64, manifest []protocol.IngestManifestItem) error {
	loadable := slices.Contains(e.loadablePayloads(node, claim), b.PayloadCode)
	// A partial of its part is replaced (REPLACE PARTIAL): Core clears the
	// carrier and loads the new count in one transaction
	// (protocol.LoadExpectReplace). Below capacity only, and not at a stage 2.
	// PIN: TestPin_ALoadOnAPartialOfItsPartReplacesIt
	if b.Partial && loadable && !claim.TakesBare && (payloadCode == "" || payloadCode == b.PayloadCode) {
		req, err := e.loadRequest(node, BinSeen{b.BinID, b.Epoch}, protocol.LoadExpectReplace, b.PayloadCode, uopCount, manifest)
		if err != nil {
			return err
		}
		return e.askLoad(node, req)
	}
	// Emptied here, and Core has not said so: what the row still says of the
	// bin would send the person to CLEAR it again, or to PUSH it out as loaded.
	// PIN: TestLoadBin_BehindAClearThatWaits
	if waits := e.clearWaits(node.CoreNodeName); waits != "" {
		return &PressOut{Says: waits + ": LOAD once Core has it"}
	}
	// A LABELLED CARRIER AT 0 has no outbound move coming: Core will not send a
	// carrier with no units, and LOAD will not fill one with a label. The
	// operator clears it, then loads. (Not stocked: at or below 0, as a ledger
	// can go negative.) With units it is stock, and waits.
	if !b.Stocked {
		return fmt.Errorf("bin at node %s is labelled %s but holds 0 — confirm it is empty, CLEAR it, then load", node.Name, b.PayloadCode)
	}
	// A home has no trip out to wait for: say what stands there.
	// PIN: TestPin_AHomeSaysWhatStandsThere
	none := e.noTripAt(node.CoreNodeName)
	if none == protocol.NoTripHome {
		switch {
		case payloadCode != "" && payloadCode != b.PayloadCode:
			return fmt.Errorf("%s holds %s, not %s", node.Name, b.PayloadCode, payloadCode)
		case b.UOPCapacity > 0 && !b.Partial:
			return fmt.Errorf("%s already holds a full bin of %s", node.Name, b.PayloadCode)
		default:
			return fmt.Errorf("%s already holds a bin of %s", node.Name, b.PayloadCode)
		}
	}
	if none != "" {
		return fmt.Errorf("bin at node %s already loaded with %s — %s", node.Name, b.PayloadCode, none.Say(node.CoreNodeName))
	}
	return fmt.Errorf("bin at node %s already loaded with %s — wait for its trip out, or PUSH it if it has none", node.Name, b.PayloadCode)
}

// noTripAt is why a loaded bin at the window coreNode has no trip out by its
// loader's setup, "" where it has one (protocol.LoaderWindow.TripOut).
func (e *Engine) noTripAt(coreNode string) protocol.NoTrip {
	l, err := e.loaders().LoaderForNode(domain.NodeID(coreNode))
	if err != nil || l == nil {
		return protocol.NoTripNoLoader
	}
	_, none := l.Window(domain.NodeID(coreNode)).TripOut(protocol.WindowCart{Loaded: true})
	return none
}
