package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/corelink"
	"shingoedge/domain"
)

// TestLoaderEmpties_RequestEmptyAsksCore: REQUEST EMPTY at a loader asks Core
// (loader.retrieve) for one empty at the loader's key, routed to the asking
// node, attributed to the operator's episode; the order Core made is the one
// projected here, tracked at the asking node and its runtime's active order.
func TestLoaderEmpties_RequestEmptyAsksCore(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	core := answerLoaderAsks(t, eng)
	nodeID := seedCapManualSwap(t, db, "LEA-PROC", "LEA-W1", protocol.ClaimRoleProduce, []string{"PART-LE"}, 0, false)
	seedCoreLoader(t, eng, sharedLoaderInfo("LEA-W1", "produce", "operator", "PART-LE", 0, 0))

	o, err := eng.RequestEmptyBin(nodeID, "PART-LE", nil)
	testutil.MustNoErr(t, err, "RequestEmptyBin")
	ask := core.lastAsk()
	if ask.LoaderKey != "loader:LEA-W1" || ask.MemberNode != "LEA-W1" || ask.Count != 1 || ask.PayloadCode != "PART-LE" {
		t.Errorf("ask = %+v, want loader:LEA-W1, member LEA-W1, one, PART-LE", ask)
	}
	if ask.Direction != protocol.LoaderRetrieveEmpty || ask.Origin != protocol.LoaderAskOperator {
		t.Errorf("ask direction/origin = %q/%q, want an empty asked by a person (Core refuses either unstated)", ask.Direction, ask.Origin)
	}
	if ask.OriginClass != protocol.OriginClassAttached || ask.OriginID == "" {
		t.Errorf("ask origin = %q/%q, want the operator's episode attached", ask.OriginID, ask.OriginClass)
	}
	if !strings.HasPrefix(o.UUID, "core-l1-") || o.ProcessNodeID == nil || *o.ProcessNodeID != nodeID {
		t.Fatalf("order = %s at %v, want Core's projected empty at node %d", o.UUID, o.ProcessNodeID, nodeID)
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != o.ID {
		t.Errorf("runtime active order = %v, want %d", rt.ActiveOrderID, o.ID)
	}
}

// TestLoaderEmpties_NoneMadeSaysWhy: when Core makes none the operator is told
// why, from Core's answer: its Skipped sentence, or each window held with its
// cause, in name order.
func TestLoaderEmpties_NoneMadeSaysWhy(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	core := answerLoaderAsks(t, eng)
	nodeID := seedCapManualSwap(t, db, "LEN-PROC", "LEN-W1", protocol.ClaimRoleProduce, []string{"PART-LE"}, 0, false)
	seedCoreLoader(t, eng, sharedLoaderInfo("LEN-W1", "produce", "operator", "PART-LE", 0, 0))

	core.mu.Lock()
	core.answer = func(protocol.LoaderRetrieveRequest) protocol.LoaderRetrieveResponse {
		return protocol.LoaderRetrieveResponse{Want: 1, Created: []string{},
			HeldBy: map[string]string{"LEN-W2": "window-order-open", "LEN-W1": "occupied"}}
	}
	core.mu.Unlock()
	_, err := eng.RequestEmptyBin(nodeID, "", nil)
	if err == nil || err.Error() != "node LEN-W1: no empty ordered — every window is spoken for (LEN-W1 occupied, LEN-W2 window-order-open)" {
		t.Errorf("all held: %v", err)
	}

	core.mu.Lock()
	core.answer = func(protocol.LoaderRetrieveRequest) protocol.LoaderRetrieveResponse {
		return protocol.LoaderRetrieveResponse{Created: []string{}, Skipped: "loader has no inbound source"}
	}
	core.mu.Unlock()
	_, err = eng.RequestEmptyBin(nodeID, "", nil)
	if err == nil || err.Error() != "node LEN-W1: no empty ordered — loader has no inbound source" {
		t.Errorf("skipped: %v", err)
	}
	if n := scActiveEmptiesTo(t, db, "LEN-W1"); n != 0 {
		t.Errorf("empties at the window = %d, want 0 (the Edge orders none of its own)", n)
	}
}

// TestLoaderEmpties_ACoreWithoutTheKindIsRefused: a Core that does not answer
// loader.retrieve gets no ask and the Edge orders nothing of its own count; the
// tap is refused with the reason, and the push logs it.
func TestLoaderEmpties_ACoreWithoutTheKindIsRefused(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	nodeID := seedCapManualSwap(t, db, "LEK-PROC", "LEK-W1", protocol.ClaimRoleProduce, []string{"PART-LE"}, 0, false)
	seedCoreLoader(t, eng, sharedLoaderInfo("LEK-W1", "produce", "operator", "PART-LE", 0, 0))
	eng.setAskKinds(kindsBut(protocol.AskLoaderRetrieve))

	_, err := eng.RequestEmptyBin(nodeID, "", nil)
	if !errors.Is(err, corelink.ErrCoreOlder) {
		t.Errorf("REQUEST EMPTY at a Core without the kind: %v", err)
	}
	dl, lerr := eng.loaders().LoaderAt("LEK-W1", domain.RoleProduce)
	testutil.MustNoErr(t, lerr, "resolve loader")
	var logged []string
	eng.logFn = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	eng.maybeStageLoaderEmpty(dl)
	if len(logged) != 1 || !strings.Contains(logged[0], "no loader.retrieve asked: Core must be updated") {
		t.Errorf("push at a Core without the kind logged %q, want the reason once", logged)
	}
	msgs, err := db.ListPendingOutbox(10)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == protocol.SubjectEdgeAsk || m.MsgType == protocol.TypeOrderRequest {
			t.Errorf("outbox holds a %s, want no ask and no order", m.MsgType)
		}
	}
	if n := scActiveEmptiesTo(t, db, "LEK-W1"); n != 0 {
		t.Errorf("empties at the window = %d, want 0", n)
	}
}

