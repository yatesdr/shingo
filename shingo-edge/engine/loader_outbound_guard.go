package engine

import (
	"log"

	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// ── ONE BIN LEAVES A LOADER ONCE ──────────────────────────────────────────
//
// A loader window is one slot holding one bin, so one outbound move at a time
// is owed, by the LOAD; the empty's confirm files none, whoever confirmed it.
// The LOAD's ask says where the bin goes (sendsTo) and Core orders the move
// with it; this Edge files it (fileLoadedOutbound) when the answer names none.
// PIN: TestLoaderOutbound_IsFiledAtTheLoad_CoreBorn, TestLoaderOutbound_IsFiledAtTheLoad_EdgeBorn, TestLoaderOutbound_ConfirmAndLoadTogetherFileOne
//
// A second LOAD on one bin (a double tap, a stale board) meets the guard
// (outboundMoveInFlight), as the order layer has no dedup for move orders.
// PushEmptyOut keeps its own guard for the U2 (emptyOutInFlight).
// PIN: TestFileLoadedOutbound_FilesOnceForOneBin

// outboundFor resolves where a side-cycle move leaving node goes, for both
// creators of one: fileLoadedOutbound (the L2, RoleProduce) and
// createUnloaderEmptyOut (the U2, RoleConsume). Core's loader for role wins
// when it names an outbound; the claim's is the fallback (outboundDest). A
// consume window reaching LoadBin misses the produce lookup and keeps the
// claim's, as a stage-2 window (TakesBare) does at the U2's consume lookup,
// where the claim is the loader's SynthClaim. ok is false, with the reason
// logged, for a blank outbound and for the node itself.
// Scar: edge-engine-outbound-stale-claim
// PIN: TestPinOutbound_BlankFilesNothing_AtAllThreeSites, TestPinOutbound_SameNodeFilesNothing_AtTheTwoGuardedSites, TestLoadFallback_RefusesASameNodeL2
func (e *Engine) outboundFor(node *processes.Node, claim *processes.NodeClaim, role domain.LoaderRole) (string, bool) {
	outbound := e.outboundDest(node, claim, role)
	who, leg, what := "loader", "L2", "filled"
	if role == domain.RoleConsume {
		who, leg, what = "unloader", "U2", "empty"
	}
	switch outbound {
	case "":
		e.logFn("side-cycle: %s %s has no OutboundDestination — cannot create %s (%s bin will sit until operator manually moves it)",
			who, node.Name, leg, what)
		return "", false
	case node.CoreNodeName:
		e.logFn("side-cycle: %s %s OutboundDestination same as CoreNode — skipping %s (would be a same-node move)",
			who, node.Name, leg)
		return "", false
	}
	return outbound, true
}

// outboundDest is outboundFor's answer before its checks: the aggregate's
// outbound for role, else the claim's, "" for none. Says nothing.
func (e *Engine) outboundDest(node *processes.Node, claim *processes.NodeClaim, role domain.LoaderRole) string {
	outbound := ""
	if claim != nil {
		outbound = claim.OutboundDestination
	}
	if l, err := e.loaders().LoaderAt(domain.NodeID(node.CoreNodeName), role); err == nil && l != nil && l.OutboundDest() != "" {
		outbound = l.OutboundDest()
	}
	return outbound
}

// sendsTo is where a tap at a window sends its bin: outboundFor's answer with
// nothing logged, "" for nowhere, as at a home, whose outbound is blank or
// itself, and at a stage 2 whose finished carts the process pulls off the
// window. A LOAD's and a CLEAR's ask carry it (BinLoadRequest.SendTo), and the
// LOAD's refusal words ask it.
// PIN: TestSendsTo_WhatTheTapsAskCarries
func (e *Engine) sendsTo(node *processes.Node, claim *processes.NodeClaim, role domain.LoaderRole) string {
	if role == domain.RoleConsume && claim.PulledDirectly {
		return ""
	}
	out := e.outboundDest(node, claim, role)
	if out == node.CoreNodeName {
		return ""
	}
	return out
}

// outboundMoveInFlight reports whether this loader's slot already owes an
// outbound move: a live move whose source is the core node, tracked at this
// process node or another, since a shared loader's windows are tracked against
// several process rows. A read error reports one in flight: a missed L2 leaves
// a loaded bin standing, where a duplicate wedges a robot against an empty
// node until someone cancels it by hand.
// Scar: edge-engine-l2-guard-sibling-row
// PIN: TestOutboundMoveInFlight_SeesTheSlotsOwnMove, TestOutboundMoveInFlight_IgnoresArrivals
func (e *Engine) outboundMoveInFlight(processNodeID int64, coreNodeName string) bool {
	active, err := e.db.ListActiveOrdersByProcessNodeOrSource(processNodeID, coreNodeName)
	if err != nil {
		log.Printf("loader-outbound: check in-flight move for node %s: %v — assuming one is in flight", coreNodeName, err)
		return true
	}
	for _, o := range active {
		if o.OrderType != orders.TypeMove {
			continue
		}
		// A move leaving this slot counts. An inbound move tracked at this
		// process node is somebody else's bin arriving, and blocking on it
		// would stall the loader instead of protecting it.
		if o.SourceNode == coreNodeName {
			return true
		}
	}
	return false
}

// fileLoadedOutbound files the outbound move (the L2) a loaded bin is owed, or
// declines because the slot already owes one, points the node's runtime at the
// move it filed so the loader board shows it next, and reports whether it
// filed. The L2 carries the part loaded, so the robot group is chosen from it
// at birth, and auto-confirms: no operator stands at the supermarket to
// CONFIRM. binID names the carrier when the filer read it (the LOAD's
// lost-reply arm): Core refuses the move when that carrier is not on the
// window, and lifts it and no other; 0 names none, after a LOAD Core answered.
// The move filed is logged; a skip is a debug line.
func (e *Engine) fileLoadedOutbound(node *processes.Node, claim *processes.NodeClaim, payloadCode string, binID int64) bool {
	outbound, ok := e.outboundFor(node, claim, domain.RoleProduce)
	if !ok {
		return false
	}
	if e.outboundMoveInFlight(node.ID, node.CoreNodeName) {
		// Not a warning: a second LOAD on the same bin is the guard's whole job.
		e.debugFn("loader-outbound: %s already owes an outbound move — skipping a second one from LOAD", node.CoreNodeName)
		return false
	}
	// NoDemand: nothing asked for this. A loaded bin owes an outbound move, and
	// the guard above is the system deciding to file it — the definition of
	// structurally originless.
	order, err := e.orderMgr.CreateMoveOrderWithPayloadCodeForBin(&node.ID, 1, node.CoreNodeName, outbound, payloadCode, binID, true,
		orders.NoDemand())
	if err != nil {
		log.Printf("loader-outbound: create outbound move for %s → %s: %v", node.CoreNodeName, outbound, err)
		return false
	}
	log.Printf("loader-outbound: order %d for %s → %s payload=%q (load)", order.ID, node.CoreNodeName, outbound, payloadCode)
	if err := e.db.SetProcessNodeRuntimeActiveOrder(node.ID, &order.ID); err != nil {
		log.Printf("bin_ops: update runtime orders for node %d: %v", node.ID, err)
	}
	return true
}
