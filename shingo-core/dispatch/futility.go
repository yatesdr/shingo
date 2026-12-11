// futility.go is the rate-per-tuple futility detector. It watches for a level
// trigger turning a bounded physical condition into unbounded orchestration
// work: orders created and ended on one (station, process node, payload) tuple
// without a robot ever moving, faster than normal operation produces them. A
// rate, not a run count: healthy operation produces runs of futile terminals
// with no knee in the distribution, while a runaway differs by its rate. The
// threshold is absolute, not learned. It only observes (one log line and one
// audit_log row; no brake), and it records everywhere, with no switch.
// PIN: TestFutility_CascadeFires
// PIN: TestFutility_LegitimateSlowRunDoesNotFire

package dispatch

import (
	"fmt"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
)

// FutilityKey is the tuple the detector counts on: the unit of work that
// repeats. Station and process node say WHERE, payload says WHAT — together
// they are "the same ask, again".
type FutilityKey struct {
	StationID   string
	ProcessNode string
	PayloadCode string
}

func (k FutilityKey) String() string {
	return fmt.Sprintf("station=%s node=%s payload=%s", k.StationID, k.ProcessNode, k.PayloadCode)
}

// incomplete reports whether the tuple is too vague to count on. A blank
// payload or node collapses unrelated work together — the probe's own run
// analysis had to discard exactly these rows, where blank payloads produced a
// spurious run of 41 across orders that had nothing to do with each other.
func (k FutilityKey) incomplete() bool {
	return k.StationID == "" || k.ProcessNode == "" || k.PayloadCode == ""
}

// FutilityConfig comes from YAML. Defaults live in config.Defaults().
type FutilityConfig struct {
	Threshold     int
	Window        time.Duration
	AlertThrottle time.Duration
}

// AuditAppender is the durable-record seam — *store.DB satisfies it.
// swap_peer.go already writes this exact shape from this exact code path.
type AuditAppender interface {
	AppendAudit(entityType string, entityID int64, action, oldValue, newValue, actor string) error
}

// FutilityDetector counts futile terminals per tuple over a rolling window.
//
// "Futile" means the order reached a terminal status without ever having
// reached in_transit — planned, and abandoned before a robot ever moved. That
// is the signature of manufactured work: real work that fails still gets a
// robot to it.
type FutilityDetector struct {
	cfg   FutilityConfig
	logFn func(string, ...any)
	audit AuditAppender

	// now is the time source. Defaults to clock.Now so the sim's fast-forward
	// drives the window; injected in tests so they never mutate the process
	// default clock out from under a parallel test.
	now func() time.Time

	mu lockcheck.Mutex[lockorder.Futility]
	// terminals holds the futile-terminal instants inside the window, per
	// tuple. Bounded by (rate x window): the 07-21 cascade would hold ~484
	// timestamps on one key. Keys are deleted when they empty.
	terminals map[FutilityKey][]time.Time
	lastAlert map[FutilityKey]time.Time
}

// NewFutilityDetector returns a detector, or nil when the config cannot
// describe one — every method is nil-safe, so callers do not branch.
//
// A nil here is a MALFORMED config (a threshold or window of zero says nothing
// countable), not an off switch: there is no off switch. See the header.
func NewFutilityDetector(cfg FutilityConfig, logFn func(string, ...any), audit AuditAppender) *FutilityDetector {
	if cfg.Threshold <= 0 || cfg.Window <= 0 {
		return nil
	}
	return &FutilityDetector{
		cfg:       cfg,
		logFn:     logFn,
		audit:     audit,
		now:       clock.Now,
		terminals: make(map[FutilityKey][]time.Time),
		lastAlert: make(map[FutilityKey]time.Time),
	}
}

// SetClock overrides the time source. Test seam only.
func (d *FutilityDetector) SetClock(now func() time.Time) {
	if d == nil || now == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = now
}

// NoteInTransit clears a tuple's history because work on it is genuinely
// moving. This is the reset, and it is per-TUPLE rather than per-order on
// purpose: one robot actually departing for this station/node/payload proves
// the condition that was manufacturing futile orders has cleared.
func (d *FutilityDetector) NoteInTransit(key FutilityKey) {
	if d == nil || key.incomplete() {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.terminals, key)
}

// NoteFutileTerminal records one terminal that never reached a robot, and
// reports whether that crossed the threshold (after the per-tuple throttle).
// orderID is the order that tripped it — the audit row anchors to it so the
// record is reachable from the order as well as from the tuple.
func (d *FutilityDetector) NoteFutileTerminal(key FutilityKey, orderID int64, status, reason string) bool {
	if d == nil || key.incomplete() {
		return false
	}
	d.mu.Lock()
	now := d.now()
	kept := d.terminals[key][:0]
	for _, t := range d.terminals[key] {
		if now.Sub(t) < d.cfg.Window {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	d.terminals[key] = kept
	count := len(kept)

	if count < d.cfg.Threshold {
		d.mu.Unlock()
		return false
	}
	if last, ok := d.lastAlert[key]; ok && now.Sub(last) < d.cfg.AlertThrottle {
		d.mu.Unlock()
		return false
	}
	d.lastAlert[key] = now
	d.mu.Unlock()

	d.report(key, orderID, status, reason, count)
	return true
}

// report emits the two durable outputs: one loud log line and one audit row.
// Deliberately not a chip, an alert or a brake — see the file header.
func (d *FutilityDetector) report(key FutilityKey, orderID int64, status, reason string, count int) {
	msg := fmt.Sprintf(
		"FUTILITY: %d orders for %s reached a terminal status in %s without one reaching in_transit "+
			"(threshold %d). Nothing is being delivered for this tuple and the planner keeps building work for it — "+
			"check that %s is actually stocked and sourceable. Last: order %d %s (%s). "+
			"Observe-only; suppressed for %s.",
		count, key, d.cfg.Window, d.cfg.Threshold, key.PayloadCode, orderID, status, reason, d.cfg.AlertThrottle)

	if d.logFn != nil {
		d.logFn("%s", msg)
	}
	if d.audit != nil {
		if err := d.audit.AppendAudit("order", orderID, "futility_rate_exceeded", "", msg, "system"); err != nil && d.logFn != nil {
			d.logFn("futility: append audit for order %d: %v", orderID, err)
		}
	}
}

// Count returns the tuple's current in-window futile count. For tests and for
// whatever eventually surfaces this; not used in the decision path.
func (d *FutilityDetector) Count(key FutilityKey) int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	n := 0
	for _, t := range d.terminals[key] {
		if now.Sub(t) < d.cfg.Window {
			n++
		}
	}
	return n
}
