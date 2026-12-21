package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	ordermgr "shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// keep_staged_keeper.go: the keeper of a keep-staged spot. One decision, one
// owner: what a spot needs is decideSpot's (keep_staged_spot.go), asked from the
// level sweep for every keep-staged line, idle ones included, and at once on the
// end of any order of the line, a pickup at the spot, or the spot's row changing
// in the bins copy. A REQUEST asks only for the line (requestClaim). The keeper
// reads the legs' steps rather than assuming them, and orders nothing while a
// leg on its way still drops onto the spot or a person stopped it; a leg Core
// holds queued to set down there, and any other hold (domain.KeepStagedHeld),
// stop only its refills. Per sweep: the line's orders (ListKeptSpotRows), its
// keeper row and switch (KeepStagedState), and maybe the spot's bins row.
// PIN: TestArch_RefillSpotHasOneCaller

// keepSpot runs the keeper for one keep-staged line; trigger names what asked
// (the keeper* constants). It tries the cell's lock and never waits: a held
// lock is another door deciding the cell, whose decision may not cover the
// spot, and the order-end kick runs inside the completion cascade. A pass that
// meets a held lock is marked (markKeeper) and run once the cell is free
// (drainKeeperMarks); a changeover start or cancel drops the marks on the spots
// its own decision covers as it lets go (letGoDecided), and the next decision
// point re-asks. Every run records the line as keeping the spot (keptSpotLines),
// so the spot's row changing in the bins copy runs it again
// (keepSpotsOnBinsChange), and then fires a REQUEST held there (fireHeldLocked).
// PIN: TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint, TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots
func (e *Engine) keepSpot(node *processes.Node, claim *processes.NodeClaim, trigger string) {
	spot := spotNode(claim)
	if node == nil || spot == "" {
		return
	}
	line := keptSpotLine{spot: spot, nodeID: node.ID}
	e.keptSpotLines.LoadOrStore(line, keptLine{})
	mu := e.primeNodeLock(claim)
	if !mu.TryLock() {
		turnedAway := e.markKeeper(line, claim.CoreNodeName, trigger)
		e.logFn("keep-staged: node %s: spot %s: the cell is being decided (its lock is held) — the pass %s asked for "+
			"is marked for when the cell is free (%d turned away since its last run)",
			node.Name, spot, trigger, turnedAway)
		return
	}
	defer mu.Unlock()
	e.keepSpotLocked(node, claim)
	e.fireHeldLocked(node, line)
}

