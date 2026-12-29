// threshold_monitor.go: UOP-threshold replenishment, Core side
// (docs/uop-threshold-replenishment.md). Core owns loader config and the
// per-place thresholds derived from it (demand_registry). On any activity for
// a monitored payload (a BinUOPDelta, a LinesideBucketLevel, a bin update) it
// re-reads Core's count, SystemUOPForPayload (bins plus active lineside piles),
// and orders for a place below its threshold itself (fireSignalCached). It
// keeps no copy of anything a table holds: memory is debounce and warm-up
// timers and log throttles. The debounce is a rate limit, not a dedup:
// dispatch.ReplenishLoader subtracts the episode's live orders from the ask.

package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/dispatch"
	"shingocore/internal/lockorder"
	"shingocore/store/demands"
)

// thresholdDebounceWindow is how often a place may order: short enough to
// answer a real crossing, long enough to absorb a burst of bin moves and
// bucket deltas.
const thresholdDebounceWindow = 15 * time.Second

// warmUpFloor is how many fires a place below threshold at boot may make past
// the debounce: the floor of max(2, ceil(threshold / C)), the per-claim
// capacity C not being read here, so one bin can land in the market and one
// be in flight while the line consumes the first.
const warmUpFloor = 2

// negativeLogWindow throttles the negative-count warning line. The warning is
// evaluated on every incoming delta — i.e. every consume tick — so an
// unthrottled log would emit per binding per tick and bury the plant log in
// the one situation where an operator most needs to read it. Once a minute per
// binding is enough to keep the condition visible without becoming the noise.
const negativeLogWindow = 60 * time.Second

// swapContradictionWindow throttles the manual-swap-vs-ledger contradiction's
// log line, and the duplicate-binding line: both are standing conditions, not
// per-request events.
const swapContradictionWindow = 15 * time.Minute

// thresholdEntry is one monitored place — (core_node_name, payload) — with its
// configured threshold, read from demand_registry for the evaluation that
// holds it and dropped afterwards. The station is data on the entry (the
// order's station, the episode's station, the log line's station), not part
// of what identifies the place.
type thresholdEntry struct {
	stationID    string
	coreNodeName string
	payloadCode  string
	threshold    int
	loaderID     int64 // the owning loader; 0 for a binding with none, which LoadReplenishConfig finds nothing for
}

// ThresholdMonitor creates retrieve orders when a monitored place drops below
// its configured threshold (fireSignalCached). It holds what it is doing and
// nothing a table knows: which places are monitored comes from
// demand_registry, and a place's open episode from demand_origins, at the
// point of decision. Every copy once kept here (a UOP tally, the registry, the
// open origins) drifted from its table; before adding a rehydrate, resync or
// reconcile to a field here, `git log -S` the fields that are gone.
// PIN: TestReadThrough_RegistryDeletedUnderARunningMonitor
// PIN: TestReadThrough_EpisodeClosedBehindTheMonitorsBack
type ThresholdMonitor struct {
	eng *Engine

	// fireHook intercepts a fired signal instead of sending it. Test seam
	// only, same pattern as SourceabilityMonitor's publishFn: nil in
	// production, so the send path below is the only one that ever runs. It
	// exists because fireSignalCached dereferences eng, which the pure unit
	// harness leaves nil — without it, "did this fire?" is only answerable by
	// standing up a whole engine.
	//
	// It is handed the origin the fire would stamp, because "which demand does
	// this order belong to" is half of what a fire decides.
	fireHook func(b thresholdEntry, total int, reason, originID string)

	mu lockcheck.Mutex[lockorder.ThresholdMonitor]
	// debounce is the last-fired timestamp per place. An order batch is only
	// created when now > debounce[key] + thresholdDebounceWindow.
	debounce map[string]time.Time
	// warmUp tracks remaining cold-start fires per place. Decremented each time
	// the monitor fires; once at zero, normal debounced operation continues.
	// Seeded by the startup sweep.
	warmUp map[string]int
	// negativeLogged is the last time the negative-count warning was logged
	// per place. Deliberately SEPARATE from debounce: debounce is
	// signal-eligibility budget, this is log volume. Sharing one stamp would
	// mean a negative total consumed the place's right to fire the moment
	// the ledger was corrected.
	negativeLogged map[string]time.Time
	// duplicateLogged is the last time the DUPLICATE BINDING line was logged
	// per place. Log volume only, like negativeLogged: the collision it reports
	// is a standing config condition read on every evaluation.
	duplicateLogged map[string]time.Time
	// swapContradiction is the last time a manual-swap request arrived for a
	// payload the ledger read as fully stocked (P2-C9). Keyed by payload_code;
	// throttles the contradiction log.
	swapContradiction map[string]time.Time

	// now supplies every timestamp this monitor measures an interval against,
	// so its windows run on sim time: sim startup installs a fast-forward clock
	// globally (clock.BuildSimClock → clock.SetDefault, newSimBackend in
	// cmd/shingocore/sim_enabled.go), and on wall time the debounce would
	// cover many times the simulated work it covers at a plant. Defaults to
	// clock.Now (time.Now in production); tests that drive it set the field.
	// PIN: TestThresholdMonitor_WindowsRunOnTheInjectedClock
	now func() time.Time
}

