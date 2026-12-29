package engine

// operator_quality_hold.go — the operator side of quality containment.
//
// Three verbs that move a bin (UNHOLD, ClearBinQualityHold, moves none):
//
//	SendBinToQualityHold   — the station's "Send to Quality Hold": the bin
//	                       its tile drew at a produce node goes to the claim's
//	                       containment destination, NOW, as an explicit move
//	                       order naming the bin. The move IS the containment;
//	                       the hold marker (the audit and the re-release
//	                       protection) is asked for with it, and Core checks
//	                       the bin stands there, sets the marker and births
//	                       the order as one act (OrderRequest.QualityHoldBy;
//	                       a curtained node's is a complex order and asks the
//	                       same, ComplexOrderRequest.QualityHoldBy).
//	ReleaseFromContainment — the containment screen's "Verify Good": a
//	                       verified bin walks from the containment node to
//	                       the claim's ordinary outbound (the FG drop). The
//	                       move asks for the end of the bin's hold, as one act
//	                       with its birth (OrderRequest.QualityRelease).
//	RecallContainedPayload — the containment screen's recall: bins of a
//	                       contained payload still sitting at their claims'
//	                       FG outbound nodes get walked into containment, each
//	                       move naming its bin and asking for its hold.
//	                       Covers what landed at FG before (or during) the
//	                       flag flipping on — in-transit bins land at FG by
//	                       design and are picked up here.
//
// SCOPE NOTE: the divert itself is Core's (dispatch/ placeForContainment),
// keyed on the payload flag. These verbs are the human half: one specific
// bin parked or returned. Both directions are ordinary orders, so the
// order page, the runtime pointer and the provenance machinery treat them
// like any the operator makes — which is the point.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// SendBinToQualityHold parks the bin the page drew at a produce node (seen) into
// its claim's containment destination. See the file header for the shape.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) SendBinToQualityHold(nodeID int64, seen ordermgr.SeenBin, actor string) (*orders.Order, error) {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return nil, err
	}
	if node == nil {
		return nil, fmt.Errorf("node %d not found", nodeID)
	}
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	// A synthesized Core-loader claim (ID==0) is a loader position, not a
	// produce node — the button is not offered there, and this refusal is the
	// API-side backstop.
	if claim.ID == 0 {
		return nil, fmt.Errorf("node %s is a Core-owned loader position — quality hold does not apply", node.Name)
	}
	containment := claim.ContainmentDestination
	if containment == "" {
		return nil, fmt.Errorf("node %s's claim declares no containment destination — configure the claim's Quality Containment section first", node.Name)
	}
	if containment == node.CoreNodeName {
		return nil, fmt.Errorf("node %s's containment destination is itself — misconfigured claim", node.Name)
	}
	if actor == "" {
		actor = "operator"
	}

	// A node the bins table shows bare has nothing to hold: Core decides on one
	// the table only last showed (pressedRow). The bin is the one the page drew.
	bin, err := pressedRow(e, node.CoreNodeName)
	if err != nil {
		return nil, err
	}
	if !bin.Occupied {
		return nil, fmt.Errorf("no bin at node %s to hold", node.Name)
	}
	if err := e.drewNoBin(node, seen); err != nil {
		return nil, err
	}

	if err := e.oneMoveAtATime(node, domain.ButtonQualityHold, containment); err != nil {
		return nil, err
	}
	// On a curtained node the hold is a complex order (below), so the guard
	// covers that shape too: one headed to the same containment destination.
	if existing, lerr := e.db.ListActiveOrdersByProcessNodeAndType(nodeID, protocol.OrderTypeComplex); lerr != nil {
		return nil, fmt.Errorf("check in-flight hold: %w", lerr)
	} else if out := buttonWaits(domain.ButtonQualityHold, containment, existing); out != nil {
		return nil, out
	} else {
		for _, o := range existing {
			if o.DeliveryNode == containment {
				return nil, fmt.Errorf("a quality hold (order %d) is already in flight for node %s", o.ID, node.Name)
			}
		}
	}

	nodeIDCopy := node.ID
	var order *orders.Order
	if curtained := e.curtainedCoreNodes(); curtained[node.CoreNodeName] {
		// A bin lifted off a curtained node gets a station wait before the pickup
		// (withCurtainWaits), so the order is complex; the press is remembered at
		// the wait until the curtain clears. The pickup names the bin the page
		// drew: Core holds that one and sends the robot for no other, and refuses
		// the order when a person moved it off this node first.
		steps, firstWait := withCurtainWaits([]protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: node.CoreNodeName, BinID: seen.ID, Takes: protocol.TakesOld},
			{Action: protocol.ActionDropoff, Node: containment},
		}, curtained, func(n string) protocol.ComplexOrderStep { return stationWait(n, release.PurposeSwap) })
		order, err = e.orderMgr.CreateHoldComplexOrder(&nodeIDCopy, containment, node.CoreNodeName, steps, bin.PayloadCode, seen, actor,
			ordermgr.NoDemand())
		if err != nil {
			return nil, fmt.Errorf("create containment move: %w", err)
		}
		e.writeCreationIntent(order.ID, firstWait, release.PurposeSwap, actor, release.Choices{})
	} else {
		// THE HOLD IS ONE CORE ACT: the move names the bin and the load the page
		// drew and asks for its hold, and Core refuses the move unless that bin
		// stands on the node with that load, setting the marker in its birth.
		order, err = e.orderMgr.CreateHoldMoveOrder(&nodeIDCopy, node.CoreNodeName, containment, bin.PayloadCode, seen, actor,
			ordermgr.NoDemand())
		if err != nil {
			return nil, fmt.Errorf("create containment move: %w", err)
		}
	}
	e.asks.forgetRefused(node.CoreNodeName)
	// Point the runtime at the move so the station shows it next, the way the
	// U2 empty-out does.
	if err := e.db.UpdateProcessNodeRuntimeOrders(node.ID, &order.ID, nil); err != nil {
		log.Printf("quality-hold: update runtime orders for node %d: %v", node.ID, err)
	}
	log.Printf("quality-hold: order %d carries bin %d (%s) from %s to containment %s (held by %s)",
		order.ID, seen.ID, bin.PayloadCode, node.Name, containment, actor)
	return order, nil
}

