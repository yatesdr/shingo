package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/internal/askbridge"
	"shingoedge/orders"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/stationlog"
)

// core_bridge_test.go: a test's stub Core, reached the way the Edge reaches
// Core, by the ask pair. Engine tests stand a stub Core up as an httptest
// server answering the machine doors' paths (bin-load, bin-count, bin-clear,
// bin-quality-hold, clear-home); Core answers those acts as asks only, each
// through its door's one body (shingo-core www.Doors), so the stub's answer to
// a path is Core's answer to that kind of ask. bridgeCore carries each ask to
// the stub and its status, sentence, body and rows back as the answer; a stub
// that cannot be reached answers nothing (ErrAskPending).

// bridgedKinds are the kinds the stubs answer, with the path each is posted to.
var bridgedKinds = askbridge.Paths

// bridgeCore makes eng's Core the stub at url for the test's life: Core has
// been heard from (its catalog arrived, the press-index changeover's gate),
// the last ack names the bridged kinds, and each such ask is answered by the
// stub. An empty url is no Core: nothing is bridged and those kinds are
// refused. The answer comes in the asking goroutine, not from a poll:
// enqueue writes the ask's row and await takes its wait from the ask book's
// clock (ask.go), and the bridge is that clock (askBridge), whose After
// carries the bridged asks to the stub before handing back the wrapped
// clock's wait. A clock a test sets with setAskClock goes under the bridge.
func bridgeCore(t *testing.T, eng *Engine, url string) {
	t.Helper()
	if url == "" {
		return
	}
	installAskBridge(t, eng, strings.TrimRight(url, "/"))
}

// installAskBridge is bridgeCore's work: the bridged kinds answered, and the
// bridge wrapped round the ask book's wait clock. An empty url is a Core that
// takes each bridged ask and answers none (coreNeverAnswers).
func installAskBridge(t *testing.T, eng *Engine, url string) {
	t.Helper()
	coreAnswersToo(eng, slices.Collect(maps.Keys(bridgedKinds))...)
	eng.asks.mu.Lock()
	b := &askBridge{t: t, eng: eng, client: &http.Client{Timeout: 5 * time.Second}, url: url,
		inner: eng.asks.waitClock}
	eng.asks.waitClock = b
	eng.asks.mu.Unlock()
	// The test's end ends the bridge, as it stopped the poll: an ask after it
	// waits on inner alone.
	t.Cleanup(func() { b.done.Store(true) })
	eng.SetPayloadBinTypes(eng.PayloadBinTypes())
}

// askBridge is the ask book's wait clock while a stub Core is bridged (see
// bridgeCore): After carries the bridged asks on the outbox to the stub, then
// waits on inner, the clock the taps waited on before (nil: the wall clock).
// A second bridge on one engine wraps the first, so the newest answers first.
type askBridge struct {
	t      *testing.T
	eng    *Engine
	client *http.Client
	url    string
	mu     sync.Mutex // guards inner: setAskClock writes it beside a tap's wait
	inner  clock.Clock
	done   atomic.Bool // the test has ended: answer nothing more
	// changeover, when set, is a changeover Core answering in process in
	// place of the stub (installChangeoverCore).
	changeover *changeoverCore
}

func (b *askBridge) waits() clock.Clock {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inner == nil {
		return clock.Real()
	}
	return b.inner
}

func (b *askBridge) setInner(c clock.Clock) {
	b.mu.Lock()
	b.inner = c
	b.mu.Unlock()
}

func (b *askBridge) Now() time.Time                         { return b.waits().Now() }
func (b *askBridge) NewTicker(d time.Duration) clock.Ticker { return b.waits().NewTicker(d) }

// After answers the bridged asks on the outbox (a changeover Core's in
// process, the stub's over HTTP), then waits d on inner. A changeover's asks
// are answered only within a tap's wait: an ask that waits for nothing may be
// sent under the cells' locks (CONFIRM's made seats), and START's answer plans
// under them.
func (b *askBridge) After(d time.Duration) <-chan time.Time {
	switch {
	case b.done.Load():
	case b.changeover != nil:
		if d > 0 {
			b.changeover.answer(b.t, b.eng)
		}
	default:
		bridgeAsks(b.t, b.eng, b.client, b.url)
	}
	return b.waits().After(d)
}

