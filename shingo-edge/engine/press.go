package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/corelink"
	"shingoedge/domain"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// press.go — a LOAD, a CLEAR, a PUSH, a count, a home's clear, an UNHOLD or a
// request at a loader, from the tap to Core's answer.
// For a Core that takes it so, a press is a row of the station's log (acts.go), and
// waits until Core takes it or refuses it. Any other Core gets it as an ask like any
// other, which expires, and the tile says nothing of it. What Core's yes does here
// runs from the answer, by its kind (applyPress), whether or not the tap still waits.

// press is one of them. The JSON keys are the ones the requests share, so a row
// read back at boot says what was pressed as the tap did.
type press struct {
	NodeName    string `json:"node_name"`
	BinID       int64  `json:"bin_id"`
	Epoch       int64  `json:"epoch"`
	PayloadCode string `json:"payload_code"` // a LOAD's part
	Unload      bool   `json:"unload"`       // a CLEAR that takes a held partial off
	Expect      string `json:"expect"`       // what a LOAD reads the bin to be
	UOPCount    *int64 `json:"uop_count"`    // the count a LOAD declares

	// row is where it was made, for the number its answer sets at the seat
	// (countAtRow): an act's own row, or the row the log had come to; zero for an ask
	// whose answer sets none.
	row stationlog.Ref

	// req is a request at a loader, nil for every other press; NodeName is then
	// the window it was made at. made is the orders Core's yes named, as adopt
	// took them; nil adopt is a press read back at boot (applyRequest).
	req   *protocol.LoaderRetrieveRequest
	adopt func(uuid string) *orders.Order
	made  []*orders.Order

	// count is a COUNT's request, nil for any other press.
	count *protocol.BinCountRequest

	// place is where it was made, and the presses of one place wait one behind
	// another: the window, the held bin, or what a request asks for (requestPlace).
	place    string
	kind     string
	button   string    // the button of one that is an order (order_buttons.go), "" for an ask
	stageTwo bool      // Unload at a stage 2, whose button says more (readStageTwo)
	at       time.Time // when it was pressed
	nodeID   int64     // the process node tapped
	// act is the row of the station's log it is, whose key is then row; nil
	// for one that is an ask. bin is the name of the bin it was made on, and pack the
	// pack of the part a LOAD puts in it, 0 for one the station has not (nameBin).
	act  *protocol.LogAct
	bin  string
	pack int
	// seen is its seat's count at the act. counted: the seat has had a later count of
	// the bin since; corrected: a correction of Core's may have set its count since.
	seen               int
	counted, corrected bool
	// answer is Core's to an act while it is applied.
	answer *actAnswer
	// answered, and refused with the sentence its place shows until the next press
	// there: Core's, when that was no, or the reason a yes left (reason). fault: it is
	// no refusal: Core could not do an act (couldNot), or did it.
	answered bool
	refused  string
	fault    bool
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
func readStageTwo(e *Engine, p *press) {
	if p.Unload {
		claim := e.synthLoaderClaim(p.NodeName)
		p.stageTwo = claim != nil && claim.TakesBare
	}
}

// namesWhatItSaw reports whether Core can tell from p that what it was pressed
// on has changed since: a request says what was coming, every other the bin and
// its load. One that does not is no act (asAct).
func (p *press) namesWhatItSaw() bool {
	if p.req != nil {
		return p.req.Seen != nil
	}
	return p.BinID != 0 && p.Epoch != 0
}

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
// button of its own panel (operator-render.js confirmUnloadHeld), and a LOAD in
// place of a partial is REPLACE PARTIAL. A home's clear brings a partial home:
// both its buttons are offered while one waits at a buffer spot.
// PIN: TestPress_AHeldPartialsClearIsSaidByItsButton
func (p *press) what() string {
	if p.button != "" {
		return p.button
	}
	switch p.kind {
	case protocol.AskBinLoad:
		if p.Expect == protocol.LoadExpectReplace {
			return "REPLACE PARTIAL"
		}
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
		return "BRING PARTIAL HOME"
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
// answer, which was applied before it comes back. For a Core that takes it so it is
// a row of the station's log and nothing else (asAct, writeAct); for any other an
// ask (sendPress), which needs what asked puts on req and in the station's own rows
// and the row it is made at (press.row), nil for none of it. adopt is a request's
// (press.adopt), none for any other.
// PIN: TestActs_APressIsOneRowOfTheLog, TestActs_WhichCoreGetsThePressAsARow
func askPress(e *Engine, nodeID int64, kind string, req any, asked func() (stationlog.Ref, error), adopt ...func(uuid string) *orders.Order) (*protocol.EdgeAnswer, *press, error) {
	p, raw, err := newPress(e, nodeID, kind, req, adopt...)
	send := sendPress
	switch {
	case err != nil:
	case asAct(e, p):
		send = writeAct
	case asked != nil:
		var at stationlog.Ref
		if at, err = asked(); err != nil {
			break
		}
		if p, raw, err = newPress(e, nodeID, kind, req, adopt...); err == nil {
			p.row = at
		}
	}
	if err != nil {
		return nil, nil, err
	}
	out, err := send(e, p, raw)
	if err != nil {
		return nil, nil, err
	}
	a, err := out.await(AskWait)
	if errors.Is(err, ErrAskPending) && p.act != nil {
		redraw(e, p)
		return nil, nil, &PressOut{Says: p.waits(), Sent: true}
	}
	return a, p, err
}

// newPress is req, tapped at process node nodeID, as the press it is and as the
// body it goes with.
func newPress(e *Engine, nodeID int64, kind string, req any, adopt ...func(uuid string) *orders.Order) (*press, json.RawMessage, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("encode %s ask: %w", kind, err)
	}
	p, err := pressOf(kind, raw, time.Time{})
	if err != nil {
		return nil, nil, err
	}
	p.nodeID = nodeID
	readStageTwo(e, p)
	if len(adopt) > 0 {
		p.adopt = adopt[0]
	}
	return p, raw, nil
}

// sendPress is p as an ask on the outbox, a question's life long (AskTTL): a Core that
// takes no press from the log acts on a late one whatever stands there by then.
// PIN: TestPress_AnOlderCoreGetsAQuestion, TestCoreAnswers_AnOlderCoreGetsNoPress
func sendPress(e *Engine, p *press, raw json.RawMessage) (*outAsk, error) {
	if why := e.link.Takes(p.kind); why != nil {
		return nil, corelink.Cannot(p.what(), why)
	}
	out, err := openAsk(e, p.kind, raw, nil, nil)
	if err != nil {
		return nil, err
	}
	e.asks.mu.Lock()
	p.at, out.p.press = clock.Now(), p
	e.asks.forgetRefusedLocked(p.shownAt())
	e.asks.mu.Unlock()
	return out, out.enqueue()
}

// waitsLocked is the newest press at place that Core has not answered, nil for
// none. Caller holds b.mu.
func (b *askBook) waitsLocked(place string) *pendingAsk {
	for _, p := range slices.Backward(b.presses[place]) {
		if !p.press.answered {
			return p
		}
	}
	return nil
}

// lastLocked is the newest press place shows, nil for none. Caller holds b.mu.
func (b *askBook) lastLocked(place string) *pendingAsk {
	if there := b.presses[place]; len(there) > 0 {
		return there[len(there)-1]
	}
	return nil
}

// joinLocked puts p behind what place shows. Caller holds b.mu.
func (b *askBook) joinLocked(place string, p *pendingAsk) {
	if b.presses == nil {
		b.presses = map[string][]*pendingAsk{}
	}
	b.presses[place] = append(b.presses[place], p)
}

// dropLocked takes the presses that gone reports off the places they are at.
// Caller holds b.mu.
func (b *askBook) dropLocked(gone func(*press) bool) {
	for place, there := range b.presses {
		if left := slices.DeleteFunc(there, func(p *pendingAsk) bool { return gone(p.press) }); len(left) > 0 {
			b.presses[place] = left
		} else {
			delete(b.presses, place)
		}
	}
}

// forgetRefused is forgetRefusedLocked under b's lock.
func (b *askBook) forgetRefused(at string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forgetRefusedLocked(at)
}

// forgetRefusedLocked drops what Core refused of the presses shown at at
// (press.shownAt): a refusal is said until the next press there, and one of a
// request until the next bin there, too. Caller holds b.mu.
// PIN: TestRequest_ItsRefusalGoesWithTheNextBin
func (b *askBook) forgetRefusedLocked(at string) {
	if !b.read {
		if b.passed == nil {
			b.passed = map[string]bool{}
		}
		b.passed[at] = true
	}
	b.dropLocked(func(p *press) bool { return p.answered && p.shownAt() == at })
}

// madeLocked is every press the book shows, in the order they were made. Caller
// holds b.mu.
func (b *askBook) madeLocked() (out []*pendingAsk) {
	for _, there := range b.presses {
		out = append(out, there...)
	}
	slices.SortFunc(out, func(a, b *pendingAsk) int {
		return cmp.Or(a.press.at.Compare(b.press.at), cmp.Compare(a.press.row.Era, b.press.row.Era), cmp.Compare(a.press.row.ID, b.press.row.ID))
	})
	return out
}

// redraw has the page that says what became of p read again: the boards, or
// the containment page for a held bin's.
func redraw(e *Engine, p *press) {
	onPage := p.kind == protocol.AskQualityHold
	e.announceCrossings(!onPage, onPage)
}

// tilePresses is what the screens say of the last press at each place, by where
// it is shown (press.shownAt): that it waits for Core, or Core's refusal of it.
// A place with neither has none, and a press whose tap is still being answered
// is not said yet. Two requests at one window are said together, in the order
// they were made. Memory only.
func (b *askBook) tilePresses() map[string]*domain.TilePress {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]*domain.TilePress{}
	for _, held := range b.madeLocked() {
		said, ok := held.says()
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

// says is what the screens say of a press: Core's refusal, or that it
// waits; false for neither. One of the log is said with its time and its bin.
// PIN: TestActs_TheTileSaysWhatBecameOfEach
func (held *pendingAsk) says() (domain.TilePress, bool) {
	switch p := held.press; {
	case p.refused != "":
		says := domain.PressRefused(p.what(), p.refused) // a button's that is an order
		if p.act != nil {
			says = domain.PressEnded(p.what(), p.at, p.bin, !p.fault, p.refused)
		}
		return domain.TilePress{Text: says, Refused: true}, true
	case held.done == nil:
		return domain.TilePress{Text: p.waits()}, true
	}
	return domain.TilePress{}, false
}

// reason is what Core's yes to p leaves for a person to read at its place, "" for
// nothing, and whether Core did the press: why a request at a loader got no order,
// and why the bin of a tap that no longer waits (late) stays in the window, which a
// tap that waits hears itself.
// PIN: TestActs_ALateYesSaysWhyTheBinStays, TestActs_TheTapHearsItsAnswer
func (p *press) reason(late bool) (why string, done bool) {
	var none *LoaderRetrieveRefused
	var stays *TripError
	switch {
	case errors.As(p.said, &none):
		return none.Why, false
	case late && errors.As(p.said, &stays):
		return stays.Error(), true
	}
	return "", false
}

// pressAnswered ends a press once Core's answer has been applied: the place of an
// act shows Core's refusal, the reason a yes left, or nothing.
func pressAnswered(e *Engine, held *pendingAsk, a *protocol.EdgeAnswer) {
	p := held.press
	e.asks.mu.Lock()
	late := held.done == nil
	p.answered, p.refused, p.fault = true, a.Sentence, couldNot(a.Status)
	if a.OK() {
		p.refused, p.fault = p.reason(late)
	}
	if p.refused == "" {
		e.asks.dropLocked(func(q *press) bool { return q == p })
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
	if p.act != nil && (late || p.refused != "") {
		redraw(e, p)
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
		at, err := whereTapped(e, p)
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

// whereTapped is the process node p was tapped at.
func whereTapped(e *Engine, p *press) (at pressedAt, err error) {
	at.node, at.seat, at.claim, err = e.loadActiveNode(p.nodeID)
	p.answer.missed(err)
	return at, err
}

// takesAnswer reports whether the seat may take what Core wrote to binID at
// epoch: it holds that bin at no later load, or the bins copy shows that bin at
// the window; with no row for the window, a seat that holds nothing. The answer
// may be an hour old, and its bin gone.
// PIN: TestLoadBin_ItsAnswerLeavesALaterBinsSeatAlone
func takesAnswer(e *Engine, at pressedAt, binID, epoch int64) bool {
	if at.seat.ActiveBinID != nil && *at.seat.ActiveBinID == binID {
		return epoch == 0 || at.seat.ActiveBinEpoch <= epoch
	}
	if row, ok := e.copies.BinsRow(at.node.CoreNodeName); ok && row.State != protocol.BinsStateUnknown {
		return row.Occupied && row.BinID == binID
	}
	return at.seat.ActiveBinID == nil
}

// pressedRow is the bins row a LOAD, or an order for a bin, is made on: the
// copy's while the doors may decide from it (binsRowAt), else, at a Core that
// checks what a press names, the last one the station saw, and Core decides.
// Refused as binsRowAt refuses when the station holds no row of a bin there.
// PIN: TestLoadBin_AnOldCopyIsSentAndCoreDecides, TestOrderButton_WhileCoreIsSilent
func pressedRow(e *Engine, node string) (protocol.NodeBinsRow, error) {
	row, err := e.binsRowAt(node)
	if err == nil || !e.link.ChecksLate() {
		return row, err
	}
	if last, ok := e.copies.BinsRow(node); ok && last.Occupied {
		return last, nil
	}
	return row, err
}

// pressedRows is pressedRow for a press decided on more than one place: the rows
// the station last saw go when the first of them has one.
func pressedRows(e *Engine, names ...string) (map[string]protocol.NodeBinsRow, error) {
	rows, err := e.binsForDecision(names...)
	if err == nil || !e.link.ChecksLate() {
		return rows, err
	}
	last := make(map[string]protocol.NodeBinsRow, len(names))
	for _, n := range names {
		if r, ok := e.copies.BinsRow(n); ok {
			last[n] = r
		}
	}
	if _, ok := last[names[0]]; ok {
		return last, nil
	}
	return rows, err
}
