package service

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
)

// TestAutoReorderSwitch_TheReplyIsWhatProcessesReads pins GET
// /api/processes/{id}/auto-reorder's body (ProcessService.AutoReorderSwitch)
// to what Settings › Auto-reorder reads (processes-desktop.js
// autoReorderSection): the line's setting and the last flip. The station
// setting is the process row's (auto_reorder_switch_hmi), read with the row.
func TestAutoReorderSwitch_TheReplyIsWhatProcessesReads(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	pid, err := db.CreateProcess("SWITCH-REPLY", "", "PLC1", "COUNT", true)
	testutil.MustNoErr(t, err, "create process")
	for i, on := range []bool{false, true, false} {
		testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, pid, on, "Pat", domain.FlipFromProcesses,
			time.Now().Add(time.Duration(i)*time.Minute)), "flip")
	}
	sw, err := NewProcessService(db).AutoReorderSwitch(pid)
	testutil.MustNoErr(t, err, "read the switch")
	raw, err := json.Marshal(sw)
	testutil.MustNoErr(t, err, "encode")
	var body map[string]json.RawMessage
	testutil.MustNoErr(t, json.Unmarshal(raw, &body), "decode")
	var keys []string
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Before the base moved it also carried the station setting again
	// (shown_on_station) and ten flips, of which the page reads the first;
	// before the switch was the line's setting, a count of positions off.
	if got := strings.Join(keys, ","); got != "last_flip,on" {
		t.Errorf("the reply carries %s, want last_flip,on", got)
	}
	if sw.On || sw.LastFlip == nil || sw.LastFlip.TurnedOn || sw.LastFlip.By != "Pat" {
		t.Errorf("switch = %+v, last flip %+v, want off by the newest flip, an off by Pat", sw, sw.LastFlip)
	}
	never, err := db.CreateProcess("SWITCH-NEVER", "", "PLC2", "COUNT", true)
	testutil.MustNoErr(t, err, "a line never flipped")
	sw, err = NewProcessService(db).AutoReorderSwitch(never)
	testutil.MustNoErr(t, err, "read its switch")
	if !sw.On || sw.LastFlip != nil {
		t.Errorf("a line never flipped reads %+v, last flip %+v; want on, with none", sw, sw.LastFlip)
	}
}
