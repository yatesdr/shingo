// Package corecopy is what this Edge holds of each Core feed (protocol/feeds.go
// has the rule): the digest and the times of every one, the bins and containment
// copies, their rows in feed_copy, and the two rules for reading a held copy, the
// screens' (CurrentAt) and a decision's (Actable). A copy is replaced only by the
// data Core sends, and its digest is held only once that data applied, so a
// failed apply leaves the old digest and Core sends again. Nothing is blanked for
// being old, and there is no second read of Core behind it.
//
// It is handed the database and what the rest of the Edge does for a feed
// (Wiring), and calls each with its lock free.
package corecopy

import (
	"encoding/json"
	"errors"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
	"shingoedge/store"
)

const (
	// FeedAsOfAfter is how old a confirmation may be before a screen says
	// "as of" beside the value: two missed heartbeats and a half.
	FeedAsOfAfter = 150 * time.Second
	// ActableAckWithin is how recent the last heartbeat ack must be for a held
	// copy to be decided from: one heartbeat (messaging.Heartbeater's 60 s) plus
	// slack.
	ActableAckWithin = 75 * time.Second
	// confirmPersistEvery bounds how often confirmations alone are written to
	// feed_copy: a run's first ack, then one in five, every feed's in one
	// write. The times only matter after a restart with Core unreachable, where
	// an "as of" a few minutes early is honest and a write per heartbeat would
	// be 1,440 a day.
	confirmPersistEvery = 5 * time.Minute
)

// Wiring is what New is handed.
type Wiring struct {
	DB *store.DB
	// Build is the running binary's stamp, kept with every digest (keptDigest).
	Build string
	// Now is the clock acks are stamped with and copies are aged against.
	Now  func() time.Time
	Logf func(format string, args ...any)
	// Quote is, by feed, the digest of one whose data is not here; ok false
	// leaves the feed out of the heartbeat. A feed it does not have is quoted by
	// the digest that came with the copy.
	Quote map[string]func() (digest string, ok bool)
	// Restore is, by feed_copy row, who takes a kept body that is not kept here.
	Restore map[string]func(body string) error
	// Aged is told of a copy that became old, or stopped being it, by who shows
	// its age: the boards, or the containment page.
	Aged func(board, containment bool)
}

// hold is what this Edge holds of one Core feed.
type hold struct {
	digest      string
	body        string
	receivedAt  time.Time
	confirmedAt time.Time
	// restored: a restart read this hold back and Core has said nothing of it
	// yet. Such a copy is shown with its time (CurrentAt) and not decided from
	// (actable), and the seats have not been compared with it. Core's
	// confirmation or its next copy ends it.
	restored bool
}

// Copies is every held feed.
type Copies struct {
	w Wiring
	// bins and containment are the copies held here (bins.go, containment.go);
	// nil until one is received or loaded.
	bins        atomic.Pointer[Bins]
	containment atomic.Pointer[protocol.ContainmentSnapshot]

	mu   lockcheck.Mutex[lockorder.CoreCopy]
	held map[string]*hold
	// ackAt is the time of the ack the copies were last compared with (Confirm),
	// set with their confirmations: a copy was confirmed by the last ack exactly
	// when the two are equal (Actable).
	ackAt time.Time
	// confirmsKeptAt is when confirmations alone were last written to feed_copy
	// (Confirm), zero before a run's first.
	confirmsKeptAt time.Time
	// stale is, per aged feed, whether the copy was old when last looked at
	// (crossingsLocked).
	stale map[string]bool
}

// New is a set of copies with nothing held; Load reads the last run's.
func New(w Wiring) *Copies {
	return &Copies{w: w, held: map[string]*hold{}, stale: map[string]bool{}}
}

// aged is who shows a held copy's age: nobody, the boards (the station view's
// "Bins as of", "Catalog as of"), or the containment page.
type aged int

const (
	notAged aged = iota
	agedOnBoard
	agedOnContainment
)

// feedRow is what holding one Core feed takes.
type feedRow struct {
	key string
	// persistDigest: the digest is written to feed_copy, only where the data it
	// names survives a restart too: one kept without its data would quote a copy
	// the Edge no longer has, and Core would not send it again. The scene
	// revision and the refusal digest are recomputed from their own stores.
	// Every feed keeps its times.
	persistDigest bool
	aged          aged
}

