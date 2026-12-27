package engine

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/logship"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// acts.go: a press that is a row of the station's log (protocol.LogAct), where
// Core takes its kind. It is a press as any other (press.go), held under its own
// uuid, and waits until the log holds Core's answer to it (stationlog.KindAnswer).

// asAct reports whether p goes to Core as a row of the station's log: Core takes its
// kind so, p names what it was pressed on, the log has a shipper and the book was
// read, so Core can be told that p waits.
// PIN: TestActs_WhichCoreGetsThePressAsARow
func asAct(e *Engine, p *press) bool {
	if !e.link.TakesAct(p.kind) || !p.namesWhatItSaw() || e.logShipper.Load() == nil {
		return false
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return e.asks.read
}

// writeAct writes p, with raw the body of the ask that says the same, as a row of
// the station's log behind the one that waits at its place. The same press as that
// one is that one, and nothing is written. The row and its seat's count are one
// statement under the count lock, so each stroke is on one side of it. p is in the
// book before its row is there, and out again when that fails.
// PIN: TestActs_APressIsOneRowOfTheLog, TestActs_OneThatIsNotWrittenDoesNotWait
func writeAct(e *Engine, p *press, raw json.RawMessage) (*outAsk, error) {
	p.at = clock.Now()
	p.act = &protocol.LogAct{Act: uuid.NewString(), Kind: p.kind, Node: p.NodeName, Seat: p.nodeID, Bin: p.BinID,
		At: stationlog.Stamp(p.at), Ask: raw}
	if row, ok := e.copies.BinsRow(p.NodeName); ok && p.kind != protocol.AskClearHome && p.BinID != 0 && row.BinID == p.BinID {
		p.act.Placed = row.PlacedSeq
	}
	nameBin(e, p)
	held := &pendingAsk{kind: p.kind, press: p, done: make(chan *protocol.EdgeAnswer, 1)}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	if p.kind == protocol.AskBinCount { // what sameAs holds it against
		seat, err := processes.GetRuntime(e.countDB(), p.nodeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("save %s at %s: %w", p.what(), p.shownAt(), err)
		}
		if seat != nil {
			p.seen = seat.RemainingUOPCached
		}
	}
	e.asks.mu.Lock()
	if before := e.asks.waitsLocked(p.place); before != nil {
		if p.sameAs(before.press) {
			e.asks.mu.Unlock()
			return nil, &PressOut{Says: before.press.waits(), Sent: true}
		}
		p.act.Behind = before.press.act.Act
	}
	if e.asks.pending == nil {
		e.asks.pending = map[string]*pendingAsk{}
	}
	e.asks.pending[p.act.Act] = held
	out := &outAsk{e: e, kind: p.kind, id: p.act.Act, p: held, waitOn: e.asks.waitsOn()}
	e.asks.mu.Unlock()
	err := e.inWord("", func() error {
		at, seen, err := stationlog.AppendAct(e.countDB(), p.act)
		e.asks.mu.Lock()
		p.row, p.seen = at, seen
		e.asks.mu.Unlock()
		return err
	})
	if err != nil {
		out.forget()
		return nil, fmt.Errorf("save %s at %s: %w", p.what(), p.shownAt(), err)
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	e.asks.forgetRefusedLocked(p.shownAt())
	e.asks.joinLocked(p.place, held)
	return out, nil
}

// actAnswer is Core's answer to an act on its way to the seat and the log (answerAct):
// the number it tells (told; none with a nil Count), and what the act's kind made of
// it: the count for the seat, nil for none; the part its bin then holds, nil where
// that is as it was; and what is said once the seat has it. unread is why the seat
// could not be read.
type actAnswer struct {
	told   *protocol.ActAnswer
	seat   *coreCount
	part   *string
	say    func(remaining int)
	unread error
}

// takes has the seat take c, with the number Core's answer tells and the row that
// is as of: false where it tells none, or the seat may not take it any more.
func (l *actAnswer) takes(e *Engine, at pressedAt, c coreCount) bool {
	if l.told == nil || l.told.Count == nil {
		return false
	}
	if !takesAnswer(e, at, c.Bin, c.Epoch) {
		e.logRefusedCartWrite(c.writer, at.node.ID, at.node.CoreNodeName, fmt.Sprintf("bin %d", c.Bin), "")
		return false
	}
	c.Count, c.At = *l.told.Count, stationlog.Ref{Era: l.told.AsOfEra, ID: l.told.AsOf}
	l.seat = &c
	return true
}

// missed keeps err, met reading the seat: one that is no longer there is none.
func (l *actAnswer) missed(err error) {
	if l != nil && err != nil && !errors.Is(err, sql.ErrNoRows) {
		l.unread = err
	}
}

// answerAct ends held, an act, with a: what the answer sets at the seat (press.answer)
// and the answer's own row are one transaction, so a station stopped between the two
// has neither. False where that failed: held waits on, the station goes on naming it to
// Core, and Core sends its answer again. An answer that found nothing left to set
// has its row all the same.
// PIN: TestActs_TheSeatTakesTheNumberOnce, TestActs_AnAnswerThatCouldNotBeSavedComesAgain
func answerAct(e *Engine, held *pendingAsk, a *protocol.EdgeAnswer) bool {
	p := held.press
	l, row := p.answer, stationlog.Answer{Act: p.act.Act, Status: a.Status, Sentence: a.Sentence}
	if a.OK() {
		e.asks.mu.Lock()
		why, done := p.reason(held.done == nil)
		e.asks.mu.Unlock()
		if row.Sentence = why; why != "" && !done {
			row.Status = protocol.AnswerRefused
		}
	}
	landed, say, err := false, func() {}, l.unread
	if err == nil {
		e.countMu.Lock()
		err = e.inWord("", func() (err error) {
			if l.seat != nil {
				landed, say, err = landCount(e, l.seat)
			}
			if err == nil && landed && l.part != nil {
				err = e.recordLinesideCarrierIn(e.countDB(), l.seat.node.ID, domain.KnownCarrier(domain.LinesidePayloadCode(*l.part)), domain.CarrierFromOperator)
			}
			if err == nil {
				_, err = stationlog.Append(e.countDB(), stationlog.KindAnswer, row)
			}
			return err
		})
		e.countMu.Unlock()
	}
	if err != nil {
		log.Printf("%s at %s: Core's answer (%d) could not be saved: %v; it waits on, and Core sends it again", p.what(), p.shownAt(), a.Status, err)
		return false
	}
	say()
	if landed && l.say != nil {
		l.say(l.seat.Count)
	}
	return true
}

// answerUntaken answers for Core the acts that wait and are of no kind its ack names:
// a Core put back to an older version never will. Core may have done one its log had
// come to (logship.AppliedIn), or, where the ack names no row, any; one above that row
// it has not. Each goes the way of Core's own answer, as one Core could not do.
// PIN: TestActs_ACoreThatTakesNoneIsAnsweredForHere
func answerUntaken(e *Engine, ack *protocol.EdgeHeartbeatAck) {
	waiting := e.asks.Through(stationlog.Ref{Era: math.MaxInt64})
	if waiting == nil {
		return
	}
	for _, w := range waiting.Acts {
		if slices.Contains(ack.Acts, w.Kind) {
			continue
		}
		became := "Core may have done this: look at the bin."
		if ack.Log != nil {
			if applied, ok := logship.AppliedIn(ack.Log, w.Era); ok && w.Row > applied {
				became = "Not done, press again."
			}
		}
		e.HandleEdgeAnswer(&protocol.Envelope{CorID: w.Act}, &protocol.EdgeAnswer{Kind: w.Kind, Status: protocol.AnswerFailed,
			Sentence: became, Act: &protocol.ActAnswer{Act: w.Act}})
	}
}

// nameBin gives p the name of the bin it was made on, for what the tile says of it
// once the bin has left: its label where the station has its row, else its number.
// PIN: TestActs_TheTileSaysWhatBecameOfEach
func nameBin(e *Engine, p *press) {
	if p.act.Bin == 0 {
		return
	}
	p.bin = strconv.FormatInt(p.act.Bin, 10)
	if row, ok := e.copies.BinsRow(p.NodeName); ok && row.BinID == p.act.Bin && row.BinLabel != "" {
		p.bin = row.BinLabel
	} else if row, held, _ := e.copies.HeldBin(p.act.Bin); held && row.Label != "" {
		p.bin = row.Label
	}
}

// couldNot reports whether an answer's status is that Core did not do what was asked
// without saying no to it.
func couldNot(status int) bool {
	return status == protocol.AnswerFailed || status == protocol.AnswerExpired || status == protocol.AnswerUnknownKind
}

// sameAs reports whether p is q, a press of the log at the same place, pressed
// again: the same button with the same content. A request says what was coming too,
// which moves between two taps: it is the same with the same count. A COUNT again is
// a new one once its seat's count has been moved or set: the person read the bin after
// that. Caller holds the book's lock.
// PIN: TestActs_TheSamePressAgainIsThatPress, TestActs_ACountAgainOnceTheBinMovedIsANewCount
func (p *press) sameAs(q *press) bool {
	if p.kind != q.kind || p.req != nil {
		return p.kind == q.kind && p.req.Count == q.req.Count
	}
	if p.kind == protocol.AskBinCount && (p.seen != q.seen || q.counted) {
		return false
	}
	return bytes.Equal(p.act.Ask, q.act.Ask)
}

// adoptActs holds the acts of the station's log in the ask book again, as they
// stood: each that has no answer waits, and Core's refusal is said until a press
// there made after it. One whose number the seat has (actLanded) has lost its answer
// alone, which is written now. One read, and two more for each act that waits.
// Boot runs it before the station takes Core's messages.
// PIN: TestActs_AreReadBackAtBoot
func adoptActs(e *Engine) {
	acts, err := stationlog.ReadActs(e.db.DB)
	held := make([]*press, 0, len(acts))
	for i := 0; i < len(acts) && err == nil; i++ {
		var p *press
		if p, err = pressOfAct(&acts[i]); err == nil {
			held = append(held, p)
		}
	}
	if err != nil {
		log.Printf("acts: %v; the station holds none, and tells Core of none, until its next start", err)
		return
	}
	for i, p := range held {
		answer := acts[i].Answer
		if answer != nil && slices.ContainsFunc(held[i+1:], func(q *press) bool {
			return q.shownAt() == p.shownAt() && q.row.After(answer.Ref)
		}) {
			continue
		}
		if answer == nil && actLanded(e, p) {
			answer = &stationlog.Answer{Act: p.act.Act, Status: protocol.AnswerOK}
			if _, err := stationlog.Append(e.db.DB, stationlog.KindAnswer, answer); err != nil {
				log.Printf("acts: %s at %s is done, and its answer could not be saved: %v", p.what(), p.shownAt(), err)
				answer = nil
			}
		}
		if n, says := p.leaves(); answer == nil && says && p.nodeID != 0 {
			if _, p.counted, err = stationlog.SeatPartsAfter(e.db.DB, p.nodeID, p.BinID, p.row, n); err != nil {
				log.Printf("acts: %s at %s: %v; the tile may count its bin wrong until it is answered", p.what(), p.shownAt(), err)
			}
		}
		readStageTwo(e, p)
		nameBin(e, p)
		e.asks.adoptAct(p, answer)
	}
	e.asks.mu.Lock()
	e.asks.read = true
	e.asks.mu.Unlock()
}

// pressOfAct reads an act of the log as the press it is.
func pressOfAct(a *stationlog.Act) (*press, error) {
	at, err := time.Parse(protocol.LogTimeLayout, a.At)
	if err != nil {
		return nil, fmt.Errorf("read when the act of row %d/%d was pressed: %w", a.Ref.Era, a.Ref.ID, err)
	}
	p, err := pressOf(a.Kind, a.Ask, at)
	if err != nil {
		return nil, fmt.Errorf("row %d/%d: %w", a.Ref.Era, a.Ref.ID, err)
	}
	p.act, p.nodeID = &a.LogAct, a.LogAct.Seat
	if a.After != nil {
		p.seen = a.After.Count
	}
	p.corrected = true // for all that memory holds
	p.row = a.Ref
	return p, nil
}

// adoptAct holds p with what it was answered, nil while it waits.
func (b *askBook) adoptAct(p *press, answer *stationlog.Answer) {
	if answer != nil && answer.Sentence == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	held := &pendingAsk{kind: p.kind, press: p}
	if answer == nil {
		if b.pending == nil {
			b.pending = map[string]*pendingAsk{}
		}
		b.pending[p.act.Act] = held
	} else {
		p.answered, p.refused, p.fault = true, answer.Sentence, answer.OK() || couldNot(answer.Status)
	}
	b.joinLocked(p.place, held)
}

// noteCounted keeps, for the acts that wait at seat, that its count has been set by
// something else than a stroke: by a count as of row at, which one made after it
// still goes over; by a correction of Core's with none. Caller holds the count lock.
func (b *askBook) noteCounted(seat int64, at stationlog.Ref) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, held := range b.pending {
		if p := held.press; p != nil && p.act != nil && p.nodeID == seat {
			if at != (stationlog.Ref{}) && !p.row.After(at) {
				p.counted = true
			} else {
				p.corrected = true
			}
		}
	}
}

// uncorrected reports whether at is the row of an act that waits and neither a count
// nor a correction of Core's has set its seat's count since. One read back at boot may
// have had one.
func (b *askBook) uncorrected(at stationlog.Ref) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, held := range b.pending {
		if p := held.press; p != nil && p.act != nil && p.row == at {
			return !p.corrected && !p.counted
		}
	}
	return false
}

