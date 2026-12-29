// Package logship ships the Edge's station log (store/stationlog) to Core as
// log.page messages (protocol.LogPage), from the row Core names on each
// heartbeat ack (protocol.LogAnswer). It holds its send cursor in memory only:
// Core's applied row is the restart point, so a restart, a lost page or a page
// Core refused is sent again from it. It names the log on every heartbeat
// (Head), moves rows into Core's era when Core asks (protocol.LogRekey), and
// purges what Core holds (Purge).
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
	mu   lockcheck.Mutex[lockorder.LogShip]
	st   state
	acts Acts // SetActs

	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	started  atomic.Bool
	off      func()

	DebugLog types.DebugLogFunc
}

// Acts is the acts of the station that wait for Core's answer, by the rows of the
// log they are (the engine's ask book).
type Acts interface {
	// Through is the list of those at or below at, nil where the station cannot
	// say.
	Through(at stationlog.Ref) *protocol.LogActs
	// Moved says that a re-key made era's rows from from on rows 1, 2, ... of era
	// to.
	Moved(era, from, to int64)
}

// SetActs hands the shipper the station's acts. Before it no heartbeat and no page
// lists any.
func (s *Shipper) SetActs(a Acts) {
	s.mu.Lock()
	s.acts = a
	s.mu.Unlock()
}

// actsThrough is the list of the acts that wait at or below at. A caller reads the
// rows it sends with the list first: an act is in the book before its row is
// written, so the list names each act of those rows that waits.
// PIN: TestLogShip_AnActGoesWithTheListOfThoseThatWait
func (s *Shipper) actsThrough(at stationlog.Ref) *protocol.LogActs {
	s.mu.Lock()
	a := s.acts
	s.mu.Unlock()
	if a == nil {
		return nil
	}
	return a.Through(at)
}

// state is the shipper's state, under Shipper.mu.
type state struct {
	// walked: the boot's walk of the start rows is done. starts is the start
	// rows held in the Edge's era, read through id seen.
	walked bool
	starts []protocol.LogStart
	seen   int64
	// heard: an ack came this run. sentHead: a heartbeat named the log.
	// named: the last ack named the log; ans is the last answer that did.
	heard, sentHead, named, everNamed bool
	ans                               protocol.LogAnswer
	// rekey is Core's ask to move rows into its era, until a pass does it.
	rekey *protocol.LogAnswer
	// own is the era the Edge writes in, and older each era below it that the
	// last answer names open (LogAnswer.Eras), oldest first, shipped before it.
	own   shipEra
	older []shipEra
}

// shipEra is an era as the shipper sends it: the Edge's own, or one below it
// that Core holds open, where the Edge writes no row again.
type shipEra struct {
	// applied is the row Core has applied there, for an older era.
	era, applied int64
	// cursor is the last row sent there, or Core's applied row where an answer
	// moved it. beat is the cursor when the last heartbeat naming the log left
	// (Beat), or, lower, the applied row an answer moved the cursor back to:
	// every row to it went before that heartbeat, so Core had read them when it
	// answered it (aim).
	cursor, beat int64
	// sent: a pass found no row after the cursor. A pass asks the Edge's own
	// era again, and an older one once an answer moves its cursor.
	sent bool
	// held: the last page sent there carried protocol.LogPage.Gone, and nothing
	// follows it until Core's answer says whether it took it (aim). An older Core
	// never takes one, so it gets one a heartbeat and not the era's whole tail.
	held bool
}

// pins reports whether the purge keeps an older era's rows above Core's applied
// row: until a pass has found none after the cursor and Core holds the
// cursor's row.
func (e shipEra) pins() bool { return !e.sent || e.cursor > e.applied }

// eras is each era the shipper sends, in the order it sends them.
func (st *state) eras() []*shipEra {
	out := make([]*shipEra, 0, len(st.older)+1)
	for i := range st.older {
		out = append(out, &st.older[i])
	}
	return append(out, &st.own)
}

