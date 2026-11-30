// sourceability_monitor.go: the always-on sourceability recompute, Core side.
// The plant-wide computation (store/sourceability) answers, for every
// configured (process, style), whether it can be sourced now. This monitor
// keeps the answer fresh without polling: bin, order and reservation changes
// mark the affected styles dirty through the plant.claims payload-to-styles
// index, one batched recompute runs per debounce window, and a periodic full
// recompute is the safety net (and picks up added or removed styles). It is a
// pure read, and its state is in memory: a skipped cycle is acceptable, and a
// restart re-derives everything from the DB.

package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/domain"
	"shingocore/internal/lockorder"
	"shingocore/store/demands"
	"shingocore/store/plantclaims"
	"shingocore/store/sourceability"
)

const (
	// SourceabilityDebounceWindow coalesces a burst of change events into one
	// recompute. Design range 250–500 ms. Exported for tests that wait out the
	// recompute a bin move arms (cmd/seeddev's kanban rig), so they read the
	// window instead of a copy of it.
	SourceabilityDebounceWindow = 300 * time.Millisecond
	// sourceabilityFullInterval is the safety-net full recompute cadence. The
	// pass takes the samples and publishes what changed; a station whose style
	// disappeared gets its snapshot at once (a delta cannot say "gone"). Every
	// other snapshot is the heartbeat compare's (FeedSourcing, StationReport).
	sourceabilityFullInterval = 2 * time.Minute
)

// SourceabilityMonitor recomputes per-(process, style) sourceability on change,
// debounced, and serves the latest state to readers.
type SourceabilityMonitor struct {
	eng *Engine
	cfg sourceability.Config

	rateWindow     time.Duration
	debounceWindow time.Duration
	fullInterval   time.Duration

	// recomputeFn runs a scoped recompute for the given dirty keys. A field so
	// the debounce logic can be unit-tested without a database; production wiring
	// points it at recomputeKeys.
	recomputeFn func(keys []plantclaims.ProcessKey)
	// publishFn ships a sourcing-state report to one station (or to every
	// station, protocol.StationBroadcast). A field so the per-station and
	// change-only publish logic can be tested with a capturing stub; production
	// wiring points it at SubjectSourcingState on the outbox.
	publishFn func(station string, r protocol.SourcingStateReport)
	// sentFn is told of each send before it goes (SetSentFunc). Atomic because
	// the composition root sets it after Run has started.
	sentFn atomic.Pointer[func(station string)]

	mu lockcheck.Mutex[lockorder.SourceabilityMonitor]
	// dirty is the set of (process, style) awaiting recompute; drained per window.
	dirty map[plantclaims.ProcessKey]struct{}
	// state is the latest verdict per (process, style).
	state map[plantclaims.ProcessKey]sourceability.StyleState
	// index is payload → the styles that require it, cached from the last full
	// recompute so an event maps to affected styles without a per-event query.
	index map[string][]plantclaims.ProcessKey
	// stations is process → the station that published it (process_styles.
	// station_uid), refreshed on every full pass. A process absent from it has no
	// recorded station and goes to every station.
	stations map[string]string
	// computed is set once the first full pass has run: before it there is no
	// verdict to report (StationReport) and nothing to publish.
	computed bool
	// timer arms the debounced flush; nil when idle.
	timer *time.Timer
	// stopped is set by stop, with the engine's Stop: no debounce arms or
	// fires after it, and the safety-net loop runs no further pass.
	stopped bool
	// inflight counts the recomputes running off the debounce or the safety
	// net, so stop can wait for them before the caller closes the database.
	inflight sync.WaitGroup
	// recomputes counts recompute passes (full + dirty) for the batching test.
	recomputes int
}

