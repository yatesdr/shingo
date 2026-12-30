package engine

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// The stability window. Before the monitor decides on a confirmed CATID (the
// auto-cutover, or with no changeover open the wrong-part answer) the value
// must be stable: held across at least autoArmStableReads consecutive reads AND
// for autoArmStableWindow (Config.CatidStableWindow when set), on top of the
// plcEdgeDebounce confirm the prompt and the guard use. A flicker or a double
// flip restarts the count; a zero or an unreadable read resets it (resetArm).
// PIN: TestAutoCutover_BouncingTag_NeverFires, TestAutoCutover_ZeroAndUnreadable_NeverFire, TestAutoCutover_DoubleFlipWithinWindow_NeverFires
const (
	autoArmStableReads  = 3
	autoArmStableWindow = 60 * time.Second
	// cutoverRetryInterval is how often a refused auto-cutover is decided again
	// with no poke. A poke re-decides at once.
	cutoverRetryInterval = time.Minute
)

// autoCutoverIntent is the deferred auto-cutover decision collected under cm.mu
// during a tick and executed AFTER the lock releases: completeCutover does
// gate/DB/Core work that should not run under the tick lock.
type autoCutoverIntent struct {
	processID    int64
	processName  string
	changeoverID int64
	catid        string
	// mode is the process's auto-arm mode at the decision. Auto calls the
	// door; prompt and off log what auto would have done (fireAutoCutover).
	mode string
	// decidedAt is the tick the decision was taken on; a refusal is dated by it.
	decidedAt time.Time
	// force: the counted-part condition holds (forceHolds), so auto completes
	// past a red gate; prompt and off log it.
	force bool
}

// countedTick is the last counted tick the poll attributed off today (to the
// target, off-plan or held), for the force, the wrong-part item's offer of a
// changeover and the ambiguity prompt.
type countedTick struct {
	catid string
	kind  plc.TickKind
	at    time.Time
}

// catidFacts is what is read of a process's tracker: the counted-part force's
// condition (forceHolds) and the health strip's identity and part items.
type catidFacts struct {
	monitored   bool   // the monitor holds the process
	value       string // the confirmed value; "" until one is confirmed
	confirmedAt time.Time
	baseline    bool // the value was standing at the first read, not a change
	stable      bool // the declaration's stability (stableAt)
	tick        countedTick
	lastOK      time.Time // the last good read (the snapshot's)
	lastErr     string    // the last read's failure, "" after a good read
	wrong       wrongPart // the part standing wrong (catidState.wrong)
	from        countFrom // where the value's parts are counted from
}

// wrongPart is a part the PLC was confirmed on that the running style does
// not run, with its confirm's time, whether that confirm was a baseline, and
// where its parts are counted from.
type wrongPart struct {
	value    string
	since    time.Time
	baseline bool
	from     countFrom
}

// countFrom is where the wrong-part item's parts are counted from, as its
// detail words a baseline's: the confirm (since restart), or, for a part relit
// from the log at start (relitWrongPart), its run's first stroke or the log's
// first count.
type countFrom int

const (
	fromConfirm countFrom = iota
	fromRun
	fromLogStart
)

// standing is f with the standing wrong part in place of the confirmed value
// when the read names no part (a blind stretch, "0") or names the same part:
// the item keeps the part, its since and its offer until a read of another
// part replaces it (catidState.wrong). PIN:
// TestWrongPartItem_StandsUntilThePartReturnsOrTheConfirm
func (f catidFacts) standing() catidFacts {
	if w := f.wrong; isIdentity(w.value) && (!isIdentity(f.value) || f.value == w.value) {
		f.value, f.confirmedAt, f.baseline, f.from = w.value, w.since, w.baseline, w.from
	}
	return f
}

// forceHolds is the counted-part force's condition on a changeover started at
// startedAt (pure): the monitor confirmed a CHANGE to a part, after the
// changeover opened, that has been stable for the declaration's window, and a
// counted tick on it has been attributed to the target since. One tick is
// enough. A program already standing when the changeover opened never forces
// at minute zero: every leg just dispatched would become a straggler. started_at
// is stored to the second, so a change confirmed within the start's second
// does not count as after it (the gated declaration still applies).
// PIN: TestForceHolds_TheRule, TestForcedCutover_PLCAlreadyOnIncomingAtStartNeverForces
func forceHolds(f catidFacts, startedAt time.Time) bool {
	return f.stable && !f.baseline && isIdentity(f.value) &&
		!f.confirmedAt.Before(startedAt.Add(time.Second)) &&
		countedSince(f, plc.TickTarget)
}

// countedSince reports whether a tick of kind on the confirmed value has been
// counted since it was confirmed.
func countedSince(f catidFacts, kind plc.TickKind) bool {
	return f.tick.kind == kind && f.tick.catid == f.value && !f.tick.at.Before(f.confirmedAt)
}

// catidState tracks the value-change debounce for one process.
type catidState struct {
	plcName     string
	tagName     string
	processName string
	// lastConfirmed is the debounced part-identity value the guard reads.
	lastConfirmed string
	seenValue     bool // false until the first successful read, and again after an outage
	// lastOKAt is the last good read of the identity tag. identityFresh reads
	// it: a value whose last good read is older is not known (liveCATID), and
	// past that the tracker forgets it (applyCatidEdge).
	lastOKAt time.Time
	// pending / pendingSince hold a candidate new value while it settles for
	// plcEdgeDebounce before being confirmed. nil outside a change window.
	pending      *string
	pendingSince *time.Time
	// confirmedAt is when lastConfirmed was confirmed; confirmedBaseline marks
	// the first read after a start, whose value was already standing then.
	// lastErr is the last read's failure, "" after a good read. The health
	// strip reads all three (catidFacts).
	confirmedAt       time.Time
	confirmedBaseline bool
	lastErr           string
	// The stability tracker. armCandidate is the debounced value being
	// watched for stability; armCount is how many consecutive ticks it has held;
	// armFirstSeen is when it first appeared. A value change restarts it; an
	// unreadable read or a value that names no part resets it (resetArm).
	//
	// armDecided is set once a decision has been taken on the stable candidate.
	// It is taken again on a poke (poked: pokeCutover's news, such as a terminal
	// transition, a changeover start or a pin saved), and, when the door refused
	// it (armRefusedAt), at most once per cutoverRetryInterval. A predicate-false
	// decision has no clock: the pokes cover what could change it.
	armCandidate string
	armCount     int
	armFirstSeen time.Time
	// stableWindow is Config.CatidStableWindow, copied in where a tracker is
	// made (prime, reprime); zero is autoArmStableWindow.
	stableWindow time.Duration
	armDecided   bool
	armRefusedAt time.Time
	poked        bool
	// raisedFor is the confirm (its confirmedAt) decideWithNoChangeover last
	// answered (its log line or the ambiguity prompt): once per confirmed
	// value, not per poke.
	raisedFor time.Time
	// wrong is the wrong part standing: set by a confirmed read of a part the
	// running style does not run, or at start from the log (relitWrongPart),
	// kept through reads that fail or name no part, and cleared by a confirmed
	// read of a part it runs (onConfirmedCATID). The wrong-part item reads it
	// (catidFacts.standing).
	wrong wrongPart
}

