//go:build sim

package simwarlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sort"
	"time"

	"shingo/protocol/clock"
	"shingoedge/config"
)

// kept.go: the fake PLC outliving its Edge, as a plant's PLC does. A kept
// fake writes its whole state to a file on every change (a tick, a write), so
// any value the Edge has read is in the file, and a fake booted on that file
// has counted, at its boot, the ticks each line made while the Edge was down
// (keptLine.owed). The Edge's first read after a restart is then the strokes
// made across the stop, a catch-up (plc.CatchUpStart), and not a reset to 0.

// Unreadable makes the published tag it is written on unreadable (true) or
// readable again (false): the poll reads the tag with an error and no value,
// and a direct read fails, while its line counts on, so the Edge's counted
// poll opens a read_failed stop on a PLC that stays connected. A type of its
// own, like PauseLoading, so no ordinary bool write (a curtain) can do it.
// PIN: TestFakeUnreadable_ATagErrorsWhileItsLineCounts
type Unreadable bool

// unreadableError is the error an unreadable tag carries. It names none of
// the connection errors (plc.isConnectionLevelTagError), so the PLC stays
// connected.
const unreadableError = "simwarlink: tag unreadable (POST /api/sim/unreadable)"

// setUnreadable makes a tag the PLC publishes unreadable, or readable again.
// A tag it does not publish is refused, so a misspelt name is not kept.
func (f *FakeClient) setUnreadable(plcName, tagName string, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.keepLocked()
	if !on {
		delete(f.unreadable[plcName], tagName)
		return nil
	}
	_, counter := f.vals[plcName][tagName]
	_, curtain := f.bools[plcName][tagName]
	_, ident := f.idents[plcName][tagName]
	if !counter && !curtain && !ident {
		return fmt.Errorf("simwarlink: %s.%s is not a tag the PLC publishes", plcName, tagName)
	}
	if f.unreadable[plcName] == nil {
		f.unreadable[plcName] = make(map[string]bool)
	}
	f.unreadable[plcName][tagName] = true
	return nil
}

// tickRecord is when a line last ticked by the wall clock and at what pace,
// which a kept fake keeps so a boot can count the ticks owed since.
type tickRecord struct {
	at      time.Time     // wall time of the line's last tick; zero before its first
	pace    time.Duration // wall time between its last two ticks; 0 before a second
	cycling bool          // the last tick cycled: the readiness gate let the machine run
	here    bool          // a tick ran in this process, so the next one measures the pace
}

// ticked records a tick at now. The pace is measured between two ticks of
// this process only: a boot's first tick after the owed ones keeps the pace
// kept in the file.
func (r *tickRecord) ticked(now time.Time, cycles bool) {
	if r.here {
		r.pace = now.Sub(r.at)
	}
	r.at, r.cycling, r.here = now, cycles, true
}

// keptState is a kept fake's file.
type keptState struct {
	Lines      []keptLine                  `json:"lines"`
	Bools      map[string]map[string]bool  `json:"bools,omitempty"`
	Idents     map[string]map[string]int64 `json:"idents,omitempty"`
	Overrun    map[string]bool             `json:"overrun,omitempty"`
	Enabled    map[string]map[string]bool  `json:"enabled,omitempty"`
	Unreadable map[string]map[string]bool  `json:"unreadable,omitempty"`
}

// keptLine is one process's line as the file keeps it, by its PLC and counter
// tag; depth and per are the config's at the boot.
type keptLine struct {
	PLC      string          `json:"plc"`
	Tag      string          `json:"tag"`
	Identity int64           `json:"identity"`
	Counter  int64           `json:"counter"`
	Station  int64           `json:"station"`
	InFlight int             `json:"in_flight"`
	Loads    map[int64]int64 `json:"loads"`
	ChangeTo *int64          `json:"change_to,omitempty"`
	Paused   bool            `json:"paused"`
	Slot     int             `json:"slot"`
	Held     [MESSlots]Slot  `json:"held"`
	TickedAt time.Time       `json:"ticked_at"`
	Pace     time.Duration   `json:"pace"`
	Cycling  bool            `json:"cycling"`
}

// owed is how many ticks the line made while no fake ran it, by now: one a
// pace since its last tick, none when it was stalled at its last tick (a
// machine the readiness gate stopped stands until an Edge lets it run) or
// its pace was never measured.
func (k keptLine) owed(now time.Time) int {
	if !k.Cycling || k.Pace <= 0 || k.TickedAt.IsZero() || !now.After(k.TickedAt) {
		return 0
	}
	return int(now.Sub(k.TickedAt) / k.Pace)
}

// NewKeptFakeClient is NewFakeClient kept in the file at path (beside the
// Edge's database, in its volume): it boots on the state the file holds, with
// the ticks owed since counted, and keeps every change there.
// PIN: TestFakeKept_ACounterCountsOnAcrossAnEdgeStop
func NewKeptFakeClient(ctx context.Context, cfg config.SimConfig, clk clock.Clock, path string) *FakeClient {
	return newKeptFakeClient(ctx, cfg, clk, path, time.Now)
}

