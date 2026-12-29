package acts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"

	"shingocore/asks"
	"shingocore/internal/fault"
	"shingocore/internal/lockorder"
	"shingocore/store/messaging"
	"shingocore/store/stationlog"
)

// maxTries is how often Core tries an act before it closes it as one it could
// not do. tryEvery is the least time between two of them, and from an act's close
// to its answer's second sending: a heartbeat less what one may be early by. A
// station's list starts each, so an act Core cannot do is answered with the
// station's third list or so.
const (
	maxTries = stationlog.ActTries
	tryEvery = 55 * time.Second
)

// stopWait is how long Stop waits for the acts being run.
const stopWait = 5 * time.Second

// firstKinds are the kinds a station writes its first acts of. Core names none
// on its ack until each has a door (Runner.Kinds).
var firstKinds = []string{protocol.AskBinLoad, protocol.AskBinClear, protocol.AskBinPush, protocol.AskBinCount}

// Store is what the runner needs of Core's database: an act's steps as
// store/stationlog has them.
type Store interface {
	messaging.Execer
	Begin() (*sql.Tx, error)
	TakeActs(station string, l protocol.LogActs, every time.Duration) (passed, again []string, err error)
	NextAct(station string, now time.Time, every time.Duration) (*stationlog.OpenAct, error)
	ReadAct(station, act string) (stationlog.ActRow, bool, error)
	GiveBackActTry(station, act string, tries int) (times int, err error)
}

// Answer sends the answer to an act on ex, addressed to its station, the
// envelope's correlation id the act's uuid.
type Answer func(ex messaging.Execer, station, act string, a *protocol.EdgeAnswer) error

// Runner runs the acts of the stations' logs: one at a time a station, on a
// goroutine of the station's own, so a page or a heartbeat waits for no act and
// one station's act for no other's. The lowest that may run goes first
// (stationlog.NextAct): one Core could not do is passed until its next try by
// every act that is not at its window, on its bin or behind it. The station's list
// starts it (Take): an act the station has not named since Core started is not
// run. It has no timer.
// PIN: TestRunner_ADoorThatHangsHoldsItsStationsActsAlone
// PIN: TestRunner_APressCoreCannotDoHoldsItsOwnWindowAndBinAlone
type Runner struct {
	db     Store
	answer Answer
	rows   func(names []string) ([]protocol.NodeBinsRow, error)

	mu       lockcheck.Mutex[lockorder.Acts]
	doors    map[string]Door
	work     map[string]*work
	reading  func() bool
	stopping bool
	running  sync.WaitGroup
}

// work is a station's: whether its goroutine runs, and what is closed as that one
// ends (done), whether a list has come since it last looked (more), the closed acts
// whose answers are to go again, and since when, by the wall's clock, it has been
// at the act it runs now.
type work struct {
	running, more bool
	done          chan struct{}
	again         []string
	since         time.Time
}

// NewRunner returns a runner over db that answers through answer, with rows the
// read of Core's current rows for the nodes of a refusal that is sent again.
func NewRunner(db Store, answer Answer, rows func(names []string) ([]protocol.NodeBinsRow, error)) *Runner {
	return &Runner{db: db, answer: answer, rows: rows, doors: map[string]Door{}, work: map[string]*work{}}
}

// Register makes each of doors, by ask kind, the one that runs that kind's acts.
func (r *Runner) Register(doors map[string]Door) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for kind, door := range doors {
		r.doors[kind] = door
	}
}

// Kinds is every kind of act this Core takes, sorted, for the heartbeat ack:
// none until the first four each have a door, so no station writes a CLEAR that
// Core takes behind a LOAD that it does not.
// PIN: TestRunner_NamesNoKindUntilTheFirstFourHaveADoor
func (r *Runner) Kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	kinds := make([]string, 0, len(r.doors))
	for k := range r.doors {
		kinds = append(kinds, k)
	}
	for _, k := range firstKinds {
		if !slices.Contains(kinds, k) {
			return nil
		}
	}
	slices.Sort(kinds)
	return kinds
}