// actsAtLocked is the acts that wait in the log for the bin bound at rt's seat, in
// the order pressed.
func (b *askBook) actsAtLocked(rt *processes.RuntimeState) (acts []*press) {
	if rt == nil || rt.ActiveBinID == nil {
		return nil
	}
	for _, held := range b.pending {
		if p := held.press; p != nil && p.act != nil && p.nodeID == rt.ProcessNodeID && p.BinID == *rt.ActiveBinID && p.row.ID != 0 {
			acts = append(acts, p)
		}
	}
	slices.SortFunc(acts, func(p, q *press) int {
		return cmp.Or(cmp.Compare(p.row.Era, q.row.Era), cmp.Compare(p.row.ID, q.row.ID))
	})
	return acts
}

// loading is rt as a stroke takes it: where a LOAD of the bin bound there waits in
// the log, holding the part loaded, the newest one's. The bin has held it since the
// press, and the seat's own record says so once Core has answered. Read from memory
// on every consume stroke. Caller holds the count lock.
// PIN: TestActs_ALoadThatWaitsTakesTheStrokes
func (b *askBook) loading(rt *processes.RuntimeState) *processes.RuntimeState {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range slices.Backward(b.actsAtLocked(rt)) {
		if p.kind == protocol.AskBinLoad {
			return holding(rt, p.PayloadCode)
		}
	}
	return rt
}

