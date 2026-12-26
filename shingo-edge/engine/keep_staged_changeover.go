package engine

import (
	"database/sql"
	"slices"
	"sort"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// Keep-staged spots across a changeover, listed over the whole plan rather than
// per line: two lines in two styles of one process may name the same spot. A
// changeover moves nothing at a spot itself. From START the keeper asks for the
// entering claim (keptFor), so a bin that suits both styles stays and any other
// goes home, and a spot the changeover leaves with no line to keep it is asked
// clear (leaveSpots). The one exception is a tool change, whose own leg takes
// what stands on the spot it holds at off it first (withCarryOuts).
// PIN: TestKeepStagedChangeover_TwoLinesHandOneSpot, TestKeepStagedChangeover_APartChangeAsksForTheEnteringPart

// spotChange is one spot through a changeover.
type spotChange struct {
	spot string
	// keeper is the incoming claim that keeps a spare on the spot; nil when no
	// incoming claim does, and then the spot is to be left empty.
	keeper     *processes.NodeClaim
	keeperNode *processes.Node
	// leaver is the outgoing claim that kept a spare there; nil when none did.
	leaver     *processes.NodeClaim
	leaverNode *processes.Node
}

// changeoverSpots lists every keep-staged spot the outgoing or the incoming
// claims name, with who keeps it and who kept it. Pure. Called with the styles
// reversed to put a cancelled changeover's spots back.
func changeoverSpots(outgoing, incoming []processes.NodeClaim, nodes []processes.Node) []spotChange {
	byNode := make(map[string]*processes.Node, len(nodes))
	for i := range nodes {
		byNode[nodes[i].CoreNodeName] = &nodes[i]
	}
	changes := map[string]*spotChange{}
	at := func(spot string) *spotChange {
		if c := changes[spot]; c != nil {
			return c
		}
		c := &spotChange{spot: spot}
		changes[spot] = c
		return c
	}
	for i := range outgoing {
		c := &outgoing[i]
		if spot := spotNode(c); spot != "" {
			ch := at(spot)
			ch.leaver, ch.leaverNode = c, byNode[c.CoreNodeName]
		}
	}
	for i := range incoming {
		c := &incoming[i]
		if spot := spotNode(c); spot != "" {
			ch := at(spot)
			ch.keeper, ch.keeperNode = c, byNode[c.CoreNodeName]
		}
	}
	out := make([]spotChange, 0, len(changes))
	for _, ch := range changes {
		out = append(out, *ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].spot < out[j].spot })
	return out
}

// changes reports whether the changeover changes the spot: kept in one style
// only, kept for another line, or kept for a line the changeover changes
// (changing, changingNodeSet). A changeover's asks name such a spot to Core
// (askNodeSet) and its CANCEL decides it again (cancelledChangeoverSpots); a
// spot one line keeps for the same part in both styles is its keeper's alone.
func (ch spotChange) changes(changing []string) bool {
	if ch.keeper == nil || ch.leaver == nil || ch.keeper.CoreNodeName != ch.leaver.CoreNodeName {
		return true
	}
	return slices.Contains(changing, ch.keeper.CoreNodeName)
}

// keptAt reports whether line keeps or kept the spot.
func (ch spotChange) keptAt(line string) bool {
	return (ch.keeper != nil && ch.keeper.CoreNodeName == line) || (ch.leaver != nil && ch.leaver.CoreNodeName == line)
}

// lockCells takes the lock of every line in lines, once each, in name
// order, and returns their release. A changeover start holds its lines'
// (startLockedLines) for its whole body and a changeover cancel its spots'
// lines, as a request holds its cell's, so neither decides from rows the other is
// about to write. cellLockFor is not
// re-entrant: a line named twice is locked once.
func (e *Engine) lockCells(lines []string) func() {
	sorted := append([]string(nil), lines...)
	sort.Strings(sorted)
	var held []cellLock
	for i, line := range sorted {
		if i > 0 && line == sorted[i-1] {
			continue
		}
		mu := e.cellLockFor(&processes.NodeClaim{CoreNodeName: line})
		mu.Lock()
		held = append(held, mu)
	}
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
	}
}

