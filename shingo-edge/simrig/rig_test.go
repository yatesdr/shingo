//go:build sim

package simrig

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
)

// rigLog collects what a rig logs.
type rigLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *rigLog) logf(f string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
}

func (l *rigLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// testRig is a Rig whose exits are recorded and whose delays wait on release.
type testRig struct {
	*Rig
	log     *rigLog
	exits   []int
	release chan time.Time
	asked   []time.Duration
}

func newTestRig() *testRig {
	tr := &testRig{log: &rigLog{}, release: make(chan time.Time)}
	tr.Rig = New(tr.log.logf, func(code int) { tr.exits = append(tr.exits, code) },
		func(d time.Duration) <-chan time.Time { tr.asked = append(tr.asked, d); return tr.release })
	return tr
}

// dataWord is a data envelope of subject carrying body.
func dataWord(t *testing.T, id, subject string, body any) *protocol.Envelope {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(protocol.Data{Subject: subject, Body: b})
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.Envelope{Type: protocol.TypeData, ID: id, Payload: p}
}

func landed(t *testing.T, id, node string, bin int64) *protocol.Envelope {
	return dataWord(t, id, protocol.SubjectBinLanded, protocol.BinLanded{BinID: bin, CoreNodeName: node})
}

// handled records the ids of the words the router got.
type handled struct {
	mu  sync.Mutex
	ids []string
}

func (h *handled) next(env *protocol.Envelope) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids = append(h.ids, env.ID)
}

func (h *handled) got() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.ids, ",")
}

// TestRig_UnarmedEveryWordReachesTheRouter: with nothing armed, and after a
// Disarm, every word goes to the router as it came and nothing is logged.
func TestRig_UnarmedEveryWordReachesTheRouter(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	in(landed(t, "w1", "N1", 7))
	in(&protocol.Envelope{Type: protocol.TypeOrderUpdate, ID: "w2", Payload: []byte(`{"order_uuid":"o1"}`)})
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinLanded}); err != nil {
		t.Fatal(err)
	}
	tr.Disarm()
	in(landed(t, "w3", "N1", 7))
	if got := h.got(); got != "w1,w2,w3" {
		t.Fatalf("handled %q; want every word", got)
	}
	for _, l := range tr.log.all() {
		if strings.Contains(l, "#1 fired") {
			t.Fatalf("a rig fired while unarmed: %q", l)
		}
	}
	if len(tr.exits) != 0 || len(tr.asked) != 0 {
		t.Fatalf("unarmed rig exited %v or waited %v", tr.exits, tr.asked)
	}
}

// TestRig_DropActsOnTheNextMatchingWordOnce: a drop for one landing at a node
// passes other kinds and other nodes, drops the first landing at its node with
// a "sim rig: drop" line, and passes the next one: it is done.
func TestRig_DropActsOnTheNextMatchingWordOnce(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinLanded, Node: "N1"}); err != nil {
		t.Fatal(err)
	}
	in(dataWord(t, "pick", protocol.SubjectBinPickedUp, protocol.BinPickedUp{BinID: 7, Location: "N1"}))
	in(landed(t, "other-node", "N2", 7))
	in(landed(t, "lost", "N1", 7))
	in(landed(t, "after", "N1", 8))
	if got := h.got(); got != "pick,other-node,after" {
		t.Fatalf("handled %q; want the landing at N1 dropped and only it", got)
	}
	st := tr.Status()
	if len(st) != 1 || st[0].Fired != 1 || !st[0].Done {
		t.Fatalf("status %+v; want one rig, fired 1, done", st)
	}
	want := "sim rig: drop #1 fired (1 of 1): kind=transit.bin_landed id=lost node=N1 bin=7 was not handled"
	if !contains(tr.log.all(), want) {
		t.Fatalf("log %q lacks %q", tr.log.all(), want)
	}
}

// TestRig_NarrowsOnBinAndOrderAndCounts: a rig narrowed by bin acts only on
// its bin's words, one by order only on its order's, and a count of two acts
// on two.
func TestRig_NarrowsOnBinAndOrderAndCounts(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinPickedUp, Bin: 9, Count: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.TypeOrderDelivered, Order: "o2"}); err != nil {
		t.Fatal(err)
	}
	pick := func(id string, bin int64) *protocol.Envelope {
		return dataWord(t, id, protocol.SubjectBinPickedUp, protocol.BinPickedUp{BinID: bin, Location: "N1"})
	}
	delivered := func(id, order string) *protocol.Envelope {
		return &protocol.Envelope{Type: protocol.TypeOrderDelivered, ID: id, Payload: []byte(`{"order_uuid":"` + order + `"}`)}
	}
	in(pick("p8", 8))
	in(pick("p9a", 9))
	in(delivered("d1", "o1"))
	in(pick("p9b", 9))
	in(delivered("d2", "o2"))
	in(pick("p9c", 9))
	if got := h.got(); got != "p8,d1,p9c" {
		t.Fatalf("handled %q; want bin 9's first two pickups and order o2's delivery dropped", got)
	}
}