// holding is rt with part known in its bin, "" for a known empty.
func holding(rt *processes.RuntimeState, part string) *processes.RuntimeState {
	as := *rt
	as.LinesidePayloadCode, as.LinesidePayloadKnown = domain.LinesidePayloadCode(part), true
	return &as
}

// pressed is rt as the people at its bin left it: with the part and the number of
// the acts that wait there in the log, in the order pressed, and what the seat has
// counted since. last is that number as of its act's row, for a RELEASE, which has to
// have it exact (pressedCount); nil where none says one, or the seat has had a later
// count of the bin. From memory: every tile is drawn from it.
// PIN: TestActs_ASeatReadsThePressesThatWait
func (b *askBook) pressed(rt *processes.RuntimeState) (as *processes.RuntimeState, last *coreCount) {
	b.mu.Lock()
	defer b.mu.Unlock()
	as = rt
	for _, p := range b.actsAtLocked(rt) {
		n, says := p.leaves()
		if !says {
			continue
		}
		if p.kind != protocol.AskBinCount {
			as = holding(as, p.PayloadCode)
		}
		left := *as
		left.RemainingUOPCached, last = rt.RemainingUOPCached, nil
		if n != nil && !p.counted {
			left.RemainingUOPCached += *n - p.seen
			last = &coreCount{sinceAct: !p.corrected, CoreCount: processes.CoreCount{Bin: p.BinID, Count: *n, At: p.row}}
		}
		as = &left
	}
	return as, last
}