// HoldWhile has the runner start no act while reading reports true: Core is still
// reading what waited for it, and a later list may be among it. CaughtUp starts
// what waited. Set before Core reads its first message.
// PIN: TestRunner_WaitsWhileCoreCatchesUp
func (r *Runner) HoldWhile(reading func() bool) { r.reading = reading }

// Take takes a station's list of the acts that wait (stationlog.TakeActs), read
// after its rows were, and starts the station's goroutine where the list names
// any. nil, a station that cannot say, does nothing. It runs no act itself.
//
// Only a heartbeat's list (beat) has a closed act answered again. A station sends
// the pages of a backlog without waiting for Core, and each names every act that
// waited then, so a page's list names acts whose answers are on their way however
// long ago Core closed them.
// PIN: TestActs_APagesListIsTakenOnceItsRowsAreIn (messaging)
func (r *Runner) Take(station string, l *protocol.LogActs, beat bool) {
	if l == nil {
		return
	}
	owed, again, err := r.db.TakeActs(station, *l, tryEvery)
	if err != nil {
		log.Printf("acts: %s's list of %d acts at row %d/%d not taken: %v", station, len(l.Acts), l.Era, l.Row, err)
		return
	}
	if len(l.Acts) == 0 {
		return
	}
	if beat {
		owed = append(owed, again...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.work[station]
	if w == nil {
		w = &work{}
		r.work[station] = w
	}
	w.more = true
	for _, act := range owed {
		if !slices.Contains(w.again, act) {
			w.again = append(w.again, act)
		}
	}
	r.startLocked(station, w)
}

// CaughtUp starts every station whose list came while Core read what waited, and
// calls tried, on a goroutine of its own, once each such list's acts that may run
// have had a try.
// PIN: TestRunner_WaitsWhileCoreCatchesUp
func (r *Runner) CaughtUp(tried func()) {
	r.mu.Lock()
	var at []chan struct{}
	for station, w := range r.work {
		r.startLocked(station, w)
		if w.running {
			at = append(at, w.done)
		}
	}
	r.mu.Unlock()
	go func() {
		for _, done := range at {
			<-done
		}
		tried()
	}()
}

// heldLocked reports whether no act may start: Core is stopping, or still reading
// what waited for it.
func (r *Runner) heldLocked() bool {
	return r.stopping || r.reading != nil && r.reading()
}

func (r *Runner) startLocked(station string, w *work) {
	if w.running || r.heldLocked() {
		return
	}
	w.running, w.done = true, make(chan struct{})
	r.running.Add(1)
	go func(done chan struct{}) {
		defer r.running.Done()
		defer close(done)
		r.run(station)
	}(w.done)
}

// Stop starts no more acts, and waits for those being run, for stopWait at the
// most: an act cut short is run again when the station next names it.
// PIN: TestRunner_StopWaitsForTheActInHandAndStartsNoMore
func (r *Runner) Stop() {
	r.mu.Lock()
	r.stopping = true
	r.mu.Unlock()
	select {
	case <-r.Idle():
	case <-time.After(stopWait):
		log.Printf("acts: an act is still running %s after the stop; its station is answered when Core is back", stopWait)
	}
}

// Idle is closed once no act is being run: Stop waits for it, and so does a
// scenario before it looks at what an act did.
func (r *Runner) Idle() <-chan struct{} {
	done := make(chan struct{})
	go func() { r.running.Wait(); close(done) }()
	return done
}

// Watch puts the runner on the freeze watch: a door that hangs holds its station's
// acts, and no other alarm sees it. Before the watch runs.
// PIN: TestRunner_ADoorThatHangsHoldsItsStationsActsAlone
func (r *Runner) Watch(w *liveness.Watch) {
	w.Condition("a press of a station", "a press of a station has been running for %s, and the station's others wait for it", r.runningLong)
}

// runningLong is how long the act that has run longest has been running as of
// now, 0 until that is liveness.Limit.
func (r *Runner) runningLong(now time.Time) (long time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.work {
		if w.running && !w.since.IsZero() {
			long = max(long, now.Sub(w.since))
		}
	}
	if long < liveness.Limit {
		return 0
	}
	return long
}

// run is a station's goroutine: the answers to send again, then the acts, one
// after another, until none may run and no list has come since.
func (r *Runner) run(station string) {
	for {
		again, ok := r.next(station)
		if !ok {
			return
		}
		for _, act := range again {
			if err := r.sendAgain(station, act); err != nil {
				log.Printf("acts: %s's act %s: send its answer again: %v", station, act, err)
			}
		}
		if r.runOne(station) {
			r.mu.Lock()
			r.work[station].more = true
			r.mu.Unlock()
		}
	}
}

// next takes what a station's goroutine is to do now; ok is false when it is to
// end. Held (heldLocked), it leaves what is left for the one that starts it next.
func (r *Runner) next(station string) (again []string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.work[station]
	if r.heldLocked() {
		w.running = false
		return nil, false
	}
	if !w.more {
		delete(r.work, station)
		return nil, false
	}
	again, w.again, w.more = w.again, nil, false
	w.since = time.Now()
	return again, true
}

// runOne runs the lowest act of the station that may run now, and reports whether
// there was one: another may, whatever became of it. An act tried now is no longer
// one that may, so a station's goroutine ends.
func (r *Runner) runOne(station string) bool {
	next, err := r.db.NextAct(station, clock.Now(), tryEvery)
	if err != nil {
		log.Printf("acts: %s's next act: %v", station, err)
		return false
	}
	if next == nil {
		return false
	}
	taken := false
	// Tried so often and still open, its tries ended with Core each time: a door
	// that stops Core is not run a fourth time.
	res := asks.CouldNot("do this", errors.New("Core stopped in the middle of each try"))
	if next.Tries <= maxTries {
		res = r.do(station, next, &taken)
	}
	if taken && res.Status == protocol.AnswerOK {
		return true
	}
	if err := r.notTaken(station, next, res); err != nil && !errors.Is(err, stationlog.ErrActClosed) {
		log.Printf("acts: %s's %s %s: close it: %v", station, next.Kind, next.Act, err)
	}
	return true
}

// refused reports an answer that says no, and will say no on every try: a
// refusal, or a kind this Core does not know.
func refused(res asks.Result) bool {
	return res.Status >= 400 && res.Status < 500 || res.Status == protocol.AnswerUnknownKind
}

// do runs next through its door; taken is set once the door has closed it.
func (r *Runner) do(station string, next *stationlog.OpenAct, taken *bool) asks.Result {
	a := Act{Station: station, Era: next.Era, Row: next.Row}
	if err := json.Unmarshal(next.Body, &a.LogAct); err != nil {
		return asks.CouldNot("read this press", err)
	}
	r.mu.Lock()
	door := r.doors[a.Kind]
	r.mu.Unlock()
	if door == nil {
		return asks.Result{Status: protocol.AnswerUnknownKind, Sentence: fmt.Sprintf("Core does not answer %q — nothing was done", a.Kind)}
	}
	before, err := r.before(station, a.LogAct)
	if err != nil {
		return asks.CouldNot("read the press before this one", err)
	}
	a.Before = before
	return door.run(a, func(tx *sql.Tx, o Outcome) error {
		yes, err := asks.Result{Status: protocol.AnswerOK, Body: o.Body}.Answer(a.Kind)
		if err != nil {
			return err
		}
		yes.Act = &protocol.ActAnswer{Act: a.Act, Count: o.Count, AsOfEra: o.AsOfEra, AsOf: o.AsOf}
		if err := r.close(tx, station, next, yes); err != nil {
			return err
		}
		*taken = true
		return nil
	})
}

// before is the act a is judged behind, as Core closed it, nil for none: the one
// it was pressed behind (LogAct.Behind). One that was not taken is looked past
// where a rests nothing on it: a COUNT, and one of a's own kind, which a says
// again. a is judged then on what the act before that one left, and so on down,
// so a PUSH behind a COUNT behind a LOAD stands or falls with the LOAD. One Core
// does not know, has not closed, or holds no log row of, which alone says what it
// was behind, was not taken and is not looked past. One statement an act. The
// chain should end: a station names an act it already held (shingo-edge/engine
// writeAct).
// PIN: TestRunner_ALaterActIsHandedTheOneItWasPressedBehind
func (r *Runner) before(station string, a protocol.LogAct) (*Closed, error) {
	for act := a.Behind; act != ""; {
		row, known, err := r.db.ReadAct(station, act)
		if err != nil {
			return nil, err
		}
		if !known {
			return &Closed{Act: act}, nil
		}
		kind := row.Answer.Kind
		if row.Answer.Status == protocol.AnswerOK || !row.Closed || !row.InLog || kind != protocol.AskBinCount && kind != a.Kind {
			return closed(act, row)
		}
		act = row.Behind
	}
	return nil, nil
}

// closed is act, which Core holds as row, as a later one is judged on it.
func closed(act string, row stationlog.ActRow) (*Closed, error) {
	c := &Closed{Act: act, Bin: row.Bin, Why: row.Answer.Sentence}
	if row.Answer.Status != protocol.AnswerOK {
		return c, nil
	}
	// The load, where the ask's body names one.
	var left struct {
		DeltaEpoch int64 `json:"delta_epoch"`
	}
	if len(row.Answer.Body) > 0 {
		if err := json.Unmarshal(row.Answer.Body, &left); err != nil {
			return nil, fmt.Errorf("the answer to act %s: %w", act, err)
		}
	}
	c.Taken, c.Epoch = true, left.DeltaEpoch
	return c, nil
}

// notTaken settles an act its door did not take. A refusal closes it. One Core
// could not do stays open to be tried again, and the last try closes it with that
// answer. A try the connection failed is given back (fault.Connection) and is the
// last once ActGivenBack have been; one that cannot be given back stays counted.
// PIN: TestRunner_WhatEachAnswerLeavesOfAnAct
// PIN: TestRunner_APressCoreCannotDoHoldsItsOwnWindowAndBinAlone
func (r *Runner) notTaken(station string, next *stationlog.OpenAct, res asks.Result) error {
	if !refused(res) {
		if res.Err == nil {
			res = asks.CouldNot("do this", fmt.Errorf("its door answered %d and closed nothing", res.Status))
		}
		log.Printf("acts: %s's %s %s, row %d/%d, try %d: %s: %v", station, next.Kind, next.Act, next.Era, next.Row,
			next.Tries, res.Sentence, res.Err)
		if p := (*fault.Panic)(nil); errors.As(res.Err, &p) {
			log.Printf("acts: %s", p.Stack)
		}
		last := next.Tries >= maxTries
		if fault.Of(res.Err) == fault.Connection {
			times, err := r.db.GiveBackActTry(station, next.Act, next.Tries)
			if err != nil && !last {
				return err
			}
			last = err != nil || times >= stationlog.ActGivenBack
		}
		if !last {
			return nil
		}
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := res.Answer(next.Kind)
	if err != nil {
		return err
	}
	a.Act = &protocol.ActAnswer{Act: next.Act}
	if err := r.close(tx, station, next, a); err != nil {
		return err
	}
	return tx.Commit()
}

// close closes next with a, and puts a on Core's outbox beside it: the station
// is told of each act Core closed, however Core stops.
// PIN: TestRunner_AStopBetweenTheDoorsCommitAndTheAnswer
func (r *Runner) close(tx *sql.Tx, station string, next *stationlog.OpenAct, a *protocol.EdgeAnswer) error {
	if err := stationlog.CloseAct(tx, station, next, a); err != nil {
		return err
	}
	return r.answer(tx, station, next.Act, a)
}

// sendAgain answers a closed act the station still names with what it was closed
// with, a refusal with Core's rows for its node as they are now. An act closed
// because the station no longer named it has no answer: it was not done.
func (r *Runner) sendAgain(station, act string) error {
	row, known, err := r.db.ReadAct(station, act)
	if err != nil || !known || !row.Closed {
		return err
	}
	a := row.Answer
	if a.Status == 0 {
		a.Status, a.Sentence = protocol.AnswerFailed, "Core did not do this. Press again."
	}
	if a.Act == nil {
		a.Act = &protocol.ActAnswer{Act: act}
	}
	if a.Status >= 400 && a.Status < 500 && row.Node != "" && r.rows != nil {
		if a.Rows, err = r.rows([]string{row.Node}); err != nil {
			return fmt.Errorf("read the bins at %s: %w", row.Node, err)
		}
	}
	return r.answer(r.db, station, act, &a)
}