// TestRig_NarrowsADeliveryOnItsDeliveryNode: node= reads an order.delivered's
// delivery_node, so a landing and its delivery can both be dropped at one
// seat, and the seat repair's slow pass is what binds the cart.
func TestRig_NarrowsADeliveryOnItsDeliveryNode(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.TypeOrderDelivered, Node: "N1"}); err != nil {
		t.Fatal(err)
	}
	delivered := func(id, node string) *protocol.Envelope {
		b, err := json.Marshal(protocol.OrderDelivered{OrderUUID: "o-" + id, DeliveryNode: node})
		if err != nil {
			t.Fatal(err)
		}
		return &protocol.Envelope{Type: protocol.TypeOrderDelivered, ID: id, Payload: b}
	}
	in(delivered("d-n2", "N2"))
	in(delivered("d-n1", "N1"))
	in(delivered("d-n1-again", "N1"))
	if got := h.got(); got != "d-n2,d-n1-again" {
		t.Fatalf("handled %q; want only the first delivery to N1 dropped", got)
	}
}

// TestRig_NarrowsAnAnswerOnItsAsk: an edge.answer rig with an ask acts on the
// answers to that ask alone (the answer body's kind), and one with an ask on
// another kind is refused at Arm, where it could never fire.
func TestRig_NarrowsAnAnswerOnItsAsk(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectEdgeAnswer, Ask: protocol.AskChangeoverAct}); err != nil {
		t.Fatal(err)
	}
	answer := func(id, ask string) *protocol.Envelope {
		return dataWord(t, id, protocol.SubjectEdgeAnswer, protocol.EdgeAnswer{Kind: ask, Status: protocol.AnswerOK})
	}
	in(answer("look", protocol.AskChangeoverLook))
	in(answer("act", protocol.AskChangeoverAct))
	in(answer("act-again", protocol.AskChangeoverAct))
	if got := h.got(); got != "look,act-again" {
		t.Fatalf("handled %q; want only the first answer to %s dropped", got, protocol.AskChangeoverAct)
	}
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinLanded, Ask: protocol.AskChangeoverAct}); err == nil {
		t.Fatal("an ask on a transit.bin_landed rig was armed; want it refused")
	}
}

