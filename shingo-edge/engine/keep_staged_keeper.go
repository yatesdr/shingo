package engine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingoedge/corecopy"
	"shingoedge/corelink"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// keep_staged_keeper.go: the Edge's half of keep-staged. The Edge keeps the
// switches: a person's stop, the line's switch, idle, the changeover. While
// they allow, it asks Core to keep the spot (protocol.AskSpareKeep), and Core
// decides on its own rows what the spot needs: nothing, one bin brought, or the
// bin standing there taken home. It asks at the level sweep, idle lines
// included, and at once when a bin is lifted at the spot, an order of the line
// ends, a person restarts keep-staged, or Core answers a changeover's act. Core
// makes nothing twice for an ask repeated.

// keepSpot asks Core to keep the spare on the claim's spot, unless the bins
// copy shows it there and no order of the line waits (lineWaits).
func (e *Engine) keepSpot(node *processes.Node, claim *processes.NodeClaim) {
	if node == nil || spotNode(claim) == "" {
		return
	}
	right, wrong := e.spareShown(claim)
	e.keepSpotShowing(node, claim, right, wrong)
}

// spareShown is what the bins copy shows on the claim's spot: its spare, or
// the name of a bin that is not. Neither for a bare spot, or one the copy
// cannot answer for.
func (e *Engine) spareShown(claim *processes.NodeClaim) (right bool, wrong string) {
	row, err := e.binsRowAt(spotNode(claim))
	switch {
	case err != nil || !row.Occupied:
		return false, ""
	case spareIsRight(claim, row, e.PayloadBinTypes()):
		return true, ""
	case row.BinLabel != "":
		return false, row.BinLabel
	}
	return false, strconv.FormatInt(row.BinID, 10)
}

// keepSpotShowing is keepSpot for a spot showing its spare (right) or a bin
// that is not (wrong, its name).
//
// A person's stop asks nothing. Every other hold stops only the refill, so it
// asks only for a wrong bin, to be taken home (Fill false). A line with no
// inbound source has nowhere to be refilled from, so nothing is asked and the
// tile says so. What Core did not do, it says in one sentence, and that is the
// tile's; until it answers the tile keeps the word it has, before this run's
// first ack as while Core is silent after one (askSpare).
// PIN: TestKeepSpot_WhatEachSwitchAsks, TestKeepSpot_CoresSentenceIsTheTiles, TestKeepSpot_ACoreThatDoesNotAnswerIt, TestABlankSource_HoldsEveryOrderTheLineMakes
// PIN: TestKeepSpot_ARestartReadsAsASilentCore
func (e *Engine) keepSpotShowing(node *processes.Node, claim *processes.NodeClaim, right bool, wrong string) {
	spot, line := spotNode(claim), claim.CoreNodeName
	if why := e.changeoverHoldsSpot(node); why != "" {
		e.setKeepStagedNote(line, domain.KeepStagedWord{Note: why})
		return
	}
	st, lineOff, err := processes.KeepStagedState(e.db.DB, node.ID)
	if err != nil {
		e.logFn("keep-staged: node %s: read its keeper row: %v — the next pass asks", node.Name, err)
		return
	}
	held := domain.KeepStagedHeld(st, lineOff, e.reconcilerClock().Now())
	word := domain.KeepStagedWord{Note: held.Sentence, Hold: held.Hold, By: st.By}
	switch {
	case held.Hold == domain.HoldPerson:
		if wrong != "" {
			word.Note = fmt.Sprintf("Bin %s blocks %s. Move it, or restart.", wrong, spot)
		}
	case errors.Is(e.link.Takes(protocol.AskSpareKeep), corelink.ErrCoreOlder):
		word = domain.KeepStagedWord{Note: corelink.ErrCoreOlder.Error() + "."}
	case right && !e.lineWaits(node), held.Holds() && wrong == "":
	case claim.InboundSource == "" && !held.Holds():
		word = domain.KeepStagedWord{Note: "No inbound source is set for this line."}
	default:
		origin := e.lineOrigin(node, claim)
		e.askSpare(node, protocol.SpareKeepRequest{Spot: spot, Line: line, PayloadCode: claim.PayloadCode, Empty: carriesEmpty(claim),
			Fill: !held.Holds(), Source: claim.InboundSource, OriginID: origin.ID, OriginClass: origin.Class},
			func(did protocol.SpareKeepResponse) {
				if did.Say != "" {
					word = domain.KeepStagedWord{Note: did.Say}
				}
				e.setKeepStagedNote(line, word)
			})
		return
	}
	e.setKeepStagedNote(line, word)
}

