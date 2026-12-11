// operator_supply_refusal.go — the loader operator's "I cannot fill this call",
// and the withdrawal of it.
//
// One person telling another person they cannot supply them. Not an inventory
// record and not a verdict: Shingo's own pool count cannot make this statement,
// because Shingo is a subset of the greater Martinrea system and a human on a
// reach truck can see material — and the absence of material — that no query
// here will ever know about.

package engine

import (
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// RefuseSupply records that the operator at this loader window cannot supply a
// payload. It is keyed (loader_node, payload_code), the card under the
// operator's thumb, so it reaches nothing wider. It needs no live call: the
// person on the reach truck knows the rack is empty when they look, and the
// board puts a refusal on a cell that has a call for that payload
// (StationService.buildNodeTile), so it reaches the next cell to ask. What it
// checks is that the node is a real loader card (loaderCardNode).
// PIN: TestRefuseSupply_WritesOneRowKeyedOnTheCard, TestRefuseSupply_AcceptsAPayloadWithNoCallYet
func (e *Engine) RefuseSupply(processNodeID int64, payloadCode, refusedBy string) error {
	node, err := e.loaderCardNode(processNodeID, payloadCode)
	if err != nil {
		return err
	}
	if refusedBy == "" {
		refusedBy = node.Name
	}
	if err := e.db.OpenSupplyRefusal(node.CoreNodeName, payloadCode, refusedBy); err != nil {
		return err
	}
	e.logFn("supply_refusal: %s cannot supply %s (by %s)", node.CoreNodeName, payloadCode, refusedBy)
	e.announceRefusal(node.CoreNodeName, payloadCode)
	// Local first, then Core: the write above turned the card dormant, and this
	// tells the rest of the plant. A Core that is down does not stop the record.
	e.emitSupplyRefusal(protocol.SupplyRefusalState{
		Action: protocol.SupplyRefusalOpened, LoaderNode: node.CoreNodeName,
		PayloadCode: payloadCode, RefusedAt: time.Now().UTC(), RefusedBy: refusedBy,
	})
	return nil
}

// UndoSupplyRefusal withdraws a refusal: the mis-tap path, since a refusal may
// make another operator abandon a run. The normal ending is a LOAD at the
// window, which clears the same row. It needs no live call: a refusal can
// outlive the order behind it. Core hears of it only when a row went.
// PIN: TestUndoSupplyRefusal_WorksAfterTheCallIsGone, TestUndoSupplyRefusal_ClosedOnlyWhenARowWent
func (e *Engine) UndoSupplyRefusal(processNodeID int64, payloadCode string) error {
	node, err := e.loaderCardNode(processNodeID, payloadCode)
	if err != nil {
		return err
	}
	deleted, err := e.db.DeleteSupplyRefusal(node.CoreNodeName, payloadCode)
	if err != nil {
		return err
	}
	// Closed only for a row that went: an undo of nothing (a second tap, or a
	// card a LOAD already cleared) has nothing to tell Core.
	if !deleted {
		return nil
	}
	e.logFn("supply_refusal: %s withdrew the refusal for %s", node.CoreNodeName, payloadCode)
	e.announceRefusal(node.CoreNodeName, payloadCode)
	e.emitSupplyRefusal(protocol.SupplyRefusalState{
		Action: protocol.SupplyRefusalClosed, LoaderNode: node.CoreNodeName, PayloadCode: payloadCode,
	})
	return nil
}

// AckSupplyRefusal records the cell operator's answer to a refusal, wait or
// changeover. The answer is the modal's dismissal, so no snooze interval is
// invented: the answer is durable and the question is not asked twice. WAIT is
// recorded, not left as the absence of an action: "chose to keep waiting" and
// "nobody has looked" are different facts. A second answer is logged and
// ignored; the first stands.
// PIN: TestAckSupplyRefusal_RecordsTheAnswerAndIsIdempotent
func (e *Engine) AckSupplyRefusal(processNodeID int64, loaderNode, payloadCode, choice string) error {
	switch choice {
	case protocol.SupplyRefusalChoiceWait, protocol.SupplyRefusalChoiceChangeover:
	default:
		return fmt.Errorf("unknown answer %q — a refusal is answered with wait or changeover", choice)
	}
	node, err := e.db.GetProcessNode(processNodeID)
	if err != nil || node == nil {
		return fmt.Errorf("no such process node %d", processNodeID)
	}
	// The process NAME, matching the demand grain — the same identity the episode
	// key carries, so the two join with no translation.
	processName := e.processName(node.ProcessID)
	ok, err := e.db.AckSupplyRefusal(loaderNode, payloadCode, choice, processName)
	if err != nil {
		return err
	}
	if !ok {
		// Already answered. Not an error the operator should see as a failure —
		// it means a second tap, or a second screen, and the first answer stands.
		e.logFn("supply_refusal: %s/%s already answered; %q from %s ignored",
			loaderNode, payloadCode, choice, processName)
		return nil
	}
	e.logFn("supply_refusal: %s answered %s/%s with %q", processName, loaderNode, payloadCode, choice)
	e.announceRefusal(loaderNode, payloadCode)
	now := time.Now().UTC()
	e.emitSupplyRefusal(protocol.SupplyRefusalState{
		Action: protocol.SupplyRefusalAcked, LoaderNode: loaderNode, PayloadCode: payloadCode,
		AckAt: &now, AckChoice: choice, AckProcessID: processName,
	})
	return nil
}

// emitSupplyRefusal puts one refusal message on the outbox for Core. A failed
// enqueue is logged, not returned: the local write already did the job here,
// and the table is digested into every heartbeat (FeedRefusals). While Core's
// open set differs, Core sends its snapshot and ApplySupplyRefusalSnapshot
// re-emits what this Edge owns and Core lacks, so a message that failed to
// enqueue, expired or arrived out of order heals the same way.
func (e *Engine) emitSupplyRefusal(msg protocol.SupplyRefusalState) {
	data, err := e.encodeSupplyRefusal(msg)
	if err != nil {
		e.logFn("supply_refusal: %v", err)
		return
	}
	if _, err := e.db.EnqueueOutbox(data, protocol.SubjectSupplyRefusal); err != nil {
		e.logFn("supply_refusal: enqueue %s/%s: %v", msg.LoaderNode, msg.PayloadCode, err)
	}
}

// encodeSupplyRefusal builds the outbox payload for one refusal message.
func (e *Engine) encodeSupplyRefusal(msg protocol.SupplyRefusalState) ([]byte, error) {
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectSupplyRefusal,
		protocol.Address{Role: protocol.RoleEdge, Station: e.cfg.StationID()},
		protocol.Address{Role: protocol.RoleCore},
		&msg,
	)
	if err != nil {
		return nil, fmt.Errorf("build envelope %s/%s: %w", msg.LoaderNode, msg.PayloadCode, err)
	}
	data, err := env.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode %s/%s: %w", msg.LoaderNode, msg.PayloadCode, err)
	}
	return data, nil
}

