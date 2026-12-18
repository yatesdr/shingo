package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"

	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// guardNoActiveSwap refuses to dispatch a new swap cycle on a node while its
// runtime slots (ActiveOrderID, StagedOrderID) still reference a non-terminal
// order: another swap is in motion locally, and a second would race it. It
// reads only the Edge's own orders, never Core telemetry, so a Core anomaly
// (stale bin telemetry, a manual move not yet synced) cannot shut the line;
// stuck bins surface as the multi_bin_at_non_storage_node anomaly. hasActiveSwap
// tells a live cycle from historical pointers to terminal orders, which fall
// through.
func (e *Engine) guardNoActiveSwap(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) error {
	if claim == nil {
		return nil // caller already short-circuited on claim==nil; defense.
	}
	if hasActiveSwap(e, runtime) {
		return fmt.Errorf("node %s: a swap is already in progress — wait for the current cycle to complete or abort it before requesting more material", node.Name)
	}
	return nil
}

// guardLineRequest is what every request button of both roles asks of its line
// first (the material request, the produce request and the empty-bin request,
// from the operator or the level keeper), under the cell's lock and before Core
// is asked, so a refusal costs no round trip. It returns the paired positions
// of a press a bin is already coming to. One live swap per line, in every swap
// mode (a sequential backfill is the release's, not a request's). One bin coming
// to a line at a time, from any process node sharing the core node; a delivered
// bin is on the line and the request builds the swap that lifts it. Dependent
// positions are asked by what is placing there (PlacingAt), not delivery_node.
// Loaders are exempt. It fails closed on a read error.
// PIN: TestOneLiveSwap_SecondRequestIsRefused, TestLevelSweep_AnotherStationsBinOnItsWayAsksForNothing, TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing, TestConsumeDowngrade_LoaderWindowIsExempt
func (e *Engine) guardLineRequest(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) (map[string]bool, error) {
	if claim == nil || claim.IsLoaderNode() {
		return nil, nil
	}
	if err := e.guardNoActiveSwap(node, runtime, claim); err != nil {
		return nil, err
	}
	rows, err := e.db.ListActiveOrdersByDeliveryNodeSet([]string{claim.CoreNodeName})
	if err != nil {
		return nil, fmt.Errorf("node %s: cannot tell whether a bin is already on its way (%w) — the next request will re-ask",
			node.Name, err)
	}
	// A complex leg counts by its delivery_node too: the Edge's builders set it,
	// and Core's word rewrites it to the plan's last set-down when Core changes
	// the route. The stored DDL's comment calling it display-only is stale.
	for i := range rows {
		o := &rows[i]
		if o.DeliveryNode != claim.CoreNodeName || o.Departed || o.Status == orders.StatusDelivered {
			continue
		}
		log.Printf("[request] node %s: order %d (%s, %s) is already bringing a bin to %s — refusing the request",
			node.Name, o.ID, o.OrderType, o.Status, claim.CoreNodeName)
		return nil, fmt.Errorf("node %s: order %d is already bringing a bin to %s — wait for it to land",
			node.Name, o.ID, claim.CoreNodeName)
	}
	dependent := claim.DependentPositions()
	if len(dependent) == 0 {
		return nil, nil
	}
	placing, err := e.db.LiveOrderPlacing(dependent...)
	if err != nil {
		return nil, fmt.Errorf("node %s: cannot tell whether a bin is already on its way to %v (%w) — the next request will re-ask",
			node.Name, dependent, err)
	}
	inbound := make(map[string]bool, len(dependent))
	for _, pos := range dependent {
		inbound[pos] = placing[pos] != storeorders.PlacingNone
	}
	return inbound, nil
}

// gateLineRows is the vacant-line gate, the same for both roles, over one read
// of the line's own rows; only a plan that brings a bin to a vacant line pays
// the read. It refuses while this position is mid-cycle: between a swap's lift
// and its set-down the position holds no bin and already has one coming, so
// Core's "no bin" is not "vacant". It reads the order rows of this process node
// (orders.process_node_id), not the slot pointers, which a changeover cancel can
// nil mid-swap and a single_robot swap never sets here. Loaders are exempt. It
// fails closed. Its releaser is the blocking order going terminal, for the
// operator's own request too: a stuck cell is cleared by ending that order.
// PIN: TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight, TestConsumeDowngrade_LoaderWindowIsExempt
func (e *Engine) gateLineRows(node *processes.Node, claim *processes.NodeClaim, vacant bool) error {
	if !vacant || claim.IsLoaderNode() {
		return nil
	}
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		log.Printf("[request] node %s: could not read its in-flight orders (%v) — refusing the request", node.Name, err)
		return fmt.Errorf("node %s: cannot tell what is on its way to it (%w) — the next request will re-ask", node.Name, err)
	}
	return positionWorkedBy(node, claim, rows)
}

