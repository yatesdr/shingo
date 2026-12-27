// process_counter_edit.go — the process's counter and part-identity edit.
//
// A process counts on one PLC tag (its production counter) and reads its part
// identity from another (the CATID monitor). The Settings save edits both
// through EditProcessCounter, which:
//
//   - refuses while a changeover is open (a re-point mid-changeover would move
//     the count the cutover is about to attribute), and a counter tag another
//     process or a station counter counts on;
//   - refuses a counter tag that does not read as an integer (the poll
//     truncates a REAL's JSON float), asking WarLink before the door's lock;
//   - under the door's lock, refuses again and writes the process and its
//     production counter in one transaction, the counter seeded at the new
//     slot's count when the PLC moved when the slot watch has the slot
//     leading (beginCatchUp, repoint_catch_up.go);
//   - after the unlock, moves the tag's WarLink publishing, reads the cell
//     catalog again (CellsChanged: a Core that answers the owned map is sent
//     it when it moved) and, when the identity tag changed, moves the
//     identity's publishing and re-primes the monitor's state for the process.

package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"shingoedge/domain"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
)

// identityTagOf is the part-identity tag the monitor reads for a process: none
// when identity_none or no counter PLC is set, the override when typed, else
// CATID_0N derived from the counter tag.
func identityTagOf(p *processes.Process) string {
	if p == nil || p.IdentityNone || p.CounterPLCName == "" {
		return ""
	}
	if t := strings.TrimSpace(p.IdentityTagName); t != "" {
		return t
	}
	return deriveIdentityTag(p.CounterTagName)
}

// integerTagTypes are the WarLink tag types a counter may be: the poll reads
// every value as a JSON number and truncates it to an integer.
var integerTagTypes = map[string]bool{
	"SINT": true, "INT": true, "DINT": true, "LINT": true,
	"USINT": true, "UINT": true, "UDINT": true, "ULINT": true,
}

// EditProcessCounter writes a process's counter and part-identity
// configuration, moves its WarLink publishing, and re-primes the CATID monitor
// when the identity tag changed (the file comment has the rules). An edit that
// changes neither tag nor identity only writes the enabled flag.
func (e *Engine) EditProcessCounter(processID int64, edit domain.ProcessCounterEdit) error {
	edit.PLCName = strings.TrimSpace(edit.PLCName)
	edit.TagName = strings.TrimSpace(edit.TagName)
	edit.IdentityTagName = strings.TrimSpace(edit.IdentityTagName)

	// WarLink is asked before the door's lock: the type check is up to three
	// round trips, and the monitor fires the door on its only goroutine
	// (TestCounterEdit_AHungWarLinkNeverHoldsTheDoor). The refusals run first,
	// so a refused save makes no call, and again under the lock, beside the
	// writes, since a changeover may have opened meanwhile.
	pre, err := e.db.GetLiveProcess(processID)
	if err != nil {
		return err
	}
	if err := e.counterEditAllowed(pre, edit); err != nil {
		return err
	}
	if edit.PLCName != "" && edit.TagName != "" && (edit.PLCName != pre.CounterPLCName || edit.TagName != pre.CounterTagName) {
		if err := e.checkCounterTagType(edit.PLCName, edit.TagName); err != nil {
			return err
		}
	}

	e.cutoverMu.Lock()
	old, err := e.db.GetProcess(processID)
	if err == nil {
		err = e.counterEditAllowed(old, edit)
	}
	var was *counters.LineCounter
	if err == nil {
		was, err = e.db.ProductionCounter(processID)
	}
	if err != nil {
		e.cutoverMu.Unlock()
		return err
	}
	// The catch-up holds the new tag from the poll before the counter moves to
	// it, so no pass seeds it in between.
	seed := e.beginCatchUp(old, edit)
	err = e.db.SetProcessCounter(processID, edit.PLCName, edit.TagName, edit.Enabled, edit.IdentityTagName, edit.IdentityNone)
	seed(err == nil)
	e.cutoverMu.Unlock()
	if err != nil {
		return err
	}
	e.moveCounterPublishing(processID, was, edit.PLCName, edit.TagName)
	// The cell catalog reads the counter: read it again and send it to a Core
	// that answers the owned map (owned.go).
	e.CellsChanged()

	cur, err := e.db.GetProcess(processID)
	if err != nil {
		return err
	}
	if cur.CounterPLCName == old.CounterPLCName && identityTagOf(cur) == identityTagOf(old) {
		return nil // the monitor's arm, debounce and verify watch stand
	}
	e.republishIdentity(old, cur)
	if e.catidMon != nil {
		e.catidMon.reprime(processID)
	}
	return nil
}