// NewSourceabilityMonitor constructs the monitor from engine config. Yellow ships
// dark (EnableAtRisk false) until the owner validates the rate window.
func NewSourceabilityMonitor(e *Engine) *SourceabilityMonitor {
	sc := e.cfg.Sourceability
	m := &SourceabilityMonitor{
		eng:            e,
		cfg:            sourceability.Config{YellowEnabled: sc.EnableAtRisk, Horizon: sc.Horizon},
		rateWindow:     sc.RateWindow,
		debounceWindow: SourceabilityDebounceWindow,
		fullInterval:   sourceabilityFullInterval,
		dirty:          map[plantclaims.ProcessKey]struct{}{},
		state:          map[plantclaims.ProcessKey]sourceability.StyleState{},
		index:          map[string][]plantclaims.ProcessKey{},
	}
	m.recomputeFn = m.recomputeKeys
	m.publishFn = m.broadcast
	return m
}

// broadcast ships a sourcing-state report to one station — or to every station,
// protocol.StationBroadcast — on SubjectSourcingState. Best-effort: a send
// failure is logged, not fatal — the Edge's digest then differs from Core's and
// the next heartbeat compare sends the snapshot, and each edge's persisted
// cache carries it over a Core partition.
func (m *SourceabilityMonitor) broadcast(station string, report protocol.SourcingStateReport) {
	if err := m.eng.SendDataToEdge(protocol.SubjectSourcingState, station, report); err != nil {
		m.eng.logFn("sourceability: publish to %s (snapshot=%v, %d states): %v",
			station, report.Snapshot, len(report.States), err)
	}
}

// SetSentFunc installs who is told of every report the monitor sends, by the
// station it goes to or protocol.StationBroadcast: Core's feeds, which record
// the copy so that a heartbeat quoting it is converging (messaging
// CoreDataService.SourcingSent). fn is called outside the monitor's lock and
// may read it back (StationReport).
func (m *SourceabilityMonitor) SetSentFunc(fn func(station string)) { m.sentFn.Store(&fn) }

// publish is every send of a report. The state it reports has landed and the
// send has not, so what SetSentFunc's fn reads is what the send leaves the
// station holding (pinned by TestSourcingFeed_AnEdgeApplyingEveryPushIsNotFlagged).
func (m *SourceabilityMonitor) publish(station string, r protocol.SourcingStateReport) {
	if fn := m.sentFn.Load(); fn != nil {
		(*fn)(station)
	}
	m.publishFn(station, r)
}

// Where a verdict goes: each Edge reads the verdicts of its own processes only
// (ListSourcingStateForProcess), so a verdict goes to the station that
// published its process (process_styles.station_uid). A process with no
// recorded station (an older Edge's, or any in the first minutes after the
// migration) goes to every station, and is in every station's snapshot too,
// so each Edge's full replace stays complete for what it reads.

// stationOf is where a process's verdicts go: its recorded station, or every
// station when none is recorded. Caller holds m.mu.
func (m *SourceabilityMonitor) stationOf(process string) string {
	if st, ok := m.stations[process]; ok && st != "" {
		return st
	}
	return protocol.StationBroadcast
}

// publishDeltas sends each station the change delta for its own processes, and
// every station the delta for unrouted ones. Change-only by construction: a
// station with nothing changed is sent nothing.
func (m *SourceabilityMonitor) publishDeltas(changed []sourceability.StyleState) {
	if len(changed) == 0 || m.publishFn == nil {
		return
	}
	m.mu.Lock()
	byStation := map[string][]sourceability.StyleState{}
	var order []string
	for _, s := range changed {
		st := m.stationOf(s.ProcessID)
		if _, seen := byStation[st]; !seen {
			order = append(order, st)
		}
		byStation[st] = append(byStation[st], s)
	}
	m.mu.Unlock()
	for _, st := range order {
		m.publish(st, toReport(byStation[st], false))
	}
}

