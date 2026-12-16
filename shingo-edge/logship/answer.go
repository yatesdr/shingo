package logship

import (
	"fmt"
	"log"
	"math"
	"time"

	"shingo/protocol"
	"shingoedge/store/stationlog"
)

// answer.go: the shipper's side of the heartbeat. Head is what the heartbeat
// names; TakeAnswer is Core's answer on the ack, which aims the cursor or asks
// for a re-key; Purge and Status read the same state.

// TakeAnswer takes the log's answer on a heartbeat ack (nil for none) and
// rings the shipper. The cursor starts each run at row 0, so the first answer
// sets it to Core's applied row in the Edge's era: the answer's own, or the
// one its Eras names when Core's era is above the Edge's (Core holds the
// Edge's era open). It aims the cursor against the last heartbeat's beat
// (aim), and each older era Core names below the Edge's gets a cursor of its
// own, aimed the same way (aimOlder). A re-key naming the Edge's era asks the
// next pass to move the rows into the answer's era (Shipper.rekey). An answer
// that does not name the capability and an era ships nothing.
// PIN: TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow
// PIN: TestLogShip_AnEdgeBelowCoresEraShipsWhereCoreHoldsItOpen
func (s *Shipper) TakeAnswer(a *protocol.LogAnswer) {
	defer s.Notify()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.st
	st.heard = true
	if a == nil || a.Capability != protocol.LogCapability || a.Era == 0 {
		st.named = false
		return
	}
	if !st.walked {
		return // the heartbeat this answers named no log: it predates the walk
	}
	st.named, st.everNamed, st.ans, st.gapDue = true, true, *a, true
	if a.Rekey != nil && a.Rekey.Era == st.era && a.Era > st.era {
		ask := *a
		st.rekey = &ask
		return
	}
	st.aimOlder(a)
	applied, ok := appliedIn(a, st.era)
	if !ok {
		return
	}
	var moved bool
	if st.cursor, st.beat, moved = aim(st.cursor, st.beat, applied); moved {
		st.gen++
	}
}

// appliedIn is the row Core has applied in era as a names it: its own era's,
// or an era it holds open below it (LogAnswer.Eras). ok is false when a names
// neither.
func appliedIn(a *protocol.LogAnswer, era int64) (applied int64, ok bool) {
	if a.Era == era {
		return a.Applied, true
	}
	for _, e := range a.Eras {
		if e.Era == era {
			return e.Applied, true
		}
	}
	return 0, false
}

// aim is a cursor and its beat (state.beat) after an answer naming applied in
// their era. An applied row above the cursor moves it up. One below the beat
// moves it back there: every row to the beat went before the last heartbeat,
// which Core reads behind them (Beat), so a page Core refused or never got is
// sent again from the first answer after it. One at or above the beat leaves
// the cursor: the rows sent since may be in flight. A move takes the beat down
// to the applied row, so the same answer again moves nothing. An answer to an
// earlier heartbeat that comes after a later one left (a stalled reader) may
// move the cursor below rows Core holds; Core applies such a page from its own
// row on. moved: the answer moved the cursor.
// PIN: TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow
// PIN: TestScenario_StationLog_AFailedPageIsSentAgainOnTheFirstAnswerAfterIt
func aim(cursor, beat, applied int64) (int64, int64, bool) {
	if applied > cursor || applied < beat {
		return applied, min(beat, applied), true
	}
	return cursor, beat, false
}

// aimOlder takes the eras below the Edge's that a names (LogAnswer.Eras),
// oldest first: an era new to the shipper starts its cursor at Core's applied
// row there, one it had is aimed as the Edge's own era is (aim). An era a no
// longer names is dropped.
func (st *state) aimOlder(a *protocol.LogAnswer) {
	var next []olderEra
	for _, e := range a.Eras {
		if e.Era <= 0 || e.Era >= st.era {
			continue
		}
		o := olderEra{era: e.Era, cursor: e.Applied}
		for _, had := range st.older {
			if had.era != e.Era {
				continue
			}
			o = had
			var moved bool
			if o.cursor, o.beat, moved = aim(o.cursor, o.beat, e.Applied); moved {
				o.gen++
				o.sent = false
			}
		}
		o.applied = e.Applied
		next = append(next, o)
	}
	st.older = next
}

