package engine

import (
	"database/sql"
	"fmt"
	"log"

	"shingoedge/store"
	"shingoedge/store/lineside"
	"shingoedge/store/processes"
)

// lineside_strand.go: a cutover strands the process's lineside piles.
// Operators run out what they pull, so a pile with parts left at a cutover is
// most likely the size of a declaration error: it becomes a stranded record,
// logged as a count anomaly, that never drains, counts or revives, even when
// the style comes back (ticks then deduct from the new bin); the next pull of
// the part makes a new active pile. A cutover is every active-style flip, the
// changeover's (completeCutover) and the admin's (SetProcessActiveStyle),
// through the one flip verb (flipActiveStyle); a node the changeover does not
// touch is stranded too. The flip records no carrier: a seat keeps the part
// its bind recorded.
// PIN: TestSetProcessActiveStyle_StrandsEveryPileAndNothingRevives, TestCompleteCutover_StrandsEveryPileAndSendsBothLevels, TestFlip_ChangesNoSeat

// strandLinesidePiles folds every active pile at the process's nodes into its
// (node, payload) stranded row, logs each as a count anomaly, and sends both
// levels (active 0, stranded N) for each. In the same transaction it clears
// the departing part's produce holds (cutoverHoldClears; a consume seat holds
// nothing: a stroke its pile and cart do not take is logged, chargeOrLog) and
// points each node the incoming style claims at that claim (pointNodesAtStyle).
// proc is the process as read before the flip, so its active style is the
// departing one; styleID is the incoming style.
func (e *Engine) strandLinesidePiles(proc *processes.Process, styleID *int64) error {
	// The write and the mark are one change to the seat for the lineside
	// report (countMu); PilesChanged takes the flush lock inside it.
	e.countMu.Lock()
	defer e.countMu.Unlock()
	processID := proc.ID
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return fmt.Errorf("cutover nodes for process %d: %w", processID, err)
	}
	runtimes, err := e.db.ProcessNodeRuntimes(nodeIDsOf(nodes))
	if err != nil {
		return fmt.Errorf("cutover seats for process %d: %w", processID, err)
	}
	clears, err := e.cutoverHoldClears(proc, styleID, nodes, runtimes)
	if err != nil {
		return fmt.Errorf("cutover holds for process %d: %w", processID, err)
	}
	pointers, err := e.pointNodesAtStyle(styleID, nodes, runtimes)
	if err != nil {
		return fmt.Errorf("cutover claim pointers for process %d: %w", processID, err)
	}
	stranded, err := e.db.StrandLinesidePiles(processID, func(tx *sql.Tx) error {
		if err := clears.writeIn(tx); err != nil {
			return err
		}
		return pointers.writeIn(tx)
	})
	if err != nil {
		return fmt.Errorf("strand lineside piles for process %d: %w", processID, err)
	}
	clears.queued()
	keys := make([]lineside.Key, 0, 2*len(stranded))
	for _, s := range stranded {
		log.Printf("lineside: count anomaly at cutover: node=%d core_node=%s payload=%s qty=%d stranded (process %d)",
			s.NodeID, s.CoreNodeName, s.PayloadCode, s.Qty, processID)
		keys = append(keys,
			lineside.Key{NodeID: s.NodeID, CoreNodeName: s.CoreNodeName, PayloadCode: s.PayloadCode, State: lineside.StateActive},
			lineside.Key{NodeID: s.NodeID, CoreNodeName: s.CoreNodeName, PayloadCode: s.PayloadCode, State: lineside.StateStranded})
	}
	if sink := e.deltaSink(); len(keys) > 0 && sink != nil {
		sink.PilesChanged(keys...)
	}
	return nil
}