// changeoverCore is a test's Core for a changeover's two asks
// (protocol.AskChangeoverLook, AskChangeoverAct), answered in process from
// the outbox as the bridge answers its kinds: each ask is recorded, and
// answered OK with the orders orders gives for it, coreLikePicks when nil;
// refuseAct refuses the act with its sentence, refuseCancel a CANCEL's alone;
// holdAct leaves each act unanswered, as a Core whose answer is to come. The
// act ends on the Edge each order it answers ended, as Core's order.cancelled
// would (coded protocol.TermNotNeeded); a redirected one is left running.
// testEngine installs one, so a START in a test meets a Core that acts.
type changeoverCore struct {
	mu           sync.Mutex
	asks         []changeoverAsked
	orders       func(kind string, ask protocol.ChangeoverAsk) []protocol.ChangeoverOrder
	refuseAct    string
	refuseCancel string
	holdAct      bool
}

// holdActs sets whether the Core leaves its acts unanswered (holdAct).
func (c *changeoverCore) holdActs(hold bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.holdAct = hold
}

// refuseCancels sets the sentence the Core refuses a CANCEL's act with, ""
// for none (refuseCancel).
func (c *changeoverCore) refuseCancels(sentence string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuseCancel = sentence
}

// pickNothing is a changeover Core that picks no order.
func pickNothing(string, protocol.ChangeoverAsk) []protocol.ChangeoverOrder { return nil }

// coreLikePicks is dispatch.ChangeoverOrders as far as the Edge's rows show
// it: each live order of the ask's process not of ask.Origin (of it alone, for
// a CANCEL's ask.OnlyOrigin), not delivered,
// and still the process's at one of the ask's nodes (protocol.Departed over
// its rest: a complex order's stored steps until the Edge marks it departed, a
// plain one's lift done once it is with the fleet); unheard, the orders whose
// create comes after the ask in the outbox, are not at Core yet. One staged
// bringing a bin to the node is sent home, a faulted one called out, a plain
// one carrying from the node recovered, any other cancelled.
func coreLikePicks(eng *Engine, ask protocol.ChangeoverAsk, unheard map[string]bool) []protocol.ChangeoverOrder {
	live, err := eng.db.ListActiveOrders()
	if err != nil {
		return nil
	}
	var out []protocol.ChangeoverOrder
	for _, o := range live {
		if unheard[o.UUID] || o.Departed || o.Status == protocol.StatusDelivered ||
			(ask.OnlyOrigin && o.OriginID != ask.Origin) ||
			(!ask.OnlyOrigin && ask.Origin != "" && o.OriginID == ask.Origin) {
			continue
		}
		flown := protocol.ChangeoverStartActionFor(o.Status) == protocol.ChangeoverStartBlock
		rest, err := eng.storedStepsOf(o.ID)
		if err != nil || len(rest) == 0 {
			rest = []protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: o.SourceNode},
				{Action: protocol.ActionDropoff, Node: o.DeliveryNode}}
			if flown {
				rest = rest[1:]
			}
		}
		node := ""
		for _, n := range ask.Nodes {
			if n != "" && !protocol.Departed(rest, n) {
				node = n
			}
		}
		if node == "" {
			continue
		}
		verdict := protocol.ChangeoverCancel
		switch {
		case o.Status == protocol.StatusStaged && o.DeliveryNode == node:
			verdict = protocol.ChangeoverRedirect
		case o.Status == protocol.StatusFaulted:
			verdict = protocol.ChangeoverFaulted
		case flown && o.OrderType != protocol.OrderTypeComplex && o.SourceNode == node:
			verdict = protocol.ChangeoverRecover
		}
		out = append(out, protocol.ChangeoverOrder{OrderUUID: o.UUID, Node: node, Robot: o.RobotID, Verdict: verdict})
	}
	return out
}

// createdAfter is the UUIDs of the orders whose create is on the outbox after
// position i of msgs: Core hears of them only after the message at i.
func createdAfter(msgs []storemsg.Message, i int) map[string]bool {
	out := map[string]bool{}
	for _, m := range msgs[i+1:] {
		if m.MsgType != protocol.TypeOrderRequest && m.MsgType != protocol.TypeComplexOrderRequest {
			continue
		}
		var env protocol.Envelope
		var body struct {
			OrderUUID string `json:"order_uuid"`
		}
		if json.Unmarshal(m.Payload, &env) == nil && json.Unmarshal(env.Payload, &body) == nil && body.OrderUUID != "" {
			out[body.OrderUUID] = true
		}
	}
	return out
}

