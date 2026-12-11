package engine

import (
	"fmt"

	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// loadActiveNode loads a process node, its runtime state, and active claim.
// Pure function - takes db parameter instead of Engine receiver.
func loadActiveNode(db *store.DB, nodeID int64) (*processes.Node, *processes.RuntimeState, *processes.NodeClaim, error) {
	node, err := db.GetProcessNode(nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	runtime, err := db.EnsureProcessNodeRuntime(nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	claim := requestedClaimAtNode(db, node)
	return node, runtime, claim, nil
}

// loadActiveNode (Engine method) is the package loadActiveNode with the node's
// claim resolved by claimAtNode: at a window or position of a Core loader it
// returns the claim synthesized from that loader, so the operator load, clear
// and request paths treat the node as a loader with no stored style claim. The
// synthetic claim has ID 0; a caller that persists active_claim_id must guard
// on it. A stored claim at a node Core's loader set names is not read; a node
// whose Core loader is gone stops being a loader, and LOAD, CLEAR and the
// loader requests refuse with "no active claim" (requireLoaderClaim).
func (e *Engine) loadActiveNode(nodeID int64) (*processes.Node, *processes.RuntimeState, *processes.NodeClaim, error) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	runtime, err := e.db.EnsureProcessNodeRuntime(nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	return node, runtime, e.claimAtNode(node), nil
}

// claimAtNode is the claim resolver for a node the engine acts on: the claim
// synthesized from the Core loader the node belongs to when Core's loader set
// names it, otherwise the stored per-style claim, otherwise nil. The operator
// doors (loadActiveNode) and the order-completion chain
// (orderCompletionCtx.Claim) both read it, so a node is a loader to one exactly
// when it is a loader to the other; the board's tile asks in the same order
// (service buildNodeTile). The loader arm is a lookup in the loader store's
// in-memory snapshot, with no SQLite read and no Core round trip.
// PIN: TestLoaderPrecedence_CoreLoaderWinsOverAStoredClaim, TestPinD3b_ConfirmedL1AtACoreOwnedLoader_FilesOneL2, TestPinCoreOwnedLoader_L2LandingClearsAndRePushes
func (e *Engine) claimAtNode(node *processes.Node) *processes.NodeClaim {
	if node == nil {
		return nil
	}
	if claim := e.synthLoaderClaim(node.CoreNodeName); claim != nil {
		return claim
	}
	return requestedClaimAtNode(e.db, node)
}

// requireLoaderClaim is the shared precondition of every operator action only a
// loader window may take: LOAD, CLEAR, push-empty-out, request-full-bin. Its
// sentences are what an operator reads when a tap is refused ("not a
// manual_swap node"), so they are behaviour. It takes an already-loaded node
// and claim because LoadBin runs its on-deck check between the load and this
// gate. loaderCardNode (operator_supply_refusal.go) asks the same question with
// its own sentence, naming the offending mode.
func requireLoaderClaim(node *processes.Node, claim *processes.NodeClaim) error {
	if claim == nil {
		return fmt.Errorf("node %s has no active claim", node.Name)
	}
	if !claim.IsLoaderNode() {
		return fmt.Errorf("node %s is not a manual_swap node", node.Name)
	}
	return nil
}

// synthLoaderClaim returns a synthesized manual_swap NodeClaim for a node that is a
// member of a Core-owned loader, or nil if the node belongs to no loader. Resolved
// through the SAME LoaderStore the runtime uses, so the synthesized view never
// diverges from dispatch. See domain.Loader.SynthClaim.
func (e *Engine) synthLoaderClaim(coreNodeName string) *processes.NodeClaim {
	if coreNodeName == "" {
		return nil
	}
	l, err := e.loaders().LoaderForNode(domain.NodeID(coreNodeName))
	if err != nil || l == nil {
		return nil
	}
	return l.SynthClaim(domain.NodeID(coreNodeName))
}

// requestedClaimAtNode returns the claim the node's current style says governs
// it, from the db: the claim under process.ActiveStyleID, which until cutover
// is the from-style; else, while a changeover targets a style
// (target_style_id), that style's claim, for a node only the new style has
// (an add-node changeover). It is the requested claim, not the carrier's
// identity: it moves the instant a changeover moves the process. Most callers
// want that (geometry, pairing, staging, routing); a reader of what stands on
// the node reads the runtime row's resident payload. finalizeChangeoverRow
// clears target_style_id first, so after finalize a node the new style does
// not claim resolves nil, the honest "no active claim".
// PIN: TestFindActiveClaim_PostCutover
func requestedClaimAtNode(db *store.DB, node *processes.Node) *processes.NodeClaim {
	process, err := db.GetProcess(node.ProcessID)
	if err != nil {
		return nil
	}
	return requestedClaimForProcess(db, process, node)
}

// requestedClaimForProcess is requestedClaimAtNode for a caller that already
// holds the process row: the point read for one node (an operator action, a
// departure stamp, an A/B flip). Active first (store.ActiveStyleFirst): which
// style's claim governs this node as configured now. orders.Manager asks the
// opposite precedence, for an order that does not exist yet, under the same
// name with the other constant.
func requestedClaimForProcess(db *store.DB, process *processes.Process, node *processes.Node) *processes.NodeClaim {
	return db.ResolveNodeClaim(process, node, store.ActiveStyleFirst)
}

// positionClaimForTask derives the per-position claim for a press position that
// owns changeover work but has no style_node_claims row of its own. parentClaimID
// is the node task's record of which side the position was planned from
// (ToClaimID for the material arriving, FromClaimID for the material on the
// position), both the persisted parent press-index row. It returns nil for
// anything domain.PositionClaimFromParent does not recognise as a position of a
// press-index parent, so the caller refuses rather than act on an invented claim.
func (e *Engine) positionClaimForTask(parentClaimID *int64, coreNodeName string) *processes.NodeClaim {
	if parentClaimID == nil {
		return nil
	}
	parent, err := e.db.GetStyleNodeClaim(*parentClaimID)
	if err != nil {
		return nil
	}
	return domain.PositionClaimFromParent(parent, coreNodeName)
}

// changeoverToClaim resolves the TARGET-style claim a per-node changeover
// action acts on: the persisted row when the node has one, otherwise the position
// derivation for a fanned-out press position.
func (e *Engine) changeoverToClaim(toStyleID int64, node *processes.Node, task *processes.NodeTask) *processes.NodeClaim {
	if claim, err := e.db.GetStyleNodeClaimByNode(toStyleID, node.CoreNodeName); err == nil && claim != nil {
		return claim
	}
	if task == nil {
		return nil
	}
	return e.positionClaimForTask(task.ToClaimID, node.CoreNodeName)
}

// loadChangeoverNodeTask loads the changeover station task and node task for a given changeover and node.
// Pure function - takes db parameter instead of Engine receiver.
func loadChangeoverNodeTask(db *store.DB, changeoverID int64, node *processes.Node) (*processes.StationTask, *processes.NodeTask, error) {
	var changeoverTask *processes.StationTask
	if node.OperatorStationID != nil {
		task, err := db.GetChangeoverStationTaskByStation(changeoverID, *node.OperatorStationID)
		if err != nil {
			return nil, nil, err
		}
		changeoverTask = task
	}
	nodeTask, err := db.GetChangeoverNodeTaskByNode(changeoverID, node.ID)
	if err != nil {
		return nil, nil, err
	}
	return changeoverTask, nodeTask, nil
}

// persistedClaimID is the claim's stored row id, for the runtime's
// active_claim_id, or nil for a claim with no row: one synthesized from a Core
// loader (Loader.SynthClaim, ID 0). A 0 foreign key is never written.
func persistedClaimID(claim *processes.NodeClaim) *int64 {
	if claim == nil || claim.ID == 0 {
		return nil
	}
	id := claim.ID
	return &id
}
