package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/plc"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// count_tx.go: a count is one transaction. A counted poll's point rows, its
// reading, every seat write of the walk, the piles, the draws and the old
// records' rows commit together or not at all; an error or a panic rolls all
// of it back, and the next pass reads the strokes again (the point's last
// count did not move). Memory the count changes (the accumulator's sums, the
// episode notes) changes only after the commit (afterCount). The lock order:
// countMu first, then the database's one connection (the transaction), then,
// after the commit and still under countMu, the accumulator's locks. A cart word's seat work is one
// transaction the same way (inWord).

// countTx is one count's transaction and what it carries. Read and written
// only under countMu (Engine.countTx).
type countTx struct {
	tx *sql.Tx
	// after is the memory changes, run in order after the commit.
	after []func()
	// err is the first failed write: the count rolls back.
	err error
	// reading is the reading row's id in the newest era, 0 for a count no
	// counter read made (a hold's charge).
	reading int64
	// catchUp is the reading's catch-up reason ("" for none) and toldBefore
	// the seats as they stood when its counter stopped: its draws carry both.
	catchUp    string
	toldBefore processes.SeatStamps
	// word is the cart word whose seat work this is ("" for a count).
	word string
}

// errCountRefused is a count whose point rows were not written (a point
// re-pointed since the list): nothing is counted, the next pass seeds.
var errCountRefused = errors.New("the point's rows were not written")

// inCountTx runs fn as one count: under countMu, in one transaction, with
// the memory changes it defers run after the commit. fn's error, a write that
// failed (countFailed) or a panic rolls the transaction back and runs none of
// them; a panic goes on up. Not under countMu.
func (e *Engine) inCountTx(fn func() error) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.runCountTx("", fn)
}

// inWord runs fn, a cart word's seat work (word names it), as one
// transaction: the told stamp, the bind or the leave, the identity and the
// rows they write commit together or not at all, as a count's do, with the
// memory changes after the commit. Inside an open count or word, fn joins it,
// and its error fails it. Caller holds countMu, and reads its seat before.
func (e *Engine) inWord(word string, fn func() error) error {
	if e.countTx != nil {
		err := fn()
		e.countFailed(err)
		return err
	}
	return e.runCountTx(word, fn)
}