// next is the first era with rows to send, as far as is known: none while the
// last answer does not name the log or asks a re-key, not one that is held, and
// not the Edge's own while the answer names no row there (AppliedIn). An era held
// does not hold the ones after it: a page Core refuses at every answer would keep
// the line's counts from it for good.
func (st *state) next() *shipEra {
	if !st.named || st.rekey != nil {
		return nil
	}
	for _, e := range st.eras() {
		if e.sent || e.held {
			continue
		}
		if _, named := AppliedIn(&st.ans, st.own.era); e == &st.own && !named {
			return nil
		}
		return e
	}
	return nil
}

// still is the era a pass read as was, nil once an answer has moved its cursor:
// the pass goes on from there.
func (st *state) still(was shipEra) *shipEra {
	for _, e := range st.eras() {
		if e.era == was.era && e.cursor == was.cursor {
			return e
		}
	}
	return nil
}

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
// the re-key Core asked for if any, then the rows Core lacks (shipEras). It
// returns the first failure, with each cursor at the last page published.
// PIN: TestLogShip_ErasCoreHoldsOpenShipFirstOldestFirst
// PIN: TestLogShip_AnUpgradedStationShipsItsOwnLogAlone
func (s *Shipper) ShipPending() error {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	if err := s.walk(); err != nil {
		return err
	}
	if err := s.rekey(); err != nil {
		return err
	}
	return s.shipEras()
}

// shipEras sends the rows after the cursor of each era Core takes rows in, a
// page at a time, oldest era first and the Edge's own last (state.next). An
// older era a pass finds no row after the cursor in is not read again until an
// answer moves its cursor: no statement for it on the rings after. Rows gone
// above the cursor (the purge took them, or the file lost them) are counted on
// the page after them, and no page follows that one until Core answers.
// PIN: TestLogShip_AnOlderEraShipsAsTheOwnDoes
// PIN: TestLogShip_RowsGoneAreCountedOnThePageAfterThem
func (s *Shipper) shipEras() error {
	s.mu.Lock()
	s.st.own.sent = false
	s.mu.Unlock()
	for {
		s.mu.Lock()
		next := s.st.next()
		if next == nil {
			s.mu.Unlock()
			return nil
		}
		e := *next
		s.mu.Unlock()
		rows, more, err := stationlog.RowsAfter(s.db, e.era, e.cursor, PageRows)
		if err != nil {
			return err
		}
		n, gone, last := 0, int64(0), e.cursor
		if len(rows) > 0 {
			first := rows[0].ID
			gone = first - e.cursor - 1
			var data []byte
			if data, n, err = s.encode(e.era, gone, rows); err != nil {
				return err
			}
			last = rows[n-1].ID
			if err := s.publish(data); err != nil {
				return fmt.Errorf("publish log rows %d-%d of era %d: %w", first, last, e.era, err)
			}
			s.DebugLog.Log("log.page sent era=%d first=%d gone=%d rows=%d bytes=%d", e.era, first, gone, n, len(data))
		}
		s.mu.Lock()
		if x := s.st.still(e); x != nil {
			x.cursor, x.sent, x.held = last, !more && n == len(rows), gone > 0
		}
		s.mu.Unlock()
	}
}

// encode builds the log.page envelope of rows, the run after gone rows the log no
// longer holds, cut at PageBytes of rows (at least one), and returns it with the
// rows it holds. One that holds an act's row lists the acts that wait through its
// last row. A row's body that is not JSON goes as a JSON string, which Core sets
// aside (its body is not an object) while it applies the rest.
func (s *Shipper) encode(era, gone int64, rows []stationlog.Row) ([]byte, int, error) {
	page := protocol.LogPage{Era: era, First: rows[0].ID, Gone: gone, Rows: make([]json.RawMessage, 0, len(rows))}
	size, act := 0, false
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
		act = act || r.Kind == protocol.LogKindAct
	}
	if act {
		page.Acts = s.actsThrough(stationlog.Ref{Era: era, ID: rows[len(page.Rows)-1].ID})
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
