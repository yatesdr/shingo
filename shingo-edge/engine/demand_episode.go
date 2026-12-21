package engine

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// demand_episode.go: the Edge half of the demand grain. A demand episode is a
// continuous period during which a place needs material: it opens on a falling
// edge, closes on a rising edge, and every order created to serve it is its
// child, so a run of orders reads as one demand and what it cost. The grain is
// the process, not the node (protocol.CellEpisodeKey): a press-index cell's
// swap or an A/B pair's pull is one demand, and anything created within one
// entry-point call belongs to that call's episode. The open episode
// (demand_origins_open, by episode_key) and the falling edge (the claim's
// below_reorder_since) are durable, written on transition only, so an Edge
// restart neither mints a duplicate nor loses a close.

// joinOpenCellEpisode attaches to a cell's open episode and mints none; it
// returns ("", false, nil) when nothing is open, which is an answer, not a
// failure. A follow-on order (the sequential backfill) joins this way: it is
// never the origin of a demand, so with nothing open it attaches nothing and
// Core classifies it.
// PIN: TestBackfillCellOrigin_JoinsAnOpenEpisodeAndNeverMintsOne
func (e *Engine) joinOpenCellEpisode(key, trigger string) (string, bool, error) {
	open, err := e.db.GetOpenDemandOrigin(key)
	if err != nil {
		if errors.Is(err, store.ErrOriginNotOpen) {
			return "", false, nil
		}
		return "", false, err
	}
	if open == nil {
		return "", false, nil
	}
	joined, jerr := e.db.JoinDemandOrigin(key)
	if jerr != nil {
		return open.OriginID, true, jerr
	}
	e.logFn("demand_episode: JOINED origin=%s key=%s trigger=%s rerequests=%d rev=%d — same demand, expressed again",
		joined.OriginID, key, trigger, joined.RerequestCount, joined.Revision)
	// Re-send the whole state at the new revision, so the count is current
	// on Core while the episode is open. Ignored: the row is on disk, so a
	// failed enqueue costs a stale rerequest_count until the next change, and
	// the close re-sends everything.
	_ = e.emitOriginState(joined, nil, "", "")
	return joined.OriginID, true, nil
}

// cellEpisodeOrigin is the origin a release of the cell's carrier carries
// (commitMaterial): its cell's open episode, joined, or nothing. An order with
// no origin is invisible to every instrument keyed on the episode, and some of
// them report that blindness as a finding (a dig for an origin-less demand
// files a "nobody is coming" alarm).
func (e *Engine) cellEpisodeOrigin(node *processes.Node, claim *processes.NodeClaim) ordermgr.Origin {
	if node == nil || claim == nil {
		return ordermgr.Origin{}
	}
	name := e.processName(node.ProcessID)
	if name == "" {
		return ordermgr.Origin{}
	}
	// The key's role comes off the claim (protocol.CellEpisodeKey), so a
	// produce cell's release joins the episode its produce request opened.
	// PIN: TestBackfillCellOrigin_JoinsTheProduceCellsEpisode
	key := protocol.CellEpisodeKey(name, string(claim.PayloadCode), claim.Role)
	originID, _, err := e.joinOpenCellEpisode(key, protocol.EpisodeTriggerAutoreorder)
	if err != nil {
		// Attribution never blocks transport. Log and create unattributed, which
		// is exactly what happens today.
		e.logFn("demand_episode: join %s episode for backfill at node=%s: %v", claim.Role, node.Name, err)
		return ordermgr.Origin{}
	}
	if originID == "" {
		// A miss with the right key means this cell has no open episode while
		// the plant is creating an order to go on serving it: the episode
		// closed on its level recovering before the circle's return leg, or a
		// recovered demand is finishing its swap. Which cannot be told here, so
		// it is recorded, not repaired.
		e.logFn("WARN: demand_episode: BACKFILL WITH NO OPEN EPISODE — node=%s process=%s payload=%s "+
			"role=%s. The key is correct, so this is not a spelling miss: the cell has no open "+
			"episode while the plant is creating an order to go on serving it. Either the episode "+
			"closed on its level recovering before the circle finished turning (§R.87: closure is "+
			"the circle closed, and early closure is a defect), or the demand genuinely ended and "+
			"this backfill completes a swap nobody is waiting on. The order is created unattributed "+
			"either way — attribution never blocks transport.",
			node.Name, name, claim.PayloadCode, claim.Role)
		return ordermgr.Origin{}
	}
	return ordermgr.Attached(originID)
}

