//go:build sim

package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
)

// The sim operator stands in for a person, and a person exchanges a same-part
// bin when it is done: consume at 0, or at or under the lineside pull with the
// rest pulled lineside; produce at capacity. Until then it leaves the swap
// staged and looks again on its sweep. A changeover's legs go as before.
// Production does not gate a release on this.
//
// RED before the rule: the operator pressed 3 s after staged, parts or not.

// binDoneWorld is machineFixture's cell (consume ALN_003 PANEL-B pack 30, pull
// at 5% = 2; produce ALN_005 ASSY, capacity 20 in the catalog) with a fake Core reporting
// `tracked` on the consume carrier, a staged swap leg on node `nodeID`, and an
// operator that reacts at once. It counts the operator's release attempts.
type binDoneWorld struct {
	f        *machineFixture
	op       *simOperator
	orderID  int64
	mu       sync.Mutex
	attempts int
}

func newBinDoneWorld(t *testing.T, tracked int, produce bool) *binDoneWorld {
	t.Helper()
	f := newMachineFixture(t)
	testutil.MustNoErr(t, f.db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 1, Name: "PANEL-B", Code: "PANEL-B", UOPCapacity: 30,
	}), "catalog PANEL-B")
	testutil.MustNoErr(t, f.db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 2, Name: "ASSY", Code: "ASSY", UOPCapacity: 20,
	}), "catalog ASSY")
	eng := testEngine(t, f.db)
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	eng.cfg.SimCoreAPI = core.srv.URL // the sim operator's oracle reads
	core.bind(t, eng)
	core.setCount("ALN_003", true, "PANEL-B", tracked)

	w := &binDoneWorld{f: f}
	count := func(format string, a ...any) {
		if strings.Contains(fmt.Sprintf(format, a...), "operator auto-release order") {
			w.mu.Lock()
			w.attempts++
			w.mu.Unlock()
		}
	}
	eng.logFn, eng.debugFn = count, count

	nodeID, delivery := f.consumeID, "ALN_003"
	if produce {
		nodeID, delivery = f.produceID, "ALN_005"
	}
	id, err := f.db.CreateOrder("bin-done-swap", orders.TypeComplex, &nodeID, false, 1,
		delivery, "", "SYN_MARKET", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create the swap leg")
	_, err = f.db.Exec(`UPDATE orders SET steps_json = '[{"action":"wait"}]' WHERE id = ?`, id)
	testutil.MustNoErr(t, err, "the leg's step plan (an Edge-authored leg is not lane-held)")
	testutil.MustNoErr(t, f.db.UpdateOrderStatus(id, string(protocol.StatusStaged)), "stage it")
	w.orderID = id

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w.op = &simOperator{
		e: eng, clk: clock.Real(), ctx: ctx,
		ops:     config.SimOperatorsConfig{SwapRelease: time.Millisecond, LinesidePullPercent: 5},
		pending: map[int64]bool{}, releasing: map[int64]bool{}, confirming: map[int64]bool{},
	}
	return w
}

// pressed runs the operator's release worker once and reports whether it
// pressed RELEASE (accepted or refused by the door: either way it pressed).
func (w *binDoneWorld) pressed(t *testing.T) bool {
	t.Helper()
	if o, err := w.f.db.GetOrder(w.orderID); err != nil || o.LaneHeld {
		t.Fatalf("fixture: the swap leg is unreadable or lane-held (%v); the test checks nothing", err)
	}
	w.mu.Lock()
	before := w.attempts
	w.mu.Unlock()
	w.op.runRelease(w.orderID)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attempts > before
}

// TestSimOperator_ReleasesASamePartSwapWhenTheBinIsDone pins binNotDone's
// release rule per carrier: consume at or under the pull, produce at its pack,
// and a produce seat with no bin.
//
// Scar: a sim release gate that read each carrier's own count deadlocked the
// rig twice: a weld cell stopped at a cached 0 while Core's ledger still showed
// 2, staging 14 orders for three hours, and a produce position holding no
// carrier could never reach full pack while the held swap was the one bringing
// it. A seat with no bin is nothing to wait for (the "no bin on the seat" case).
func TestSimOperator_ReleasesASamePartSwapWhenTheBinIsDone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		tracked int
		produce bool
		count   int  // the produce seat's count
		noBin   bool // the produce seat holds no bin
		want    bool
	}{
		{name: "consume with parts left waits", tracked: 15, want: false},
		{name: "consume above the pull waits", tracked: 3, want: false},
		{name: "consume at the pull goes, the rest pulled lineside", tracked: 2, want: true},
		{name: "consume at 0 goes", tracked: 0, want: true},
		{name: "produce below capacity waits", produce: true, count: 19, want: false},
		{name: "produce at capacity goes", produce: true, count: 20, want: true},
		// An overrun cell (POST /api/sim/overrun) counts past the pack; the
		// operator's read does not take the switch and still calls it done.
		{name: "produce past capacity goes", produce: true, count: 27, want: true},
		// The pair's evac took the full away; the supply bringing the empty
		// stages on a seat with no bin. Nothing is filling, so nothing waits.
		{name: "produce with no bin on the seat goes", produce: true, count: 0, noBin: true, want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newBinDoneWorld(t, c.tracked, c.produce)
			if c.produce {
				bin := int64(39)
				if c.noBin {
					bin = 0
				}
				w.f.setRuntime(t, w.f.produceID, produceClaimID(t, w.f), bin, c.count)
			}
			if got := w.pressed(t); got != c.want {
				t.Errorf("pressed RELEASE = %v, want %v", got, c.want)
			}
		})
	}
}