// publishSnapshots sends each station in targets a full snapshot of its own
// processes plus every unrouted one: the stations a disappeared style was
// being sent to.
func (m *SourceabilityMonitor) publishSnapshots(states []sourceability.StyleState, targets map[string]bool) {
	if m.publishFn == nil {
		return
	}
	if targets[protocol.StationBroadcast] {
		// A snapshot "to every station" is the whole plant — the fallback, and
		// what an unrouted removal asks for.
		m.publish(protocol.StationBroadcast, toReport(states, true))
		return
	}
	names := make([]string, 0, len(targets))
	for st := range targets {
		names = append(names, st)
	}
	sort.Strings(names)
	for _, st := range names {
		m.publish(st, toReport(m.snapshotFor(st, states), true))
	}
}

// snapshotFor is one station's view of the plant: its own processes' verdicts
// and every unrouted process's.
func (m *SourceabilityMonitor) snapshotFor(station string, states []sourceability.StyleState) []sourceability.StyleState {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []sourceability.StyleState
	for _, s := range states {
		if st := m.stationOf(s.ProcessID); st == station || st == protocol.StationBroadcast {
			out = append(out, s)
		}
	}
	return out
}

// StationReport is one station's full snapshot, for the heartbeat compare
// (FeedSourcing): its own processes' verdicts and every unrouted process's,
// sorted by (process, style), with no read. ok is false before the monitor's
// first pass has run, so the key is left out of the ack and nothing is sent or
// confirmed. A Pi that reconnects is current one heartbeat later, the first
// one in its boot burst.
func (m *SourceabilityMonitor) StationReport(station string) (protocol.SourcingStateReport, bool) {
	m.mu.Lock()
	if !m.computed {
		m.mu.Unlock()
		return protocol.SourcingStateReport{}, false
	}
	states := make([]sourceability.StyleState, 0, len(m.state))
	for _, s := range m.state {
		states = append(states, s)
	}
	m.mu.Unlock()
	sort.Slice(states, func(i, j int) bool {
		if states[i].ProcessID != states[j].ProcessID {
			return states[i].ProcessID < states[j].ProcessID
		}
		return states[i].StyleID < states[j].StyleID
	})
	return toReport(m.snapshotFor(station, states), true), true
}

// Run does a startup full recompute, then runs the periodic full recompute until
// ctx is cancelled. Event-driven recomputes happen via the bus subscriptions
// wired in SetupEngineListeners.
func (m *SourceabilityMonitor) Run(ctx context.Context) {
	m.recomputeAll()
	go func() {
		t := clock.Default().NewTicker(m.fullInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C():
				if !m.begin() {
					return
				}
				m.recomputeAll()
				m.inflight.Done()
			}
		}
	}()
}

// onPayloadChanged marks every style that requires payload dirty and arms the
// debounce. An event for a payload no style claims is ignored — no wasted
// recompute. Bin/order/reservation events all funnel through here by payload.
func (m *SourceabilityMonitor) onPayloadChanged(payload string) {
	if payload == "" {
		return
	}
	m.mu.Lock()
	keys := m.index[payload]
	if len(keys) == 0 {
		m.mu.Unlock()
		return
	}
	for _, k := range keys {
		m.dirty[k] = struct{}{}
	}
	m.arm()
	m.mu.Unlock()
}

// arm (re)starts the debounce timer. Caller holds mu. A stopped monitor arms
// nothing.
func (m *SourceabilityMonitor) arm() {
	if m.stopped {
		return
	}
	if m.timer == nil {
		m.timer = time.AfterFunc(m.debounceWindow, m.flush)
		return
	}
	m.timer.Reset(m.debounceWindow)
}

// flush drains the dirty set and recomputes it once. Runs off the debounce
// timer, so many events in a window collapse to a single recompute.
func (m *SourceabilityMonitor) flush() {
	m.mu.Lock()
	if m.stopped || len(m.dirty) == 0 {
		m.timer = nil
		m.mu.Unlock()
		return
	}
	keys := make([]plantclaims.ProcessKey, 0, len(m.dirty))
	for k := range m.dirty {
		keys = append(keys, k)
	}
	m.dirty = map[plantclaims.ProcessKey]struct{}{}
	m.timer = nil
	m.inflight.Add(1)
	m.mu.Unlock()
	defer m.inflight.Done()

	m.recomputeFn(keys)
}