// NewThresholdMonitor constructs the monitor. Call Run() to perform
// the startup sweep.
func NewThresholdMonitor(e *Engine) *ThresholdMonitor {
	return &ThresholdMonitor{
		eng:               e,
		debounce:          make(map[string]time.Time),
		warmUp:            make(map[string]int),
		negativeLogged:    make(map[string]time.Time),
		duplicateLogged:   make(map[string]time.Time),
		swapContradiction: make(map[string]time.Time),
		now:               clock.Now,
	}
}

// nowFn returns the monitor's clock, falling back to the shared default.
//
// The fallback is for monitors built as a struct literal rather than through
// NewThresholdMonitor — the pure unit harness does exactly that — so a
// zero-value monitor keeps working instead of panicking on a nil func.
func (m *ThresholdMonitor) nowFn() time.Time {
	if m.now != nil {
		return m.now()
	}
	return clock.Now()
}

// placeKey is the grain of everything the monitor keys: the episode key,
// (core_node_name, payload). Debounce, warm-up and the log throttles use it,
// and so does demand_origins' partial unique index — so two registry rows for
// one place are one debounce budget and one demand, not two.
func placeKey(coreNodeName, payload string) string {
	return protocol.ThresholdEpisodeKey(coreNodeName, payload)
}

// Run waits a short grace period, performs the startup sweep, then returns;
// ctx cancelled ends it early. It blocks: Engine.Start runs it on one of the
// engine's tracked goroutines (Engine.loops), so Stop waits for a sweep in
// flight and Start is not held up by it. Ordering vs. uop_backfill is handled
// at the cmd/shingocore wiring layer (sweep runs after a backfill-completion
// gate).
func (m *ThresholdMonitor) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Second):
	}
	m.startupSweep(ctx)
}

// readTotal reads Core's in-loop UOP total for one payload from the DB
// (SystemUOPForPayload: SUM(bins.uop_remaining) over the lifecycle filter plus
// active lineside piles), the one number every firing decision reads; about
// 0.43 ms a payload at plant scale. (0, nil) with no engine or inventory
// service (the pure unit harness), read as zero on hand.
func (m *ThresholdMonitor) readTotal(ctx context.Context, payloadCode string) (int, error) {
	if m.eng == nil || m.eng.inventoryService == nil {
		return 0, nil
	}
	uop, err := m.eng.inventoryService.SystemUOPForPayload(ctx, []string{payloadCode})
	if err != nil {
		return 0, err
	}
	if len(uop.Counts) > 0 {
		return uop.Counts[0].TotalUOP, nil
	}
	return 0, nil
}