// changeoverHoldsSpot is why an open changeover holds the asks for the spot
// node's line keeps or kept, "" for none: it is being cancelled, or the line's
// own orders are not planned yet, and what the spot needs turns on them.
// PIN: TestKeepSpot_AChangingPositionWaitingOnCoreAsksNothing
func (e *Engine) changeoverHoldsSpot(node *processes.Node) string {
	task, co := e.changingTask(node)
	switch {
	case task != nil && co.State == domain.ChangeoverCancelling:
		return "The changeover is being cancelled."
	case task != nil && task.State == domain.NodeTaskWaiting:
		return "The changeover is waiting for Core to clear the robots in process."
	}
	return ""
}

// lineWaits reports whether an order of the line is queued at Core. The bins copy
// shows neither a quality hold nor a lock, so what it shows as the spare may be
// the very bin the line's swap waits on, which only Core can say.
func (e *Engine) lineWaits(node *processes.Node) bool {
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		e.logFn("keep-staged: node %s: read whether the line waits: %v — the next pass reads it again", node.Name, err)
		return false
	}
	return slices.ContainsFunc(rows, func(o domain.Order) bool { return protocol.IsWaiting(o.Status) })
}

// lineOrigin is the demand a refill serves: the episode of a live leg of the
// line, when there is one, else none.
func (e *Engine) lineOrigin(node *processes.Node, c *processes.NodeClaim) ordermgr.Origin {
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		e.logFn("keep-staged: node %s: read the line's orders: %v — the bin is asked for with no demand named", node.Name, err)
	}
	for i := range rows {
		if o := &rows[i]; o.OriginID != "" && !isSpotRefill(o, c) && !isSpotReturn(o, c) {
			return ordermgr.Attached(o.OriginID)
		}
	}
	return ordermgr.NoDemand()
}

// askSpare sends one spare.keep for node's line and gives done Core's answer when
// it comes. An ask Core does not answer is asked again by the next pass, and none
// is sent while Core is away, or has yet to answer a person's CANCEL of an order
// of the line's that is keep-staged's (keeperOf). That stop is written when Core
// ends the order (orders.Manager.endHold), and an ask sent before then reaches
// Core behind the CANCEL and has the bin moved again.
// PIN: TestKeepSpot_ACoreThatIsAwayIsNotAsked, TestKeepSpot_APersonsCancelWaitingOnCoreAsksNothing
func (e *Engine) askSpare(node *processes.Node, req protocol.SpareKeepRequest, done func(protocol.SpareKeepResponse)) {
	if !e.link.HeardWithin(corecopy.ActableAckWithin) {
		return
	}
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		e.logFn("keep-staged: spot %s: read whether a person's cancel is out: %v — the next pass asks", req.Spot, err)
		return
	}
	for i := range rows {
		if rows[i].PersonCancels() && e.keeperOf(&rows[i]) == domain.KeeperKeepStaged {
			return
		}
	}
	answered := func(a *protocol.EdgeAnswer) {
		did, err := askInto[protocol.SpareKeepResponse](a)
		if err != nil {
			e.logFn("keep-staged: spot %s: Core did not decide it: %v — the next pass asks again", req.Spot, err)
			return
		}
		if len(did.Made) > 0 {
			e.logFn("keep-staged: %s's spot %s: Core made %v", req.Line, req.Spot, did.Made)
		}
		done(*did)
	}
	a, err := e.AskLate(protocol.AskSpareKeep, req, 0, answered)
	switch {
	case err == nil:
		answered(a)
	case !errors.Is(err, ErrAskPending):
		e.logFn("keep-staged: spot %s: ask not sent: %v", req.Spot, err)
	}
}

// keepSpotsAt runs the keeper for each of nodes that is a kept spot, for the
// line that keeps it now, and asks Core to clear each one no line keeps any
// more (processes.LeaveSpot). A node that is neither is passed over.
func (e *Engine) keepSpotsAt(nodes ...string) {
	for _, spot := range nodes {
		node, claim, leftBy, err := e.spotKeeper(spot)
		switch {
		case err != nil:
			e.logFn("keep-staged: spot %s: read who keeps it: %v — the next pass asks", spot, err)
		case claim != nil:
			if leftBy != 0 {
				e.forgetLeftSpot(spot, 0)
			}
			e.keepSpot(node, claim)
		case leftBy != 0:
			e.clearLeftSpot(spot, leftBy)
		}
	}
}