// runCountTx is inCountTx's transaction, for a caller holding countMu.
func (e *Engine) runCountTx(word string, fn func() error) error {
	tx, err := e.db.Begin()
	if err != nil {
		return fmt.Errorf("begin the count: %w", err)
	}
	ct := &countTx{tx: tx, word: word}
	e.countTx = ct
	committed := false
	defer func() {
		e.countTx = nil
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(); err != nil {
		return err
	}
	if ct.err != nil {
		return ct.err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the count: %w", err)
	}
	committed = true
	e.countTx = nil
	for _, f := range ct.after {
		f()
	}
	return nil
}

// countInTx runs fn, a person's count's seat work, as a count inside tx, a
// transaction its caller opened and commits (a move's create:
// materialCount): fn's statements run on tx (countDB), a seat write of more
// than one statement takes a savepoint of it (writeSeatsInTx), and the memory
// changes fn defers (afterCount) are answered, for the caller to run after tx
// commits. fn's error, or a write it failed (countFailed), answers none of
// them and should roll tx back. Caller holds countMu, taken before tx's
// connection (orders.CountRow.Under), with no count open.
func (e *Engine) countInTx(tx *sql.Tx, fn func() error) ([]func(), error) {
	ct := &countTx{tx: tx}
	e.countTx = ct
	defer func() { e.countTx = nil }()
	if err := fn(); err != nil {
		return nil, err
	}
	if ct.err != nil {
		return nil, ct.err
	}
	return ct.after, nil
}

// countDB is the handle a count's statements run on: the open count's
// transaction, else the database. Caller holds countMu.
func (e *Engine) countDB() processes.DBTX {
	if e.countTx != nil {
		return e.countTx.tx
	}
	return e.db.DB
}

// afterCount runs fn after the open count commits, or now when no count is
// open. Every memory change a count makes goes through here. Caller holds
// countMu.
func (e *Engine) afterCount(fn func()) {
	if e.countTx != nil {
		e.countTx.after = append(e.countTx.after, fn)
		return
	}
	fn()
}

// countFailed marks the open count failed by err, so it rolls back; outside a
// count it does nothing (the caller has logged it, as before). Caller holds
// countMu.
func (e *Engine) countFailed(err error) {
	if ct := e.countTx; ct != nil && ct.err == nil && err != nil {
		ct.err = err
	}
}

// savepoint runs fn inside the count as a unit of its own: a refusal (false)
// or an error undoes fn's statements and leaves the count's others.
func (ct *countTx) savepoint(fn func() (bool, error)) (bool, error) {
	if _, err := ct.tx.Exec(`SAVEPOINT seat_write`); err != nil {
		return false, err
	}
	ok, err := fn()
	if err != nil || !ok {
		if _, rerr := ct.tx.Exec(`ROLLBACK TO seat_write`); rerr != nil && err == nil {
			err = rerr
		}
	}
	if _, rerr := ct.tx.Exec(`RELEASE seat_write`); rerr != nil && err == nil {
		err = rerr
	}
	return ok, err
}

// partRatio is the ratio of part in the catalog copy, read when stale on the
// count's handle (countDB). Caller holds countMu.
func (e *Engine) partRatio(part string) int {
	return e.stationService.PartRatioOn(e.countDB(), part)
}

// drawRow writes a draw: one seat's share of the count as the rule decided it
// (in, out), with the seat's cart, generation, told stamp and state after
// read in the same statement (stationlog.AppendDraw). node nil is the cell's
// draw (seat 0). A failed write fails the count. Caller holds countMu.
func (e *Engine) drawRow(node *processes.Node, in protocol.StrokeInput, out protocol.StrokeOutcome) {
	d := stationlog.Draw{Rule: protocol.CountRuleVersion, In: in, Out: out}
	if ct := e.countTx; ct != nil {
		d.Reading, d.CatchUp = ct.reading, ct.catchUp
		if node != nil && ct.catchUp != "" {
			if at, there := ct.toldBefore[node.ID]; there {
				count := at.Count
				d.ToldBefore, d.CartBefore, d.CountBefore = at.Told, at.Cart, &count
			}
		}
	}
	var err error
	if node == nil {
		_, err = stationlog.Append(e.countDB(), stationlog.KindDraw, d)
	} else {
		d.Seat, d.Node = node.ID, node.CoreNodeName
		_, err = stationlog.AppendDraw(e.countDB(), d)
	}
	if err != nil {
		log.Printf("station log: draw at node %d: %v", d.Seat, err)
		e.countFailed(err)
	}
}

// countRead is a counted poll's count (plc.EventEmitter.CountRead), one
// transaction: the reading's row, the point's rows (r.Write, whose UPDATE
// carries the reading's key) and, for strokes of a style (a style and a delta
// above 0), the hourly row and the walk (countDelta). After the commit the
// strokes go on the bus as counted (CounterDeltaEvent.Counted: station health
// and the pages; the engine's subscriber counts nothing again) and the CATID
// monitor hears of them (noteCountedTick). Reports whether the count committed.
// A kill or a panic inside the count rolls it back with the point's last count,
// and the next pass counts the strokes once. The sim's mid-poll kill rig hears
// of the transaction (pollBegun, pollEnded; empty in a production build).
// PIN: TestCountedPoll_AKillBetweenAnyTwoStatementsLosesNothing
// PIN: TestCountedPoll_APanicInTheCountRollsThePollBack
func (e *Engine) countRead(r plc.CountedRead) bool {
	delta := CounterDeltaEvent{ReportingPointID: r.PointID, ProcessID: r.ProcessID, StyleID: r.ID.StyleID,
		Delta: r.Delta, NewCount: r.NewCount, Anomaly: r.Anomaly, CATID: r.ID.CATID, Kind: r.ID.Kind}
	strokes := r.ID.StyleID != 0 && r.Delta > 0
	err := e.inCountTx(func() error {
		pollBegun("point", r.PointID, r.NewCount, r.Delta)
		reading, err := e.readingRow(r)
		if err != nil {
			return err
		}
		ok, err := r.Write(e.countDB(), reading)
		if err != nil {
			return err
		}
		if !ok {
			return errCountRefused
		}
		if r.CatchUp != "" {
			e.countTx.catchUp, e.countTx.toldBefore = r.CatchUp, e.catchUpTolds(r.CatchUp, r.PLCName, r.TagName)
		}
		if !strokes {
			return nil
		}
		if e.hourlyTracker != nil {
			if err := e.hourlyTracker.HandleDelta(e.countDB(), delta); err != nil {
				return err
			}
		}
		e.countDelta(delta)
		return nil
	})
	pollEnded()
	if err != nil {
		if !errors.Is(err, errCountRefused) {
			log.Printf("ERROR: counted read of point %d rolled back, read again next pass: %v", r.PointID, err)
		}
		return false
	}
	e.endCountStop(r.PLCName, r.TagName)
	if strokes {
		delta.Counted = true
		e.Events.Emit(Event{Type: EventCounterDelta, Payload: delta})
		e.noteCountedTick(r.ProcessID, r.ID)
	}
	return true
}

// countLineRead is a station counter's counted read (plc.CountedLineRead),
// one transaction: the moved tags' readings (r.Write), the reading's row and,
// for strokes, the walk of the positions counted at it (countLineDelta) and the
// run-out the click ends when it is the deepest (deepenRunOut). A reading at a
// process with no position counted there has no draws. After the commit the
// strokes go on the bus as counted, for station health and the pages. Reports
// whether the count committed. The mid-poll kill rig hears of it as of
// countRead's.
func (e *Engine) countLineRead(r plc.CountedLineRead) bool {
	ev := LineCounterDeltaEvent{CounterID: r.CounterID, ProcessID: r.ProcessID, StyleID: r.ID.StyleID,
		CATID: r.ID.CATID, Kind: r.ID.Kind, Delta: r.Delta, Anomaly: r.Anomaly}
	err := e.inCountTx(func() error {
		pollBegun("counter", r.CounterID, 0, r.Delta)
		ok, err := r.Write(e.countDB())
		if err != nil {
			return err
		}
		if !ok {
			return errCountRefused
		}
		reading := stationlog.Reading{Process: r.ProcessID, Counter: r.CounterID, Style: r.ID.StyleID,
			CATID: r.ID.CATID, Delta: r.Delta, Anomaly: r.Anomaly, CatchUp: r.CatchUp, At: stationlog.Stamp(r.At)}
		for _, t := range r.Tags {
			if r.CatchUp != "" && e.countTx.toldBefore == nil {
				e.countTx.catchUp, e.countTx.toldBefore = r.CatchUp, e.catchUpTolds(r.CatchUp, r.PLCName, t.Name)
			}
			if t.Second {
				v := t.Value
				reading.Value2 = &v
			} else {
				reading.Value = t.Value
			}
		}
		if _, err := e.appendReading(reading); err != nil {
			return err
		}
		if r.Delta > 0 {
			e.countLineDelta(ev)
			return e.deepenRunOut(r)
		}
		return nil
	})
	pollEnded()
	if err != nil {
		if !errors.Is(err, errCountRefused) {
			log.Printf("ERROR: station counter %d read rolled back, read again next pass: %v", r.CounterID, err)
		}
		return false
	}
	for _, t := range r.Tags {
		e.endCountStop(r.PLCName, t.Name)
	}
	if r.Delta > 0 {
		ev.Counted = true
		e.Events.Emit(Event{Type: EventLineCounterDelta, Payload: ev})
	}
	return true
}

// deepenRunOut stores the production strokes since the counter's last click as
// its deepest run-out, on the open count, when they are more than it has had. A
// catch-up says nothing of them: its clicks came while nobody was reading.
// PIN: TestHealth_ACatchUpEndsNoRunOut
func (e *Engine) deepenRunOut(r plc.CountedLineRead) error {
	strokes := e.stationHealth.snapshot(r.CounterID, r.ProcessID).prodSinceClick
	if r.CatchUp != "" || strokes <= r.DeepestRunOut {
		return nil
	}
	return counters.SetDeepestRunOut(e.countDB(), r.CounterID, strokes)
}

// countTickEvent counts a tick that reached the bus uncounted (no counted
// poll's transaction behind it): the hourly row and the walk, one count.
func (e *Engine) countTickEvent(delta CounterDeltaEvent) {
	if err := e.inCountTx(func() error {
		if e.hourlyTracker != nil {
			if err := e.hourlyTracker.HandleDelta(e.countDB(), delta); err != nil {
				return err
			}
		}
		e.countDelta(delta)
		return nil
	}); err != nil {
		log.Printf("ERROR: counter delta rolled back: process=%d style=%d delta=%d: %v",
			delta.ProcessID, delta.StyleID, delta.Delta, err)
	}
}

// readingRow writes the open count's reading row (stationlog.KindReading),
// keeps its id for the count's draws and returns its key. Caller holds
// countMu.
func (e *Engine) readingRow(r plc.CountedRead) (stationlog.Ref, error) {
	return e.appendReading(stationlog.Reading{
		Process: r.ProcessID, Point: r.PointID, Style: r.ID.StyleID, CATID: r.ID.CATID,
		Value: r.NewCount, Delta: r.Delta, Anomaly: r.Anomaly, CatchUp: r.CatchUp, At: stationlog.Stamp(r.At),
	})
}

// appendReading writes a reading row in the open count, keeps its id for the
// count's draws and returns its key. Caller holds countMu.
func (e *Engine) appendReading(rd stationlog.Reading) (stationlog.Ref, error) {
	ref, err := stationlog.Append(e.countDB(), stationlog.KindReading, rd)
	if err != nil {
		return stationlog.Ref{}, err
	}
	if ct := e.countTx; ct != nil {
		ct.reading = ref.ID
	}
	return ref, nil
}
