package engine

import (
	"errors"
	"log"
	"slices"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/corecopy"
)

// HandleSourcingState persists Core's sourceability feed (SubjectSourcingState)
// into the Edge cache, so the changeover picker and other HMI screens read the
// last-known verdict from SQLite with no Core round trip at click time. A full
// snapshot (report.Snapshot) replaces the whole cache, even with zero states,
// so styles Core no longer reports drop out; a change delta upserts only the
// styles whose verdict moved. Either is a copy of FeedSourcing arriving: once
// stored, the cache's digest is held with the time it came (corecopy.CurrentAt
// reads it) and the heartbeat quotes it, so a lost delta shows as a difference
// and Core's compare sends the snapshot.
func (e *Engine) HandleSourcingState(report protocol.SourcingStateReport) {
	var err error
	if report.Snapshot {
		err = e.db.ReplaceSourcingState(report.States)
	} else {
		if len(report.States) == 0 {
			return
		}
		err = e.db.UpsertSourcingState(report.States)
	}
	if err != nil {
		log.Printf("sourcing_state: persist (snapshot=%v, %d states): %v",
			report.Snapshot, len(report.States), err)
		return
	}
	if d, ok := e.sourcingDigest(); ok {
		e.copies.Hold(protocol.FeedSourcing, d, "")
	}
	// Every stored report is announced, the periodic full one included: a
	// station rebuilds when it draws a named process (its own, or a served
	// cell's). Nothing is read to tell whether a verdict moved.
	// PIN: TestSourcingStateChanged_EveryReport
	var named []string
	for _, s := range report.States {
		if !slices.Contains(named, s.ProcessID) {
			named = append(named, s.ProcessID)
		}
	}
	e.Events.Emit(Event{
		Type:      EventSourcingStateChanged,
		Timestamp: clock.Now(),
		Payload:   SourcingStateChangedEvent{Processes: named},
	})
}

// sourcingDigest is the FeedSourcing digest of this Edge's sourcing cache: one
// SQLite read, with the function Core digests the station's snapshot with. Left
// out (ok false) when the cache cannot be read: an unread cache confirms
// nothing. Unlike the refusals digest it is quoted before the first ack too, so
// the boot burst's heartbeat already names it.
func (e *Engine) sourcingDigest() (string, bool) {
	states, err := e.db.ListSourcingState()
	if err != nil {
		e.logFn("feeds: read the sourcing cache for the heartbeat: %v — left out", err)
		return "", false
	}
	d, err := protocol.SourcingDigest(states)
	if err != nil {
		e.logFn("feeds: digest the sourcing cache: %v — left out", err)
		return "", false
	}
	e.copies.Note(protocol.FeedSourcing, d)
	return d, true
}

// SourcingStateForProcess returns the cached sourceability verdicts for a
// process (keyed by its Name — the feed's process key) for the changeover
// pickers and the start, and whether the copy they come from is current:
// corecopy.CurrentAt over the feed's arrival and Core's last confirmation, the
// rule every screen applies to a held copy. A verdict from a copy that is not
// current says nothing about stock now ("stock not checked"). A local SQLite
// read (no Core round-trip). Degrades to nil on error so the picker still
// renders — a missing verdict just shows no annotation.
func (e *Engine) SourcingStateForProcess(process string) ([]protocol.SourcingState, bool) {
	received, confirmed, restored := e.FeedTimes(protocol.FeedSourcing)
	_, old := corecopy.CurrentAt(received, confirmed, restored, e.feeds.clock())
	states, err := e.db.ListSourcingStateForProcess(process)
	if err != nil {
		log.Printf("sourcing_state: read for process %q: %v", process, err)
		return nil, !old
	}
	return states, !old
}

// changeoverStockAdvisory is the changeover start's stock gate, and it never
// refuses: a changeover started without stock queues its supply legs as
// Awaiting Stock (Core's pair rule parks both legs of a pair on the supply's
// material wait) and goes on once the bins are loaded, as the steady-state
// door does (requestNodeFromClaim); a refusal dead-ends the operator with idle
// robots. It reads the feed's held verdict for the to-style, with no round
// trip, and logs the missing payloads as the advisory; no verdict, or a copy
// past corecopy.CurrentAt, is logged as "stock not checked", the pickers' words.
// PIN: TestStartChangeover_TheStockGateReadsTheFeed
func (e *Engine) changeoverStockAdvisory(processID, toStyleID int64) {
	process, perr := e.db.GetProcess(processID)
	style, serr := e.db.GetStyle(toStyleID)
	if perr != nil || serr != nil {
		e.logFn("changeover: process %d → style %d starting with stock not checked: %v",
			processID, toStyleID, errors.Join(perr, serr))
		return
	}
	states, current := e.SourcingStateForProcess(process.Name)
	i := slices.IndexFunc(states, func(s protocol.SourcingState) bool { return s.StyleID == style.Name })
	switch {
	case i < 0 || !current:
		e.logFn("changeover: process %d → style %d starting with stock not checked (verdict held %v, copy current %v)",
			processID, toStyleID, i >= 0, current)
	case len(states[i].Missing) > 0:
		e.logFn("changeover: process %d → style %d starting with %d payload(s) not yet in stock; supply legs will queue as Awaiting Stock until loaded: %v",
			processID, toStyleID, len(states[i].Missing), states[i].Missing)
	}
}
