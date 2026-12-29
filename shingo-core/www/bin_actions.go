package www

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/engine"
)

// binActionFunc is the handler signature for individual bin actions.
type binActionFunc func(b *domain.Bin, params json.RawMessage) error

func (h *Handlers) executeBinAction(b *domain.Bin, action string, params json.RawMessage) error {
	actions := map[string]binActionFunc{
		"activate":           h.binActivate,
		"flag":               h.binFlag,
		"maintenance":        h.binMaintenance,
		"retire":             h.binRetire,
		"release":            h.binRelease,
		"stage":              h.binStage,
		"lock":               h.binLock,
		"unlock":             h.binUnlock,
		"load_payload":       h.binLoadPayload,
		"clear":              h.binClear,
		"confirm_manifest":   h.binConfirmManifest,
		"unconfirm_manifest": h.binUnconfirmManifest,
		"move":               h.binMove,
		"record_count":       h.binRecordCount,
		"add_note":           h.binAddNote,
		"update":             h.binUpdate,
	}
	fn, ok := actions[action]
	if !ok {
		return fmt.Errorf("unknown action: %s", action)
	}
	return fn(b, params)
}

// --- Bin action handlers (bound method values used by executeBinAction) ---

func (h *Handlers) binActivate(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().ChangeStatus(b.ID, domain.BinStatusAvailable); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusAvailable), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

func (h *Handlers) binFlag(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().ChangeStatus(b.ID, domain.BinStatusFlagged); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusFlagged), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

func (h *Handlers) binMaintenance(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().ChangeStatus(b.ID, domain.BinStatusMaintenance); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusMaintenance), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

// binRetire is the retire verb of the action table; the line its page shows
// is retireBin's (binActionAnswered).
func (h *Handlers) binRetire(b *domain.Bin, _ json.RawMessage) error {
	_, err := h.retireBin(b)
	return err
}

// retireBin retires b and returns the line the bins page shows beside the
// done retire: where the bin stood when a station claims that node, as the
// retire read it in its own transaction (BinService.Retire), and to take it
// off the floor; "" otherwise. Core then reads the node empty, so the next
// delivery can be sent there with the carrier still standing in its way.
// PIN: TestBinAction_Retire_AtANodeAStationClaimsSaysToRemoveTheBin
func (h *Handlers) retireBin(b *domain.Bin) (string, error) {
	// Retire sets status='retired' and node_id=NULL together
	// (BinService.Retire), so the carrier frees its slot in the node-tile and
	// capacity readers at once.
	node, err := h.engine.BinService().Retire(b.ID)
	if err != nil {
		return "", err
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusRetired), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	if node == "" {
		return "", nil
	}
	return "Bin is at " + node + ". Remove it from the floor before the next delivery.", nil
}

// binActionAnswered runs one verb as executeBinAction does and returns the
// line the bins page shows beside the done verb: a retire's (retireBin), ""
// for every other verb.
func (h *Handlers) binActionAnswered(b *domain.Bin, action string, params json.RawMessage) (string, error) {
	if action == "retire" {
		return h.retireBin(b)
	}
	return "", h.executeBinAction(b, action, params)
}