// positionWorkedBy is gateLineRows' refusal over the line's own rows.
func positionWorkedBy(node *processes.Node, claim *processes.NodeClaim, rows []domain.Order) error {
	// The durable-row twin of the slot check, with the same answer: the
	// query is status NOT IN (terminal), and orderWorksTheCell drops a
	// departed leg (leg_departure.go). A carrier coming to another position
	// (comingToAnotherPosition: the keep-staged spot, an index press's back)
	// is excused: it never touches the line.
	var active []domain.Order
	for _, o := range rows {
		if worksTheCell(&o, claim) {
			active = append(active, o)
		}
	}
	if len(active) == 0 {
		return nil
	}
	// Oldest first (the query orders by created_at), so the sentence names the
	// order the cell has been waiting on rather than whichever one sorted last.
	o := active[0]
	log.Printf("[request-material] node %s reads empty but order %d (%s, %s) is still working this position — "+
		"refusing the simple-delivery downgrade", node.Name, o.ID, o.OrderType, o.Status)
	return fmt.Errorf("node %s: order %d is still working this position — a bin is already on its way; wait for it to land",
		node.Name, o.ID)
}

// ChangeoverArmedError is returned by guardChangeover when a material request
// is refused because a changeover is armed on the node's process. It
// carries the process id and both style names so the HTTP handler can offer the
// operator an inline exit — abandon the changeover, and the same request then
// proceeds — instead of a dead-end refusal. Error() builds the
// operator-facing sentence from those fields, so the value is fully
// constructible (handlers/tests) without a hidden message.
type ChangeoverArmedError struct {
	ProcessID     int64
	ToStyleName   string
	OutgoingStyle string
}

func (e *ChangeoverArmedError) Error() string {
	return fmt.Sprintf("A changeover to %s is armed on this process — cancel it to request %s material.",
		e.ToStyleName, e.OutgoingStyle)
}

// styleName resolves a style id to its display name for operator-facing
// messages, falling back to a stable "style <id>" label when the lookup fails
// or the row has no name — a refusal message must never blank out mid-sentence.
func (e *Engine) styleName(id int64) string {
	if s, err := e.db.GetStyle(id); err == nil && s != nil && s.Name != "" {
		return s.Name
	}
	return fmt.Sprintf("style %d", id)
}

// The one changeover gate's refusals (changeoverHolds), the texts the doors
// have always given.
const (
	holdParticipantLookup = "changeover in progress (participant lookup failed)"
	holdIndexedOver       = "changeover in progress (indexed-over position)"
	holdChangeover        = "changeover in progress"
)

// changeoverHolds is the one changeover gate: whether the open changeover co
// holds a request at node for claim (nil for the sweep's participant gate,
// CanAcceptOrders), and why. Every door asks it (REQUEST and the produce door
// through guardChangeover, under the cell's lock, and the sweep). A loader
// claim is admitted; a failed participant lookup holds (fails closed); an
// indexed-over position holds; the leaving style's claim, or a participant,
// holds unless the changeover changes nothing at the position
// (changesNothingAt); anything else is admitted. On a door call the reads are
// made once (guardReads). The changeover's own orders do not pass the doors.
// PIN: TestPinGate_EveryDoorAnswersAsOne, TestPinGate_AFailedParticipantLookupHoldsTheSweep
func (e *Engine) changeoverHolds(g *guardReads, co *processes.Changeover, node *processes.Node, claim *processes.NodeClaim) (bool, string) {
	if claim != nil && claim.IsLoaderNode() {
		return false, ""
	}
	isParticipant, role, err := g.participant(e)
	if err != nil {
		log.Printf("WARN changeover gate: participant lookup failed for node %s during active changeover %d: %v — failing CLOSED",
			node.CoreNodeName, co.ID, err)
		return true, holdParticipantLookup
	}
	if isParticipant && role == domain.ParticipantRoleIndexedOver {
		return true, holdIndexedOver
	}
	departing := isParticipant
	if claim != nil {
		departing = co.FromStyleID == nil || claim.StyleID == *co.FromStyleID
	}
	if departing && (co.FromStyleID == nil || !e.changesNothingAt(g, co, node)) {
		return true, holdChangeover
	}
	return false, ""
}