// evaluatePayload reads a payload's monitored places and, if it has any, the
// authoritative total, and checks each place — the single entry point the
// delta hot path, the bucket path, the non-delta bin-update path and both
// notification doors funnel through (a lineside report is not one of them: it
// is a checksum, compared on ingest). An unmonitored payload costs one indexed
// lookup that returns nothing and stops BEFORE the total is read.
//
// A READ ERROR IS SIDE-EFFECT-FREE: a failed bindings lookup or a failed total
// logs and evaluates nothing — no open, no close, no order. The next trigger
// re-reads. Nothing here ever decides against a level it did not read.
func (m *ThresholdMonitor) evaluatePayload(payloadCode, reason string) {
	if payloadCode == "" || m.eng == nil || m.eng.db == nil {
		return
	}
	places, err := m.monitoredPlaces(payloadCode)
	if err != nil {
		m.eng.logFn("threshold_monitor: bindings for %s: %v (evaluating nothing)", payloadCode, err)
		return
	}
	if len(places) == 0 {
		return
	}
	total, ok := m.decisionTotalFor(context.Background(), payloadCode, "evaluate")
	if !ok {
		return
	}
	m.checkBindings(places, total, reason)
}

// decisionTotalFor reads the total a fire is judged against: Core's count,
// SystemUOPForPayload (bins plus active lineside piles, the replica the Edge's
// bin deltas and pile levels keep; a stranded pile does not count). Every path
// into checkBindings calls it, so the boot pass, a manual-swap recheck, the
// notification doors and the delta path judge a payload against one number.
// Loaders are a Core function, so Core's count decides; the Edge's lineside
// report is a checksum compared on ingest (service/lineside_divergence.go)
// that opens a report_divergence episode and decides nothing. ok=false (the
// total could not be read) decides nothing; site names the caller in the log.
// PIN: TestDecisionTotal_EveryPathReadsCoresCount
func (m *ThresholdMonitor) decisionTotalFor(ctx context.Context, payload, site string) (int, bool) {
	total, err := m.readTotal(ctx, payload)
	if err != nil {
		if m.eng != nil {
			m.eng.logFn("threshold_monitor: %s SystemUOPForPayload(%s): %v (deciding nothing)", site, payload, err)
		}
		return 0, false
	}
	return total, true
}

// monitoredPlaces reads the payload's bindings from demand_registry (one
// indexed lookup, threshold > 0) and collapses them to one entry per place.
func (m *ThresholdMonitor) monitoredPlaces(payloadCode string) ([]thresholdEntry, error) {
	entries, err := m.eng.db.LookupDemandThresholdsByPayload(payloadCode)
	if err != nil {
		return nil, err
	}
	return m.collapsePlaces(entries), nil
}

// collapsePlaces turns registry rows into one binding per place: one place is
// one demand. demand_registry is a plant-wide derivation copied once per
// station, so a (node, payload) can appear under two station ids; as two
// bindings it had two debounce budgets and two mints, and the second, refused
// by the partial unique index, fired with no origin. The first row by station
// id stands for the place, the same on every evaluation and restart; the
// collision is logged, throttled per place, for a person to decide.
// PIN: TestReadThrough_OnePlaceUnderTwoStations
func (m *ThresholdMonitor) collapsePlaces(entries []demands.RegistryEntry) []thresholdEntry {
	byPlace := map[string][]demands.RegistryEntry{}
	var order []string
	for _, e := range entries {
		if e.ReplenishUOPThreshold <= 0 {
			continue
		}
		key := placeKey(e.CoreNodeName, e.PayloadCode)
		if _, seen := byPlace[key]; !seen {
			order = append(order, key)
		}
		byPlace[key] = append(byPlace[key], e)
	}
	out := make([]thresholdEntry, 0, len(order))
	for _, key := range order {
		rows := byPlace[key]
		sort.Slice(rows, func(i, j int) bool { return rows[i].StationUID < rows[j].StationUID })
		if len(rows) > 1 {
			m.logDuplicateBinding(key, rows)
		}
		e := rows[0]
		out = append(out, thresholdEntry{
			stationID:    e.StationUID,
			coreNodeName: e.CoreNodeName,
			payloadCode:  e.PayloadCode,
			threshold:    e.ReplenishUOPThreshold,
			loaderID:     e.LoaderID,
		})
	}
	return out
}