// binRelease releases a STAGED bin. A bin in any other status is refused with
// an error and left as it is — the release's own guard decides, not the status
// this handler read — and the audit records the status the bin really had.
func (h *Handlers) binRelease(b *domain.Bin, _ json.RawMessage) error {
	released, err := h.engine.BinService().Release(b.ID)
	if err != nil {
		return err
	}
	if !released {
		return fmt.Errorf("bin %d is not staged", b.ID)
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusAvailable), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

func (h *Handlers) binStage(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().Stage(b.ID); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "status", b.Status.String(), string(domain.BinStatusStaged), protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

func (h *Handlers) binLock(b *domain.Bin, params json.RawMessage) error {
	var p struct {
		Actor string `json:"actor"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	actor := h.resolveActor(p.Actor)
	if err := h.engine.BinService().Lock(b.ID, actor); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "locked", "", actor, actor)
	h.emitBinUpdate(b, engine.BinActionLocked, actor)
	return nil
}

func (h *Handlers) binUnlock(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().Unlock(b.ID); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "unlocked", b.LockedBy, "", protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionUnlocked, "")
	return nil
}

func (h *Handlers) binLoadPayload(b *domain.Bin, params json.RawMessage) error {
	// UOPOverride is *int so absent and 0 stay apart: absent = template
	// capacity; present = the operator's declared count. A count under 1,
	// typed or not, is refused (service.ErrLoadOfZero, ErrNoStandardPack),
	// answered 400 as every action's refusal.
	// Scar: www-load-explicit-zero
	var p struct {
		PayloadCode string `json:"payload_code"`
		UOPOverride *int   `json:"uop_override"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	// A person at this door declares what the carrier holds, and the load's
	// epoch bump says so on the wire, so the station binds an empty slot to it
	// (no OrderDelivered ever names this bin). The announcement rides the bump's
	// outbox row inside the load's transaction (service.bumpEpoch).
	// PIN: TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson
	if err := h.engine.BinService().LoadPayload(b.ID, p.PayloadCode, p.UOPOverride,
		protocol.DeclaredByPerson); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "loaded", "", p.PayloadCode, protocol.AuditActorUI)
	fresh, _ := h.engine.BinService().GetBin(b.ID)
	if fresh != nil {
		b = fresh
	}
	h.emitBinUpdate(b, engine.BinActionLoaded, p.PayloadCode)
	return nil
}

func (h *Handlers) binClear(b *domain.Bin, _ json.RawMessage) error {
	oldCode := b.PayloadCode
	// A person declaring this carrier empty: the epoch bump announces a count
	// of zero, not a release, because the carrier is still on the node. A bound
	// seat keeps its binding and zeroes the tile; an unbound one binds the
	// carrier through the repair path (DeclaredByPerson). Released is binMove's.
	// PIN: TestExecuteBinAction_Clear_AnnouncesOnceAsAPerson
	_, err := h.engine.BinService().Manifest().ClearForReuse(b.ID, nil, protocol.DeclaredByPerson)
	if err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "cleared", oldCode, "", protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionCleared, "")
	return nil
}

func (h *Handlers) binConfirmManifest(b *domain.Bin, _ json.RawMessage) error {
	if b.Manifest == nil {
		return fmt.Errorf("bin has no manifest to confirm")
	}
	if err := h.engine.BinService().Manifest().Confirm(b.ID, ""); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "confirmed", "unconfirmed", "confirmed", protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionLoaded, "")
	return nil
}

func (h *Handlers) binUnconfirmManifest(b *domain.Bin, _ json.RawMessage) error {
	if err := h.engine.BinService().Manifest().Unconfirm(b.ID); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "unconfirmed", "confirmed", "unconfirmed", protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionLoaded, "")
	return nil
}