// keepSpotLocked is the keeper's pass for one line, run under the cell's lock
// (keepSpot, runMarked, keepCancelledSpots): it decides from the rows it reads
// now. A changing position (changingTask) still waiting on Core's act orders
// nothing: its legs are not planned yet, and the orders Core's act ends there
// are the changeover's to replace. Once planned, it keeps the spot for the
// incoming claim (keptFor), so what it orders is not old-style. Nor does a
// spot a changeover act is out for (actOutAt): Core's answer is its decision
// point. Nor a changing spot whose changeover is cancelling: the cancel's
// writes are its decision point, and a spot it does not change keeps running.
// PIN: TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing
func (e *Engine) keepSpotLocked(node *processes.Node, claim *processes.NodeClaim) {
	spot := spotNode(claim)
	task, co := e.changingTask(node)
	if task != nil && co.State == domain.ChangeoverCancelling {
		e.setKeepStagedNote(claim.CoreNodeName, domain.KeepStagedWord{
			Note: "Keep-staged waits: the changeover is being cancelled."})
		return
	}
	if (task != nil && task.State == domain.NodeTaskWaiting) || e.actOutAt(spot) {
		e.setKeepStagedNote(claim.CoreNodeName, domain.KeepStagedWord{
			Note: "Keep-staged waits: the changeover is waiting for Core to clear the robots in process."})
		return
	}
	rows, err := storeorders.ListKeptSpotRows(e.db.DB, node.ID, spot, claim.CoreNodeName)
	if err != nil {
		e.logFn("keep-staged: node %s: read the line's orders: %v — the next pass re-asks", node.Name, err)
		return
	}
	st, lineOff, rerr := processes.KeepStagedState(e.db.DB, node.ID)
	if rerr != nil {
		e.logFn("keep-staged: node %s: read its keeper row: %v — the next pass re-asks", node.Name, rerr)
		return
	}
	held := domain.KeepStagedHeld(st, lineOff, e.reconcilerClock().Now())
	word := func(note string) domain.KeepStagedWord {
		if note != "" && (note == held.Sentence || held.Hold == domain.HoldPerson) {
			return domain.KeepStagedWord{Note: note, Hold: held.Hold, By: st.By}
		}
		return domain.KeepStagedWord{Note: note}
	}
	f := e.spotFactsOf(claim, spot, spotRead{known: true}, rows, held)
	if f.drops || (f.held.Hold == domain.HoldPerson && !f.queued) {
		_, note := decideSpot(spot, claim, f)
		e.setKeepStagedNote(claim.CoreNodeName, word(note))
		return
	}
	// The spot from the bins table (site 3 of the reads), unattended: a table
	// that may not be decided from, a spot it holds no row for (logged) or one
	// Core does not know skips this pass, and a person's stop says its own
	// sentence. Read under every other hold (a bin that is not the spare goes
	// home whatever holds the refills), and under a person's stop to name it.
	unread := func() {
		if held.Hold == domain.HoldPerson {
			e.setKeepStagedNote(claim.CoreNodeName, word(held.Sentence))
		}
	}
	row, err := e.binsRowAt(spot)
	if err != nil {
		e.logFn("keep-staged: node %s: the spot %s: the bins table cannot answer (%s) — the next pass re-asks",
			node.Name, spot, binsWhy(err))
		unread()
		return
	}
	read := readOfBinsRow(row, e.PayloadBinTypes())
	if !read.known {
		unread()
		return
	}
	f = e.spotFactsOf(claim, spot, read, rows, held)
	plan, note := decideSpot(spot, claim, f)
	e.setKeepStagedNote(claim.CoreNodeName, word(note))
	e.applySpotPlan(node, spot, claim, plan, liftingOrigin(rows, claim))
}

// keepUnkeptSpotLocked is the decision for a spot no claim keeps any more
// (decideSpot with no claim), for node, the line that kept it, under that
// cell's lock: the bin standing there goes home unless a person stopped
// keep-staged at the line, or Core does not name it or did not take it; a leg
// on its way still dropping onto it (not one Core holds queued: spotLegs), a
// bin already leaving it, or a changeover act out for it waits. Nothing
// refills it. A sentence is logged, not shown: no line keeps the spot, so no
// tile is its to carry.
func (e *Engine) keepUnkeptSpotLocked(node *processes.Node, spot string) {
	if e.actOutAt(spot) {
		e.logFn("keep-staged: spot %s, kept by no line now: a changeover act is out for it — Core's answer decides it", spot)
		return
	}
	kept := &processes.NodeClaim{CoreNodeName: node.CoreNodeName, KeepStagedNode: spot}
	rows, err := storeorders.ListKeptSpotRows(e.db.DB, node.ID, spot, node.CoreNodeName)
	if err != nil {
		e.logFn("keep-staged: spot %s, kept by no line now: read %s's orders: %v — left as it is", spot, node.Name, err)
		return
	}
	st, _, err := processes.KeepStagedState(e.db.DB, node.ID)
	if err != nil {
		e.logFn("keep-staged: spot %s, kept by no line now: read %s's keeper row: %v — left as it is", spot, node.Name, err)
		return
	}
	row, err := e.binsRowAt(spot)
	if err != nil {
		e.logFn("keep-staged: spot %s, kept by no line now: the bins table cannot answer (%s) — left as it is",
			spot, binsWhy(err))
		return
	}
	read := readOfBinsRow(row, e.PayloadBinTypes())
	if !read.known {
		return
	}
	held := domain.KeepStagedHeld(st, nil, e.reconcilerClock().Now())
	plan, note := decideSpot(spot, nil, e.spotFactsOf(kept, spot, read, rows, held))
	if note != "" {
		e.logFn("keep-staged: spot %s, kept by no line now (last by %s): %s", spot, node.Name, note)
	}
	e.applySpotPlan(node, spot, nil, plan, liftingOrigin(rows, kept))
}