// counterEditAllowed refuses an edit that moves the counter or the identity
// while a changeover is open, and a counter tag another process or a station
// counter counts on. Database reads only: the save runs it before WarLink's
// type check and again under cutoverMu.
func (e *Engine) counterEditAllowed(old *processes.Process, edit domain.ProcessCounterEdit) error {
	if old.CounterPLCName == edit.PLCName && old.CounterTagName == edit.TagName &&
		old.IdentityTagName == edit.IdentityTagName && old.IdentityNone == edit.IdentityNone {
		return nil
	}
	if co, err := e.db.GetActiveProcessChangeover(old.ID); err == nil && co != nil {
		return fmt.Errorf("%w: a changeover to %s is open", ErrChangeoverActive, co.ToStyleName)
	}
	if edit.PLCName == "" || edit.TagName == "" {
		return nil
	}
	// The station counters keep their own PLCs when the production counter
	// moves to another, unless it moves to an MES struct one of them reads:
	// the two would count the same strokes (stationTagFree's rule, met from
	// the other side).
	// PIN: TestProcessCounter_MovesPLCBesideItsStationCounters
	if edit.PLCName != old.CounterPLCName {
		lcs, err := e.db.ListLineCounters(old.ID)
		if err != nil {
			return err
		}
		for _, lc := range lcs {
			for _, tag := range lc.Tags() {
				if mes := inMESStruct(edit.PLCName, edit.TagName, lc.PLCName, tag); mes != "" {
					return fmt.Errorf("%w: station counter %s reads %s, a member of %s on PLC %s", errStationTagRead, lc.Name(), tag, mes, lc.PLCName)
				}
			}
		}
	}
	lc, err := e.db.LineCounterByTag(edit.PLCName, edit.TagName)
	switch {
	case err != nil:
		return err
	case lc == nil, lc.Point != 0 && lc.ProcessID == old.ID:
		return nil
	case lc.Point != 0:
		return fmt.Errorf("%s/%s is already the counter of another process (%s)", edit.PLCName, edit.TagName, e.processName(lc.ProcessID))
	}
	return fmt.Errorf("%w: %s/%s is station counter %d", errStationTagRead, edit.PLCName, edit.TagName, lc.ID)
}

// checkCounterTagType checks a counter tag is an integer. A tag WarLink lists
// with a type carries its declaration, and anything but an integer type is
// refused. A tag it does not list — a dotted member of a listed struct, which
// is how every production counter is named, since WarLink lists structs and
// not their members — or lists with no type (a configured but disabled member
// is listed with "type": null) is enabled and read, and accepted when the read
// is a whole number: the type is inferred from the read, not declared. A read
// that fails or is not whole is refused, and the publishing the check enabled
// is taken back. A REAL that happens to read whole is not caught. With no PLC
// manager (no WarLink at all) there is nothing to ask.
func (e *Engine) checkCounterTagType(plcName, tagName string) error {
	if e.plcMgr == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tags, err := e.plcMgr.FetchAllTags(ctx, plcName)
	if err != nil {
		return fmt.Errorf("WarLink did not answer for PLC %s, so the counter tag's type cannot be checked: %w", plcName, err)
	}
	for _, t := range tags {
		declared := strings.ToUpper(strings.TrimSpace(t.Type))
		if t.Name != tagName || declared == "" {
			continue
		}
		if integerTagTypes[declared] {
			return nil
		}
		return fmt.Errorf("%s is a %s tag in WarLink; a counter must be an integer tag (DINT)", tagName, t.Type)
	}
	already := e.plcMgr.IsTagPublished(plcName, tagName)
	if err := e.plcMgr.EnableTagPublishing(ctx, plcName, tagName); err != nil {
		return fmt.Errorf("WarLink does not declare %s on PLC %s and would not publish it, so it cannot be read: %w", tagName, plcName, err)
	}
	v, err := e.plcMgr.ReadTagDirect(ctx, plcName, tagName)
	if err == nil && !wholeNumber(v) {
		err = fmt.Errorf("%s on PLC %s reads %v; a counter must read a whole number", tagName, plcName, v)
	} else if err != nil {
		err = fmt.Errorf("WarLink does not declare %s on PLC %s and its read failed: %w", tagName, plcName, err)
	}
	if err != nil {
		e.unpublishTag(!already, plcName, tagName)
		return err
	}
	log.Printf("counter tag %s/%s: no type in WarLink's list; type inferred from the read (%v), not declared", plcName, tagName, v)
	return nil
}