// changeoverAsked is one ask the changeover Core took.
type changeoverAsked struct {
	kind string
	ask  protocol.ChangeoverAsk
}

// installChangeoverCore makes eng's Core answer the changeover asks for the
// test's life (changeoverCore), under any ask clock a test sets later.
func installChangeoverCore(t *testing.T, eng *Engine) *changeoverCore {
	t.Helper()
	c := &changeoverCore{}
	answerChangeovers(eng)
	eng.asks.mu.Lock()
	b := &askBridge{t: t, eng: eng, inner: eng.asks.waitClock, changeover: c}
	eng.asks.waitClock = b
	eng.asks.mu.Unlock()
	changeoverCores.Store(eng, c)
	t.Cleanup(func() { b.done.Store(true); changeoverCores.Delete(eng) })
	return c
}

// kindsNow is the ask kinds eng's Core is known to answer.
func kindsNow(eng *Engine) []string {
	return slices.DeleteFunc(protocol.AskKinds(), func(k string) bool { return !eng.CoreAnswers(k) })
}

// ackSays is what eng's link takes from an ack: the kinds Core answers, and
// whether it checks late presses and takes them from the log. It comes when the
// last one did, or now, and goes no further than the link.
func ackSays(eng *Engine, kinds []string, keeps bool) {
	at, stamp := eng.link.LastAck()
	if at.IsZero() {
		at = eng.feeds.clock()
	}
	ack := &protocol.EdgeHeartbeatAck{ServerTS: stamp, Asks: kinds, Acts: actsOf(kinds, keeps)}
	if eng.CoreSpeaksFeeds() {
		ack.Feeds = map[string]string{}
	}
	eng.link.Ack(ack, at, time.Time{})
}

// setAskKinds is an ack naming kinds, as far as the asks go, from a Core that
// takes presses from the log if it checked a late one.
func (e *Engine) setAskKinds(kinds []string) {
	ackSays(e, kinds, e.link.ChecksLate())
	asksOnAck(e)
}

// actsOf is the kinds of act a Core that answers kinds takes from a station's log:
// each it has of them, or none at one that takes no press so. One that has none of
// them takes some other: every Core that checks a late press takes acts.
func actsOf(kinds []string, keeps bool) []string {
	if !keeps {
		return nil
	}
	acts := slices.DeleteFunc(slices.Clone(actKinds), func(k string) bool { return !slices.Contains(kinds, k) })
	if len(acts) == 0 {
		return []string{"an act of another kind"}
	}
	return acts
}

// coreTakesPresses is an ack saying whether Core takes a press from the station's
// log, as far as the presses go, from a Core that answers the kinds it did, at a
// station that ships its log.
func coreTakesPresses(eng *Engine, keeps bool) {
	ackSays(eng, kindsNow(eng), keeps)
	if eng.logShipper.Load() == nil {
		shipsItsLog(eng)
	}
}

// coreAnswersToo has eng's Core known to answer kinds beside those it is known
// to: by an ack once this run has had one, else as the run before knew it.
func coreAnswersToo(eng *Engine, kinds ...string) {
	kinds = append(kindsNow(eng), kinds...)
	if eng.link.Heard() {
		ackSays(eng, kinds, eng.link.ChecksLate())
		return
	}
	restoreWord(eng, kinds, eng.link.ChecksLate())
}

// restoreWord is the run before's word of Core read back at eng's start: the
// kinds it answered and whether it took presses from the log. It has no station name,
// so the word the next ack brings is not the same one and gets its row.
func restoreWord(eng *Engine, kinds []string, keeps bool) {
	body, err := json.Marshal(map[string]any{"asks": kinds, "acts": actsOf(kinds, keeps)})
	if err == nil {
		err = eng.link.Restore(string(body))
	}
	if err != nil {
		panic(err) // a fixture's own word
	}
}

// answerChangeovers adds the changeover kinds to the kinds eng's Core is known
// to answer, after a test set its own (setAskKinds replaces them all).
func answerChangeovers(eng *Engine) {
	coreAnswersToo(eng, protocol.AskChangeoverLook, protocol.AskChangeoverAct)
}