// begin counts a safety-net pass in flight, or reports false once the monitor
// has stopped. A true is paired with inflight.Done.
func (m *SourceabilityMonitor) begin() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	m.inflight.Add(1)
	return true
}

// stop ends the monitor with the engine (Engine.Stop). The debounce is an
// AfterFunc outside the Run context, which cancelling that context does not
// reach, so a flush armed just before Stop would read a closed database. After
// stop nothing arms or fires, and a recompute already running finishes before
// it returns. The add in flush and begin is under mu, the lock that sets
// stopped, so it is ordered before the Wait.
// PIN: TestSourceabilityMonitor_StopCancelsAnArmedDebounce
// PIN: TestSourceabilityMonitor_StopWaitsForARunningRecompute
func (m *SourceabilityMonitor) stop() {
	m.mu.Lock()
	m.stopped = true
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.mu.Unlock()
	m.inflight.Wait()
}

// recomputeKeys recomputes just the dirty styles (set-based) and updates their
// state. The plant snapshot read is shared; only the listed styles are scored.
func (m *SourceabilityMonitor) recomputeKeys(keys []plantclaims.ProcessKey) {
	if len(keys) == 0 {
		return
	}
	in, err := sourceability.BuildInputs(m.eng.db.DB, m.rateWindow)
	if err != nil {
		m.eng.logFn("sourceability: recompute build inputs: %v", err)
		return
	}
	in.Styles = keys
	states := sourceability.Compute(in, m.cfg, time.Now())

	var changed []sourceability.StyleState
	var persist []verdictChange
	m.mu.Lock()
	for _, s := range states {
		k := plantclaims.ProcessKey{ProcessID: s.ProcessID, StyleID: s.StyleID}
		old, existed := m.state[k]
		m.state[k] = s
		if !existed || wireChanged(old, s) {
			changed = append(changed, s)
			prev := ""
			if existed {
				prev = string(old.Status)
			}
			persist = append(persist, verdictChange{k.ProcessID, k.StyleID, s, prev})
		}
	}
	m.recomputes++
	m.mu.Unlock()

	// Change-only publish: nothing moved → nothing on the wire (no steady-state
	// chatter). Only the styles whose verdict actually changed go out, as a
	// delta, each to the station its process belongs to.
	m.publishDeltas(changed)
	// This is the path a real plant change runs, the debounced scoped
	// recompute; recomputeAll is the safety net. Both persist, or the history
	// would record only what the periodic sweep happened to catch.
	m.persistChanges(persist)
	m.emitSourcingUpdated(len(changed))
}