// raiseOnce reports whether decideWithNoChangeover's answer on the confirmed
// value is yet to be raised, and marks it raised.
func (st *catidState) raiseOnce() bool {
	if st.raisedFor.Equal(st.confirmedAt) {
		return false
	}
	st.raisedFor = st.confirmedAt
	return true
}

// stableAt reports whether the confirmed value has held for the declaration's
// window at now: at least autoArmStableReads consecutive reads AND the window
// (autoArmStableWindow, unless Config.CatidStableWindow is set) since the
// tracker first saw it.
func (st *catidState) stableAt(now time.Time) bool {
	return st.seenValue && st.armCandidate != "" && st.armCandidate == st.lastConfirmed &&
		st.armCount >= autoArmStableReads && now.Sub(st.armFirstSeen) >= cmp.Or(st.stableWindow, autoArmStableWindow)
}

// facts reads the tracker at now; the tick and the last good read are the
// caller's (factsOf). Called with cm.mu held.
func (st *catidState) facts(now time.Time) catidFacts {
	f := catidFacts{monitored: true, confirmedAt: st.confirmedAt, baseline: st.confirmedBaseline,
		stable: st.stableAt(now), lastErr: st.lastErr, wrong: st.wrong}
	if st.seenValue {
		f.value = st.lastConfirmed
	}
	return f
}

// resetArm clears the stability tracker and its decision state. evaluateAutoArm
// calls it on an unreadable read or a value that names no part; a change of
// value restarts the tracker there instead.
func (st *catidState) resetArm() {
	st.armCandidate = ""
	st.armCount = 0
	st.armFirstSeen = time.Time{}
	st.armDecided = false
	st.armRefusedAt = time.Time{}
	st.poked = false
}

// redecide reports whether a stable candidate's decision is to be taken (again)
// at now.
func (st *catidState) redecide(now time.Time) bool {
	if !st.armDecided || st.poked {
		return true
	}
	return !st.armRefusedAt.IsZero() && now.Sub(st.armRefusedAt) >= cutoverRetryInterval
}

// postCutoverVerify is an open post-cutover verification watch for one process:
// within [now, deadline] after a cutover completed, the monitor checks whether
// the press's live part id is one of the new active style's parts, and flags
// changeoverID when it is not. The style's part-identity set is read once, when
// the watch opens: the check runs every 500 ms under cm.mu, which the request
// guard waits on (TestVerify_SetComputedOnceAtOpen).
type postCutoverVerify struct {
	changeoverID int64
	styleID      int64 // the new active style (the changeover's to-style)
	set          map[string]struct{}
	deadline     time.Time
}

// catidSnapshot is the monitor's published view of one process's part identity,
// read without cm.mu: the poll attributes a counted tick by it, and must never
// wait on the monitor. Immutable; a change publishes a new one.
// PIN: TestTickIdentity_NeverTakesTheMonitorLock
type catidSnapshot struct {
	tag         string              // the identity tag the monitor reads for the process
	value       string              // the confirmed CATID; "" until one is confirmed
	confirmedAt time.Time           // when value was confirmed
	baseline    bool                // value was standing at the first read after a start, not a change
	lastOK      time.Time           // the last good read of the identity tag
	observed    map[string]struct{} // every value the process has emitted (plc_catid_observations)
	landing     catidLanding        // the process's latest landing; zero when none is known
}

// catidLanding is a process's latest landing — a changeover completed, or a
// switch — as the snapshot carries it: the style it left, when, on the
// process clock a confirm is dated by, and the part the PLC stood on then,
// "" once it has been confirmed on another (publishRead) or when none was
// known. A start reads it back from the rows (landingReadBack).
type catidLanding struct {
	fromStyleID int64
	at          time.Time
	part        string
}

// runningOut is the style whose part the PLC is still running out: the latest
// landing's from-style while the confirmed value is the part that stood at the
// landing, with no other confirmed since; 0 otherwise. When that part was
// confirmed does not matter, so a tracker that starts over (a start, a part tag
// unread past tickIdentityFresh, a counter edit) keeps the run-out.
// PIN: TestTick_ARunOutOutlastsARestart, TestTick_ARunOutOutlastsATrackerStartedOver
func (s *catidSnapshot) runningOut() int64 {
	if s.landing.part == "" || s.value != s.landing.part {
		return 0
	}
	return s.landing.fromStyleID
}

// landingReadBack is the landing of co, a process's last completed changeover,
// as a start finds it. seen is every part the PLC was confirmed on there, newest
// first. The newest one stood at the landing unless another was confirmed
// after it, or the post-cutover check recorded another (end_catid): the PLC had
// left that one by then, and a part back since is nobody's run-out.
// PIN: TestTick_ARunOutOutlastsARestart, TestTick_ARestartMakesNoRunOut
func landingReadBack(co processes.Changeover, seen []store.PLCCATIDObservation) catidLanding {
	l := catidLanding{at: *co.CompletedAt}
	if co.FromStyleID != nil {
		l.fromStyleID = *co.FromStyleID
	}
	leftSince := len(seen) > 1 && seen[1].LastSeen > co.CompletedAt.UTC().Format(time.DateTime)
	if len(seen) > 0 && !leftSince && (co.EndCATID == "" || co.EndCATID == seen[0].CATID) {
		l.part = seen[0].CATID
	}
	return l
}

// catidMonitor tracks each monitored process's part identity (CATID): the tag
// identityTagOf names, read every plcPollInterval and confirmed after
// plcEdgeDebounce. guardCatidMismatch reads the confirmed value (liveCATID) to
// refuse a request while the wrong part is on the press; a confirm raises
// EventCATIDMismatch when the part is none of the active style's set, and in
// prompt mode the change prompt (onConfirmedCATID); a stable value decides the
// auto-cutover (evaluateAutoArm). A process with no identity tag is not
// monitored, and an unreadable tag fails open: no guard, no alert.
type catidMonitor struct {
	eng    *Engine
	states map[int64]*catidState // processID → state
	// verify holds the open post-cutover verification watch per process (nil until
	// the first cutover opens one). Guarded by mu, like states.
	verify map[int64]*postCutoverVerify
	mu     lockcheck.Mutex[lockorder.CATIDMonitor]
	// snapshots holds each monitored process's *catidSnapshot (processID →
	// snapshot). Written under mu, on each good read and each confirm edge, and
	// swapped by reprime; read with no lock at all.
	snapshots sync.Map
	// countedTicks holds each process's last counted tick placed off today
	// (processID → countedTick), written by the poll with no lock
	// (noteCountedTick) and read by the decisions.
	countedTicks sync.Map
	// slots is the slot watch's last pass (processID → *slotFacts), swapped
	// whole by the watch's own goroutine and read with no lock
	// (catid_slot_watch.go). The tick does not read it.
	slots atomic.Pointer[map[int64]*slotFacts]
	// completeCutover is the seam for the auto-cutover fire, defaulting to
	// eng.completeCutoverLocked (wired in startCatidMonitor); tests inject a
	// spy. Invoked OUTSIDE cm.mu (gate/DB/Core work must not run under the tick
	// lock) and under cutoverMu, which the fire takes to re-read its decision.
	completeCutover func(processID, changeoverID int64, by string, mode CutoverMode) ([]domain.Blocker, error)
}

