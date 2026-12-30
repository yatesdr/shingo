//go:build sim

package simwarlink

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/plc"
)

var fakeStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func twoProcessCfg() config.SimConfig {
	return config.SimConfig{
		Enabled: true,
		Processes: []config.SimProcessConfig{
			{PLCName: "PRESS-1", TagName: "PRESS-1_COUNTER", TickInterval: time.Second, UOPPerTick: 2},
			{PLCName: "LINE1-IN", TagName: "LINE1-IN_COUNTER", TickInterval: time.Second, UOPPerTick: 1},
		},
	}
}

// waitForCounter polls ReadTagValue until it reaches want (the ticker goroutine
// applies the increment asynchronously after the manual clock fires).
func waitForCounter(t *testing.T, f *FakeClient, plcName, tagName string, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		v, err := f.ReadTagValue(context.Background(), plcName, tagName)
		if err == nil {
			if n, ok := v.(int64); ok && n == want {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("counter %s/%s never reached %d", plcName, tagName, want)
}

func TestFakeListsEveryPLCConnected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(fakeStart))

	plcs, err := f.ListPLCs(ctx)
	testutil.MustNoErr(t, err, "ListPLCs")
	if len(plcs) != 2 {
		t.Fatalf("want 2 PLCs, got %d", len(plcs))
	}
	for _, p := range plcs {
		if p.Status != "Connected" {
			t.Fatalf("PLC %s status %q, want Connected", p.Name, p.Status)
		}
	}
}

// TestFakeListTagsShape: ListTags keys by "plcName.tagName" (the real WarLink
// shape Manager.applyTags strips) and carries an int64 value (Manager.toInt64
// accepts it).
func TestFakeListTagsShape(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(fakeStart))

	tags, err := f.ListTags(ctx, "PRESS-1")
	testutil.MustNoErr(t, err, "ListTags")
	tag, ok := tags["PRESS-1.PRESS-1_COUNTER"]
	if !ok {
		t.Fatalf("want key PRESS-1.PRESS-1_COUNTER, got keys %v", keysOf(tags))
	}
	if tag.PLC != "PRESS-1" || tag.Name != "PRESS-1_COUNTER" {
		t.Fatalf("tag identity wrong: %+v", tag)
	}
	if _, ok := tag.Value.(int64); !ok {
		t.Fatalf("tag value should be int64, got %T", tag.Value)
	}
	if tag.Error != "" {
		t.Fatalf("tag error should be empty (else read as disconnect): %q", tag.Error)
	}
}

// TestFakeCountersClimbOnClock: counters climb by uop_per_tick each
// tick_interval. It advances one interval at a time and waits for each
// increment before the next (the cap-1 ticker channel coalesces if the test
// outruns the goroutine).
func TestFakeCountersClimbOnClock(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), m)

	waitForCounter(t, f, "PRESS-1", "PRESS-1_COUNTER", 0)
	for i := int64(1); i <= 3; i++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "PRESS-1", "PRESS-1_COUNTER", i*2) // UOPPerTick=2
	}
}

func TestFakeReadWriteAndStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(fakeStart))

	if _, err := f.ReadTagValue(ctx, "NOPE", "x"); err == nil {
		t.Fatal("ReadTagValue should error for unknown PLC")
	}
	if _, err := f.ReadTagValue(ctx, "PRESS-1", "nope"); err == nil {
		t.Fatal("ReadTagValue should error for unknown tag")
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", 999); err != nil {
		t.Fatalf("WriteTagValue should be discarded with nil, got %v", err)
	}
	// The write must be discarded — value unchanged.
	if v, _ := f.ReadTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER"); v.(int64) != 0 {
		t.Fatalf("WriteTagValue must not change the counter, got %v", v)
	}
	rc, err := f.OpenEventStream(ctx)
	if err != nil || rc == nil {
		t.Fatalf("OpenEventStream should return a live reader, got rc=%v err=%v", rc, err)
	}
	_ = rc.Close()
}

