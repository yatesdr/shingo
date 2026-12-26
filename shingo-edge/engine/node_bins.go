package engine

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// node_bins.go is the Edge's half of the node-bins feed (protocol.FeedBins):
// the bins at the nodes this Edge's operator stations draw. The Edge owns the
// feed's scope: it publishes its watch list, the owned map's bins.watch family
// (owned.go), built from the plant (StationService.WatchedBinNodes) and widened
// by watchAlso, and Core serves the rows for those names. The list goes on the
// direct path, not the outbox: the next ack heals a lost publish. The copy is
// memory only (feedRows gives it no feed_copy row). Screens draw from it by the
// display rule (CurrentAt); decisions read it under the decision rule
// (BinsActable, through binsForDecision and binsRowAt), each failing closed. A
// loader's carriers are not decided from it: Core counts and places them.

// binWatchKey is the resend guard's key for the watch list.
const binWatchKey = "bins.watch"

// nodeBinsCopy is the held snapshot, indexed for the readers and for the
// change event.
type nodeBinsCopy struct {
	snap   protocol.NodeBinsSnapshot
	rows   map[string]protocol.NodeBinsRow
	assign map[string]protocol.NodeBinsAssignment
	wants  map[string][]protocol.NodeBinsWant
}

func indexNodeBins(snap protocol.NodeBinsSnapshot) *nodeBinsCopy {
	c := &nodeBinsCopy{
		snap:   snap,
		rows:   make(map[string]protocol.NodeBinsRow, len(snap.Rows)),
		assign: map[string]protocol.NodeBinsAssignment{},
		wants:  make(map[string][]protocol.NodeBinsWant, len(snap.Groups)),
	}
	for _, r := range snap.Rows {
		c.rows[r.Node] = r
	}
	for _, g := range snap.Groups {
		c.wants[g.Group] = g.Wants
		for _, a := range g.Assignments {
			c.assign[a.Node] = a
		}
	}
	return c
}

// changedSince names the nodes whose row or assignment differs from old, and
// the groups whose wants differ, each sorted. Everything is new against nil.
func (c *nodeBinsCopy) changedSince(old *nodeBinsCopy) (nodes, groups []string) {
	if old == nil {
		old = indexNodeBins(protocol.NodeBinsSnapshot{})
	}
	seen := map[string]bool{}
	for _, m := range []map[string]bool{nameSet(c.rows), nameSet(old.rows), nameSet(c.assign), nameSet(old.assign)} {
		for n := range m {
			if seen[n] {
				continue
			}
			seen[n] = true
			r, hadRow := old.rows[n]
			nr, hasRow := c.rows[n]
			a, hadA := old.assign[n]
			na, hasA := c.assign[n]
			if hadRow != hasRow || hadA != hasA || !reflect.DeepEqual(r, nr) || !reflect.DeepEqual(a, na) {
				nodes = append(nodes, n)
			}
		}
	}
	for g := range nameSet(c.wants) {
		if w, ok := old.wants[g]; !ok || !reflect.DeepEqual(w, c.wants[g]) {
			groups = append(groups, g)
		}
	}
	for g := range nameSet(old.wants) {
		if _, ok := c.wants[g]; !ok {
			groups = append(groups, g)
		}
	}
	sort.Strings(nodes)
	sort.Strings(groups)
	return nodes, groups
}

