package engine

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/outbox"
	"shingoedge/domain"
	"shingoedge/store"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// press.go — a LOAD, a CLEAR, a PUSH, a count, a home's clear, an UNHOLD or a
// request at a loader, from the tap to Core's answer.
// A press is kept until Core takes it or refuses it. Its outbox row is the only
// record of it: deleted when Core's answer has been applied (pressAnswered),
// read back at boot (adoptPresses). What Core's yes does here runs from the
// answer, by its kind (applyPress), whether or not the tap still waits.
//
// A lost answer is asked for again while Core still holds it (pressesOnAck).
// The screen stops waiting when this Edge's copy shows what was pressed on has
// gone (pressLanded).

// press is one of them. The JSON keys are the ones the requests share, so a row
// read back at boot says what was pressed as the tap did.
type press struct {
	NodeName    string     `json:"node_name"`
	BinID       int64      `json:"bin_id"`
	Epoch       int64      `json:"epoch"`
	PayloadCode string     `json:"payload_code"` // a LOAD's part
	HoldAt      *time.Time `json:"hold_at"`      // the hold an UNHOLD takes off
	Unload      bool       `json:"unload"`       // a CLEAR that takes a held partial off

	// req is a request at a loader, nil for every other press; NodeName is then
	// the window it was made at. made is the orders Core's yes named, as adopt
	// took them; nil adopt is a press read back at boot (applyRequest).
	req   *protocol.LoaderRetrieveRequest
	adopt func(uuid string) *orders.Order
	made  []*orders.Order

	// count is the count of the bin Core has not answered: a COUNT's own, or the
	// one a CLEAR or a PUSH took the place of and brings to Core.
	count *protocol.CarriedCount

	// place is where it was made, and a place takes one press at a time: the
	// window, the held bin, or what a request asks for (requestPlace).
	place    string
	kind     string
	button   string    // the button of one that is an order (order_buttons.go), "" for an ask
	stageTwo bool      // Unload at a stage 2, whose button says more (readStageTwo)
	at       time.Time // when it was pressed
	nodeID   int64     // the process node tapped; 0 for one read back at boot
	// kept: it goes with no expiry, and the tile says it waits. Core checks the
	// load it names (askBook.keeps), and it names one, by bin and generation.
	kept bool
	row  atomic.Int64 // its outbox row; 0 until that is written
	// answered, and refused with Core's sentence when that was no: a refusal is
	// shown at the window until the next press there.
	answered bool
	refused  string
	// said is what the follow-up says to a tap that still waits (TripError).
	said error
}