// flipActiveStyle is the active-style flip: db.SetActiveStyle and the
// reporting point's sync, then, when the style changed, strandLinesidePiles
// (piles, departing holds and claim pointers in one transaction) and the
// process's plant.claims publish, so Core's mirror marks the new running style
// within one message. Re-setting the running style is no flip. The admin
// switch (admin_style_switch.go) and the changeover's completeCutover route
// here. The sync sits before the same-style return, so a new process's first
// style gets its point and a retry still syncs; its error is returned (a point
// left on the old style charges the ticks to nobody). Strand and publish
// failures are logged: the style is set, and the snapshot backs the publish.
// PIN: TestFlip_AdminSwitchCreatesThePointInTheEngine, TestFlip_SyncsThePointInsideTheVerb
func (e *Engine) flipActiveStyle(processID int64, styleID *int64) error {
	proc, err := e.db.GetProcess(processID)
	if err != nil {
		return fmt.Errorf("get process %d: %w", processID, err)
	}
	if err := e.db.SetActiveStyle(processID, styleID); err != nil {
		return err
	}
	if err := e.syncPrimaryPoint(processID, proc.CounterPLCName, proc.CounterTagName); err != nil {
		return fmt.Errorf("sync reporting point for process %d: %w", processID, err)
	}
	if sameStyle(proc.ActiveStyleID, styleID) {
		return nil
	}
	if err := e.strandLinesidePiles(proc, styleID); err != nil {
		log.Printf("lineside: style flip on process %d: %v", processID, err)
	}
	e.publishPlantClaims(processID)
	return nil
}

// claimPointers is the pointer verb's writes: each node's runtime pointed at
// the claim the style has for it.
type claimPointers []claimPointer

type claimPointer struct{ nodeID, claimID int64 }

// pointNodesAtStyle reads what the pointer verb writes: every node the style
// claims BY NAME whose runtime points elsewhere. A node the style does not
// claim keeps its pointer — never NULL: it names the cart still standing
// there, the claim its release falls back to (service.OfferClaim), and a
// fanned-out position carries its parent's claim under no name of its own. Nodes whose
// task already advanced the pointer write nothing. One statement (the
// style's claims); the nodes and runtimes are the caller's, read before the
// transaction the writes ride (the store is one connection).
// PIN: TestFlip_NeverNullsAPointer, TestFlip_PointsEveryClaimedNodeAtTheIncomingStyle
func (e *Engine) pointNodesAtStyle(styleID *int64, nodes []processes.Node,
	runtimes map[int64]*processes.RuntimeState) (claimPointers, error) {
	if styleID == nil || len(nodes) == 0 {
		return nil, nil
	}
	claims, err := e.db.NodeClaimsForStyles([]int64{*styleID})
	if err != nil {
		return nil, err
	}
	only := &processes.Process{ActiveStyleID: styleID}
	var out claimPointers
	for i := range nodes {
		rt := runtimes[nodes[i].ID]
		claim := claims.Resolve(only, &nodes[i], store.ActiveStyleFirst)
		if rt == nil || claim == nil || (rt.ActiveClaimID != nil && *rt.ActiveClaimID == claim.ID) {
			continue
		}
		out = append(out, claimPointer{nodeID: nodes[i].ID, claimID: claim.ID})
	}
	return out, nil
}

// writeIn points each node at its claim: the claim only, never the count.
// PIN: TestFlip_LeavesTheCount
func (p claimPointers) writeIn(ex processes.DBTX) error {
	for _, w := range p {
		claimID := w.claimID
		if err := processes.SetRuntimeClaim(ex, w.nodeID, &claimID); err != nil {
			return err
		}
	}
	return nil
}

// pointProcessAtStyle is the pointer verb on its own, for the cancel: the
// style does not change there, so no strand carries it.
func (e *Engine) pointProcessAtStyle(processID int64, styleID *int64) error {
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return err
	}
	runtimes, err := e.db.ProcessNodeRuntimes(nodeIDsOf(nodes))
	if err != nil {
		return err
	}
	pointers, err := e.pointNodesAtStyle(styleID, nodes, runtimes)
	if err != nil {
		return err
	}
	return pointers.writeIn(e.db.DB)
}

// publishPlantClaims rings the injected plant-claims publish (engine.go,
// wired at the composition root). The notifier's own errors are logged
// inside the closure — a failed publish must not surface as a flip failure.
func (e *Engine) publishPlantClaims(processID int64) {
	if fn := loaded(&e.plantClaimsFn); fn != nil {
		fn(processID)
	}
}

func sameStyle(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