func newKeptFakeClient(ctx context.Context, cfg config.SimConfig, clk clock.Clock, path string, wall func() time.Time) *FakeClient {
	f, procs := newFake(cfg, clk, wall)
	f.mu.Lock()
	f.keptAt = path
	f.restoreLocked()
	f.keepLocked()
	f.mu.Unlock()
	f.start(ctx, cfg, procs)
	return f
}

// restoreLocked boots the fake on its file: each configured line the file
// keeps, with the ticks it owes, and the switches. A missing file is a fresh
// PLC; one that does not read is logged and is a fresh PLC too. Caller holds
// f.mu.
func (f *FakeClient) restoreLocked() {
	raw, err := os.ReadFile(f.keptAt)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var st keptState
	if err == nil {
		err = json.Unmarshal(raw, &st)
	}
	if err != nil {
		log.Printf("simwarlink: the kept PLC %s does not read (%v): starting fresh", f.keptAt, err)
		return
	}
	now := f.wall()
	for _, k := range st.Lines {
		pl, err := f.countingOn(k.PLC, k.Tag)
		if err != nil {
			continue // a process the config no longer has
		}
		l := pl.line
		l.identity, l.counter, l.station, l.inFlight = k.Identity, k.Counter, k.Station, k.InFlight
		l.loads, l.changeTo, l.paused, l.slot, l.held = k.Loads, k.ChangeTo, k.Paused, k.Slot, k.Held
		if l.loads == nil {
			l.loads = make(map[int64]int64)
		}
		owed := k.owed(now)
		for range owed {
			l.Tick()
		}
		pl.ticks = tickRecord{at: k.TickedAt.Add(time.Duration(owed) * k.Pace), pace: k.Pace, cycling: k.Cycling}
		if owed > 0 {
			log.Printf("simwarlink: %s.%s counted %d ticks while the Edge was down", k.PLC, k.Tag, owed)
		}
	}
	mergeKept(f.bools, st.Bools)
	mergeKept(f.idents, st.Idents)
	mergeKept(f.enabled, st.Enabled)
	mergeKept(f.unreadable, st.Unreadable)
	for plcName, on := range st.Overrun {
		if on && f.vals[plcName] != nil {
			f.overrun[plcName] = true
		}
	}
	for _, pls := range f.lines {
		for _, pl := range pls {
			f.publish(pl)
		}
	}
	f.plcs = f.plcs[:0]
	for plcName := range f.vals {
		f.plcs = append(f.plcs, plcName)
	}
	for plcName := range f.bools {
		if f.vals[plcName] == nil {
			f.plcs = append(f.plcs, plcName)
		}
	}
	for plcName := range f.idents {
		if f.vals[plcName] == nil && f.bools[plcName] == nil {
			f.plcs = append(f.plcs, plcName)
		}
	}
	sort.Strings(f.plcs)
}

// mergeKept copies a kept per-PLC map into the fake's.
func mergeKept[V any](into, from map[string]map[string]V) {
	for plcName, tags := range from {
		if into[plcName] == nil {
			into[plcName] = make(map[string]V, len(tags))
		}
		for tag, v := range tags {
			into[plcName][tag] = v
		}
	}
}

// keepLocked writes the fake's state to its file, through a temporary file
// and a rename so a stop mid-write leaves the last whole state. A fake that is
// not kept writes nothing. A failure is logged once, until it clears. Caller
// holds f.mu.
func (f *FakeClient) keepLocked() {
	if f.keptAt == "" {
		return
	}
	st := keptState{Bools: f.bools, Idents: f.idents, Overrun: f.overrun, Enabled: f.enabled, Unreadable: f.unreadable}
	for _, pls := range f.lines {
		for _, pl := range pls {
			l := pl.line
			st.Lines = append(st.Lines, keptLine{PLC: pl.plcName, Tag: pl.counterTag,
				Identity: l.identity, Counter: l.counter, Station: l.station, InFlight: l.inFlight,
				Loads: l.loads, ChangeTo: l.changeTo, Paused: l.paused, Slot: l.slot, Held: l.held,
				TickedAt: pl.ticks.at, Pace: pl.ticks.pace, Cycling: pl.ticks.cycling})
		}
	}
	raw, err := json.Marshal(st)
	if err == nil {
		tmp := f.keptAt + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o644); err == nil {
			err = os.Rename(tmp, f.keptAt)
		}
	}
	switch {
	case err != nil && err.Error() != f.keepErr:
		f.keepErr = err.Error()
		log.Printf("simwarlink: keeping the PLC in %s: %v", f.keptAt, err)
	case err == nil && f.keepErr != "":
		f.keepErr = ""
		log.Printf("simwarlink: keeping the PLC in %s again", f.keptAt)
	}
}
