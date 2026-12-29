// station_counters_test.go — the station counters' save rules, their WarLink
// publishing, and the rules for counting a position at one.
package engine

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/plc"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// stationRig is counterRig (a wired process, a recording WarLink) whose
// WarLink also lists two station tags as DINT.
func stationRig(t *testing.T) (*Engine, int64, int64, *recordingWarlink) {
	t.Helper()
	eng, _, pid, style, wl := counterRig(t)
	wl.tags = append(wl.tags,
		plc.WarlinkTagInfo{Name: "Sta010.Prod_Tool_1_CNT.ACC", Type: "DINT"},
		plc.WarlinkTagInfo{Name: "Sta020.Prod_Tool_1_CNT.ACC", Type: "DINT"})
	return eng, pid, style, wl
}

func refusedSentence(t *testing.T, err error) string {
	t.Helper()
	var r *StationCounterRefused
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a StationCounterRefused", err)
	}
	return r.Sentence
}

// TestStationCounterSave_RefusesWithoutAWiredCounter: a station counter reads
// beside the cell's production counter; a process with none is refused.
func TestStationCounterSave_RefusesWithoutAWiredCounter(t *testing.T) {
	t.Parallel()
	eng, _, _, _ := stationRig(t)
	other, err := eng.db.CreateProcess("UNWIRED", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	_, err = eng.CreateStationCounter(other, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "no production counter wired") {
		t.Errorf("refusal = %q", s)
	}
}

// TestStationCounterSave_RefusesATagAnotherCounterReads: the process's own
// counter tag (a member of its MES struct), another process's counter tag, or
// another station counter's, is refused.
func TestStationCounterSave_RefusesATagAnotherCounterReads(t *testing.T) {
	t.Parallel()
	eng, pid, _, _ := stationRig(t)
	_, err := eng.CreateStationCounter(pid, "", "", "MES_Cell.Prod_Counter_01", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "MES struct") {
		t.Errorf("the process's own production tag: %q", s)
	}
	other, err := eng.db.CreateProcess("OTHER", "", "plc", "MES_Other.Prod_Counter_01", true)
	testutil.MustNoErr(t, err, "another process")
	testutil.MustNoErr(t, eng.db.SetProcessCounter(other, "plc", "MES_Other.Prod_Counter_01", false, "", false), "switched off, it still has its tag")
	_, err = eng.CreateStationCounter(pid, "", "", "MES_Other.Prod_Counter_01", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "read by a production counter") {
		t.Errorf("another process's production tag: %q", s)
	}
	_, err = eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "first station counter")
	_, err = eng.CreateStationCounter(pid, "second station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "already station counter") {
		t.Errorf("another station counter's tag: %q", s)
	}
}

// TestStationCounterSave_RealTagRefused: a tag WarLink declares REAL would
// charge truncated differences; refused, and its publishing is not left on.
func TestStationCounterSave_RealTagRefused(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	wl.tags = append(wl.tags, plc.WarlinkTagInfo{Name: "Sta010.Dwell_Time", Type: "REAL"})
	_, err := eng.CreateStationCounter(pid, "", "", "Sta010.Dwell_Time", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "REAL") {
		t.Errorf("refusal = %q, want the declared type named", s)
	}
	if got := strings.Join(wl.toggles(), ","); strings.Contains(got, "on plc.Sta010.Dwell_Time") &&
		!strings.Contains(got, "off plc.Sta010.Dwell_Time") {
		t.Errorf("toggles = %s: the refused tag was left published", got)
	}
}