// startCatidMonitor primes per-process state from the database (prime: every
// process with an identity tag), stores the monitor on the engine so the guard
// can query it, opens again each post-cutover check the last stop cut short,
// and spawns the polling goroutine and the slot watch's. Safe to call with no
// eligible processes: the goroutine polls an empty map.
func (e *Engine) startCatidMonitor() {
	if e.plcMgr == nil {
		return
	}
	cm := &catidMonitor{eng: e, states: map[int64]*catidState{}}
	cm.completeCutover = e.completeCutoverLocked
	landed := cm.prime()
	e.catidMon = cm
	e.reopenPostCutoverVerify(landed)
	e.tickMonitor.Store(cm)
	e.loops.spawn(cm.run)
	e.loops.spawn(cm.runSlotWatch)
}

// prime enumerates the processes with an identity tag (identityTagOf), enables
// WarLink publishing on each, and stores each one's state, with the wrong part
// the log finds standing (relitWrongPart), and first snapshot, with every value
// the process has emitted and its last landing (landingReadBack). It returns
// each process's last completed changeover, read in one statement. Called
// once, from startCatidMonitor before the goroutine starts: it writes
// cm.states with no lock. A process with a counter but no derivable tag is
// skipped and logged; reprime brings an edited process in later. With WarLink
// off (warlink.enabled: false) it asks for no publish; the processes are
// monitored all the same and their reads fail open.
// PIN: TestPrime_WarLinkOffMakesNoCall
func (cm *catidMonitor) prime() map[int64]processes.Changeover {
	procs, err := cm.eng.db.ListProcesses()
	if err != nil {
		log.Printf("plc-catid: list processes: %v", err)
		return nil
	}
	publish := cm.eng.cfg.WarLinkSettings().Enabled
	seen := cm.seenByProcess()
	landed, err := processes.LastCompletedChangeovers(cm.eng.db.DB)
	if err != nil {
		log.Printf("plc-catid: %v — a part running out after a cutover reads as the wrong part", err)
	}
	for i := range procs {
		p := &procs[i]
		tag := identityTagOf(p)
		if tag == "" {
			if p.CounterPLCName != "" && p.CounterTagName != "" && !p.IdentityNone {
				log.Printf("plc-catid: process %d (%s) counter tag %q has no parent struct — skipping (plant does not match MES_*.<leaf> convention)", p.ID, p.Name, p.CounterTagName)
			}
			continue
		}
		// A failed publish toggle is logged and the process is monitored anyway:
		// the tag may already be published, and the read path fails open. The
		// managed bit is left as found: at boot the manager's cache cannot say
		// whether WarLink already publishes the tag, so only a save
		// (republishIdentity, after IsTagPublished) marks it the Edge's.
		if publish {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := cm.eng.plcMgr.EnableTagPublishing(ctx, p.CounterPLCName, tag); err != nil {
				log.Printf("plc-catid: enable publish for %s.%s: %v (monitoring anyway)", p.CounterPLCName, tag, err)
			}
			cancel()
		}
		log.Printf("plc-catid: monitoring process %d (%s) on %s.%s", p.ID, p.Name, p.CounterPLCName, tag)
		cm.states[p.ID] = &catidState{plcName: p.CounterPLCName, tagName: tag, processName: p.Name,
			stableWindow: cm.eng.catidStableWindow, wrong: cm.relitWrongPart(p.ID)}
		snap := &catidSnapshot{tag: tag, observed: map[string]struct{}{}}
		for _, o := range seen[p.ID] {
			snap.observed[o.CATID] = struct{}{}
		}
		if co, ok := landed[p.ID]; ok {
			snap.landing = landingReadBack(co, seen[p.ID])
		}
		cm.snapshots.Store(p.ID, snap)
	}
	return landed
}

// relitWrongPart is the wrong part a start finds standing: the part of the
// process's newest counted reads that drew the wrong part, from the log
// (store.DB.LatestWrongPartRun), counted from the first of them; a change, not
// a baseline, when the counted read before them was of another part. None
// when the newest counted read drew no wrong part or the log cannot be read.
// PIN: TestWrongPartItem_RelightsAfterARestart
func (cm *catidMonitor) relitWrongPart(processID int64) wrongPart {
	run, err := cm.eng.db.LatestWrongPartRun(processID)
	if err != nil {
		log.Printf("plc-catid: process %d's wrong part from the log: %v", processID, err)
		return wrongPart{}
	}
	if !isIdentity(run.CATID) {
		return wrongPart{}
	}
	from := fromRun
	if run.FromLogStart {
		from = fromLogStart
	}
	changed := !run.FromLogStart && isIdentity(run.Before) && run.Before != run.CATID
	return wrongPart{value: run.CATID, since: run.Since, baseline: !changed, from: from}
}

// seenByProcess reads every value each process has emitted, most recently
// confirmed first, from the observation record, in one query.
func (cm *catidMonitor) seenByProcess() map[int64][]store.PLCCATIDObservation {
	out := map[int64][]store.PLCCATIDObservation{}
	rows, err := cm.eng.db.ListPLCCATIDObservations()
	if err != nil {
		log.Printf("plc-catid: read observations: %v", err)
		return out
	}
	for _, r := range rows {
		out[r.ProcessID] = append(out[r.ProcessID], r)
	}
	return out
}

// reprime brings the monitor in line with a process's row after a counter or
// identity edit changed its identity tag: a fresh tracker on the new tag, or no
// state at all when the process has none; the open verify watch is dropped and
// the snapshot swapped (the observed values and the landing stay — they are the
// process's).
// Called after the WarLink PATCH, outside every other lock; it re-reads the row
// under cm.mu so an edit and a tick cannot interleave on the maps the tick
// iterates (TestReprime_ConcurrentWithTick).
func (cm *catidMonitor) reprime(processID int64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	delete(cm.verify, processID)
	p, err := cm.eng.db.GetProcess(processID)
	tag := ""
	if err == nil {
		tag = identityTagOf(p)
	}
	if tag == "" {
		delete(cm.states, processID)
		cm.snapshots.Delete(processID)
		return
	}
	cm.states[processID] = &catidState{plcName: p.CounterPLCName, tagName: tag, processName: p.Name,
		stableWindow: cm.eng.catidStableWindow}
	next := &catidSnapshot{tag: tag}
	if old, ok := cm.snapshot(processID); ok {
		next.observed, next.landing = old.observed, old.landing
	}
	cm.snapshots.Store(processID, next)
	log.Printf("plc-catid: monitoring process %d (%s) on %s.%s", p.ID, p.Name, p.CounterPLCName, tag)
}

