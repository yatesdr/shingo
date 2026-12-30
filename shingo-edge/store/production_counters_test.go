package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// production_counters_test.go — a process's production counter: its one row,
// what a move does to it, and the two lists it is in (the poll's and the cell
// catalog).

// production is the process's production counter, which it must have.
func production(t *testing.T, db *DB, processID int64) counters.LineCounter {
	t.Helper()
	c, err := db.ProductionCounter(processID)
	testutil.MustNoErr(t, err, "the production counter")
	if c == nil {
		t.Fatalf("process %d has no production counter", processID)
	}
	return *c
}

// readProduction writes a read of a production counter, of parts or not.
func readProduction(t *testing.T, db *DB, c counters.LineCounter, count int64, at time.Time, parts bool, ref stationlog.Ref) {
	t.Helper()
	wrote, err := counters.UpdateLineCounterRead(db.DB, c.ID, c.PLCName, c.TagName, false, count, at, parts, ref)
	testutil.MustNoErr(t, err, "the read")
	if !wrote {
		t.Fatalf("the read of %s/%s was not written", c.PLCName, c.TagName)
	}
}

// TestProductionCounter_AMoveKeepsItsNumberAndLosesItsReading: a process has
// one production counter, made unread with its first tag. Another tag or
// another PLC leaves it its number, which the log knows it by, and unread; a
// save that moves nothing keeps its reading and its publishing; blank names
// keep the number for the tag it is given next, which starts unread.
func TestProductionCounter_AMoveKeepsItsNumberAndLosesItsReading(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	bare, err := db.CreateProcess("BARE", "", "", "", false)
	testutil.MustNoErr(t, err, "a process that names no counter")
	if c, err := db.ProductionCounter(bare); err != nil || c != nil {
		t.Errorf("a process that names no counter has %+v (%v), want none", c, err)
	}

	pid, err := db.CreateProcess("P", "", "PLC1", "COUNTER_A", true)
	testutil.MustNoErr(t, err, "create")
	first := production(t, db, pid)
	if first.PLCName != "PLC1" || first.TagName != "COUNTER_A" || first.Point == 0 || first.LastCount != 0 || first.LastPollAt != nil {
		t.Fatalf("the new counter is %+v, want PLC1/COUNTER_A, numbered and unread", first)
	}
	set := func(plcName, tagName string) counters.LineCounter {
		t.Helper()
		testutil.MustNoErr(t, db.SetProcessCounter(pid, plcName, tagName, true, "", false), "save the counter")
		return production(t, db, pid)
	}
	read := func() {
		t.Helper()
		readProduction(t, db, production(t, db, pid), 42, time.Now(), true, stationlog.Ref{Era: 1, ID: 1})
		testutil.MustNoErr(t, db.SetLineCounterManaged(first.ID, false, true), "publishing is shingo's")
	}

	read()
	if got := set("PLC1", "COUNTER_A"); got.LastCount != 42 || got.LastPollAt == nil || !got.WarlinkManaged || got.Point != first.Point {
		t.Errorf("after a save that moves nothing the counter is %+v, want it as it was read", got)
	}
	for _, to := range [][2]string{{"PLC1", "COUNTER_B"}, {"PLC2", "COUNTER_B"}, {"", ""}, {"PLC2", "COUNTER_B"}} {
		read()
		got := set(to[0], to[1])
		if got.ID != first.ID || got.Point != first.Point {
			t.Errorf("moved to %q/%q the counter is row %d, number %d, want %d and %d", to[0], to[1], got.ID, got.Point, first.ID, first.Point)
		}
		if got.PLCName != to[0] || got.TagName != to[1] || got.LastCount != 0 || got.LastPollAt != nil || got.WarlinkManaged {
			t.Errorf("moved to %q/%q the counter is %+v, want it there and unread", to[0], to[1], got)
		}
		if to[0] == "" {
			testutil.MustNoErr(t, db.SetProcessCounter(pid, "PLC1", "COUNTER_A", true, "", false), "a tag to be read on")
		}
	}
}

