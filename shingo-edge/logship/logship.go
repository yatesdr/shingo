// Package logship ships the Edge's station log (store/stationlog) to Core as
// log.page messages (protocol.LogPage), from the row Core names on each
// heartbeat ack (protocol.LogAnswer). It holds its send cursor in memory only:
// Core's applied row is the restart point, so a restart, a lost page or a page
// Core refused is sent again from it. It names the log on every heartbeat
// (Head), moves rows into Core's era when Core asks (protocol.LogRekey), and
// purges what Core holds (Purge). The readings history (Edge migration v71)
// goes once, the whole of it, a page a pass after the live rows, from where
// the store holds it has got to (shipHistory).
package logship

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingo/protocol/types"
	"shingoedge/internal/lockorder"
	"shingoedge/store/stationlog"
)

// Publish sends one encoded envelope to Core. Production passes the Kafka
// client's synchronous Publish on the orders topic.
type Publish func(data []byte) error

const (
	// PageRows and PageBytes bound one page: whichever comes first. A caught-up
	// pass carries the rows of one poll or one door; a backlog goes out in
	// pages of PageRows, one read and one message each. PageBytes keeps a page
	// of unusually large rows under the broker's 1 MB message limit.
	PageRows  = 500
	PageBytes = 512 << 10
	// walkSpan is the ids one statement of the boot's walk of the start rows
	// covers, so no statement holds the store's one connection for long.
	walkSpan = 4096
	// Keep is how long a row stays in the Edge's log once Core holds it, or,
	// with a Core that does not take the log, at all: a Core restored from a
	// backup this recent is sent the rows again from its applied row.
	Keep = 14 * 24 * time.Hour
	// retryMin and retryMax bound the wait after a failed pass. Rings that
	// arrive meanwhile are held.
	retryMin = time.Second
	retryMax = 30 * time.Second
)

// Shipper is the station log's shipper. Its loop (Start) runs a pass on every
// ring: each row appended (stationlog.OnAppend) and each answer from Core
// (TakeAnswer). Before the first answer that names the log this run it sends
// nothing.
type Shipper struct {
	db      *sql.DB
	publish Publish
	station string

	// passMu serialises a pass (the loop, or a test driving ShipPending) and a
	// purge: each reads and writes the log.
	passMu lockcheck.Mutex[lockorder.LogShipPass]
	// mu guards what follows. No database work is done under it.
	mu lockcheck.Mutex[lockorder.LogShip]
	st state

	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	started  atomic.Bool
	off      func()

	DebugLog types.DebugLogFunc
}

// state is the shipper's state, under Shipper.mu.
type state struct {
	// walked: the boot's walk of the start rows is done. era is the era the
	// Edge writes in, starts its start rows held, read through id seen.
	walked bool
	era    int64
	starts []protocol.LogStart
	seen   int64
	// heard: an ack came this run. sentHead: a heartbeat named the log.
	// named: the last ack named the log; ans is the last answer that did.
	heard, sentHead, named, everNamed bool
	ans                               protocol.LogAnswer
	// cursor is the last row sent in era, or Core's applied row there when
	// an answer moved it. gen counts the cursor's moves by an answer, so a
	// pass does not move it past one. beat is the cursor when the last
	// heartbeat naming the log left (Beat), or, lower, the applied row an
	// answer moved the cursor back to: every row to it went before that
	// heartbeat, so Core had read them when it answered it (aim).
	cursor int64
	beat   int64
	gen    uint64
	// rekey is Core's ask to move rows into its era, until a pass does it.
	rekey *protocol.LogAnswer
	// gap is the oldest row held when it is above the row Core wants next;
	// gapDue: an answer came since the last look. Only an answer can aim the
	// cursor below the oldest row (a purge keeps every row above Core's).
	gap    int64
	gapDue bool
	// older is each era below era that the last answer names open
	// (LogAnswer.Eras), oldest first, shipped before era.
	older []olderEra
	// historyDone: the readings history holds no row left to send
	// (shipHistory), so no pass reads it again this run.
	historyDone bool
}