// forget drops a deleted process from the monitor.
func (cm *catidMonitor) forget(processID int64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	delete(cm.states, processID)
	delete(cm.verify, processID)
	cm.snapshots.Delete(processID)
}

// snapshot returns the process's published identity snapshot. No lock.
func (cm *catidMonitor) snapshot(processID int64) (*catidSnapshot, bool) {
	v, ok := cm.snapshots.Load(processID)
	if !ok {
		return nil, false
	}
	return v.(*catidSnapshot), true
}

// publishRead refreshes the process's snapshot after a good read at now: the
// confirmed value, its confirm time and the read's time, and, on a confirm
// edge, the value added to the observed set (copied: a published set is read
// with no lock, so it is not written in place). The latest landing carries
// over; a confirm of another part than stood at it ends its run-out for good.
// Called with cm.mu held.
func (cm *catidMonitor) publishRead(processID int64, st *catidState, now time.Time, confirmed bool) {
	next := &catidSnapshot{tag: st.tagName, lastOK: now}
	if old, ok := cm.snapshot(processID); ok {
		next.observed, next.landing = old.observed, old.landing
	}
	if st.seenValue {
		next.value, next.confirmedAt, next.baseline = st.lastConfirmed, st.confirmedAt, st.confirmedBaseline
	}
	if confirmed && next.value != next.landing.part {
		next.landing.part = ""
	}
	if confirmed && isIdentity(next.value) && !catidSetHas(next.observed, next.value) {
		grown := make(map[string]struct{}, len(next.observed)+1)
		for v := range next.observed {
			grown[v] = struct{}{}
		}
		grown[next.value] = struct{}{}
		next.observed = grown
	}
	cm.snapshots.Store(processID, next)
}

// noteLanding publishes the process's latest landing on its snapshot, with the
// part the PLC stands on, confirmed and possibly unread since. Under cm.mu, so
// a read's publish (which carries the landing over) cannot drop it.
func (cm *catidMonitor) noteLanding(processID, fromStyleID int64, at time.Time) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	old, ok := cm.snapshot(processID)
	if !ok {
		return
	}
	next := *old
	next.landing = catidLanding{fromStyleID: fromStyleID, at: at, part: old.value}
	cm.snapshots.Store(processID, &next)
}

// landedAt is when the process last landed, zero if never known. No lock.
func (cm *catidMonitor) landedAt(processID int64) time.Time {
	if s, ok := cm.snapshot(processID); ok {
		return s.landing.at
	}
	return time.Time{}
}

// run is the monitor's goroutine: a read every plcPollInterval on the process
// clock, each stamped with it, so every time the monitor writes (a read, a
// confirm, the declaration's window, a refusal, the verify deadline) is on
// the clock the engine stamps its rows and changeovers with.
func (cm *catidMonitor) run() {
	ticker := clock.Default().NewTicker(plcPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-cm.eng.stopChan:
			return
		case <-ticker.C():
			cm.tick(clock.Now())
		case pid := <-cm.eng.cutoverPokes:
			cm.notePoke(pid)
		}
	}
}

// notePoke marks the process's decision to be taken again on the next tick.
func (cm *catidMonitor) notePoke(processID int64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if st, ok := cm.states[processID]; ok {
		st.poked = true
	}
}

func (cm *catidMonitor) tick(now time.Time) {
	var pending []autoCutoverIntent
	cm.mu.Lock()
	for processID, st := range cm.states {
		if intent := cm.evaluateProcess(processID, st, now); intent != nil {
			pending = append(pending, *intent)
		}
	}
	cm.mu.Unlock()
	// Fire AFTER releasing cm.mu. A fire calls the door (completeCutover) under
	// cutoverMu with the gate, the flip and their DB writes; running that under
	// the tick lock would block the guard's
	// liveCATID reads, and cutoverMu is outer to cm.mu (lockorder rank 8). The
	// intent was fully decided under the lock.
	for _, in := range pending {
		cm.fireAutoCutover(in)
	}
}

// evaluateProcess reads the process's CATID from the WarLink cache, runs the
// value-change debounce (onConfirmedCATID on a confirm edge), publishes a good
// read, runs the open verify watch, then runs the stability tracker on every
// tick (its window is measured across ticks). It returns an intent when the
// process's decision this tick is a cutover; the caller fires it after the
// lock releases. Called with cm.mu held.
func (cm *catidMonitor) evaluateProcess(processID int64, st *catidState, now time.Time) *autoCutoverIntent {
	raw, err := cm.eng.plcMgr.ReadTag(st.plcName, st.tagName)
	var cur string
	ok := err == nil
	st.lastErr = ""
	if !ok {
		st.lastErr = err.Error()
	} else {
		cur, ok = catidToString(raw)
		if !ok {
			st.lastErr = fmt.Sprintf("unexpected value type %T", raw)
			log.Printf("plc-catid: unexpected value type %T for %s.%s — skipping", raw, st.plcName, st.tagName)
		}
	}
	confirmed, isChange := applyCatidEdge(st, cur, ok, now)
	if confirmed {
		st.confirmedAt, st.confirmedBaseline = now, !isChange
		cm.onConfirmedCATID(processID, st, isChange)
	}
	if ok {
		cm.publishRead(processID, st, now, confirmed)
	}
	cm.checkPostCutoverVerify(processID, st, now)
	return cm.evaluateAutoArm(processID, st, ok, now)
}

// openPostCutoverVerify starts a post-cutover verification watch for a process:
// within [now, deadline], the monitor checks whether the press's live part id
// is one of set (the new active style's parts, read by the caller) and flags
// changeoverID if it is not. A process the monitor does not hold gets none.
// Called from the completion path (outside the tick); locks mu.
func (cm *catidMonitor) openPostCutoverVerify(processID, changeoverID, styleID int64, set map[string]struct{}, deadline time.Time) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if _, ok := cm.states[processID]; !ok {
		return
	}
	if cm.verify == nil {
		cm.verify = map[int64]*postCutoverVerify{}
	}
	cm.verify[processID] = &postCutoverVerify{
		changeoverID: changeoverID,
		styleID:      styleID,
		set:          set,
		deadline:     deadline,
	}
}

