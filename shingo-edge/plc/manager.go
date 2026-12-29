// Package plc is the Edge's side of the PLCs, through WarLink: the Manager
// keeps each PLC's status and tag cache from WarLink's REST poll or event
// stream, and its counter poll reads each process's reporting point and hands
// the engine each counted delta (EventEmitter), whose count writes the reading
// row to the station log. It also reads the station
// counters and the light-curtain tags the boards watch.
package plc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingo/protocol/types"
	"shingoedge/config"
	"shingoedge/internal/lockorder"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// TagInfo describes a tag available on a PLC.
type TagInfo struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// TagValue is a cached tag value from WarLink.
type TagValue struct {
	Name    string
	TypeStr string
	Value   any
	Error   string
}

// PLCHealth tracks the health state of a PLC from WarLink SSE health events.
type PLCHealth struct {
	Online    bool   `json:"online"`
	Driver    string `json:"driver"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Timestamp string `json:"timestamp"`
}

// ManagedPLC tracks per-PLC state from WarLink discovery.
type ManagedPLC struct {
	Name   string
	Status string
	Error  string
	Vendor string // from status-change
	Values map[string]TagValue
	Health *PLCHealth // nil until first health event
	mu     lockcheck.RWMutex[lockorder.ManagedPLC]
}

// newManagedPLC builds a PLC entry with the safe default status,
// "Disconnected". An empty Status renders as a blank cell in PLCStatuses() (GET
// /api/plcs) and the Processes-page dropdown, and defeats the transition
// checks that compare against "Connected". Most construction sites are lazy
// inserts in the SSE handlers, and the tag-change and health handlers assign
// no Status, so the constructor carries the default for every site.
// PIN: TestSSEResurrectedPLCNeverHasEmptyStatus
func newManagedPLC(name string) *ManagedPLC {
	return &ManagedPLC{
		Name:   name,
		Status: "Disconnected",
		Values: make(map[string]TagValue),
	}
}

// DebugLogFunc is a nil-safe debug logging function.
type DebugLogFunc = types.DebugLogFunc

// Manager manages PLC data via WarLink HTTP polling or SSE and counter polling.
type Manager struct {
	// Turnover marks each poll pass as one turn of the Edge's main loop (the
	// freeze alarm). Set before StartPolling; nil marks nothing.
	Turnover *liveness.Loop

	mu      lockcheck.RWMutex[lockorder.PLCManager]
	db      *store.DB
	emitter EventEmitter
	wl      WarlinkClient
	plcs    map[string]*ManagedPLC

	// counterPollRate and counterJumpThreshold are the counter loop's values,
	// taken by value at construction. No save door writes Config.PollRate or
	// Config.Counter.JumpThreshold, so they are boot constants; taking them as
	// values is what lets the Manager stop holding the live *config.Config.
	counterPollRate      time.Duration
	counterJumpThreshold int64

	// warLink is the link's settings, replaced whole by ApplyWarLink and read
	// by the WarLink poll goroutine and StartWarLinkPoller: copy-on-write. The
	// manager holds no pointer into the live config, whose
	// leaves a save writes under the config's lock while the loop holds none.
	// PIN: TestRace_ApplyWarLinkLeavesTheConfigAlone
	warLink atomic.Pointer[config.WarLinkConfig]

	DebugLog DebugLogFunc

	// nonNumeric marks the reporting points whose last read was not a number
	// (rpID → struct{}), so the log says it once a streak.
	nonNumeric sync.Map

	// lineBoot is each station counter tag's rollback verdict for this boot,
	// taken at its counter's first listing (lineCounterKey → string, "" when
	// the run before this boot read it; consumed by the tag's first good
	// read): the gap is judged once a boot, never within a run
	// (pollLineCounter).
	lineBoot sync.Map

	// stops is each counter's open stop (catch_up.go): a point's id or a
	// station tag's lineCounterKey → the reason its next counted read is a
	// catch-up. looked is the counters this run has read at least once.
	stops  sync.Map
	looked sync.Map

	// pointHold answers whether a point's count waits this pass
	// (SetPointHold).
	pointHold atomic.Pointer[func(plcName, tagName string) bool]
	// pollClock is what the poll loop takes its ticker from (SetPollClock);
	// nil is clock.Default() as the loop starts.
	pollClock clock.Clock

	warlinkConnected bool
	warlinkError     error

	stopChan        chan struct{}
	warlinkStopChan chan struct{}
	warlinkRunning  bool
	warlinkWg       sync.WaitGroup
	wg              sync.WaitGroup

	sseCancel context.CancelFunc

	// SSE timing, per manager rather than per package, read and written under
	// mu: a test that shortens its own manager's timings cannot be seen by
	// another test's leaked poller, as a package global once was (CI caught one
	// test writing it while another's sseConnect read it). Zero means the
	// shipped default, so a Manager built without them behaves as production.
	sseStallTimeoutOverride      time.Duration
	sseReconcileIntervalOverride time.Duration

	// curtainWatch is the set of curtain tags a station view reads, keyed by
	// curtainKey; a change of reading at one of them emits EmitCurtainChanged.
	// Copy-on-write (curtain_watch.go).
	curtainWatch atomic.Pointer[map[string]bool]
}

// stallTimeout / reconcileInterval return this manager's SSE timings, falling
// back to the shipped defaults.
func (m *Manager) stallTimeout() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sseStallTimeoutOverride > 0 {
		return m.sseStallTimeoutOverride
	}
	return defaultSSEStallTimeout
}

func (m *Manager) reconcileInterval() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sseReconcileIntervalOverride > 0 {
		return m.sseReconcileIntervalOverride
	}
	return defaultSSEReconcileInterval
}

// SetSSETimingsForTest shortens this manager's SSE timings. Test-only, and
// named so: production has no reason to move them off the defaults.
func (m *Manager) SetSSETimingsForTest(stall, reconcile time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sseStallTimeoutOverride = stall
	m.sseReconcileIntervalOverride = reconcile
}

// PollPassForTest runs one poll pass now, on the caller's goroutine.
// Test-only, and named so: a pin that must know every statement of a pass is
// the pass's (the kill pin) cannot wait on the loop's ticker beside the
// engine's other goroutines.
func (m *Manager) PollPassForTest() { m.pollAllReportingPoints() }

// SetTagValueForTest puts one value in the poll cache ReadTag serves, with the
// PLC marked connected. Test-only, and named so: production fills the cache
// from the WarLink poll or event stream, and a test outside this package that
// needs a cached reading would otherwise have to run that whole pipeline.
func (m *Manager) SetTagValueForTest(plcName, tagName string, value any) {
	m.mu.Lock()
	mp, ok := m.plcs[plcName]
	if !ok {
		mp = newManagedPLC(plcName)
		m.plcs[plcName] = mp
	}
	m.mu.Unlock()
	mp.mu.Lock()
	mp.Status = "Connected"
	before, present := mp.Values[tagName]
	after := TagValue{Name: tagName, Value: value}
	mp.Values[tagName] = after
	moved := m.curtainTagMoved(plcName, tagName, before, present, after)
	mp.mu.Unlock()
	if moved {
		m.curtainChanged()
	}
}

// NewManager creates a PLC manager. warLink is the link's settings as of
// construction, held by value (ApplyWarLink replaces them at runtime).
// counterPollRate and counterJumpThreshold are the counter loop's values; no
// save door writes them, and taking them by value is what lets the manager
// stop holding the live *config.Config. If wl is nil the default WarLink HTTP
// client is built from warLink (production behavior); sim mode injects a fake
// WarlinkClient here so the real poll pipeline runs against it. ReplaceClient
// swaps the client when a save changes the link (Engine.ApplyWarLinkConfig).
func NewManager(db *store.DB, warLink config.WarLinkConfig, counterPollRate time.Duration, counterJumpThreshold int64, emitter EventEmitter, wl WarlinkClient) *Manager {
	m := &Manager{
		db:                   db,
		emitter:              emitter,
		wl:                   wl,
		plcs:                 make(map[string]*ManagedPLC),
		counterPollRate:      counterPollRate,
		counterJumpThreshold: counterJumpThreshold,

		stopChan: make(chan struct{}),
	}
	m.warLink.Store(&warLink)
	if wl == nil {
		wl = NewWarlinkClient(m.baseURL())
		m.wl = wl
	}
	return m
}

// ApplyWarLink replaces the link's settings, called by the engine after a save
// adopts a new config (Engine.ApplyWarLinkConfig). The settings are a value, so
// the poll loop reading them does not race a config write.
// PIN: TestRace_ApplyWarLinkLeavesTheConfigAlone
func (m *Manager) ApplyWarLink(settings config.WarLinkConfig) {
	m.warLink.Store(&settings)
}

// warLinkSettings returns the link's current settings by value.
func (m *Manager) warLinkSettings() config.WarLinkConfig {
	return *m.warLink.Load()
}

// baseURL returns the WarLink base URL built from the current host+port.
func (m *Manager) baseURL() string {
	s := m.warLinkSettings()
	return fmt.Sprintf("http://%s:%d/api", s.Host, s.Port)
}

// ReplaceClient swaps the WarLink client (used when config changes at runtime).
func (m *Manager) ReplaceClient(wl WarlinkClient) {
	m.mu.Lock()
	m.wl = wl
	m.mu.Unlock()
}

// StartWarLinkPoller starts the goroutine that fetches PLC and tag data from WarLink.
// The mode is determined by the WarLink settings' Mode: "sse" for server-sent
// events, anything else (including the default "") for HTTP polling.
func (m *Manager) StartWarLinkPoller() {
	m.mu.Lock()
	if m.warlinkRunning {
		m.mu.Unlock()
		return
	}
	m.warlinkStopChan = make(chan struct{})
	m.warlinkRunning = true
	m.mu.Unlock()

	m.warlinkWg.Add(1)
	if m.warLinkSettings().Mode == "sse" {
		go m.sseLoop()
	} else {
		go m.warlinkPollLoop()
	}
}

// StopWarLinkPoller stops the WarLink polling/SSE goroutine and resets connection state.
func (m *Manager) StopWarLinkPoller() {
	m.mu.Lock()
	if !m.warlinkRunning {
		m.mu.Unlock()
		return
	}
	close(m.warlinkStopChan)
	m.warlinkRunning = false
	if m.sseCancel != nil {
		m.sseCancel()
		m.sseCancel = nil
	}
	m.mu.Unlock()

	m.warlinkWg.Wait()

	// Reset connection state
	m.mu.Lock()
	wasConnected := m.warlinkConnected
	if wasConnected {
		m.warlinkConnected = false
		m.warlinkError = nil
	}
	var disconnectedPLCs []string
	for _, mp := range m.plcs {
		mp.mu.Lock()
		if mp.Status == "Connected" {
			mp.Status = "Disconnected"
			disconnectedPLCs = append(disconnectedPLCs, mp.Name)
		}
		mp.mu.Unlock()
	}
	m.mu.Unlock()

	if wasConnected {
		m.emitter.EmitWarLinkDisconnected(nil)
	}
	for _, name := range disconnectedPLCs {
		m.emitter.EmitPLCDisconnected(name, nil)
	}
}

// warlinkPollLoop is the poll-mode goroutine: one WarLink fetch now, then one
// each WarLink poll rate until the poller or the manager stops. The sims run
// it (the dev stack's mode) while the plants run the stream, and on a lost
// connection the two differ. Here the first failed fetch (8 s timeout, one
// poll rate on the sim clock) is the loss (warlinkSync, warlinkLost). The
// stream sees a closed or failed read at once, but a silent drop only when its
// stall timer fires (sseConnect, defaultSSEStallTimeout, the wall clock), the
// cache read as live until then; it reconnects with sseBackoff and refills the
// cache by warlinkSync(false). A later review should move the sims to a stream
// and delete poll mode (simwarlink FakeClient.OpenEventStream).
func (m *Manager) warlinkPollLoop() {
	defer m.warlinkWg.Done()

	getPollRate := func() time.Duration {
		d := m.warLinkSettings().PollRate
		if d <= 0 {
			return 2 * time.Second
		}
		return d
	}

	// clock.Default(), not time.NewTicker: in poll mode (the dev stack's) this
	// loop refreshes the cache ReadTag serves, so it samples the fake PLC's
	// sim-rate counts. At wall rate a rising multiplier packs more counts into
	// each sample until one crosses the jump threshold (CalculateDelta), and
	// every sample after lands as one jump instead of its strokes.
	ticker := clock.Default().NewTicker(getPollRate())
	defer ticker.Stop()

	// Do an immediate first poll
	m.DebugLog.Log("warlink poll loop started (mode=poll)")
	m.warlinkPollTick()

	for {
		select {
		case <-m.stopChan:
			return
		case <-m.warlinkStopChan:
			return
		case <-ticker.C():
			m.warlinkPollTick()
			ticker.Reset(getPollRate())
		}
	}
}

// warlinkPollTick is the poll-mode entry point. REST *is* the transport there,
// so a failed fetch genuinely means WarLink is unreachable and this owns the
// connection state.
func (m *Manager) warlinkPollTick() { m.warlinkSync(true) }

// warlinkSync re-derives every PLC's status from WarLink's authoritative list.
//
// ownsConnState decides whether this call may also declare the WarLink
// CONNECTION up or down. That distinction is the whole reason the parameter
// exists:
//
//   - Poll mode (true): REST is the transport. A failed fetch means WarLink is
//     unreachable, and saying so is correct: the transport is lost, and is
//     marked as the stream's loss is (warlinkLost).
//   - SSE reconcile (false): the STREAM is the transport and REST is only a
//     reconciliation channel. A transient REST hiccup — an 8s timeout, a
//     momentary 503 — says nothing about a stream that is healthy and
//     delivering events. Letting the reconcile mark the connection down there
//     would flap the indicator and fire spurious disconnect alerts once a
//     minute on a perfectly good stream, which is a phantom outage of exactly
//     the kind this whole mechanism exists to stop people chasing.
//
// A failed reconcile returns early without touching per-PLC statuses, so a
// bad reconcile is a clean no-op for the state it exists to repair.
func (m *Manager) warlinkSync(ownsConnState bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	plcs, err := m.fetchPLCs(ctx)
	if err != nil {
		if !ownsConnState {
			// Reconcile-only: log and skip this cycle. The stream, not this
			// call, decides whether WarLink is up.
			m.DebugLog.Log("warlink reconcile fetch failed (stream unaffected): %v", err)
			return
		}
		m.warlinkLost("connection lost", err)
		return
	}

	wasDisconnected := false
	if ownsConnState {
		m.mu.Lock()
		wasDisconnected = !m.warlinkConnected
		m.warlinkConnected = true
		m.warlinkError = nil
		m.mu.Unlock()
		if wasDisconnected {
			log.Printf("WarLink connected: %s", m.baseURL())
			m.DebugLog.Log("warlink connected: %s", m.baseURL())
		}
	}

	// Track which PLCs we've seen this tick for status transitions
	seen := make(map[string]bool)

	for _, p := range plcs {
		seen[p.Name] = true
		m.reconcilePLC(ctx, p)
	}

	m.evictMissingPLCs(seen)

	// Emit after all PLCs are in the map so the API returns the full list
	if wasDisconnected {
		m.emitter.EmitWarLinkConnected()
	}
}

// warlinkLost marks the WarLink transport lost by err, how naming the loss
// in the log: the stream ended or stalled (sseLoop), or a poll-mode fetch
// failed (warlinkSync). The connection goes down and every PLC called
// Connected is Disconnected until the transport answers again, so each
// counter's next pass opens its read-failed stop (pollReportingPoint,
// pollLineCounter) rather than read the cache the lost transport last filled
// as live. Only the first loss of a run of them marks and emits.
// PIN: TestCountedPoll_APollModeFetchThatFailsOpensTheStop (shingo-edge engine)
func (m *Manager) warlinkLost(how string, err error) {
	m.mu.Lock()
	wasConnected := m.warlinkConnected
	var disconnected []string
	if wasConnected {
		m.warlinkConnected = false
		m.warlinkError = err
		for _, mp := range m.plcs {
			mp.mu.Lock()
			if mp.Status == "Connected" {
				mp.Status = "Disconnected"
				disconnected = append(disconnected, mp.Name)
			}
			mp.mu.Unlock()
		}
	}
	m.mu.Unlock()
	if !wasConnected {
		return
	}
	log.Printf("WarLink %s: %v", how, err)
	m.DebugLog.Log("warlink disconnected: %v", err)
	m.emitter.EmitWarLinkDisconnected(err)
	for _, name := range disconnected {
		m.emitter.EmitPLCDisconnected(name, err)
	}
}

func (m *Manager) fetchPLCs(ctx context.Context) ([]WarlinkPLC, error) {
	return m.wl.ListPLCs(ctx)
}

func (m *Manager) fetchTags(ctx context.Context, plcName string) (map[string]WarlinkTag, error) {
	return m.wl.ListTags(ctx, plcName)
}

func (m *Manager) applyTags(plcName string, tags map[string]WarlinkTag) {
	m.mu.RLock()
	mp, ok := m.plcs[plcName]
	m.mu.RUnlock()
	if !ok {
		return
	}

	// Build fresh values map, stripping PLCName. prefix from keys
	prefix := plcName + "."
	newValues := make(map[string]TagValue, len(tags))
	for key, tag := range tags {
		name := strings.TrimPrefix(key, prefix)
		newValues[name] = TagValue{
			Name:    name,
			TypeStr: tag.Type,
			Value:   tag.Value,
			Error:   tag.Error,
		}
	}
	mp.mu.Lock()
	moved := m.curtainMoved(plcName, mp.Values, newValues)
	mp.Values = newValues
	mp.mu.Unlock()
	if moved {
		m.curtainChanged()
	}
}

// IsWarLinkConnected returns whether we can reach WarLink.
func (m *Manager) IsWarLinkConnected() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.warlinkConnected
}

// WarLinkError returns the last WarLink connection error, if any.
func (m *Manager) WarLinkError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.warlinkError
}

// PLCNames returns the names of all discovered PLCs, sorted.
func (m *Manager) PLCNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.plcs))
	for name := range m.plcs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// GetPLC returns the managed PLC state, or nil if not found.
func (m *Manager) GetPLC(name string) *ManagedPLC {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.plcs[name]
}

// GetPLCHealth returns the health state for a PLC, or nil if unknown.
func (m *Manager) GetPLCHealth(name string) *PLCHealth {
	m.mu.RLock()
	mp, ok := m.plcs[name]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	// Take mp.mu BEFORE reading mp.Health — the unlocked nil-check
	// raced against handleSSEHealth's write under mp.mu.Lock().
	mp.mu.RLock()
	defer mp.mu.RUnlock()
	if mp.Health == nil {
		return nil
	}
	h := *mp.Health
	return &h
}

// PLCStatuses returns a map of PLC name to connection status for all discovered PLCs.
func (m *Manager) PLCStatuses() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	statuses := make(map[string]string, len(m.plcs))
	for name, mp := range m.plcs {
		mp.mu.RLock()
		statuses[name] = mp.Status
		mp.mu.RUnlock()
	}
	return statuses
}

// notConnected says why a counter's PLC cannot be read: WarLink has no PLC of
// that name, or has it and is not connected to it.
func (m *Manager) notConnected(plcName string) string {
	if m.GetPLC(plcName) == nil {
		return "WarLink has no PLC named " + plcName
	}
	return "PLC " + plcName + " is not connected"
}

// IsConnected returns whether a PLC is currently connected via WarLink.
func (m *Manager) IsConnected(name string) bool {
	m.mu.RLock()
	mp, ok := m.plcs[name]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	mp.mu.RLock()
	defer mp.mu.RUnlock()
	return mp.Status == "Connected"
}

// ReadTagDirect reads a tag straight from WarLink, bypassing the cache - the
// freshest answer the REST API can give, one HTTP round trip, value read at
// the PLC at the moment of the call. The safety gates read this way (the
// cache answers the button rendering, where two seconds of staleness is
// cosmetic); a safety decision must not be older than the request that made
// it. The context the caller passes bounds the round trip - a gate that
// cannot get its answer in time refuses rather than waits, fail-closed.
func (m *Manager) ReadTagDirect(ctx context.Context, plcName, tagName string) (any, error) {
	m.mu.RLock()
	wl := m.wl
	m.mu.RUnlock()
	if wl == nil {
		return nil, fmt.Errorf("WarLink client not configured")
	}
	return wl.ReadTagValue(ctx, plcName, tagName)
}

// WriteTagDirect writes one tag through WarLink. The sim's curtain bypass
// button is its one caller (www sim routes).
func (m *Manager) WriteTagDirect(ctx context.Context, plcName, tagName string, value any) error {
	m.mu.RLock()
	wl := m.wl
	m.mu.RUnlock()
	if wl == nil {
		return fmt.Errorf("WarLink client not configured")
	}
	return wl.WriteTagValue(ctx, plcName, tagName, value)
}

// ReadTag reads a single tag from the WarLink cache.
func (m *Manager) ReadTag(plcName, tagName string) (any, error) {
	m.mu.RLock()
	mp, ok := m.plcs[plcName]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("PLC %s not found", plcName)
	}

	mp.mu.RLock()
	defer mp.mu.RUnlock()

	tv, ok := mp.Values[tagName]
	if !ok {
		if mp.Status != "Connected" {
			if mp.Error != "" {
				return nil, fmt.Errorf("PLC %s not connected: %s", plcName, mp.Error)
			}
			return nil, fmt.Errorf("PLC %s not connected", plcName)
		}
		return nil, fmt.Errorf("tag %s not found on %s", tagName, plcName)
	}
	if tv.Error != "" {
		return nil, fmt.Errorf("tag %s error: %s", tagName, tv.Error)
	}
	return tv.Value, nil
}

// DiscoverTags returns all tags from the WarLink cache for a PLC.
func (m *Manager) DiscoverTags(plcName string) ([]TagInfo, error) {
	m.mu.RLock()
	mp, ok := m.plcs[plcName]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("PLC %s not found", plcName)
	}

	mp.mu.RLock()
	defer mp.mu.RUnlock()

	tags := make([]TagInfo, 0, len(mp.Values))
	for _, tv := range mp.Values {
		tags = append(tags, TagInfo{Name: tv.Name, Type: tv.TypeStr})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].Name < tags[j].Name })
	return tags, nil
}

// StartPolling starts the counter polling loop over each process's counter
// point, first naming, once, the enabled points it will not read.
func (m *Manager) StartPolling() {
	m.logStrayPoints()
	m.wg.Add(1)
	go m.pollLoop()
}

// logStrayPoints names each enabled reporting point the poll skips: one on no
// live process, or not on its process's counter tag (a re-point's leftover).
// The poll reads one point per process (ListPolledReportingPoints).
func (m *Manager) logStrayPoints() {
	stray, err := m.db.ListStrayReportingPoints()
	if err != nil {
		log.Printf("list stray reporting points: %v", err)
		return
	}
	for _, rp := range stray {
		log.Printf("reporting point %d (%s/%s) is enabled but is not its process's counter tag (process %d) — not read",
			rp.ID, rp.PLCName, rp.TagName, rp.ProcessID)
	}
}

// Stop stops the polling loops and cleans up.
func (m *Manager) Stop() {
	select {
	case <-m.stopChan:
	default:
		close(m.stopChan)
	}
	m.wg.Wait()
}

// --- Polling ---

// SetPollClock gives the poll loop the clock it takes its ticker from; nil
// (the default) is clock.Default() as the loop starts, so a sim clock
// installed during boot paces it. Called before StartPolling, at the
// composition root.
func (m *Manager) SetPollClock(c clock.Clock) { m.pollClock = c }

// pollTickerClock is the poll loop's clock: the one SetPollClock gave, else
// the process default, read when the loop starts.
func (m *Manager) pollTickerClock() clock.Clock {
	if m.pollClock != nil {
		return m.pollClock
	}
	return clock.Default()
}

// pollLoop reads every polled reporting point each counter poll interval until
// the manager stops.
func (m *Manager) pollLoop() {
	defer m.wg.Done()
	pollRate := m.counterPollRate
	if pollRate <= 0 {
		pollRate = config.DefaultPollRate
	}
	ticker := m.pollTickerClock().NewTicker(pollRate)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopChan:
			return
		case <-ticker.C():
			m.Turnover.Turn(m.pollAllReportingPoints)
		}
	}
}

func (m *Manager) pollAllReportingPoints() {
	rps, err := m.db.ListPolledReportingPoints()
	if err != nil {
		log.Printf("list reporting points: %v", err)
		return
	}
	// The station counters are listed before the points are read, so a
	// counter's first listing this boot sees its point as the run before this
	// boot left it (the rollback check, pollLineCounter).
	lcs, err := m.db.ListPolledLineCounters()
	if err != nil {
		log.Printf("list station counters: %v", err)
	}

	for _, rp := range rps {
		m.pollReportingPointSafe(rp)
	}
	// The station counters are read after the production points.
	for _, lc := range lcs {
		m.pollLineCounterSafe(lc)
	}
}

// pollReportingPointSafe wraps pollReportingPoint with a recover() so a panic
// on one reporting point does not kill the polling goroutine, which starts
// once at edge startup and does not restart.
// PIN: TestPollReportingPointSafe_RecoversFromPanic
func (m *Manager) pollReportingPointSafe(rp counters.ReportingPoint) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("plc pollLoop: panic polling reporting point %d (%s/%s): %v\n%s",
				rp.ID, rp.PLCName, rp.TagName, r, debug.Stack())
		}
	}()
	m.pollReportingPoint(rp)
}

// pollReportingPoint reads one counter and records any change, and the read
// that ends a stop (catch_up.go) whether it changed or not. The stroke's
// identity is decided before the write, so the reading row, the
// event, hourly and Core all carry the same attributed style: the style that
// runs the part the PLC reported, or the point's when the part says nothing.
func (m *Manager) pollReportingPoint(rp counters.ReportingPoint) {
	m.lookedAt(rp.ID)
	// Raised each pass as a failed read is, so the strip names a counter whose
	// PLC WarLink lacks; it is not logged (the journal would get one a pass).
	if !m.IsConnected(rp.PLCName) {
		m.stopCounting(rp.ID, stationlog.CatchUpFailed)
		m.emitter.EmitCounterReadError(rp.ID, rp.PLCName, rp.TagName, m.notConnected(rp.PLCName))
		return
	}
	val, err := m.ReadTag(rp.PLCName, rp.TagName)
	if err != nil {
		m.DebugLog.Log("tag read error: %s/%s rp=%d: %v", rp.PLCName, rp.TagName, rp.ID, err)
		log.Printf("read tag %s/%s (rp %d): %v", rp.PLCName, rp.TagName, rp.ID, err)
		m.stopCounting(rp.ID, stationlog.CatchUpFailed)
		m.emitter.EmitCounterReadError(rp.ID, rp.PLCName, rp.TagName, err.Error())
		return
	}

	newCount, ok := toInt64(val)
	if !ok {
		// A read that is not a number counts nothing; say so, once a streak,
		// and raise it as a read error each pass as a failed read is.
		msg := fmt.Sprintf("counter read is not a number: %T %v", val, val)
		if _, seen := m.nonNumeric.LoadOrStore(rp.ID, struct{}{}); !seen {
			log.Printf("read tag %s/%s (rp %d): %s — nothing is counted until it reads a number", rp.PLCName, rp.TagName, rp.ID, msg)
		}
		m.DebugLog.Log("tag read not numeric: %s/%s rp=%d: %s", rp.PLCName, rp.TagName, rp.ID, msg)
		m.stopCounting(rp.ID, stationlog.CatchUpFailed)
		m.emitter.EmitCounterReadError(rp.ID, rp.PLCName, rp.TagName, msg)
		return
	}
	m.nonNumeric.Delete(rp.ID)

	m.emitter.EmitCounterRead(rp.ID, rp.PLCName, rp.TagName, newCount)

	// A held point writes nothing this pass: its strokes stay in the counter
	// for a later pass to count (a re-point's catch-up waiting for the new
	// slot's part identity, SetPointHold).
	if m.pointHeld(rp.PLCName, rp.TagName) {
		m.stopCounting(rp.ID, stationlog.CatchUpHeld)
		return
	}

	// A point never read seeds from its first read: the PLC's counter is a
	// running total, so the first read is where counting starts. A re-point to
	// another tag makes the point unread again (counters.UpdateReportingPoint);
	// a first read of 0 is a read, a failed one is not. One UPDATE, in place of
	// the rows a counted read writes.
	// PIN: TestCounterSeed_FirstReadChargesNothing
	if rp.LastPollAt == nil {
		if wrote, err := m.db.UpdateReportingPointCounter(rp.ID, rp.PLCName, rp.TagName, newCount); err != nil || !wrote {
			log.Printf("seed reporting point %d (%s/%s) at %d: written=%t %v", rp.ID, rp.PLCName, rp.TagName, newCount, wrote, err)
			return
		}
		m.DebugLog.Log("counter seed: rp=%d %s/%s first read %d, nothing charged", rp.ID, rp.PLCName, rp.TagName, newCount)
		log.Printf("reporting point %d (%s/%s): first read %d, counting from here", rp.ID, rp.PLCName, rp.TagName, newCount)
		m.counted(rp.ID)
		m.emitter.EmitCounterSeeded(rp.PLCName, rp.TagName)
		return
	}

	// An unchanged read writes nothing, unless a stop is open: then it is
	// counted, 0 strokes, its reading the stop's catch-up, and the stop ends.
	// PIN: TestCatchUp_AStopEndsAtTheFirstReadAfterIt
	delta, anomaly := CalculateDelta(rp.LastCount, newCount, m.counterJumpThreshold)
	if delta == 0 && anomaly == "" && m.catchUp(rp.ID) == "" {
		return
	}

	m.DebugLog.Log("counter delta: rp=%d %s/%s last=%d new=%d delta=%d anomaly=%s",
		rp.ID, rp.PLCName, rp.TagName, rp.LastCount, newCount, delta, anomaly)

	// The stroke's time, process and style: the reading row the count writes
	// first carries them to Core (stationlog.Reading), so the clock is read
	// once, before the write, and a re-send after a reboot carries the same.
	id := TickIdentity{StyleID: rp.StyleID, Kind: TickToday}
	if rp.StyleID != 0 {
		id = m.emitter.AttributeTick(rp.ProcessID, rp.StyleID)
	}
	at := clock.Now().UTC()

	// The point's rows and the strokes' count are one transaction (CountRead).
	// The last count, with the key of the reading the count wrote first, is
	// written only while the point still reads this tag (a point re-pointed
	// since the list seeds on its next read): not written, nothing is counted,
	// and the next pass counts these strokes again.
	// PIN: TestPoll_FailedWriteDoesNotEmit, TestPoll_RepointMidPassKeepsTheSeed
	write := func(ex counters.DBTX, reading stationlog.Ref) (bool, error) {
		wrote, err := counters.UpdateReportingPointCounted(ex, rp.ID, rp.PLCName, rp.TagName, newCount, delta > 0, reading)
		if err != nil || !wrote {
			log.Printf("update reporting point %d (%s/%s) counter: written=%t %v -- not counted", rp.ID, rp.PLCName, rp.TagName, wrote, err)
		}
		return wrote, err
	}
	// The PLC is the truth: a jump and a reset are counts like any other,
	// counted in the pass that read them; the anomaly is a record of how the
	// counter moved, and nothing gates on it. delta > 0 also stamps
	// last_part_at; a reset to 0 moves last_poll_at alone.
	// PIN: TestPLCTruth_JumpEmitsItsDeltaInThePass, TestPLCTruth_ResetIsCountedAsATick
	if !m.emitter.CountRead(CountedRead{PointID: rp.ID, ProcessID: rp.ProcessID, PLCName: rp.PLCName, TagName: rp.TagName,
		Delta: delta, NewCount: newCount, Anomaly: anomaly, CatchUp: m.catchUp(rp.ID), ID: id,
		At: at, Write: write}) {
		return
	}
	m.counted(rp.ID)
}

func connectionErrorFromTags(tags map[string]WarlinkTag) string {
	if len(tags) == 0 {
		return ""
	}
	var first string
	for _, tag := range tags {
		if !isConnectionLevelTagError(tag.Error) {
			return ""
		}
		if first == "" {
			first = tag.Error
		}
	}
	return first
}

func isConnectionLevelTagError(err string) bool {
	if err == "" {
		return false
	}
	lower := strings.ToLower(err)
	return strings.Contains(lower, "not connected") ||
		strings.Contains(lower, "sendunitdatatransaction") ||
		strings.Contains(lower, "connection failed") ||
		strings.Contains(lower, "session") && strings.Contains(lower, "closed")
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int16:
		return int64(n), true
	case int:
		return int64(n), true
	case uint64:
		return int64(n), true
	case uint32:
		return int64(n), true
	case uint16:
		return int64(n), true
	case float64:
		return int64(n), true
	case float32:
		return int64(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		if f, err := n.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// reconcilePLC re-derives one PLC's status from its WarLink record: fetch its
// tags if WarLink calls it connected, promote a tag-level failure to
// Disconnected, and emit whatever transition that implies.
func (m *Manager) reconcilePLC(ctx context.Context, p WarlinkPLC) {

	m.mu.Lock()
	existing, exists := m.plcs[p.Name]
	if !exists {
		existing = newManagedPLC(p.Name)
		m.plcs[p.Name] = existing
	}
	m.mu.Unlock()

	effectiveStatus := p.Status
	effectiveErr := p.Error
	var tags map[string]WarlinkTag

	if p.Status == "Connected" {
		// `var err` and a plain `=`, not `tags, err :=`: := would declare a
		// second tags in this block, and applyTags below would get the outer
		// nil map, emptying mp.Values.
		// PIN: TestReconcilePLC_FetchedTagsReachValues
		var err error
		tags, err = m.fetchTags(ctx, p.Name)
		if err != nil {
			log.Printf("WarLink fetch tags %s: %v", p.Name, err)
			effectiveStatus = "Disconnected"
			effectiveErr = err.Error()
		} else if connErr := connectionErrorFromTags(tags); connErr != "" {
			effectiveStatus = "Disconnected"
			effectiveErr = connErr
		}
	}

	existing.mu.Lock()
	oldStatus := existing.Status
	existing.Status = effectiveStatus
	existing.Error = effectiveErr
	if effectiveStatus != "Connected" {
		existing.Values = map[string]TagValue{}
	}
	existing.mu.Unlock()

	// Emit connection transitions
	if effectiveStatus == "Connected" && oldStatus != "Connected" {
		m.DebugLog.Log("plc connected: %s", p.Name)
		m.emitter.EmitPLCConnected(p.Name)
	} else if effectiveStatus != "Connected" && oldStatus == "Connected" {
		var emitErr error
		if effectiveErr != "" {
			emitErr = errors.New(effectiveErr)
		}
		m.DebugLog.Log("plc disconnected: %s err=%v", p.Name, emitErr)
		m.emitter.EmitPLCDisconnected(p.Name, emitErr)
	}

	// Fetch tags for connected PLCs
	if effectiveStatus == "Connected" {
		m.applyTags(p.Name, tags)
	}
}

// evictMissingPLCs handles the PLCs that disappeared from WarLink (absent from
// seen, a list WarLink served: a failed fetch returns before this):
//
//  1. Status → Disconnected, so a caller still holding the *ManagedPLC GetPLC
//     handed out stops reading "Connected".
//  2. The entry is deleted from m.plcs, so PLCNames() and PLCStatuses() (the
//     Processes-page dropdown, GET /api/plcs) stop listing it.
//
// Only a PLC that was connected gets a disconnect event, but one already
// disconnected is evicted too. A single absence is authoritative.
// PIN: TestWarlinkPollEvictsPLCsRemovedUpstream, TestWarlinkPollEvictsAlreadyDisconnectedPLC, TestWarlinkPollEvictionEmitsDisconnectOnce
func (m *Manager) evictMissingPLCs(seen map[string]bool) {
	m.mu.Lock()
	var evicted, disconnected []string
	for name, mp := range m.plcs {
		if seen[name] {
			continue
		}
		delete(m.plcs, name)
		mp.mu.Lock()
		wasConnected := mp.Status == "Connected"
		mp.Status = "Disconnected"
		mp.mu.Unlock()
		evicted = append(evicted, name)
		if wasConnected {
			disconnected = append(disconnected, name)
		}
	}
	m.mu.Unlock()

	// Emissions and logging outside the lock — the emitter can re-enter.
	for _, name := range evicted {
		m.DebugLog.Log("plc evicted: %s no longer listed by warlink", name)
	}
	for _, name := range disconnected {
		m.emitter.EmitPLCDisconnected(name, fmt.Errorf("removed from WarLink"))
	}
}