// feedRows has one row per Core feed, in the Core-link order: the order /status
// and Diagnostics list the feeds in (FeedKeys), and the heartbeat quotes them in.
// PIN: TestFeedRows_CoverAllFeeds
var feedRows = [...]feedRow{
	{key: protocol.FeedContainment, persistDigest: true, aged: agedOnContainment},
	{key: protocol.FeedRefusals},
	{key: protocol.FeedNodes, persistDigest: true},
	{key: protocol.FeedScene},
	{key: protocol.FeedCatalog, persistDigest: true, aged: agedOnBoard},
	// Quoted "" while nothing is held, so Core answers the feed on every beat.
	{key: protocol.FeedBins, persistDigest: true, aged: agedOnBoard},
	// Quoted from the cache itself, so its digest needs no persisting and a delta
	// that did not arrive shows as a different digest.
	{key: protocol.FeedSourcing},
}

// feedRowOf is the row for a feed key; the zero row (no digest kept, not aged)
// for a key that has none.
func feedRowOf(key string) feedRow {
	for _, f := range feedRows {
		if f.key == key {
			return f
		}
	}
	return feedRow{}
}

// FeedKeys is every Core feed, in the order the Core-link page lists them.
func FeedKeys() []string {
	out := make([]string, len(feedRows))
	for i, f := range feedRows {
		out[i] = f.key
	}
	return out
}

// CurrentAt is the display rule every screen applies to a held copy: it is
// current as of the later of its arrival and Core's last confirmation (a copy
// that has just arrived is as fresh as a confirmed one), and old when that is
// longer ago than FeedAsOfAfter. One a restart read back (restored, Times) is
// old at any age: FeedAsOfAfter is heartbeats missed by a station that was
// listening, and one that was off cannot know what moved. at is zero when
// neither time is set, and then old is true; each caller says what "nothing
// held" means on its screen.
// PIN: TestAsOfCopies_Characterised, TestFeedAging_ARestartsCopiesAreOldUntilCoreSpeaks
func CurrentAt(received, confirmed time.Time, restored bool, now time.Time) (at time.Time, old bool) {
	at = confirmed
	if received.After(at) {
		at = received
	}
	return at, restored || now.Sub(at) > FeedAsOfAfter
}

// Why a held copy is not actable (Actable's reason). Each is a state the
// copy's reader can name; none of them is a guess at what Core holds.
const (
	NotActableNothingHeld  = "nothing held"           // no snapshot, this run or kept
	NotActableOtherList    = "built for another list" // the snapshot answers a watch list this Edge no longer has
	NotActableNoAck        = "no ack from Core"       // no heartbeat ack since this Edge started
	NotActableAckOld       = "Core has not answered"  // the last ack is older than ActableAckWithin
	NotActableNotConfirmed = "not confirmed by Core"  // the last ack quoted a different digest
)

// Actable is the decision rule, beside CurrentAt's display rule: a held copy
// may be decided from only when all of these hold —
//   - a snapshot is held;
//   - it answers the list this Edge watches now (its list digest is ours);
//   - the last heartbeat ack confirmed this copy's digest, or arrived before
//     the copy did (the copy is newer than anything Core said about it, as
//     Core's records reach this Edge in the order sent: one partition);
//   - that ack is younger than ActableAckWithin.
//
// One positive test, so a Core restart (the ack stops confirming), an Edge
// restart (no ack yet) and Core unreachable (the ack ages out) all read not
// actable, and no absence reads as an answer. confirmed is the copy's last
// confirmation and lastAck the last ack's time, both on the copies' clock.
// PIN: TestPublish_EveryRecordTakesOnePartition (shingo-core messaging)
func Actable(held bool, copyList, ownList string, received, confirmed, lastAck, now time.Time) (ok bool, why string) {
	switch {
	case !held:
		return false, NotActableNothingHeld
	case copyList != ownList:
		return false, NotActableOtherList
	case lastAck.IsZero():
		return false, NotActableNoAck
	case now.Sub(lastAck) > ActableAckWithin:
		return false, NotActableAckOld
	case !confirmed.Equal(lastAck) && !received.After(lastAck):
		return false, NotActableNotConfirmed
	}
	return true, ""
}

// actable is Actable for the copy held of key: held is whether the reader has
// one, copyList and ownList the watch list it answers and this Edge's. A copy a
// restart read back arrived in another run, so its time is not set against this
// run's acks: this clock may have started behind that one's.
// PIN: TestNodeBinsCopy_SurvivesARestart, TestContainmentCopy_ARestartDecidesOnlyAfterItsOwnAck
func (c *Copies) actable(key string, held bool, copyList, ownList string) (ok bool, why string) {
	now := c.w.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var received, confirmed time.Time
	if h := c.held[key]; h != nil {
		confirmed = h.confirmedAt
		if !h.restored {
			received = h.receivedAt
		}
	}
	return Actable(held, copyList, ownList, received, confirmed, c.ackAt, now)
}