func nameSet[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// ApplyNodeBinsSnapshot takes a snapshot Core sent on bins.snapshot. The copy
// readers see is replaced, then the digest is held — only after the apply, so
// a snapshot that could not be applied leaves the old digest quoted and Core
// sends again. A snapshot that changed something fires EventNodeBinsUpdated
// naming what, and the seats at those nodes are compared for the seat repair
// (recordSeats: two reads); an identical re-send only moves the received time.
// Then each seat repair difference an ack left owed a confirmation takes it
// (confirmAckedSeatWatches: memory). The list digest it answers is Core
// holding that watch list (heldByCore). Nothing is written to SQLite (PIN:
// TestNodeBins_NoSQLiteWrite) but a held cart's higher generation, which the
// compare adopts (adoptCopyEpochs).
func (e *Engine) ApplyNodeBinsSnapshot(snap protocol.NodeBinsSnapshot) error {
	if snap.Digest == "" {
		return fmt.Errorf("node-bins snapshot carries no digest")
	}
	next := indexNodeBins(snap)
	nodes, groups := next.changedSince(e.nodeBins.Load())
	e.nodeBins.Store(next)
	e.holdFeed(protocol.FeedBins, snap.Digest, "")
	if snap.ListDigest != "" {
		e.heldByCore(binWatchKey, snap.ListDigest)
	}
	if len(nodes) > 0 || len(groups) > 0 {
		e.Events.Emit(Event{
			Type:      EventNodeBinsUpdated,
			Timestamp: clock.Now(),
			Payload:   NodeBinsUpdatedEvent{Nodes: nodes, Groups: groups},
		})
	}
	if len(nodes) > 0 {
		changed := make(map[string]bool, len(nodes))
		for _, n := range nodes {
			changed[n] = true
		}
		e.recordSeats(func(n *processes.Node) bool { return changed[n.CoreNodeName] })
	}
	e.confirmAckedSeatWatches()
	e.lookAtSign()
	return nil
}

// ApplyNodeBinsRows writes the rows Core answered a refused write with into
// the held copy, before the refusal's sentence is shown, so the tile redraws
// Core's row and not the one the write assumed. Each row replaces the row of
// the same name; a name the copy does not hold is not added (the copy answers
// the watch list, and the next snapshot is the list's). The copy keeps its
// digest: it still names the snapshot Core sent, so the next heartbeat
// compare fetches Core's current one. Fires EventNodeBinsUpdated for the
// nodes whose row changed. With no copy held the rows are dropped: there is
// nothing to patch. A snapshot applied meanwhile wins and the rows are dropped
// (it is the newer). Nothing is written to SQLite.
func (e *Engine) ApplyNodeBinsRows(rows []protocol.NodeBinsRow) {
	if len(rows) == 0 {
		return
	}
	old := e.nodeBins.Load()
	if old == nil {
		return
	}
	byName := make(map[string]protocol.NodeBinsRow, len(rows))
	for _, r := range rows {
		byName[r.Node] = r
	}
	snap := old.snap
	snap.Rows = make([]protocol.NodeBinsRow, len(old.snap.Rows))
	for i, r := range old.snap.Rows {
		if nr, ok := byName[r.Node]; ok {
			r = nr
		}
		snap.Rows[i] = r
	}
	next := indexNodeBins(snap)
	nodes, _ := next.changedSince(old)
	if len(nodes) == 0 || !e.nodeBins.CompareAndSwap(old, next) {
		return
	}
	e.Events.Emit(Event{
		Type:      EventNodeBinsUpdated,
		Timestamp: clock.Now(),
		Payload:   NodeBinsUpdatedEvent{Nodes: nodes},
	})
}

// refused applies the rows a refusal from Core carries (a *CoreRefusal) to the
// bins copy, then hands the error back unchanged for the caller to show.
func (e *Engine) refused(err error) error {
	var r *CoreRefusal
	if errors.As(err, &r) {
		e.ApplyNodeBinsRows(r.Rows)
	}
	return err
}

// NodeBinsState is the node-bins copy as this Edge holds it.
type NodeBinsState struct {
	// Rows are the held rows by node name; Groups the held group lines.
	Rows   map[string]protocol.NodeBinsRow
	Groups []protocol.NodeBinsGroup
	// ReceivedAt is when the held copy arrived; ConfirmedAt when a heartbeat
	// ack last quoted its digest back. Zero when never.
	ReceivedAt  time.Time
	ConfirmedAt time.Time
	// Held is false until a snapshot has been applied.
	Held bool
	// Why is the decision rule's reason the doors would refuse on the copy
	// now (Actable), "" when they may decide from it; Acked is
	// whether this process has taken an ack from Core. The station's sign
	// reads both (www stampStationBins), so it follows the doors.
	Why   string
	Acked bool
	// Presses is what a tile says of the last press at its node, by node
	// (RequestsAt for the requests); ManualRequests what the manual order's form
	// says of the requests made from it.
	Presses        map[string]*domain.TilePress
	ManualRequests []domain.TilePress
}

// Reading is the one reading of the copy that the station's sign and page
// (www binsKnownOf) and the sim operator share: known once a copy is held and
// this process has taken an ack from Core, waiting while the doors would
// refuse on it (Why). PIN: TestLocalNodeBins_TheSignReadsTheDoorsRule
func (s NodeBinsState) Reading() (known, waiting bool) {
	known = s.Held && s.Acked
	return known, known && s.Why != ""
}

// LocalNodeBins is the node-bins copy as this Edge holds it, with its times,
// whether anything is held, and the decision rule's answer for it. Read-only,
// and nothing is withheld for age: a screen shows the time beside the value.
// PIN: TestLocalNodeBins_TheSignReadsTheDoorsRule
func (e *Engine) LocalNodeBins() NodeBinsState {
	_, why := e.actableCopy()
	e.feeds.mu.Lock()
	st := NodeBinsState{Why: why, Acked: !e.feeds.lastAck.IsZero()}
	e.feeds.mu.Unlock()
	st.Presses, st.ManualRequests = e.tilePresses(), e.manualRequests()
	c := e.nodeBins.Load()
	if c == nil {
		return st
	}
	st.Rows, st.Groups, st.Held = c.rows, c.snap.Groups, true
	st.ReceivedAt, st.ConfirmedAt = e.FeedTimes(protocol.FeedBins)
	return st
}

// heldBinsRow is the bins copy's row for node as held, whatever its age, for
// words a screen shows; a decision reads binsRowAt.
func (e *Engine) heldBinsRow(node string) (protocol.NodeBinsRow, bool) {
	c := e.nodeBins.Load()
	if c == nil {
		return protocol.NodeBinsRow{}, false
	}
	r, ok := c.rows[node]
	return r, ok
}

// lookAtSign nudges the boards when the bins sign (Reading) no longer reads
// what they were last told: an ack or a snapshot turned it, or the last ack
// aged past ActableAckWithin, which nothing announces and the release worker's
// floor finds (startIntentWorker). Memory only.
// PIN: TestLocalNodeBins_TheSignReadsTheDoorsRule
func (e *Engine) lookAtSign() {
	var now signSaid
	now.known, now.waiting = e.LocalNodeBins().Reading()
	e.feeds.mu.Lock()
	moved := e.feeds.sign != now
	e.feeds.sign = now
	e.feeds.mu.Unlock()
	if moved {
		e.nudgeBoards()
	}
}

// signSaid is the bins sign's reading as the boards were last told it.
type signSaid struct{ known, waiting bool }

// The watch list is the owned map's bins.watch family (owned.go): one member,
// the list, at BinWatchDigest of it, and no member while this Edge watches
// none (protocol.OwnedSingleton). Core answers it in the ack's owned map.

// binWatchChanged runs when the stations' bin lists were rebuilt to a
// different set of names: the family is rebuilt and, while Core serves it,
// the list goes at once; before any ack serves it (a restarted Edge, whose
// node list moves the list before Core's first ack), on that ack
// (ownedChanged).
func (e *Engine) binWatchChanged() {
	e.ownedChanged(protocol.OwnedBinWatch)
}

// watchAlso puts on the watch list each of names it does not hold, and when
// one was added publishes the list at once (binWatchChanged); Core answers a
// list with its snapshot (HandleBinWatch), so a read after that answer holds
// a row for each. No statement of its own (the plant's list it reads is the
// held one, heldBinNodes), and no call but that publish.
//
// It is for a name no rebuild of the station lists can add: they are built
// from the process nodes and the stored claims' places, so a node only an
// unsaved draft names (a running style's new staging) is never on them, and a
// decision that waits for its row would wait for ever.
// PIN: TestRunningMove_AStagingNoClaimNamesIsWatchedSoTheRetrySaves
func (e *Engine) watchAlso(names ...string) {
	own := e.binWatchNames()
	var add []string
	for _, n := range names {
		if n != "" && !slices.Contains(own, n) && !slices.Contains(add, n) {
			add = append(add, n)
		}
	}
	if len(add) == 0 {
		return
	}
	e.binWatchAsked.mu.Lock()
	next := slices.Concat(e.binWatchAsked.names, add)
	slices.Sort(next)
	e.binWatchAsked.names = slices.Compact(next)
	e.binWatchAsked.mu.Unlock()
	e.binWatchChanged()
}

// binWatchList is this Edge's watch list (binWatchNames) and its digest; ok
// false when the digest cannot be computed (logged). Read by the bins family's
// build and by the decision rule (actableCopy), never by a heartbeat or an
// ack (PIN: TestOwned_EveryOwnedDigestIsInABuildOrASend).
func (e *Engine) binWatchList() (nodes []string, digest string, ok bool) {
	nodes = e.binWatchNames()
	digest, err := protocol.BinWatchDigest(nodes)
	if err != nil {
		e.logFn("feeds: bins watch digest: %v", err)
		return nil, "", false
	}
	return nodes, digest, true
}

// binWatchNames is the watch list's names, never nil: the plant's
// (binWatchSource) and the names a running style's save asked about
// (watchAlso), sorted and each once when any was asked. No digest: watchAlso
// reads the names alone.
func (e *Engine) binWatchNames() []string {
	var nodes []string
	if e.binWatchSource != nil {
		nodes = e.binWatchSource()
	}
	e.binWatchAsked.mu.Lock()
	asked := e.binWatchAsked.names
	e.binWatchAsked.mu.Unlock()
	if len(asked) > 0 {
		nodes = slices.Concat(nodes, asked)
		slices.Sort(nodes)
		nodes = slices.Compact(nodes)
	}
	if nodes == nil {
		nodes = []string{}
	}
	return nodes
}

// buildBinWatchFamily is the bins family's build: the list, kept to send.
func buildBinWatchFamily(e *Engine) (ownedBuild, bool) {
	nodes, digest, ok := e.binWatchList()
	if !ok {
		return ownedBuild{}, false
	}
	return ownedBuild{members: protocol.OwnedSingleton(digest, len(nodes) == 0), raw: digest, value: nodes}, true
}

// heldWatchList is the list a build kept, never nil.
func heldWatchList(h ownedHeld) []string {
	if nodes, _ := h.value.([]string); nodes != nil {
		return nodes
	}
	return []string{}
}

// PublishBinWatchAtBoot sends the watch list in the heartbeater's boot burst,
// beside the register and the node-list and catalog requests, so a restarted
// Edge has its bins one round trip after it starts instead of one heartbeat
// later (Core answers a list with its snapshot at once, HandleBinWatch). It
// goes before any ack, so before this Edge knows whether Core serves the feed:
// an older Core drops the subject as one it does not handle. A send that went
// is recorded under the resend guard, so the first ack's own publish of the
// same list is held back while this one is in flight; a failed send records
// nothing, and the first ack asks as it always has. PIN:
// TestBinWatch_PublishedAtBoot.
func (e *Engine) PublishBinWatchAtBoot(publish func(*protocol.BinWatchList) error) {
	row, _ := ownedRowOf(protocol.OwnedBinWatch)
	h := e.buildOwned(row)
	if !h.ok || publish == nil {
		return
	}
	nodes := heldWatchList(h)
	if err := publish(&protocol.BinWatchList{Digest: h.raw, Nodes: nodes}); err != nil {
		e.logFn("feeds: publish bins watch at boot (%d nodes): %v — the first ack asks again", len(nodes), err)
		return
	}
	e.sendDue(binWatchKey, h.raw, "")
}

// sendBinWatchMember sends the list the family holds (the empty list when this
// Edge watches none) to a Core quoting quoted, through the resend guard.
func sendBinWatchMember(e *Engine, h ownedHeld, _, quoted string) bool {
	send := loaded(&e.sendFn)
	if send == nil {
		return true
	}
	if !e.sendDue(binWatchKey, h.raw, quoted) {
		return true
	}
	nodes := heldWatchList(h)
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectBinsWatch,
		protocol.Address{Role: protocol.RoleEdge, Station: e.cfg.StationID()},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.BinWatchList{Digest: h.raw, Nodes: nodes},
	)
	if err != nil {
		e.logFn("feeds: build bins watch: %v", err)
		return true
	}
	if err := send(env); err != nil {
		e.logFn("feeds: publish bins watch (%d nodes): %v — the next ack asks again", len(nodes), err)
	}
	return true
}