// openCellEpisode opens or joins the demand episode for a cell, and returns the
// origin id to stamp on every order this call creates and whether an existing
// episode was joined. Joining is the common case for an operator push: it
// increments rerequest_count and re-sends origin.opened (an upsert on Core),
// so the count is visible while the episode is open. expectedOrders is stamped
// once, at open, and a join leaves it alone. The episode's role is the
// claim's, not the caller's.
// PIN: TestOpenCellEpisode_SecondFireJoinsRatherThanMints
func (e *Engine) openCellEpisode(
	processID int64,
	claim *processes.NodeClaim,
	trigger string,
	expectedOrders int,
	openedTotal int,
	discretionary bool,
) (string, bool, error) {
	if claim == nil {
		return "", false, nil
	}
	name := e.processName(processID)
	if name == "" {
		// No episode rather than a nameless one. The callers already handle an
		// empty origin id by attaching nothing and letting Core classify.
		return "", false, nil
	}
	key := protocol.CellEpisodeKey(name, string(claim.PayloadCode), claim.Role)

	originID, joined, err := e.joinOpenCellEpisode(key, trigger)
	if err != nil {
		return "", false, err
	}
	if joined {
		return originID, true, nil
	}

	expected := expectedOrders
	row := &store.OpenOrigin{
		EpisodeKey: key,
		OriginID:   uuid.NewString(),
		Kind:       protocol.EpisodeKindCell,
		Direction:  claim.Role,
		// TriggerKind, not Trigger: SQLite reserves TRIGGER as a keyword.
		TriggerKind:  trigger,
		TriggerRef:   claimTriggerRef(claim),
		ProcessID:    name,
		CoreNodeName: claim.CoreNodeName,
		PayloadCode:  string(claim.PayloadCode),
		OpenedTotal:  openedTotal,
		// The level the decision used (DemandLevel), so the row cannot
		// disagree with the call.
		ReorderPoint:   claim.DemandLevel(),
		ExpectedOrders: &expected,
		Discretionary:  discretionary,
		OpenedAt:       time.Now().UTC(),
	}
	if err := e.db.OpenDemandOrigin(row); err != nil {
		return "", false, err
	}
	// kind first, read off the row, so a log reading groups cell episodes as
	// well as changeovers and thresholds.
	e.logFn("demand_episode: OPENED kind=%s origin=%s key=%s trigger=%s expected_orders=%d opened_total=%d discretionary=%v",
		row.Kind, row.OriginID, key, trigger, expected, openedTotal, discretionary)
	// Ignored deliberately — see emitOriginState. A lost OPEN self-heals: the
	// row is durable and the close carries the whole episode.
	_ = e.emitOriginState(row, nil, "", "")
	return row.OriginID, false, nil
}

// processName resolves an Edge process row id to the process name, which keys
// the demand grain everywhere (the episode key, demand_origins.process_id, as
// process_styles.process_id and PlantClaimsReport.ProcessID do). It runs when
// an episode opens or closes, never per tick. An empty return is a refusal,
// and the callers treat it as one: a key with an empty process names no place
// and would collide under Core's partial unique index (protocol.ParseEpisodeKey
// rejects the shape too).
func (e *Engine) processName(processID int64) string {
	proc, err := processes.Get(e.db.DB, processID)
	if err != nil || proc == nil {
		e.logFn("demand_episode: cannot resolve process %d to a name (%v) — no episode will be "+
			"minted or closed for it. A key with no process names no place.", processID, err)
		return ""
	}
	if proc.Name == "" {
		e.logFn("demand_episode: process %d has an empty name — no episode will be minted or "+
			"closed for it.", processID)
		return ""
	}
	return proc.Name
}