// beforeAnyAck puts eng as before Core's first heartbeat ack, with nothing kept
// of an earlier one: no kind known, testEngine's changeover kinds included, nor
// whether Core checks a late press.
func beforeAnyAck(eng *Engine) { eng.link = newCoreLink(eng) }

// lastRunsWord puts eng as a restart before Core's first ack: Core answered
// kinds in the run before, and took each that is a press from the log.
func lastRunsWord(t *testing.T, eng *Engine, kinds ...string) {
	t.Helper()
	beforeAnyAck(eng)
	restoreWord(eng, kinds, true)
}

// changeoverCores is each test engine's changeover Core (coreFor).
var changeoverCores sync.Map

// coreFor is eng's changeover Core, installed by testEngine.
func coreFor(t *testing.T, eng *Engine) *changeoverCore {
	t.Helper()
	c, ok := changeoverCores.Load(eng)
	if !ok {
		t.Fatal("the engine has no changeover Core (installChangeoverCore)")
	}
	return c.(*changeoverCore)
}

// end is Core's word on an order its act for process ended, in the words Core's
// act writes (dispatch's changeoverAct): order.update cancelled when the row's
// status is Core's versioned word, then order.cancelled.
func (c *changeoverCore) end(t *testing.T, eng *Engine, process string, o protocol.ChangeoverOrder) {
	t.Helper()
	why := "changeover of process " + process + ": " + o.Why
	if row, err := eng.db.GetOrderByUUID(o.OrderUUID); err == nil && row.CoreVersion > 0 {
		testutil.MustNoErr(t, eng.orderMgr.ApplyCoreWord(o.OrderUUID, orders.CoreWord{Status: protocol.StatusCancelled,
			Version: row.CoreVersion + 1, Detail: why}), "Core's order.update")
	}
	if err := eng.orderMgr.HandleCancelledNotice(&protocol.OrderCancelled{OrderUUID: o.OrderUUID,
		Reason: why, Code: protocol.TermNotNeeded}); err != nil {
		t.Logf("the changeover Core's cancel of %s: %v", o.OrderUUID, err)
	}
}

// takesHome is Core's new steps for each order id its act sent home, taking
// its bin off the cell: the Edge stamps it departed (planRowOf) and announces
// it (orders.Manager.OnDeparted, onCoreDeparted), the changeover's one point.
func (c *changeoverCore) takesHome(t *testing.T, eng *Engine, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		_, err := eng.db.MarkOrderDeparted(id, clock.Now())
		testutil.MustNoErr(t, err, "the order sent home, off the cell")
		o, err := eng.db.GetOrder(id)
		testutil.MustNoErr(t, err, "the order sent home")
		eng.onCoreDeparted(o)
	}
}

// taken is every changeover ask the Core took, in order.
func (c *changeoverCore) taken() []changeoverAsked {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]changeoverAsked(nil), c.asks...)
}

// answer takes each changeover ask off eng's outbox and answers it.
func (c *changeoverCore) answer(t *testing.T, eng *Engine) {
	msgs, err := eng.db.ListPendingOutbox(100)
	if err != nil {
		return // the test's db is closing
	}
	for i, m := range msgs {
		if m.MsgType != protocol.SubjectEdgeAsk {
			continue
		}
		var env protocol.Envelope
		var data protocol.Data
		var ask protocol.EdgeAsk
		var body protocol.ChangeoverAsk
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &data) != nil ||
			json.Unmarshal(data.Body, &ask) != nil || (ask.Kind != protocol.AskChangeoverLook &&
			ask.Kind != protocol.AskChangeoverAct) || json.Unmarshal(ask.Body, &body) != nil {
			continue
		}
		c.mu.Lock()
		held := c.holdAct && ask.Kind == protocol.AskChangeoverAct
		c.mu.Unlock()
		if held {
			continue
		}
		if err := eng.db.AckOutbox(m.ID); err != nil {
			t.Errorf("take the %s ask off the outbox: %v", ask.Kind, err)
			continue
		}
		c.mu.Lock()
		c.asks = append(c.asks, changeoverAsked{kind: ask.Kind, ask: body})
		orders, refuse := c.orders, c.refuseAct
		if body.OnlyOrigin && c.refuseCancel != "" {
			refuse = c.refuseCancel
		}
		c.mu.Unlock()
		act := ask.Kind == protocol.AskChangeoverAct
		a := &protocol.EdgeAnswer{Kind: ask.Kind, Status: protocol.AnswerOK}
		if act && refuse != "" {
			a.Status, a.Sentence = protocol.AnswerRefused, refuse
		} else {
			got := protocol.ChangeoverOrders{Process: body.Process, Changeover: body.Changeover,
				OnlyOrigin: body.OnlyOrigin}
			if orders != nil {
				got.Orders = orders(ask.Kind, body)
			} else {
				got.Orders = coreLikePicks(eng, body, createdAfter(msgs, i))
			}
			for _, o := range got.Orders {
				if act && o.Verdict != protocol.ChangeoverRedirect {
					c.end(t, eng, body.Process, o)
				}
			}
			raw, err := json.Marshal(got)
			testutil.MustNoErr(t, err, "encode the changeover answer")
			a.Body = raw
		}
		eng.HandleEdgeAnswer(answerTo(&env), a)
	}
}