// BinsActable is Actable for this Edge's bins copy: whether a decision may be
// taken from it now, and why not. Every decision site reads it first, through
// binsForDecision and binsRowAt.
func (e *Engine) BinsActable() (ok bool, why string) {
	_, why = e.actableCopy()
	return why == "", why
}

// actableCopy is the held copy when it may be decided from, else nil and
// Actable's reason: the copy the rule judged, so a reader cannot judge one
// snapshot and read the next.
func (e *Engine) actableCopy() (*nodeBinsCopy, string) {
	c := e.nodeBins.Load()
	_, ownList, listOK := e.binWatchList()
	if !listOK {
		return nil, NotActableOtherList
	}
	e.feeds.mu.Lock()
	var received, confirmed time.Time
	if h := e.feeds.held[protocol.FeedBins]; h != nil {
		received, confirmed = h.receivedAt, h.confirmedAt
	}
	lastAck, now := e.feeds.lastAck, e.feeds.clock()
	e.feeds.mu.Unlock()
	copyList := ""
	if c != nil {
		copyList = c.snap.ListDigest
	}
	if ok, why := Actable(c != nil, copyList, ownList, received, confirmed, lastAck, now); !ok {
		return nil, why
	}
	return c, ""
}

// NotActableUnwatched is binsRowAt's reason for a name the copy holds no row
// for: it is not on this Edge's watch list, so Core was never asked about it.
const NotActableUnwatched = "not on the watch list"