// loaderSamples builds one projection per monitored loader binding: the
// payload's whole in-loop total against the rate the plant burns it at. On
// the full pass only: the debounced path reacts to a bin moving and carries no
// read that exists for history. Bindings come from demand_registry, the record
// the threshold monitor reads too. The total is Core's (SystemUOPForPayload,
// bins plus lineside buckets, the number threshold decisions read); an Edge
// disagreement opens a report_divergence episode and is not folded in. One
// call for every payload (two statements whatever the list). Best-effort: a
// failed read logs and returns nothing. It returns the bindings and totals
// too, so the forecaster plans the same places for no statement of its own.
func (m *SourceabilityMonitor) loaderSamples(in sourceability.Inputs) ([]sourceability.TTESample, []demands.RegistryEntry, map[string]int) {
	bindings, err := m.eng.db.ListDemandThresholds()
	if err != nil {
		m.eng.logFn("sourceability: loader samples: list monitored bindings: %v — none this pass", err)
		return nil, nil, nil
	}
	if len(bindings) == 0 {
		return nil, nil, nil
	}

	seen := make(map[string]struct{}, len(bindings))
	payloads := make([]string, 0, len(bindings))
	for _, b := range bindings {
		// An empty payload code is not a payload. SystemUOPForPayload rejects
		// the whole request if one reaches it, which would cost every binding's
		// sample for one malformed row.
		if b.PayloadCode == "" {
			continue
		}
		if _, dup := seen[b.PayloadCode]; dup {
			continue
		}
		seen[b.PayloadCode] = struct{}{}
		payloads = append(payloads, b.PayloadCode)
	}
	if len(payloads) == 0 {
		return nil, bindings, nil
	}

	totals, err := m.eng.InventoryService().SystemUOPForPayload(context.Background(), payloads)
	if err != nil {
		m.eng.logFn("sourceability: loader samples: system UOP: %v — none this pass", err)
		return nil, bindings, nil
	}
	total := make(map[string]int, len(totals.Counts))
	for _, c := range totals.Counts {
		total[c.PayloadCode] = c.TotalUOP
	}

	out := make([]sourceability.TTESample, 0, len(bindings))
	for _, b := range bindings {
		if b.PayloadCode == "" {
			continue
		}
		out = append(out, sourceability.LoaderSample(
			b.CoreNodeName, b.PayloadCode, total[b.PayloadCode],
			in.RatePerSec[b.PayloadCode], b.ReplenishUOPThreshold))
	}
	return out, bindings, total
}

// verdictChange is one persisted verdict movement, collected under the
// monitor's lock and written outside it — a DB round trip must not hold a
// mutex that the SSE broadcast and every read path also take.
type verdictChange struct {
	processID, styleID string
	state              sourceability.StyleState
	prevStatus         string
}

// persistChanges writes verdict movements to sourceability_events, so a
// condition the monitor knows (zero system stock for a style) is recorded, not
// only broadcast. Edge-triggered, so steady state writes nothing. Best-effort:
// a failed write is logged, and a lost history row must not stop the monitor
// telling the Edge what it can source.
// PIN: TestSourceabilityEvents_OneRowPerTransitionNotPerTick
func (m *SourceabilityMonitor) persistChanges(changes []verdictChange) {
	for _, c := range changes {
		if err := sourceability.RecordChange(m.eng.db.DB, c.processID, c.styleID, c.state, c.prevStatus); err != nil {
			m.eng.logFn("sourceability: record verdict change %s/%s: %v", c.processID, c.styleID, err)
		}
	}
}

// emitSourcingUpdated tells the Core SSE layer that a verdict MOVED. It is the
// precise signal the /sourcing page refreshes on: the page displays verdicts, so
// it should react to a verdict changing and to nothing else.
//
// No change, no event. That is the whole point — the page previously refreshed
// on bin-update/inventory-update, the pool reads that FEED a verdict, so a bin
// moving anywhere on the plant refreshed a page whose content had not changed.
func (m *SourceabilityMonitor) emitSourcingUpdated(changed int) {
	if changed <= 0 || m.eng == nil || m.eng.Events == nil {
		return
	}
	m.eng.Events.Emit(Event{
		Type:    EventSourcingUpdated,
		Payload: SourcingUpdatedEvent{Changed: changed},
	})
}