func keysOf(m map[string]plc.WarlinkTag) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// TestFakeCurtainIsAWritableBool: a curtain is a writable BOOL tag, the sim's
// stand-in for the cell's bypass button. A bool write creates or flips it, its
// PLC is listed, the poll sees it as a BOOL, and a direct read returns it; a
// counter stays unwritable.
func TestFakeCurtainIsAWritableBool(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(time.Unix(0, 0)))
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "CURTAIN-PLC", "FG_CURTAIN", true), "write curtain")
	if v, err := f.ReadTagValue(ctx, "CURTAIN-PLC", "FG_CURTAIN"); err != nil || v != true {
		t.Fatalf("read curtain = %v, %v; want true", v, err)
	}
	_ = f.WriteTagValue(ctx, "CURTAIN-PLC", "FG_CURTAIN", false)
	if v, _ := f.ReadTagValue(ctx, "CURTAIN-PLC", "FG_CURTAIN"); v != false {
		t.Fatalf("the bypass flip did not take: %v", v)
	}
	plcs, _ := f.ListPLCs(ctx)
	found := false
	for _, p := range plcs {
		found = found || p.Name == "CURTAIN-PLC"
	}
	if !found {
		t.Error("the curtain's PLC is not listed, so the poll never caches it")
	}
	tags, _ := f.ListTags(ctx, "CURTAIN-PLC")
	if tg := tags["CURTAIN-PLC.FG_CURTAIN"]; tg.Type != "BOOL" || tg.Value != false {
		t.Errorf("polled curtain = %+v, want a BOOL false", tg)
	}
	_ = f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", true)
	if v, _ := f.ReadTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER"); v.(int64) != 0 {
		t.Errorf("a bool write changed a counter: %v", v)
	}
}

// TestFakeIdentityIsAWritableDINT: a part-identity tag (a process's CATID)
// is set with an Identity and polled as a DINT beside the counter, so the
// CATID monitor reads it as it reads a plant's. A plain integer write stays
// discarded, and a counter's name is refused.
func TestFakeIdentityIsAWritableDINT(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(time.Unix(0, 0)))
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "PRESS-1", "MES_P1.CATID_01", Identity(11111111)), "set identity")
	tags, _ := f.ListTags(ctx, "PRESS-1")
	if tg := tags["PRESS-1.MES_P1.CATID_01"]; tg.Type != "DINT" || tg.Value != int64(11111111) {
		t.Errorf("polled identity = %+v, want a DINT 11111111", tg)
	}
	_ = f.WriteTagValue(ctx, "PRESS-1", "MES_P1.CATID_01", Identity(22222222))
	if v, _ := f.ReadTagValue(ctx, "PRESS-1", "MES_P1.CATID_01"); v != int64(22222222) {
		t.Errorf("the tool change did not take: %v", v)
	}
	_ = f.WriteTagValue(ctx, "PRESS-1", "ZONE_LIGHT", int64(3))
	if _, err := f.ReadTagValue(ctx, "PRESS-1", "ZONE_LIGHT"); err == nil {
		t.Error("a plain integer write was kept; it is discarded")
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", Identity(5)); err == nil {
		t.Error("an identity write to a counter was accepted")
	}
}