// wholeNumber reports whether a tag read is an integer value: an integer type,
// or a float with no fractional part (every JSON number decodes as float64).
func wholeNumber(v any) bool {
	switch n := v.(type) {
	case int, int32, int64:
		return true
	case float32:
		return float64(n) == math.Trunc(float64(n))
	case float64:
		return !math.IsInf(n, 0) && !math.IsNaN(n) && n == math.Trunc(n)
	}
	return false
}

// republishIdentity moves WarLink's publishing from the process's old identity
// tag to its new one: the old is unpublished only when shingo enabled it, and
// the new is enabled, and marked shingo's, when WarLink is not already
// publishing it. Outside every lock: each call is an HTTP round trip.
func (e *Engine) republishIdentity(old, cur *processes.Process) {
	if e.plcMgr == nil {
		return
	}
	oldTag, newTag := identityTagOf(old), identityTagOf(cur)
	if old.IdentityWarlinkManaged && oldTag != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		if err := e.plcMgr.DisableTagPublishing(ctx, old.CounterPLCName, oldTag); err != nil {
			log.Printf("plc-catid: unpublish %s.%s for process %d: %v", old.CounterPLCName, oldTag, old.ID, err)
		}
		cancel()
	}
	managed := false
	if newTag != "" && !e.plcMgr.IsTagPublished(cur.CounterPLCName, newTag) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		if err := e.plcMgr.EnableTagPublishing(ctx, cur.CounterPLCName, newTag); err != nil {
			log.Printf("plc-catid: publish %s.%s for process %d: %v", cur.CounterPLCName, newTag, cur.ID, err)
		} else {
			managed = true
		}
		cancel()
	}
	if err := e.db.SetProcessIdentityManaged(cur.ID, managed); err != nil {
		log.Printf("plc-catid: record identity publishing for process %d: %v", cur.ID, err)
	}
}

// moveCounterPublishing moves WarLink's publishing to the tag the process's
// production counter now reads from the one it read (was, nil for a counter
// just made), which is unpublished only when shingo enabled it. Outside every
// lock: each call is an HTTP round trip.
func (e *Engine) moveCounterPublishing(processID int64, was *counters.LineCounter, plcName, tagName string) {
	if was != nil && was.PLCName == plcName && was.TagName == tagName {
		return
	}
	if was != nil && was.TagName != "" {
		e.unpublishTag(was.WarlinkManaged, was.PLCName, was.TagName)
	}
	e.publishCounter(processID)
}

// publishCounter enables WarLink's publishing of the tag the process's
// production counter reads, and records it as shingo's, when WarLink is not
// already publishing it. A counter that names no tag has none.
func (e *Engine) publishCounter(processID int64) {
	c, err := e.db.ProductionCounter(processID)
	if err != nil {
		log.Printf("warlink: read process %d's counter: %v", processID, err)
		return
	}
	if e.plcMgr == nil || c == nil || c.PLCName == "" || c.TagName == "" || e.plcMgr.IsTagPublished(c.PLCName, c.TagName) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := e.plcMgr.EnableTagPublishing(ctx, c.PLCName, c.TagName); err != nil {
		log.Printf("warlink: publish %s/%s for process %d's counter: %v", c.PLCName, c.TagName, processID, err)
		return
	}
	if err := e.db.SetLineCounterManaged(c.ID, false, true); err != nil {
		log.Printf("warlink: record %s/%s's publishing for process %d: %v", c.PLCName, c.TagName, processID, err)
	}
}

// unpublishProcessTags drops WarLink publishing shingo enabled for a process
// being deleted: its counter tag's and its identity tag's.
func (e *Engine) unpublishProcessTags(p *processes.Process) {
	if e.plcMgr == nil || p == nil {
		return
	}
	if c, err := e.db.ProductionCounter(p.ID); err == nil && c != nil && c.TagName != "" {
		e.unpublishTag(c.WarlinkManaged, c.PLCName, c.TagName)
	}
	if tag := identityTagOf(p); tag != "" && p.IdentityWarlinkManaged {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := e.plcMgr.DisableTagPublishing(ctx, p.CounterPLCName, tag); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("plc-catid: unpublish %s.%s for deleted process %d: %v", p.CounterPLCName, tag, p.ID, err)
		}
	}
}