// closeCellEpisode ends the episode for a place, if one is open.
//
// role, not direction: the close must build the SAME key the open built, and the
// surest way to guarantee that is for both to be keyed on the claim's own field
// rather than on a word each site chooses. A close that names a different
// spelling than its open does not error — it finds nothing, leaves the episode
// open, and the sweep tidies it up later under a reason nobody asked for.
func (e *Engine) closeCellEpisode(processID int64, payload string, role protocol.ClaimRole, reason, closedBy string) {
	name := e.processName(processID)
	if name == "" {
		// Nothing to close by key. The row is still on disk and the reconciling
		// sweep reads ROWS rather than reconstructing keys, so it closes this
		// one on its own pass — which is the sweep's whole purpose.
		return
	}
	e.closeEpisode(protocol.CellEpisodeKey(name, payload, role), reason, closedBy)
}

// closeEpisode is the one close path for every kind the Edge owns. It enqueues
// first, then deletes: the reverse can lose a close, this can at worst re-send
// one, a no-op under Core's revision guard; the outbox delivers it
// (demand.origin never dead-letters). Closing something already closed is a
// no-op, since several sites evaluate the falling edge. Most callers ignore its
// error, because the reconciling sweep closes a row still on disk again;
// closeProcessEpisodes cannot, as the process is about to go, so it refuses the
// delete and leaves the episode open for a retry.
// PIN: TestCloseCellEpisode_IsIdempotent, TestCloseEpisode_KeepsRowWhenEnqueueFails, TestDeleteProcess_RefusesWhenTheCloseCannotBeEnqueued
func (e *Engine) closeEpisode(key, reason, closedBy string) error {
	closed, err := e.db.CloseDemandOrigin(key)
	if errors.Is(err, store.ErrOriginNotOpen) {
		return nil
	}
	if err != nil {
		e.logFn("demand_episode: close %s: %v", key, err)
		return fmt.Errorf("close episode %s: %w", key, err)
	}
	closedAt := time.Now().UTC()
	e.logFn("demand_episode: CLOSED origin=%s key=%s reason=%s duration=%s rerequests=%d rev=%d",
		closed.OriginID, key, reason, closedAt.Sub(closed.OpenedAt).Round(time.Second),
		closed.RerequestCount, closed.Revision)

	if err := e.emitOriginState(closed, &closedAt, reason, closedBy); err != nil {
		// Keep the row: the close never reached the outbox, and the sweep
		// reads this table, so the reconciler closes it again at a higher
		// revision.
		e.logFn("demand_episode: close %s kept open — state not enqueued: %v", key, err)
		return fmt.Errorf("enqueue close for episode %s: %w", key, err)
	}
	if err := e.db.DeleteDemandOrigin(key); err != nil {
		// The state IS enqueued, so Core converges regardless. A row left
		// behind reads as still-open until the reconciler sweeps it and sends
		// the close again — harmless under the revision guard.
		e.logFn("demand_episode: delete closed episode %s: %v", key, err)
		return fmt.Errorf("delete closed episode %s: %w", key, err)
	}
	return nil
}

// evaluateCellLevel is the falling/rising edge for one claim. It records the
// falling edge and reports whether the episode should now close; opening is
// the caller's, which knows how many orders its plan will create. Call it on
// state changes as well as ticks: a node that stops consuming produces no
// ticks, so its episode would never close (the release flip's level sweep,
// commitFlip, is one such call).
func (e *Engine) evaluateCellLevel(claim *processes.NodeClaim, remainingUOP int) (below bool, shouldClose bool) {
	// The level comes off the claim (DemandLevel): on a consume claim the
	// reorder point, whose zero is the opt-out, and 0 for a nil claim.
	level := claim.DemandLevel()
	if level <= 0 {
		return false, false
	}
	margin := e.cfg.HysteresisMargin(level)

	switch {
	case remainingUOP <= level:
		// Falling edge. Stamp it once; a claim already below stays below, and
		// re-stamping would make every episode look as if it had just started.
		if claim.BelowReorderSince == nil {
			now := time.Now().UTC()
			if err := e.db.SetClaimBelowReorderSince(claim.ID, &now); err != nil {
				e.logFn("demand_episode: stamp falling edge claim=%d: %v", claim.ID, err)
			}
			claim.BelowReorderSince = &now
		}
		return true, false

	case remainingUOP > level+margin:
		// Rising edge, and only ABOVE THE MARGIN. Closing at exactly the
		// reorder point would mint a fresh episode every time a tick nudged the
		// count across it — thousands of 20-second noise episodes, worst at a
		// low-mix plant where each one matters most.
		if claim.BelowReorderSince != nil {
			if err := e.db.SetClaimBelowReorderSince(claim.ID, nil); err != nil {
				e.logFn("demand_episode: clear falling edge claim=%d: %v", claim.ID, err)
			}
			claim.BelowReorderSince = nil
			e.debugFn("demand_episode: claim=%d node=%s recovered to %d (> level %d + margin %d)",
				claim.ID, claim.CoreNodeName, remainingUOP, level, margin)
			return false, true
		}
		return false, false

	default:
		// Inside the hysteresis band: above the level but not yet clear of the
		// margin. Neither edge — deliberately, that is what the band is.
		return claim.BelowReorderSince != nil, false
	}
}