// TestFakeOverrunIsAPerPLCSwitch: the overrun switch is set and cleared per PLC
// with an Overrun on OverrunTag, read back through ReadTagValue, never published
// to the poll, and refused on a PLC with no counter, on another tag name, and
// as a plain bool.
func TestFakeOverrunIsAPerPLCSwitch(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient(ctx, twoProcessCfg(), clock.NewManual(time.Unix(0, 0)))
	if f.Overrun("PRESS-1") {
		t.Fatal("a fresh PLC starts overrun")
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "PRESS-1", OverrunTag, Overrun(true)), "set overrun")
	if !f.Overrun("PRESS-1") || f.Overrun("LINE1-IN") {
		t.Fatalf("overrun PRESS-1=%v LINE1-IN=%v; want true, false", f.Overrun("PRESS-1"), f.Overrun("LINE1-IN"))
	}
	if v, err := f.ReadTagValue(ctx, "PRESS-1", OverrunTag); err != nil || v != true {
		t.Errorf("read overrun = %v, %v; want true", v, err)
	}
	tags, _ := f.ListTags(ctx, "PRESS-1")
	if _, ok := tags["PRESS-1."+OverrunTag]; ok || len(tags) != 1 {
		t.Errorf("the poll sees %v; want the counter alone", tags)
	}
	_ = f.WriteTagValue(ctx, "PRESS-1", OverrunTag, Overrun(false))
	if f.Overrun("PRESS-1") {
		t.Error("the switch did not clear")
	}
	if err := f.WriteTagValue(ctx, "NO-SUCH-PLC", OverrunTag, Overrun(true)); err == nil {
		t.Error("overrun on a PLC with no counter was accepted")
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", "FG_CURTAIN", Overrun(true)); err == nil {
		t.Error("an Overrun on another tag name was accepted")
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", OverrunTag, true); err == nil || f.Overrun("PRESS-1") {
		t.Error("a plain bool set the overrun switch")
	}
}

// lineCfg is one process with a line of the given depth: a station tag that
// clicks per load and an identity tag a program change writes.
func lineCfg(depth int) config.SimConfig {
	return config.SimConfig{Enabled: true, Processes: []config.SimProcessConfig{{
		PLCName: "WELD-6", TagName: "WELD-6_COUNTER", TickInterval: time.Second, UOPPerTick: 1,
		StationTag: "WELD-6_STATION", LineDepth: depth, IdentityTag: "WELD-6_CATID",
	}}}
}

// readInt reads a published integer tag; -1 when it is not there.
func readInt(f *FakeClient, plcName, tagName string) int64 {
	v, err := f.ReadTagValue(context.Background(), plcName, tagName)
	if n, ok := v.(int64); ok && err == nil {
		return n
	}
	return -1
}

// lineOf reads the first line of a PLC through LineTag.
func lineOf(t *testing.T, f *FakeClient, plcName string) ProcessLine {
	t.Helper()
	v, err := f.ReadTagValue(context.Background(), plcName, LineTag)
	lines, ok := v.([]ProcessLine)
	if err != nil || !ok || len(lines) == 0 {
		t.Fatalf("read %s line = %v, %v", plcName, v, err)
	}
	return lines[0]
}

// TestFakeLineReadCarriesTheReadinessAnswer: a read of the line says whether
// the readiness gate lets the machine cycle at the read, so the rig's STOP can
// print why a line stood still; no gate, no answer. RED before: the read
// carried no answer.
func TestFakeLineReadCarriesTheReadinessAnswer(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(2), m)
	if st := lineOf(t, f, "WELD-6"); st.Ready != nil {
		t.Errorf("no gate: ready = %v, want absent", *st.Ready)
	}
	var stopped atomic.Bool
	f.SetReadinessFunc(func(string) bool { return !stopped.Load() })
	if st := lineOf(t, f, "WELD-6"); st.Ready == nil || !*st.Ready {
		t.Errorf("a ready machine: ready = %v, want true", st.Ready)
	}
	stopped.Store(true)
	if st := lineOf(t, f, "WELD-6"); st.Ready == nil || *st.Ready {
		t.Errorf("a stopped machine: ready = %v, want false", st.Ready)
	}
}

// TestFakeLineCountsALoadLClicksAfterItsStation: the counter's n-th tick comes
// exactly L ticks after the station's n-th click.
func TestFakeLineCountsALoadLClicksAfterItsStation(t *testing.T) {
	const depth = 3
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(depth), m)
	for k := int64(1); k <= 6; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
		if got, want := readInt(f, "WELD-6", "WELD-6_COUNTER"), max(0, k-depth); got != want {
			t.Fatalf("after click %d the counter reads %d; want %d", k, got, want)
		}
	}
}