// checkPostCutoverVerify runs the open verification watch each tick. As soon as
// the live part id matches the new style it clears the watch (verified). Once the
// window elapses with a live value that still disagrees, it flags the changeover
// for operator confirmation and emits EventChangeoverVerifyMismatch. Called with
// cm.mu held; one decision per cutover, then the watch closes.
func (cm *catidMonitor) checkPostCutoverVerify(processID int64, st *catidState, now time.Time) {
	pv, ok := cm.verify[processID]
	if !ok {
		return
	}
	// The new style's part-identity set, read when the watch opened (a side of
	// a two-part style is a valid post-cutover reading).
	set := pv.set
	// Success short-circuit: the moment the live part is one of the new style's
	// parts, the cutover is verified — clear any flag and close the watch.
	if st.seenValue && catidSetHas(set, st.lastConfirmed) {
		if err := cm.eng.db.SetChangeoverVerifyMismatch(pv.changeoverID, ""); err != nil {
			log.Printf("plc-catid: clear post-cutover flag on changeover %d: %v", pv.changeoverID, err)
		}
		cm.recordEndCATID(pv, st)
		delete(cm.verify, processID)
		return
	}
	if now.Before(pv.deadline) {
		return // still inside the window — give the press time to settle
	}
	// Window elapsed: record what the PLC is on (the pin suggestion's evidence),
	// and if the style has parts to check against and the value names a part
	// none of them is, flag the changeover; otherwise close silently.
	cm.recordEndCATID(pv, st)
	if st.seenValue && isIdentity(st.lastConfirmed) && len(set) > 0 && !catidSetHas(set, st.lastConfirmed) {
		if err := cm.eng.db.SetChangeoverVerifyMismatch(pv.changeoverID, st.lastConfirmed); err != nil {
			log.Printf("plc-catid: flag post-cutover mismatch on changeover %d: %v", pv.changeoverID, err)
		} else {
			log.Printf("CATID post-cutover mismatch: process %s (process %d) reports %q after cutover to style %d (parts {%s}) — flagged for operator confirmation",
				st.processName, processID, st.lastConfirmed, pv.styleID, formatCATIDSet(set))
			cm.eng.Events.Emit(Event{Type: EventChangeoverVerifyMismatch, Payload: CATIDVerifyMismatchEvent{
				ProcessID:     processID,
				ProcessName:   st.processName,
				ChangeoverID:  pv.changeoverID,
				StyleID:       pv.styleID,
				ExpectedCATID: formatCATIDSet(set),
				LiveCATID:     st.lastConfirmed,
			}})
		}
	}
	delete(cm.verify, processID)
}

// recordEndCATID writes the PLC's confirmed part on the watched changeover as
// the watch closes, when it names one. Called with cm.mu held.
func (cm *catidMonitor) recordEndCATID(pv *postCutoverVerify, st *catidState) {
	if !st.seenValue || !isIdentity(st.lastConfirmed) {
		return
	}
	if err := cm.eng.db.SetChangeoverEndCATID(pv.changeoverID, st.lastConfirmed); err != nil {
		log.Printf("plc-catid: record end CATID on changeover %d: %v", pv.changeoverID, err)
	}
}

// applyCatidEdge runs the value-change debounce on one read and returns
// (confirmed, isChange): confirmed when st.lastConfirmed was just set, isChange
// when that replaced a different confirmed value (false for the first read's
// baseline). A new value confirms once it has held for plcEdgeDebounce. cur is
// read only when ok; ok false is an unreadable value (a PLC disconnect, a
// missing tag, an unexpected type), which cancels a pending change. A blip no
// longer than tickIdentityFresh keeps the confirmed value; blind for longer, the
// tracker forgets it, and the first good read after is a fresh baseline, not a
// change that out-waits the debounce. It mutates st only; no I/O.
// PIN: TestApplyCatidEdge_Debounce, TestApplyCatidEdge_OutageForgetsAndRebaselines
func applyCatidEdge(st *catidState, cur string, ok bool, now time.Time) (confirmed, isChange bool) {
	if !ok {
		st.pending = nil
		st.pendingSince = nil
		if st.seenValue && !identityFresh(st.lastOKAt, now) {
			st.seenValue = false
			st.lastConfirmed = ""
		}
		return false, false
	}
	st.lastOKAt = now
	if !st.seenValue {
		st.lastConfirmed = cur
		st.seenValue = true
		st.pending = nil
		st.pendingSince = nil
		return true, false // baseline, not a change
	}
	if cur == st.lastConfirmed {
		// No divergence (or the candidate rebounded to the confirmed value).
		st.pending = nil
		st.pendingSince = nil
		return false, false
	}
	// cur differs from the confirmed value → candidate change.
	if st.pending == nil || *st.pending != cur {
		c := cur
		t := now
		st.pending = &c
		st.pendingSince = &t
		return false, false
	}
	// Same candidate still present — confirm once it has settled.
	if now.Sub(*st.pendingSince) >= plcEdgeDebounce {
		st.lastConfirmed = cur
		st.pending = nil
		st.pendingSince = nil
		return true, true
	}
	return false, false
}

// onConfirmedCATID handles a confirmed value for a process. It records the
// observation; for a value that names a part it clears a post-cutover flag the
// part now answers, raises EventCATIDMismatch when the part is none of the
// active style's set (whatever the auto-arm mode; an empty set is inert), and
// on a change in prompt mode raises the change prompt. Auto decides after the
// stability window (evaluateAutoArm); off is silent. Called with cm.mu held;
// keep DB and event work light.
// PIN: TestOnConfirmedCATID_RaisesMismatchAlert, TestCATIDChangePrompt_PromptsOnChange
func (cm *catidMonitor) onConfirmedCATID(processID int64, st *catidState, isChange bool) {
	// Record what the press said, matching or not: the one record of what a PLC
	// sends (process_changeovers.verify_live_catid keeps only disagreements).
	// Attribution reads it to prove the running style's set (proven), which
	// gates off-plan attribution and so the wrong-part answer; the health strip
	// reads it too.
	if err := cm.eng.db.RecordPLCCATIDObservation(processID, st.plcName, st.lastConfirmed); err != nil {
		log.Printf("plc-catid: record observation for process %d: %v", processID, err)
	}

	// A value that names no part (no program, an unused slot) is neither a
	// wrong part nor a change of part.
	if !isIdentity(st.lastConfirmed) {
		return
	}
	styleID, styleName, set, ok := cm.eng.activeStyleCATIDSet(processID)
	// The press caught up: the part is one of the running style's, so a standing
	// post-cutover flag on a changeover to it is answered (the watch that raised
	// it closed when it flagged). A baseline read after a restart answers it too.
	if ok && len(set) > 0 && catidSetHas(set, st.lastConfirmed) {
		cm.eng.clearAnsweredPostCutoverFlag(processID, styleID, st.lastConfirmed)
		st.wrong = wrongPart{}
	}
	if ok && len(set) > 0 && !catidSetHas(set, st.lastConfirmed) && st.wrong.value != st.lastConfirmed {
		st.wrong = wrongPart{value: st.lastConfirmed, since: st.confirmedAt, baseline: st.confirmedBaseline}
	}
	// Alert when the active style has configured or derived CATIDs and the live
	// part is NONE of them (not just != a single value: a two-position style runs
	// two parts, and either side is fine). An empty set is inert.
	if ok && len(set) > 0 && !catidSetHas(set, st.lastConfirmed) {
		toStyle := ""
		co, waiting := cm.eng.plannedChangeoverTo(processID, st.lastConfirmed, nil)
		if co != nil {
			toStyle = co.ToStyleName
		}
		log.Printf("CATID mismatch: process %s (process %d) live CATID %q not among active style %q parts {%s} — outgoing-style relief is blocked",
			st.processName, processID, st.lastConfirmed, styleName, formatCATIDSet(set))
		cm.eng.Events.Emit(Event{Type: EventCATIDMismatch, Payload: CATIDMismatchEvent{
			ProcessID:         processID,
			ProcessName:       st.processName,
			PLCName:           st.plcName,
			StyleID:           styleID,
			StyleName:         styleName,
			LiveCATID:         st.lastConfirmed,
			ExpectedCATID:     formatCATIDSet(set),
			ChangeoverToStyle: toStyle,
			WaitingOn:         waiting,
		}})
	}
	// On an actual CHANGE of the physical part (not the first-read baseline),
	// prompt now only in prompt mode. Auto decides after the stability window
	// (evaluateAutoArm): the cutover, or — a part several styles run — this
	// same prompt (decideWithNoChangeover). Off is silent.
	if isChange && cm.eng.processChangeoverAutoArm(processID) == domain.ChangeoverAutoArmPrompt {
		cm.raiseCATIDChangePrompt(processID, st)
	}
}