// forgetLeftSpot is processes.ForgetLeftSpot, logged when it fails: the next
// pass asks for the spot once more and forgets it at the answer.
func (e *Engine) forgetLeftSpot(spot string, nodeID int64) {
	if err := processes.ForgetLeftSpot(e.db.DB, spot, nodeID); err != nil {
		e.logFn("keep-staged: %v", err)
	}
}

// clearLeftSpot asks Core to take home whatever stands on a spot no line keeps
// any more, for nodeID, the line that kept it. The spot is forgotten once Core
// has nothing to do or say there; until then each sweep asks again. A person's
// stop at the line, a CANCEL of the take-home included, leaves the bin and
// forgets the spot; nothing is asked while that CANCEL is on its way to Core.
// PIN: TestLeftSpot_AskedUntilCoreHasNothingToDo, TestLeftSpot_APersonsStopLeavesTheBin
// PIN: TestLeftSpot_APersonsCancelOfTheTakeHomeLeavesTheBin
func (e *Engine) clearLeftSpot(spot string, nodeID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		e.logFn("keep-staged: spot %s, kept by no line now: read the line that kept it: %v", spot, err)
		return
	}
	st, _, err := processes.KeepStagedState(e.db.DB, nodeID)
	if err != nil {
		e.logFn("keep-staged: spot %s, kept by no line now: read %s's keeper row: %v", spot, node.Name, err)
		return
	}
	if held := domain.KeepStagedHeld(st, nil, e.reconcilerClock().Now()); held.Hold == domain.HoldPerson {
		e.logFn("keep-staged: spot %s, kept by no line now, its bin stays: %s", spot, held.Sentence)
		e.forgetLeftSpot(spot, nodeID)
		return
	}
	if e.changeoverHoldsSpot(node) != "" || !e.CoreAnswers(protocol.AskSpareKeep) {
		return
	}
	origin := ordermgr.NoDemand()
	if co, err := e.db.GetActiveProcessChangeover(node.ProcessID); err == nil && co != nil {
		if co.State == domain.ChangeoverCancelling {
			return // the staying style may keep the spot again
		}
		origin = e.changeoverOrigin(co.ID) // so its CANCEL ends a take-home no robot has taken yet
	}
	e.askSpare(node, protocol.SpareKeepRequest{Spot: spot, Line: node.CoreNodeName, OriginID: origin.ID, OriginClass: origin.Class},
		func(did protocol.SpareKeepResponse) {
			switch {
			case did.Say != "":
				e.logFn("keep-staged: spot %s, kept by no line now (last by %s): %s", spot, node.Name, did.Say)
			case len(did.Made) == 0:
				e.forgetLeftSpot(spot, nodeID)
			}
		})
}

// RestartKeeper is a person restarting one keeper at a position from its tile
// (processes.RestartKeepers), without a REQUEST and without anything sent to
// the line. Auto-reorder asks at the sweep's next pass, if the position is at
// its reorder point; keep-staged asks at once, for the line that keeps the
// spot now.
// PIN: TestKeepStagedKeeper_CancelPausesAndRequestResumes, TestRestartKeeper_TheTileRestartsOneKeeper
func (e *Engine) RestartKeeper(nodeID int64, keeper domain.Keeper) error {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return fmt.Errorf("node %d: not found", nodeID)
	}
	claim := e.claimAtNode(node)
	switch keeper {
	case domain.KeeperAutoReorder:
	case domain.KeeperKeepStaged:
		if spotNode(claim) == "" {
			return fmt.Errorf("node %s does not keep a spare staged", node.Name)
		}
	default:
		return fmt.Errorf("no keeper %q", keeper)
	}
	if err := processes.RestartKeepers(e.db.DB, node.ID, e.reconcilerClock().Now(), keeper); err != nil {
		return err
	}
	e.logFn("%s: node %s: restarted from the board", keeper, node.Name)
	if keeper == domain.KeeperKeepStaged {
		e.keepSpotsAt(spotNode(claim))
	}
	return nil
}