// What asked for a keeper pass (keepSpot's trigger), as a turned-away pass's
// mark and the worker's log line name it.
const (
	keeperSweep    = "the level sweep"
	keeperOrderEnd = "an order's end"
	keeperLift     = "a lift at the spot"
	keeperBinsCopy = "the bins copy"
	keeperResume   = "RESUME"
	keeperAct      = "Core's answer to a changeover act"
	keeperAck      = "Core's ack confirming the bins copy"
)

// keeperQueue is the keeper passes a held cell lock turned away, one mark per
// line, oldest first, and the wake of the worker that runs them
// (startKeeperWorker).
type keeperQueue struct {
	mu      lockcheck.Mutex[lockorder.KeeperMarks]
	marks   []keeperMark
	running bool          // a worker goroutine drains it (startKeeperWorker)
	signal  chan struct{} // the worker's wake, buffered 1
}

// keeperMark is one line's turned-away passes since its last run: the line, the
// cell whose held lock turned them away (the line's core node, the key of
// primeNodeLock), how many, and which triggers asked, in the order they first
// did.
type keeperMark struct {
	line     keptSpotLine
	cell     string
	count    int
	triggers []string
}

// markKeeper records a pass on line that trigger asked for and the held lock of
// cell turned away, merged into the line's one mark, wakes the worker when one
// runs, and returns the line's turned-away count since its last run. It waits
// for nothing: it is called from inside the triggers' own sections.
func (e *Engine) markKeeper(line keptSpotLine, cell, trigger string) int {
	q := &e.keeper
	q.mu.Lock()
	i := slices.IndexFunc(q.marks, func(m keeperMark) bool { return m.line == line })
	if i < 0 {
		q.marks = append(q.marks, keeperMark{line: line, cell: cell})
		i = len(q.marks) - 1
	}
	m := &q.marks[i]
	m.count++
	if !slices.Contains(m.triggers, trigger) {
		m.triggers = append(m.triggers, trigger)
	}
	n, running, signal := m.count, q.running, q.signal
	q.mu.Unlock()
	if running {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
	return n
}

// oldestCell is the cell of the oldest mark; ok is false when none is left.
func (q *keeperQueue) oldestCell() (cell string, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.marks) == 0 {
		return "", false
	}
	return q.marks[0].cell, true
}

// takeWhere removes and returns, oldest first, every mark hit reports true for.
func (q *keeperQueue) takeWhere(hit func(m keeperMark) bool) []keeperMark {
	q.mu.Lock()
	defer q.mu.Unlock()
	var taken, kept []keeperMark
	for _, m := range q.marks {
		if hit(m) {
			taken = append(taken, m)
		} else {
			kept = append(kept, m)
		}
	}
	q.marks = kept
	return taken
}

// drainKeeperMarks runs every marked keeper pass, the oldest mark's cell first.
// It takes the cell's lock with a wait and only then the cell's marks, so a
// mark a changeover start or cancel drops as it lets go (letGoDecided) is never
// one it runs; each runs as keepSpot's pass (runMarked) on the rows as they
// stand then. A pass turned away meanwhile is marked again. It is the worker's
// whole job and the door a test calls; no clock paces it. A stopping engine
// leaves its marks (memory); the next start's first sweep runs every kept line.
// PIN: TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint, TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots
func (e *Engine) drainKeeperMarks() {
	for !e.stopping() {
		cell, ok := e.keeper.oldestCell()
		if !ok {
			return
		}
		mu := e.primeNodeLock(&processes.NodeClaim{CoreNodeName: cell})
		mu.Lock()
		for _, m := range e.keeper.takeWhere(func(m keeperMark) bool { return m.cell == cell }) {
			e.runMarked(m)
		}
		mu.Unlock()
	}
}