// TestFakeProgramChangeDrainsThenResets: after the verb nothing loads, the
// counter keeps rising until the line is empty, and on the next tick (a stalled
// one here) the identity changes and the counter reads 0; loading then resumes
// under the new identity.
func TestFakeProgramChangeDrainsThenResets(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(2), m)
	var stopped atomic.Bool
	f.SetReadinessFunc(func(string) bool { return !stopped.Load() })
	_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", Identity(1001))
	for k := int64(1); k <= 4; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", ProgramChange(1002)), "program change")
	for c := int64(3); c <= 4; c++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_COUNTER", c)
		if s, id := readInt(f, "WELD-6", "WELD-6_STATION"), readInt(f, "WELD-6", "WELD-6_CATID"); s != 4 || id != 1001 {
			t.Fatalf("draining: station %d, identity %d; want 4 (no loading) and 1001", s, id)
		}
	}
	stopped.Store(true)
	m.Advance(time.Second)
	waitForCounter(t, f, "WELD-6", "WELD-6_CATID", 1002)
	if c := readInt(f, "WELD-6", "WELD-6_COUNTER"); c != 0 {
		t.Fatalf("the identity changed with the counter at %d; want 0", c)
	}
	stopped.Store(false)
	m.Advance(time.Second)
	waitForCounter(t, f, "WELD-6", "WELD-6_STATION", 5)
	if st := lineOf(t, f, "WELD-6"); st.ByIdentity[1001] != 4 || st.ByIdentity[1002] != 1 || st.InFlight != 1 || st.Counter != 0 {
		t.Errorf("line after the change = %+v; want loads 1001:4 1002:1, one in flight, counter 0", st.LineState)
	}
}

// TestFakeForcedChangeLeavesTheLineInFlight: the identity and the reset land at
// the write, and the L loads still in the line count out on the next L ticks
// (booked to the identity they were loaded under).
func TestFakeForcedChangeLeavesTheLineInFlight(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(2), m)
	_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", Identity(1001))
	for k := int64(1); k <= 4; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", ForcedChange(1002)), "forced change")
	if id, c := readInt(f, "WELD-6", "WELD-6_CATID"), readInt(f, "WELD-6", "WELD-6_COUNTER"); id != 1002 || c != 0 {
		t.Fatalf("at the write: identity %d, counter %d; want 1002 and 0", id, c)
	}
	for k := int64(5); k <= 6; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
		if c := readInt(f, "WELD-6", "WELD-6_COUNTER"); c != k-4 {
			t.Fatalf("tick %d after the forced change: counter %d; want %d", k-4, c, k-4)
		}
	}
	if st := lineOf(t, f, "WELD-6"); st.ByIdentity[1001] != 4 || st.ByIdentity[1002] != 2 || st.InFlight != 2 {
		t.Errorf("line = %+v; want loads 1001:4 1002:2, two in flight", st.LineState)
	}
}

// TestFakeLineDepthZeroIsTodaysCounter: no station tag and depth 0 is the
// counter of before lines: it ticks on every load, the poll sees it alone, and
// the line read books one load per tick with nothing in flight.
func TestFakeLineDepthZeroIsTodaysCounter(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), m)
	for i := int64(1); i <= 3; i++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "PRESS-1", "PRESS-1_COUNTER", i*2)
	}
	if tags, _ := f.ListTags(ctx, "PRESS-1"); len(tags) != 1 {
		t.Errorf("the poll sees %v; want the counter alone", keysOf(tags))
	}
	if st := lineOf(t, f, "PRESS-1"); st.Loads != 3 || st.ByIdentity[0] != 3 || st.InFlight != 0 {
		t.Errorf("line = %+v; want 3 loads, none in flight", st.LineState)
	}
}