// recomputeAll scores every configured style and REPLACES the state map (so
// styles removed from the mirror drop out) and the payload→styles index. Startup
// + periodic safety net.
func (m *SourceabilityMonitor) recomputeAll() {
	in, err := sourceability.BuildInputs(m.eng.db.DB, m.rateWindow)
	if err != nil {
		m.eng.logFn("sourceability: full recompute build inputs: %v", err)
		return
	}

	// Where each process's verdicts go, read with the plant, swapped in after
	// the diff so a style that disappeared is routed by where it was being
	// sent. A failed read keeps the last map: a wrong route for one pass is a
	// delta to the wrong Pi's unread rows, and an unplaced process still goes
	// to every station.
	stations, serr := m.eng.db.ProcessStations()
	if serr != nil {
		m.eng.logFn("sourceability: read process stations: %v — keeping the last routing", serr)
	}

	// THE RUNNING STYLE IS READ HERE, not in BuildInputs, because only this path
	// uses it — it scopes the kept cell samples and no verdict consults it. Read
	// on the debounced path it was a query per bin movement for an answer that
	// path discards, and a read error there failed the verdict itself. A failure
	// here costs the cell samples for one pass and nothing else.
	active, err := sourceability.ActiveStyles(m.eng.db.DB)
	if err != nil {
		m.eng.logFn("sourceability: full recompute active styles: %v — no cell samples this pass", err)
	}
	in.ActiveStyles = active

	states, samples := sourceability.ComputeWithSamples(in, m.cfg, time.Now())

	// A loader place gets a sample too: without it no forecast is recorded
	// about the places threshold demand comes from, so the score's threshold
	// arm has nothing to join. A sample not taken cannot be recovered; a
	// scorer can be fixed later against kept rows.
	// PIN: TestLoaderSample_ThresholdEpisodeAtALoaderNodeIsScoreable
	loaderRows, bindings, totals := m.loaderSamples(in)
	samples = append(samples, loaderRows...)

	// Keep the projection this pass already made (lineTTE), so the forecast
	// can be checked against what happened. On the full pass only: on the
	// debounced path, fired by bin movement, it would put a round trip on the
	// path that reacts to a bin moving. Best-effort, like persistChanges.
	if len(samples) > 0 {
		if err := sourceability.RecordTTESamples(m.eng.db.DB, samples, sourceability.TTERetention); err != nil {
			m.eng.logFn("sourceability: record tte samples: %v", err)
		}
	}

	// THE FORECAST, on this pass only and from what it already read
	// (forecaster.go): the places, their stock and their rates.
	m.forecast(in, stations, bindings, totals)

	newState := make(map[plantclaims.ProcessKey]sourceability.StyleState, len(states))
	for _, s := range states {
		newState[plantclaims.ProcessKey{ProcessID: s.ProcessID, StyleID: s.StyleID}] = s
	}
	newIndex := buildPayloadIndex(in.Claims)

	m.mu.Lock()
	// Diff BEFORE replacing. The SSE event follows real verdict movement, not
	// the two-minute cadence: an idle plant would refresh the page on a timer
	// forever. Count it, including styles that disappeared from the mirror.
	changed := 0
	// persist collects the changes to write down. Built under the lock,
	// written outside it — a DB round trip must not hold the monitor's mutex,
	// which the SSE broadcast and every read path also take.
	var persist []verdictChange
	var moved []sourceability.StyleState
	for k, s := range newState {
		old, existed := m.state[k]
		if !existed || wireChanged(old, s) {
			changed++
			moved = append(moved, s)
			prev := ""
			if existed {
				prev = string(old.Status)
			}
			persist = append(persist, verdictChange{k.ProcessID, k.StyleID, s, prev})
		}
	}
	// A style that disappeared cannot be said with a delta — the Edge upserts
	// deltas — so the stations it was sent to get a fresh snapshot now.
	var gone map[string]bool
	for k := range m.state {
		if _, still := newState[k]; !still {
			changed++
			if gone == nil {
				gone = map[string]bool{}
			}
			gone[m.stationOf(k.ProcessID)] = true
		}
	}
	m.state = newState
	m.index = newIndex
	if serr == nil {
		m.stations = stations
	}
	m.recomputes++
	first := !m.computed
	m.computed = true
	m.mu.Unlock()

	if !first {
		m.publishFullPass(states, moved, gone)
	}

	m.persistChanges(persist)

	m.emitSourcingUpdated(changed)
}