// crossingsLocked compares whether each aged feed's copy is old now with what it
// was when last looked at, and reports a change either way: for a feed a station
// shows (board) and for containment. Old is CurrentAt's; nothing held is no
// stale copy (the screens say "not known" for that, from other facts). Memory
// only, three compares: made on every heartbeat tick (Age), confirmation
// (Confirm) and arrival (Hold), because the board does not poll and the crossing
// writes nothing anyone would announce.
func (c *Copies) crossingsLocked(now time.Time) (board, containment bool) {
	for _, f := range feedRows {
		if f.aged == notAged {
			continue
		}
		stale := false
		if h := c.held[f.key]; h != nil && !(h.receivedAt.IsZero() && h.confirmedAt.IsZero()) {
			_, stale = CurrentAt(h.receivedAt, h.confirmedAt, h.restored, now)
		}
		if c.stale[f.key] == stale {
			continue
		}
		c.stale[f.key] = stale
		if f.aged == agedOnContainment {
			containment = true
		} else {
			board = true
		}
	}
	return board, containment
}

// Age is the heartbeat tick's look at the aged copies.
func (c *Copies) Age(now time.Time) {
	c.mu.Lock()
	board, containment := c.crossingsLocked(now)
	c.mu.Unlock()
	c.w.Aged(board, containment)
}

// holdLocked is the hold for a feed, made when there is none.
func (c *Copies) holdLocked(key string) *hold {
	h := c.held[key]
	if h == nil {
		h = &hold{}
		c.held[key] = h
	}
	return h
}

// persistedRowLocked is the feed_copy row for a hold, with the digest and body
// left out where they do not persist.
func (c *Copies) persistedRowLocked(key string, h *hold) store.FeedCopy {
	row := store.FeedCopy{Feed: key, ReceivedAt: h.receivedAt, ConfirmedAt: h.confirmedAt}
	if feedRowOf(key).persistDigest {
		row.Digest, row.Body = c.keptDigest(h.digest), h.body
	}
	return row
}

// keptDigest is a digest as feed_copy keeps it, with the build that wrote it: a
// digest is quoted by the build that kept its data, since another one may read
// fields of the feed that build did not know and so did not keep.
// PIN: TestFeedCopies_AnotherBuildsCopyIsShownAndAskedForAgain
func (c *Copies) keptDigest(digest string) string { return digest + "@" + c.w.Build }

// quotable is the digest a kept row lets this build quote (keptDigest), "" for
// another build's.
func (c *Copies) quotable(kept string) string {
	digest, ours := strings.CutSuffix(kept, "@"+c.w.Build)
	if !ours {
		return ""
	}
	return digest
}

// Load reads feed_copy at boot: the digests and times, and each body into the
// copy the readers see. A failed read starts empty: every feed then reads as
// never received and Core sends it on the first heartbeat. So does a feed whose
// body cannot be read, alone: its digest is dropped with it, or Core would be
// told this Edge holds the copy.
// PIN: TestFeedCopies_ABodyThatCannotBeReadIsDroppedWithItsDigest
func (c *Copies) Load() {
	rows, err := c.w.DB.ListFeedCopies()
	if err != nil {
		c.w.Logf("feeds: load held copies: %v — starting with none", err)
		return
	}
	for _, r := range rows {
		h := &hold{receivedAt: r.ReceivedAt, confirmedAt: r.ConfirmedAt, restored: true}
		if feedRowOf(r.Feed).persistDigest {
			h.digest, h.body = c.quotable(r.Digest), r.Body
		}
		if err := c.restore(r.Feed, r.Body); err != nil {
			c.w.Logf("feeds: the kept %s copy cannot be read: %v — dropped; Core sends it again", r.Feed, err)
			continue
		}
		c.mu.Lock()
		c.held[r.Feed] = h
		c.mu.Unlock()
	}
}

// restore puts a kept body back into the copy the readers see. A row nobody
// takes has its data in tables of its own.
func (c *Copies) restore(key, body string) error {
	switch key {
	case protocol.FeedBins:
		return c.restoreBins(body)
	case protocol.FeedContainment:
		return c.restoreContainment(body)
	}
	if take := c.w.Restore[key]; take != nil {
		return take(body)
	}
	return nil
}

// KeptBody decodes a kept body: a snapshot as Core sent it, which names its
// digest.
func KeptBody[T any](body string, digest func(*T) string) (*T, error) {
	v := new(T)
	if err := json.Unmarshal([]byte(body), v); err != nil {
		return nil, err
	}
	if digest(v) == "" {
		return nil, errors.New("it names no digest")
	}
	return v, nil
}