// TestTrackAskedOrder_AnEndedOrderIsNotTheNodesNext: the order an answer names is
// the node's, and the one its screen shows next only while it lives. An answer
// heard late can name an order that has ended since.
func TestTrackAskedOrder_AnEndedOrderIsNotTheNodesNext(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status protocol.Status
		next   bool
	}{{protocol.StatusDispatched, true}, {protocol.StatusConfirmed, false}, {protocol.StatusCancelled, false}} {
		t.Run(string(c.status), func(t *testing.T) {
			t.Parallel()
			eng, db, _, _, nodeID := scLoaderEngine(t, "SC-ENDED-W1")
			o := spotOrder(t, eng, "core-asked", protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieveEmpty,
				DeliveryNode: "SC-ENDED-W1"})
			testutil.MustNoErr(t, db.UpdateOrderStatus(o.ID, string(c.status)), "its status")
			node, err := db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the window")
			if got := eng.trackAskedOrder(nodeID, node, o.UUID, true); got.ID != o.ID {
				t.Errorf("the answer's order is %d, want %d", got.ID, o.ID)
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read runtime")
			if next := rt.ActiveOrderID != nil && *rt.ActiveOrderID == o.ID; next != c.next {
				t.Errorf("a %s order is the node's next: %v, want %v", c.status, next, c.next)
			}
		})
	}
}

// TestLoaderEmpties_ThePushServesNoDemand: the window-free push asks for one
// payload-agnostic empty and says it serves no demand.
func TestLoaderEmpties_ThePushServesNoDemand(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	core := answerLoaderAsks(t, eng)
	seedCoreLoader(t, eng, sharedLoaderInfo("LEP-W1", "produce", "operator", "PART-LE", 0, 0))
	dl, err := eng.loaders().LoaderAt("LEP-W1", domain.RoleProduce)
	testutil.MustNoErr(t, err, "resolve loader")

	eng.maybeStageLoaderEmpty(dl)
	awaitAsks(t, eng)
	ask := core.lastAsk()
	if ask.LoaderKey != "loader:LEP-W1" || ask.Count != 1 || ask.PayloadCode != "" ||
		ask.OriginClass != protocol.OriginClassNoDemand || ask.OriginID != "" {
		t.Errorf("push ask = %+v, want one blank empty at loader:LEP-W1, no_demand", ask)
	}
}