// logDuplicateBinding names a place bound under more than one station, at most
// once per swapContradictionWindow per place.
func (m *ThresholdMonitor) logDuplicateBinding(key string, rows []demands.RegistryEntry) {
	now := m.nowFn()
	m.mu.Lock()
	last, seen := m.duplicateLogged[key]
	if seen && now.Sub(last) < swapContradictionWindow {
		m.mu.Unlock()
		return
	}
	m.duplicateLogged[key] = now
	m.mu.Unlock()
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, fmt.Sprintf("%s(threshold=%d loader=%d)", r.StationUID, r.ReplenishUOPThreshold, r.LoaderID))
	}
	m.eng.logFn("threshold_monitor: DUPLICATE BINDING node=%s payload=%s stations=%s — one place, %d registry rows; evaluating it once as %s. Two configs claim this place: decide which is real (further occurrences suppressed for %s)",
		rows[0].CoreNodeName, rows[0].PayloadCode, strings.Join(parts, ","), len(rows), rows[0].StationUID, swapContradictionWindow)
}

// startupSweep evaluates every monitored place once at boot, seeding the
// cold-start warm-up allowance for the ones already below threshold. It reads
// the open set once (ListOpenThresholdEpisodes, one statement) and hands it
// down for this pass only, so a restart does not mint a second demand for a
// place still hungry. A read failure (the bindings, the open set) evaluates
// nothing; a hungry place that gets no delta waits for one, or for a door
// (reconnect, config edit), to ask.
// PIN: TestReadThrough_RestartMidEpisode
func (m *ThresholdMonitor) startupSweep(ctx context.Context) {
	entries, err := m.eng.db.ListDemandThresholds()
	if err != nil {
		m.eng.logFn("threshold_monitor: startup sweep ListDemandThresholds: %v", err)
		return
	}
	open, err := m.eng.db.ListOpenThresholdEpisodes()
	if err != nil {
		m.eng.logFn("threshold_monitor: startup sweep list open demand episodes: %v (evaluating nothing)", err)
		return
	}
	openByKey := make(map[string]string, len(open))
	for _, o := range open {
		openByKey[placeKey(o.CoreNodeName, o.PayloadCode)] = o.OriginID
	}
	m.eng.logFn("threshold_monitor: startup sweep — evaluating %d monitored bindings, %d demand(s) already open", len(entries), len(open))

	byPayload := map[string][]demands.RegistryEntry{}
	var payloads []string
	for _, e := range entries {
		if e.ReplenishUOPThreshold <= 0 {
			continue
		}
		if _, seen := byPayload[e.PayloadCode]; !seen {
			payloads = append(payloads, e.PayloadCode)
		}
		byPayload[e.PayloadCode] = append(byPayload[e.PayloadCode], e)
	}

	for _, payload := range payloads {
		if ctx.Err() != nil {
			return
		}
		places := m.collapsePlaces(byPayload[payload])
		total, ok := m.decisionTotalFor(ctx, payload, "startup sweep")
		if !ok {
			continue
		}
		// Warm-up is the sweep's cold-start concern, seeded only for places
		// below threshold and before the decision, since allow() consumes it.
		// It is the one thing a restart changes about when Core orders: up to
		// warmUpFloor fires bypass the debounce, all carrying the open origin,
		// so dispatch.ReplenishLoader subtracts the first from the second.
		m.mu.Lock()
		for _, b := range places {
			if total < b.threshold {
				m.warmUp[placeKey(b.coreNodeName, b.payloadCode)] = warmUpFloor
			}
		}
		m.mu.Unlock()
		m.decide(places, total, "warm_up_startup_sweep", openByKey)
	}
	m.eng.logFn("threshold_monitor: startup sweep complete — evaluating from authoritative DB reads")
}

// OnBinUOPDelta hands the payload's threshold check to the after-queue
// (evaluateAfter). Called by a counted log page (messaging's emitCounted), on
// the inbound reader, after the page's count has committed. The delta value is
// retained for interface compatibility with the messaging layer but does not
// drive the math: the check re-reads the authoritative sum instead of moving a
// private tally.
func (m *ThresholdMonitor) OnBinUOPDelta(payloadCode string, delta int) {
	m.evaluateAfter(payloadCode)
}