// Head is the log as the heartbeat names it (protocol.LogHead): the era, the
// head, and every start row held in the era. Nil until the boot's walk of the
// start rows is done, and on a beat where a read fails or a re-key moved the
// rows under it. At most two statements: the head, and the start rows written
// since the last beat.
// PIN: TestLogShip_TheHeartbeatNamesEveryStartRowHeld
func (s *Shipper) Head() *protocol.LogHead {
	s.mu.Lock()
	walked, era, seen := s.st.walked, s.st.era, s.st.seen
	s.mu.Unlock()
	if !walked {
		return nil
	}
	head, err := stationlog.Head(s.db)
	if err != nil {
		log.Printf("station log shipper: read the head: %v", err)
		return nil
	}
	if head.Era == 0 {
		head.Era = stationlog.FirstEra
	}
	var more []protocol.LogStart
	if head.Era == era && head.ID > seen {
		if more, err = stationlog.StartsIn(s.db, era, seen, head.ID); err != nil {
			log.Printf("station log shipper: read the start rows: %v", err)
			return nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if head.Era != s.st.era {
		return nil
	}
	for _, st := range more {
		if st.ID > s.st.seen {
			s.st.starts = append(s.st.starts, st)
		}
	}
	s.st.seen = max(s.st.seen, head.ID)
	s.st.sentHead = true
	return &protocol.LogHead{Era: era, Head: head.ID, Starts: append([]protocol.LogStart(nil), s.st.starts...)}
}

// Beat calls use with the log as the heartbeat names it (Head), holding the
// pass until use returns, so a heartbeat sent inside use leaves before any
// page above its head: Core reads a head below a row it has applied as a log
// that went back, and closes the era. The pages share the heartbeat's topic
// and partition key (messaging.Client.Publish), so Core reads them in order.
// A heartbeat that names the log and gets out (use returns nil) sets each
// era's beat to its cursor: every page to it went before that heartbeat, and
// Core's answer to it holds them or says what to send again (aim).
// PIN: TestLogShip_NoPageGoesBetweenTheHeadAndItsBeat
// PIN: TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow
func (s *Shipper) Beat(use func(*protocol.LogHead) error) error {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	h := s.Head()
	if err := use(h); err != nil || h == nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.beat = s.st.cursor
	for i := range s.st.older {
		s.st.older[i].beat = s.st.older[i].cursor
	}
	return nil
}

// walk reads the start rows of the era the Edge writes in, walkSpan ids a
// statement, once per run. Until it is done the heartbeat names no log.
func (s *Shipper) walk() error {
	s.mu.Lock()
	walked := s.st.walked
	s.mu.Unlock()
	if walked {
		return nil
	}
	head, err := stationlog.Head(s.db)
	if err != nil {
		return err
	}
	if head.Era == 0 {
		head.Era = stationlog.FirstEra
	}
	var starts []protocol.LogStart
	for after := int64(0); after < head.ID; after += walkSpan {
		got, err := stationlog.StartsIn(s.db, head.Era, after, min(after+walkSpan, head.ID))
		if err != nil {
			return err
		}
		starts = append(starts, got...)
	}
	s.mu.Lock()
	s.st.walked, s.st.era, s.st.starts, s.st.seen = true, head.Era, starts, head.ID
	s.mu.Unlock()
	log.Printf("station log shipper: era %d, head %d, %d start row(s) held", head.Era, head.ID, len(starts))
	return nil
}

// rekey does the re-key Core asked for (TakeAnswer), or the one checkGap
// asks for in an era Core holds none of: it moves the rows from the point on
// into the answer's era, as ids 1, 2, ..., and aims the cursor at the
// answer's applied row there. With no row at or above the point nothing moves
// and the Edge stays in its era; Core's next answer asks again.
// PIN: TestLogShip_ARekeyMovesTheRowsAndShipsThemInCoresEra
func (s *Shipper) rekey() error {
	s.mu.Lock()
	ask := s.st.rekey
	s.mu.Unlock()
	if ask == nil {
		return nil
	}
	from := ask.Rekey.From
	moved, err := stationlog.Rekey(s.db, ask.Rekey.Era, from, ask.Era)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.st
	st.rekey = nil
	if moved == 0 {
		return nil
	}
	var starts []protocol.LogStart
	for _, x := range st.starts {
		if x.ID >= from {
			starts = append(starts, protocol.LogStart{ID: x.ID - from + 1, Mark: x.Mark})
		}
	}
	st.era, st.starts, st.seen = ask.Era, starts, max(0, st.seen-from+1)
	st.cursor, st.beat, st.gap, st.older = ask.Applied, 0, 0, nil
	st.gen++
	log.Printf("station log shipper: era %d closed before row %d: moved %d row(s) into era %d", ask.Rekey.Era, from, moved, ask.Era)
	return nil
}

// Purge deletes the log rows Core holds that are older than Keep, and
// returns how many. The floor is the applied row of the last answer that
// named the log in the Edge's era (appliedIn), so no row above it goes; or,
// lower, Core's applied row in the oldest era below it Core names open whose
// rows the shipper has not seen Core hold (olderEra.pins). With a Core that
// answers without the log it purges by age alone. Before any answer this run,
// or while Core names no row in the Edge's era, it purges nothing. The log's
// newest live row always stays (stationlog.Purge). Whenever it purges, the
// readings history read more than Keep ago goes too, by age alone
// (stationlog.PurgeHistory), as the snapshots it was copied from would have.
// PIN: TestLogShip_PurgeNeverGoesAboveTheAppliedRow
// PIN: TestLogShip_PurgeKeepsAnOlderErasRowsCoreHasNotApplied
func (s *Shipper) Purge(now time.Time) (int64, error) {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	s.mu.Lock()
	st := s.st
	s.mu.Unlock()
	var upto stationlog.Ref
	applied, inEra := appliedIn(&st.ans, st.era)
	switch {
	case st.everNamed && st.walked && inEra && st.rekey == nil:
		upto = stationlog.Ref{Era: st.era, ID: applied}
		for _, o := range st.older {
			if o.pins() {
				upto = stationlog.Ref{Era: o.era, ID: o.applied}
				break
			}
		}
	case !st.everNamed && st.heard && st.sentHead:
		upto = stationlog.Ref{Era: math.MaxInt64, ID: math.MaxInt64}
	default:
		return 0, nil
	}
	n, last, err := stationlog.Purge(s.db, upto, now.Add(-Keep))
	if err == nil {
		var h int64
		h, err = stationlog.PurgeHistory(s.db, now.Add(-Keep))
		n += h
	}
	if n > 0 {
		s.mu.Lock()
		if last.Era == s.st.era {
			kept := s.st.starts[:0]
			for _, x := range s.st.starts {
				if x.ID > last.ID {
					kept = append(kept, x)
				}
			}
			s.st.starts = kept
		}
		s.mu.Unlock()
	}
	if err != nil {
		return n, fmt.Errorf("purge the station log through %d/%d: %w", upto.Era, upto.ID, err)
	}
	return n, nil
}