// outboxAsk is one ask still on an outbox, unsent or its answer still to come,
// by its row, with its body and its envelope.
type outboxAsk[T any] struct {
	id  int64
	ask T
	env protocol.Envelope
}

// asksOnOutbox is each ask of kind still pending on eng's outbox, in order.
func asksOnOutbox[T any](t *testing.T, eng *Engine, kind string) []outboxAsk[T] {
	t.Helper()
	msgs, err := eng.db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "the outbox")
	var out []outboxAsk[T]
	for _, m := range msgs {
		var env protocol.Envelope
		var data protocol.Data
		var ask protocol.EdgeAsk
		var body T
		if m.MsgType != protocol.SubjectEdgeAsk || json.Unmarshal(m.Payload, &env) != nil ||
			json.Unmarshal(env.Payload, &data) != nil || json.Unmarshal(data.Body, &ask) != nil ||
			ask.Kind != kind || json.Unmarshal(ask.Body, &body) != nil {
			continue
		}
		out = append(out, outboxAsk[T]{id: m.ID, ask: body, env: env})
	}
	return out
}

// outboxAct is a changeover act on an outbox.
type outboxAct = outboxAsk[protocol.ChangeoverAsk]

// actsOnOutbox is each changeover act still pending on eng's outbox.
func actsOnOutbox(t *testing.T, eng *Engine) []outboxAct {
	t.Helper()
	return asksOnOutbox[protocol.ChangeoverAsk](t, eng, protocol.AskChangeoverAct)
}

// coreKeepsSpots makes eng's Core one that answers spare.keep, as an ack naming
// it would. spareAsks reads what it is asked; takeSpareAsks answers.
func coreKeepsSpots(eng *Engine) { coreAnswersToo(eng, protocol.AskSpareKeep) }

// spareAsks is every spare.keep eng has out and unanswered, in order.
func spareAsks(t *testing.T, eng *Engine) []protocol.SpareKeepRequest {
	t.Helper()
	var out []protocol.SpareKeepRequest
	for _, a := range asksOnOutbox[protocol.SpareKeepRequest](t, eng, protocol.AskSpareKeep) {
		out = append(out, a.ask)
	}
	return out
}

// takeSpareAsks is spareAsks, each taken off the outbox and answered with did.
func takeSpareAsks(t *testing.T, eng *Engine, did protocol.SpareKeepResponse) []protocol.SpareKeepRequest {
	t.Helper()
	raw, err := json.Marshal(did)
	testutil.MustNoErr(t, err, "encode Core's answer")
	return answerSpareAsks(t, eng, protocol.EdgeAnswer{Status: protocol.AnswerOK, Body: raw})
}

// answerSpareAsks is takeSpareAsks with the whole of Core's answer.
func answerSpareAsks(t *testing.T, eng *Engine, a protocol.EdgeAnswer) []protocol.SpareKeepRequest {
	t.Helper()
	a.Kind = protocol.AskSpareKeep
	var out []protocol.SpareKeepRequest
	for _, ask := range asksOnOutbox[protocol.SpareKeepRequest](t, eng, protocol.AskSpareKeep) {
		testutil.MustNoErr(t, eng.db.AckOutbox(ask.id), "take the ask off the outbox")
		out = append(out, ask.ask)
		eng.HandleEdgeAnswer(answerTo(&ask.env), &a)
	}
	return out
}