// OnBucketApplied is invoked by the messaging layer, on the inbound reader,
// after a lineside pile level is applied: a level changes on-hand (an active
// pile counts), so the payload's check is handed over the same way.
func (m *ThresholdMonitor) OnBucketApplied(payloadCode string) {
	m.evaluateAfter(payloadCode)
}

// evaluateAfter runs a count's check on the after-queue, as a bin update's runs
// (wiring.go): the refill it can fire acquires under the scan lock, and the one
// inbound reader must not wait for that lock
// (TestCountHandlers_ReturnWhileTheScanLockIsHeld). The count committed before
// the hand-over and the check reads the total when it runs, so it sees its own
// count, and may see messages handled after it. Counts keep their order among
// themselves (the queue is FIFO). An empty payload queues nothing; an
// unmonitored one stops at the bindings lookup when its turn comes.
func (m *ThresholdMonitor) evaluateAfter(payloadCode string) {
	if payloadCode == "" || m.eng == nil || m.eng.db == nil {
		return
	}
	m.eng.after.later(func() { m.evaluatePayload(payloadCode, "below_threshold") })
}

// handleBinUpdated is the EventBinUpdated subscriber for non-delta bin
// mutations (status changes, manual moves, corrections). These events don't
// carry a UOP delta, so — like every other evaluation now — it re-reads the
// authoritative sum for the payload and checks thresholds.
func (m *ThresholdMonitor) handleBinUpdated(ev BinUpdatedEvent) {
	m.evaluatePayload(ev.PayloadCode, "below_threshold")
}

// NoteSwapRequestContradiction is called when a manual swap request (a
// complex order) arrives for a payload. If the ledger reads that payload as
// fully stocked (in-loop total at or above its highest binding threshold)
// while a person at the line asks for a swap, that is a contradiction, the
// shape of a phantom on-hand starving a line: it logs a
// manual_request_vs_ledger warning, throttled per payload to once per
// swapContradictionWindow, and re-reads the payload. It creates no orders: the
// re-read fires the normal debounced order only if the ledger is below.
// PIN: TestThresholdMonitor_SwapContradiction_RecordedWhenStocked
func (m *ThresholdMonitor) NoteSwapRequestContradiction(payloadCode string) {
	if payloadCode == "" || m.eng == nil || m.eng.db == nil {
		return
	}
	bindings, err := m.monitoredPlaces(payloadCode)
	if err != nil {
		m.eng.logFn("threshold_monitor: NoteSwapRequestContradiction bindings for %s: %v", payloadCode, err)
		return
	}
	if len(bindings) == 0 {
		return
	}
	total, ok := m.decisionTotalFor(context.Background(), payloadCode, "NoteSwapRequestContradiction")
	if !ok {
		return
	}
	// THE CONTRADICTION IS ABOUT THE LEDGER: a human is asking for material the
	// ledger says is there. The ledger is also the total every fire decision
	// reads, so the log and the recheck below judge the same number.
	maxThreshold := 0
	for _, b := range bindings {
		if b.threshold > maxThreshold {
			maxThreshold = b.threshold
		}
	}
	if maxThreshold > 0 && total >= maxThreshold {
		if m.recordSwapContradiction(payloadCode) && m.eng != nil {
			m.eng.logFn("threshold_monitor: manual_request_vs_ledger — swap requested for payload=%s while the ledger reads STOCKED (in-loop total=%d >= max binding threshold=%d); the line may be starving behind a phantom on-hand — check this payload's bins for a stale staged bin (further occurrences suppressed for %s)",
				payloadCode, total, maxThreshold, swapContradictionWindow)
		}
	}
	// Immediately re-evaluate — a re-read now. Creates no orders when stocked.
	m.checkBindings(bindings, total, "manual_swap_recheck")
}

// recordSwapContradiction stamps a swap-vs-ledger contradiction for the payload
// if the last one is outside the window, returning whether it was newly
// recorded (i.e. should be logged now). Fixed-window throttle: the log fires
// once per window.
func (m *ThresholdMonitor) recordSwapContradiction(payloadCode string) bool {
	now := m.nowFn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := m.swapContradiction[payloadCode]; ok && now.Sub(last) < swapContradictionWindow {
		return false
	}
	m.swapContradiction[payloadCode] = now
	return true
}