// raiseCATIDChangePrompt emits the change prompt (emitCATIDPrompt) for the
// confirmed value, with every style whose set holds it (stylesForCATID) as a
// candidate. It starts no changeover: the operator confirms through the Start
// Changeover flow. It is raised only while no changeover is open, and not when
// the new part is already one of the active style's: a change that resolves a
// mismatch does not ask to change to the style already running. Called with
// cm.mu held.
// PIN: TestPrompt_OnlyWhenNoChangeoverOpen, TestCATIDChangePrompt_PromptsOnChange
func (cm *catidMonitor) raiseCATIDChangePrompt(processID int64, st *catidState) {
	// The prompt offers to START a changeover: with one already open the start
	// path would refuse it, and the cutover is the monitor's or the operator's.
	if co, err := cm.eng.db.GetActiveProcessChangeover(processID); err == nil && co != nil {
		return
	}
	newCATID := st.lastConfirmed
	// Suppress when the new part already belongs to the active style's set (a
	// completed cutover, not a pending one — the line is already correct).
	if _, _, activeSet, ok := cm.eng.activeStyleCATIDSet(processID); ok && catidSetHas(activeSet, newCATID) {
		return
	}
	cm.emitCATIDPrompt(processID, st, newCATID, cm.eng.stylesForCATID(processID, newCATID))
}

// emitCATIDPrompt raises EventCATIDChangePrompt for a part change, carrying every
// candidate style the new part maps to: exactly one pre-fills the target; more
// than one leaves the operator to pick (naming them); none prompts without a
// target. Shared by the prompt-mode confirm edge and auto's ambiguity
// fallback (decideWithNoChangeover, a counted part several styles run). Called with
// cm.mu held.
func (cm *catidMonitor) emitCATIDPrompt(processID int64, st *catidState, newCATID string, matches []styleCATIDMatch) {
	cands := make([]CATIDCandidate, len(matches))
	for i, m := range matches {
		cands[i] = CATIDCandidate{StyleID: m.ID, StyleName: m.Name}
	}
	hasTarget := len(matches) == 1
	var targetID int64
	var targetName string
	if hasTarget {
		targetID, targetName = matches[0].ID, matches[0].Name
	}
	log.Printf("CATID change: process %s (process %d) part is now CATID %q — %d candidate style(s): %s",
		st.processName, processID, newCATID, len(matches), strings.Join(matchNames(matches), ", "))
	cm.eng.Events.Emit(Event{Type: EventCATIDChangePrompt, Payload: CATIDChangePromptEvent{
		ProcessID:       processID,
		ProcessName:     st.processName,
		PLCName:         st.plcName,
		NewCATID:        newCATID,
		HasTarget:       hasTarget,
		TargetStyleID:   targetID,
		TargetStyleName: targetName,
		Candidates:      cands,
	}})
}

// evaluateAutoArm runs the stability tracker on the debounced value, once per
// tick, and takes the decision (decideAutoArm) when the value is stable
// (stableAt) and due (redecide). It returns an intent only when that decision
// is a cutover. A change of value restarts the count; an unreadable read or a
// value that names no part resets the tracker. Called with cm.mu held; the
// intent is fired after the lock releases.
func (cm *catidMonitor) evaluateAutoArm(processID int64, st *catidState, ok bool, now time.Time) *autoCutoverIntent {
	// Unreadable, never-seen, or a value that names no part: reset and stay
	// silent, so a blip cannot add up to a decision.
	if !ok || !st.seenValue || !isIdentity(st.lastConfirmed) {
		st.resetArm()
		return nil
	}
	v := st.lastConfirmed
	// ANY change of the debounced value restarts the count and the window — this is
	// what makes a flicker (reconfirmed new value) or a double-flip A→B→A (landing
	// on a value other than the one being counted) unable to arm mid-window.
	if st.armCandidate != v {
		st.armCandidate = v
		st.armCount = 1
		st.armFirstSeen = now
		st.armDecided, st.armRefusedAt, st.poked = false, time.Time{}, false
		return nil
	}
	st.armCount++
	// Both the reads and the window since first seen (stableAt).
	if !st.stableAt(now) {
		return nil
	}
	if !st.redecide(now) {
		return nil
	}
	st.armDecided, st.poked, st.armRefusedAt = true, false, time.Time{}
	intent := cm.decideAutoArm(processID, st, v, now)
	if intent != nil {
		intent.decidedAt = now
	}
	return intent
}