// containmentNodeMatches reports whether a containment destination names the
// node a bin sits at: directly (a concrete hold spot), or as a MEMBER of the
// destination's node group (a group destination — the bins sit on the group's
// children, and a child's name may be the group-prefixed form Core mints, so
// the suffix matches too). The members are the containment copy's: Core sends
// every containment destination with its group children on the containment
// feed (store ListContainmentDestinations). No copy held, or a destination the
// copy does not name, answers false, which routes to the caller's "no claim
// covers this" refusal — visible, not guessed.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) containmentNodeMatches(dest, nodeName string) bool {
	if dest == "" || nodeName == "" {
		return false
	}
	if dest == nodeName {
		return true
	}
	st, held := e.LocalContainment()
	if !held {
		return false
	}
	var children []string
	for _, d := range st.Destinations {
		if d.Node == dest {
			children = d.Children
		}
	}
	for _, ch := range children {
		if ch == nodeName || strings.HasSuffix(ch, "."+nodeName) {
			return true
		}
	}
	return false
}

// ReleaseFromContainment sends a verified bin from a containment node back to
// the claim's ordinary outbound — the FG drop. The claim lookup keys on the
// containment node's OWN claims: the node the bin sits at is the destination
// some claim's Quality Containment section named, and that same claim's
// outbound is where a verified bin goes. seen is the bin the person verified, as
// the page drew it: the bin, its load and its hold.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) ReleaseFromContainment(containmentNodeName string, seen ordermgr.SeenBin, actor string) (*orders.Order, error) {
	if actor == "" {
		actor = "operator"
	}
	// The claims whose containment route covers this node: the node itself, or
	// a node group whose child it is (containmentNodeMatches). A claim names
	// the group while the tile is named for the child, so equality alone
	// would refuse every release.
	// PIN: TestContainmentNodeMatches_FromTheContainmentCopy
	all, err := e.db.ListAllContainmentClaims()
	if err != nil {
		return nil, fmt.Errorf("read containment claims: %w", err)
	}
	var claims []processes.NodeClaim
	for _, c := range all {
		if e.containmentNodeMatches(c.ContainmentDestination, containmentNodeName) {
			claims = append(claims, c)
		}
	}

	// The bin, before the claims narrow: producers may share a hold spot with
	// different FG drops, and its payload picks whose outbound it goes to.
	bin, err := e.containedBin(containmentNodeName, seen.ID)
	if err != nil {
		return nil, err
	}
	payloadCode := bin.PayloadCode
	if payloadCode == "" {
		return nil, fmt.Errorf("bin %d carries no payload — a release needs the bin's payload to resolve whose outbound it goes to", seen.ID)
	}
	var routed []processes.NodeClaim
	for _, c := range claims {
		if c.PayloadCode == payloadCode || slices.Contains(c.AllowedPayloads(), payloadCode) {
			routed = append(routed, c)
		}
	}
	if len(routed) == 0 {
		return nil, fmt.Errorf("no claim that produces %s routes through %s — the covering claims are for other payloads", payloadCode, containmentNodeName)
	}
	claims = routed

	outbounds := make([]string, 0, len(claims))
	for _, c := range claims {
		if c.OutboundDestination != "" && !slices.Contains(outbounds, c.OutboundDestination) {
			outbounds = append(outbounds, c.OutboundDestination)
		}
	}
	if len(outbounds) != 1 {
		return nil, fmt.Errorf("claims for %s on %s disagree about the outbound (%d distinct) — fix the claims before releasing",
			payloadCode, containmentNodeName, len(outbounds))
	}
	outbound := outbounds[0]

	// The containment node's process node id (the move order is keyed on the
	// source process node, like every operator move): the live row of the
	// name (PIN: TestQualityHold_TheMovesAreTheLiveNodes).
	cont, err := e.processNodeOfSpot(containmentNodeName, bin.Node)
	if err != nil {
		return nil, fmt.Errorf("resolve containment node %s: %w", containmentNodeName, err)
	}
	nodeID := cont.ID
	if err := e.oneMoveAtATime(cont, domain.ButtonVerifyGood, outbound); err != nil {
		return nil, err
	}

	// THE RELEASE IS ONE CORE ACT: the move names the verified bin, its load and
	// its hold, and asks for the hold's end, and Core refuses the move, the hold
	// left on, unless that bin stands on the node with both.
	order, err := e.orderMgr.CreateHoldReleaseMoveOrder(&nodeID, cont.CoreNodeName, outbound, payloadCode, seen, ordermgr.NoDemand())
	if err != nil {
		return nil, fmt.Errorf("create release move: %w", err)
	}
	e.asks.forgetRefused(cont.CoreNodeName)
	if err := e.db.UpdateProcessNodeRuntimeOrders(nodeID, &order.ID, nil); err != nil {
		log.Printf("quality-hold: update runtime orders for containment node %d: %v", nodeID, err)
	}
	log.Printf("quality-hold: release order %d carries bin %d (%s) from containment %s to %s (verified by %s)",
		order.ID, seen.ID, payloadCode, containmentNodeName, outbound, actor)
	return order, nil
}

