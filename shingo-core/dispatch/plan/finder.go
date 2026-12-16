package plan

// finder.go: the one source-finding seam behind both intake planning
// (dispatch's PlanningService) and the fulfillment scanner's replay, so an
// order that queued at intake is re-sourced with the same scoping on replay. A
// forbidigo rule (.golangci.yml) keeps the plant-wide fallbacks
// (FindSourceBinFIFO, FindEmptyCompatibleBin) out of every other caller. The
// finder finds a bin and writes nothing: the caller owns the capacity gate,
// the claim, the status transition and the dispatch. Disposition (queue,
// reshuffle, terminal) is a closed outcome inside the finder, so the
// classifier lives in the seam.

import (
	"database/sql"
	"errors"
	"fmt"
	"shingocore/domain"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/binsource"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// Finder is the shared source-finding engine.
type Finder struct {
	db       FinderDB
	resolver binresolver.NodeResolver // may be nil (tier 1 self-guards)
	dbg      func(string, ...any)
}

// NewFinder constructs a Finder. resolver may be nil: the NGRP tier guards on
// it.
func NewFinder(db FinderDB, resolver binresolver.NodeResolver, dbg func(string, ...any)) *Finder {
	return &Finder{db: db, resolver: resolver, dbg: dbg}
}

// isFullCarrier reports whether a carrier is full: at or above its payload's
// per-bin capacity, since an overpacked carrier is not less full than a nominal
// one. A capacity of zero means the catalog has no answer, and nothing is known
// to be full against it, so it is refused, as the sizing arithmetic refuses a
// zero per-bin capacity. binsource.isFullOf has the same shape and treats an
// unknown capacity as full (its caller has already excluded zero-count
// carriers); the two are not shared, since merging them would loosen one gate.
func isFullCarrier(b *bins.Bin) bool {
	return b != nil && b.UOPCapacity > 0 && b.UOPRemaining >= b.UOPCapacity
}

// requiresFullCarrier reports whether this need feeds a drain window, a member
// node of a consume loader, and so must be given a full carrier. It is derived
// from the destination, not carried on the order, so no caller can forget it.
// It is narrow on purpose: by role (a produce window takes partials first), for
// the full intent only, and not for an unloader with accept_partials. Who asked
// is not an exclusion: an automatic unloader pull is stamped no_demand as a
// person's spot order is; a person's move is exempt at the late seatbelt
// instead, keyed on tier 4 having found the carrier. A complex order's
// DeliveryNode is its last step's node, so a pickup sourced from a group or a
// pool is judged against it. Everywhere else keeps taking partials.
// PIN: TestD1_U1_AcceptPartials_TakesThePartial (dispatch)
// PIN: TestD1_U1FromPlantWide_PartialWaitsForAFull (dispatch)
// PIN: TestDrainWindowPin_Tier4_ComplexNodeLocalNeedTakesTheResident (dispatch)
func (f *Finder) requiresFullCarrier(need Need) bool {
	if need.Intent != IntentFull || need.DeliveryNode == "" {
		return false
	}
	dest, err := f.db.GetNodeByDotName(need.DeliveryNode)
	if err != nil || dest == nil {
		return false
	}
	home, err := f.db.GetLoaderHomeByPositionNode(dest.ID)
	if err != nil || home == nil {
		return false // not a loader member node at all — an ordinary destination
	}
	l, err := f.db.GetLoader(home.LoaderID)
	if err != nil || l == nil {
		return false
	}
	return l.Role == loaders.RoleConsume && !l.AcceptPartials
}

func (f *Finder) debug(format string, args ...any) {
	if f.dbg != nil {
		f.dbg(format, args...)
	}
}

// explainEmptyPool records why a dedicated loader's pool produced no source, in
// the two halves the failure has:
//
//   - POOL: every loader member with its kind, its pinned payload and whether
//     InSourcePool admitted it. A bin on a member marked OUT never reaches the
//     candidate list, so it is invisible to sourcing while looking normal on
//     every other surface; that is why this half comes first.
//   - CANDS: every bin that reached the selector, with binsource.RejectReason,
//     the selector's own implementation.
//
// One line, not N: it fires once per replenish tick, for hours on a payload
// that stays unavailable. It goes through f.debug, so it reaches journald only
// where dispatch is in logging.stderr_subsystems.
func (f *Finder) explainEmptyPool(loaderID int64, anchor, payloadCode string, intent binsource.Intent, asker int64,
	members []loaders.Home, slotBins []*bins.Bin, cands []binsource.Cand) {
	pool := make([]string, 0, len(members))
	for _, m := range members {
		name := fmt.Sprintf("node%d", m.PositionNodeID)
		if n, err := f.db.GetNode(m.PositionNodeID); err == nil && n != nil {
			name = n.Name
		}
		kind := m.Kind
		if kind == "" {
			kind = "home" // blank normalises to home — see UpsertHome
		}
		payload := m.PayloadCode
		if payload == "" {
			payload = "-"
		}
		admitted := "in"
		if !m.InSourcePool() {
			admitted = "OUT:unpinned-home"
		}
		pool = append(pool, fmt.Sprintf("%s[%s,%s,%s]", name, kind, payload, admitted))
	}

	// The same want the selector was given, carrier rule included, so the
	// diagnostic explains the refusal that happened. A rule that will not load
	// leaves the arm unrestricted here and says so: this path explains a
	// refusal already made and makes none.
	binTypes, btErr := f.db.LoadBinTypeRule(payloadCode)
	if btErr != nil {
		f.debug("finder: loader %d pool diagnostic — carrier rule for %q unreadable: %v", loaderID, payloadCode, btErr)
	}
	want := binsource.Want{Payload: payloadCode, Intent: intent, BinTypes: binTypes, Asker: asker}
	rejects := make([]string, 0, len(cands))
	for i, c := range cands {
		at := ""
		if i < len(slotBins) && slotBins[i] != nil {
			at = "@" + slotBins[i].NodeName
		}
		rejects = append(rejects, fmt.Sprintf("bin%d%s:%s", c.BinID, at, binsource.RejectReason(c, want)))
	}
	if len(rejects) == 0 {
		rejects = append(rejects, "(no bins on any admitted slot)")
	}

	f.debug("finder: loader %d pool empty for %q anchor=%s intent=%v | POOL %s | CANDS %s",
		loaderID, payloadCode, anchor, intent, strings.Join(pool, " "), strings.Join(rejects, " "))
}

// sourceSearchFailed reports whether a finder error means the search did not
// run, as opposed to having run and matched nothing: "the plant is out of
// material" is an operator's to act on, "Core could not ask" Core's to retry.
// Every finder returns sql.ErrNoRows for none found (ScanBin propagates it off
// row.Scan) and a wrapped error for anything else. nil is neither: a caller
// with a nil error checks the bin.
// PIN: TestSourceSearchFailed_ClassifiesTheThreeCases
func sourceSearchFailed(err error) bool {
	return err != nil && !errors.Is(err, sql.ErrNoRows)
}

// unreadableSource is the park every failed search produces. Wait, not fail:
// a read that did not answer is not a fact about the plant, and the ordinary
// scanner retry is the releaser.
func unreadableSource(kind, payloadCode, where string) Plan {
	return Plan{
		Outcome:   OutcomeWait,
		QueueCode: protocol.QueueWaitingForMaterial,
		Cause:     CauseFinderSourceUnreadable,
		Params:    Params{Kind: kind, Payload: payloadCode, Group: where},
	}
}

// Pick runs the tier cascade for one need, with its no-fall-through edges.
// dispatch's FindSource and FindSourceForNeed adapt to it, so a complex order's
// distinct source needs each get their own scoping instead of the order's.
func (f *Finder) Pick(need Need) Plan {
	defer observe(f.db, "pick")()
	payloadCode := need.PayloadCode
	intent := need.Intent
	// moveShaped is need.NodeLocal: the tier-5 gate on !moveShaped makes
	// plant-wide widening unreachable for a node-local need.
	moveShaped := need.NodeLocal
	// exact: the need states the height its empty is wanted at (Need.Height).
	// It skips a partial to finish and does not widen plant-wide.
	exact := need.Exact()

	// The destination, resolved once, for excludeNodeID (no same-node
	// retrieve) and preferZone (the zone-preferring empty fallback).
	var (
		excludeID  int64
		preferZone string
		storesInto bool // the destination is a group or a lane: a store
	)
	if need.DeliveryNode != "" {
		if dest, err := f.db.GetNodeByDotName(need.DeliveryNode); err == nil && dest != nil {
			excludeID = dest.ID
			preferZone = dest.Zone
			storesInto = dest.IsSynthetic &&
				(dest.NodeTypeCode == protocol.NodeClassNGRP || dest.NodeTypeCode == protocol.NodeClassLANE)
		}
	}

	// The source node, resolved once here for every tier; a blank source stays
	// plant-wide. A named source that does not resolve waits and says which:
	//   - A FAILED READ: loader-source-unreadable (its doc names the read).
	//   - NO SUCH NODE: a configuration wait, finder-source-missing, naming the
	//     node. It does not widen: a named source does not.
	// PIN: TestMissingSource_ReadFailureIsNotMissing (dispatch)
	var srcNode *nodes.Node
	if need.SourceNode != "" {
		n, err := f.db.GetNodeByDotName(need.SourceNode)
		if ReadFailed(err) {
			f.debug("finder: source node %s unreadable (%v) — holding", need.SourceNode, err)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseLoaderSourceUnreadable,
				Params:    Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode},
			}
		}
		if n == nil {
			f.debug("finder: source node %s does not exist — waiting", need.SourceNode)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseFinderSourceMissing,
				Params: Params{Kind: ParkKind(need), Payload: payloadCode,
					Group: need.SourceNode, SourceMissing: true},
			}
		}
		srcNode = n
	}

	var (
		bin     *bins.Bin
		binNode *nodes.Node
		// atNamedNode: tier 4 found the carrier standing on the concrete node
		// a NODE-LOCAL need named. Read only by the drain-window seatbelt below.
		atNamedNode bool
		// foreignCarrier: tier 4 took a full on a carrier its part may not ride
		// into storage (see the node-local arm). Carried on the found plan.
		foreignCarrier bool
		// passedOver: tier 1 or 2 took another bin than FIFO's for Need.LiftFrom.
		// Carried on the found plan.
		passedOver *bins.Bin
	)

	// The drain-window question, asked at most once per need and lazily: it
	// costs three reads and three sites ask it (tier 1's and tier 4's filters,
	// the late seatbelt). acceptable() is the same question as a candidate
	// filter, asked at selection (binresolver.BinFilter).
	// PIN: TestFinderReads_NGRPDrainWindowAsksOnce (dispatch)
	var fullAsked, fullWanted bool
	wantsFull := func() bool {
		if !fullAsked {
			fullWanted, fullAsked = f.requiresFullCarrier(need), true
		}
		return fullWanted
	}
	acceptable := func() binresolver.BinFilter {
		if wantsFull() {
			return isFullCarrier
		}
		return nil
	}

	// ── Tier 1: NGRP or LANE synthetic source (full intent only) ──────────
	// Empties do not route through the retrieve resolver (it requires a payload
	// match), so an empty pull on a group falls to tier 3. Errors go through
	// intake's classifier. A lane source stays in the lane, answered by the
	// group scan's ranking, buried check and dig lock, and queues scoped.
	// PIN: TestNamedSourcePin_LaneSourceStaysInTheLane (dispatch)
	if intent == IntentFull && srcNode != nil && srcNode.IsSynthetic &&
		(srcNode.NodeTypeCode == protocol.NodeClassNGRP || srcNode.NodeTypeCode == protocol.NodeClassLANE) &&
		f.resolver != nil {
		// A drain window can use only a full carrier, so a partial is not a
		// candidate (binresolver.BinFilter); every other need passes nil. A
		// swap's supply that must lift where its return can land
		// (Need.LiftFrom) asks a loader's group with the spots, as tier 2 asks
		// the loader's pool.
		var result *binresolver.ResolveResult
		var err error
		if lr, ok := f.resolver.(liftingResolver); ok && len(need.LiftFrom) > 0 &&
			srcNode.NodeTypeCode == protocol.NodeClassNGRP {
			result, err = lr.ResolveRetrieveLifting(srcNode, payloadCode, need.Asker, acceptable(), need.LiftFrom)
		} else {
			result, err = f.resolver.Resolve(srcNode, binresolver.ResolveModeRetrieve, payloadCode, binresolver.NoBinType,
				need.Asker, acceptable())
		}
		if err != nil {
			switch class, payload := classifyForPick(err); class {
			case resolutionBuried:
				return Plan{Outcome: OutcomeReshuffle, Buried: payload.(*binresolver.BuriedError)}
			case resolutionStructural:
				return Plan{Outcome: OutcomeStructural, TermCode: termStructural, Err: payload.(*binresolver.StructuralError)}
			default:
				// Capacity, Transient and Fatal all queue scoped, and do not fall
				// through to the plant-wide scan (intake queues here too).
				f.debug("finder: no source in group %s for payload=%s, waiting", need.SourceNode, payloadCode)
				return Plan{
					Outcome:   OutcomeWait,
					QueueCode: protocol.QueueWaitingForMaterial,
					Cause:     CauseFinderGroupEmpty,
					Params:    Params{Payload: payloadCode, Group: need.SourceNode},
				}
			}
		}
		if result.Bin == nil {
			// Resolver returned a node but no concrete bin — queue and retry.
			// The move-shaped defensive branch; safe for retrieve, where
			// ResolveRetrieve always carries a Bin on success.
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseFinderGroupEmpty,
				Params:    Params{Payload: payloadCode, Group: need.SourceNode},
			}
		}
		bin, passedOver = result.Bin, result.PassedOver
	}

	// What the empty should be, resolved once before any tier reads it
	// (wantedEmpty): the height is asked of tier 2 and both empty tiers, and
	// the carrier types are searched for, not filtered after, so one
	// wrong-typed empty cannot mask the right ones. The origin's episode is read
	// once, for the type and for tier 5's fence.
	if need.Intent == IntentEmpty && need.OriginID != "" {
		ep := f.keeperAsk(need)
		need.episode = &ep
	}
	wantTypes, height := f.wantedEmpty(need)

	// ── Tier 2: dedicated-loader pool ─────────────────────────────────────
	// Drain (full) / Fill (empty). A payload-less move skips the pool: it
	// relocates the bin at the position, handled by tier 4. A retrieve and a
	// retrieve_empty carry a payload or intent that reaches here.
	if bin == nil && srcNode != nil && (intent == IntentEmpty || payloadCode != "") {
		loaderIntent := binsource.Drain
		if intent == IntentEmpty {
			loaderIntent = binsource.Fill
		}
		chosen, node, isLoaderPos, passed, lerr := f.sourceFromDedicatedLoader(srcNode, payloadCode, loaderIntent, need.Asker.OrderID, height, need.LiftFrom)
		passedOver = passed
		if lerr != nil {
			// Wait, not fail: every error sourceFromDedicatedLoader returns wraps
			// a database read, and a read that failed is not a fact about the
			// plant. The scanner's retry is the releaser; the cause is in the
			// undetermined family (queue_cause.go), apart from an empty pool.
			f.debug("finder: loader source for %s unreadable (%v) — holding", need.SourceNode, lerr)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseLoaderSourceUnreadable,
				Params:    Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode},
			}
		}
		if isLoaderPos {
			if chosen == nil {
				// A loader position with no eligible bin of X in the pool queues and
				// does not fall through to the plant-wide scan.
				f.debug("finder: loader pool for %s has no %q, waiting", need.SourceNode, payloadCode)
				return Plan{
					Outcome:   OutcomeWait,
					QueueCode: protocol.QueueWaitingForMaterial,
					Cause:     CauseFinderPoolEmpty,
					Params:    Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode},
				}
			}
			bin, binNode = chosen, node
		}
	}

	// ── Tier 2b: a partial to finish (empty intent naming a part) ─────────
	// A carrier to fill may be one part-filled with the same part: the
	// oldest-held partial standing in the part's home, or in the need's own
	// source group, comes before a fresh empty. A part with no home asks
	// nothing new; an exact need does not ask (it wants tops & bottoms).
	if bin == nil && intent == IntentEmpty && payloadCode != "" && !exact {
		also := ""
		if srcNode != nil && srcNode.IsSynthetic {
			also = srcNode.Name
		}
		if pb := f.PartialToFinish(payloadCode, also, excludeID, need.Asker); pb != nil {
			bin = pb
		}
	}

	// ── Tier 3: group/lane-scoped empty (empty intent, synthetic source) ──
	// Empties are restricted to descendants of the source group or lane, so a
	// multi-supermarket setup does not pull from the wrong one; no empty queues
	// scoped, with no fall-through to the plant-wide empty scan.
	if bin == nil && intent == IntentEmpty && srcNode != nil && srcNode.IsSynthetic &&
		(srcNode.NodeTypeCode == protocol.NodeClassNGRP || srcNode.NodeTypeCode == protocol.NodeClassLANE) {

		// A need that named a strict kanban it is not supported at is turned away
		// with a configuration cause before the group is searched ("not
		// yours", not "empty"), and does not widen: a scoped need falling to
		// the plant-wide scan is the wrong-supermarket pull.
		if fenced, ferr := f.db.GroupFencesAsker(srcNode.ID, need.ProcessNode); ferr != nil {
			// The fence could not be read, so whether this need may be served is
			// unknown. Unknown parks — it does not serve.
			f.debug("finder: fence check for group %s unreadable: %v", need.SourceNode, ferr)
			return unreadableSource(ParkKind(need), payloadCode, need.SourceNode)
		} else if fenced {
			f.debug("finder: group %s is fenced against %q — parking", need.SourceNode, need.ProcessNode)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseFinderGroupFenced,
				Params: Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode,
					Reserved: true},
			}
		}

		var groupBin *bins.Bin
		var gerr error
		switch len(wantTypes) {
		case 0:
			groupBin, gerr = f.db.FindEmptyCompatibleBinInGroup(payloadCode, srcNode.ID, excludeID, need.Asker, height)
		case 1:
			groupBin, gerr = f.db.FindEmptyBinOfTypeInGroup(wantTypes[0], srcNode.ID, excludeID, need.Asker, height)
		default:
			groupBin, gerr = f.db.FindEmptyBinOfTypesInGroup(wantTypes, srcNode.ID, excludeID, need.Asker, height)
		}
		if sourceSearchFailed(gerr) {
			// The search did not run, so no "the group has none of X" cause
			// would be true.
			f.debug("finder: group empty search for %s unreadable: %v", need.SourceNode, gerr)
			return unreadableSource(ParkKind(need), payloadCode, need.SourceNode)
		}
		if groupBin == nil {
			// No line here: the scanner asks again on every pass and says the
			// wait once (fulfillment.Scanner, dispatch.WaitLines).
			// PIN: TestFindSource_AGroupWithNoEmptyIsNotSaidOnEveryPass (dispatch)
			cause := CauseFinderGroupEmpty
			if len(wantTypes) > 0 {
				// The loader asked for a specific type and the group has none: it
				// waits rather than take another.
				cause = CauseFinderNoEmptyOfType
			}
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     cause,
				Params:    Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode},
			}
		}
		bin = groupBin
	}

	// ── Tier 4: concrete-node candidates ───────────────────────────────────
	// A node-local need takes the first available bin at its source node; a
	// full or empty that named a concrete source (namedFull, namedEmpty) takes
	// what stands there by the plant's rules (stock of the part, the node
	// switched on, the drain filter, BindableEmpties) or waits. None widens.
	// PIN: TestNamedSourcePin_ConcreteSourceStaysOnTheNode (dispatch)
	// PIN: TestNamedSource_ADisabledSourceWaits (dispatch)
	// PIN: TestNamedEmpty_ConcreteSourceHoldingNothingWaits (dispatch)
	// PIN: TestFinderReads_ConcreteSourceUnchanged (dispatch)
	namedFull := !moveShaped && intent == IntentFull && payloadCode != "" && srcNode != nil && !srcNode.IsSynthetic
	namedEmpty := !moveShaped && intent == IntentEmpty && srcNode != nil && !srcNode.IsSynthetic
	if bin == nil && srcNode != nil && (namedFull || namedEmpty || (moveShaped && (intent == IntentFull || intent == IntentEmpty))) {
		// A failed read is not zero candidates: parking under
		// CauseFinderNodeEmpty would claim the node holds nothing, which nobody
		// checked.
		candidates, lberr := f.db.ListBinsByNode(srcNode.ID)
		if lberr != nil {
			f.debug("finder: node-local candidates at %s unreadable: %v", need.SourceNode, lberr)
			return unreadableSource(ParkKind(need), payloadCode, need.SourceNode)
		}
		// The plant choosing (namedFull, namedEmpty) takes nothing from a
		// switched-off node. A move keeps its reach: it names its carrier, and
		// moving a bin off a dead node by hand is the one exception.
		if !moveShaped && !srcNode.Enabled {
			candidates = nil
		}
		claimPayload := payloadCode
		if intent == IntentEmpty {
			candidates = binresolver.EmptyBinsOnly(candidates)
			claimPayload = ""
		}
		if namedEmpty {
			candidates = binresolver.OfTypes(candidates, wantTypes)
			at := binresolver.BindAt{SetDown: height}
			if binresolver.AnyTopsAndBottoms(candidates) {
				line, lerr := f.db.IsLinePosition(srcNode.Name)
				if lerr != nil {
					f.debug("finder: is %s a line position: %v", need.SourceNode, lerr)
					return unreadableSource(ParkKind(need), payloadCode, need.SourceNode)
				}
				at.LinePosition = line
			}
			candidates = binresolver.BindableEmpties(candidates, at)
		}
		// The part's carrier rule, read once for this node's candidates and
		// skipped when there are none; an empty-intent fetch gets the zero rule.
		// A read failure fails the source: an unreadable rule is not "no rule".
		var binTypes domain.BinTypeRule
		if len(candidates) > 0 {
			var btErr error
			if binTypes, btErr = f.db.LoadBinTypeRule(claimPayload); btErr != nil {
				f.debug("finder: carrier rule for %q unreadable: %v", claimPayload, btErr)
				return unreadableSource(ParkKind(need), payloadCode, need.SourceNode)
			}
		}
		onlyPartials := false
		// carrierRefused: a candidate was passed by ONLY because of its carrier
		// type — it would pass with no carrier rule. The wait then names the
		// rule, not an empty node (CauseFinderCarrierRefused). The second
		// judgement is the same pure predicate, no read.
		carrierRefused := false
		// A full on a carrier its part may not ride, on its way into storage, is
		// stored, held and offered to no order (the door sets
		// bins.quality_hold, Plan.ForeignCarrier), rather than parking the move
		// with the full standing on the position it has to leave; only when
		// nothing lawful stands on the node, and only for a store.
		var foreign *bins.Bin
		for _, b := range candidates {
			if namedFull {
				if b.PayloadCode != payloadCode || !b.Stocked() || !b.ManifestConfirmed {
					continue
				}
				if accept := acceptable(); accept != nil && !accept(b) {
					onlyPartials = true
					continue
				}
			}
			// A bin on quality hold waits for its containment move and is not
			// sourceable into the ordinary flow; a move is the exception, since
			// the containment move must lift the very bin it was made for.
			if b.QualityHold && !moveShaped {
				continue
			}
			// An empty carrier on a move is not taken for the part: the move
			// relocates it as it stands, and the order's part tag is only the
			// station's context. A bin that holds the part is still judged.
			// PIN: TestFindSource_MoveOfEmptyIgnoresPartCarrierRule (dispatch)
			rule := binTypes
			if b.PayloadCode == "" {
				rule = domain.BinTypeRule{}
			}
			if binresolver.BinUnavailableReasonFor(b, claimPayload, rule, need.Asker) != "" {
				if binresolver.BinUnavailableReasonFor(b, claimPayload, domain.BinTypeRule{}, need.Asker) == "" {
					// Refused by the carrier rule alone.
					carrierRefused = true
					if foreign == nil && moveShaped && storesInto && b.PayloadCode != "" {
						foreign = b
					}
				}
				continue
			}
			bin, binNode, atNamedNode = b, srcNode, moveShaped
			break
		}
		if bin == nil && foreign != nil {
			bin, binNode, atNamedNode, foreignCarrier = foreign, srcNode, true, true
		}
		if bin == nil {
			params := Params{Kind: ParkKind(need), Payload: payloadCode, Group: need.SourceNode}
			cause := CauseFinderNodeEmpty
			switch {
			case onlyPartials:
				// The part IS on the node, but only as partials, and this is a
				// drain window: the same wait the seatbelt gives, naming where.
				cause = CauseFinderNoFullCarrier
			case carrierRefused:
				// The part IS on the node, on a carrier it may not ride.
				cause = CauseFinderCarrierRefused
				params.CarrierRefused = true
			}
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     cause,
				Params:    params,
			}
		}
	}

	// ── Tier 5: plant-wide fallback (retrieve-shaped only) ────────────────
	// A move-shaped need does not reach here (tier 4 is terminal for it), nor
	// does an exact one: a stated height comes from the need's own source.
	if bin == nil && !moveShaped && !exact {
		if intent == IntentFull {
			b, err := f.db.FindSourceBinFIFO(payloadCode, excludeID)
			if sourceSearchFailed(err) {
				f.debug("finder: plant-wide full search for %s unreadable: %v", payloadCode, err)
				return unreadableSource(ParkKind(need), payloadCode, "")
			}
			if b == nil {
				return Plan{
					Outcome:   OutcomeWait,
					QueueCode: protocol.QueueWaitingForMaterial,
					Cause:     CauseFinderPlantEmpty,
					Params:    Params{Payload: payloadCode},
				}
			}
			bin = b
		} else {
			var b *bins.Bin
			var err error
			cause := CauseFinderPlantEmpty
			// THE FENCE, on both arms: the need is an ask, so a strict kanban
			// that does not support its press (or any, when it names none) hides
			// its empties. Sharing is the plant default and the only fenced
			// zones are strict kanbans.
			fence := f.emptyFenceFor(need)
			switch len(wantTypes) {
			case 0:
				b, err = f.db.FindEmptyCompatibleBin(payloadCode, preferZone, excludeID, fence, need.Asker, height)
			case 1:
				b, err = f.db.FindEmptyBinOfType(wantTypes[0], preferZone, excludeID, fence, need.Asker, height)
				cause = CauseFinderNoEmptyOfType
			default:
				b, err = f.db.FindEmptyBinOfTypes(wantTypes, preferZone, excludeID, fence, need.Asker, height)
				cause = CauseFinderNoEmptyOfType
			}
			if sourceSearchFailed(err) {
				f.debug("finder: plant-wide empty search unreadable: %v", err)
				return unreadableSource(ParkKind(need), payloadCode, "")
			}
			if b == nil {
				return Plan{
					Outcome:   OutcomeWait,
					QueueCode: protocol.QueueWaitingForMaterial,
					Cause:     cause,
					Params:    Params{Kind: ParkKind(need), Payload: payloadCode},
				}
			}
			bin = b
		}
	}

	if bin == nil {
		params := Params{Kind: ParkKind(need), Payload: payloadCode}
		cause := CauseFinderPlantEmpty
		if exact {
			// Its source is the whole scope it had: name it.
			params.Group = need.SourceNode
		}
		return Plan{
			Outcome:   OutcomeWait,
			QueueCode: protocol.QueueWaitingForMaterial,
			Cause:     cause,
			Params:    params,
		}
	}

	// A drain window takes full carriers only, checked here because every tier
	// funnels through this point and the rule is the destination's: the last
	// line behind the filter, for the plant-wide scan and any caller resolving
	// without one. It waits rather than refuses. The carrier tier 4 found on
	// the named node is exempt, keyed on where it was found, not who asked.
	// PIN: TestD1_SpotMove_EmptyResidentOntoADrainWindow_Found (dispatch)
	if bin != nil && !atNamedNode && wantsFull() && !isFullCarrier(bin) {
		f.debug("finder: %s is a drain window and bin %d is a partial (%d of %d) — waiting for a full",
			need.DeliveryNode, bin.ID, bin.UOPRemaining, bin.UOPCapacity)
		return Plan{
			Outcome:   OutcomeWait,
			QueueCode: protocol.QueueWaitingForMaterial,
			Cause:     CauseFinderNoFullCarrier,
			// No Destination: it would name the drain window, which a material
			// wait does not render; where the partial stands is not reliably
			// known here (tiers 1 and 5 set bin without a node).
			Params: Params{Payload: payloadCode},
		}
	}

	// Resolve the bin's node if a tier set bin without one (tiers 1 and 5). A
	// bin with no node is a broken row and terminal; the lookup splits as
	// read_vs_missing.go says, and a failed read parks for the scanner's
	// retry, which re-runs on its event set and the sweep.
	if binNode == nil {
		if bin.NodeID == nil {
			return Plan{Outcome: OutcomeStructural, TermCode: termNode,
				Err: fmt.Errorf("source bin %d has no node", bin.ID)}
		}
		n, err := f.db.GetNode(*bin.NodeID)
		if ReadFailed(err) {
			f.debug("finder: could not read node %d for bin %d (%v) — holding", *bin.NodeID, bin.ID, err)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueWaitingForMaterial,
				Cause:     CauseReadFailed,
				Params:    Params{Payload: payloadCode},
			}
		}
		if err != nil || n == nil {
			return Plan{Outcome: OutcomeStructural, TermCode: termInvalidNode,
				Err: fmt.Errorf("%s (source bin %d points at it)",
					ConfigFailureID("node", *bin.NodeID), bin.ID)}
		}
		binNode = n
	}

	// ── Tier 6: post-find buried check (empty intent only) ────────────────
	// A buried empty outranked every accessible one (reach ranks behind the
	// height wanted, bins.rankedEmptyOrder). In turn (IsSlotInTurn) it is
	// claimed and its robot waits its turn at the spot; out of turn it is dug
	// out. A failed read blocks the lane; the order waits (storage_rearranging).
	// PIN: TestInTurn_ACartBehindCartsBeingCollectedIsInTurn
	if intent == IntentEmpty && bin.NodeID != nil {
		unreadable := func(what string, err error) Plan {
			f.debug("finder: %s for empty bin %d unreadable (%v) — treating the lane as blocked, not as clear", what, bin.ID, err)
			return Plan{
				Outcome:   OutcomeWait,
				QueueCode: protocol.QueueStorageRearranging,
				Cause:     CauseFinderAccessibilityUnreadable,
				Params:    Params{Kind: ParkKind(need), Payload: payloadCode},
			}
		}
		inTurn, err := f.db.IsSlotInTurn(*bin.NodeID)
		if err != nil {
			return unreadable("accessibility", err)
		}
		if !inTurn {
			slot, serr := f.db.GetNode(*bin.NodeID)
			if serr != nil {
				return unreadable("buried slot", serr)
			}
			if slot.ParentID != nil {
				lane, lerr := f.db.GetNode(*slot.ParentID)
				if lerr != nil {
					return unreadable("buried slot's lane", lerr)
				}
				if lane.NodeTypeCode == protocol.NodeClassLANE {
					f.debug("finder: empty bin %d buried at slot %s in lane %s, reshuffle", bin.ID, slot.Name, lane.Name)
					return Plan{Outcome: OutcomeReshuffle, Buried: &binresolver.BuriedError{Bin: bin, Slot: slot, LaneID: lane.ID}}
				}
			}
			// Buried, but not in a LANE: no dig to plan (NGRP-direct single-file
			// geometry).
		}
	}

	return Plan{Outcome: OutcomeFound, Bin: bin, Node: binNode, ForeignCarrier: foreignCarrier, PassedOver: passedOver}
}