// guardChangeover is the request doors' changeover gate (changeoverHolds) on
// a door call's reads (nil reads afresh). The outer changeover read keeps its
// fail-open posture: a read that fails is no changeover, as a transient blip
// must not shut down the line (the changeover machinery has its own
// preflight/cutover gates). Refused with a claim in hand, it is a
// *ChangeoverArmedError, the inline exit the HTTP handler offers (abandon the
// changeover, and the request proceeds). Edge-DB only, no Core round trip.
func (e *Engine) guardChangeover(g *guardReads, node *processes.Node, claim *processes.NodeClaim) error {
	if node == nil {
		return nil
	}
	g = readsFor(g, node)
	co := g.changeover(e)
	if co == nil {
		return nil
	}
	hold, reason := e.changeoverHolds(g, co, node, claim)
	if !hold {
		return nil
	}
	if reason == holdChangeover && claim != nil {
		return &ChangeoverArmedError{
			ProcessID:     node.ProcessID,
			ToStyleName:   e.styleName(co.ToStyleID),
			OutgoingStyle: e.styleName(claim.StyleID),
		}
	}
	return errors.New(reason)
}

// guardCatidMismatch refuses a material request for a line claim when the
// press's live PLC part identity (CATID) is none of the active style's
// part-identity set (its pin, else its parts' catalog CATIDs): a sibling of the
// changeover gate keyed on the part physically on the press. Inert unless both
// sides are known: an empty set never blocks, and no live CATID debounced and
// read within tickIdentityFresh (catidMonitor.liveCATID) fails open, so an
// outage does not refuse relief on the part from before it. Loaders are exempt;
// a position whose claim names the same parts under the live part's style
// (samePartUnder) is supplied. Edge DB and monitor only; never cancels an order.
// PIN: TestGuardCatidMismatch_InertAndBlocking, TestGuardCatidMismatch_NeverFiresWhenExpectedCATIDBlank, TestGuardCatidMismatch_TwoPartMembership, TestGuardCatidMismatch_UnreadableTagIsInert
func (e *Engine) guardCatidMismatch(node *processes.Node, claim *processes.NodeClaim) error {
	return e.guardCatidMismatchIn(nil, node, claim)
}

// guardCatidMismatchIn is guardCatidMismatch on a door call's reads
// (guardReads; nil reads afresh).
func (e *Engine) guardCatidMismatchIn(g *guardReads, node *processes.Node, claim *processes.NodeClaim) error {
	if node == nil || claim == nil {
		return nil
	}
	if claim.IsLoaderNode() {
		return nil
	}
	if e.catidMon == nil {
		return nil // monitor not started (test fixtures / no PLC) — inert.
	}
	style, err := e.db.GetStyle(claim.StyleID)
	if err != nil || style == nil {
		return nil
	}
	// The style's valid part identities: its produce claims' CATIDs (left/right on
	// a two-position press), or a manual pin. Empty ⇒ inert, never block.
	set := e.styleCATIDSet(style)
	if len(set) == 0 {
		return nil
	}
	live, ok := e.catidMon.liveCATID(node.ProcessID)
	if !ok {
		return nil // no debounced observation yet ⇒ fail-open.
	}
	// The live part must be ONE OF the style's parts — whichever side the press is
	// reporting. It only blocks when the live part belongs to none of them.
	if !catidSetHas(set, live) && !e.sameUnderTheLivePart(readsFor(g, node), node, claim.StyleID, live) {
		return fmt.Errorf("The process reports CATID %s; active style is %s (runs CATID %s) — the wrong part is on the process. %s",
			live, style.Name, formatCATIDSet(set), e.catidResolutionHint(node.ProcessID))
	}
	return nil
}