// TestStationCounter_ManagedLifecycle: the Edge publishes a tag WarLink was not
// publishing and records it as its own; a rename keeps the counter's deepest
// run-out; a re-point publishes the new tag, unpublishes the old, re-seeds and
// starts the run-out again; a delete unpublishes.
func TestStationCounter_ManagedLifecycle(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "create")
	if !lc.WarlinkManaged || lc.LastPollAt != nil || lc.PLCName != "plc" {
		t.Fatalf("created = %+v, want managed, unread, on the process's PLC", lc)
	}
	testutil.MustNoErr(t, counters.SetDeepestRunOut(eng.db.DB, lc.ID, 31), "a run-out")
	testutil.MustNoErr(t, eng.UpdateStationCounter(lc.ID, "load", "", "", nil), "rename")
	got, err := eng.db.GetLineCounter(lc.ID)
	testutil.MustNoErr(t, err, "read")
	if got.Label != "load" || got.DeepestRunOut != 31 {
		t.Errorf("renamed = %+v, want its deepest run-out kept at 31", got)
	}
	testutil.MustNoErr(t, eng.UpdateStationCounter(lc.ID, "load station", "", "Sta020.Prod_Tool_1_CNT.ACC", nil), "re-point")
	got, err = eng.db.GetLineCounter(lc.ID)
	testutil.MustNoErr(t, err, "read")
	if got.TagName != "Sta020.Prod_Tool_1_CNT.ACC" || got.LastPollAt != nil || !got.WarlinkManaged || got.DeepestRunOut != 0 {
		t.Errorf("re-pointed = %+v, want the new tag, unread, managed, with no run-out yet", got)
	}
	testutil.MustNoErr(t, eng.DeleteStationCounter(lc.ID), "delete")
	toggles := strings.Join(wl.toggles(), ",")
	for _, want := range []string{"on plc.Sta010.Prod_Tool_1_CNT.ACC", "on plc.Sta020.Prod_Tool_1_CNT.ACC",
		"off plc.Sta010.Prod_Tool_1_CNT.ACC", "off plc.Sta020.Prod_Tool_1_CNT.ACC"} {
		if !strings.Contains(toggles, want) {
			t.Errorf("toggles = %s, want %q", toggles, want)
		}
	}
}

// TestStationCounter_SecondTag: a counter reads a second tag (one fixture
// per hand): the same tag twice is refused, as is a second tag another
// counter or the production counter would read; each tag is published and
// recorded as the Edge's; an update that removes the second tag unpublishes
// it and leaves the first counting (its reading kept); an update that leaves
// tag_name_2 out keeps it; a delete unpublishes both.
func TestStationCounter_SecondTag(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	const lh, rh = "Sta020_Fix1_T1.Prod_Tool_1_CNT.ACC", "Sta020_Fix2_T1.Prod_Tool_1_CNT.ACC"
	wl.tags = append(wl.tags, plc.WarlinkTagInfo{Name: lh, Type: "DINT"}, plc.WarlinkTagInfo{Name: rh, Type: "DINT"})
	_, err := eng.CreateStationCounter(pid, "op 20", "", lh, strings.ToLower(lh))
	if s := refusedSentence(t, err); !strings.Contains(s, "already the counter's first tag") {
		t.Errorf("the same tag twice: %q", s)
	}
	lc, err := eng.CreateStationCounter(pid, "op 20", "", lh, rh)
	testutil.MustNoErr(t, err, "create with two tags")
	if lc.TagName != lh || lc.TagName2 != rh || !lc.WarlinkManaged || !lc.WarlinkManaged2 || lc.LastPollAt2 != nil {
		t.Fatalf("created = %+v, want both tags, each managed, the second unread", lc)
	}
	_, err = eng.CreateStationCounter(pid, "op 20 again", "", "Sta010.Prod_Tool_1_CNT.ACC", rh)
	if s := refusedSentence(t, err); !strings.Contains(s, "already station counter") {
		t.Errorf("another counter's second tag: %q", s)
	}
	err = eng.EditProcessCounter(pid, domain.ProcessCounterEdit{PLCName: "plc", TagName: rh, Enabled: true})
	if !errors.Is(err, errStationTagRead) {
		t.Errorf("the production counter on a second tag: %v, want refused", err)
	}

	_, err = counters.UpdateLineCounterRead(eng.db.DB, lc.ID, "plc", lh, false, 40, time.Now(), false, stationlog.Ref{})
	testutil.MustNoErr(t, err, "the first tag's read")
	none := ""
	testutil.MustNoErr(t, eng.UpdateStationCounter(lc.ID, "op 20", "", lh, &none), "remove the second tag")
	got, err := eng.db.GetLineCounter(lc.ID)
	testutil.MustNoErr(t, err, "read")
	if got.TagName2 != "" || got.WarlinkManaged2 || got.LastCount != 40 || got.LastPollAt == nil || !got.WarlinkManaged {
		t.Errorf("after removing the second tag = %+v, want it gone and the first still read at 40, managed", got)
	}
	if toggles := strings.Join(wl.toggles(), ","); !strings.Contains(toggles, "off plc."+rh) ||
		strings.Contains(toggles, "off plc."+lh) {
		t.Errorf("toggles = %s, want only the second tag unpublished", toggles)
	}

	second := rh
	testutil.MustNoErr(t, eng.UpdateStationCounter(lc.ID, "op 20", "", "", &second), "add it back, the first kept")
	testutil.MustNoErr(t, eng.UpdateStationCounter(lc.ID, "op 20 load", "", "", nil), "rename, tag_name_2 left out")
	got, err = eng.db.GetLineCounter(lc.ID)
	testutil.MustNoErr(t, err, "read")
	if got.Label != "op 20 load" || got.TagName != lh || got.LastCount != 40 || got.TagName2 != rh ||
		!got.WarlinkManaged2 || got.LastPollAt2 != nil {
		t.Errorf("after adding it back and a rename = %+v, want both tags, the first's reading kept, the second unread", got)
	}

	testutil.MustNoErr(t, eng.DeleteStationCounter(lc.ID), "delete")
	toggles := strings.Join(wl.toggles(), ",")
	if strings.Count(toggles, "off plc."+rh) != 2 || !strings.Contains(toggles, "off plc."+lh) {
		t.Errorf("toggles = %s, want both tags unpublished at the delete", toggles)
	}
}