// decideAutoArm makes the decision once a value is stable. With a changeover
// open it is the cutover: cutoverPredicate over the active style's and the
// target's sets (cutoverCATIDSets), forced when forceHolds. The live part need
// not be the target's when the outgoing style has parts: a press set up for a
// third style has left the outgoing part, an open changeover would block the
// corrective one, and the post-cutover verify flags the disagreement. The
// intent carries the mode: only auto calls the door; prompt and off log what
// auto would have done. With none open it is decideWithNoChangeover, which
// moves nothing: the monitor never starts a changeover. Called with cm.mu
// held; light DB reads only.
// PIN: TestAutoSwitch_NeverSwitchesWithoutAChangeover, TestAutoCutover_NoChangeoverInProgress_NeverFires, TestDecisionLine_LogsInEveryMode, TestAutoCutover_PromptMode_NeverFires, TestAutoCutover_OffMode_Silent
func (cm *catidMonitor) decideAutoArm(processID int64, st *catidState, v string, now time.Time) *autoCutoverIntent {
	proc, err := cm.eng.db.GetProcess(processID)
	if err != nil || proc == nil {
		log.Printf("plc-catid: cannot read process %d (%v) — not cutting over", processID, err)
		return nil
	}
	changeover, err := cm.eng.db.GetActiveProcessChangeover(processID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		// A real read failure, not the everyday "no active changeover". Say so and
		// stay put: an unknown changeover state is not a licence to cut over.
		log.Printf("plc-catid: cannot read active changeover for process %d: %v — not cutting over", processID, err)
		return nil
	}
	if err != nil || changeover == nil {
		cm.decideWithNoChangeover(proc, st, v, now)
		return nil
	}
	out, in := cm.eng.cutoverCATIDSets(proc, changeover.ToStyleID, v)
	if !cutoverPredicate(v, out, in) {
		return nil
	}
	f := st.facts(now)
	f.tick = cm.lastCountedTick(processID)
	return &autoCutoverIntent{
		processID:    processID,
		processName:  st.processName,
		changeoverID: changeover.ID,
		catid:        v,
		mode:         domain.NormalizeChangeoverAutoArm(proc.ChangeoverAutoArm),
		force:        forceHolds(f, changeover.StartedAt),
	}
}

// decideWithNoChangeover is the decision with no changeover open, on a stable
// part v the process counted a stroke of since it was confirmed. It switches
// nothing and starts no changeover: Shingo moves no cart because the PLC
// changed parts.
//
//   - v off-plan (v in exactly one other live style S, pinned or assumed by
//     withAssumed): the health strip's wrong-part item offers the changeover
//     to S (changeoverOffer) and a person starts it, or does not; untapped,
//     the strokes stay held at the positions whose part differs. Logged once.
//   - v held because several styles run it: the change prompt, with them as
//     its candidates, in auto (prompt mode raised it at the change).
//
// v must be a change confirmed after the latest landing: a part standing from
// before it is the landing's run-out, not the cell running another style. Each
// answer is raised once per confirmed value (raiseOnce), however often a poke
// decides it again. Called with cm.mu held.
// PIN: TestAutoSwitch_NeverSwitchesWithoutAChangeover, TestAutoSwitch_AmbiguousPrompts, TestWrongPartItem_OffersTheChangeover
func (cm *catidMonitor) decideWithNoChangeover(proc *processes.Process, st *catidState, v string, now time.Time) {
	f := st.facts(now)
	if f.baseline || !f.confirmedAt.After(cm.landedAt(proc.ID)) {
		return
	}
	f.tick = cm.lastCountedTick(proc.ID)
	switch {
	case countedSince(f, plc.TickOffPlan):
		if proc.ActiveStyleID == nil {
			return
		}
		if to := switchTarget(withAssumed(cm.eng.processStyleCATIDSets(proc.ID), v), *proc.ActiveStyleID, v); to != nil &&
			(to.Pinned || to.Assumed) && st.raiseOnce() {
			cm.eng.logFn("plc-catid: process %s: CATID %s counted, which only %s runs, with no changeover open — nothing moves; "+
				"the health strip offers the changeover to %s", st.processName, v, to.Name, to.Name)
		}
	case countedSince(f, plc.TickHeld):
		if domain.NormalizeChangeoverAutoArm(proc.ChangeoverAutoArm) == domain.ChangeoverAutoArmAuto &&
			len(cm.eng.stylesForCATID(proc.ID, v)) > 1 && st.raiseOnce() {
			cm.raiseCATIDChangePrompt(proc.ID, st)
		}
	}
}

// switchTarget is the one live style other than the active one whose set holds
// v; nil when none or several do: the style the wrong-part item offers.
func switchTarget(sets []styleCATIDEntry, activeStyleID int64, v string) *styleCATIDEntry {
	var to *styleCATIDEntry
	for i := range sets {
		if sets[i].ID != activeStyleID && catidSetHas(sets[i].Set, v) {
			if to != nil {
				return nil
			}
			to = &sets[i]
		}
	}
	return to
}

// lastCountedTick returns the process's last counted tick placed off today,
// zero if none. No lock.
func (cm *catidMonitor) lastCountedTick(processID int64) countedTick {
	if v, ok := cm.countedTicks.Load(processID); ok {
		return v.(countedTick)
	}
	return countedTick{}
}

// factsOf reads a process's facts at now for a caller outside the tick (the
// strip); the zero value, not monitored, when the monitor does not hold it.
// Takes cm.mu briefly: its caller is the strip's read (CatidHealth), not the
// poll.
func (cm *catidMonitor) factsOf(processID int64, now time.Time) catidFacts {
	cm.mu.Lock()
	var f catidFacts
	if st, ok := cm.states[processID]; ok {
		f = st.facts(now)
	}
	cm.mu.Unlock()
	f.tick = cm.lastCountedTick(processID)
	if snap, ok := cm.snapshot(processID); ok {
		f.lastOK = snap.lastOK
	}
	return f
}

// cutoverPredicate is the auto-cutover's decision on a stable CATID v: v names
// a part, the outgoing style does not run it, and either the outgoing style
// has parts to have left or v is one the incoming style runs. A CATID both
// styles run does not fire, and with both sets empty a value says nothing.
// PIN: TestPredicate_SharedCATIDNeverFires, TestPredicate_BothSetsEmptyIsInert
func cutoverPredicate(v string, out, in map[string]struct{}) bool {
	return isIdentity(v) && !catidSetHas(out, v) && (len(out) > 0 || catidSetHas(in, v))
}