// leaves is the number p leaves in its bin, nil for a LOAD that declares none; says
// is false for a press that changes nothing in it.
func (p *press) leaves() (n *int, says bool) {
	switch p.kind {
	case protocol.AskBinCount:
		return &p.count.ActualUOP, true
	case protocol.AskBinClear:
		return new(int), true
	case protocol.AskBinLoad:
		if p.UOPCount != nil {
			n = domain.Ptr(int(*p.UOPCount))
		}
		return n, true
	}
	return nil, false
}

// asPressed is pressed's seat, for a reader that needs no exact number.
func asPressed(e *Engine, rt *processes.RuntimeState) *processes.RuntimeState {
	as, _ := e.asks.pressed(rt)
	return as
}

// pressedCount is the number the acts that wait leave in the bin at node's seat rt, as
// it stands now, nil where they say none and the seat's own count is it. A statement
// where one does (coreCount.asOfItsRow). Caller holds the count lock.
// PIN: TestRelease_ReadsThePressThatWaits, TestRelease_EveryDoorReadsThePressThatWaits
func pressedCount(e *Engine, ex processes.DBTX, node *processes.Node, rt *processes.RuntimeState) (*int, error) {
	_, last := e.asks.pressed(rt)
	if last == nil {
		return nil, nil
	}
	last.node = node
	if _, err := last.asOfItsRow(ex); err != nil {
		return nil, fmt.Errorf("read what was pressed at %s: %w", node.CoreNodeName, err)
	}
	return &last.Count, nil
}