// TestStationCounter_RefusesAMemberOfTheProcessMESStruct: the process's own
// MES struct holds its counter slots and their identities; a sibling slot
// saved as a station counter would count the cell's strokes a second time.
// Any member of it is refused, on create and on a re-point (Logix names are
// case-insensitive); a station's own struct is not.
func TestStationCounter_RefusesAMemberOfTheProcessMESStruct(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	wl.tags = append(wl.tags,
		plc.WarlinkTagInfo{Name: "MES_Cell.Prod_Counter_02", Type: "DINT"},
		plc.WarlinkTagInfo{Name: "MES_Cell.CATID_03", Type: "DINT"})
	_, err := eng.CreateStationCounter(pid, "sibling slot", "", "MES_Cell.Prod_Counter_02", "")
	if s := refusedSentence(t, err); !strings.Contains(s, "MES_Cell") {
		t.Errorf("refusal = %q, want the struct named", s)
	}
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "a station's own struct")
	err = eng.UpdateStationCounter(lc.ID, "load station", "", "mes_cell.CATID_03", nil)
	if s := refusedSentence(t, err); !strings.Contains(s, "MES_Cell") {
		t.Errorf("re-point refusal = %q, want the struct named", s)
	}
}

// TestProcessCounter_RefusesAStationCountersTag: the process-counter save
// refuses a tag a station counter reads.
func TestProcessCounter_RefusesAStationCountersTag(t *testing.T) {
	t.Parallel()
	eng, pid, _, _ := stationRig(t)
	_, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	err = eng.EditProcessCounter(pid, domain.ProcessCounterEdit{PLCName: "plc", TagName: "Sta010.Prod_Tool_1_CNT.ACC", Enabled: true})
	if !errors.Is(err, errStationTagRead) {
		t.Errorf("err = %v, want the station counter's tag refused", err)
	}
}

// bindRig adds a position at core claimed by style in role/mode (naming
// partner), returning the node id.
func bindNode(t *testing.T, eng *Engine, pid, style int64, core string, role protocol.ClaimRole, mode protocol.SwapMode, partner string) int64 {
	t.Helper()
	nodeID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: core, Code: core, Name: core, Enabled: true})
	testutil.MustNoErr(t, err, "node "+core)
	if role == "" {
		return nodeID
	}
	in := processes.NodeClaimInput{StyleID: style, CoreNodeName: core, Role: role, SwapMode: mode, PayloadCode: "PART-B",
		UOPCapacity: 50, InboundSource: "SRC", PairedCoreNode: partner, OutboundDestination: "DST-GROUP"}
	if mode == protocol.SwapModeManualSwap {
		in.AutoConfirm = true
		in.OutboundDestination = "DEST"
	}
	_, err = upsertClaimRetiredMode(eng.db, in)
	testutil.MustNoErr(t, err, "claim "+core)
	return nodeID
}