// sourceFromDedicatedLoader is the dedicated-home-loader source path, on the
// finder so the loader tier is unreachable from anywhere else. If srcNode is a
// position on a dedicated_positions loader, it ranks the loader's whole pool,
// its payload-pinned homes and its buffer slots, with binsource.Source, so a
// cell bound to one home can consume a partial parked in a buffer. A
// shared_window loader's windows are layout-gated out.
//
//   - isLoaderPos=false → not a loader position; the caller falls back to its
//     normal (supermarket / global) sourcing.
//   - isLoaderPos=true, bin=nil → a loader position but no eligible bin of X in
//     the pool; the caller QUEUES (must not fall through to the global scan).
//   - isLoaderPos=true, bin!=nil → the chosen bin and the node it is parked at.
func (f *Finder) sourceFromDedicatedLoader(srcNode *nodes.Node, payloadCode string, intent binsource.Intent, asker int64, height domain.Height, liftFrom []int64) (bin *bins.Bin, binNode *nodes.Node, isLoaderPos bool, passedOver *bins.Bin, err error) {
	// The source node is the one Pick already resolved: a missing source is
	// answered at the top of the cascade and does not reach this tier.
	sourceNodeName := srcNode.Name
	// The layout gate: Source ranks dedicated_positions loaders only. A
	// shared_window loader keeps its windows in bin_loader_homes too, and
	// ranking one as a flat pool would bypass a market loader's own rules. The
	// layout comes with the home, in one read.
	home, layout, err := f.db.GetLoaderHomeAndLayout(srcNode.ID)
	if err != nil {
		return nil, nil, false, nil, fmt.Errorf("resolve loader for node %s: %w", sourceNodeName, err)
	}
	if home == nil {
		return nil, nil, false, nil, nil // not a loader position at all
	}
	if layout != loaders.LayoutDedicatedPositions {
		return nil, nil, false, nil, nil
	}

	// The pool is the loader's sourceable members: pinned homes and buffer
	// slots. An unpinned home is inert and left out (InSourcePool), so a stray
	// bin on a half-configured position is not sourced.
	members, err := f.db.ListLoaderHomes(home.LoaderID)
	if err != nil {
		return nil, nil, true, nil, fmt.Errorf("list loader %d members: %w", home.LoaderID, err)
	}
	// Every bin across the members in one query (ListBinsByNodes). A read
	// error fails the source and the order queues: a swallowed read would
	// shrink the pool and could mis-source.
	poolNodes := make([]int64, 0, len(members))
	for _, m := range members {
		if !m.InSourcePool() {
			continue // unpinned home — inert, not a buffer
		}
		poolNodes = append(poolNodes, m.PositionNodeID)
	}
	slotBins, err := f.db.ListBinsByNodes(poolNodes)
	if err != nil {
		return nil, nil, true, nil, fmt.Errorf("list bins for loader %d pool: %w", home.LoaderID, err)
	}
	// A held bin waits for its containment move and is not a pool candidate,
	// nor is a bin on a switched-off position (helpers.NodeEnabledSQL).
	// PIN: TestRule6_OneAvailabilityTable (dispatch; its tier2_loader_pool reader)
	var readable []*bins.Bin
	for _, b := range slotBins {
		if b.QualityHold || b.AtDisabledNode {
			continue
		}
		readable = append(readable, b)
	}
	slotBins = readable
	cands := make([]binsource.Cand, 0, len(slotBins))
	byID := make(map[int64]*bins.Bin, len(slotBins))
	for _, b := range slotBins {
		cands = append(cands, binresolver.CandFromBin(b))
		byID[b.ID] = b
	}

	// The carrier rule for the part, read ONCE for the whole pool rather than
	// per candidate slot. A read failure fails the source: an unreadable rule is
	// not an absent one, and widening a loader pool to carriers the part may not
	// travel in is the mis-source this door was given the rule to prevent.
	var binTypes domain.BinTypeRule
	if len(cands) > 0 {
		var btErr error
		if binTypes, btErr = f.db.LoadBinTypeRule(payloadCode); btErr != nil {
			return nil, nil, true, nil, fmt.Errorf("load bin-type rule for loader %d payload %q: %w", home.LoaderID, payloadCode, btErr)
		}
	}
	// height is the need's want (wantedEmpty: a stated want's, else the height
	// derived where the carrier is set down), as every empty tier is asked: it
	// admits (tops & bottoms only at 0 or for a want of it alone) and ranks the
	// empties on its ladder.
	want := binsource.Want{Payload: payloadCode, Intent: intent, BinTypes: binTypes, Asker: asker, Height: height}
	best, ok := binsource.Source(cands, want)
	if !ok {
		// The pool came up empty: say why in two halves (explainEmptyPool),
		// membership first, since a bin on a member InSourcePool left out is
		// absent from the candidates, not rejected by them.
		f.explainEmptyPool(home.LoaderID, sourceNodeName, payloadCode, intent, asker, members, slotBins, cands)
		return nil, nil, true, nil, nil // loader position, no eligible bin of X → caller queues
	}
	if len(liftFrom) > 0 {
		if pick := binresolver.LiftWhereTheReturnLands(cands, byID, liftFrom, want, best); pick.BinID != best.BinID {
			passedOver = byID[best.BinID]
			best = pick
		}
	}
	chosen := byID[best.BinID]
	if chosen == nil || chosen.NodeID == nil {
		// Defensive: Source returns only a BinID it was handed, and a pool bin
		// carries the node it was read at; a nil node id is not dereferenced.
		return nil, nil, true, nil, fmt.Errorf("loader %d chose bin %d with no resolvable node", home.LoaderID, best.BinID)
	}
	node, err := f.db.GetNode(*chosen.NodeID)
	if err != nil {
		return nil, nil, true, nil, fmt.Errorf("resolve node for bin %d: %w", chosen.ID, err)
	}
	return chosen, node, true, passedOver, nil
}