// olderEra is an era below the Edge's that Core holds open, shipped as the
// Edge's own era is: Core's applied row there, the last row sent (cursor),
// beat and gen as state's; sent: a pass found no row after the cursor. The
// Edge writes no row there again, so sent holds until an answer moves the
// cursor.
type olderEra struct {
	era, applied, cursor, beat int64
	sent                       bool
	gen                        uint64
	// gap is the oldest row held in the era above the cursor when it is
	// above the row after it (purged before Core applied it), found by the
	// pass that read nothing there; Status shows it (decision D14).
	gap int64
}

// pins reports whether the purge keeps the era's rows above Core's applied
// row: until a pass has found none after the cursor and Core holds the
// cursor's row.
func (o olderEra) pins() bool { return !o.sent || o.cursor > o.applied }

// New builds a shipper over db, the Edge store's connection.
func New(db *sql.DB, publish Publish, station string) *Shipper {
	return &Shipper{
		db: db, publish: publish, station: station,
		wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// Notify rings the shipper. Never blocks: a ring already pending covers this
// one, because a pass reads every row after the cursor.
func (s *Shipper) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Start registers the shipper's bell on the log and runs its loop.
func (s *Shipper) Start() {
	s.off = stationlog.OnAppend(s.Notify)
	s.started.Store(true)
	s.Notify()
	go s.loop()
}

// Stop ends the loop. Safe more than once, and on a shipper never started.
func (s *Shipper) Stop() {
	s.stopOnce.Do(func() {
		if s.off != nil {
			s.off()
		}
		close(s.stop)
	})
	if s.started.Load() {
		<-s.done
	}
}

// loop is the shipper goroutine. Real-time cadence (stdlib timers): its work
// is a broker round trip.
func (s *Shipper) loop() {
	defer close(s.done)
	var retry *time.Timer
	var retryC <-chan time.Time
	backoff := retryMin
	for {
		select {
		case <-s.stop:
			if retry != nil {
				retry.Stop()
			}
			return
		case <-s.wake:
			if retryC != nil {
				continue // the retry reads everything this ring would
			}
		case <-retryC:
			retryC = nil
		}
		if err := s.shipSafe(); err != nil {
			log.Printf("station log shipper: %v (retrying in %s)", err, backoff)
			retry = time.NewTimer(backoff)
			retryC = retry.C
			backoff = min(backoff*2, retryMax)
			continue
		}
		backoff = retryMin
	}
}

// shipSafe is ShipPending with a recover, so one bad row cannot end the log's
// shipping.
func (s *Shipper) shipSafe() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return s.ShipPending()
}

// ShipPending is one pass: the boot's walk of the start rows if not yet done,
// the re-key Core asked for if any, the rows of each older era Core holds open
// above its applied row there (shipOlder), every row after the cursor in the
// Edge's era (shipOwn), then one page of the readings history not yet sent
// (shipHistory): a live row waits behind one history page at most, never the
// whole history. It returns the first failure, with each cursor at the last
// page published.
// PIN: TestLogShip_ErasCoreHoldsOpenShipFirstOldestFirst
// PIN: TestLogShip_ALiveRowIsNeverHeldBehindTheHistory
func (s *Shipper) ShipPending() error {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	if err := s.walk(); err != nil {
		return err
	}
	if err := s.rekey(); err != nil {
		return err
	}
	if err := s.shipOlder(); err != nil {
		return err
	}
	if err := s.shipOwn(); err != nil {
		return err
	}
	return s.shipHistory()
}

// shipOwn sends every row after the cursor in the Edge's era, a page at a
// time, while the last answer names a row there (appliedIn) and asks no
// re-key; on the first empty read after an answer it looks for a gap
// (checkGap) and does the re-key that asks for, if any.
func (s *Shipper) shipOwn() error {
	for {
		s.mu.Lock()
		_, inEra := appliedIn(&s.st.ans, s.st.era)
		ok := s.st.named && inEra && s.st.rekey == nil
		era, after, gen := s.st.era, s.st.cursor, s.st.gen
		s.mu.Unlock()
		if !ok {
			return nil
		}
		rows, err := stationlog.RowsAfter(s.db, era, after, PageRows)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			s.mu.Lock()
			due := s.st.gapDue
			s.mu.Unlock()
			if !due {
				return nil
			}
			if err := s.checkGap(era, after); err != nil {
				return err
			}
			return s.rekey()
		}
		data, n, err := s.encode(era, after+1, rows)
		if err != nil {
			return err
		}
		if err := s.publish(data); err != nil {
			return fmt.Errorf("publish log rows %d-%d of era %d: %w", after+1, after+int64(n), era, err)
		}
		s.mu.Lock()
		if s.st.gen == gen && s.st.era == era {
			s.st.cursor, s.st.gap = after+int64(n), 0
		}
		s.mu.Unlock()
		s.DebugLog.Log("log.page sent era=%d first=%d rows=%d bytes=%d", era, after+1, n, len(data))
		if len(rows) < PageRows && n == len(rows) {
			return nil
		}
	}
}

