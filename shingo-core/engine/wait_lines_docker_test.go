//go:build docker

package engine

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/internal/testdb"
	"shingocore/store"
)

// waitLineShapes are the lines a waiting pair's pass writes, which
// dispatch.WaitLines says once per wait.
var waitLineShapes = []string{
	"defers this pass to pair leader",
	"pair parked on order",
	"incomplete reserve",
	"reserve miss",
	"fulfillment: coordinated order",
}

// TestWaitLines_APairWaitingOnOneCauseSaysEachLineOnce pins a waiting pair's
// lines to its waits, not its passes. A staged two_robot pair whose staging
// node is empty waits under reserve-holding, and its two doors and eight passes
// say each line once. Each pass issues the same statements with the debug logs
// on as off, and the pair ends as a waiting pair does: both legs acquiring
// under the one cause. The follower's lines come first at its door, before the
// pair has a cause: its first wait is no move (dispatch.WaitLines).
//
// The story: in a sim run one pair wrote each of these lines 897 times in 3.4
// minutes, and another 9,154 times in 17, once per scanner pass.
func TestWaitLines_APairWaitingOnOneCauseSaysEachLineOnce(t *testing.T) {
	t.Parallel()
	const passes = 8
	on, onLines := waitingPairPasses(t, passes, true)
	off, _ := waitingPairPasses(t, passes, false)

	for p := range on {
		if on[p] != off[p] {
			t.Errorf("pass %d issued %d statements with the debug logs on and %d with them off: "+
				"saying a line must read nothing", p+1, on[p], off[p])
		}
		if p > 0 && on[p] != on[1] {
			t.Errorf("pass %d issued %d statements, pass 2 issued %d: a pass over a pair waiting on one "+
				"cause asks the same orders and reaches the same answers", p+1, on[p], on[1])
		}
	}
	t.Logf("statements per pass: %v", on)

	said := map[string]int{}
	for _, l := range onLines {
		for _, shape := range waitLineShapes {
			if strings.Contains(l, shape) {
				said[l]++
			}
		}
	}
	for _, shape := range waitLineShapes {
		seen := false
		for l := range said {
			seen = seen || strings.Contains(l, shape)
		}
		if !seen {
			t.Errorf("no line %q was said: the fixture no longer reaches that arm", shape)
		}
	}
	for l, n := range said {
		if n != 1 {
			t.Errorf("said %d times over the doors and %d passes on one cause, want once: %s", n, passes, l)
		}
	}
}

// waitingPairPasses builds the waiting pair on a fresh plant, runs its doors
// and the passes, and returns each pass's statement count and, with logs, the
// debug lines the dispatcher and the scanner wrote.
func waitingPairPasses(t *testing.T, passes int, logs bool) ([]int64, []string) {
	t.Helper()
	db, cfg := testdb.OpenWithConfig(t)
	_, line, inStage, _, outDest, bp := setupProductionNodes(t, db)
	confirmedCart(t, db, bp.Code, line.ID, 0, "WL-OLD", 2)

	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "counting db")
	t.Cleanup(func() { cdb.Close() })
	eng := newUnstartedEngine(t, cdb, testdb.NewTrackingBackend())
	var mu sync.Mutex
	var lines []string
	capture := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	if logs {
		eng.debugLog = capture
	}
	resolver := &dispatch.DefaultResolver{DB: cdb}
	eng.dispatcher = eng.newDispatcher(&dispatchEmitter{bus: eng.Events, engine: eng}, resolver)
	if logs {
		eng.dispatcher.DebugLog = capture
	}
	eng.startFulfillment(resolver)

	d := eng.Dispatcher()
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: "wl-supply",
		PayloadCode: bp.Code, Quantity: 1, ProcessNode: line.Name, SiblingOrderUUID: "wl-evac",
		Steps: []protocol.ComplexOrderStep{pinStationWait(inStage.Name), pinPick(inStage.Name), pinDrop(line.Name)}})
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: "wl-evac",
		PayloadCode: bp.Code, Quantity: 1, ProcessNode: line.Name, SiblingOrderUUID: "wl-supply",
		Steps: []protocol.ComplexOrderStep{pinStationWait(line.Name), pinPick(line.Name), pinDrop(outDest.Name)}})

	perPass := make([]int64, 0, passes)
	for p := 0; p < passes; p++ {
		counter.Reset()
		if n := eng.fulfillment.RunOnce(); n != 0 {
			t.Fatalf("pass %d dispatched %d order(s): the pair's supply has no source, so it waits", p+1, n)
		}
		perPass = append(perPass, counter.Count())
	}

	for _, uuid := range []string{"wl-supply", "wl-evac"} {
		o, err := db.GetOrderByUUID(uuid)
		testutil.MustNoErr(t, err, "reload "+uuid)
		if !o.Acquiring() || o.VendorOrderID != "" || o.QueueCause != string(dispatch.CauseReserveHolding) {
			t.Fatalf("%s is %s, vendor %q, cause %q after the passes; want acquiring, no vendor order, "+
				"cause %q", uuid, o.Status, o.VendorOrderID, o.QueueCause, dispatch.CauseReserveHolding)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return perPass, append([]string(nil), lines...)
}