// evaluateProduceLevel is evaluateCellLevel's mirror for the evacuate
// direction: a produce node fills toward its level, so the state that needs
// attention is a high reading, and recovery is the count dropping after the
// full bin leaves. The level is DemandLevel: the claim's reorder point when it
// asks early, else capacity. A bin holding another part's parts
// (holdsOtherParts) breaches it whatever it counts, and is never relieved. It
// shares below_reorder_since with the consume side: a claim has one role, so
// the column means "since this claim's level was breached".
// PIN: TestProduceEarlyAsk_BreachesAtTheReorderPointNotAtCapacity, TestLevelSweep_AProductionPositionHoldingAnotherPartsParts
func (e *Engine) evaluateProduceLevel(claim *processes.NodeClaim, remainingUOP int, holdsOtherParts bool) (breached bool, shouldClose bool) {
	// Nil-safe through DemandLevel, exactly as evaluateCellLevel is: a nil
	// claim answers 0 and leaves through the no-level door.
	level := claim.DemandLevel()
	if level <= 0 {
		return false, false
	}
	margin := e.cfg.HysteresisMargin(level)

	switch {
	case holdsOtherParts || remainingUOP >= level:
		if claim.BelowReorderSince == nil {
			now := time.Now().UTC()
			if err := e.db.SetClaimBelowReorderSince(claim.ID, &now); err != nil {
				e.logFn("demand_episode: stamp produce edge claim=%d: %v", claim.ID, err)
			}
			claim.BelowReorderSince = &now
		}
		return true, false

	case remainingUOP < level-margin:
		if claim.BelowReorderSince != nil {
			if err := e.db.SetClaimBelowReorderSince(claim.ID, nil); err != nil {
				e.logFn("demand_episode: clear produce edge claim=%d: %v", claim.ID, err)
			}
			claim.BelowReorderSince = nil
			e.debugFn("demand_episode: claim=%d node=%s relieved to %d (< level %d - margin %d)",
				claim.ID, claim.CoreNodeName, remainingUOP, level, margin)
			return false, true
		}
		return false, false

	default:
		// Inside the band: below the level but not yet clear of the margin. The
		// margin is taken from the level that was breached, not from capacity —
		// a band measured off capacity under an earlier level would sit ABOVE
		// the number the episode opened at and could never close.
		return claim.BelowReorderSince != nil, false
	}
}

// claimTriggerRef names the claim behind a mint. Forensic, not identity: the
// identity is the episode key, which is per process.
func claimTriggerRef(claim *processes.NodeClaim) string {
	if claim == nil {
		return ""
	}
	return "claim:" + strconv.FormatInt(claim.ID, 10)
}