// liftingResolver is the resolver's NGRP retrieve arm narrowed to the spots a
// supply's return can land on (binresolver.DefaultResolver.ResolveRetrieveLifting).
type liftingResolver interface {
	ResolveRetrieveLifting(group *nodes.Node, payloadCode string, asker domain.DigAsker,
		accept binresolver.BinFilter, liftFrom []int64) (*binresolver.ResolveResult, error)
}

// PartialToFinish is the oldest-held unfinished carrier of payloadCode standing
// in one of the part's partial homes, or in also (the need's own source) when
// named: tier 2b's answer, and the complex Empty pickup's at a concrete source.
// nil when the part has no home, there is none, or the search did not answer
// (a fresh empty is then sought).
func (f *Finder) PartialToFinish(payloadCode, also string, excludeID int64, asker domain.DigAsker) *bins.Bin {
	homes, err := f.db.PartialHomesForPayload(payloadCode)
	if err != nil {
		f.debug("finder: partial homes for %s unreadable: %v", payloadCode, err)
		return nil
	}
	if len(homes) == 0 {
		return nil
	}
	places := homes
	if also != "" {
		places = append(append([]string{}, homes...), also)
	}
	pb, err := f.db.FindPartialToFinish(payloadCode, places, excludeID, asker)
	if sourceSearchFailed(err) {
		f.debug("finder: partial search for %s unreadable: %v", payloadCode, err)
		return nil
	}
	if pb != nil {
		f.debug("finder: partial bin %d of %s (%d) in its home — finishing it before a fresh empty",
			pb.ID, payloadCode, pb.UOPRemaining)
	}
	return pb
}

// isLinePosition reports a claim's line position; an unreadable answer reads
// as a line position, so a read failure leaves the pickup where it was named.
func (f *Finder) isLinePosition(name string) bool {
	is, err := f.db.IsLinePosition(name)
	if err != nil {
		f.debug("finder: line-position read for %s failed: %v", name, err)
		return true
	}
	return is
}