// bridgeAsks carries every bridged ask on eng's outbox to the stub once, and every
// press of a bridged kind that waits in its log.
func bridgeAsks(t *testing.T, eng *Engine, client *http.Client, url string) {
	bridgeActs(eng, client, url)
	msgs, err := eng.db.ListPendingOutbox(100)
	if err != nil {
		return // the test's db is closing
	}
	for _, m := range msgs {
		if m.MsgType != protocol.SubjectEdgeAsk {
			continue
		}
		var env protocol.Envelope
		var data protocol.Data
		var ask protocol.EdgeAsk
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &data) != nil ||
			json.Unmarshal(data.Body, &ask) != nil {
			continue
		}
		path, ok := bridgedKinds[ask.Kind]
		if !ok {
			continue
		}
		if err := eng.db.AckOutbox(m.ID); err != nil {
			t.Errorf("take the %s ask off the outbox: %v", ask.Kind, err)
			continue
		}
		if url == "" {
			continue // no Core answers (coreNeverAnswers)
		}
		if a := stubSays(client, url+path, ask.Kind, ask.Body); a != nil {
			eng.HandleEdgeAnswer(answerTo(&env), a)
		}
	}
}

// bridgedActs is each press the stub has had: what its answer does may ask Core too,
// before the answer's own row is written.
var bridgedActs sync.Map

// bridgeActs has the stub answer each press that waits in eng's log, once, in order.
func bridgeActs(eng *Engine, client *http.Client, url string) {
	acts, err := stationlog.ReadActs(eng.db.DB)
	if err != nil || url == "" {
		return // the test's db is closing, or no Core answers
	}
	for _, act := range acts {
		if path, ok := bridgedKinds[act.Kind]; ok && act.Answer == nil {
			if _, had := bridgedActs.LoadOrStore(act.Act, true); had {
				continue
			}
			if a := stubSays(client, url+path, act.Kind, act.Ask); a != nil {
				eng.HandleEdgeAnswer(&protocol.Envelope{CorID: act.Act}, askbridge.OfAct(a, act.Act, act.Ref.Era, act.Ref.ID))
			}
		}
	}
}

// stubSays is the stub's answer to an ask of kind, nil where it is not there: Core
// never answers.
func stubSays(client *http.Client, url, kind string, ask []byte) *protocol.EdgeAnswer {
	resp, err := client.Post(url, "application/json", bytes.NewReader(ask))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	return bridgedAnswer(kind, resp.StatusCode, askbridge.WithTrip(kind, raw))
}

// bridgedAnswer is the stub's reply as Core's answer: its status, its body,
// and for a refusal (a non-200, or a 200 whose body says status "error") the
// sentence (detail, else error, else the status) and the rows.
func bridgedAnswer(kind string, status int, raw []byte) *protocol.EdgeAnswer {
	a := &protocol.EdgeAnswer{Kind: kind, Status: status}
	if json.Valid(raw) {
		a.Body = json.RawMessage(bytes.TrimSpace(raw))
	}
	var shape struct {
		Status string                 `json:"status"`
		Detail string                 `json:"detail"`
		Error  string                 `json:"error"`
		Rows   []protocol.NodeBinsRow `json:"rows"`
	}
	_ = json.Unmarshal(raw, &shape) // a body that is no object answers with its status alone
	if status == http.StatusOK && shape.Status == "error" {
		a.Status = protocol.AnswerRefused
	}
	if a.Status == http.StatusOK {
		return a
	}
	switch {
	case shape.Detail != "":
		a.Sentence = shape.Detail
	case shape.Error != "":
		a.Sentence = shape.Error
	case len(raw) > 0 && !json.Valid(raw):
		a.Sentence = strings.TrimSpace(string(raw))
	default:
		a.Sentence = fmt.Sprintf("core returned %d", status)
	}
	a.Rows = shape.Rows
	return a
}

// coreNeverAnswers is a Core this Edge has heard from that answers no ask:
// each bridged ask is taken off the outbox and stays out. It was a bridge to
// http://127.0.0.1:1 (testCoreURL, whose comment said it "refuses at once on
// every OS"): on Windows a refused connect takes about 2 s, which the poll spent
// beside the tap's wait and a bridge in the tap's goroutine would add to it, so
// this bridge posts nothing.
func coreNeverAnswers(t *testing.T, eng *Engine) {
	t.Helper()
	installAskBridge(t, eng, "")
}