// TestBind_Refusals: a position counted at a station must be a consume
// position some live style claims, under no live style a loader, a produce
// claim or an A/B pair; and the counter must be its own process's.
func TestBind_Refusals(t *testing.T) {
	t.Parallel()
	eng, pid, style, _ := stationRig(t)
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	other, err := eng.db.CreateStyle("ALT", "", pid)
	testutil.MustNoErr(t, err, "second style")
	ok := bindNode(t, eng, pid, style, "B-OK", "consume", "simple", "")
	produceElsewhere := bindNode(t, eng, pid, style, "B-PROD", "consume", "simple", "")
	_, err = upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: other, CoreNodeName: "B-PROD", Role: "produce",
		SwapMode: "simple", PayloadCode: "PART-B", UOPCapacity: 50, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "produce under another live style")
	loader := bindNode(t, eng, pid, style, "B-LOAD", "consume", protocol.SwapModeManualSwap, "")
	pair := bindNode(t, eng, pid, style, "B-PAIR", "consume", "sequential", "B-PARTNER")
	unclaimed := bindNode(t, eng, pid, style, "B-NONE", "", "", "")

	// The station card's dry run reads the whole line at once, and must say
	// for each position what binding it says.
	verdicts, err := eng.StationCountables(pid)
	testutil.MustNoErr(t, err, "the dry run")
	testutil.MustNoErr(t, verdicts[ok], "the dry run on a consume position")
	testutil.MustNoErr(t, eng.SetCountedAt(ok, &lc.ID), "a consume position")
	for name, c := range map[string]struct {
		node int64
		want string
	}{
		"produce under another live style": {produceElsewhere, "produces under ALT"},
		"a loader":                         {loader, "is a loader"},
		"an A/B pair":                      {pair, "half of an A/B pair"},
		"claimed by no live style":         {unclaimed, "no live style consumes"},
	} {
		err := eng.SetCountedAt(c.node, &lc.ID)
		s := refusedSentence(t, err)
		if !strings.Contains(s, c.want) {
			t.Errorf("%s: %q, want %q", name, s, c.want)
		}
		if dry := refusedSentence(t, verdicts[c.node]); dry != s {
			t.Errorf("%s: the dry run says %q, the binding %q", name, dry, s)
		}
	}
	otherProc, err := eng.db.CreateProcess("OTHER", "", "plc", "MES_Other.Prod_Counter_01", true)
	testutil.MustNoErr(t, err, "another process")
	foreign := bindNode(t, eng, otherProc, style, "F-1", "", "", "")
	if s := refusedSentence(t, eng.SetCountedAt(foreign, &lc.ID)); !strings.Contains(s, "not a counter of") {
		t.Errorf("another process's position: %q", s)
	}
	testutil.MustNoErr(t, eng.SetCountedAt(ok, nil), "back to the production counter")
	node, err := eng.db.GetProcessNode(ok)
	testutil.MustNoErr(t, err, "node")
	if node.LineCounterID != nil {
		t.Errorf("unbound node still counted at %d", *node.LineCounterID)
	}
}

// TestBind_LogsTheTransition: a binding moves the parts already in the line
// between the cart and the counter to the other counter; it says so.
func TestBind_LogsTheTransition(t *testing.T) {
	t.Parallel()
	eng, pid, style, _ := stationRig(t)
	var mu sync.Mutex
	var lines []string
	eng.logFn = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	n := bindNode(t, eng, pid, style, "T-1", "consume", "simple", "")
	testutil.MustNoErr(t, eng.SetCountedAt(n, &lc.ID), "bind")
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, l := range lines {
		if strings.Contains(l, "T-1 moves from the production counter to station counter") {
			found = true
		}
	}
	if !found {
		t.Errorf("log = %q, want the transition named", lines)
	}
}

// TestProcessDelete_DeletesItsStationCountersAndFreesTheirTags: a deleted
// process takes its station counters with it, unpublishes the tags the Edge
// published, and leaves the tag free for another process. Before, the rows
// stayed and the tag was refused everywhere for good.
func TestProcessDelete_DeletesItsStationCountersAndFreesTheirTags(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	testutil.MustNoErr(t, eng.DeleteProcess(pid), "delete the process")
	if got, err := eng.db.GetLineCounter(lc.ID); err != nil || got != nil {
		t.Fatalf("station counter after its process's delete = %+v (%v), want gone", got, err)
	}
	if toggles := strings.Join(wl.toggles(), ","); !strings.Contains(toggles, "off plc.Sta010.Prod_Tool_1_CNT.ACC") {
		t.Errorf("toggles = %s, want the station tag unpublished", toggles)
	}
	again, err := eng.db.CreateProcess("CELL-2", "", "plc", "MES_Other.Prod_Counter_01", true)
	testutil.MustNoErr(t, err, "another process")
	if _, err := eng.CreateStationCounter(again, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", ""); err != nil {
		t.Errorf("the freed tag on another process's station counter: %v", err)
	}
}

