package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// press_request_test.go: a person's request at a loader is a press: kept until
// Core answers, naming what the station saw, and said where it was made.

// requestStation is a loader of role with two windows, RQ-W1 where bin 9 stands
// and RQ-W2 bare, one order coming to RQ-W2, at a Core that keeps presses (or
// not) and answers none by itself. It returns the window's process nodes.
func requestStation(t *testing.T, role string, keeps bool) (*Engine, map[string]int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	windows := []string{"RQ-W1", "RQ-W2"}
	seedWindowNodes(t, db, "RQ-PROC", windows)
	eng.SetCoreLoaders([]protocol.LoaderInfo{{Name: "RQ", LoaderKey: "loader:RQ", Role: role, Layout: "shared_window",
		Replenishment: "operator", InboundSource: "RQ-MARKET",
		Positions: []protocol.LoaderPosition{{CoreNodeName: windows[0]}, {CoreNodeName: windows[1]}},
		Payloads:  []protocol.LoaderPayloadInfo{{PayloadCode: "PART-A"}, {PayloadCode: "PART-B"}}}})
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: windows[0], Occupied: true, BinID: 9, Epoch: 2}, protocol.NodeBinsRow{Node: windows[1]})
	spotOrder(t, eng, "RQ-KNOWN", protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieveEmpty, DeliveryNode: windows[1]})
	eng.setAskKinds(protocol.AskKinds())
	eng.asks.mu.Lock()
	eng.asks.waitClock = waitRunOut{clock.Real()}
	eng.asks.mu.Unlock()
	coreKeepsPresses(eng, keeps)
	ids := map[string]int64{}
	for _, w := range windows {
		n, err := db.GetProcessNodeByCoreNodeName(w)
		testutil.MustNoErr(t, err, "the node of "+w)
		ids[w] = n.ID
	}
	return eng, ids
}

// requestSent is the request s carries.
func requestSent(t *testing.T, eng *Engine, s *sentPress) (req protocol.LoaderRetrieveRequest) {
	t.Helper()
	for _, key := range []string{protocol.OutboxPress, protocol.SubjectEdgeAsk} {
		rows, err := eng.db.ListOutboxByType(key)
		testutil.MustNoErr(t, err, "the outbox")
		for _, m := range rows {
			if m.ID == s.id {
				_, ask, err := askOnRow(m.Payload)
				testutil.MustNoErr(t, err, "read the request")
				testutil.MustNoErr(t, json.Unmarshal(ask.Body, &req), "decode the request")
			}
		}
	}
	return req
}

// requestSays is what the tile of window says of the last requests made there.
func requestSays(eng *Engine, window string) string {
	if p := eng.LocalNodeBins().RequestsAt(window); p != nil {
		return p.Text
	}
	return ""
}

// created is Core's yes naming its orders, and none made with why.
func created(why string, uuids ...string) protocol.LoaderRetrieveResponse {
	return protocol.LoaderRetrieveResponse{Want: 1, Created: append([]string{}, uuids...), Skipped: why}
}

// theNext is node's runtime's active order, "" for none.
func theNext(t *testing.T, eng *Engine, node int64) string {
	t.Helper()
	rt, err := eng.db.GetProcessNodeRuntime(node)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	testutil.MustNoErr(t, err, "the runtime")
	if rt.ActiveOrderID == nil {
		return ""
	}
	o, err := eng.db.GetOrder(*rt.ActiveOrderID)
	testutil.MustNoErr(t, err, "the active order")
	return o.UUID
}

// TestRequest_IsKeptUntilCoreAnswers: a request pressed while Core is silent
// goes with no expiry, naming the orders the station knew were coming, the bin
// at each window, and what its earlier requests still wait for. Its window says
// it waits, beside what it says of the bin's own press; the same request again
// is not taken once it has left, and another is. Core's yes, however late,
// makes the order the window's next; its none is a refusal there until the next
// request at that window.
func TestRequest_IsKeptUntilCoreAnswers(t *testing.T) {
	t.Parallel()
	eng, at := requestStation(t, "consume", true)
	full := func(window, part string) error { _, err := eng.RequestFullBin(at[window], part); return err }
	var out *PressOut

	err := full("RQ-W1", "PART-A")
	first := onePressOut(t, eng)
	waits := domain.PressWaits("REQUEST FULL PART-A", first.env.Timestamp)
	if !errors.Is(err, ErrAskPending) || !errors.As(err, &out) || err.Error() != waits || requestSays(eng, "RQ-W1") != waits {
		t.Fatalf("pressed = %v, the window says %q; want %q in both", err, requestSays(eng, "RQ-W1"), waits)
	}
	if first.key != protocol.OutboxPress || !first.env.ExpiresAt.IsZero() {
		t.Errorf("sent under %s, expiring %v; want %s, never", first.key, first.env.ExpiresAt, protocol.OutboxPress)
	}
	want := protocol.LoaderSeen{Orders: []string{"RQ-KNOWN"}, Bins: map[string]int64{"RQ-W1": 9, "RQ-W2": 0}}
	if got := requestSent(t, eng, first).Seen; got == nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("it says the station saw %+v, want %+v", got, want)
	}

	testutil.MustNoErr(t, eng.db.AckOutbox(first.id), "it left the station")
	if err := full("RQ-W1", "PART-A"); !errors.As(err, &out) || out.Sent || err.Error() != waits {
		t.Errorf("the same request again = %v, want it not taken: %q", err, waits)
	}
	for _, o := range []struct {
		window, part string
		ahead        int
	}{{"RQ-W1", "PART-B", 0}, {"RQ-W2", "PART-A", 1}} {
		if err := full(o.window, o.part); !errors.Is(err, ErrAskPending) {
			t.Fatalf("a request for %s at %s = %v, want it sent too", o.part, o.window, err)
		}
		sent := pressesOut(t, eng)
		if req := requestSent(t, eng, sent[len(sent)-1]); req.Seen.Ahead != o.ahead || req.PayloadCode != o.part {
			t.Errorf("a request for %s at %s is for %s behind %d, want %d", o.part, o.window, req.PayloadCode, req.Seen.Ahead, o.ahead)
		}
	}
	sent := pressesOut(t, eng)
	if got, want := requestSays(eng, "RQ-W1"), waits+"; "+domain.PressWaits("REQUEST FULL PART-B", sent[1].env.Timestamp); len(sent) != 3 || got != want {
		t.Errorf("%d out, and the window says %q, want %q", len(sent), got, want)
	}

	spotOrder(t, eng, "core-u1-made", protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "RQ-W2"})
	answerPress(t, eng, first, protocol.AnswerOK, created("", "core-u1-made"), "")
	if got := theNext(t, eng, at["RQ-W1"]); got != "core-u1-made" {
		t.Errorf("answered late, the window's next order is %q, want the one Core made", got)
	}
	answerPress(t, eng, sent[1], protocol.AnswerOK, created("one was ordered since"), "")
	if got := requestSays(eng, "RQ-W1"); got != "REQUEST FULL PART-B refused: one was ordered since" {
		t.Errorf("none made, the window says %q", got)
	}
	if err := full("RQ-W1", "PART-A"); !errors.Is(err, ErrAskPending) {
		t.Fatalf("the next request there = %v", err)
	}
	sent = pressesOut(t, eng)
	if got, want := requestSays(eng, "RQ-W1"), domain.PressWaits("REQUEST FULL PART-A", sent[len(sent)-1].env.Timestamp); got != want {
		t.Errorf("after the next request there the window says %q, want %q", got, want)
	}
	if got := tileSays(eng, "RQ-W1"); got != "" {
		t.Errorf("the bin's own press line says %q, want nothing", got)
	}
}