// emitOriginState puts the whole episode row on the durable outbox, so a
// zero-order episode (a cell that asked and got nothing) still reaches Core.
// It is state, not an event: Core upserts on origin_id under the revision, so
// a duplicate is a no-op, a reordered pair resolves by comparison, and the last
// message suffices alone. It is the one emitter, so the shape cannot drift.
// Recording an episode never fails the material request it describes, but the
// error is returned: close keeps its row on a failed enqueue, and a
// changeover's open checks it because Core acts on that open while the
// changeover runs (openChangeoverEpisode); a cell's open and join ignore it.
func (e *Engine) emitOriginState(o *store.OpenOrigin, closedAt *time.Time, closeReason, closedBy string) error {
	if o == nil {
		return nil
	}
	msg := protocol.DemandOriginState{
		OriginID: o.OriginID, Revision: o.Revision, EpisodeKey: o.EpisodeKey,
		Kind: o.Kind, Direction: o.Direction, Trigger: o.TriggerKind,
		TriggerRef: o.TriggerRef, ProcessID: o.ProcessID,
		CoreNodeName: o.CoreNodeName, PayloadCode: o.PayloadCode,
		// Threshold is not set: it is Core's (a threshold or kanban
		// episode's level), and this is a cell episode, whose level is the
		// Edge's reorder point and stays on the Edge (Core shows a cell
		// episode's threshold as not applicable).
		OpenedAt: o.OpenedAt, OpenedTotal: o.OpenedTotal,
		ExpectedOrders: o.ExpectedOrders, ExpectedUnknownReason: o.ExpectedUnknownReason,
		RerequestCount: o.RerequestCount, Discretionary: o.Discretionary,
		ClosedAt: closedAt, CloseReason: closeReason, ClosedBy: closedBy,
	}
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectDemandOrigin,
		protocol.Address{Role: protocol.RoleEdge, Station: e.cfg.StationID()},
		protocol.Address{Role: protocol.RoleCore},
		&msg,
	)
	if err != nil {
		log.Printf("demand_episode: build envelope origin=%s: %v", o.OriginID, err)
		return fmt.Errorf("build envelope origin=%s: %w", o.OriginID, err)
	}
	data, err := env.Encode()
	if err != nil {
		log.Printf("demand_episode: encode origin=%s: %v", o.OriginID, err)
		return fmt.Errorf("encode origin=%s: %w", o.OriginID, err)
	}
	if _, err := e.db.EnqueueOutbox(data, protocol.SubjectDemandOrigin); err != nil {
		log.Printf("demand_episode: enqueue origin=%s: %v", o.OriginID, err)
		return fmt.Errorf("enqueue origin=%s: %w", o.OriginID, err)
	}
	return nil
}

// openChangeoverEpisode mints the episode for a changeover, keyed on
// ProcessChangeoverID: one changeover row is one episode (a cancel-and-redirect
// inserts a new row, so a new episode). It is an event trigger, so there is no
// hysteresis and no falling edge. It shares the table with the cell kinds;
// process_changeovers.origin_id points back to it. The row and its messages
// carry the entering style's first produce claim's payload and node (toClaims),
// which tells Core the style the process is changing to. A failed open is
// kept at revision 0 for the sweep to send (resendUnsentOpen).
// PIN: TestKanbanPin_ChangeoverEpisodeNamesTheTargetsFirstProduceClaim, TestKanbanPin_AFailedChangeoverOpenReachesTheOutboxOnceItClears
func (e *Engine) openChangeoverEpisode(co *processes.Changeover, expectedOrders int, toClaims []processes.NodeClaim) string {
	if co == nil {
		return ""
	}
	key := protocol.ChangeoverEpisodeKey(e.cfg.StationID(), co.ID)
	if open, err := e.db.GetOpenDemandOrigin(key); err == nil && open != nil {
		return open.OriginID // already minted — a changeover arms once
	}

	expected := expectedOrders
	target := firstProduceClaim(toClaims)
	row := &store.OpenOrigin{
		EpisodeKey: key,
		OriginID:   uuid.NewString(),
		Kind:       protocol.EpisodeKindChangeover,
		// TriggerRef is the changeover row, which is also the identity here —
		// unlike the cell kind, where the claim is forensic and the process is
		// the identity.
		TriggerRef: "changeover:" + strconv.FormatInt(co.ID, 10),
		// The NAME, like every other kind. A changeover episode is not keyed on
		// the process — ChangeoverEpisodeKey uses the changeover row id — but the
		// column is the same column and must hold the same kind of value, or a
		// query grouping episodes by process silently drops the changeovers.
		ProcessID:      e.processName(co.ProcessID),
		ExpectedOrders: &expected,
		OpenedAt:       time.Now().UTC(),
	}
	if target != nil {
		row.CoreNodeName, row.PayloadCode = target.CoreNodeName, string(target.PayloadCode)
	}
	if err := e.db.OpenDemandOrigin(row); err != nil {
		e.logFn("demand_episode: open changeover episode co=%d: %v", co.ID, err)
		return ""
	}
	if err := e.db.SetChangeoverOriginID(co.ID, row.OriginID); err != nil {
		// The back-pointer is a convenience for reading a changeover row; the
		// episode itself is already durable, so this logs and does not fail.
		e.logFn("demand_episode: stamp changeover back-pointer co=%d: %v", co.ID, err)
	}
	// kind off the row, not the word "changeover" typed into the format. Both
	// OPENED lines now read the same field, so grouping by kind is answering a
	// question about the data instead of about which branch wrote the line.
	e.logFn("demand_episode: OPENED kind=%s origin=%s key=%s process=%d expected_orders=%d",
		row.Kind, row.OriginID, key, co.ProcessID, expected)
	if err := e.emitOriginState(row, nil, "", ""); err != nil {
		e.logFn("demand_episode: open %s not enqueued, kept for the sweep: %v", key, err)
		if merr := e.db.MarkDemandOriginUnsent(key); merr != nil {
			e.logFn("demand_episode: mark %s unsent: %v — Core hears of it at the close", key, merr)
		}
	}
	return row.OriginID
}

