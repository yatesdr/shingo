// Package corelink is what this Edge knows of Core itself: what Core said on its
// last heartbeat ack (the ask kinds it answers, whether it checks a late press,
// the station's name), when it was last heard, and the one rule for whether an
// ask goes to it (Takes). What Core said is kept in its row of feed_copy, so a
// station that restarts while Core is silent goes by the last ack, as one that
// did not. It is handed the station's clock, the write of that row and whether
// the held list names a load (New), and calls each with its lock free.
package corelink

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// Key is the word's row in feed_copy, beside the feeds'. It is no feed: Core
// sends it whole on every ack and nothing quotes it.
const Key = "core.says"

// clockTripWithin is how soon after its heartbeat an ack must come for this Edge
// to read its clock against Core's by it (readClockLocked). Half of it is the
// most the reading should be out by.
const clockTripWithin = 2 * time.Second

// Why Core does not get an ask, in the words a person reads of it on a tile, a
// toast or a note (Takes, Cannot).
var (
	// ErrCoreNotHeard ends when Core answers (engine.WaitsOnCore).
	ErrCoreNotHeard = errors.New("Core has not answered")
	// ErrCoreOlder ends when a person updates Core.
	ErrCoreOlder = errors.New("Core must be updated")
)

// NothingWasDone ends the sentence of an act refused with nothing sent that Core
// could still act on.
const NothingWasDone = ", nothing was done"

// NotTaken is an act refused because Core does not get it, with nothing sent:
// act as its screen names it, and why (Takes).
type NotTaken struct {
	act string
	why error
}

// Cannot is act refused for why.
func Cannot(act string, why error) error { return &NotTaken{act, why} }

func (err *NotTaken) Error() string {
	return "cannot " + err.act + " — " + err.why.Error() + NothingWasDone
}

func (err *NotTaken) Unwrap() error { return err.why }

// word is what Core says of itself: the ask kinds it answers, the kinds of act it
// takes from a station's log, whether it checks a late press, and the station's
// name for people.
type word struct {
	Asks        []string `json:"asks"`
	Acts        []string `json:"acts,omitempty"`
	KeepPresses bool     `json:"keep_presses"`
	StationName string   `json:"station_name"`
}

// Link is this Edge's link to Core, as the acks tell it.
type Link struct {
	now       func() time.Time
	save      func(store.FeedCopy) error
	namesLoad func() bool

	mu lockcheck.Mutex[lockorder.CoreLink]
	// said is Core's last word: an ack's or, until this run has one, the run
	// before's (Restore); nil for neither. A new word takes its place whole.
	said *word
	// kept is the word as its row holds it (Keep).
	kept string
	// lastAck is the local (monotonic) time of the last ack, zero until this run
	// has one; lastServerTS is Core's stamp on it.
	lastAck      time.Time
	lastServerTS time.Time
	// speaksFeeds is whether the last ack carried a Feeds map.
	speaksFeeds bool
	// clockOffset is this Edge's clock less Core's in milliseconds, as measured
	// last (readClockLocked); nil until this run has measured it.
	clockOffset *int64
	// logged is the link as the station log last said it: 0 nothing said this
	// run, 1 heard, -1 not heard (Turn).
	logged int8
}

// New is a link on which Core has said nothing. now is the clock acks are
// stamped with, save writes the word's row, and namesLoad reports whether the
// held list names a bin's load (TakesAct, ChecksLate).
func New(now func() time.Time, save func(store.FeedCopy) error, namesLoad func() bool) *Link {
	return &Link{now: now, save: save, namesLoad: namesLoad}
}

// Turn is the link becoming heard or not heard, as a row for the station log;
// Kind "" for no turn.
type Turn struct {
	Kind stationlog.Kind
	Body stationlog.Link
}

// Ack takes a heartbeat ack at now: all it says of Core, under one lock, so no
// reader has one part of the word without the other. asked is when the heartbeat
// it answers went, zero when that is not known. It returns the link's turn, and
// how long Core had been silent, zero on a run's first ack. The clock is
// monotonic: a wall-clock step should neither fake nor hide a silence.
// PIN: TestPress_MadeAsTheFirstAckIsTakenIsKept, TestOnCoreAck_HoldsTheStationName
func (l *Link) Ack(ack *protocol.EdgeHeartbeatAck, now, asked time.Time) (turn Turn, silent time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logged != 1 {
		l.logged = 1
		turn = Turn{Kind: stationlog.KindCoreHeard, Body: stationlog.Link{At: stationlog.Stamp(now)}}
		if !l.lastAck.IsZero() {
			turn.Body.LastAck = stationlog.Stamp(l.lastAck)
		}
	}
	if !l.lastAck.IsZero() {
		silent = now.Sub(l.lastAck)
	}
	name := l.nameLocked()
	if ack.DisplayName != nil { // none is no answer: the name held stands
		name = *ack.DisplayName
	}
	l.said = &word{Asks: ack.Asks, Acts: ack.Acts, KeepPresses: ack.KeepPresses, StationName: name}
	l.speaksFeeds = ack.Feeds != nil
	l.lastAck, l.lastServerTS = now, ack.ServerTS
	l.readClockLocked(now, asked, ack.ServerTS)
	return turn, silent
}

// readClockLocked measures this Edge's clock against Core's by the answer taken
// at now, stamped server on Core's clock: Core stamped it between the
// heartbeat's going and now, so the middle of the two is out by half that trip at
// most. A trip longer than clockTripWithin (a heartbeat the sender tried again, a
// queue at Core) measures nothing, and the last reading stands.
// PIN: TestOnCoreAck_ItReadsItsClockOffAPromptAnswer
func (l *Link) readClockLocked(now, asked, server time.Time) {
	trip := now.Sub(asked)
	if asked.IsZero() || trip > clockTripWithin {
		return
	}
	ms := now.Add(-trip / 2).Sub(server).Milliseconds()
	l.clockOffset = &ms
}