// BinsNotCurrent is the one refusal of an act this Edge cannot decide until it
// hears Core, having changed nothing: the bins copy cannot answer for Node now
// (Why is Actable's reason, or NotActableUnwatched), or, Node empty, Core has
// not answered this Edge since it started. Act, given, is what was refused in
// the operator's words ("cannot start changeover"). A station shows its
// sentence as a notice (www writeRefusal), the sim operator waits it out
// (WaitsOnCore), and an unattended pass logs it with Why and skips. Nothing was
// sent or held, so its sentence says Core has not answered and nothing was
// done, not that anything waits, and asks for no second press.
// PIN: TestWaitsOnCore_TheRefusalsThatEndWhenCoreAnswers
type BinsNotCurrent struct {
	Act  string
	Node string
	Why  string
}

// nothingWasDone ends the sentence of an act refused because Core has not
// answered, with nothing sent that Core could still act on.
const nothingWasDone = ", nothing was done"

func (err *BinsNotCurrent) Error() string {
	said := "Core has not answered"
	if err.Node != "" {
		said += " for " + err.Node
	}
	said += nothingWasDone
	if err.Act == "" {
		return said
	}
	return err.Act + " — " + said
}

// WaitsOnCore reports whether err is a refusal that ends when Core answers:
// this Edge has not heard Core well enough to decide (*BinsNotCurrent), or it
// asked and the answer has not come (ErrAskPending). A refusal it does not
// name asks something of a person. The sim operator reads it for its START
// (simOperator.pressStart). PIN: TestWaitsOnCore_TheRefusalsThatEndWhenCoreAnswers
func WaitsOnCore(err error) bool {
	var nc *BinsNotCurrent
	return errors.As(err, &nc) || errors.Is(err, ErrAskPending)
}