// runMarked runs one marked pass under its cell's lock (drainKeeperMarks), for
// the claim the line keeps the spot for now (lineKeeping), and then the line's
// held REQUEST (fireHeldLocked). A line that no longer keeps the spot, or keeps
// it from another cell, is forgotten (forgetKeptLine): its next pass is its
// next decision point's.
func (e *Engine) runMarked(m keeperMark) {
	node, claim := e.lineKeeping(m.line.nodeID, m.line.spot)
	if claim == nil || claim.CoreNodeName != m.cell {
		e.forgetKeptLine(m.line)
		return
	}
	e.logFn("keep-staged: node %s: spot %s: the cell is free — the keeper runs the pass %s asked for (%d turned away)",
		node.Name, m.line.spot, strings.Join(m.triggers, ", "), m.count)
	e.keepSpotLocked(node, claim)
	e.fireHeldLocked(node, m.line)
}

// letGoDecided is a changeover start's or cancel's let-go of the cells it held
// (what names it, for the log): first it drops the keeper's marks on the spots
// its own decision covers, each with the lines that keep or kept it (spotChange's
// keeper and leaver), then it releases the cells' locks (unlock), so the worker,
// which takes a cell's marks only under its lock, never runs one of them. A
// mark on any other spot stays. Run as the start or cancel lets go, a pass it
// turned away would decide its spots again ahead of the keeper's next decision
// point (an order's end, the sweep).
// PIN: TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots, TestScenario_KeepStagedCell_CallChangeoverCancel
func (e *Engine) letGoDecided(what string, processID int64, spots []spotChange, unlock func()) {
	covered := map[keeperCellSpot]bool{}
	for _, ch := range spots {
		for _, c := range []*processes.NodeClaim{ch.keeper, ch.leaver} {
			if c != nil {
				covered[keeperCellSpot{cell: c.CoreNodeName, spot: ch.spot}] = true
			}
		}
	}
	dropped := 0
	if len(covered) > 0 {
		for _, m := range e.keeper.takeWhere(func(m keeperMark) bool {
			return covered[keeperCellSpot{cell: m.cell, spot: m.line.spot}]
		}) {
			dropped += m.count
		}
	}
	if dropped > 0 {
		e.logFn("keep-staged: process %d's changeover %s: %d keeper pass(es) turned away on the spots it decided are "+
			"dropped — the keeper's next decision point asks again", processID, what, dropped)
	}
	unlock()
}

// keeperCellSpot is a spot kept from a cell (letGoDecided).
type keeperCellSpot struct{ cell, spot string }

// startKeeperWorker runs the keeper's worker on the engine's group: it drains
// the marks (drainKeeperMarks) each time one is made, and once at its start
// for any made before it. It leaves on the stop channel, and Stop waits for it
// as for every goroutine on the group (TestEngineStop_WaitsForTheLoopsStartLaunched).
func (e *Engine) startKeeperWorker() {
	q := &e.keeper
	q.mu.Lock()
	q.running, q.signal = true, make(chan struct{}, 1)
	q.signal <- struct{}{}
	q.mu.Unlock()
	e.loops.spawn(e.runKeeperWorker)
}

// runKeeperWorker is the keeper's worker: one drain of the marked passes per
// wake, until the engine stops (startKeeperWorker).
func (e *Engine) runKeeperWorker() {
	q := &e.keeper
	defer func() {
		q.mu.Lock()
		q.running = false
		q.mu.Unlock()
	}()
	for {
		select {
		case <-e.stopChan:
			return
		case <-q.signal:
			e.drainKeeperMarks()
		}
	}
}

