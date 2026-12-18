package engine

import (
	"fmt"
	"slices"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	ordermgr "shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// keep_staged_keeper.go: the keeper of a keep-staged spot. One decision, one
// owner: what a spot needs is decideSpot's (keep_staged_spot.go), and only the
// keeper asks it, from the level sweep for every keep-staged line, idle ones
// included, and at once on the end of any order of the line, a pickup at the
// spot, or the spot's row changing in the bins copy. A REQUEST asks only for
// the line (requestClaim), so cancelling what it made leaves nothing of the
// spot's behind. The keeper reads the legs' steps rather than assuming them,
// and orders nothing while a leg still drops onto the spot or a hold stops it
// (domain.KeepStagedHeld). Per sweep: the line's orders (ListKeptSpotRows), its
// keeper row and switch (KeepStagedState), and maybe the spot's bins row.
// PIN: TestArch_RefillSpotHasOneCaller

// keepSpot runs the keeper for one keep-staged line; trigger names what asked
// (keeperSweep, keeperOrderEnd, keeperLift, keeperBinsCopy, keeperResume). It
// tries the cell's lock and never waits: a held lock is another door deciding
// the cell, whose decision may not cover the spot, and the order-end kick runs
// inside the completion cascade. A pass that meets a held lock is marked
// (markKeeper) and run once the cell is free (drainKeeperMarks); a changeover
// start or cancel drops the marks on the spots its own decision covers as it
// lets go (letGoDecided), and the next decision point re-asks. Every run
// records the line as keeping the spot (keptSpotLines), so the spot's row
// changing in the bins copy runs it again (keepSpotsOnBinsChange).
// PIN: TestKeepStagedOneOwner_TheCopyCatchingUpIsADecisionPoint, TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots
func (e *Engine) keepSpot(node *processes.Node, claim *processes.NodeClaim, trigger string) {
	spot := spotNode(claim)
	if node == nil || spot == "" {
		return
	}
	line := keptSpotLine{spot: spot, nodeID: node.ID}
	e.keptSpotLines.Store(line, struct{}{})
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
}

// keepSpotLocked is the keeper's pass for one line, run under the cell's lock
// (keepSpot, runMarked): it decides from the rows it reads now. A changing
// position (changingTask) still waiting on Core's act orders nothing: its legs
// are not planned yet, and the orders Core's act ends there are the
// changeover's to replace; the keeper's next decision point after they are
// planned asks. Once planned, it keeps the spot for the incoming claim
// (keptFor), so what it orders is not old-style. Nor does a spot a changeover
// act is out for (actOutAt): Core's answer is its decision point.
// PIN: TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing
func (e *Engine) keepSpotLocked(node *processes.Node, claim *processes.NodeClaim) {
	spot := spotNode(claim)
	if task, _ := e.changingTask(node); (task != nil && task.State == domain.NodeTaskWaiting) || e.actOutAt(spot) {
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
	f := e.spotFactsOf(claim, spotRead{known: true}, rows, held)
	if f.held.Holds() || f.drops {
		_, note := decideSpot(claim, f)
		e.setKeepStagedNote(claim.CoreNodeName, domain.KeepStagedWord{Note: note, Hold: held.Hold, By: st.By})
		return
	}
	// The spot from the bins table (site 3 of the reads), unattended: a table
	// that may not be decided from, or a spot it holds no row for, skips this
	// pass, logged; a spot Core does not know is decided on no more than a
	// failed read was.
	row, err := e.binsRowAt(spot)
	if err != nil {
		e.logFn("keep-staged: node %s: the spot %s: the bins table cannot answer (%s) — the next pass re-asks",
			node.Name, spot, binsWhy(err))
		return
	}
	read := readOfBinsRow(row, e.PayloadBinTypes())
	if !read.known {
		return
	}
	f = e.spotFactsOf(claim, read, rows, held)
	plan, note := decideSpot(claim, f)
	e.setKeepStagedNote(claim.CoreNodeName, domain.KeepStagedWord{Note: note})
	e.applySpotPlan(node, claim, plan, liftingOrigin(rows, claim))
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
// the claim the line keeps the spot for now (lineKeeping). A line that no
// longer keeps the spot, or keeps it from another cell, is forgotten: its next
// pass is its next decision point's.
func (e *Engine) runMarked(m keeperMark) {
	node, claim := e.lineKeeping(m.line.nodeID, m.line.spot)
	if claim == nil || claim.CoreNodeName != m.cell {
		e.keptSpotLines.Delete(m.line)
		return
	}
	e.logFn("keep-staged: node %s: spot %s: the cell is free — the keeper runs the pass %s asked for (%d turned away)",
		node.Name, m.line.spot, strings.Join(m.triggers, ", "), m.count)
	e.keepSpotLocked(node, claim)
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

// spotFactsOf reads the facts decideSpot decides from: the spot read with a
// spare already going taken off it, and from the line's rows what is coming
// and whether a leg still drops onto it; held is the keeper's hold, read
// beside the rows (keepSpotLocked).
func (e *Engine) spotFactsOf(claim *processes.NodeClaim, read spotRead, rows []domain.Order, held domain.KeeperHeld) spotFacts {
	spot := spotNode(claim)
	f := spotFacts{
		read:   read.lessLeaving(spotLeaving(rows, spot, claim.CoreNodeName)),
		coming: spotComing(rows, claim, read.inbound),
		held:   held,
	}
	f.drops = e.legDropsOnSpot(rows, claim)
	return f
}

// legDropsOnSpot reports whether a live leg of the line, keep-staged refills and
// returns excepted, will still set a carrier down on the spot, or holds one on
// it: a swap built without the spare stages there when the spot is its inbound
// staging, and a tool change that takes the spare lifts it there and waits on
// the spot with it until Tooling done (holdsOnSpot), so the next spare is
// ordered once that leg has moved it to the line. A plain move off the spot is
// a lift, not a drop. An order whose steps cannot be read is judged by its
// delivery node alone.
func (e *Engine) legDropsOnSpot(rows []domain.Order, claim *processes.NodeClaim) bool {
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
				return true
			}
			continue
		}
		if drops, _ := spotSteps(steps, spot); drops || holdsOnSpot(steps, spot) {
			return true
		}
	}
	return false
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
// to; its guards cover the window (legDropsOnSpot, no order ahead of a lift,
// and a try of the cell's lock). The changeover row exists only from START.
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
// instead of at the next sweep. A refill a changeover cancel left flying, landing
// on a spot no longer kept for it, goes back first (returnUnwantedLanding).
func (e *Engine) kickKeepSpot(ctx *orderCompletionCtx) {
	o := ctx.order
	if isRetrieve(o.OrderType) && o.DeliveryNode != "" && o.DeliveryNode != ctx.node.CoreNodeName &&
		o.Status == ordermgr.StatusConfirmed {
		e.returnUnwantedLanding(ctx)
	}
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
// (keepSpotsOnBinsChange), or Core's answer to a changeover act naming the
// spot (HandleEdgeAnswer), the keeper's decision point after the orders the
// act ended there (actOutAt).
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
			e.keptSpotLines.Delete(k)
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

// returnUnwantedLanding sends a refill's bin straight back when it lands on a
// spot nobody keeps it for: only a refill this line ordered, judged by what the
// Edge ordered (the refill's part and role against keptFor's claim now), never
// by a read; a bin that came any other way is decideSpot's. In practice it is a
// keeper refill for a changeover's incoming claim that outlived the cancel. It
// goes back by a plain move to the refill's own source, carrying its part (an
// empty untagged), one per bin (none while a live return from the spot
// exists), only on this line's keep-staged spot. Under the cell's prime lock,
// with a wait: a refill lands from Core's confirm on the messaging goroutine,
// never inside a section that holds a cell's lock.
func (e *Engine) returnUnwantedLanding(ctx *orderCompletionCtx) {
	o := ctx.order
	keeper := ctx.SpotClaim()
	if landingWanted(keeper, o) {
		return
	}
	active := ctx.Claim()
	if !keptSpot(keeper, o.DeliveryNode) && !keptSpot(active, o.DeliveryNode) {
		return
	}
	mu := e.primeNodeLock(&processes.NodeClaim{CoreNodeName: ctx.node.CoreNodeName})
	mu.Lock()
	defer mu.Unlock()
	rows, err := e.db.ListActiveOrdersByProcessNode(ctx.node.ID)
	if err != nil {
		e.logFn("keep-staged: node %s: read the line's orders before returning a landed refill: %v", ctx.node.Name, err)
		return
	}
	if spotLeaving(rows, o.DeliveryNode, ctx.node.CoreNodeName) > 0 {
		return // already going back
	}
	carried := o.PayloadCode
	if o.RetrieveEmpty {
		carried = ""
	}
	// The bin the refill delivered, when Core told the station which one.
	var binID int64
	if o.BinID != nil {
		binID = *o.BinID
	}
	e.logFn("keep-staged: node %s: refill %d landed %s on %s, which is not kept for it — sent back to %s",
		ctx.node.Name, o.ID, o.PayloadCode, o.DeliveryNode, o.SourceNode)
	e.returnSpare(ctx.node, o.DeliveryNode, o.SourceNode, carried, binID, ordermgr.NoDemand())
}

// landingWanted reports whether claim keeps the refill's spot for its part and
// role.
func landingWanted(c *processes.NodeClaim, o *domain.Order) bool {
	return keptSpot(c, o.DeliveryNode) && o.PayloadCode == c.PayloadCode && o.RetrieveEmpty == carriesEmpty(c)
}

// keptSpot reports whether claim keeps a spare on spot.
func keptSpot(c *processes.NodeClaim, spot string) bool {
	return spot != "" && spotNode(c) == spot
}