// Digests is, per feed, the digest the heartbeat names: "" for one that holds
// nothing yet.
func (c *Copies) Digests() map[string]string {
	out := map[string]string{}
	for _, f := range feedRows {
		quote := c.w.Quote[f.key]
		if quote == nil {
			out[f.key] = c.Digest(f.key)
		} else if d, ok := quote(); ok {
			out[f.key] = d
		}
	}
	return out
}

// Digest is the digest this Edge holds for a feed, "" when none.
func (c *Copies) Digest(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h := c.held[key]; h != nil {
		return h.digest
	}
	return ""
}

// Note records the digest a heartbeat is about to quote for a feed whose digest
// is computed rather than received (the scene revision, the refusal table), so
// the ack that answers it can confirm it.
func (c *Copies) Note(key, digest string) {
	c.mu.Lock()
	c.holdLocked(key).digest = digest
	c.mu.Unlock()
}

// Hold records a feed Core sent, AFTER its apply returned nil, and reports
// whether it took the place of a copy a restart read back. body is the encoded
// copy for a feed whose data feed_copy keeps, else "". The row is written, body
// and digest in one statement, when the digest changed; an identical re-send only
// moves the received time in memory. The write is off the lock, and holds up what
// else waits on the store's one connection.
func (c *Copies) Hold(key, digest, body string) (wasRestored bool) {
	at, now := time.Now(), c.w.Now()
	c.mu.Lock()
	h := c.holdLocked(key)
	changed := h.digest != digest || h.receivedAt.IsZero()
	wasRestored = h.restored
	h.digest, h.body, h.receivedAt, h.restored = digest, body, at, false
	var row store.FeedCopy
	if changed {
		row = c.persistedRowLocked(key, h)
	}
	board, containment := c.crossingsLocked(now)
	c.mu.Unlock()
	c.w.Aged(board, containment)
	if changed {
		if err := c.w.DB.SaveFeedCopy(row); err != nil {
			c.w.Logf("feeds: save %s: %v", key, err)
		}
	}
	return wasRestored
}

// Times is when a feed's current copy arrived and when Core last confirmed it,
// zero times when it was never received or never confirmed, and whether it is a
// restart's, not yet confirmed or replaced by Core: what CurrentAt reads.
func (c *Copies) Times(key string) (receivedAt, confirmedAt time.Time, restored bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h := c.held[key]; h != nil {
		return h.receivedAt, h.confirmedAt, h.restored
	}
	return time.Time{}, time.Time{}, false
}

// Confirmed is what an ack said of the held copies (Confirm).
type Confirmed struct {
	// Bins: Core quoted the held bins copy. BinsRestored: and that was one a
	// restart read back. BinsMovedOn: Core quoted another than the one held.
	Bins, BinsRestored, BinsMovedOn bool

	board, containment bool
	// rows is the copies whose confirmation, at at, is due to be kept.
	at   time.Time
	rows []store.FeedCopy
}

// Confirm takes the digests an ack quotes, at now: each feed whose digest equals
// the one held is confirmed. What follows from it waits for Settle, so that the
// ack's asks go first.
// PIN: TestOnCoreAck_ConfirmsOnlyAnEqualDigest
func (c *Copies) Confirm(now time.Time, quoted map[string]string) (got Confirmed) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ackAt, got.at = now, now
	due := now.Sub(c.confirmsKeptAt) >= confirmPersistEvery
	for key, d := range quoted {
		h := c.held[key]
		if h == nil || h.digest != d {
			got.BinsMovedOn = got.BinsMovedOn || (h != nil && key == protocol.FeedBins)
			continue
		}
		h.confirmedAt = now
		if key == protocol.FeedBins {
			got.Bins, got.BinsRestored = true, h.restored
		}
		h.restored = false
		if due {
			got.rows = append(got.rows, c.persistedRowLocked(key, h))
		}
	}
	if len(got.rows) > 0 {
		c.confirmsKeptAt = now
	}
	got.board, got.containment = c.crossingsLocked(now)
	return got
}

// Settle tells who shows a copy's age and writes the confirmations due to be
// kept.
// PIN: TestOnCoreAck_ConfirmationWritesAreBounded, TestOnCoreAck_AConfirmationWritesItsTimeAlone
func (c *Copies) Settle(got Confirmed) {
	c.w.Aged(got.board, got.containment)
	if err := c.w.DB.ConfirmFeedCopies(got.at, got.rows); err != nil {
		c.w.Logf("feeds: save confirmations: %v", err)
	}
}