// TestFakeIntegerWriteIsNoProgramChange: a plain integer on the counter or the
// identity tag changes no program; the line keeps loading and counting.
func TestFakeIntegerWriteIsNoProgramChange(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(1), m)
	_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", Identity(1001))
	m.Advance(time.Second)
	waitForCounter(t, f, "WELD-6", "WELD-6_STATION", 1)
	for _, v := range []any{int64(1002), 1002, int32(1002)} {
		_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", v)
		_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", v)
	}
	m.Advance(time.Second)
	waitForCounter(t, f, "WELD-6", "WELD-6_STATION", 2)
	if c, id := readInt(f, "WELD-6", "WELD-6_COUNTER"), readInt(f, "WELD-6", "WELD-6_CATID"); c != 1 || id != 1001 {
		t.Errorf("after integer writes: counter %d, identity %d; want 1 and 1001", c, id)
	}
}

// TestFakePauseLoading_TheLineDrainsUntilResumed: a PauseLoading written on a
// process's counter tag stops its loads (the station stands) while the
// counter ticks the line out, and the line read says paused; false loads
// again. A plain bool on the counter pauses nothing, and a tag no process
// counts on is refused.
func TestFakePauseLoading_TheLineDrainsUntilResumed(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, lineCfg(2), m)
	_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", Identity(1001))
	_ = f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", true)
	for k := int64(1); k <= 3; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", PauseLoading(true)), "pause")
	for c := int64(2); c <= 3; c++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_COUNTER", c)
		if s := readInt(f, "WELD-6", "WELD-6_STATION"); s != 3 {
			t.Fatalf("paused: the station clicked to %d; want it standing at 3", s)
		}
	}
	if st := lineOf(t, f, "WELD-6"); !st.Paused || st.InFlight != 0 || st.Loads != 3 || st.Identity != 1001 {
		t.Fatalf("the line read, drained = %+v; want paused, empty, 3 loads, identity 1001", st.LineState)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "WELD-6_COUNTER", PauseLoading(false)), "resume")
	m.Advance(time.Second)
	waitForCounter(t, f, "WELD-6", "WELD-6_STATION", 4)
	if st := lineOf(t, f, "WELD-6"); st.Paused || st.Counter != 3 || st.InFlight != 1 {
		t.Errorf("resumed = %+v; want loading, counter 3, one in flight", st.LineState)
	}
	if err := f.WriteTagValue(ctx, "WELD-6", "NO_SUCH_COUNTER", PauseLoading(true)); err == nil {
		t.Error("a pause on a tag no process counts on was taken; want refused")
	}
}

// mesCfg is a line counting on slot 1 of an MES struct with that slot's CATID
// as its identity, and a plain counter beside it.
func mesCfg() config.SimConfig {
	return config.SimConfig{Enabled: true, Processes: []config.SimProcessConfig{
		{PLCName: "WELD-6", TagName: "MES_WELD_6.Prod_Counter_01", TickInterval: time.Second, UOPPerTick: 1,
			StationTag: "STA_W6_LOAD.Load_Count", IdentityTag: "MES_WELD_6.CATID_01"},
		{PLCName: "PRESS-1", TagName: "PRESS-1_COUNTER", TickInterval: time.Second, UOPPerTick: 1},
	}}
}