// HandleSupplyRefusalState applies a refusal Core broadcast to every Edge. The
// sender gets its own message back; every apply is idempotent, so one Edge
// runs the path a multi-Edge plant runs. At this Edge's own window an Opened
// or Closed is not applied: a refusal's existence there is this Edge's
// (mergeRefusalSnapshot), already written, and a stale Opened applied after an
// undo would re-create the refusal with nothing left to heal it; ignored, the
// heartbeat digest differs and the snapshot re-sends the Closed. An ack applies
// at any window; a failed ownership read applies the message.
// PIN: TestHandleSupplyRefusalState_OwnWindowExistenceIsLocal
func (e *Engine) HandleSupplyRefusalState(st protocol.SupplyRefusalState) {
	if st.LoaderNode == "" || st.PayloadCode == "" {
		return
	}
	if (st.Action == protocol.SupplyRefusalOpened || st.Action == protocol.SupplyRefusalClosed) && e.ownsRefusalWindow(st.LoaderNode) {
		e.logFn("supply_refusal: %s for %s/%s is this Edge's own window — its table stands, not applied",
			st.Action, st.LoaderNode, st.PayloadCode)
		return
	}
	var err error
	switch st.Action {
	case protocol.SupplyRefusalOpened:
		err = e.db.OpenSupplyRefusal(st.LoaderNode, st.PayloadCode, st.RefusedBy)
	case protocol.SupplyRefusalAcked:
		_, err = e.db.AckSupplyRefusal(st.LoaderNode, st.PayloadCode, st.AckChoice, st.AckProcessID)
	case protocol.SupplyRefusalClosed:
		_, err = e.db.DeleteSupplyRefusal(st.LoaderNode, st.PayloadCode)
	default:
		e.logFn("supply_refusal: unknown action %q for %s/%s — ignored",
			st.Action, st.LoaderNode, st.PayloadCode)
		return
	}
	if err != nil {
		e.logFn("supply_refusal: apply %s for %s/%s: %v", st.Action, st.LoaderNode, st.PayloadCode, err)
		return
	}
	e.announceRefusal(st.LoaderNode, st.PayloadCode)
}

// ownsRefusalWindow reports whether loaderNode is one of this Edge's loader
// windows. false when the ownership read fails.
func (e *Engine) ownsRefusalWindow(loaderNode string) bool {
	own, err := e.refusalOwnership()
	if err != nil {
		e.logFn("supply_refusal: ownership of %s: %v — applied as a broadcast", loaderNode, err)
		return false
	}
	return own.windows[loaderNode]
}