// isIdentity reports whether a confirmed CATID names a part. "" (nothing read),
// "0" (no program) and negative values (an unused slot reads -1) do not.
func isIdentity(v string) bool {
	if v == "" {
		return false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n <= 0 {
		return false
	}
	return true
}

// fireAutoCutover acts on a decided intent OUTSIDE cm.mu. In auto mode it calls
// the door — forced when the counted-part condition holds, gated otherwise —
// and, on success, raises the station notification; in prompt and off it reads
// the gate (read-only) and logs what auto would have done. Every mode logs the
// decision line. It starts, cancels and re-plans nothing.
func (cm *catidMonitor) fireAutoCutover(in autoCutoverIntent) {
	counted := ""
	if in.force {
		counted = ", counted on the target since the change"
	}
	if in.mode != domain.ChangeoverAutoArmAuto {
		gate := "gate green"
		if ok, blockers, err := cm.eng.canCompleteChangeover(in.changeoverID); err != nil {
			gate = fmt.Sprintf("gate unreadable (%v)", err)
		} else if !ok {
			gate = "waiting on " + strings.Join(domain.BlockersToReasons(blockers), "; ")
		}
		cm.eng.logFn("plc-catid: process %s changeover %d: predicate held on CATID %s%s, %s, mode=%s — would have cut over",
			in.processName, in.changeoverID, in.catid, counted, gate, in.mode)
		return
	}
	blockers, moved, err := cm.callDoor(in)
	if moved != "" {
		cm.eng.logFn("plc-catid: process %s changeover %d: %s since the decision on CATID %s — not cut over",
			in.processName, in.changeoverID, moved, in.catid)
		return
	}
	if errors.Is(err, errNotTheOpenChangeover) || errors.Is(err, errChangeoverCancelling) {
		// Completed, cancelled or being cancelled by someone else since the
		// decision: nothing was cut over here, so no notice and no retry.
		cm.eng.logFn("plc-catid: process %s changeover %d: no longer open, or being cancelled (%v) — nothing to cut over",
			in.processName, in.changeoverID, err)
		return
	}
	if err != nil {
		cm.eng.logFn("plc-catid: process %s changeover %d: predicate held on CATID %s%s, waiting on %v, mode=%s — not cut over",
			in.processName, in.changeoverID, in.catid, counted, err, in.mode)
		cm.noteRefusal(in)
		return
	}
	gate := "gate green"
	if len(blockers) > 0 {
		gate = "forced past " + strings.Join(domain.BlockersToReasons(blockers), "; ")
	}
	cm.eng.logFn("plc-catid: process %s changeover %d: predicate held on CATID %s%s, %s, mode=%s — cut over",
		in.processName, in.changeoverID, in.catid, counted, gate, in.mode)
	cm.eng.Events.Emit(Event{Type: EventCATIDAutoCutover, Payload: CATIDAutoCutoverEvent{
		ProcessID:    in.processID,
		ProcessName:  in.processName,
		ChangeoverID: in.changeoverID,
		NewCATID:     in.catid,
		Forced:       len(blockers) > 0,
		Blockers:     blockers,
	}})
}

// callDoor calls the door for an auto-mode cutover intent under cutoverMu,
// after re-reading there what the decision stood on (autoCutoverMoved): moved
// names what changed since, and the door is then not called. Gated, the door
// asks its gate first, which refuses while any node task is non-terminal, an
// order is still placing a bin at a participant node or a side left out holds
// parts (sidesFilledSince): the normal "not finished yet" answer, decided again
// on the process's next poke, or within a minute. Forced — the press has made the incoming part and it was
// counted — the door completes past what the gate waits on, writes it in the
// row's notes, and leaves the legs running.
func (cm *catidMonitor) callDoor(in autoCutoverIntent) (blockers []domain.Blocker, moved string, err error) {
	complete := cm.completeCutover
	if complete == nil {
		complete = cm.eng.completeCutoverLocked
	}
	cm.eng.cutoverMu.Lock()
	defer cm.eng.cutoverMu.Unlock()
	if moved = cm.eng.autoCutoverMoved(in); moved != "" {
		return nil, moved, nil
	}
	if in.force {
		blockers, err = complete(in.processID, in.changeoverID, triggeredAutoCATID, CutoverForced)
	} else {
		blockers, err = complete(in.processID, in.changeoverID, triggeredAutoCATID, CutoverGated)
	}
	return blockers, "", err
}

// autoCutoverMoved re-reads, under cutoverMu, what an automatic cutover was
// decided on: the process still in auto, and the predicate still holding on
// the decided value over the CATID sets as they stand now (a pin saved since
// the decision moves them). "" when the decision stands, else what moved
// (TestFire_AModeTurnedOffSinceTheDecisionNeverCutsOver,
// TestFire_APinMovedSinceTheDecisionNeverCutsOver). A changeover no longer
// open is left to the door, which says so.
func (e *Engine) autoCutoverMoved(in autoCutoverIntent) string {
	proc, err := e.db.GetProcess(in.processID)
	if err != nil || proc == nil {
		return fmt.Sprintf("the process could not be read (%v)", err)
	}
	if mode := domain.NormalizeChangeoverAutoArm(proc.ChangeoverAutoArm); mode != domain.ChangeoverAutoArmAuto {
		return "the process is in mode " + mode
	}
	co, err := e.db.GetActiveProcessChangeover(in.processID)
	if err != nil || co == nil || co.ID != in.changeoverID {
		return ""
	}
	if out, target := e.cutoverCATIDSets(proc, co.ToStyleID, in.catid); !cutoverPredicate(in.catid, out, target) {
		return "the CATID sets no longer cut over on it"
	}
	return ""
}

// noteRefusal dates the door's refusal of an intent on the process's state,
// when the candidate is still the one decided: the clock half of the retry.
func (cm *catidMonitor) noteRefusal(in autoCutoverIntent) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if st, ok := cm.states[in.processID]; ok && st.armCandidate == in.catid {
		st.armRefusedAt = in.decidedAt
	}
}

// processChangeoverAutoArm returns the process's normalized CATID auto-arm mode
// (auto|prompt|off). A missing row or a read error is off: a process whose mode
// cannot be read has opted in to nothing. Its caller is the prompt-mode check
// on a confirm (onConfirmedCATID); the auto decision reads the mode from the
// row it decides on (decideAutoArm).
func (e *Engine) processChangeoverAutoArm(processID int64) string {
	proc, err := e.db.GetProcess(processID)
	if err != nil || proc == nil {
		log.Printf("plc-catid: cannot read auto-arm mode for process %d (%v) — treating as off", processID, err)
		return domain.ChangeoverAutoArmOff
	}
	return domain.NormalizeChangeoverAutoArm(proc.ChangeoverAutoArm)
}

// liveCATID returns the debounced part-identity value for a process, or
// ("", false) when nothing has been observed yet (startup, process not
// monitored), the last good read is not fresh (identityFresh: an unreadable
// tag, an outage, a stalled monitor), or the value names no part (isIdentity).
// The guard reads this; ok=false ⇒ guard stays inert.
// PIN: TestGuardCatidMismatch_UnreadableTagIsInert.
func (cm *catidMonitor) liveCATID(processID int64) (string, bool) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	st, ok := cm.states[processID]
	if !ok || !st.seenValue || !isIdentity(st.lastConfirmed) || !identityFresh(st.lastOKAt, clock.Now()) {
		return "", false
	}
	return st.lastConfirmed, true
}

// catidToString normalizes a WarLink CATID tag value to a comparison string.
// CATID is an integer part id (eight digits where it is in use) delivered as
// float64 over JSON, but a plant could publish it as a string tag — handle
// both so the value compares cleanly against a hand-entered expected_catid.
func catidToString(v any) (string, bool) {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s), true
	}
	if n, ok := plcTagInt64(v); ok {
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}