// TestFakeCountingSlot_TheSiblingTicksReadByTheStructUntilEnabled: the poll
// sees the struct's configured members only; after the count moves to slot 2,
// Prod_Counter_01 stands, Prod_Counter_02 ticks and CATID_02 reads the part,
// both read through a read of the struct (or of the member) and published once
// the Edge enables them. A process with no MES struct, a slot past the
// struct's five and an integer write move nothing.
func TestFakeCountingSlot_TheSiblingTicksReadByTheStructUntilEnabled(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, mesCfg(), m)
	const c1, c2, id1, id2 = "MES_WELD_6.Prod_Counter_01", "MES_WELD_6.Prod_Counter_02", "MES_WELD_6.CATID_01", "MES_WELD_6.CATID_02"
	_ = f.WriteTagValue(ctx, "WELD-6", id1, Identity(1001))
	for k := int64(1); k <= 3; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", c1, k)
	}
	published := func() map[string]plc.WarlinkTag {
		tags, _ := f.ListTags(ctx, "WELD-6")
		return tags
	}
	if tags := published(); len(tags) != 3 {
		t.Fatalf("the poll sees %v; want the counter, the CATID and the station only", keysOf(tags))
	}
	for _, v := range []any{int64(2), 2} {
		_ = f.WriteTagValue(ctx, "WELD-6", c1, v)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", c1, CountingSlot(2)), "count on slot 2")
	for k := int64(4); k <= 5; k++ {
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "STA_W6_LOAD.Load_Count", k)
	}
	if n := readInt(f, "WELD-6", c1); n != 3 {
		t.Errorf("Prod_Counter_01 after the move = %d; want it stopped at 3", n)
	}
	raw, err := f.ReadTagValue(ctx, "WELD-6", "MES_WELD_6")
	members, ok := raw.(map[string]any)
	if err != nil || !ok || members["Prod_Counter_02"] != int64(2) || members["CATID_02"] != int64(1001) ||
		members["Prod_Counter_01"] != int64(3) || members["CATID_01"] != int64(1001) || members["CATID_03"] != int64(0) {
		t.Fatalf("the struct read = %v, %v; want slot 2 {1001 2} counting, slot 1 left {1001 3}, slot 3 unused", raw, err)
	}
	if n := readInt(f, "WELD-6", c2); n != 2 {
		t.Errorf("a direct read of Prod_Counter_02 = %d; want 2", n)
	}
	if tags := published(); len(tags) != 3 {
		t.Fatalf("before the Edge enables them the poll sees %v; want slot 2's members unpublished", keysOf(tags))
	}
	for _, tag := range []string{c2, id2} {
		if err := f.SetTagPublishing(ctx, "WELD-6", tag, true); err != nil {
			t.Fatalf("enable %s: %v", tag, err)
		}
	}
	if tags := published(); tags["WELD-6."+c2].Value != int64(2) || tags["WELD-6."+id2].Value != int64(1001) {
		t.Fatalf("enabled, the poll sees %v; want Prod_Counter_02 at 2 and CATID_02 at 1001", tags)
	}
	if st := lineOf(t, f, "WELD-6"); st.Slot != 2 || st.Counter != 2 || st.Slots[0] != (Slot{1001, 3}) {
		t.Errorf("the line read = %+v; want counting on slot 2 at 2, slot 1 {1001 3}", st.LineState)
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", CountingSlot(2)); err == nil {
		t.Error("a counter with no MES struct moved its count; want refused")
	}
	if err := f.WriteTagValue(ctx, "WELD-6", c1, CountingSlot(6)); err == nil {
		t.Error("a move to slot 6 of a five-slot struct was taken; want refused")
	}
}