// publishFullPass is what a full pass after the first publishes: what changed,
// as per-station deltas, and a fresh snapshot to each station whose style
// disappeared. The first pass publishes nothing: every style is new to it, and
// each Edge's cache is set right by the heartbeat compare, which sends a
// station its snapshot only when the Edge's digest differs (FeedSourcing). That
// compare is also what heals a lost delta and what a reconnecting Pi gets,
// which retires the 30-minute snapshot to every station and the snapshot on
// every (re)registration.
func (m *SourceabilityMonitor) publishFullPass(states, moved []sourceability.StyleState, gone map[string]bool) {
	m.publishDeltas(moved)
	if gone != nil {
		m.publishSnapshots(states, gone)
	}
}

// wireChanged reports whether the operator-visible verdict changed between two
// computes: status, the missing list, or which lines are at risk. It ignores
// time-to-empty magnitude and ComputedAt, so steady-state TTE drift does not
// spam the feed. Nothing refreshes those on the Edge any more, and nothing
// there reads them; protocol.SourcingDigest leaves them out for the same
// reason.
func wireChanged(a, b sourceability.StyleState) bool {
	if a.Status != b.Status {
		return true
	}
	if !equalStrings(a.Missing, b.Missing) {
		return true
	}
	// Absent decides the Edge's dry-source guard, so its flip goes out now and
	// not at the next snapshot.
	if !equalStrings(a.Absent, b.Absent) {
		return true
	}
	// The flagged payload list, not the counts: whether a missing payload has
	// stock in an undeclared carrier changes the operator's action; how many
	// is magnitude, which rides the sentence (Reason) to the digest.
	// PIN: TestWireChanged_FollowsTheFlaggedPayloadListNotTheCount
	if !equalStrings(undeclaredPayloads(a), undeclaredPayloads(b)) {
		return true
	}
	if len(a.AtRisk) != len(b.AtRisk) {
		return true
	}
	for i := range a.AtRisk {
		if a.AtRisk[i].NodeName != b.AtRisk[i].NodeName || a.AtRisk[i].PayloadCode != b.AtRisk[i].PayloadCode {
			return true
		}
	}
	return false
}