// TestStationCounterDoors_AProductionCounterIsNotOne: both kinds are rows of
// one table, and the station counters' doors take a production counter's number
// for no station counter: it is not renamed, moved, deleted or bound to a
// position, and no list of station counters holds it.
func TestStationCounterDoors_AProductionCounterIsNotOne(t *testing.T) {
	t.Parallel()
	eng, pid, style, _ := stationRig(t)
	node := bindNode(t, eng, pid, style, "M-A", "consume", "simple", "")
	made := production(t, eng.db, pid)
	id := made.ID
	second := "Sta020.Prod_Tool_1_CNT.ACC"
	for door, err := range map[string]error{
		"rename":       eng.UpdateStationCounter(id, "renamed", "", "", nil),
		"move its tag": eng.UpdateStationCounter(id, "", "", "Sta010.Prod_Tool_1_CNT.ACC", &second),
		"delete":       eng.DeleteStationCounter(id),
		"bind":         eng.SetCountedAt(node, &id),
	} {
		if err == nil {
			t.Errorf("%s took the production counter for a station counter", door)
		}
	}
	list, err := eng.db.ListLineCounters(pid)
	testutil.MustNoErr(t, err, "the station counters")
	if len(list) != 0 {
		t.Errorf("the station counters are %+v, want none", list)
	}
	if got := production(t, eng.db, pid); !reflect.DeepEqual(got, made) {
		t.Errorf("the production counter is %+v after the doors, want %+v", got, made)
	}
}

// TestProcessCounter_MovesPLCBesideItsStationCounters: the production counter
// moves to another PLC while its process has station counters, and each stays
// on the PLC and tag it reads. The one move refused is to the MES struct a station
// counter reads there, from another PLC or from another tag of the same one: the
// two would count the same strokes.
func TestProcessCounter_MovesPLCBesideItsStationCounters(t *testing.T) {
	t.Parallel()
	eng, pid, _, wl := stationRig(t)
	wl.tags = append(wl.tags,
		plc.WarlinkTagInfo{Name: "mes_cell.Prod_Counter_01", Type: "DINT"},
		plc.WarlinkTagInfo{Name: "MES_Third.Prod_Counter_01", Type: "DINT"})
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	_, err = eng.db.CreateLineCounter(pid, "end station", "plc-2", "MES_Cell.Prod_Counter_03", "")
	testutil.MustNoErr(t, err, "a station counter in plc-2's MES_Cell")
	move := func(tag string) error {
		return eng.EditProcessCounter(pid, domain.ProcessCounterEdit{PLCName: "plc-2", TagName: tag, Enabled: true})
	}
	if err := move("MES_Cell.Prod_Counter_01"); err == nil || !strings.Contains(err.Error(), "end station") {
		t.Errorf("a move to the struct end station reads = %v, want a refusal naming it", err)
	}
	if p := mustProcess(t, eng.db, pid); p.CounterPLCName != "plc" {
		t.Errorf("a refused edit wrote the PLC: %q", p.CounterPLCName)
	}
	testutil.MustNoErr(t, move("MES_Other.Prod_Counter_01"), "a move to another struct there")
	if p := mustProcess(t, eng.db, pid); p.CounterPLCName != "plc-2" || p.CounterTagName != "MES_Other.Prod_Counter_01" {
		t.Errorf("the production counter reads %s/%s after the move", p.CounterPLCName, p.CounterTagName)
	}
	if got, err := eng.db.GetLineCounter(lc.ID); err != nil || got.PLCName != "plc" || got.TagName != "Sta010.Prod_Tool_1_CNT.ACC" {
		t.Errorf("load station after the move = %+v (%v), want it on plc still", got, err)
	}
	if err := move("mes_cell.Prod_Counter_01"); err == nil || !strings.Contains(err.Error(), "end station") {
		t.Errorf("a new tag on the same PLC, in the struct end station reads = %v, want a refusal naming it", err)
	}
	if p := mustProcess(t, eng.db, pid); p.CounterTagName != "MES_Other.Prod_Counter_01" {
		t.Errorf("a refused edit wrote the tag: %q", p.CounterTagName)
	}
	testutil.MustNoErr(t, move("MES_Third.Prod_Counter_01"), "a new tag on the same PLC, in a struct nobody reads")
}