// Unheard is the turn to not heard, once: at now the last ack is older than
// after, and the log last said heard. A run that has heard no ack has none.
// PIN: TestCoreLink_WritesOneRowPerChange
func (l *Link) Unheard(now time.Time, after time.Duration) Turn {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logged != 1 || now.Sub(l.lastAck) <= after {
		return Turn{}
	}
	l.logged = -1
	return Turn{Kind: stationlog.KindCoreNotHeard,
		Body: stationlog.Link{At: stationlog.Stamp(now), LastAck: stationlog.Stamp(l.lastAck)}}
}

// Keep writes Core's word to its row where the row does not hold it.
// PIN: TestCoreSays_IsWrittenOnlyWhenItChanges, TestCoreSays_AWriteThatFailedIsTriedAgain
func (l *Link) Keep() error {
	l.mu.Lock()
	said, kept := l.said, l.kept
	l.mu.Unlock()
	body, err := json.Marshal(said)
	if err != nil {
		return fmt.Errorf("encode what Core says of itself: %w", err)
	}
	if kept == string(body) {
		return nil
	}
	if err := l.save(store.FeedCopy{Feed: Key, Body: string(body)}); err != nil {
		return err
	}
	l.mu.Lock()
	l.kept = string(body)
	l.mu.Unlock()
	return nil
}

// Restore puts the last run's word back from its row. It is not an ack: Heard
// stays false.
// PIN: TestCoreSays_APressAfterARestartWaitsForCore, TestCoreSays_OneThatCannotBeReadIsDropped
// PIN: TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck, TestKeepSpot_ACoreThatDoesNotAnswerIt
func (l *Link) Restore(body string) error {
	said := new(word)
	if err := json.Unmarshal([]byte(body), said); err != nil {
		return err
	}
	l.mu.Lock()
	l.said, l.kept = said, body
	l.mu.Unlock()
	return nil
}

// Takes is the one rule for whether Core answers asks of kind: nil when its last
// ack named it, this run's or the one before's; ErrCoreOlder when this run's did
// not; else ErrCoreNotHeard, as a Core that did not answer it in the run before
// may have been updated since. An ask is sent only on nil. A Core put back to
// an older version meanwhile refuses a kind it has not got
// (protocol.AnswerUnknownKind).
// PIN: TestCoreAnswers_AnOlderCoreGetsNoPress, TestKeepSpot_ACoreThatDoesNotAnswerIt
func (l *Link) Takes(kind string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.said != nil && slices.Contains(l.said.Asks, kind):
		return nil
	case !l.lastAck.IsZero():
		return ErrCoreOlder
	}
	return ErrCoreNotHeard
}

// TakesAct reports whether a press of kind goes to Core as a row of the station's log
// (EdgeHeartbeatAck.Acts): this run's last ack named it. Until this run has one, a Core
// that took any in the run before counts, and one with no word at all whose held list
// names a load. The first ack that names no such kind ends the press
// (shingoedge/engine answerUntaken).
// PIN: TestActs_WhichCoreGetsThePressAsARow, TestActs_ACoreThatTakesNoneIsAnsweredForHere
func (l *Link) TakesAct(kind string) bool {
	l.mu.Lock()
	said, heard := l.said, !l.lastAck.IsZero()
	l.mu.Unlock()
	switch {
	case said == nil:
		return l.namesLoad()
	case !heard:
		return len(said.Acts) > 0
	}
	return slices.Contains(said.Acts, kind)
}

// ChecksLate reports whether Core is known to check a press against what it
// names however late it comes (EdgeHeartbeatAck.KeepPresses): by its last word,
// else by a held list that names a load. A bins row that names one shows
// nothing: an older Core names it there too, and acts on a late CLEAR whatever
// stands there by then.
// PIN: TestCoreAnswers_WithNoWordOfCore, TestUnhold_IsTakenBeforeCoresFirstAck
func (l *Link) ChecksLate() bool {
	l.mu.Lock()
	said := l.said
	l.mu.Unlock()
	if said != nil {
		return said.KeepPresses
	}
	return l.namesLoad()
}

// Heard reports whether this run has had an ack.
func (l *Link) Heard() bool {
	ack, _ := l.LastAck()
	return !ack.IsZero()
}

// HeardWithin reports whether an ack came at most d ago. An ask a pass repeats
// waits on it: with Core away each one would sit on the outbox behind the last,
// all to be read when Core is back, and on the run before's word it would go to a
// Core that may have been put back since.
// PIN: TestKeepSpot_ACoreThatIsAwayIsNotAsked, TestKeepSpot_ACoreThatDoesNotAnswerIt
func (l *Link) HeardWithin(d time.Duration) bool {
	ack, _ := l.LastAck()
	return !ack.IsZero() && l.now().Sub(ack) <= d
}

// LastAck is the local time of the last ack and Core's stamp on it, zero times
// before this run's first.
func (l *Link) LastAck() (local, server time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastAck, l.lastServerTS
}

// SpeaksFeeds reports whether the last ack came from a Core that answers feed
// digests, false before this run's first.
func (l *Link) SpeaksFeeds() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.speaksFeeds
}

// ClockOffsetMS is this Edge's clock less Core's as this run last measured it
// (readClockLocked), nil where it has not.
func (l *Link) ClockOffsetMS() *int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.clockOffset
}

// StationName is the station's name for people as Core last said it, "" for
// none.
func (l *Link) StationName() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nameLocked()
}

func (l *Link) nameLocked() string {
	if l.said == nil {
		return ""
	}
	return l.said.StationName
}