// ApplySupplyRefusalSnapshot takes Core's whole open refusal set, sent when
// this Edge's FeedRefusals digest differed from Core's. It merges per field
// (mergeRefusalSnapshot): a row's existence is the window's Edge's, an ack the
// answering process's Edge's while Core holds the row open, the rest Core's.
// A fact this Edge owns and Core lacks is kept and its message re-emitted. The
// read, the rewrite and the re-emitted messages commit in one transaction; the
// next heartbeat digests the table as it then stands.
// PIN: TestApplySupplyRefusalSnapshot_Ownership
func (e *Engine) ApplySupplyRefusalSnapshot(snap protocol.SupplyRefusalSnapshot) error {
	own, err := e.refusalOwnership()
	if err != nil {
		e.logFn("supply_refusal: snapshot: %v — not applied", err)
		return err
	}
	var heals []protocol.SupplyRefusalState
	err = e.db.ReconcileSupplyRefusals(func(open []store.SupplyRefusal) ([]store.SupplyRefusal, [][]byte, error) {
		keep, emits := mergeRefusalSnapshot(open, snap.Open, own)
		outbox := make([][]byte, 0, len(emits))
		for _, m := range emits {
			data, err := e.encodeSupplyRefusal(m)
			if err != nil {
				return nil, nil, err
			}
			outbox = append(outbox, data)
		}
		heals = emits
		return keep, outbox, nil
	})
	if err != nil {
		e.logFn("supply_refusal: snapshot: %v — not applied", err)
		return err
	}
	for _, m := range heals {
		e.logFn("supply_refusal: snapshot: Core is missing %s for %s/%s — re-sent", m.Action, m.LoaderNode, m.PayloadCode)
	}
	e.announceRefusal("", "")
	return nil
}

// loaderCardNode resolves a process node to the loader window a card lives on,
// and refuses anything that is not one. It is the authorization this HMI can
// make: the operator endpoints carry a node id and no station identity, so the
// check is that the node is a manual_swap loader window that renders on some
// station's board (a node with no operator station renders no card).
// PIN: TestRefuseSupply_StillRequiresARealLoaderWindow, TestRefuseSupply_RejectsANodeThatIsNotALoaderWindow
func (e *Engine) loaderCardNode(processNodeID int64, payloadCode string) (*processes.Node, error) {
	if payloadCode == "" {
		return nil, fmt.Errorf("a refusal names a payload; none was given")
	}
	node, err := e.db.GetProcessNode(processNodeID)
	if err != nil || node == nil {
		return nil, fmt.Errorf("no such process node %d", processNodeID)
	}
	if err := loaderCardShape(node); err != nil {
		return nil, err
	}
	// Engine.loadActiveNode, not the package-level one: it synthesizes the
	// manual_swap claim of a Core-owned loader window with no stored claim,
	// without which every Core-owned loader would fail this check.
	_, _, claim, cerr := e.loadActiveNode(processNodeID)
	if cerr != nil {
		claim = nil
	}
	if err := loaderCardClaim(node, claim); err != nil {
		return nil, err
	}
	return node, nil
}

// loaderCardShape is loaderCardNode's check on the node row itself: it names a
// Core node, and it renders on an operator station's board.
func loaderCardShape(node *processes.Node) error {
	if node.CoreNodeName == "" {
		return fmt.Errorf("node %s has no core node name", node.Name)
	}
	if node.OperatorStationID == nil {
		return fmt.Errorf("node %s belongs to no operator station, so it renders no card",
			node.Name)
	}
	return nil
}

// loaderCardClaim is loaderCardNode's check on the node's active claim: there
// is one, and it is a loader window's.
func loaderCardClaim(node *processes.Node, claim *processes.NodeClaim) error {
	if claim == nil {
		return fmt.Errorf("node %s has no active claim", node.Name)
	}
	if !claim.IsLoaderNode() {
		return fmt.Errorf("node %s is not a loader window (swap mode %q)", node.Name, claim.SwapMode)
	}
	return nil
}

// The live-call check is removed on purpose (RefuseSupply says why).

// announceRefusal tells the station boards the refusal table changed at a
// card (EventSupplyRefusalChanged); blank names for Core's snapshot, which may
// have changed any card. After the write, never before it. PIN:
// TestSupplyRefusalChanged_EveryDoorThatWritesTheTable.
func (e *Engine) announceRefusal(loaderNode, payloadCode string) {
	e.Events.Emit(Event{
		Type:      EventSupplyRefusalChanged,
		Timestamp: clock.Now(),
		Payload:   SupplyRefusalChangedEvent{LoaderNode: loaderNode, PayloadCode: payloadCode},
	})
}