// containedBin is bin binID at a containment node, by either of the node's names
// (sameSpot), as the containment copy has it. A copy that may not be decided
// from is the one the person looked at: a bin whose load it names goes from it,
// and Core decides, at a Core that checks a late press
// (corelink.Link.ChecksLate). Else it refuses with its sentence.
// PIN: TestOrderButton_WhileCoreIsSilent, TestOrderButton_BeforeCoresFirstAck
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) containedBin(node string, binID int64) (protocol.ContainmentBin, error) {
	snap, err := e.containmentForDecision(node)
	if err != nil && e.link.ChecksLate() {
		snap = e.copies.Containment()
	}
	if snap == nil {
		return protocol.ContainmentBin{}, err
	}
	for _, d := range snap.Destinations {
		for _, b := range d.Bins {
			if b.BinID == binID && sameSpot(b.Node, node) && (err == nil || b.Epoch != 0) {
				return b, nil
			}
		}
	}
	if err != nil {
		return protocol.ContainmentBin{}, err
	}
	return protocol.ContainmentBin{}, fmt.Errorf("bin %d is not at %s any more — refresh the screen", binID, node)
}

// sameSpot reports whether two names are one node's: a group's spot is named by
// itself, or by its group and itself.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func sameSpot(a, b string) bool {
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// processNodeOfSpot is the station's process node for a containment node, under
// the name it was pressed by, or either of the names Core's name for it gives.
// PIN: TestReleaseFromContainment_AGroupsSpotByEitherName
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) processNodeOfSpot(pressed, core string) (*processes.Node, error) {
	node, err := e.db.GetProcessNodeByCoreNodeName(pressed)
	for _, name := range []string{core, core[strings.LastIndex(core, ".")+1:]} {
		if errors.Is(err, sql.ErrNoRows) && name != pressed {
			node, err = e.db.GetProcessNodeByCoreNodeName(name)
		}
	}
	return node, err
}