// TestProductionCounter_ACreateOnATakenTagIsRefused: one tag is one line's
// strokes, so a process made on a tag another counts on, at its line or at a
// station, is refused whole, and a process has one production counter. A
// deleted process's tag is free, and the counter made on it is a new one,
// unread: the strokes since the old one's last read are nobody's.
func TestProductionCounter_ACreateOnATakenTagIsRefused(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("P", "", "PLC", "COUNTER", true)
	testutil.MustNoErr(t, err, "create")
	old := production(t, db, pid)
	readProduction(t, db, old, 42, time.Now(), true, stationlog.Ref{Era: 1, ID: 1})

	if id, err := db.CreateProcess("Q", "", "PLC", "COUNTER", true); !errors.Is(err, counters.ErrTaken) {
		t.Errorf("a process made on a taken tag is %d, %v; want %v", id, err, counters.ErrTaken)
	}
	_, err = db.CreateLineCounter(pid, "load station", "PLC", "STATION", "HAND_2")
	testutil.MustNoErr(t, err, "a station counter")
	if id, err := db.CreateProcess("Q", "", "PLC", "HAND_2", true); !errors.Is(err, counters.ErrTaken) {
		t.Errorf("a process made on a station counter's tag is %d, %v; want %v", id, err, counters.ErrTaken)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM processes WHERE name = 'Q'`); n != 0 {
		t.Errorf("the refused create left %d processes named Q", n)
	}

	if _, err := db.Exec(`INSERT INTO line_counters (process_id, plc_name, tag_name, point) VALUES (?, 'PLC-2', 'C', 99)`, pid); err == nil {
		t.Error("a process took a second production counter")
	}

	testutil.MustNoErr(t, db.DeleteProcess(pid), "delete the process")
	again, err := db.CreateProcess("P", "", "PLC", "COUNTER", true)
	testutil.MustNoErr(t, err, "the process made again")
	if got := production(t, db, again); got.Point == old.Point || got.LastPollAt != nil || got.LastCount != 0 {
		t.Errorf("made again on the deleted one's tag the counter is %+v, want a new number and unread", got)
	}
}

// TestProductionCounter_WhatThePollReads: the poll reads a process's counters
// while it has a running style and its count is switched on, the production
// counter before the stations', each under the running style; a process with no
// production counter's tag is not polled, its stations included.
func TestProductionCounter_WhatThePollReads(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid := seedProcessStyle(t, db, "P", "S")
	station, err := db.CreateLineCounter(pid, "WELD", "PLC0", "CLICKS", "")
	testutil.MustNoErr(t, err, "a station counter")
	polled := func(when string, want ...int64) {
		t.Helper()
		list, err := db.ListPolledLineCounters()
		testutil.MustNoErr(t, err, "the poll's list")
		var got []int64
		for _, c := range list {
			got = append(got, c.ID)
			if c.StyleID != sid || c.ProcessID != pid {
				t.Errorf("%s: counter %d is polled under style %d of process %d, want %d of %d", when, c.ID, c.StyleID, c.ProcessID, sid, pid)
			}
		}
		if len(got) != len(want) || (len(want) == 2 && (got[0] != want[0] || got[1] != want[1])) {
			t.Errorf("%s: the poll reads %v, want %v", when, got, want)
		}
	}
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &sid), "a running style")
	polled("no production counter")
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "PLC1", "T1", true, "", false), "a production counter")
	made := production(t, db, pid)
	polled("running", made.ID, station)
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "PLC1", "T1", false, "", false), "switch it off")
	polled("switched off")
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "PLC1", "T1", true, "", false), "switch it on")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, nil), "clear the style")
	polled("no running style")
}

// TestCatalog_KeepsADisabledCounter: a process whose counter is switched off is
// still a cell Core shows, under its running style, and so is one that runs no
// style, under none; one that names no tag, or is deleted, is not.
func TestCatalog_KeepsADisabledCounter(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	never, _ := seedProcessStyle(t, db, "NEVER RAN", "RUN")
	testutil.MustNoErr(t, db.SetProcessCounter(never, "plc", "TAG_N", true, "", false), "counter of the one that never ran")
	pid, style := seedProcessStyle(t, db, "CELL", "RUN")
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "plc", "TAG_A", false, "", false), "counter off")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &style), "run it")
	seedProcessStyle(t, db, "NO COUNTER", "RUN")
	gone, err := db.CreateProcess("GONE", "", "plc", "TAG_B", true)
	testutil.MustNoErr(t, err, "a process to delete")
	testutil.MustNoErr(t, db.DeleteProcess(gone), "delete it")

	made, err := db.ListProductionCounters()
	testutil.MustNoErr(t, err, "catalog")
	var got []string
	for _, c := range made {
		got = append(got, fmt.Sprintf("process %d %s style %d", c.ProcessID, c.TagName, c.StyleID))
	}
	want := []string{fmt.Sprintf("process %d TAG_N style 0", never), fmt.Sprintf("process %d TAG_A style %d", pid, style)}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("catalog = %q, want %q", got, want)
	}
}