// TestLoaderEmpties_APendingAnswerIsSent: an answer that has not come within
// the wait is ErrAskPending through REQUEST EMPTY's error, which the screen
// shows as sent and waiting.
func TestLoaderEmpties_APendingAnswerIsSent(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskLoaderRetrieve})
	nodeID := seedCapManualSwap(t, db, "LEW-PROC", "LEW-W1", protocol.ClaimRoleProduce, []string{"PART-LE"}, 0, false)
	seedCoreLoader(t, eng, sharedLoaderInfo("LEW-W1", "produce", "operator", "PART-LE", 0, 0))

	setAskClock(eng, waitRunOut{clock.Real()}) // no answer comes, and the wait runs out
	_, err := eng.RequestEmptyBin(nodeID, "", nil)
	if !errors.Is(err, ErrAskPending) {
		t.Errorf("unanswered REQUEST EMPTY: %v, want ErrAskPending", err)
	}
}

// pushLoader builds an operator-replenished shared produce loader over windows,
// pulling empties from EMPTY-SUPER.
func pushLoader(t *testing.T, id string, windows []string, inbound string) *domain.Loader {
	t.Helper()
	ws := make([]domain.Window, len(windows))
	for i, w := range windows {
		ws[i] = domain.Window{Node: domain.NodeID(w)}
	}
	l, err := domain.NewSharedWindowLoader(domain.LoaderID(id), domain.RoleProduce, domain.ReplenishmentOperator,
		ws, []domain.PayloadCode{"P1"}, domain.WithInboundSource(inbound))
	testutil.MustNoErr(t, err, "build loader")
	return l
}

// waitsAsked is an ask clock that keeps the longest wait asked of it and lets
// none pass.
type waitsAsked struct {
	clock.Clock
	longest *time.Duration
}

func (w waitsAsked) After(d time.Duration) <-chan time.Time {
	*w.longest = max(*w.longest, d)
	return waitRunOut{}.After(d)
}

// TestLoaderPush_DoesNotWaitForItsAnswer: the freed window's push is asked from
// the handler of the message that says the full landed, and Core's answer comes
// on the same reader, so the push sends its ask and returns. Its answer, when it
// comes, is taken.
func TestLoaderPush_DoesNotWaitForItsAnswer(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	eng.setAskKinds([]string{protocol.AskLoaderRetrieve})
	var longest time.Duration
	setAskClock(eng, waitsAsked{clock.Real(), &longest})
	var logged []string
	eng.logFn = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }

	eng.maybeStageLoaderEmpty(pushLoader(t, "LNW", []string{"LNW-W1"}, "EMPTY-SUPER"))
	if longest != 0 || eng.PendingAsks() != 1 {
		t.Errorf("the push waited %v with %d asks out, want no wait and its one ask out", longest, eng.PendingAsks())
	}
	if len(logged) != 0 {
		t.Errorf("the push with its answer still to come logged %q, want nothing", logged)
	}
}

// TestLoaderPush_NoInboundTracePrefix: the no-inbound skip asks Core
// nothing, creates nothing, and says so under the loader_push: prefix.
func TestLoaderPush_NoInboundTracePrefix(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	var debug []string
	eng.debugFn = func(f string, a ...any) { debug = append(debug, fmt.Sprintf(f, a...)) }
	seedWindowNodes(t, db, "LN-PROC", []string{"LN-W1"})
	l := pushLoader(t, "LN", []string{"LN-W1"}, "")

	eng.maybeStageLoaderEmpty(l)
	want := "loader_push: loader=LN skipped — no inbound source (fed directly)"
	if len(debug) != 1 || debug[0] != want {
		t.Errorf("debug trace %v, want exactly [%q]", debug, want)
	}
}