// spotFactsOf reads the facts decideSpot decides from for spot, kept for
// claim: from the line's rows whether a bin is leaving it, Core's refusal of
// the standing bin's take-home, what is coming and what the line's legs do at
// the spot (spotLegs); held is the keeper's hold, read beside the rows
// (keepSpotLocked). For a spot no claim keeps any more claim names only the
// line that kept it and the spot (keepUnkeptSpotLocked).
func (e *Engine) spotFactsOf(claim *processes.NodeClaim, spot string, read spotRead, rows []domain.Order, held domain.KeeperHeld) spotFacts {
	f := spotFacts{
		read:    read,
		leaving: spotLeaving(rows, spot, claim.CoreNodeName) > 0,
		refused: refusedHome(rows, spot, claim.CoreNodeName, read.binID),
		coming:  spotComing(rows, claim, read.inbound),
		held:    held,
	}
	f.drops, f.queued = e.spotLegs(rows, claim)
	return f
}

// spotLegs reads the line's live legs at the spot, keep-staged refills and
// returns and plain moves off it (lifts) excepted, one leg at a time by its
// steps and status (legAtSpot): a swap built without the spare stages there
// when the spot is its inbound staging, and a tool change taking the spare
// holds it there until Tooling done. An order whose steps cannot be read
// drops when it is delivered to the spot. It stops at the first that drops.
func (e *Engine) spotLegs(rows []domain.Order, claim *processes.NodeClaim) (drops, queued bool) {
	spot := spotNode(claim)
	for i := range rows {
		o := &rows[i]
		if ordermgr.IsTerminal(o.Status) || isSpotRefill(o, claim) || isSpotReturn(o, claim) {
			continue
		}
		if o.OrderType == protocol.OrderTypeMove && o.SourceNode == spot {
			continue
		}
		steps, err := e.storedStepsOf(o.ID)
		if err != nil || len(steps) == 0 {
			if o.DeliveryNode == spot {
				return true, queued
			}
			continue
		}
		d, q := legAtSpot(o.Status, steps, spot)
		if d {
			return true, queued
		}
		queued = queued || q
	}
	return false, queued
}

// isSpotReturn reports whether a line's order is a keep-staged return: a plain
// move off the claim's spot to anywhere but the line.
func isSpotReturn(o *domain.Order, c *processes.NodeClaim) bool {
	spot := spotNode(c)
	return spot != "" && o.OrderType == protocol.OrderTypeMove && o.SourceNode == spot &&
		o.DeliveryNode != c.CoreNodeName
}

// RestartKeeper is a person restarting one keeper at a position from its tile
// (processes.RestartKeepers), without a REQUEST and without anything sent to
// the line. Auto-reorder asks at the sweep's next pass, if the position is at
// its reorder point. Keep-staged runs at once, so the spot is refilled: a tap
// that meets the cell being decided marks the pass, and the keeper's worker
// runs it once the cell is free (keepSpot); a changeover start or cancel
// deciding the spot drops it as it lets go, and the restart stands for the
// keeper's next pass.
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
		e.keepSpot(node, claim, keeperResume)
	}
	return nil
}