// TestRig_DelayHandsTheWordOnLateAndInOrder: a delay rig asks the clock for
// its delay, hands its word to the router only once the clock answers, and
// the word behind it waits its turn.
func TestRig_DelayHandsTheWordOnLateAndInOrder(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionDelay, Kind: protocol.SubjectBinPickedUp, Delay: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { // the Edge's reader: one word at a time
		in(dataWord(t, "late", protocol.SubjectBinPickedUp, protocol.BinPickedUp{BinID: 7, Location: "N1"}))
		in(landed(t, "behind", "N2", 8))
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !contains(tr.log.all(), "sim rig: delay #1 fired (1 of 1): kind=transit.bin_picked_up id=late node=N1 bin=7 held 2s on the sim clock; every word behind it waits") {
		if time.Now().After(deadline) {
			t.Fatalf("the delay never fired; log %q", tr.log.all())
		}
		time.Sleep(time.Millisecond)
	}
	if got := h.got(); got != "" {
		t.Fatalf("handled %q before the clock answered", got)
	}
	tr.release <- time.Time{}
	<-done
	if got := h.got(); got != "late,behind" {
		t.Fatalf("handled %q; want the late word, then the one behind it", got)
	}
	if len(tr.asked) != 1 || tr.asked[0] != 2*time.Second {
		t.Fatalf("asked the clock for %v; want one 2s wait", tr.asked)
	}
	if !contains(tr.log.all(), "sim rig: delay #1 applied kind=transit.bin_picked_up id=late node=N1 bin=7") {
		t.Fatalf("log %q lacks the applied line", tr.log.all())
	}
}

// TestRig_KillExitsBeforeTheHandler: a kill rig logs, exits with
// KillExitCode, and never hands its word to the router.
func TestRig_KillExitsBeforeTheHandler(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	if _, err := tr.Arm(Spec{Action: ActionKill, Kind: protocol.SubjectBinLanded, Node: "N1"}); err != nil {
		t.Fatal(err)
	}
	in(landed(t, "lost", "N1", 7))
	if len(tr.exits) != 1 || tr.exits[0] != KillExitCode {
		t.Fatalf("exits %v; want one exit with %d", tr.exits, KillExitCode)
	}
	if got := h.got(); got != "" {
		t.Fatalf("the router got %q; a killed Edge handles nothing", got)
	}
	if !contains(tr.log.all(), "sim rig: kill #1 fired: kind=transit.bin_landed id=lost node=N1 bin=7 read and not handled; the Edge exits 3") {
		t.Fatalf("log %q lacks the kill line", tr.log.all())
	}
}

// TestRig_DisarmNamesARigThatNeverFired: a rig that met no word reads fired 0
// in Status, and Disarm logs it; a done rig is not logged.
func TestRig_DisarmNamesARigThatNeverFired(t *testing.T) {
	tr := newTestRig()
	in := tr.Wrap((&handled{}).next)
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinLanded, Node: "N1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Arm(Spec{Action: ActionDrop, Kind: protocol.SubjectBinLanded, Node: "NOWHERE", Count: 2}); err != nil {
		t.Fatal(err)
	}
	in(landed(t, "w1", "N1", 7))
	st := tr.Status()
	if len(st) != 2 || st[1].Fired != 0 || st[1].Done {
		t.Fatalf("status %+v; want the second rig unfired", st)
	}
	tr.Disarm()
	never := "sim rig: disarmed #2 drop kind=transit.bin_landed node=NOWHERE count=2 having fired 0 of 2: it did not meet the words it was armed for"
	if !contains(tr.log.all(), never) {
		t.Fatalf("log %q lacks %q", tr.log.all(), never)
	}
	for _, l := range tr.log.all() {
		if strings.HasPrefix(l, "sim rig: disarmed #1") {
			t.Fatalf("a done rig was logged as unfired: %q", l)
		}
	}
	if len(tr.Status()) != 0 {
		t.Fatalf("status after Disarm: %+v", tr.Status())
	}
}

// TestRig_ArmRefusesWhatCannotFireAsNamed: a rig with no kind, an unknown
// action, a delay with no delay, a drop with one, a kill of two words, or a
// negative count is refused and nothing is armed.
func TestRig_ArmRefusesWhatCannotFireAsNamed(t *testing.T) {
	for name, spec := range map[string]Spec{
		"no kind":             {Action: ActionDrop},
		"unknown action":      {Action: "swallow", Kind: protocol.SubjectBinLanded},
		"delay of nothing":    {Action: ActionDelay, Kind: protocol.SubjectBinLanded},
		"drop with a delay":   {Action: ActionDrop, Kind: protocol.SubjectBinLanded, Delay: time.Second},
		"kill of two":         {Action: ActionKill, Kind: protocol.SubjectBinLanded, Count: 2},
		"negative count":      {Action: ActionDrop, Kind: protocol.SubjectBinLanded, Count: -1},
		"poll kill at 0":      {Action: ActionKillMidPoll},
		"poll kill of a word": {Action: ActionKillMidPoll, Kind: protocol.SubjectBinLanded, Statement: 2},
		"poll kill at a node": {Action: ActionKillMidPoll, Node: "N1", Statement: 2},
		"poll kill of two":    {Action: ActionKillMidPoll, Statement: 2, Count: 2},
		"drop at a statement": {Action: ActionDrop, Kind: protocol.SubjectBinLanded, Statement: 2},
	} {
		tr := newTestRig()
		if _, err := tr.Arm(spec); err == nil {
			t.Errorf("%s: armed %+v; want it refused", name, spec)
		}
		if len(tr.Status()) != 0 || tr.live.Load() != 0 || tr.pollLive.Load() != 0 {
			t.Errorf("%s: a refused spec left a rig armed", name)
		}
	}
}