// shipOlder sends the rows of each older era Core holds open (state.older)
// after its cursor, oldest era first, a page at a time, while the last
// answer names the log and asks no re-key. An era a pass finds no row after
// the cursor in is not read again until an answer moves its cursor: no
// statement for it on the rings after.
func (s *Shipper) shipOlder() error {
	for {
		s.mu.Lock()
		var o olderEra
		found := false
		if s.st.named && s.st.rekey == nil {
			for _, x := range s.st.older {
				if !x.sent {
					o, found = x, true
					break
				}
			}
		}
		s.mu.Unlock()
		if !found {
			return nil
		}
		rows, err := stationlog.RowsAfter(s.db, o.era, o.cursor, PageRows)
		if err != nil {
			return err
		}
		n, gap := 0, int64(0)
		if len(rows) == 0 { // is the row after the cursor gone? (checkGap)
			oldest, err := stationlog.Oldest(s.db, o.era, o.cursor)
			if err != nil {
				return err
			}
			if oldest > o.cursor+1 {
				gap = oldest
			}
		}
		if len(rows) > 0 {
			var data []byte
			if data, n, err = s.encode(o.era, o.cursor+1, rows); err != nil {
				return err
			}
			if err := s.publish(data); err != nil {
				return fmt.Errorf("publish log rows %d-%d of era %d: %w", o.cursor+1, o.cursor+int64(n), o.era, err)
			}
			s.DebugLog.Log("log.page sent era=%d first=%d rows=%d bytes=%d", o.era, o.cursor+1, n, len(data))
		}
		s.mu.Lock()
		for i := range s.st.older {
			if x := &s.st.older[i]; x.era == o.era && x.gen == o.gen && x.cursor == o.cursor {
				x.cursor += int64(n)
				x.sent, x.gap = n == 0, gap
			}
		}
		s.mu.Unlock()
	}
}

// shipHistory sends one page of the readings history's rows not yet sent that
// the old tick shipper would have sent, the newest first (HistoryToShip, below
// the stream's start, which Edge migration v71 sets above the newest row;
// decision D24), in the history era, while the last answer names the log, and
// moves the start down past it: a row goes once (a page sent again after a
// crash between the publish and the move is applied by key at Core, which
// keeps a row it holds). A page cut by bytes keeps its newest rows. It does
// not ring for another pass, so Core, which reads the pages' topic on one
// reader, should never hold a burst of them ahead of an order or a heartbeat.
// PIN: TestLogShip_TheWholeKeptHistoryShipsOnce
// PIN: TestLogShip_ALiveRowIsNeverHeldBehindTheHistory
// PIN: TestLogShip_TheHistoryGoesAPageARingNeverInABurst
func (s *Shipper) shipHistory() error {
	s.mu.Lock()
	skip := !s.st.named || s.st.historyDone
	s.mu.Unlock()
	if skip {
		return nil
	}
	below, ok, err := stationlog.HistorySent(s.db)
	if err != nil {
		return err
	}
	var rows []stationlog.Row
	if ok {
		if rows, err = stationlog.HistoryToShip(s.db, below, PageRows); err != nil {
			return err
		}
	}
	if len(rows) == 0 {
		s.mu.Lock()
		s.st.historyDone = true
		s.mu.Unlock()
		return nil
	}
	era := protocol.LogEraReadingsHistory
	var data []byte
	for { // encode keeps a page's first rows; the history keeps its newest
		var n int
		if data, n, err = s.encode(era, rows[0].ID, rows); err != nil {
			return err
		}
		if n == len(rows) {
			break
		}
		rows = rows[len(rows)-n:]
	}
	first, last := rows[0].ID, rows[len(rows)-1].ID
	if err := s.publish(data); err != nil {
		return fmt.Errorf("publish history rows %d-%d: %w", first, last, err)
	}
	if err := stationlog.SetHistorySent(s.db, first); err != nil {
		return err
	}
	s.DebugLog.Log("log.page sent era=%d first=%d rows=%d bytes=%d", era, first, len(rows), len(data))
	return nil
}