// TestFakeKept_ACounterCountsOnAcrossAnEdgeStop: a kept fake (the Edge's,
// NewKeptFakeClient) keeps its lines, identities and switches in its file, and
// a fake booted on that file after the Edge was down has counted, at its boot,
// the ticks its line made meanwhile at the pace it ticked at the stop: a
// plant's PLC counts on while its Edge is stopped. A tick a second, down 5 s,
// is 5 ticks. A line the readiness gate stalled at the stop stands across it.
// A boot on a file that is not JSON, and one with no file, start fresh. RED
// before: the booted fake read 0, so the Edge's first read after a restart was
// a reset with no parts (k12simA's sim 6).
func TestFakeKept_ACounterCountsOnAcrossAnEdgeStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sim-plc.json")
	var wallNs atomic.Int64 // the wall clock the fakes stamp their ticks with, read on their tickers
	wallNs.Store(fakeStart.UnixNano())
	at := func() time.Time { return time.Unix(0, wallNs.Load()).UTC() }
	cfg := lineCfg(1)
	cfg.Processes = append(cfg.Processes, config.SimProcessConfig{PLCName: "PRESS-1", TagName: "PRESS-1_COUNTER", TickInterval: time.Second, UOPPerTick: 1})
	m := clock.NewManual(fakeStart)
	ctx, stop := context.WithCancel(context.Background())
	f := newKeptFakeClient(ctx, cfg, m, path, at)
	f.SetReadinessFunc(func(plcName string) bool { // PRESS-1 stalls from its third tick
		return plcName != "PRESS-1" || wallNs.Load() < fakeStart.Add(3*time.Second).UnixNano()
	})
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "WELD-6_CATID", Identity(1001)), "identity")
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "WELD-6", "FG_CURTAIN", true), "curtain")
	for k := int64(1); k <= 4; k++ {
		wallNs.Add(int64(time.Second))
		m.Advance(time.Second)
		waitForCounter(t, f, "WELD-6", "WELD-6_STATION", k)
		if !waitFor(2*time.Second, func() bool { return tickedAt(f, "PRESS-1").Equal(at()) }) {
			t.Fatalf("PRESS-1 never took tick %d", k)
		}
	}
	stop() // the Edge stops: its fake's tickers end with it
	if c := readInt(f, "PRESS-1", "PRESS-1_COUNTER"); c != 2 {
		t.Fatalf("PRESS-1 at the stop = %d; want 2 (stalled from its third tick)", c)
	}

	wallNs.Add(int64(5 * time.Second))
	m2 := clock.NewManual(at())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	g := newKeptFakeClient(ctx2, cfg, m2, path, at)
	if st := lineOf(t, g, "WELD-6"); st.Counter != 8 || st.ByIdentity[1001] != 9 || st.InFlight != 1 || st.Identity != 1001 {
		t.Fatalf("booted on the kept file = %+v; want 4 loads + 5 made while down, all under 1001, counter 8, one in flight", st.LineState)
	}
	if s := readInt(g, "WELD-6", "WELD-6_STATION"); s != 9 {
		t.Errorf("the station at the boot = %d; want 9", s)
	}
	if c := readInt(g, "PRESS-1", "PRESS-1_COUNTER"); c != 2 {
		t.Errorf("PRESS-1, stalled at the stop, at the boot = %d; want 2, standing", c)
	}
	if v, err := g.ReadTagValue(ctx2, "WELD-6", "FG_CURTAIN"); err != nil || v != true {
		t.Errorf("the curtain after the boot = %v, %v; want true, kept", v, err)
	}
	wallNs.Add(int64(time.Second))
	m2.Advance(time.Second)
	waitForCounter(t, g, "WELD-6", "WELD-6_STATION", 10)
	if c := readInt(g, "WELD-6", "WELD-6_COUNTER"); c != 9 {
		t.Errorf("after the first tick the counter reads %d; want 9", c)
	}

	testutil.MustNoErr(t, os.WriteFile(path, []byte("not json"), 0o644), "spoil the file")
	h := newKeptFakeClient(ctx2, cfg, clock.NewManual(at()), path, at)
	if c := readInt(h, "WELD-6", "WELD-6_COUNTER"); c != 0 {
		t.Errorf("booted on a spoilt file: counter %d; want 0, a fresh PLC", c)
	}
	n := newKeptFakeClient(ctx2, cfg, clock.NewManual(at()), filepath.Join(t.TempDir(), "none.json"), at)
	if c := readInt(n, "WELD-6", "WELD-6_COUNTER"); c != 0 {
		t.Errorf("booted with no file: counter %d; want 0", c)
	}
}

// tickedAt is when a PLC's first line last ticked, by its fake's wall clock.
func tickedAt(f *FakeClient, plcName string) time.Time {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.lines[plcName][0].ticks.at
}

