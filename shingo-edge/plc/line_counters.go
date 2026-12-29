package plc

// How the poll reads a counter. A process has one production counter, which is
// the line's record of parts made (one tag), and may have
// station counters: each clicks once per assembly where the part leaves the
// bin, and its strokes charge the positions bound to it in place of the
// production counter's. Both are read, seeded, stopped and counted by
// pollCounter; what a kind does alone hangs on LineCounter.Point. A station
// counter may read two tags (one fixture per hand, one hand running at a time)
// and counts their sum: each tag seeds on its own first read and its reset or
// jump is its own (CalculateDelta), and the counter counts the sum once.

import (
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"shingo/protocol/clock"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// counterKey keys one tag of a counter: the counter's row, and which of its
// tags.
type counterKey struct {
	counter int64
	second  bool
}

// lineTag is one of a counter's tags as the pass listed it: its name and its
// own last reading, polled nil for a tag never read.
type lineTag struct {
	key    counterKey
	name   string
	last   int64
	polled *time.Time
}

// tagsOf is the counter's tags, the first first.
func tagsOf(lc counters.LineCounter) []lineTag {
	key := counterKey{counter: lc.ID}
	out := []lineTag{{key: key, name: lc.TagName, last: lc.LastCount, polled: lc.LastPollAt}}
	if lc.TagName2 != "" {
		key.second = true
		out = append(out, lineTag{key: key, name: lc.TagName2, last: lc.LastCount2, polled: lc.LastPollAt2})
	}
	return out
}

// counterName names a counter in the journal by its number in the station's log.
func counterName(lc counters.LineCounter, tag string) string {
	if lc.Point != 0 {
		return fmt.Sprintf("production counter %d (%s/%s)", lc.Point, lc.PLCName, tag)
	}
	return fmt.Sprintf("station counter %d (%s/%s)", lc.ID, lc.PLCName, tag)
}

// pollCounterSafe wraps pollCounter with a recover() so a panic on one counter
// does not kill the polling goroutine, which starts once at edge startup and
// does not restart.
// PIN: TestPollCounterSafe_RecoversFromPanic
func (m *Manager) pollCounterSafe(lc counters.LineCounter) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("plc pollLoop: panic polling %s: %v\n%s", counterName(lc, strings.Join(lc.Tags(), " + ")), r, debug.Stack())
		}
	}()
	m.pollCounter(lc)
}

// pollCounter reads one counter, each of its tags in turn (pollTag), and counts
// the tags that moved, or whose read ends a stop, as one read (CountRead).
// Within a run a gap never re-seeds: a read that failed for an hour while the
// line ran was charged by nothing, and its first good read counts the hour.
// PIN: TestLinePoll_AGapWithinARunIsCounted
func (m *Manager) pollCounter(lc counters.LineCounter) {
	read := CountedRead{PointID: lc.Point, ProcessID: lc.ProcessID, PLCName: lc.PLCName, DeepestRunOut: lc.DeepestRunOut}
	if lc.Point == 0 {
		read.CounterID = lc.ID
	}
	var moved []lineTag
	var anomalies []string
	for _, t := range tagsOf(lc) {
		m.lookedAt(t.key)
		tr, anomaly, ok := m.pollTag(lc, t)
		if !ok {
			continue
		}
		moved = append(moved, t)
		read.Tags = append(read.Tags, tr)
		read.Delta += tr.Delta
		if anomaly != "" {
			anomalies = append(anomalies, anomaly)
		}
		if read.CatchUp == "" {
			read.CatchUp = m.catchUp(t.key)
		}
	}
	if len(moved) == 0 {
		return
	}
	read.Anomaly = strings.Join(anomalies, ", ")
	// The strokes' identity is decided before the count, so the reading row, the
	// hour, the event and Core carry one style: the style that runs the part the
	// PLC reported, or the counter's when the part says nothing. A production
	// counter's reading of 0 strokes names its style too; a station's names none.
	if lc.Point != 0 || read.Delta > 0 {
		read.ID = m.emitter.AttributeTick(lc.ProcessID, lc.StyleID)
	}
	// The clock is read once, before the count: the reading row carries it to
	// Core, and a re-send after a reboot carries the same.
	read.At = clock.Now().UTC()
	// The counter's rows and the strokes' count are one transaction (CountRead).
	// A tag's count is written only while its counter still reads that tag (a
	// counter re-pointed since the list seeds on its next read): not written,
	// nothing is counted, and the next pass reads these strokes again.
	// PIN: TestPoll_FailedWriteDoesNotEmit, TestPoll_RepointMidPassKeepsTheSeed
	repointed := false
	read.Write = func(ex counters.DBTX, reading stationlog.Ref) (bool, error) {
		for i, t := range moved {
			wrote, err := counters.UpdateLineCounterRead(ex, lc.ID, lc.PLCName, t.name, t.key.second, read.Tags[i].Value, read.At, read.Delta > 0, reading)
			if err != nil {
				return false, fmt.Errorf("update %s: %w", counterName(lc, t.name), err)
			}
			if !wrote {
				log.Printf("%s was pointed at another tag as it was read -- not counted", counterName(lc, t.name))
				repointed = true
				return false, nil
			}
		}
		return true, nil
	}
	counted := m.emitter.CountRead(read)
	for _, t := range moved {
		switch {
		case counted:
			m.counted(t.key)
		case !repointed:
			// A count that failed is a stop, as a read that failed is: the next
			// one that commits counts what the counter did meanwhile.
			// PIN: TestCountedPoll_ACountThatAlwaysFailsIsShown (shingo-edge engine)
			m.stopCounting(t.key, stationlog.CatchUpFailed)
		}
	}
}