// setKeepStagedNote records the word the board shows for a keep-staged line,
// a blank note to clear it, and nudges the boards when it changed (the keeper
// sets it on every sweep; only a change is news to a board).
func (e *Engine) setKeepStagedNote(line string, w domain.KeepStagedWord) {
	var prev any
	if w.Note == "" {
		w = domain.KeepStagedWord{}
		prev, _ = e.keepStagedNotes.LoadAndDelete(line)
	} else {
		prev, _ = e.keepStagedNotes.Swap(line, w)
	}
	if was, _ := prev.(domain.KeepStagedWord); was != w {
		e.nudgeBoards()
	}
}

// KeepStagedNote is the board's word for a keep-staged line (the station
// view's keep_staged_note and chip), blank when there is nothing to say.
func (e *Engine) KeepStagedNote(line string) domain.KeepStagedWord {
	if v, ok := e.keepStagedNotes.Load(line); ok {
		return v.(domain.KeepStagedWord)
	}
	return domain.KeepStagedWord{}
}

// keptFor is the claim a line's keep-staged spot is kept for: from a
// changeover's START to its cutover, the incoming style's claim on the line (nil
// when the incoming style does not claim it); the active claim otherwise.
// targetStyleID is the changeover's incoming style, 0 when none is armed;
// incoming reads that style's claim on the line. spotKeeper reads the same rule
// in one statement (processes.SpotKeeper).
func keptFor(active *processes.NodeClaim, targetStyleID int64, incoming func(styleID int64) *processes.NodeClaim) *processes.NodeClaim {
	if targetStyleID == 0 {
		return active
	}
	return incoming(targetStyleID)
}

// SpotClaim is keptFor for the line an order completion names.
func (c *orderCompletionCtx) SpotClaim() *processes.NodeClaim {
	return keptFor(c.Claim(), c.toStyleID, func(int64) *processes.NodeClaim { return c.ToClaim() })
}

// kickKeepSpot runs the keeper at once when an order of a keep-staged line
// ends, instead of at the next sweep.
func (e *Engine) kickKeepSpot(ctx *orderCompletionCtx) {
	e.keepSpot(ctx.node, ctx.SpotClaim())
}

// keepSpotOnPickup runs the keeper when Core reports a lift at a kept spot, so
// the refill behind a lifted spare is asked for at the lift, not at the swap's
// end. The bins copy may still show the spare, so it is not read.
// PIN: TestKeepSpot_TheLiftAsksWhateverTheCopyShows
func (e *Engine) keepSpotOnPickup(location string) {
	if node, claim, _, err := e.spotKeeper(strings.TrimSpace(location)); err == nil && claim != nil {
		e.keepSpotShowing(node, claim, false, "")
	}
}

// spotKeeper is the line that keeps spot now and its claim, nil for none, and
// the process node of the line that left it, 0 for none (processes.SpotKeeper).
func (e *Engine) spotKeeper(spot string) (*processes.Node, *processes.NodeClaim, int64, error) {
	at, err := processes.SpotKeeper(e.db.DB, spot)
	if err != nil || at.Claim == 0 {
		return nil, nil, at.LeftBy, err
	}
	node, err := e.db.GetProcessNode(at.Node)
	if err != nil {
		return nil, nil, 0, err
	}
	claim, err := e.db.GetStyleNodeClaim(at.Claim)
	return node, claim, at.LeftBy, err
}

// keeperOf is the keeper an order of a position was for (orders.Manager.
// KeeperOf): keep-staged for a bin brought to the spot the line keeps now or
// taken home from it, and for one taken home from a spot the line left;
// auto-reorder for any other, and for an order whose spot cannot be read. Read
// when an order's end holds a keeper, so a cancelled refill holds keep-staged and
// leaves the line's auto-reorder, and while a person's CANCEL is out (askSpare).
// PIN: TestKeepStagedKeeper_APersonsCancelOfARefillHoldsOnlyKeepStaged, TestLeftSpot_APersonsCancelOfTheTakeHomeLeavesTheBin
func (e *Engine) keeperOf(order *domain.Order) domain.Keeper {
	if order.ProcessNodeID == nil {
		return domain.KeeperAutoReorder
	}
	line := *order.ProcessNodeID
	for _, spot := range []string{order.DeliveryNode, order.SourceNode} {
		node, c, leftBy, err := e.spotKeeper(spot)
		switch {
		case err != nil:
		case c != nil && line == node.ID && (isSpotRefill(order, c) || isSpotReturn(order, c)),
			line == leftBy && spot == order.SourceNode && order.OrderType == protocol.OrderTypeMove:
			return domain.KeeperKeepStaged
		}
	}
	return domain.KeeperAutoReorder
}
