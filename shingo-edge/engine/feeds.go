package engine

import (
	"fmt"
	"sort"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingo/protocol/resend"
	"shingoedge/corecopy"
	"shingoedge/corelink"
	"shingoedge/internal/lockorder"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// feeds.go — the Edge's half of the feed digests (protocol/feeds.go has the rule).
//
// No goroutine and no timer. The heartbeat asks FeedDigests what this Edge holds;
// the ack handler calls OnCoreAck with Core's answer. What this Edge holds of
// Core's feeds is in corecopy, and what Core said of itself in corelink; the
// resend guard for what this Edge owns is here.

const (
	// feedAckGap is the silence after which the next ack reconciles orders.
	// Core's order projections live 5 minutes on the wire and Core calls a
	// station stale only after 15, so a projection pushed during a 5-15
	// minute outage expired with nothing to repair it. Four minutes sits
	// inside the data TTL and well under the stale threshold.
	feedAckGap = 4 * time.Minute
)

// feedBook is what this Edge owns and Core holds a copy of, and what this process
// sent Core.
type feedBook struct {
	mu lockcheck.Mutex[lockorder.Feeds]
	// owned is the cache of every Edge-owned family (owned.go): what this Edge
	// holds, what the last heartbeat quoted and what Core held at the last ack.
	// ownedSeq orders its builds; ownedFloorAt is when every family was last
	// built together (ownedFloor).
	owned        map[string]*ownedHeld
	ownedSeq     uint64
	ownedFloorAt time.Time
	// ours is the heartbeats and registers this process sent Core, which
	// TakeCoreAnswer matches Core's answers against (answer_gate.go).
	ours coreAsks
	// sent and flags are the Edge's side of the resend guard, for the data
	// this Edge owns and sends to Core (owned.go: its plant claims, its bins
	// watch list, its cell catalog): the same rule Core applies to its feeds
	// (protocol/resend).
	sent  map[string]*resend.Record
	flags map[string]string
	// reconcile is what an ack after a gap runs; nil means StartupReconcile.
	// A field so a test can count it.
	reconcile func() error
	// now is this Edge's feed clock (clock): it stamps acks, ages the held
	// copies and times the resend guard; nil means time.Now. A field
	// so a test can run the Edge's clock ahead of or behind Core's — the rig
	// cannot shift one container's wall clock.
	now func() time.Time
	// sign is the bins sign as the boards were last told it (lookAtSign).
	sign signSaid
	// ackObserver is told after every ack (SetCoreAckObserver); nil for none.
	ackObserver func()
}

// newCoreCopies is what this Edge holds of Core's feeds. The refusals, the scene
// and the sourcing verdicts have stores of their own, whose digest is read at each
// heartbeat; the node list and Core's word on itself are read back by who holds
// them.
func newCoreCopies(e *Engine, build string) *corecopy.Copies {
	return corecopy.New(corecopy.Wiring{
		DB:    e.db,
		Build: build,
		Now:   e.feeds.clock,
		Logf:  func(format string, args ...any) { e.logFn(format, args...) },
		Quote: map[string]func() (string, bool){
			protocol.FeedRefusals: e.refusalsDigest,
			protocol.FeedScene: func() (string, bool) {
				rev := e.SceneRevision()
				e.copies.Note(protocol.FeedScene, rev) // so the ack can confirm it
				return rev, true
			},
			protocol.FeedSourcing: e.sourcingDigest,
		},
		Restore: map[string]func(string) error{
			protocol.FeedNodes: func(body string) error { return restoreNodeList(e, body) },
			corelink.Key:       func(body string) error { return e.link.Restore(body) },
		},
		Aged: e.announceCrossings,
	})
}

// newCoreLink is this Edge's link to Core, on its feed clock.
func newCoreLink(e *Engine) *corelink.Link {
	return corelink.New(e.feeds.clock, e.db.SaveFeedCopy, func() bool { return e.copies.HeldBinNamesLoad() })
}

// announceCrossings says that a held copy became old, or stopped being it
// (corecopy Wiring.Aged): one board nudge for the station feeds, and the
// containment event (whose page reloads on it; every station takes it too).
func (e *Engine) announceCrossings(board, containment bool) {
	if board {
		e.nudgeBoards()
	}
	if containment {
		e.Events.Emit(Event{Type: EventContainmentUpdated, Timestamp: time.Now(),
			Payload: ContainmentUpdatedEvent{Digest: e.copies.Digest(protocol.FeedContainment)}})
	}
}

// ageFeeds is the heartbeat tick's look at the held copies, and at the Core
// link: an ack older than corecopy.FeedAsOfAfter after one was heard is Core not
// heard.
func (e *Engine) ageFeeds() {
	now := e.feeds.clock()
	turn := e.link.Unheard(now, corecopy.FeedAsOfAfter)
	e.copies.Age(now)
	e.logLink(turn)
}

// logLink writes the Core link's turn to the station log.
func (e *Engine) logLink(t corelink.Turn) {
	if t.Kind == "" {
		return
	}
	if _, err := stationlog.Append(e.db.DB, t.Kind, t.Body); err != nil {
		e.logFn("station log: %s: %v", t.Kind, err)
	}
}

// clock is this Edge's feed clock: the time an ack is stamped with, the held
// copies are aged against, and the resend guard reads.
func (b *feedBook) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// sendDue reports whether an Edge-owned key whose digest Core does not hold
// should be sent now, and records the send, under the resend guard Core applies
// to its feeds (protocol/resend), on the book's clock. The same digest inside
// the guard is in flight and held back, unless Core held it and now quotes
// otherwise (a restarted Core): then it goes at once. A third send in a row
// raises a flag. When quoted (Core's digest for the key) is any copy sent
// since the last one Core proved (resend.Record.Quoted, Core's rule), the
// streak starts over and the flag clears: Core's answer is as old as its ack,
// and a key whose value moves on every heartbeat is not stuck. A Core frozen
// at one digest is believed once.
// PIN: TestSendDue_AQuoteOfAnOlderSendConverges, TestSendDue_AFrozenQuoteStillFlags
func (e *Engine) sendDue(key, digest, quoted string) bool {
	now := e.feeds.clock()
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	rec := e.feeds.sentLocked(key)
	if rec.Quoted(quoted) {
		delete(e.feeds.flags, key)
	}
	if !rec.Send(digest, quoted, now) {
		return false
	}
	if rec.NotConverging() {
		if e.feeds.flags == nil {
			e.feeds.flags = map[string]string{}
		}
		if _, flagged := e.feeds.flags[key]; !flagged {
			e.logFn("feeds: %s sent to Core %d times in a row without converging", key, rec.Streak())
		}
		e.feeds.flags[key] = fmt.Sprintf("%s not converging: sent %d times", key, rec.Streak())
	}
	return true
}

// recordPush records a send of an Edge-owned key made outside sendDue (the
// claims publisher's publish on a save), as Core records its own: a quote of
// it converges, and the resend guard and the streak are left alone.
func (e *Engine) recordPush(key, digest string) {
	now := e.feeds.clock()
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	e.feeds.sentLocked(key).Pushed(digest, now)
}

// converged records that Core quoted an Edge-owned key back with the digest
// this Edge holds: the streak ends and any flag on it clears.
func (e *Engine) converged(key string) {
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	if rec := e.feeds.sent[key]; rec != nil {
		rec.Converged()
	}
	delete(e.feeds.flags, key)
}

// heldByCore records that Core holds digest for an Edge-owned key, learned
// from something other than an ack's quote: the bins snapshot names the watch
// list it answers. It is a quote like an ack's: any copy sent since the last
// one proved ends the streak, and when it is the last send, a Core that
// restarts before its next ack is healed on its first one (resend.Record: a
// held send quoted otherwise was lost). PIN:
// TestHeldByCore_AnOlderSendEndsTheStreak and
// TestSendDue_ARestartedCoreIsHealedAtOnce.
func (e *Engine) heldByCore(key, digest string) {
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	if rec := e.feeds.sent[key]; rec != nil && rec.Quoted(digest) {
		delete(e.feeds.flags, key)
	}
}

// FeedFlags is the Edge's flag list, for /status and Diagnostics: the
// Edge-owned keys flagged as not converging, then the start's schema drift
// (store.DriftAtBoot), which stands until a start finds none.
func (e *Engine) FeedFlags() []string {
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	out := make([]string, 0, len(e.feeds.flags))
	for _, text := range e.feeds.flags {
		out = append(out, text)
	}
	sort.Strings(out)
	return append(out, e.db.DriftAtBoot()...)
}

// LastCoreAck returns the local time of the last heartbeat ack and Core's
// server stamp on it; zero times before the first ack. In production only an ack
// TakeCoreAnswer took reaches OnCoreAck, so it is this process's.
func (e *Engine) LastCoreAck() (local, server time.Time) { return e.link.LastAck() }

// SetCoreAckObserver installs fn, called after every heartbeat ack is taken
// (OnCoreAck): after LastCoreAck has moved, outside the book's lock, on the
// ack's goroutine, so it must not block. It is how a reader of the Core link
// learns the ack arrived without polling LastCoreAck; the www robot stream
// says {available} from it. nil removes it. PIN:
// TestOnCoreAck_TellsTheObserverAfterTheAckMoved.
func (e *Engine) SetCoreAckObserver(fn func()) {
	e.feeds.mu.Lock()
	e.feeds.ackObserver = fn
	e.feeds.mu.Unlock()
}

// sentLocked is the send record of one Edge-owned key, made when there is none.
func (b *feedBook) sentLocked(key string) *resend.Record {
	if b.sent == nil {
		b.sent = map[string]*resend.Record{}
	}
	rec := b.sent[key]
	if rec == nil {
		rec = &resend.Record{}
		b.sent[key] = rec
	}
	return rec
}

// FeedDigests is the heartbeat's Feeds map: per Core feed, the digest this
// Edge holds ("" when it holds nothing yet). Never nil, so Core can tell this
// Edge from one that predates feeds.
func (e *Engine) FeedDigests() map[string]string {
	// The heartbeat's tick is the Edge's clock for the screens' "as of".
	e.ageFeeds()
	return e.copies.Digests()
}

// FeedTimes is when a feed's current copy arrived, when Core last confirmed it,
// and whether it is a restart's (corecopy.Copies.Times): what corecopy.CurrentAt
// reads.
func (e *Engine) FeedTimes(key string) (receivedAt, confirmedAt time.Time, restored bool) {
	return e.copies.Times(key)
}

// CoreSpeaksFeeds reports whether the last ack came from a Core that answers
// feed digests. False before the first ack, so an Edge that has not yet heard
// from Core keeps its own re-asks running.
func (e *Engine) CoreSpeaksFeeds() bool { return e.link.SpeaksFeeds() }

// ClockOffsetMS is this Edge's clock less Core's as this run last measured it,
// nil where it has not: the heartbeat's (protocol.EdgeHeartbeat.ClockOffsetMS).
func (e *Engine) ClockOffsetMS() *int64 { return e.link.ClockOffsetMS() }

// CoreAnswers reports whether an ask of kind will be answered (corelink.Link.Takes).
func (e *Engine) CoreAnswers(kind string) bool { return e.link.Takes(kind) == nil }

// OnCoreAck takes Core's answer to a heartbeat: what it says of Core
// (corelink.Link.Ack), before anyone is woken; the acts of the station's log, where
// they have not been read yet (adoptActs); the acts Core takes no more
// (answerUntaken); the feeds it confirms
// (corecopy.Copies.Confirm; the bins copy's is counted on each seat repair
// difference: confirmSeatWatches, and the seats compared with a copy a restart
// read back, which no snapshot brings; a bins digest other than the held one is
// owed to the next snapshot: ackSeatWatches); the bins sign (lookAtSign); Core's
// answer for each family this Edge owns (answerOwned); the ephemeral topic Core
// names; then the ack observer (SetCoreAckObserver).
func (e *Engine) OnCoreAck(ack *protocol.EdgeHeartbeatAck) {
	if ack == nil {
		return
	}
	now := e.feeds.clock()
	var asked time.Time
	e.feeds.mu.Lock()
	if beat, ok := e.feeds.ours.answered(protocol.SubjectEdgeHeartbeat); ok {
		asked = beat.at
	}
	reconcile, observer := e.feeds.reconcile, e.feeds.ackObserver
	e.feeds.mu.Unlock()
	// Before anything below wakes a waiter: whoever is woken may ask Core.
	// PIN: TestOnCoreAck_TheAskKindsAreSetBeforeAnyoneIsWoken
	turn, silent := e.link.Ack(ack, now, asked)
	held := e.copies.Confirm(now, ack.Feeds)
	asksOnAck(e)
	if adoptActs(e) {
		e.announceCrossings(true, true)
	}
	answerUntaken(e, ack)
	e.logLink(turn)
	e.copies.Settle(held)
	if held.Bins {
		e.confirmSeatWatches()
	} else if held.BinsMovedOn {
		e.ackSeatWatches()
	}
	if held.BinsRestored {
		e.recordSeats(func(*processes.Node) bool { return true })
	}
	e.lookAtSign()
	e.answerOwned(ack)
	// Core's verified ephemeral topic, or none (an older Core, or one that
	// could not verify it), which closes the live robot feed (robot_watch.go).
	e.OfferEphemeralTopic(ack.EphemeralTopic)
	if err := e.link.Keep(); err != nil {
		e.logFn("feeds: keep what Core says of itself: %v", err)
	}
	// The log's answer: the row Core applied, or a re-key (logship).
	if sh := e.logShipper.Load(); sh != nil {
		sh.TakeAnswer(ack.Log)
	}
	if observer != nil {
		observer()
	}
	if silent > feedAckGap {
		e.reconcileAfterGap(reconcile)
	}
}

// reconcileAfterGap runs the order reconcile on the first ack after a silence
// longer than feedAckGap: whatever Core pushed meanwhile may have expired on
// the wire, and the reconcile asks Core for every order this Edge should hold.
// StartupReconcile is that reconcile and nothing more: it asks for no node
// list or catalog, which a Core that answers feeds sends when the heartbeat
// quotes a digest it does not hold, and the heartbeater re-asks of an older one.
func (e *Engine) reconcileAfterGap(reconcile func() error) {
	if reconcile == nil {
		reconcile = e.StartupReconcile
	}
	e.logFn("feeds: first ack after more than %v without one — reconciling orders", feedAckGap)
	if err := reconcile(); err != nil {
		e.logFn("feeds: reconcile after an ack gap: %v", err)
	}
}