// checkBindings evaluates all threshold bindings for a given total and
// fires signals for any that are below threshold and past debounce, reading
// each place's open episode from demand_origins as it goes.
func (m *ThresholdMonitor) checkBindings(bindings []thresholdEntry, total int, reason string) {
	m.decide(bindings, total, reason, nil)
}

// decide is checkBindings with an optional open set. A nil open set means
// "probe demand_origins per place" — every caller but the startup sweep, which
// has read the whole open set once and passes it for its one pass.
func (m *ThresholdMonitor) decide(bindings []thresholdEntry, total int, reason string, open map[string]string) {
	// No database, no episode, and so no decision: every edge below reads
	// demand_origins, and an order with no episode is refused anyway. Only the
	// pure unit harness builds a monitor without one.
	if m.eng == nil || m.eng.db == nil {
		return
	}
	// A negative total does not suppress replenishment: it means a press
	// overpacked or parts arrived outside ShinGo, a count for a person to fix,
	// and it reads too low, so the honest answer is to order. It is logged,
	// throttled per place, and the evaluation falls through.
	// PIN: TestThresholdMonitor_NegativeTotal_StillEmitsSignal
	if total < 0 {
		for _, b := range bindings {
			if b.threshold <= 0 {
				continue
			}
			// Throttled per binding: this runs on every incoming delta, so an
			// unthrottled line would bury the plant log exactly when it needs
			// reading. shouldLogNegative touches ONLY negativeLogged — the
			// binding's debounce budget is untouched.
			if !m.shouldLogNegative(placeKey(b.coreNodeName, b.payloadCode)) {
				continue
			}
			m.eng.logFn("threshold_monitor: NEGATIVE COUNT station=%s loader=%s payload=%s — in-loop total is %d (threshold %d); the bins ledger for this payload is wrong (overpack, an untracked delivery, or a manual move) and needs a recount. Replenishment CONTINUES on this reading — a wrong count must not starve the line (further occurrences suppressed for %s)",
				b.stationID, b.coreNodeName, b.payloadCode, total, b.threshold, negativeLogWindow)
		}
		// Deliberately NO return — fall through to the normal evaluation.
	}
	for _, b := range bindings {
		if b.threshold <= 0 {
			continue
		}
		key := placeKey(b.coreNodeName, b.payloadCode)
		// READ, THEN WRITE. One indexed probe answers every question the edges
		// ask — is an episode open here, which one, what does a fire stamp — so
		// nothing can disagree with the row it describes. A failed read decides
		// nothing: no open, no close, no order.
		originID, err := m.openOrigin(key, open)
		if err != nil {
			m.eng.logFn("threshold_monitor: read open demand for %s: %v (deciding nothing)", key, err)
			continue
		}
		if total >= b.threshold {
			// The rising edge closes the place's open episode.
			if originID != "" {
				m.closeThresholdEpisodeByID(originID, key, protocol.CloseReasonRecovered, protocol.ClosedByNotification)
			}
			continue
		}
		// The falling edge, minted before the debounce gate: the episode is the
		// demand and the fire is the action. Debounce decides how often to act,
		// not whether the need is recorded.
		// PIN: TestReadThrough_DebounceSuppressesTheFireNotTheOpen
		if originID == "" {
			originID = m.openThresholdEpisode(key, b, total)
		}
		// No episode, no order: dispatch.ReplenishLoader counts the episode's
		// live orders by origin, so an order with a blank origin is one the next
		// ask cannot subtract. openThresholdEpisode has already logged why.
		// PIN: TestReadThrough_BlankOriginFiresNothing
		if originID == "" {
			continue
		}
		if !m.allow(key) {
			m.eng.dbg("threshold_monitor: suppress station=%s loader=%s payload=%s total=%d threshold=%d (debounce)",
				b.stationID, b.coreNodeName, b.payloadCode, total, b.threshold)
			continue
		}
		m.fireSignalCached(b, total, reason, originID)
	}
}