// TestFakeUnreadable_ATagErrorsWhileItsLineCounts: an Unreadable written on a
// published tag makes the poll's ListTags carry an error for it (not a
// connection error, so the PLC stays connected) and a direct read fail, while
// its line counts on; written false, the tag reads again with every stroke
// made meanwhile. A name the PLC does not publish is refused. RED before: an
// Unreadable write was discarded as an ordinary write and the tag read on.
func TestFakeUnreadable_ATagErrorsWhileItsLineCounts(t *testing.T) {
	m := clock.NewManual(fakeStart)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := NewFakeClient(ctx, twoProcessCfg(), m)
	m.Advance(time.Second)
	waitForCounter(t, f, "PRESS-1", "PRESS-1_COUNTER", 2)
	waitForCounter(t, f, "LINE1-IN", "LINE1-IN_COUNTER", 1)
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", Unreadable(true)), "unreadable")
	tags, err := f.ListTags(ctx, "PRESS-1")
	testutil.MustNoErr(t, err, "ListTags")
	if tag := tags["PRESS-1.PRESS-1_COUNTER"]; tag.Error == "" || tag.Value != nil {
		t.Fatalf("the poll sees %+v; want the tag with an error and no value", tag)
	}
	if v, err := f.ReadTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER"); err == nil {
		t.Fatalf("a direct read = %v; want an error", v)
	}
	for k := int64(2); k <= 4; k++ {
		m.Advance(time.Second)
		if !waitFor(2*time.Second, func() bool { return lineOf(t, f, "PRESS-1").Loads == k }) {
			t.Fatalf("the line never took load %d while its counter was unreadable", k)
		}
		// Each line ticks on its own goroutine and drops a tick it is not ready for.
		waitForCounter(t, f, "LINE1-IN", "LINE1-IN_COUNTER", k)
	}
	if st := lineOf(t, f, "PRESS-1"); st.Counter != 8 {
		t.Fatalf("the line while unreadable = %+v; want it counting on to 8", st.LineState)
	}
	if v, err := f.ReadTagValue(ctx, "LINE1-IN", "LINE1-IN_COUNTER"); err != nil || v != int64(4) {
		t.Errorf("another PLC's counter = %v, %v; want 4, readable", v, err)
	}
	testutil.MustNoErr(t, f.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", Unreadable(false)), "readable")
	if v, err := f.ReadTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER"); err != nil || v != int64(8) {
		t.Errorf("readable again = %v, %v; want 8, every stroke made meanwhile", v, err)
	}
	if err := f.WriteTagValue(ctx, "PRESS-1", "NO_SUCH_TAG", Unreadable(true)); err == nil {
		t.Error("an Unreadable on a tag the PLC does not publish was taken; want refused")
	}
}

// TestFakeUnreadable_TheManagerReadsAnErrorAndStaysConnected: through the real
// plc.Manager, an unreadable counter is a tag error (ReadTag fails, the poll's
// CatchUpFailed stop) on a PLC that stays Connected.
func TestFakeUnreadable_TheManagerReadsAnErrorAndStaysConnected(t *testing.T) {
	cfg := &config.Config{}
	cfg.WarLink.Mode = "poll"
	cfg.WarLink.PollRate = 20 * time.Millisecond
	cfg.Sim = config.SimConfig{Enabled: true, Processes: []config.SimProcessConfig{
		{PLCName: "PRESS-1", TagName: "PRESS-1_COUNTER", TickInterval: time.Second, UOPPerTick: 1},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := NewFakeClient(ctx, cfg.Sim, clock.NewManual(fakeStart))
	mgr := plc.NewManager(nil, cfg.WarLink, cfg.PollRate, cfg.Counter.JumpThreshold, nopEmitter{}, fake)
	mgr.StartWarLinkPoller()
	defer mgr.StopWarLinkPoller()
	if !waitFor(2*time.Second, func() bool { _, err := mgr.ReadTag("PRESS-1", "PRESS-1_COUNTER"); return err == nil }) {
		t.Fatal("the manager never read the counter")
	}
	testutil.MustNoErr(t, fake.WriteTagValue(ctx, "PRESS-1", "PRESS-1_COUNTER", Unreadable(true)), "unreadable")
	var err error
	if !waitFor(2*time.Second, func() bool { _, err = mgr.ReadTag("PRESS-1", "PRESS-1_COUNTER"); return err != nil }) {
		t.Fatal("the manager's ReadTag never failed on the unreadable counter")
	}
	if !mgr.IsConnected("PRESS-1") {
		t.Errorf("PRESS-1 not connected with its counter unreadable (%v); want a tag error, not a disconnect", err)
	}
}