// startLockedLines is the lines a changeover's start holds for its whole body,
// and each later planning of a waiting position: every line the two styles'
// claims change, every position behind a press either names, and every line
// either's claim keeps a spot on. From the claims alone, so what stands on the
// line is read under the locks. A request waiting on one asks the changeover
// gate again once it has the lock, since the start may have armed the changeover
// meanwhile.
// PIN: TestStartLockedLines_EveryChangingLineAndEverySpotLine
func startLockedLines(fromClaims, toClaims []processes.NodeClaim) []string {
	var out []string
	for _, d := range DiffStyleClaims(fromClaims, toClaims) {
		if d.Situation != SituationUnchanged {
			out = append(out, d.CoreNodeName)
		}
	}
	for _, claims := range [][]processes.NodeClaim{fromClaims, toClaims} {
		for i := range claims {
			out = append(out, claims[i].DependentPositions()...)
			if spotNode(&claims[i]) != "" {
				out = append(out, claims[i].CoreNodeName)
			}
		}
	}
	return out
}

// cancelledChangeoverSpots is changeoverSpots for a changeover being cancelled,
// the spots it changes alone (spotChange.changes), the ones its CANCEL's act
// names (changeoverAskOfOpen): the incoming style's claims are the ones
// leaving, the outgoing style's the ones keeping.
// PIN: TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpot
func (e *Engine) cancelledChangeoverSpots(co *processes.Changeover) []spotChange {
	in, err := e.replanInputsOf(co)
	if err != nil {
		e.logFn("keep-staged: changeover %d cancel: read its styles: %v — spots left as they are", co.ID, err)
		return nil
	}
	var changing []string
	if err := e.readLine(co.ProcessID, in); err != nil {
		e.logFn("keep-staged: changeover %d cancel: read its line: %v — only the spots one style keeps are asked for", co.ID, err)
	} else {
		changing = changingNodeSet(&changeoverPlan{diffs: in.diffs})
	}
	var out []spotChange
	for _, ch := range changeoverSpots(in.toClaims, in.fromClaims, in.nodes) {
		if ch.changes(changing) {
			out = append(out, ch)
		}
	}
	return out
}

// leaveSpots records, in the transaction of the START or the CANCEL that made
// changes, each spot of them no claim keeps from now, by the line that kept it,
// until Core has cleared it (processes.LeaveSpot, clearLeftSpot). A switch with
// no changeover (recordSwitch) moves no bin, and leaves nothing.
// PIN: TestLeftSpot_ARestartAsksForItAgain
func leaveSpots(tx *sql.Tx, changes []spotChange) error {
	for _, ch := range changes {
		if ch.keeper == nil && ch.leaverNode != nil {
			if err := processes.LeaveSpot(tx, ch.leaverNode.ID, ch.spot); err != nil {
				return err
			}
		}
	}
	return nil
}

// stoppedByAPerson reports a person's stop of keep-staged at a line that keeps
// or kept the spot; one that cannot be read counts as a stop.
func (e *Engine) stoppedByAPerson(ch spotChange) bool {
	for _, n := range []*processes.Node{ch.keeperNode, ch.leaverNode} {
		if n == nil {
			continue
		}
		st, _, err := processes.KeepStagedState(e.db.DB, n.ID)
		if err != nil || domain.KeepStagedHeld(st, nil, e.reconcilerClock().Now()).Hold == domain.HoldPerson {
			return true
		}
	}
	return false
}

// spotsCleared is the save that clears a keep-staged flag, moves a spot or
// drops a keep-staged claim, committed: Core is asked at once to clear each spot
// it recorded as left (processes.CheckKeepStagedSpots), and one another line
// keeps now is that line's.
// PIN: TestKeepStagedSave_LeavingTheSpotAsksCoreToClearIt
func (e *Engine) spotsCleared(moved []processes.KeptSpot) {
	for _, k := range moved {
		e.keepSpotsAt(k.Spot)
	}
}