// A changeover's legs are not same-part swaps: the operator presses them as
// before, parts or not.
func TestSimOperator_AChangeoverLegGoesWithPartsLeft(t *testing.T) {
	t.Parallel()
	w := newBinDoneWorld(t, 15, false)
	toStyle, err := w.f.db.CreateStyle("MACHINE-STYLE-B", "", w.f.processID)
	testutil.MustNoErr(t, err, "the to-style")
	_, err = w.f.db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, called_by)
		VALUES (?, ?, 'active', 'test')`, w.f.processID, toStyle)
	testutil.MustNoErr(t, err, "start a changeover")
	if !w.pressed(t) {
		t.Error("a changeover leg with 15 left was left staged; want it pressed as before")
	}
}

// TestSimOperator_ACommonPositionsSwapWaitsThroughAChangeover — decision 50.
// With a changeover open, a staged swap at a position both styles run for the
// same part (its task unchanged) is not the changeover's: the operator leaves
// it staged until its cart is done, as a person runs a common cart down.
// Before, any open changeover sent it back with its parts.
func TestSimOperator_ACommonPositionsSwapWaitsThroughAChangeover(t *testing.T) {
	t.Parallel()
	w := newBinDoneWorld(t, 15, false)
	toStyle, err := w.f.db.CreateStyle("MACHINE-STYLE-B", "", w.f.processID)
	testutil.MustNoErr(t, err, "the to-style")
	_, err = upsertClaimRetiredMode(w.f.db, processes.NodeClaimInput{StyleID: toStyle, CoreNodeName: "ALN_003", Role: "consume",
		SwapMode: "simple", PayloadCode: "PANEL-B", UOPCapacity: 30, InboundSource: "SYN_MARKET"})
	testutil.MustNoErr(t, err, "the to-style's claim at ALN_003, the same part")
	ns, err := w.f.db.ListProcessNodesByProcess(w.f.processID)
	testutil.MustNoErr(t, err, "nodes")
	from := w.f.styleID
	_, err = testEngine(t, w.f.db).changeoverService.Create(w.f.processID, &from, toStyle, "test", "", nil,
		[]processes.NodeTaskInput{{ProcessID: w.f.processID, CoreNodeName: "ALN_003", Situation: string(SituationUnchanged), State: "unchanged"}},
		[]domain.ParticipantInput{{CoreNodeName: "ALN_003", Role: domain.ParticipantRoleTask}}, ns)
	testutil.MustNoErr(t, err, "start a changeover that leaves ALN_003 unchanged")
	if w.pressed(t) {
		t.Error("the common position's swap with 15 left was pressed mid-changeover; want it left until the cart is done")
	}
}

// produceClaimID is the stored claim id of the fixture's produce node.
func produceClaimID(t *testing.T, f *machineFixture) int64 {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, f.db.DB.QueryRow(
		`SELECT id FROM style_node_claims WHERE style_id = ? AND core_node_name = 'ALN_005'`, f.styleID).Scan(&id),
		"produce claim id")
	return id
}

// A cart recorded as a part its claim does not take is never drawn: the walk
// holds the seat's strokes for a cart of the claim's part. It never runs down,
// so the operator sends it back when the swap stages, parts or not, as a person
// does on the parked-ticks notice. A cart of the claim's own part still waits.
func TestSimOperator_ReleasesACartOfAnotherPartWithPartsLeft(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, part string
		want       bool
	}{
		{name: "a cart recorded as another part goes", part: "PANEL-X", want: true},
		{name: "a cart recorded as the claim's part waits", part: "PANEL-B", want: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newBinDoneWorld(t, 15, false)
			_, err := w.f.db.Exec(`UPDATE process_node_runtime_states SET active_bin_id = 38,
				lineside_payload_code = ?, lineside_payload_known = 1, lineside_source = 'flip'
				WHERE process_node_id = ?`, c.part, w.f.consumeID)
			testutil.MustNoErr(t, err, "record the seat's cart")
			if got := w.pressed(t); got != c.want {
				t.Errorf("15 left on a cart recorded as %s: pressed RELEASE = %v, want %v", c.part, got, c.want)
			}
		})
	}
}