// changesNothingAt reports whether the open changeover co changes nothing at
// node, on a door call's reads (guardReads): the outgoing and incoming styles'
// claims there name the same parts, and the changeover's task there is
// "unchanged" (a same-part position the incoming claim evacuates keeps the
// guard). Every diff mints a task row, the unchanged ones included
// (planChangeover), so a position with no task is one whose claims changed
// after the changeover was planned: absent reads as a change. A
// read that fails reads as a change, and both are logged: they turn a request
// away.
func (e *Engine) changesNothingAt(g *guardReads, co *processes.Changeover, node *processes.Node) bool {
	if !e.samePartUnder(g, node, *co.FromStyleID, co.ToStyleID) {
		return false
	}
	task, err := g.taskAt(e, co)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && task == nil):
		log.Printf("changeover guard: changeover %d has no task at %s — its claims changed after it was planned; read as a change",
			co.ID, node.Name)
		return false
	case err != nil:
		log.Printf("changeover guard: read changeover %d's task at %s: %v — read as a change", co.ID, node.Name, err)
		return false
	}
	return task.Situation == string(SituationUnchanged)
}

// sameUnderTheLivePart reports whether node's claim names the same parts
// under every style whose set holds the live CATID as under styleID; false
// when no style's does.
func (e *Engine) sameUnderTheLivePart(g *guardReads, node *processes.Node, styleID int64, live string) bool {
	matches := e.stylesForCATID(node.ProcessID, live)
	if len(matches) == 0 {
		return false
	}
	for _, m := range matches {
		if !e.samePartUnder(g, node, styleID, m.ID) {
			return false
		}
	}
	return true
}

// samePartUnder reports whether node's claims under styles a and b name the
// same parts, on a door call's reads (the process read once, each pair of
// styles' claims once): each style claims the node exactly (claims.Resolve,
// ExactStyle) and their AllowedPayloads() hold the same codes. A read that
// fails, or a claim that names no part, is not the same part; a failed read is
// logged.
func (e *Engine) samePartUnder(g *guardReads, node *processes.Node, a, b int64) bool {
	key := [2]int64{min(a, b), max(a, b)}
	if v, ok := g.pairs[key]; ok {
		return v
	}
	v := e.readSamePart(g, node, a, b)
	if g.pairs == nil {
		g.pairs = map[[2]int64]bool{}
	}
	g.pairs[key] = v
	return v
}

func (e *Engine) readSamePart(g *guardReads, node *processes.Node, a, b int64) bool {
	proc, err := g.process(e)
	if err != nil || proc == nil {
		log.Printf("changeover guard: read process %d for %s: %v — not the same part", node.ProcessID, node.Name, err)
		return false
	}
	claims, err := e.db.NodeClaimsForStyles([]int64{a, b})
	if err != nil {
		log.Printf("changeover guard: read styles %d and %d's claims at %s: %v — not the same part", a, b, node.Name, err)
		return false
	}
	x := claims.Resolve(proc, node, store.ExactStyle(a))
	y := claims.Resolve(proc, node, store.ExactStyle(b))
	if x == nil || y == nil {
		return false
	}
	return sameCodes(x.AllowedPayloads(), y.AllowedPayloads())
}

// guardReads is one door call's reads for the guards: the
// process's open changeover row, the node's participant row, the process, each
// pair of styles' claims at the node (samePartUnder) and the changeover's task
// there — each read once however many guards ask: the changeover gate at the
// sweep and at the request (changeoverHolds), A5, and the gate's re-ask under
// the cell's lock. A door makes one (newGuardReads) and passes it down; nil
// reads afresh at each guard, as before. The re-ask under the lock re-reads
// only the changeover row (recheck): the same row keeps the rest, another
// starts over. Not shared across door calls or goroutines.
type guardReads struct {
	node *processes.Node

	coRead bool
	co     *processes.Changeover

	procRead bool
	proc     *processes.Process
	procErr  error

	pairs map[[2]int64]bool

	taskFor int64 // the changeover id the task was read under, 0 for none
	task    *processes.NodeTask
	taskErr error

	partFor  int64 // the changeover id the participant row was read under, 0 for none
	partOf   bool
	partRole string
	partErr  error
}

func newGuardReads(node *processes.Node) *guardReads { return &guardReads{node: node} }

// readsFor is g when it reads for node, else a fresh one.
func readsFor(g *guardReads, node *processes.Node) *guardReads {
	if g == nil || g.node == nil || node == nil || g.node.ID != node.ID {
		return newGuardReads(node)
	}
	return g
}