// liftingOrigin is the demand a refill serves: the episode of a live leg of the
// line, when there is one, else none.
func liftingOrigin(rows []domain.Order, c *processes.NodeClaim) ordermgr.Origin {
	for i := range rows {
		o := &rows[i]
		if !ordermgr.IsTerminal(o.Status) && o.OriginID != "" && !isSpotRefill(o, c) && !isSpotReturn(o, c) {
			return ordermgr.Attached(o.OriginID)
		}
	}
	return ordermgr.NoDemand()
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
// when the incoming style does not claim it, and the start sent its spare
// back); the active claim otherwise. targetStyleID is the changeover's incoming
// style, 0 when none is armed; incoming reads that style's claim on the line.
// The keeper refills through a changeover for the claim the line is changing
// to; its guards cover the window (spotLegs, no order ahead of a lift, and a
// try of the cell's lock). The changeover row exists only from START.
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

// kickKeepSpot runs the keeper at once when an order of a keep-staged line ends,
// instead of at the next sweep. A refill that lands on the spot is decided as
// any bin there, once the bins copy shows it (keepSpotsOnBinsChange): one that
// is not the spare is taken home.
// PIN: TestKeepStagedLanding_FlownIncomingRefillAtCancel
func (e *Engine) kickKeepSpot(ctx *orderCompletionCtx) {
	claim := ctx.SpotClaim()
	if claim == nil || spotNode(claim) == "" {
		return
	}
	e.keepSpot(ctx.node, claim, keeperOrderEnd)
}

// keepSpotOnPickup runs the keeper when Core reports a lift at a line's spot, so
// the refill behind a lifted spare is ordered at the lift rather than at the
// swap's end. Core moves the bin off the spot before it reports the pickup, but
// the keeper reads the bins copy, which Core's push updates on its own path: a
// copy still showing the spare decides nothing now, and the copy's change runs
// the keeper again (keepSpotsOnBinsChange).
func (e *Engine) keepSpotOnPickup(order *domain.Order, location string) {
	if order == nil || order.ProcessNodeID == nil || location == "" {
		return
	}
	if node, claim := e.lineKeeping(*order.ProcessNodeID, location); claim != nil {
		e.keepSpot(node, claim, keeperLift)
	}
}

// keptSpotLine is a line the keeper has run for, and the spot it kept
// (keptSpotLines).
type keptSpotLine struct {
	spot   string
	nodeID int64
}

// keptLine is what the keeper's registry holds for a line (keptSpotLines): a
// person's REQUEST held until a keeper pass reads the spot, nil for none.
type keptLine struct{ held *heldRequest }

// heldRequest is a person's REQUEST refused only because its line's kept spot
// could not be read (spotUnread). since is the first press on the feeds'
// clock, the clock Actable judges the copy by; again re-runs the press under
// the cell's lock on rows read then (heldAgain). Memory only: an Edge restart
// loses it, and the operator presses again.
type heldRequest struct {
	since time.Time
	again func() error
}

// heldAt is the REQUEST held at line, nil for none.
func (e *Engine) heldAt(line keptSpotLine) *heldRequest {
	v, _ := e.keptSpotLines.Load(line)
	kept, _ := v.(keptLine)
	return kept.held
}

// forgetKeptLine drops a line that no longer keeps its spot from the keeper's
// registry. A REQUEST held there is dropped with it, and logged: it was pressed
// for a spot the line no longer keeps.
func (e *Engine) forgetKeptLine(line keptSpotLine) {
	if v, ok := e.keptSpotLines.LoadAndDelete(line); ok {
		if kept, _ := v.(keptLine); kept.held != nil {
			e.logFn("keep-staged: node %d no longer keeps spot %s; the REQUEST held for its read is dropped", line.nodeID, line.spot)
		}
	}
}

// answerLocked is a request's answer under its cell's lock (requestNodeFromClaim,
// produceRequest). A person's press refused only because the kept spot cannot
// be read is held on the line's registry entry, or joins the one held there,
// and is answered ErrAskPending, which the station shows as "sent — waiting
// for Core"; a hold older than ActableAckWithin is replaced as a new press. The
// sweep's ask (the autoreorder trigger) keeps the refusal, and its next pass
// asks again. A request that ordered ends the line's held one: the line has
// its orders. again is the press, to re-run (heldAgain).
// PIN: TestKeepStagedUnread_APersonsRequestIsHeldAndFiresOnce, TestKeepStagedUnread_TheSweepsAskAnswersAHeldRequest
func (e *Engine) answerLocked(node *processes.Node, claim *processes.NodeClaim, trigger string, err error, again func() error) error {
	line := keptSpotLine{spot: spotNode(claim), nodeID: node.ID}
	var unread *spotUnread
	switch {
	case err == nil:
		if e.heldAt(line) != nil {
			e.keptSpotLines.Store(line, keptLine{})
			e.logFn("keep-staged: node %s: the REQUEST held for spot %s is answered by this request's orders", node.Name, line.spot)
		}
		return nil
	case trigger == protocol.EpisodeTriggerAutoreorder || !errors.As(err, &unread):
		return err
	}
	now := e.feeds.clock()
	if h := e.heldAt(line); h != nil && now.Sub(h.since) <= ActableAckWithin {
		e.logFn("keep-staged: node %s: REQUEST pressed again; it joins the one held since %s", node.Name, h.since.Format(time.TimeOnly))
	} else {
		e.keptSpotLines.Store(line, keptLine{held: &heldRequest{since: now, again: again}})
		e.logFn("keep-staged: node %s: REQUEST held: %v; it goes when a keeper pass reads the spot, or is dropped after %v",
			node.Name, err, ActableAckWithin)
	}
	return fmt.Errorf("%w: %v", ErrAskPending, err)
}

// heldAgain is a held press as a keeper pass re-runs it, under the cell's lock:
// the node, its runtime row and its claim read again (loadActiveNode), refused
// when the claim is no longer the one pressed for, and run with fresh guard
// reads. run is the door's locked half with the guards the door asks before
// its lock.
func (e *Engine) heldAgain(nodeID int64, pressed *processes.NodeClaim,
	run func(*guardReads, *processes.Node, *processes.RuntimeState, *processes.NodeClaim) error) func() error {
	return func() error {
		node, runtime, claim, err := loadActiveNode(e.db, nodeID)
		if err != nil {
			return err
		}
		if claim == nil || pressed == nil || claim.ID != pressed.ID {
			return fmt.Errorf("node %s: the claim the REQUEST was pressed for is no longer active", node.Name)
		}
		return run(newGuardReads(node), node, runtime, claim)
	}
}

// fireHeldLocked runs line's held REQUEST after a keeper pass of the line,
// under the cell's lock (keepSpot, runMarked), so a held press and the keeper
// never decide the cell at once. Past ActableAckWithin from its first press it
// is dropped and never fires; by then the station's bins sign says the copy is
// not current. A spot still unread leaves it held. Any other answer ends it:
// the orders it made, or a refusal, which is logged, since the person was told
// "sent" and nobody waits on the door.
// PIN: TestKeepStagedUnread_APersonsRequestIsHeldAndFiresOnce, TestKeepStagedUnread_AHeldRequestPastTheBoundNeverFires
func (e *Engine) fireHeldLocked(node *processes.Node, line keptSpotLine) {
	h := e.heldAt(line)
	if h == nil {
		return
	}
	if waited := e.feeds.clock().Sub(h.since); waited > ActableAckWithin {
		e.keptSpotLines.Store(line, keptLine{})
		e.logFn("keep-staged: node %s: the REQUEST held %v for Core's read of spot %s is dropped; nothing is ordered for it",
			node.Name, waited.Round(time.Second), line.spot)
		return
	}
	err := h.again()
	var unread *spotUnread
	if errors.As(err, &unread) {
		return
	}
	e.keptSpotLines.Store(line, keptLine{})
	if err != nil {
		e.logFn("keep-staged: node %s: spot %s read; the held REQUEST is refused: %v", node.Name, line.spot, err)
		return
	}
	e.logFn("keep-staged: node %s: spot %s read; the held REQUEST goes", node.Name, line.spot)
}

// keepHeldAtAck runs the keeper, and the held REQUEST after it, at every spot
// a line holds a REQUEST for, on an ack that confirmed the bins copy
// (OnCoreAck). After an Edge restart Core's snapshot lands before its ack, so
// the copy becomes actable here, with no row changing to wake the keeper
// (keepSpotsOnBinsChange). Memory only; nothing runs while no REQUEST is held.
// PIN: TestKeepStagedUnread_APersonsRequestIsHeldAndFiresOnce
func (e *Engine) keepHeldAtAck() {
	var spots []string
	e.keptSpotLines.Range(func(k, v any) bool {
		if kept, _ := v.(keptLine); kept.held != nil {
			spots = append(spots, k.(keptSpotLine).spot)
		}
		return true
	})
	if len(spots) > 0 {
		e.keepSpotsAt(spots, keeperAck)
	}
}

// keepSpotsOnBinsChange runs the keeper again for every line it has run for
// whose spot's row in the bins copy just changed (EventNodeBinsUpdated). Core's
// push of a bin's move travels apart from the message that ends or lifts its
// order, so a kick can decide from the copy a moment before the push lands;
// this wake corrects it, and should stay while the keeper reads the copy and
// the copy travels apart. Only lines the keeper has run for since start; a line
// that no longer keeps the spot (lineKeeping) is forgotten.
// PIN: TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint
func (e *Engine) keepSpotsOnBinsChange(nodes []string) { e.keepSpotsAt(nodes, keeperBinsCopy) }

// keepSpotsAt runs the keeper again, for trigger, for every line it has run
// for whose spot is one of nodes: the bins copy's change there
// (keepSpotsOnBinsChange), Core's answer to a changeover act naming the spot
// (HandleEdgeAnswer), the keeper's decision point after the orders the act
// ended there (actOutAt), or the ack confirming the copy at a spot a REQUEST is
// held for (keepHeldAtAck).
func (e *Engine) keepSpotsAt(nodes []string, trigger string) {
	at := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		at[n] = true
	}
	e.keptSpotLines.Range(func(k, _ any) bool {
		l := k.(keptSpotLine)
		if !at[l.spot] {
			return true
		}
		node, claim := e.lineKeeping(l.nodeID, l.spot)
		if claim == nil {
			e.forgetKeptLine(l)
			return true
		}
		e.logFn("keep-staged: node %s: spot %s: %s — the keeper decides it again", node.Name, l.spot, trigger)
		e.keepSpot(node, claim, trigger)
		return true
	})
}