// checkGap records whether the row after the cursor is gone: the oldest row
// held in era above the cursor is above it (purged before Core applied it).
// One statement, on the first empty read after an answer. When Core holds no
// row of the era (its applied row is 0: an Edge that purged by age under a
// Core that did not take the log, then met one that does), the era starts
// again at the oldest row held: the next pass moves the rows from it into the
// next era (rekey), which Core takes at row 0 from the heartbeat naming it.
// The rows purged went to Core as production ticks and deltas.
// PIN: TestLogShip_ARowThePurgeKeepsHidesNoGap
// PIN: TestLogShip_AnEraCoreHoldsNoneOfStartsAgainAtTheOldestRowHeld
func (s *Shipper) checkGap(era, after int64) error {
	oldest, err := stationlog.Oldest(s.db, era, after)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.st
	if st.era == era && st.cursor == after {
		st.gap, st.gapDue = 0, false
		if oldest > after+1 {
			st.gap = oldest
		}
		if st.gap > 0 && after == 0 && st.ans.Era == era && st.ans.Applied == 0 && st.rekey == nil {
			st.rekey = &protocol.LogAnswer{Capability: st.ans.Capability, Era: era + 1,
				Rekey: &protocol.LogRekey{Era: era, From: oldest}}
		}
	}
	return nil
}

// encode builds the log.page envelope of rows, starting at first, cut at
// PageBytes of rows (at least one), and returns it with the rows it holds. A
// row's body that is not JSON goes as a JSON string, which Core sets aside
// (its body is not an object) while it applies the rest.
func (s *Shipper) encode(era, first int64, rows []stationlog.Row) ([]byte, int, error) {
	page := protocol.LogPage{Era: era, First: first, Rows: make([]json.RawMessage, 0, len(rows))}
	size := 0
	for _, r := range rows {
		body := json.RawMessage(r.Body)
		if !json.Valid(body) {
			b, err := json.Marshal(string(r.Body))
			if err != nil {
				return nil, 0, err
			}
			body = b
		}
		raw, err := json.Marshal(protocol.LogRow{ID: r.ID, Kind: r.Kind, Body: body})
		if err != nil {
			return nil, 0, fmt.Errorf("encode log row %d of era %d: %w", r.ID, era, err)
		}
		if len(page.Rows) > 0 && size+len(raw) > PageBytes {
			break
		}
		page.Rows, size = append(page.Rows, raw), size+len(raw)
	}
	env, err := protocol.NewDataEnvelope(protocol.SubjectLogPage,
		protocol.Address{Role: protocol.RoleEdge, Station: s.station},
		protocol.Address{Role: protocol.RoleCore}, &page)
	if err != nil {
		return nil, 0, fmt.Errorf("build log.page envelope: %w", err)
	}
	data, err := env.Encode()
	if err != nil {
		return nil, 0, fmt.Errorf("encode log.page envelope: %w", err)
	}
	return data, len(page.Rows), nil
}