// changeover is the process's open changeover, nil for none. A read that
// fails reads as none (the guards' fail-open on the outer lookup).
func (g *guardReads) changeover(e *Engine) *processes.Changeover {
	if !g.coRead {
		co, err := e.db.GetActiveProcessChangeover(g.node.ProcessID)
		if err != nil {
			co = nil
		}
		g.co, g.coRead = co, true
	}
	return g.co
}

// recheck re-reads the changeover row, the re-ask under the cell's lock: a
// changeover may have armed while the request waited for the cell. Another
// row than the one read drops what was read against it.
func (g *guardReads) recheck(e *Engine) {
	was := g.co
	g.coRead = false
	if now := g.changeover(e); was == nil || now == nil || was.ID != now.ID {
		g.taskFor, g.task, g.taskErr = 0, nil, nil
		g.partFor, g.partOf, g.partRole, g.partErr = 0, false, "", nil
	}
}

// participant is whether the node takes part in the open changeover, and its
// role (task, indexed-over), read once per changeover for the door call.
func (g *guardReads) participant(e *Engine) (bool, string, error) {
	co := g.changeover(e)
	if co == nil {
		return false, "", nil
	}
	if g.partFor != co.ID {
		g.partOf, g.partRole, g.partErr = e.db.IsChangeoverParticipant(g.node.ProcessID, g.node.CoreNodeName)
		g.partFor = co.ID
	}
	return g.partOf, g.partRole, g.partErr
}

func (g *guardReads) process(e *Engine) (*processes.Process, error) {
	if !g.procRead {
		g.proc, g.procErr = e.db.GetProcess(g.node.ProcessID)
		g.procRead = true
	}
	return g.proc, g.procErr
}

func (g *guardReads) taskAt(e *Engine, co *processes.Changeover) (*processes.NodeTask, error) {
	if g.taskFor != co.ID {
		g.task, g.taskErr = e.db.GetChangeoverNodeTaskByNode(co.ID, g.node.ID)
		g.taskFor = co.ID
	}
	return g.task, g.taskErr
}

// sameCodes reports whether two part lists hold the same codes, neither empty.
func sameCodes(x, y []string) bool {
	if len(x) == 0 || len(y) == 0 {
		return false
	}
	xs, ys := map[string]bool{}, map[string]bool{}
	for _, c := range x {
		xs[c] = true
	}
	for _, c := range y {
		ys[c] = true
	}
	return maps.Equal(xs, ys)
}

// catidResolutionHint tells the operator where the fix for a CATID mismatch is
// coming from, keyed to the process's auto-arm mode: on `auto` the monitor
// presses CUTOVER on a changeover already started once the new part settles,
// and starts none; on `prompt` the operator gets a changeover prompt on the
// station; otherwise (`off`) they start one. PIN:
// TestCatidResolutionHint_SaysWhatEachModeDoes. Read-only and fail-soft — an unknown/blank mode reads
// as the default (auto), so the refusal always points somewhere.
func (e *Engine) catidResolutionHint(processID int64) string {
	mode := domain.ChangeoverAutoArmAuto
	if proc, err := e.db.GetProcess(processID); err == nil && proc != nil {
		mode = domain.NormalizeChangeoverAutoArm(proc.ChangeoverAutoArm)
	}
	switch mode {
	case domain.ChangeoverAutoArmPrompt:
		return "use the changeover prompt on this station, or start a changeover to the matching style"
	case domain.ChangeoverAutoArmOff:
		return "start a changeover to the matching style"
	default:
		return "start a changeover to the matching style; the automatic arm presses CUTOVER on a changeover already started once the part settles"
	}
}

// hasActiveSwap reports whether the runtime slots reference any order that is
// still working this cell. Pure Edge-DB check — no Core round-trip.
//
// It asks orderWorksTheCell, the same predicate CanAcceptOrders and
// the vacant-line gate's rows (gateLineRows) ask, so the three cannot disagree about
// whether a cell is busy. A departed leg — a robot driving a bin to the
// supermarket — is live but is not the cell's.
func hasActiveSwap(e *Engine, runtime *processes.RuntimeState) bool {
	if runtime == nil {
		return false
	}
	for _, oidPtr := range []*int64{runtime.ActiveOrderID, runtime.StagedOrderID} {
		if oidPtr == nil {
			continue
		}
		o, err := e.db.GetOrder(*oidPtr)
		if err != nil || o == nil {
			continue
		}
		if orderWorksTheCell(o) {
			return true
		}
	}
	return false
}