func (h *Handlers) binMove(b *domain.Bin, params json.RawMessage) error {
	var p struct {
		NodeID int64 `json:"node_id"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	res, err := h.engine.BinService().MoveByHand(b, p.NodeID)
	if err != nil {
		return err
	}
	// Re-arm the log, as apiClearTransitAnomaly does: a bin moved off _TRANSIT
	// or a deck has its anomaly cleared in the move's transaction
	// (bins.MoveByHandAnnounced), and the engine's silencer holds the note it
	// last printed. Unconditional: forgetting a fresh note only lets the next
	// genuine stranding announce itself.
	h.engine.Recovery().ForgetStrandedNote(b.ID)
	h.engine.AuditService().Append("bin", b.ID, "moved", b.NodeName, res.DestNode.Name, protocol.AuditActorUI)
	h.engine.EventBus().Emit(engine.Event{Type: engine.EventBinUpdated, Payload: engine.BinUpdatedEvent{
		BinID:       b.ID,
		NodeID:      p.NodeID,
		Action:      engine.BinActionMoved,
		PayloadCode: b.PayloadCode,
		FromNodeID:  derefInt64(b.NodeID),
		ToNodeID:    p.NodeID,
		// RobotID and OrderID stay blank: an operator dragging a bin on the
		// board is neither a robot nor an order. The CMS row it produces
		// carries an empty Resource, which is the accurate answer.
	}})

	// Both nodes hear of the move from rows MoveByHand wrote in its own
	// transaction: the old node the Released (BinService.releasedFrom), so its
	// seat stops counting down a bin that left unless it has rebound the
	// carrier since; the new node the landing (service.announceLanding),
	// addressed to the station claiming it.
	return nil
}

// binMoveWarning is what the bins page shows after a move when the node the
// bin now stands at runs no part its type may carry
// (BinService.CarrierTypeWarning): "" otherwise. The move has happened and
// stays: a warning, never a refusal. A check that cannot read says nothing.
func (h *Handlers) binMoveWarning(b *domain.Bin) string {
	warn, err := h.engine.BinService().CarrierTypeWarning(b)
	if err != nil {
		log.Printf("bin_move: carrier check for bin %d at %s: %v", b.ID, b.NodeName, err)
		return ""
	}
	return warn
}

func (h *Handlers) binRecordCount(b *domain.Bin, params json.RawMessage) error {
	var p struct {
		ActualUOP int    `json:"actual_uop"`
		Actor     string `json:"actor"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	actor := h.resolveActor(p.Actor)
	svc := h.engine.BinService()
	res, err := svc.RecordCount(b, p.ActualUOP, actor)
	if err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "counted", strconv.Itoa(res.Expected), strconv.Itoa(res.Actual), actor)
	if res.Discrepancy {
		svc.AddNote(b.ID, "count",
			fmt.Sprintf("Cycle count discrepancy: expected %d, actual %d (%+d)", res.Expected, res.Actual, res.Actual-res.Expected),
			actor)
	}
	// Over-capacity counts are accepted but flagged: the note surfaces on the bin
	// tab and the service already wrote a distinct over-capacity audit row.
	if res.Warning != "" {
		svc.AddNote(b.ID, "count", res.Warning, actor)
	}
	h.emitBinUpdate(b, engine.BinActionCounted, "")

	// The corrected count goes from inside RecordCount's transaction
	// (BinService.announceCount) to the stations the landing's rule addresses,
	// each fenced at its own cursor; a station that does not model the node
	// drops it. This door sends no copy of its own, so a count announces once.
	return nil
}

func (h *Handlers) binAddNote(b *domain.Bin, params json.RawMessage) error {
	var p struct {
		NoteType string `json:"note_type"`
		Message  string `json:"message"`
		Actor    string `json:"actor"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	actor := h.resolveActor(p.Actor)
	return h.engine.BinService().AddNote(b.ID, p.NoteType, p.Message, actor)
}

func (h *Handlers) binUpdate(b *domain.Bin, params json.RawMessage) error {
	var p struct {
		Label       *string `json:"label"`
		Description *string `json:"description"`
		BinTypeID   *int64  `json:"bin_type_id"`
		// TotesOnCart: absent leaves the count standing, null is unknown, 0 is
		// tops & bottoms. A re-type blanks it whatever is sent (bins.Update).
		TotesOnCart optionalCount `json:"totes_on_cart"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return fmt.Errorf("invalid params: %w", err)
	}
	var totes *domain.TotesEdit
	if p.TotesOnCart.Set {
		if err := countAtLeast("totes_on_cart", p.TotesOnCart.Value, 0); err != nil {
			return err
		}
		totes = &domain.TotesEdit{To: p.TotesOnCart.Value}
	}
	if err := h.engine.BinService().Update(b, p.Label, p.Description, p.BinTypeID, totes); err != nil {
		return err
	}
	h.engine.AuditService().Append("bin", b.ID, "updated", "", "", protocol.AuditActorUI)
	h.emitBinUpdate(b, engine.BinActionStatusChanged, "")
	return nil
}

func (h *Handlers) emitBinUpdate(b *domain.Bin, action engine.BinAction, detail string) {
	h.engine.EventBus().Emit(engine.Event{Type: engine.EventBinUpdated, Payload: engine.BinUpdatedEvent{
		BinID:       b.ID,
		NodeID:      derefInt64(b.NodeID),
		Action:      action,
		PayloadCode: b.PayloadCode,
		Detail:      detail,
		Actor:       protocol.AuditActorUI,
	}})
}

func (h *Handlers) resolveActor(actor string) string {
	if actor != "" {
		return actor
	}
	return protocol.AuditActorUI
}