// pressOf reads an ask's body as the press it is.
func pressOf(kind string, raw json.RawMessage, at time.Time) (*press, error) {
	p := &press{kind: kind, at: at}
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, fmt.Errorf("read the %s press: %w", kind, err)
	}
	p.place = p.NodeName
	switch kind {
	case protocol.AskBinCount:
		if err := json.Unmarshal(raw, &p.count); err != nil {
			return nil, fmt.Errorf("read the %s press: %w", kind, err)
		}
		if made := p.count.PressedAt; made != nil { // its message may be a later one (countAgain)
			p.at = *made
		}
	case protocol.AskBinClear, protocol.AskBinPush:
		var req struct {
			Count *protocol.CarriedCount `json:"count"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("read the count the %s press brings: %w", kind, err)
		}
		p.count = req.Count
	case protocol.AskQualityHold:
		p.place = binPlace(p.BinID)
	case protocol.AskClearHome:
		var req protocol.ClearHomeRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("read the %s press: %w", kind, err)
		}
		p.NodeName, p.place = req.HomeNode, req.HomeNode
	case protocol.AskLoaderRetrieve:
		p.req = &protocol.LoaderRetrieveRequest{}
		if err := json.Unmarshal(raw, p.req); err != nil {
			return nil, fmt.Errorf("read the %s press: %w", kind, err)
		}
		p.NodeName, p.place = p.req.MemberNode, requestPlace(p.req)
	}
	return p, nil
}

// readStageTwo reads whether p was made at a stage 2 off the loaders held, for an
// Unload alone. The caller holds no lock.
func (e *Engine) readStageTwo(p *press) {
	if p.Unload {
		claim := e.synthLoaderClaim(p.NodeName)
		p.stageTwo = claim != nil && claim.TakesBare
	}
}

// namesWhatItSaw reports whether Core can tell from p that what it was pressed
// on has changed since: a request says what was coming, every other the bin and
// its load. One that does not is not kept.
func (p *press) namesWhatItSaw() bool {
	if p.req != nil {
		return p.req.Seen != nil
	}
	return p.BinID != 0 && p.Epoch != 0
}

// coreTakes reports whether Core answers p's kind, and whether p may be kept
// until it does, by the last ack. Before the first ack since this Edge started,
// one press alone is known to be both: an UNHOLD that names its load, which only
// a Core that checks a late one puts on a held row (HeldBinRow.Epoch).
// PIN: TestUnhold_IsTakenBeforeCoresFirstAck, TestPress_BeforeCoresFirstAckNothingIsTaken
func (e *Engine) coreTakes(p *press) (answers, keeps bool) {
	names := protocol.AskIsPress(p.kind) && p.namesWhatItSaw()
	if !e.coreHeard() {
		known := names && p.kind == protocol.AskQualityHold
		return known, known
	}
	return e.CoreAnswers(p.kind), names && e.coreKeepsPresses()
}

// errNotHeardYet refuses the press it names, made before Core's first ack since
// this Edge started: an ErrCoreDoesNotAnswer in the operator's words.
type errNotHeardYet string

func (what errNotHeardYet) Error() string {
	return fmt.Sprintf("%s was not sent: this station has not heard from Core since it started. Press it again when it has.", string(what))
}
func (errNotHeardYet) Unwrap() error { return ErrCoreDoesNotAnswer }

// binPlace is the place of a press made on a bin, wherever the bin stands.
func binPlace(binID int64) string { return fmt.Sprintf("bin %d", binID) }

// shownAt is where the screens say what became of p (tilePresses): its node's
// tile, a request beside the bin's own (requestsAt), or the row of the bin it
// was made on.
func (p *press) shownAt() string {
	if p.req != nil {
		return requestsAt(p.NodeName)
	}
	return cmp.Or(p.NodeName, p.place)
}

// what is the press as the screen names it. A held partial's CLEAR is the
// button of its own panel (operator-render.js confirmUnloadHeld).
// PIN: TestPress_AHeldPartialsClearIsSaidByItsButton
func (p *press) what() string {
	if p.button != "" {
		return p.button
	}
	switch p.kind {
	case protocol.AskBinLoad:
		return "LOAD"
	case protocol.AskBinClear:
		switch {
		case p.stageTwo:
			return "PARTIAL OFF · EMPTY ON"
		case p.Unload:
			return "UNLOAD"
		}
		return "CLEAR"
	case protocol.AskBinPush:
		return "PUSH"
	case protocol.AskQualityHold:
		return "UNHOLD"
	case protocol.AskClearHome:
		return "BIN OFF HOME"
	case protocol.AskLoaderRetrieve:
		return requestWords(p.req)
	default:
		return "COUNT"
	}
}

// waits is the sentence of a press Core has not answered.
func (p *press) waits() string {
	return domain.PressWaits(p.what(), p.at)
}

// PressOut is a press still waiting for Core: the one just made (Sent, and it
// is an ErrAskPending), or an earlier one at the window, for which a new one
// was not taken. The page shows its sentence as a notice, not a refusal.
type PressOut struct {
	Says string
	Sent bool
}

func (p *PressOut) Error() string { return p.Says }

// Advisory marks a press not taken as nothing gone wrong (www writeRefusal).
func (p *PressOut) Advisory() bool { return true }

func (p *PressOut) Is(target error) bool { return p.Sent && target == ErrAskPending }

// askPress sends one press at process node nodeID and waits AskWait for Core's
// answer, which was applied before it comes back. The last press at a window
// wins while the one before has not left the station, and takes it off the
// outbox; once that one has left, a new press is not taken (PressOut) until
// Core answers it. A count stops none: a CLEAR or a PUSH brings it to Core
// (countWaiting), and any other follows it there (queuePress). To a Core that
// does not check a late press it goes as a question does, for AskTTL.
// adopt is a request's (press.adopt), none for any other.
// PIN: TestPress_TheLastOneWinsUntilItHasLeft, TestPress_AnOlderCoreGetsAQuestion
// PIN: TestPress_ACountDoesNotStopTheNextPress
func (e *Engine) askPress(nodeID int64, kind string, req any, adopt ...func(uuid string) *orders.Order) (*protocol.EdgeAnswer, *press, error) {
	out, before, err := e.openPress(nodeID, kind, req, adopt...)
	if err != nil {
		return nil, nil, err
	}
	p := out.p.press
	if err := e.queuePress(out, before); err != nil {
		e.asks.mu.Lock()
		delete(e.asks.pending, out.id)
		e.setPressLocked(p.place, before)
		e.asks.mu.Unlock()
		return nil, nil, err
	}
	a, err := out.await(AskWait)
	if errors.Is(err, ErrAskPending) && p.kept {
		e.redraw(p)
		return nil, nil, &PressOut{Says: p.waits(), Sent: true}
	}
	return a, p, err
}

// openPress builds a press and holds it in the ask book as the window's, before
// its row is written, so an answer cannot beat it. It returns the press still
// out that it took the window from, nil for none.
func (e *Engine) openPress(nodeID int64, kind string, req any, adopt ...func(uuid string) *orders.Order) (out *outAsk, before *pendingAsk, err error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("encode %s ask: %w", kind, err)
	}
	p, err := pressOf(kind, raw, time.Time{})
	if err != nil {
		return nil, nil, err
	}
	p.nodeID = nodeID
	e.readStageTwo(p)
	if len(adopt) > 0 {
		p.adopt = adopt[0]
	}
	answers, keeps := e.coreTakes(p)
	if !answers && !e.coreHeard() {
		return nil, nil, errNotHeardYet(p.what())
	}
	if !answers {
		return nil, nil, doesNotAnswer(kind)
	}
	p.kept = keeps
	env, data, err := e.buildAsk(kind, raw, p.key())
	if err != nil {
		return nil, nil, err
	}
	p.at = env.Timestamp
	held := &pendingAsk{kind: kind, press: p, done: make(chan *protocol.EdgeAnswer, 1)}
	if !p.kept {
		held.expires = env.ExpiresAt.Add(askForgetSlack)
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	before = e.asks.presses[p.place]
	if before != nil && !before.press.answered && before.press.row.Load() == 0 {
		return nil, nil, &PressOut{Says: before.press.waits()}
	}
	if e.asks.pending == nil {
		e.asks.pending = map[string]*pendingAsk{}
	}
	e.forgetExpiredLocked(clock.Now())
	e.asks.pending[env.ID] = held
	for place, old := range e.asks.presses { // a refusal is said until the next press there
		if old.press.answered && old.press.shownAt() == p.shownAt() {
			delete(e.asks.presses, place)
		}
	}
	e.setPressLocked(p.place, held)
	if before != nil && before.press.answered {
		before = nil
	}
	return &outAsk{e: e, kind: kind, id: env.ID, data: data, p: held, waitOn: e.asks.waitsOn()}, before, nil
}

// key is the press's key on the outbox, which says whether it expires and
// whether a failed publish spends a retry (protocol.MustArriveTable).
func (p *press) key() string {
	if p.kept {
		return protocol.OutboxPress
	}
	return protocol.SubjectEdgeAsk
}

// setPressLocked makes p the press of place; nil, one that is not kept and one
// Core took leave it none. Caller holds e.asks.mu.
func (e *Engine) setPressLocked(place string, p *pendingAsk) {
	if p == nil || !p.press.kept || (p.press.answered && p.press.refused == "") {
		delete(e.asks.presses, place)
		return
	}
	if e.asks.presses == nil {
		e.asks.presses = map[string]*pendingAsk{}
	}
	e.asks.presses[place] = p
}

// queuePress writes the press's outbox row, taking the row of the press before
// it at the window off in the same transaction. That one stays, and this is not
// taken (PressOut), when it has left the station and may still be answered. A
// count's row goes with a press that brings the count or is one itself, sent or
// not. A count this one does not bring has a row ahead of it, its own or, where
// the press before was to bring it and has not landed, a new one (countAgain).
// PIN: TestPress_ACountAPressDoesNotBringGoesFirst
// PIN: TestPress_ACountGoesByItselfWhenThePressBringingItIsTakenBack
func (e *Engine) queuePress(out *outAsk, before *pendingAsk) error {
	p := out.p.press
	count := before != nil && before.press.kind == protocol.AskBinCount
	landed := before != nil && e.pressLanded(before.press)
	over := count || before == nil || landed || clock.Now().Sub(before.press.at) >= answerHeldFor
	rows := []*outAsk{out}
	if before != nil && !count && !landed && before.press.count != nil && p.count == nil {
		again, err := e.countAgain(before.press)
		if err != nil {
			return err
		}
		rows = []*outAsk{again, out}
	}
	err := e.db.InTx(func(tx *sql.Tx) error {
		if before != nil && (!count || p.count != nil) {
			taken, err := storemsg.TakeBackIn(tx, before.press.row.Load(), over)
			if err != nil {
				return err
			}
			if !taken && !over {
				return &PressOut{Says: before.press.waits()}
			}
		}
		for _, r := range rows {
			row, err := store.EnqueueOutboxIn(tx, r.data, r.p.press.key())
			if err != nil {
				return err
			}
			r.p.press.row.Store(row)
		}
		return nil
	})
	if err != nil && len(rows) > 1 {
		rows[0].forget()
	}
	var still *PressOut
	if errors.As(err, &still) {
		return still
	}
	if err != nil {
		return fmt.Errorf("enqueue %s ask: %w", p.kind, err)
	}
	storemsg.NotifyEnqueued()
	return nil
}

// countAgain is the count was, a CLEAR or a PUSH, does not bring to Core after
// all, as a press of its own again: as it was asked, and held in the ask book
// before its row is written, so an answer cannot beat it. No tap waits for it.
func (e *Engine) countAgain(was *press) (*outAsk, error) {
	raw, err := json.Marshal(was.count.BinCountRequest)
	if err != nil {
		return nil, fmt.Errorf("encode the count %s was to bring: %w", was.what(), err)
	}
	p, err := pressOf(protocol.AskBinCount, raw, was.at)
	if err != nil {
		return nil, err
	}
	p.kept = true
	env, data, err := e.buildAsk(protocol.AskBinCount, raw, p.key())
	if err != nil {
		return nil, err
	}
	held := &pendingAsk{kind: protocol.AskBinCount, press: p}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	e.asks.pending[env.ID] = held
	return &outAsk{e: e, id: env.ID, data: data, p: held}, nil
}

// pressLanded reports whether this Edge's copy shows that what p was pressed on
// has gone: another bin or none at its window, or a later load of the bin; for
// an UNHOLD, that hold off the held list. Either p did that, or Core will
// refuse p. A request was pressed on no bin, and only Core's answer ends it.
func (e *Engine) pressLanded(p *press) bool {
	if p.req != nil {
		return false
	}
	if p.kind == protocol.AskQualityHold {
		row, held, known := e.heldBin(p.BinID)
		return known && (!held || row.Epoch > p.Epoch || row.HoldAt == nil || p.HoldAt == nil || !row.HoldAt.Equal(*p.HoldAt))
	}
	row, ok := e.heldBinsRow(p.NodeName)
	return ok && row.State != protocol.BinsStateUnknown && (!row.Occupied || row.BinID != p.BinID || row.Epoch > p.Epoch)
}

// redraw has the page that says what became of p read again: the boards, or
// the containment page for a held bin's.
func (e *Engine) redraw(p *press) {
	onPage := p.kind == protocol.AskQualityHold
	e.announceCrossings(!onPage, onPage)
}

// tilePresses is what the screens say of the last press at each place, by where
// it is shown (press.shownAt): that it waits for Core, or Core's refusal of it.
// A place with neither has none, and a press whose tap is still being answered
// is not said yet. Two requests at one window are said together, in the order
// they were made. Memory only.
func (e *Engine) tilePresses() map[string]*domain.TilePress {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	out := map[string]*domain.TilePress{}
	for _, held := range e.lastPressesLocked() {
		said, ok := e.pressSays(held)
		if !ok {
			continue
		}
		at := held.press.shownAt()
		if there := out[at]; there != nil {
			said = domain.TilePress{Text: there.Text + "; " + said.Text, Refused: there.Refused || said.Refused}
		}
		out[at] = &said
	}
	return out
}

// lastPressesLocked is the last press at each place, in the order they were
// made. Caller holds e.asks.mu.
func (e *Engine) lastPressesLocked() []*pendingAsk {
	return slices.SortedFunc(maps.Values(e.asks.presses), func(a, b *pendingAsk) int { return a.press.at.Compare(b.press.at) })
}

// pressSays is what the screens say of a press: Core's refusal, or that it
// waits; false for neither.
func (e *Engine) pressSays(held *pendingAsk) (domain.TilePress, bool) {
	switch p := held.press; {
	case p.refused != "":
		return domain.TilePress{Text: p.what() + " refused: " + p.refused, Refused: true}, true
	case held.done == nil && !e.pressLanded(p):
		return domain.TilePress{Text: p.waits()}, true
	}
	return domain.TilePress{}, false
}

// clearWaits is the sentence of the CLEAR at coreNode, by whichever of its
// buttons (press.what), that Core has not answered and whose bin still stands
// there as this Edge holds it; "" for none.
func (e *Engine) clearWaits(coreNode string) string {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	last := e.asks.presses[coreNode]
	if last == nil || last.press.kind != protocol.AskBinClear || last.press.answered || e.pressLanded(last.press) {
		return ""
	}
	return last.press.waits()
}

// pressAnswered ends a press once Core's answer has been applied: its row goes,
// and its window shows Core's refusal or nothing. A press the window had before
// it goes with it, its row too: Core took the two in the order they were made.
func (e *Engine) pressAnswered(held *pendingAsk, a *protocol.EdgeAnswer) {
	p := held.press
	e.asks.mu.Lock()
	late := held.done == nil
	p.answered = true
	var none *LoaderRetrieveRefused
	switch {
	case !a.OK():
		p.refused = a.Sentence
	case errors.As(p.said, &none):
		p.refused = none.Why
	}
	if p.kept && e.asks.presses[p.place] == held {
		e.setPressLocked(p.place, held)
	}
	over := []int64{p.row.Load()}
	for id, q := range e.asks.pending {
		if q.press != nil && q.done == nil && q.press.place == p.place && q.press.at.Before(p.at) {
			delete(e.asks.pending, id)
			over = append(over, q.press.row.Load())
		}
	}
	e.asks.mu.Unlock()
	if late {
		said := a.Sentence
		if p.said != nil {
			said = p.said.Error()
		}
		log.Printf("%s at %s, pressed %s, answered late (%d): %s", p.what(), p.shownAt(),
			p.at.Local().Format(time.DateTime), a.Status, said)
	}
	if !p.kept {
		return
	}
	for _, row := range over {
		if err := e.db.DeleteOutbox(row); err != nil {
			log.Printf("%s at %s: answered, and outbox row %d stays until Core is asked again: %v", p.what(), p.shownAt(), row, err)
		}
	}
	if late || p.refused != "" {
		e.redraw(p)
	}
}

// applyPress is the applier of a tap's kind: Core's yes runs after with the
// tapped node, its seat and its claim as they are now, and what after says goes
// back to a tap that still waits. A refusal, or an ask no tap sent, runs
// nothing.
// PIN: TestTap_ItsAnswerDoesTheSameWheneverItComes
func applyPress[T any](after func(e *Engine, at pressedAt, p *press, answer *T) error) askApplier {
	return func(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, p *press) {
		if p == nil || !a.OK() {
			return
		}
		answer, err := askInto[T](a)
		if err != nil {
			p.said = err
			return
		}
		at, err := e.whereTapped(p)
		if err != nil {
			p.said = fmt.Errorf("Core did it, and the station has no node for %s: %w", p.NodeName, err)
			return
		}
		p.said = after(e, at, p, answer)
	}
}

// pressedAt is where a tap was made, as it stands when Core's answer is
// applied.
type pressedAt struct {
	node  *processes.Node
	seat  *processes.RuntimeState
	claim *processes.NodeClaim // nil when the node has none any more
}

// whereTapped is the process node p was tapped at. One read back at boot does
// not say which, and a window worked by several lines has a node and a seat for
// each: it is the one whose seat holds the bin pressed on, else the one every
// message from Core that names no order goes to (GetProcessNodeByCoreNodeName).
// PIN: TestPress_AfterARestartTheSeatThatHoldsTheBinTakesTheAnswer
func (e *Engine) whereTapped(p *press) (at pressedAt, err error) {
	id := p.nodeID
	if id == 0 {
		nodes, err := e.db.ListProcessNodes()
		if err != nil {
			return at, err
		}
		for _, n := range nodes {
			if n.CoreNodeName != p.NodeName {
				continue
			}
			if rt, err := e.db.GetProcessNodeRuntime(n.ID); err == nil && rt != nil && rt.ActiveBinID != nil && *rt.ActiveBinID == p.BinID {
				id = n.ID
				break
			}
		}
	}
	if id == 0 {
		n, err := e.db.GetProcessNodeByCoreNodeName(p.NodeName)
		if err != nil {
			return at, err
		}
		id = n.ID
	}
	at.node, at.seat, at.claim, err = e.loadActiveNode(id)
	return at, err
}

// takesAnswer reports whether the seat may take what Core wrote to binID at
// epoch: it holds that bin at no later load, or the bins copy shows that bin at
// the window; with no row for the window, a seat that holds nothing. The answer
// may be an hour old, and its bin gone.
// PIN: TestLoadBin_ItsAnswerLeavesALaterBinsSeatAlone
func (e *Engine) takesAnswer(at pressedAt, binID, epoch int64) bool {
	if at.seat.ActiveBinID != nil && *at.seat.ActiveBinID == binID {
		return epoch == 0 || at.seat.ActiveBinEpoch <= epoch
	}
	if row, ok := e.heldBinsRow(at.node.CoreNodeName); ok && row.State != protocol.BinsStateUnknown {
		return row.Occupied && row.BinID == binID
	}
	return at.seat.ActiveBinID == nil
}

// adoptPresses holds every press on the outbox in the ask book again, sent or
// not, so its window waits on across a restart and Core's answer is applied as
// it would have been. Boot runs it before the station takes Core's messages.
// PIN: TestPress_IsReadBackAtBoot
func (e *Engine) adoptPresses() {
	rows, err := e.db.ListOutboxByType(protocol.OutboxPress)
	if err != nil {
		log.Printf("presses: read the ones out: %v", err)
		return
	}
	for _, m := range rows {
		env, ask, err := askOnRow(m.Payload)
		if err != nil {
			log.Printf("presses: outbox row %d: %v", m.ID, err)
			continue
		}
		p, err := pressOf(ask.Kind, ask.Body, env.Timestamp)
		if err != nil {
			log.Printf("presses: outbox row %d: %v", m.ID, err)
			continue
		}
		p.kept = true
		p.row.Store(m.ID)
		e.readStageTwo(p)
		held := &pendingAsk{kind: ask.Kind, press: p}
		e.asks.mu.Lock()
		if e.asks.pending == nil {
			e.asks.pending = map[string]*pendingAsk{}
		}
		e.asks.pending[env.ID] = held
		e.setPressLocked(p.place, held)
		e.asks.mu.Unlock()
	}
}

// answerHeldFor is how long after a press Core is sure to hold its answer: Core
// answers after the press, and keeps an answer row this long after sending it.
const answerHeldFor = outbox.MessageRetentionPeriod

// pressesOnAck takes the ack's word on whether Core checks a late press, and
// sends again each press that was sent over AskTTL ago and has no answer: Core
// is answering heartbeats, so the answer was lost, and Core repeats its first
// one. Not one made answerHeldFor ago: Core may have dropped its answer and
// would act on the copy as on a new press, which for a count puts back the old
// number. No press out, no statement.
// PIN: TestPress_ASecondCopyGoesOnlyWhileCoreKeepsItsAnswer
func (e *Engine) pressesOnAck(keeps bool) {
	now := clock.Now()
	e.asks.mu.Lock()
	e.asks.keeps = keeps
	lost := false
	for _, held := range e.asks.pending {
		lost = lost || (held.press != nil && held.press.kept && held.done == nil && now.Sub(held.press.at) > protocol.AskTTL)
	}
	e.asks.mu.Unlock()
	if !keeps || !lost {
		return
	}
	n, err := e.db.OfferOutboxAgain(protocol.OutboxPress, protocol.AskTTL, answerHeldFor)
	if err != nil {
		log.Printf("presses: ask Core again: %v", err)
		return
	}
	if n > 0 {
		log.Printf("presses: %d sent and not answered, asked again", n)
		storemsg.NotifyEnqueued()
	}
}

// coreKeepsPresses reports whether the last ack said Core checks a late press
// (EdgeHeartbeatAck.KeepPresses).
func (e *Engine) coreKeepsPresses() bool {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return e.asks.keeps
}

// pressedRow is the bins row a LOAD, or an order for a bin, is made on: the
// copy's while the doors may decide from it (binsRowAt), else, at a Core that
// checks what a press names, the last one the station saw, and Core decides.
// Refused as binsRowAt refuses when the station holds no row of a bin there.
// PIN: TestLoadBin_AnOldCopyIsSentAndCoreDecides, TestOrderButton_WhileCoreIsSilent
func (e *Engine) pressedRow(node string) (protocol.NodeBinsRow, error) {
	row, err := e.binsRowAt(node)
	if err == nil || !e.coreKeepsPresses() {
		return row, err
	}
	if last, ok := e.heldBinsRow(node); ok && last.Occupied {
		return last, nil
	}
	return row, err
}

// pressedRows is pressedRow for a press decided on more than one place: the rows
// the station last saw go when the first of them has one.
func (e *Engine) pressedRows(names ...string) (map[string]protocol.NodeBinsRow, error) {
	rows, err := e.binsForDecision(names...)
	if err == nil || !e.coreKeepsPresses() {
		return rows, err
	}
	last := make(map[string]protocol.NodeBinsRow, len(names))
	for _, n := range names {
		if r, ok := e.heldBinsRow(n); ok {
			last[n] = r
		}
	}
	if _, ok := last[names[0]]; ok {
		return last, nil
	}
	return rows, err
}