// openOrigin is the open episode for a place: from the pass's open set when
// the caller read one, from demand_origins otherwise. "" means none is open.
func (m *ThresholdMonitor) openOrigin(key string, open map[string]string) (string, error) {
	if open != nil {
		return open[key], nil
	}
	return m.eng.db.OpenOriginForKey(key)
}

// shouldLogNegative reports whether the negative-count warning should be
// logged for this place now, stamping it when it should. Log volume only: it
// touches neither debounce nor warm-up, so the warning costs the place no fire.
// PIN: TestReadThrough_NegativeLogThrottleDoesNotGateOrdering
func (m *ThresholdMonitor) shouldLogNegative(key string) bool {
	now := m.nowFn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, seen := m.negativeLogged[key]; seen && now.Sub(last) < negativeLogWindow {
		return false
	}
	m.negativeLogged[key] = now
	return true
}

// allow returns true if the binding may fire now under the debounce
// + warm-up policy. Records the firing time on success so a follow-up
// call within the window returns false.
func (m *ThresholdMonitor) allow(key string) bool {
	now := m.nowFn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if w, ok := m.warmUp[key]; ok && w > 0 {
		m.warmUp[key] = w - 1
		m.debounce[key] = now
		return true
	}
	last, seen := m.debounce[key]
	if seen && now.Sub(last) < thresholdDebounceWindow {
		return false
	}
	m.debounce[key] = now
	return true
}

// fireSignalCached decides a loader's replenishment for a place below its
// threshold. decide calls it after allow(), so every fire passes one set of
// guards and the per-bin capacity read is per fire, not per tick. Core decides
// the whole thing from one reading: it sizes the ask, resolves which windows
// may take a carrier and creates one order per free window, so a reading that
// asks for a hundred carriers at a three-window loader creates three
// (dispatch.ReplenishLoader).
func (m *ThresholdMonitor) fireSignalCached(b thresholdEntry, total int, reason, originID string) {
	if m.fireHook != nil {
		m.fireHook(b, total, reason, originID)
		return
	}
	if m.eng == nil || m.eng.dispatcher == nil {
		// The dispatcher is built in Start(); the monitor's startup sweep can in
		// principle beat it. Same nil-guard the wiring uses.
		return
	}
	// Per-bin capacity is the one datum the binding does not already carry. Zero
	// means the catalog has no answer for this part, and ReplenishLoader refuses
	// rather than guessing — a guessed carrier count is how a loader ends up with
	// more carriers than places.
	var perBin int
	if pl, err := m.eng.db.GetPayloadByCode(b.payloadCode); err == nil && pl != nil {
		perBin = pl.UOPCapacity
	}

	cfg, ok, err := m.eng.dispatcher.LoadReplenishConfig(b.loaderID)
	if err != nil {
		m.eng.logFn("threshold_monitor: load loader %d config for %s/%s: %v",
			b.loaderID, b.coreNodeName, b.payloadCode, err)
		return
	}
	if !ok {
		// Legacy binding with no loader id, or a loader that has been archived.
		// Nothing to decide against; refusing is the safe answer and it is not an
		// error worth a line every debounce window.
		m.eng.dbg("threshold_monitor: no loader config for binding %s/%s (loader=%d) — not replenishing",
			b.coreNodeName, b.payloadCode, b.loaderID)
		return
	}

	res, err := m.eng.dispatcher.ReplenishLoader(dispatch.ReplenishRequest{
		Origin:         dispatch.ReplenishByThreshold,
		OrderType:      dispatch.OrderTypeRetrieveEmpty,
		StationID:      b.stationID,
		LoaderID:       b.loaderID,
		PayloadCode:    b.payloadCode,
		MemberNode:     b.coreNodeName,
		Threshold:      b.threshold,
		CurrentUOP:     total,
		PerBinCapacity: perBin,
		// The demand episode the orders belong to, stamped on each.
		OriginID:    originID,
		OriginClass: string(protocol.OriginClassAttached),
	}, cfg)
	if err != nil {
		m.eng.logFn("threshold_monitor: replenish loader=%d station=%s payload=%s: %v",
			b.loaderID, b.stationID, b.payloadCode, err)
		return
	}
	if res.Skipped != "" {
		m.eng.logFn("threshold_monitor: loader_replenish station=%s loader=%d payload=%s current=%d threshold=%d reason=%s skipped=%s",
			b.stationID, b.loaderID, b.payloadCode, total, b.threshold, reason, res.Skipped)
		return
	}
	m.eng.logFn("threshold_monitor: loader_replenish station=%s loader=%d payload=%s current=%d threshold=%d reason=%s created=%d want=%d held=%v",
		b.stationID, b.loaderID, b.payloadCode, total, b.threshold, reason, len(res.Created), res.Want, res.HeldBy)
}