// pollTag reads one of a counter's tags and reports whether it moved (or,
// unchanged, ends its stop), with its reading and delta: the count writes it.
// The PLC is the truth: a jump and a reset are counts like any other, in the
// pass that read them, and nothing gates on the anomaly. A reset counts its new
// reading, the strokes since the tag restarted (CalculateDelta), never the drop.
// PIN: TestPLCTruth_JumpEmitsItsDeltaInThePass, TestPLCTruth_ResetIsCountedAsATick
func (m *Manager) pollTag(lc counters.LineCounter, t lineTag) (TagRead, string, bool) {
	// Raised each pass, as a failed read is, so the strip names a counter whose
	// PLC WarLink lacks.
	if !m.IsConnected(lc.PLCName) {
		return m.unread(lc, t, m.notConnected(lc.PLCName))
	}
	val, err := m.ReadTag(lc.PLCName, t.name)
	if err != nil {
		return m.unread(lc, t, err.Error())
	}
	n, ok := toInt64(val)
	if !ok {
		return m.unread(lc, t, fmt.Sprintf("read is not a number: %T %v", val, val))
	}
	m.unreadSaid.Delete(t.key)
	m.emitter.EmitCounterRead(lc.Point, lc.PLCName, t.name, n)

	// A held tag writes nothing this pass: its strokes stay in the counter for a
	// later pass to count (a re-point's catch-up waiting for the new slot's part
	// identity, SetPointHold).
	if m.pointHeld(lc.PLCName, t.name) {
		m.stopCounting(t.key, stationlog.CatchUpHeld)
		return TagRead{}, "", false
	}

	// A tag never read seeds from its first read: the PLC's counter is a running
	// total, so the first read is where counting starts, and it charges nothing.
	// A re-point makes the tag unread again; a first read of 0 is a read, a
	// failed one is not.
	// PIN: TestCounterSeed_FirstReadChargesNothing, TestLinePoll_FirstReadSeedsThenCounts
	if t.polled == nil {
		if wrote, err := counters.UpdateLineCounterRead(m.db.DB, lc.ID, lc.PLCName, t.name, t.key.second, n, clock.Now(), false, stationlog.Ref{}); err != nil || !wrote {
			log.Printf("seed %s at %d: written=%t %v", counterName(lc, t.name), n, wrote, err)
			return TagRead{}, "", false
		}
		m.counted(t.key)
		m.emitter.EmitCounterSeeded(lc.PLCName, t.name)
		log.Printf("%s: first read, %d; counting from here, nothing charged", counterName(lc, t.name), n)
		return TagRead{}, "", false
	}

	// An unchanged read writes nothing, unless a stop is open: then it is
	// counted, 0 strokes, its reading the stop's catch-up, and the stop ends.
	// PIN: TestCounterPoll_AnUnchangedReadWritesNothing (shingo-edge engine)
	// PIN: TestCatchUp_AStopEndsAtTheFirstReadAfterIt, TestLinePoll_AStopEndsAtTheFirstReadAfterIt
	delta, anomaly := CalculateDelta(t.last, n, m.counterJumpThreshold)
	if delta == 0 && anomaly == "" && m.catchUp(t.key) == "" {
		return TagRead{}, "", false
	}
	m.DebugLog.Log("counter delta: %s last=%d new=%d delta=%d anomaly=%s", counterName(lc, t.name), t.last, n, delta, anomaly)
	return TagRead{Second: t.key.second, Name: t.name, Value: n, Delta: delta}, anomaly, true
}

// unread is a pass that read no number at t: why is raised as a read error each
// pass, said in the journal once a streak, and opens a stop, whose catch-up
// counts what the counter did meanwhile.
// PIN: TestCounterPoll_AFailedReadIsSaidOnceAStreak
func (m *Manager) unread(lc counters.LineCounter, t lineTag, why string) (TagRead, string, bool) {
	if _, said := m.unreadSaid.LoadOrStore(t.key, struct{}{}); !said {
		log.Printf("%s: %s; nothing is counted until it reads a number", counterName(lc, t.name), why)
	}
	m.DebugLog.Log("counter read error: %s: %s", counterName(lc, t.name), why)
	m.stopCounting(t.key, stationlog.CatchUpFailed)
	m.emitter.EmitCounterReadError(lc.Point, lc.PLCName, t.name, why)
	return TagRead{}, "", false
}