// firstProduceClaim is the first produce claim of a style's claims, in their
// stored order (sequence, node), nil when it has none.
func firstProduceClaim(claims []processes.NodeClaim) *processes.NodeClaim {
	for i := range claims {
		if claims[i].Role == protocol.ClaimRoleProduce {
			return &claims[i]
		}
	}
	return nil
}

// resendUnsentOpen is the sweep's half of a changeover open the outbox refused:
// one send of the row as revision 1, the revision the refused one carried. Marked
// sent first, so a close racing this pass bumps past it and wins at Core; a close
// that got there first leaves no row at revision 0 and nothing is sent. A refused
// send goes back to revision 0 for the next pass. A row that has been sent is
// never sent again from here.
func (e *Engine) resendUnsentOpen(ep *store.OpenOrigin) {
	marked, err := e.db.MarkDemandOriginSent(ep.EpisodeKey)
	if err != nil {
		e.logFn("demand_reconciler: mark %s sent: %v", ep.EpisodeKey, err)
		return
	}
	if !marked {
		return
	}
	sent := *ep
	sent.Revision = 1
	if err := e.emitOriginState(&sent, nil, "", ""); err != nil {
		e.logFn("demand_reconciler: open %s still not enqueued: %v", ep.EpisodeKey, err)
		if merr := e.db.MarkDemandOriginUnsent(ep.EpisodeKey); merr != nil {
			e.logFn("demand_reconciler: mark %s unsent: %v — Core hears of it at the close", ep.EpisodeKey, merr)
		}
		return
	}
	e.logFn("demand_reconciler: open %s (origin=%s) reached the outbox", ep.EpisodeKey, ep.OriginID)
}

// closeChangeoverEpisode ends a changeover's episode.
//
// reason distinguishes the two endings the design names: changeover_complete
// and cancelled. They are not the same outcome and a surface that merged them
// would hide every abandoned changeover behind a wall of successful ones.
//
// The changeover row keeps its origin_id as a durable back-pointer even after
// the episode closes — it is the link from a changeover to its demand, and
// clearing it would throw that away to save nothing.
func (e *Engine) closeChangeoverEpisode(changeoverID int64, reason, closedBy string) {
	e.closeEpisode(protocol.ChangeoverEpisodeKey(e.cfg.StationID(), changeoverID), reason, closedBy)
}

// liftingLegOrigin is the origin a follow-on carries: the lifting leg's own,
// attached, never a join of the cell's open episode. The follow-on is part of
// the demand that leg serves, and its plan already counted it (FollowOns), so a
// join would count it a second time as the demand asked again. A leg that
// belongs to no demand passes that on. A leg with no origin passes none, and
// says so: Core classifies the follow-on as it classified the leg.
func (e *Engine) liftingLegOrigin(leg *domain.Order) ordermgr.Origin {
	switch {
	case leg.OriginID != "":
		return ordermgr.Attached(leg.OriginID)
	case leg.OriginClass == protocol.OriginClassNoDemand:
		return ordermgr.NoDemand()
	}
	e.logFn("demand_episode: order %d carries no origin, so its follow-on carries none", leg.ID)
	return ordermgr.Origin{}
}