// TestRig_KillMidPollExitsBeforeTheStatementAfterN: a kill-mid-poll rig at 2
// counts no statement outside a counted poll, nor the rest of a poll it was
// armed during; a poll that commits after one statement is counted short, once
// logged; the next poll's statements 1 and 2 are sent, and before its third
// the rig logs its firing and exits 3, once. It never acts on a word.
func TestRig_KillMidPollExitsBeforeTheStatementAfterN(t *testing.T) {
	tr := newTestRig()
	h := &handled{}
	in := tr.Wrap(h.next)
	tr.PollBegun("point 3") // a poll under way as the rig is armed
	if _, err := tr.Arm(Spec{Action: ActionKillMidPoll, Statement: 2}); err != nil {
		t.Fatal(err)
	}
	send := func(qs ...string) {
		for _, q := range qs {
			if err := tr.Statement(q); err != nil {
				t.Fatalf("the rig failed %q: %v", q, err)
			}
		}
	}
	send("UPDATE a", "UPDATE b", "COMMIT") // the rest of the poll under way
	tr.PollEnded()
	send("SELECT outside", "UPDATE outside", "UPDATE outside")
	in(landed(t, "w1", "N1", 7))
	tr.PollBegun("point 3")
	send("INSERT a", "COMMIT")
	tr.PollEnded()
	if len(tr.exits) != 0 {
		t.Fatalf("exits %v before a poll reached statement 3", tr.exits)
	}
	if st := tr.Status(); len(st) != 1 || st[0].Short != 1 || st[0].Fired != 0 {
		t.Fatalf("status %+v; want one poll short, none fired", st)
	}
	tr.PollBegun("counter 9")
	send("INSERT a", "UPDATE b")
	if len(tr.exits) != 0 {
		t.Fatalf("exits %v after statement 2", tr.exits)
	}
	send("INSERT INTO   station_log (era, id)\n VALUES (?, ?)")
	if len(tr.exits) != 1 || tr.exits[0] != KillExitCode {
		t.Fatalf("exits %v; want one exit with %d before statement 3", tr.exits, KillExitCode)
	}
	send("UPDATE c", "COMMIT")
	tr.PollEnded()
	tr.PollBegun("point 3")
	send("A", "B", "C", "D")
	if len(tr.exits) != 1 {
		t.Fatalf("exits %v; a kill acts once", tr.exits)
	}
	if st := tr.Status(); len(st) != 1 || !st[0].Done || st[0].Fired != 1 {
		t.Fatalf("status %+v; want the rig done", st)
	}
	if got := h.got(); got != "w1" {
		t.Fatalf("handled %q; a poll rig acts on no word", got)
	}
	for _, want := range []string{
		"sim rig: armed #1 kill-mid-poll kind=counted_poll statement=2 count=1",
		"sim rig: kill-mid-poll #1: the counted poll of point 3 committed after 1 statements, before statement 3; it waits for a poll that reaches it",
		"sim rig: kill-mid-poll #1 fired: the counted poll of counter 9 sent 2 statements and none committed; " +
			"killed before INSERT INTO station_log (era, id) VALUES (?, ?); the Edge exits 3",
	} {
		if !contains(tr.log.all(), want) {
			t.Errorf("log %q lacks %q", tr.log.all(), want)
		}
	}
	if n := len(tr.log.all()); n != 3 {
		t.Errorf("logged %d lines; want the arm, one short poll and the firing: %q", n, tr.log.all())
	}
}

// TestRig_AKillMidPollThatNeverFiredIsNamedAtDisarm: a kill-mid-poll rig no
// poll reached reads not done, and Disarm logs it.
func TestRig_AKillMidPollThatNeverFiredIsNamedAtDisarm(t *testing.T) {
	tr := newTestRig()
	if _, err := tr.Arm(Spec{Action: ActionKillMidPoll, Statement: 40}); err != nil {
		t.Fatal(err)
	}
	tr.PollBegun("point 3")
	_ = tr.Statement("UPDATE a")
	_ = tr.Statement("COMMIT")
	tr.PollEnded()
	st := tr.Disarm()
	if len(st) != 1 || st[0].Done || st[0].Short != 1 {
		t.Fatalf("disarmed %+v; want one rig, not done, one poll short", st)
	}
	never := "sim rig: disarmed #1 kill-mid-poll kind=counted_poll statement=40 count=1 having fired 0 of 1: it did not meet the words it was armed for"
	if !contains(tr.log.all(), never) {
		t.Fatalf("log %q lacks %q", tr.log.all(), never)
	}
	if tr.pollLive.Load() != 0 || len(tr.exits) != 0 {
		t.Fatalf("after Disarm: %d poll rigs live, exits %v", tr.pollLive.Load(), tr.exits)
	}
}

func contains(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}