// OnThresholdChanges is the loader config-edit door, called by
// service/loader_service.go after the registry derive returns its change
// list. For every place whose threshold moved it clears debounce and warm-up,
// closes the open episode (the denominator moved, or the binding went), and
// evaluates the affected payloads now, so a new or raised threshold on a
// payload with no stock moving engages without waiting for a delta. A failed
// read decides nothing.
// PIN: TestThresholdEngage_ThresholdChangeEvaluates
func (m *ThresholdMonitor) OnThresholdChanges(changes []demands.RegistryChange) {
	if len(changes) == 0 {
		return
	}
	affected := map[string]bool{}
	m.mu.Lock()
	for _, c := range changes {
		key := placeKey(c.CoreNodeName, c.PayloadCode)
		delete(m.debounce, key)
		delete(m.warmUp, key)
		affected[c.PayloadCode] = true
		if m.eng != nil {
			m.eng.dbg("threshold_monitor: reset debounce station=%s loader=%s payload=%s old=%d new=%d",
				c.StationID, c.CoreNodeName, c.PayloadCode, c.OldThreshold, c.NewThreshold)
		}
	}
	m.mu.Unlock()

	// The denominator moved, so the episode ends here and the evaluation below
	// opens a fresh one if the place is still hungry. Carrying one episode
	// across the change would measure it against a threshold that was not in
	// force for most of its life. BEFORE the evaluation, or it would find the
	// old episode open and the new threshold would never get one of its own.
	m.closeThresholdEpisodesForChangedBindings(changes)

	m.evaluatePayloads(affected)
}

// Resync is the Edge (re)connect door: Core has just re-derived the station's
// registry from the loader aggregate, so every place the station is bound to
// has its debounce and warm-up cleared and is evaluated now. A binding that
// vanished while the station was away is not in the registry, so nothing
// evaluates it; its open episode is closed threshold_removed by the
// reconciling sweep (reconcileThresholdBindings). A read failure is not an
// empty binding set: it logs and does nothing.
// PIN: TestThresholdEpisode_ResyncReadErrorIsNotAnEmptyBindingSet
func (m *ThresholdMonitor) Resync(stationID string) {
	if m.eng == nil || m.eng.db == nil {
		return
	}
	entries, err := m.eng.db.ListDemandThresholds()
	if err != nil {
		m.eng.logFn("threshold_monitor: Resync(%s) list thresholds: %v", stationID, err)
		return
	}
	affected := map[string]bool{}
	m.mu.Lock()
	for _, e := range entries {
		if e.StationUID != stationID || e.ReplenishUOPThreshold <= 0 {
			continue
		}
		key := placeKey(e.CoreNodeName, e.PayloadCode)
		delete(m.debounce, key)
		delete(m.warmUp, key)
		affected[e.PayloadCode] = true
	}
	m.mu.Unlock()
	if len(affected) == 0 {
		return
	}
	m.eng.logFn("threshold_monitor: Resync station=%s — re-engaging %d monitored payload(s)", stationID, len(affected))
	m.evaluatePayloads(affected)
}

// evaluatePayloads evaluates a door's affected payloads, in sorted order so two
// journals of the same door diff.
func (m *ThresholdMonitor) evaluatePayloads(affected map[string]bool) {
	payloads := make([]string, 0, len(affected))
	for p := range affected {
		payloads = append(payloads, p)
	}
	sort.Strings(payloads)
	for _, p := range payloads {
		m.evaluatePayload(p, "below_threshold")
	}
}