// TestRequest_AnOlderCoreGetsAQuestion: a Core that says nothing of keeping a
// press is asked for AskTTL, as before, and the window says nothing of it; the
// push for a freed window is a question at every Core.
func TestRequest_AnOlderCoreGetsAQuestion(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		keeps bool
		ask   func(eng *Engine, node int64) error
	}{
		"a person's, an older Core": {false, func(eng *Engine, node int64) error { _, err := eng.RequestEmptyBin(node, ""); return err }},
		"a freed window's": {true, func(eng *Engine, _ int64) error {
			dl, err := eng.loaders().LoaderAt("RQ-W1", domain.RoleProduce)
			if err == nil {
				eng.maybeStageLoaderEmpty(dl)
				err = ErrAskPending
			}
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, at := requestStation(t, "produce", c.keeps)
			err := c.ask(eng, at["RQ-W1"])
			s := onePressOut(t, eng)
			var out *PressOut
			if !errors.Is(err, ErrAskPending) || errors.As(err, &out) || s.key != protocol.SubjectEdgeAsk ||
				s.env.ExpiresAt.Sub(s.env.Timestamp) != protocol.AskTTL || requestSays(eng, "RQ-W1") != "" {
				t.Errorf("asked = %v, under %s until %v, and the window says %q; want a question", err, s.key, s.env.ExpiresAt, requestSays(eng, "RQ-W1"))
			}
		})
	}
}

// TestRequest_IsReadBackAtBoot: a station started since says the same line, and
// Core's yes makes the order its window's next. The manual order's request says
// it on the form too, under its window, and the order it made is left as Core
// projected it.
func TestRequest_IsReadBackAtBoot(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		press func(eng *Engine, node int64) error
		next  string // the window's next order after Core's yes
		form  bool
	}{
		"REQUEST EMPTY": {press: func(eng *Engine, node int64) error { _, err := eng.RequestEmptyBin(node, ""); return err }, next: "core-l1-made"},
		"the manual order": {press: func(eng *Engine, node int64) error {
			_, err := eng.CreateRetrieveForAPI(APIRetrieveRequest{ProcessNodeID: &node, RetrieveEmpty: true, DeliveryNode: "RQ-W1", Quantity: 1})
			return err
		}, form: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, at := requestStation(t, "produce", true)
			if err := c.press(first, at["RQ-W1"]); !errors.Is(err, ErrAskPending) {
				t.Fatalf("pressed = %v", err)
			}
			s := onePressOut(t, first)
			eng := testEngine(t, first.db)
			eng.adoptPresses()

			waits := domain.PressWaits("REQUEST EMPTY", s.env.Timestamp)
			var form []domain.TilePress
			if c.form {
				form = []domain.TilePress{{Text: "RQ-W1: " + waits}}
			}
			if got := eng.LocalNodeBins().ManualRequests; requestSays(eng, "RQ-W1") != waits || !reflect.DeepEqual(got, form) {
				t.Errorf("after the restart the window says %q and the form %+v, want %q and %+v", requestSays(eng, "RQ-W1"), got, waits, form)
			}
			spotOrder(t, eng, "core-l1-made", protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieveEmpty, DeliveryNode: "RQ-W1"})
			answerPress(t, eng, s, protocol.AnswerOK, created("", "core-l1-made"), "")
			if got := theNext(t, eng, at["RQ-W1"]); got != c.next || requestSays(eng, "RQ-W1") != "" || len(pressesOut(t, eng)) != 0 {
				t.Errorf("answered, the window's next is %q, it says %q with %d out; want %q, nothing, 0", got, requestSays(eng, "RQ-W1"), len(pressesOut(t, eng)), c.next)
			}
		})
	}
}