// RecallContainedPayload walks every bin of a contained payload that is still
// sitting at one of its claims' FG outbound nodes into that claim's
// containment destination. Returns the number of moves created and a list of
// per-bin refusals (each with its reason) — a recall that partially succeeds
// reports both halves, because "3 recalled, 2 refused: occupied" is the
// operator's sentence, not an error code. Each move is a press of its own: Core
// may refuse one and take the next, and each says so where it was made from
// (buttonRefused).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) RecallContainedPayload(payloadCode, actor string) (int, []string, error) {
	if actor == "" {
		actor = "operator"
	}
	claims, err := e.db.ListContainmentClaimsForPayload(payloadCode)
	if err != nil {
		return 0, nil, fmt.Errorf("read containment claims for %s: %w", payloadCode, err)
	}
	if len(claims) == 0 {
		return 0, nil, fmt.Errorf("no claim for payload %s declares a containment destination", payloadCode)
	}
	created := 0
	var refusals []string
	walked := map[string]bool{"": true} // a place two claims send their bins to is walked once
	for _, claim := range claims {
		if walked[claim.OutboundDestination] {
			continue
		}
		walked[claim.OutboundDestination] = true
		// The bin at the FG outbound, from its row in the bins table (the
		// produce claims' outbound destinations are on the watch list). A table
		// that cannot answer for it is that claim's refusal, with its sentence;
		// the other claims still recall.
		b, err := pressedRow(e, claim.OutboundDestination)
		if err != nil {
			refusals = append(refusals, err.Error())
			continue
		}
		if !b.Occupied || b.PayloadCode != payloadCode {
			continue
		}
		node, qerr := e.db.GetProcessNodeByCoreNodeName(claim.OutboundDestination)
		if qerr != nil {
			refusals = append(refusals, fmt.Sprintf("bin %d at %s: node is not a process node", b.BinID, claim.OutboundDestination))
			continue
		}
		nodeID := node.ID
		if err := e.oneMoveAtATime(node, domain.ButtonRecall, claim.ContainmentDestination); err != nil {
			refusals = append(refusals, fmt.Sprintf("bin %d at %s: %v", b.BinID, claim.OutboundDestination, err))
			continue
		}
		// One Core act, as the station's hold: the move names the bin read
		// above and asks for its hold (CreateHoldMoveOrder).
		order, merr := e.orderMgr.CreateHoldMoveOrder(&nodeID, claim.OutboundDestination, claim.ContainmentDestination,
			payloadCode, ordermgr.SeenBin{ID: b.BinID, Epoch: b.Epoch}, actor, ordermgr.NoDemand())
		if merr != nil {
			refusals = append(refusals, fmt.Sprintf("bin %d at %s: %v", b.BinID, claim.OutboundDestination, merr))
			continue
		}
		e.asks.forgetRefused(claim.OutboundDestination)
		if uerr := e.db.UpdateProcessNodeRuntimeOrders(nodeID, &order.ID, nil); uerr != nil {
			log.Printf("quality-hold: update runtime orders for node %d: %v", nodeID, uerr)
		}
		log.Printf("quality-hold: recall order %d carries bin %d (%s) from %s to containment %s (by %s)",
			order.ID, b.BinID, payloadCode, claim.OutboundDestination, claim.ContainmentDestination, actor)
		created++
	}
	return created, refusals, nil
}

// ClearBinQualityHold takes a bin's quality hold off on Core with no move, for a
// bin no VERIFY GOOD reaches: UNHOLD on the containment page, a press made on
// that bin (askPress). seen is the bin, its load and its hold as the page's row
// drew them, so Core refuses it for another of either. A row that says no load,
// an older Core's, goes as a question. Live with no containment set up: Core's
// carrier rule holds a bin too (HoldBinForCarrierRule).
// PIN: TestUnhold_SaysWhatBecameOfItOnItsRow
func (e *Engine) ClearBinQualityHold(seen ordermgr.SeenBin, by string) error {
	a, _, err := askPress(e, 0, protocol.AskQualityHold, protocol.QualityHoldRequest{BinID: seen.ID, Epoch: seen.Epoch, HoldAt: seen.HoldAt, By: by}, nil)
	if err == nil && !a.OK() {
		err = refusalOf(a)
	}
	return err
}
