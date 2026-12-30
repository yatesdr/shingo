package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"runtime/debug"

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
	// err is the first statement that failed: the count rolls back.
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
// the memory changes it defers run after the commit. fn's error, a statement
// that failed (countFailed) or a panic rolls the transaction back and runs none of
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
		if err != nil {
			e.countFailed(err)
		}
		return err
	}
	return e.runCountTx(word, fn)
}

// underCount runs fn under countMu, given back when fn returns or panics.
// PIN: TestCountLock_APanicUnderItGivesItBack
func underCount(e *Engine, fn func()) {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	fn()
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

// countFailed marks the open count or word failed by err, a read's as much as a
// write's: it rolls back, and who opened it logs the first such err. With none
// open it logs err itself. Caller holds countMu.
// PIN: TestCountedPoll_AStatementThatFailsOnceLosesNothing
func (e *Engine) countFailed(err error) {
	switch ct := e.countTx; {
	case ct == nil:
		log.Print(err)
	case ct.err == nil:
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
		e.countFailed(fmt.Errorf("station log: draw at node %d: %w", d.Seat, err))
	}
}

// countRead is a counted poll's count (plc.EventEmitter.CountRead), a
// production counter's or a station's, one transaction: the reading's row, the
// counter's rows (r.Write, given the reading's key), for strokes of a style the
// hour's row and the walk (countDelta), and the run-out a station's click ends
// (endRunOut). After the commit the strokes go on the bus, for the pages, and a
// production counter's tell the CATID monitor (noteCountedTick). Reports
// whether the count committed. A statement that fails, a kill or a panic inside
// it rolls it back with the counter's last count, and the next pass counts the
// strokes once; one that fails is shown until a count commits (notCounted). The
// sim's mid-poll kill rig hears of it (pollBegun).
// PIN: TestCountedPoll_AKillBetweenAnyTwoStatementsLosesNothing
// PIN: TestCountedPoll_APanicInTheCountRollsThePollBack
func (e *Engine) countRead(r plc.CountedRead) bool {
	delta := CounterDeltaEvent{ReportingPointID: r.PointID, CounterID: r.CounterID, ProcessID: r.ProcessID,
		StyleID: r.ID.StyleID, Delta: r.Delta, Anomaly: r.Anomaly, CATID: r.ID.CATID, Kind: r.ID.Kind}
	if len(r.Tags) > 0 {
		delta.NewCount = r.Tags[0].Value
	}
	strokes := r.ID.StyleID != 0 && r.Delta > 0
	var stack []byte
	err := e.inCountTx(func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err, stack = fmt.Errorf("a panic: %v", p), debug.Stack()
			}
		}()
		pollBegun(r)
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
		e.countTx.catchUp = r.CatchUp
		for _, t := range r.Tags {
			if r.CatchUp != "" && e.countTx.toldBefore == nil {
				e.countTx.toldBefore = e.catchUpTolds(r.CatchUp, r.PLCName, t.Name)
			}
		}
		if strokes {
			// A station counter's strokes are not the line's parts.
			// PIN: TestStationStroke_WritesNoHourlyRowAndNoLastPart
			if r.CounterID == 0 && e.hourlyTracker != nil {
				if err := e.hourlyTracker.HandleDelta(e.countDB(), delta); err != nil {
					return err
				}
			}
			e.countDelta(delta)
		}
		return e.endRunOut(r)
	})
	pollEnded()
	if err != nil {
		if !errors.Is(err, errCountRefused) {
			notCounted(e, r, delta.source(), err, stack)
		}
		return false
	}
	for _, t := range r.Tags {
		e.endCountStop(r.PLCName, t.Name)
		e.stationHealth.onCount(r.PLCName, t.Name, "")
	}
	if strokes {
		e.Events.Emit(Event{Type: EventCounterDelta, Payload: delta})
		// A station's strokes decide no changeover: the part it reads leaves the
		// bin, not the line. PIN: TestStationStroke_NeverPokesTheCutover
		if r.CounterID == 0 {
			e.noteCountedTick(r.ProcessID, r.ID)
		}
	}
	return true
}

// notCounted is a read r of source whose count err rolled back: on the strip
// (stationHealthItems), its counter stopped as by a read that failed, and in
// the journal at the first of a streak, with stack where a panic failed it. The
// next pass reads the strokes again. Not under countMu.
// PIN: TestCountedPoll_ACountThatAlwaysFailsIsShown
func notCounted(e *Engine, r plc.CountedRead, source string, err error, stack []byte) {
	first := false
	why := err.Error()
	for _, t := range r.Tags {
		if e.stationHealth.onCount(r.PLCName, t.Name, why) {
			first = true
		}
		err = errors.Join(err, e.noteCountStop(r.PLCName, t.Name))
	}
	if first {
		log.Printf("ERROR: counted read of %s rolled back; nothing is counted until a pass can, and it counts the strokes since: %v\n%s",
			source, err, stack)
	}
}

// endRunOut ends the run-out a station counter's read ends, on the open count:
// the judged strokes since its last click join its recent run-outs, whose
// deepest is stored when it moved. A catch-up, with clicks or without, ends
// them and teaches nothing: they were made while nobody read the station.
// PIN: TestHealth_ACatchUpEndsNoRunOut, TestHealth_AStopIsForgottenWithItsDays
func (e *Engine) endRunOut(r plc.CountedRead) error {
	if r.CounterID == 0 || (r.Delta <= 0 && r.CatchUp == "") {
		return nil
	}
	s := e.stationHealth.snapshot(r.CounterID, r.ProcessID)
	recent := s.runOuts
	if r.CatchUp == "" {
		recent = recent.ended(s.judged, r.At, r.DeepestRunOut)
	}
	e.afterCount(func() { e.stationHealth.endRunOut(r.CounterID, r.ProcessID, recent) })
	if r.CatchUp != "" || recent.deepest() == r.DeepestRunOut {
		return nil
	}
	return counters.SetDeepestRunOut(e.countDB(), r.CounterID, recent.deepest())
}

// readingRow writes the open count's reading row (stationlog.KindReading),
// keeps its id for the count's draws and returns its key. Caller holds
// countMu.
func (e *Engine) readingRow(r plc.CountedRead) (stationlog.Ref, error) {
	rd := stationlog.Reading{Process: r.ProcessID, Point: r.PointID, Counter: r.CounterID, Style: r.ID.StyleID,
		CATID: r.ID.CATID, Delta: r.Delta, Anomaly: r.Anomaly, CatchUp: r.CatchUp, At: stationlog.Stamp(r.At)}
	for _, t := range r.Tags {
		if t.Second {
			v := t.Value
			rd.Value2 = &v
		} else {
			rd.Value = t.Value
		}
	}
	ref, err := stationlog.Append(e.countDB(), stationlog.KindReading, rd)
	if err != nil {
		return stationlog.Ref{}, err
	}
	e.countTx.reading = ref.ID
	return ref, nil
}