// undeclaredPayloads projects the flagged findings onto their payload codes.
// Order is Compute's, which follows the sorted Missing list, so two equal sets
// compare equal without a sort here.
func undeclaredPayloads(s sourceability.StyleState) []string {
	if len(s.UndeclaredCarriers) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.UndeclaredCarriers))
	for _, f := range s.UndeclaredCarriers {
		out = append(out, f.PayloadCode)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// toReport projects computed styles onto the wire shape, generating each one's
// operator sentence. snapshot marks a full replace vs a change delta.
func toReport(states []sourceability.StyleState, snapshot bool) protocol.SourcingStateReport {
	out := protocol.SourcingStateReport{Snapshot: snapshot}
	for _, s := range states {
		out.States = append(out.States, toWire(s))
	}
	return out
}

func toWire(s sourceability.StyleState) protocol.SourcingState {
	ws := protocol.SourcingState{
		ProcessID:  s.ProcessID,
		StyleID:    s.StyleID,
		Status:     string(s.Status),
		Missing:    s.Missing,
		Absent:     s.Absent,
		Reason:     reasonFor(s),
		ComputedAt: s.ComputedAt,
	}
	for _, r := range s.AtRisk {
		ws.AtRisk = append(ws.AtRisk, protocol.SourcingAtRisk{
			PayloadCode:        r.PayloadCode,
			Node:               r.NodeName,
			TimeToEmptySeconds: r.TimeToEmpty.Seconds(),
		})
	}
	return ws
}

// reasonFor builds the operator-facing sentence Core owns and the HMI displays
// verbatim — the generated-sentence style (no new vocabulary), matching the
// design's operator-reads column.
func reasonFor(s sourceability.StyleState) string {
	switch s.Status {
	case sourceability.StatusNotConfigured:
		// Deliberately not phrased as a capability. The style has no claims, so
		// the system knows nothing about whether it could be sourced.
		return "Not set up — no sourceability claims configured for this style."
	case sourceability.StatusRed:
		// Two facts, two sentences: no stock, and stock in a carrier the part
		// may not travel in, call for different actions (make more, or resolve
		// the bin type). The payload stays missing, since every sourcing reader
		// refuses that carrier; the second sentence names the fix.
		// PIN: TestReasonFor_NamesTheFlaggedStockInASecondSentence
		return "Cannot change over — missing " + strings.Join(s.Missing, ", ") + "." +
			undeclaredCarrierSentence(s.UndeclaredCarriers)
	case sourceability.StatusYellow:
		payloads := make([]string, 0, len(s.AtRisk))
		for _, r := range s.AtRisk {
			payloads = append(payloads, r.PayloadCode)
		}
		return fmt.Sprintf("Can change over, but %s running low — refill first.", strings.Join(payloads, ", "))
	default:
		return "Can change over."
	}
}

// undeclaredCarrierSentence is the second half of a RED reason, and it is empty
// on every plant where nothing is flagged — which is the ordinary state and
// leaves the sentence byte-identical to what it was before this existed.
//
// It names the COUNT as well as the payload because "resolve bin type" is a
// different-sized job against one carrier and against thirty, and it names the
// action rather than a person: the fix is either moving the parts into a
// declared carrier or declaring this one on the payload, and which of those is
// right is not something Core knows.
func undeclaredCarrierSentence(flagged []sourceability.PayloadCount) string {
	if len(flagged) == 0 {
		return ""
	}
	parts := make([]string, 0, len(flagged))
	for _, f := range flagged {
		unit := "bins"
		if f.Bins == 1 {
			unit = "bin"
		}
		parts = append(parts, fmt.Sprintf("%d %s of %s", f.Bins, unit, f.PayloadCode))
	}
	return " " + strings.Join(parts, ", ") +
		" in undeclared carriers — not sourceable; resolve bin type."
}

// buildPayloadIndex derives payload → styles from the claim set: a claim
// contributes its primary payload plus every allowed alternative.
func buildPayloadIndex(claims map[plantclaims.ProcessKey][]plantclaims.ClaimRow) map[string][]plantclaims.ProcessKey {
	seen := make(map[string]map[plantclaims.ProcessKey]struct{})
	add := func(payload string, k plantclaims.ProcessKey) {
		if payload == "" {
			return
		}
		set, ok := seen[payload]
		if !ok {
			set = make(map[plantclaims.ProcessKey]struct{})
			seen[payload] = set
		}
		set[k] = struct{}{}
	}
	for k, cs := range claims {
		for _, c := range cs {
			add(c.PayloadCode, k)
			for _, a := range c.AllowedPayloadCodes {
				add(a, k)
			}
		}
	}
	out := make(map[string][]plantclaims.ProcessKey, len(seen))
	for payload, set := range seen {
		keys := make([]plantclaims.ProcessKey, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		out[payload] = keys
	}
	return out
}

// Snapshot returns the latest verdict for every known (process, style). The
// outbound feed and the Core page read this. Order is not stable.
func (m *SourceabilityMonitor) Snapshot() []sourceability.StyleState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]sourceability.StyleState, 0, len(m.state))
	for _, s := range m.state {
		out = append(out, s)
	}
	return out
}

// SourceabilityEvents returns recorded verdict changes since `since`, newest
// first — the persisted half of the diff this monitor computes. processID /
// payload "" mean "all".
//
// "SNF2 went unsourceable at 09:14 missing SYN-PART02B.06, recovered 09:41" is the
// sentence this answers, and the substrate for starvation minutes.
func (e *Engine) SourceabilityEvents(since time.Time, processID, payload string, limit int) ([]domain.SourceabilityEvent, error) {
	return e.db.ListSourceabilityEvents(since, processID, payload, limit)
}