// lineKeeping is the process node nodeID and the claim it keeps spot for now
// (spotClaimAt); nil when the line cannot be read or keeps no spare there.
func (e *Engine) lineKeeping(nodeID int64, spot string) (*processes.Node, *processes.NodeClaim) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return nil, nil
	}
	claim := e.spotClaimAt(node)
	if claim == nil || spotNode(claim) != spot {
		return nil, nil
	}
	return node, claim
}

// spotClaimAt is keptFor for a line read on its own: the process's armed target
// and, when there is one, the target style's claim on the line. A read that
// fails answers nil, and the keeper does nothing until the next pass.
func (e *Engine) spotClaimAt(node *processes.Node) *processes.NodeClaim {
	p, err := e.db.GetProcess(node.ProcessID)
	if err != nil || p == nil {
		return nil
	}
	var target int64
	if p.TargetStyleID != nil {
		target = *p.TargetStyleID
	}
	return keptFor(e.claimAtNode(node), target, func(styleID int64) *processes.NodeClaim {
		c, cerr := e.db.GetStyleNodeClaimByNode(styleID, node.CoreNodeName)
		if cerr != nil {
			return nil
		}
		return c
	})
}

// keeperOf is the keeper an order of a position was for (orders.Manager.
// KeeperOf): keep-staged for a refill of the spot the line keeps now
// (spotClaimAt) or a return from it, auto-reorder for any other, and for an
// order whose line cannot be read. Read when an order's end holds a keeper,
// so a cancelled refill holds keep-staged and leaves the line's auto-reorder.
// PIN: TestKeepStagedKeeper_APersonsCancelOfARefillHoldsOnlyKeepStaged
func (e *Engine) keeperOf(order *domain.Order) domain.Keeper {
	if order.ProcessNodeID == nil {
		return domain.KeeperAutoReorder
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil || node == nil {
		return domain.KeeperAutoReorder
	}
	if c := e.spotClaimAt(node); c != nil && (isSpotRefill(order, c) || isSpotReturn(order, c)) {
		return domain.KeeperKeepStaged
	}
	return domain.KeeperAutoReorder
}