// binsWhy is the reason a BinsNotCurrent carries, for a log line; any other
// error's text.
func binsWhy(err error) string {
	var nc *BinsNotCurrent
	if errors.As(err, &nc) {
		return nc.Why
	}
	return err.Error()
}

// binsForDecision is the bins copy's rows for a decision about names, by
// name, when the copy may be decided from (BinsActable); a *BinsNotCurrent
// naming the first name otherwise. A name with no row is absent from the map,
// and each caller should read it as its own fail-closed answer, not as empty;
// an unknown name is present, State unknown and Occupied false. Memory only,
// but for a miss: a claim edit moves no generation the station lists are keyed
// on, so on a non-blank name with no row the lists are dropped and rebuilt now
// (two statements), and a new place goes on the list at once. A place only an
// unsaved draft names is added by the save itself (runningMoveOccupancy,
// watchAlso).
func (e *Engine) binsForDecision(names ...string) (map[string]protocol.NodeBinsRow, error) {
	c, why := e.actableCopy()
	if c == nil {
		node := ""
		if len(names) > 0 {
			node = names[0]
		}
		return nil, &BinsNotCurrent{Node: node, Why: why}
	}
	out := make(map[string]protocol.NodeBinsRow, len(names))
	missed := false
	for _, n := range names {
		if r, ok := c.rows[n]; ok {
			out[n] = r
		} else if n != "" {
			missed = true
		}
	}
	if missed && e.stationService != nil {
		e.stationService.InvalidateBinNodes()
		e.stationService.WatchedBinNodes()
	}
	return out, nil
}

// binsRowAt is binsForDecision for one node, with a name the copy holds no
// row for refused as well (NotActableUnwatched).
func (e *Engine) binsRowAt(node string) (protocol.NodeBinsRow, error) {
	rows, err := e.binsForDecision(node)
	if err != nil {
		return protocol.NodeBinsRow{}, err
	}
	r, ok := rows[node]
	if !ok {
		return protocol.NodeBinsRow{}, &BinsNotCurrent{Node: node, Why: NotActableUnwatched}
	}
	return r, nil
}

// boardBinID is the resident bin the bins copy holds for a node: what the
// station's tile draws while Core serves the feed (www stampStationBins), so
// the carrier the operator saw. 0 with no copy held, no row for the node, or a
// row with no bin: the write then names no bin, as it did before it named one.
func (e *Engine) boardBinID(coreNode string) int64 {
	if r, ok := e.heldBinsRow(coreNode); ok && r.Occupied {
		return r.BinID
	}
	return 0
}

// boardEpoch is the generation of binID as the tile of coreNode draws it: which
// load of the bin a press means. 0, which asserts nothing, when the copy does
// not hold that bin there.
func (e *Engine) boardEpoch(coreNode string, binID int64) int64 {
	if r, ok := e.heldBinsRow(coreNode); ok && r.Occupied && r.BinID == binID {
		return r.Epoch
	}
	return 0
}