// emptied is row as a CLEAR of its bin that waits in the log leaves it: the person
// has taken the parts out, and Core has not heard. row as it is where no CLEAR
// waits there, or a LOAD waits behind it.
// PIN: TestActs_ALoadBehindAClearIsSent
func (b *askBook) emptied(row protocol.NodeBinsRow) protocol.NodeBinsRow {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, held := range slices.Backward(b.presses[row.Node]) {
		p := held.press
		if p.act == nil || p.answered || p.BinID != row.BinID || p.Epoch != row.Epoch {
			continue
		}
		switch p.kind {
		case protocol.AskBinLoad:
			return row
		case protocol.AskBinClear:
			row.PayloadCode, row.Manifest, row.ManifestConfirmed = "", nil, false
			row.Stocked, row.Partial, row.UOPCapacity, row.DisplayUOP = false, false, 0, nil
			row.HeldSince, row.HeldFor, row.HeldUOP, row.LockedAt = "", "", 0, ""
			return row
		}
	}
	return row
}

// Through is the list the shipper sends Core (logship.Acts): each act at or below
// at that waits, in row order. nil, no word at all, where the book could not be
// read: Core ends every act an earlier page brought that a list does not name.
// PIN: TestActs_TheListIsTheOnesThatWait
func (b *askBook) Through(at stationlog.Ref) *protocol.LogActs {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.read {
		return nil
	}
	out := &protocol.LogActs{Era: at.Era, Row: at.ID, Acts: []protocol.LogActWait{}}
	for uuid, held := range b.pending {
		p := held.press
		if p == nil || p.act == nil || p.row.ID == 0 || p.row.Era > at.Era || (p.row.Era == at.Era && p.row.ID > at.ID) {
			continue
		}
		out.Acts = append(out.Acts, protocol.LogActWait{Act: uuid, Kind: p.kind, Era: p.row.Era, Row: p.row.ID, Bin: p.act.Bin})
	}
	slices.SortFunc(out.Acts, func(a, b protocol.LogActWait) int {
		return cmp.Or(cmp.Compare(a.Era, b.Era), cmp.Compare(a.Row, b.Row))
	})
	return out
}

// Moved gives the acts of the rows a re-key moved their new rows (logship.Acts).
func (b *askBook) Moved(era, from, to int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, held := range b.pending {
		if p := held.press; p != nil && p.act != nil && p.row.Era == era && p.row.ID >= from {
			p.row = stationlog.Ref{Era: to, ID: p.row.ID - from + 1}
		}
	}
}

// actLanded reports whether the seat p was pressed at took what p sets, by Core's
// own announcement, before the station stopped: the number at p's row, of the load
// p makes, or of a COUNT the number pressed. Another count can stand at that row:
// one made at Core is as of the last row Core had.
// PIN: TestActs_AreReadBackAtBoot
func actLanded(e *Engine, p *press) bool {
	if p.nodeID == 0 || p.act.Bin == 0 {
		return false
	}
	count, load, ok, err := stationlog.StatedAt(e.db.DB, p.nodeID, p.act.Bin, p.row)
	switch {
	case err != nil:
		log.Printf("acts: %s at %s: %v; it waits on", p.what(), p.shownAt(), err)
		return false
	case p.kind == protocol.AskBinCount:
		return ok && count == p.count.ActualUOP
	}
	return ok && load > p.Epoch
}