// TestBind_ManyIsAllOrNothing: Position settings' Counted at saves every row
// it changed in one write. A refused binding anywhere in it writes none of
// them, and says which position refused; an accepted one binds them all.
func TestBind_ManyIsAllOrNothing(t *testing.T) {
	t.Parallel()
	eng, pid, style, _ := stationRig(t)
	lc, err := eng.CreateStationCounter(pid, "load station", "", "Sta010.Prod_Tool_1_CNT.ACC", "")
	testutil.MustNoErr(t, err, "station counter")
	a := bindNode(t, eng, pid, style, "M-A", "consume", "simple", "")
	b := bindNode(t, eng, pid, style, "M-B", "consume", "simple", "")
	none := bindNode(t, eng, pid, style, "M-NONE", "", "", "")
	bound := func(id int64) bool {
		n, err := eng.db.GetProcessNode(id)
		testutil.MustNoErr(t, err, "node")
		return n.LineCounterID != nil
	}

	err = eng.SetCountedAtMany(pid, []counters.NodeCounter{{NodeID: a, CounterID: &lc.ID}, {NodeID: none, CounterID: &lc.ID}, {NodeID: b, CounterID: &lc.ID}})
	if s := refusedSentence(t, err); !strings.Contains(s, "no live style consumes at M-NONE") {
		t.Errorf("the refusal reads %q; want M-NONE's", s)
	}
	if bound(a) || bound(b) {
		t.Fatal("a refused write bound the positions before the refused one")
	}

	testutil.MustNoErr(t, eng.SetCountedAtMany(pid, []counters.NodeCounter{{NodeID: a, CounterID: &lc.ID}, {NodeID: b, CounterID: &lc.ID}}), "two binds")
	if !bound(a) || !bound(b) {
		t.Error("an accepted write did not bind both positions")
	}
	testutil.MustNoErr(t, eng.SetCountedAtMany(pid, []counters.NodeCounter{{NodeID: a}, {NodeID: b}}), "back to the production counter")
	if bound(a) || bound(b) {
		t.Error("nil counters did not send both back to the production counter")
	}
}

// TestStationCounter_OnASecondPLCChargesItsPositions: a station counter saved
// on another PLC than the production counter's charges the positions counted
// at it, stroke for stroke, and the production counter's strokes leave them
// alone, whichever of the two PLCs is read.
func TestStationCounter_OnASecondPLCChargesItsPositions(t *testing.T) {
	t.Parallel()
	const station = "Sta010.Prod_Tool_1_CNT.ACC"
	r := newStartedRig(t) // the position's bin at 40
	r.eng.plcMgr.ReplaceClient(&recordingWarlink{tags: []plc.WarlinkTagInfo{{Name: station, Type: "DINT"}}})
	r.eng.plcMgr.SetTagValueForTest("plc-2", station, 500.0)
	lc, err := r.eng.CreateStationCounter(r.pid, "load station", "plc-2", station, "")
	testutil.MustNoErr(t, err, "a station counter on the second PLC")
	testutil.MustNoErr(t, r.eng.SetCountedAtMany(r.pid, []counters.NodeCounter{{NodeID: r.node, CounterID: &lc.ID}}), "counted at it")
	r.eng.plcMgr.PollPassForTest()
	for _, c := range []struct {
		when     string
		line, st float64
		want     int
	}{
		{when: "3 production strokes", line: 103, st: 500, want: 40},
		{when: "2 clicks", line: 103, st: 502, want: 38},
		{when: "both at one pass", line: 104, st: 503, want: 37},
	} {
		r.eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.Prod_Counter_01", c.line)
		r.eng.plcMgr.SetTagValueForTest("plc-2", station, c.st)
		r.eng.plcMgr.PollPassForTest()
		if got := runtimeOf(t, r.eng, r.node).RemainingUOPCached; got != c.want {
			t.Errorf("after %s the bin is at %d, want %d", c.when, got, c.want)
		}
	}
	if c, err := r.db.LineCounterByTag("plc", "MES_Cell.Prod_Counter_01"); err != nil || c == nil || c.LastCount != 104 {
		t.Errorf("the production counter = %+v (%v), want its own 104", c, err)
	}
}
