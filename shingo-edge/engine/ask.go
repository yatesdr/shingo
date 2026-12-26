package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
	"shingoedge/service"
)

// ask.go — the Edge's half of the ask pair (protocol/ask.go): a question sent
// on the Edge outbox, answered on Core's by a reply whose CorID is the ask's
// envelope ID. The waiter is memory only: past its wait a tap returns
// ErrAskPending, and the answer, whenever it comes, is applied by its kind
// (HandleEdgeAnswer: its rows into the bins table, then askAppliersByKind's
// applier), so one landing after a restart still heals what the tap changed.
// A question Core never got is forgotten AskTTL plus askForgetSlack after it
// was sent (forgetExpiredLocked); a press is kept (press.go). A sender sends
// only a kind Core's last heartbeat ack named (CoreAnswers), so Core deploys
// first.

// ErrAskPending is an ask whose answer did not arrive within the wait. It was
// sent; the answer will be applied when it comes. A write door shows
// askPendingNotice in its place (www writeAskPending); a read-ask's refusal
// carries this text to the operator (a changeover start's preflight).
var ErrAskPending = errors.New("sent; Core has not answered yet")

// ErrCoreDoesNotAnswer is an act refused before anything was sent: the last
// heartbeat ack did not name its kind (no ack yet, or a Core older than this
// Edge). Wrapped with the kind by doesNotAnswer.
var ErrCoreDoesNotAnswer = errors.New("Core does not answer it")

// doesNotAnswer is the refusal of an ask of kind that the last ack did not
// name: nothing was sent.
func doesNotAnswer(kind string) error {
	return fmt.Errorf("Core does not answer the %s ask yet: %w", kind, ErrCoreDoesNotAnswer)
}

// askForgetSlack is how long past an ask's expiry the Edge keeps its pending
// entry: Core's late answer (AnswerExpired) still crosses the broker.
const askForgetSlack = 10 * time.Second

// pendingAsk is one ask sent and not yet answered.
type pendingAsk struct {
	kind    string
	expires time.Time                 // zero for a press kept until Core answers
	done    chan *protocol.EdgeAnswer // buffered 1; nil once a waiter gave up
	// press is the tap at a window or a line this ask carries (askPress), nil
	// for every other ask: its kind's applier runs from it.
	press *press
	// late is what the tap that sent it does with an answer that comes after
	// its wait (AskLate), in this process only: the tap's own follow-up, for
	// which the answer alone does not carry the node. Nil for none. An answer
	// after a restart has no late; its kind's applier is what heals.
	late func(*protocol.EdgeAnswer)
	// seat is the seat a reseat or a seat repair asked for, nil for every
	// other ask: its answer, and a repair's landing, apply to this seat alone
	// and only over what it saw.
	seat *seatAsk
	// acting is the nodes a changeover act names (protocol.ChangeoverAsk.Nodes),
	// nil for every other ask: what stands on its keep-staged spots is asked for
	// at its answer (keepSpotsAt).
	acting []string
	// cancels is the changeover a CANCEL's act is for (its ask's OnlyOrigin),
	// 0 for every other ask: its refusal puts the changeover back to active
	// (cancelRefused).
	cancels int64
	// starts is the changeover any other act is for (START's, one asked again,
	// a forced cutover's), 0 for every other ask.
	starts int64
	// own marks START's own act, the one written with the changeover's row:
	// nothing is ordered while it is out (startUnanswered), and its answer alone
	// plans the changeover or takes it back (startAnswered). It is the act that
	// names no origin: START writes it before the changeover's episode is open,
	// and every later one names the episode.
	// PIN: TestChangeoverStart_ARefusalThatTakesNothingBack
	own bool
}

// changeover is the changeover the ask is an act for, 0 for any other ask.
func (p *pendingAsk) changeover() int64 { return max(p.cancels, p.starts) }

// seatAsk is the seat a reseat or a seat repair asks for: the process node,
// its Core node name, what the seat held when asked (saw), the cart the asker
// took Core to have there (core, 0 for none or not known), the bins copy's
// stamp there (stamp, 0 for none or not known), for the ask's log line, and
// the UUID of the order whose delivery of core the ask is about (order, ""
// for none; only askDeliveredSeat names one), which makes the repair's
// landing of that cart this Edge's own (repairsDelivery). made is an ask about
// a seat just made (askMadeSeats), which compared nothing: its log line says
// so in place of the copy's cart.
type seatAsk struct {
	nodeID int64
	node   string
	saw    protocol.SeatSaw
	core   int64
	stamp  int64
	order  string
	made   bool
}

// errSeatAsked is a seat's ask not sent because one for the seat is out: one
// ask per seat at a time.
var errSeatAsked = errors.New("an ask for this seat is already out")

// errActAsked is a changeover's act not sent because one for the changeover,
// CANCEL's for a CANCEL's and START's for any other, is out and not past its
// expiry: one at a time (actAskedAgain).
var errActAsked = errors.New("an act for this changeover is already out")

// AskLate is an Ask whose tap keeps a follow-up for an answer that comes
// after the wait: late runs on that answer, after it is applied by its kind.
func (e *Engine) AskLate(kind string, body any, wait time.Duration, late func(*protocol.EdgeAnswer)) (*protocol.EdgeAnswer, error) {
	return e.ask(kind, body, wait, late, nil)
}

// askBook is every ask sent and not yet answered, by envelope ID, and the
// kinds the last ack said Core answers.
type askBook struct {
	mu      lockcheck.Mutex[lockorder.Asks]
	pending map[string]*pendingAsk
	kinds   map[string]bool
	// waitClock is what a tap's wait for its answer runs on (waitsOn): nil is
	// the wall clock, as every Edge runs it. A test sets one to say when a
	// wait has run out instead of waiting AskWait out.
	waitClock clock.Clock
	// seats is the seat repair's memory, by process node: each seat whose cart
	// differs from the bins copy's (compareSeats). Memory only: a restart
	// compares again from the first snapshot.
	seats map[int64]*seatWatch
	// owed is each seat repair not sent because no ack had yet named Core's
	// kinds (kinds nil: a restarted Edge), by process node: a delivery not
	// bound (askDeliveredSeat) or a seat just made (askMadeSeats, boot's seat
	// pass); and each about a seat just made whose ask Core did not hear in
	// its life (oweExpiredMadeSeatLocked). The next ack takes it (setAskKinds).
	// Memory only.
	// PIN: TestSeatRepair_ADeliveredNotBoundBeforeTheFirstAckAsksOnIt, TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt
	// PIN: TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
	owed map[int64]owedDelivery
	// claimsWait is each seat a claim write made, by process node, held for
	// its process's claims report (awaitClaimsReport): ClaimsSent asks it once
	// the report is in the outbox, and an ack's sweep on the second ack after
	// it began, whatever became of the report (claimsWaitDueLocked). Memory
	// only.
	// PIN: TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport
	claimsWait map[int64]claimsWait
	// actsOwed is each changeover whose act the next ack asks again
	// (actAskedAgain): one forgotten unanswered, not heard in its life
	// (forgetExpiredLocked), or answered with an order it is for still at work
	// (sweepChangeovers). Memory only: boot and the minute pass read the rows.
	// PIN: TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers
	actsOwed map[int64]bool
	// keeps is whether the last ack said Core checks a press an hour late
	// (EdgeHeartbeatAck.KeepPresses): a press goes with no expiry only then.
	keeps bool
	// presses is the last press kept at each place (press.place): out until
	// Core answers, then Core's refusal until the next press there. Memory
	// only; boot reads the ones out off the outbox (adoptPresses).
	presses map[string]*pendingAsk
}

// waitsOn is the clock a tap's wait runs on: the wall clock unless a test set
// another (PIN: TestAskWait_TheDefault). Caller holds b.mu.
func (b *askBook) waitsOn() clock.Clock {
	if b.waitClock == nil {
		return clock.Real()
	}
	return b.waitClock
}

// askApplier is what a kind's answer does on this Edge beyond its rows, waiter
// or none (askAppliersByKind); a kind with none applies its rows alone. seat
// is the seat the held ask asked for (pendingAsk.seat) and p the press it
// carries, each nil for an ask this Edge does not hold or one that has none.
type askApplier func(e *Engine, answer *protocol.EdgeAnswer, seat *seatAsk, p *press)

// setAskKinds takes the kinds the last heartbeat ack advertised. nil (an ack
// without the field) is a Core that answers no asks. Each ack also forgets the
// asks past their forget time (forgetExpiredLocked) and takes the seat repairs
// owed: until Core's kinds were known (askDeliveredSeat, askMadeSeats), or
// since, about a seat just made whose ask Core did not hear
// (oweExpiredMadeSeatLocked); it sends them when it names the seat repair
// (askOwedDeliveries), and the ack after finds none owed. It is also the sweep
// of the seats a claim write made whose claims report never came: the second
// ack after one began to wait asks it (claimsWaitDueLocked). And it asks again
// each changeover's act that is owed (actsOwed).
// PIN: TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt, TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
// PIN: TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport, TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers
func (e *Engine) setAskKinds(kinds []string) {
	set := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		set[k] = true
	}
	e.asks.mu.Lock()
	e.asks.kinds = set
	e.forgetExpiredLocked(clock.Now())
	owed := e.asks.owed
	e.asks.owed = nil
	acts := e.asks.actsOwed
	e.asks.actsOwed = nil
	unreported := e.claimsWaitDueLocked()
	e.asks.mu.Unlock()
	if set[protocol.AskSeatRepair] && len(owed) > 0 {
		e.askOwedDeliveries(owed)
	}
	if set[protocol.AskSeatRepair] && len(unreported) > 0 {
		e.askMadeSeats(unreported)
	}
	for coID := range acts {
		e.actAskedAgain(coID)
	}
}

// CoreAnswers reports whether the last heartbeat ack named kind: whether an
// ask of it will be answered.
func (e *Engine) CoreAnswers(kind string) bool {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return e.asks.kinds[kind]
}

// coreHeard reports whether a heartbeat ack has come since this Edge started:
// until one does, CoreAnswers names no kind for want of the ack, not because
// Core does not answer it.
func (e *Engine) coreHeard() bool {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return e.asks.kinds != nil
}

// Ask sends one ask of kind with body and waits up to wait for its answer.
// The answer is returned as Core gave it, already applied (rows written,
// the kind's applier run). ErrAskPending when wait passes first: the ask is
// out and its answer will be applied on arrival. An error otherwise means it
// was not sent.
func (e *Engine) Ask(kind string, body any, wait time.Duration) (*protocol.EdgeAnswer, error) {
	return e.ask(kind, body, wait, nil, nil)
}

// ask sends one ask; seat, when set, is the seat it asks for, and it is not
// sent while an ask for that seat is out (errSeatAsked).
// PIN: TestSeatRepair_OneAskPerSeat
func (e *Engine) ask(kind string, body any, wait time.Duration, late func(*protocol.EdgeAnswer), seat *seatAsk) (*protocol.EdgeAnswer, error) {
	out, err := e.openAsk(kind, body, late, seat)
	if err != nil {
		return nil, err
	}
	if _, err := e.db.EnqueueOutbox(out.data, protocol.SubjectEdgeAsk); err != nil {
		out.forget()
		return nil, fmt.Errorf("enqueue %s ask: %w", kind, err)
	}
	return out.await(wait)
}

// outAsk is one ask built and held in the ask book, its row not yet written:
// the caller writes data to the outbox (alone, or in its own transaction,
// askChangeoverActIn), then waits (await) or, the write failing, forgets it.
type outAsk struct {
	e      *Engine
	kind   string
	id     string
	data   []byte
	p      *pendingAsk
	waitOn clock.Clock
}

// openAsk builds one ask and holds it in the ask book: the pending entry is
// in before the row, so an answer cannot beat its entry. A seat's ask, or a
// changeover's act, is refused while one for the same seat or changeover is
// out (errSeatAsked, errActAsked), checked and held under one lock.
func (e *Engine) openAsk(kind string, body any, late func(*protocol.EdgeAnswer), seat *seatAsk) (*outAsk, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode %s ask: %w", kind, err)
	}
	env, data, err := e.buildAsk(kind, raw, protocol.SubjectEdgeAsk)
	if err != nil {
		return nil, err
	}
	p := pendingFor(kind, body, env.ExpiresAt)
	p.done, p.late, p.seat = make(chan *protocol.EdgeAnswer, 1), late, seat
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	if e.asks.pending == nil {
		e.asks.pending = map[string]*pendingAsk{}
	}
	now := clock.Now()
	e.forgetExpiredLocked(now)
	if seat != nil && e.seatAskedLocked(seat.nodeID) {
		return nil, errSeatAsked
	}
	if co := p.changeover(); co != 0 {
		if e.actOutLocked(now, func(q *pendingAsk) bool { return q.cancels == p.cancels && q.starts == p.starts }) {
			return nil, errActAsked
		}
		delete(e.asks.actsOwed, co)
	}
	e.asks.pending[env.ID] = p
	return &outAsk{e: e, kind: kind, id: env.ID, data: data, p: p, waitOn: e.asks.waitsOn()}, nil
}

// buildAsk is an ask of kind with body raw as it goes on the wire, for an
// outbox row under key, which says whether it expires (protocol.DataTTLFor):
// a kept press's (protocol.OutboxPress) does not.
func (e *Engine) buildAsk(kind string, raw json.RawMessage, key string) (*protocol.Envelope, []byte, error) {
	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeAsk,
		protocol.Address{Role: protocol.RoleEdge, Station: e.cfg.StationID()},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeAsk{Kind: kind, Body: raw})
	if err != nil {
		return nil, nil, fmt.Errorf("build %s ask: %w", kind, err)
	}
	if protocol.DataTTLFor(key) == protocol.NoExpiry {
		env.ExpiresAt = time.Time{}
	}
	data, err := env.Encode()
	if err != nil {
		return nil, nil, fmt.Errorf("encode %s ask envelope: %w", kind, err)
	}
	return env, data, nil
}

// pendingFor is the ask book's entry for an ask of kind with body, its
// envelope expiring at exp: a changeover act's nodes, the changeover it is
// for, and whether it is START's own, which its answer's hooks read.
func pendingFor(kind string, body any, exp time.Time) *pendingAsk {
	p := &pendingAsk{kind: kind, expires: exp.Add(askForgetSlack)}
	if a, ok := body.(protocol.ChangeoverAsk); ok && kind == protocol.AskChangeoverAct {
		p.acting = a.Nodes
		if a.OnlyOrigin {
			p.cancels = a.Changeover
		} else {
			p.starts, p.own = a.Changeover, a.Origin == ""
		}
	}
	return p
}

// askOnRow reads the ask an outbox row carries.
func askOnRow(payload []byte) (env protocol.Envelope, ask protocol.EdgeAsk, err error) {
	var data protocol.Data
	if err = json.Unmarshal(payload, &env); err != nil {
		return env, ask, err
	}
	if err = json.Unmarshal(env.Payload, &data); err != nil {
		return env, ask, err
	}
	return env, ask, json.Unmarshal(data.Body, &ask)
}

// adoptAsk holds an ask written to the outbox before a restart in the ask
// book again, by its envelope id, with no waiter: Core's answer to it runs
// its refusal hooks as for an ask opened now (HandleEdgeAnswer). One past its
// expiry is not held: Core answers it too late.
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow
func (e *Engine) adoptAsk(id, kind string, body any, exp time.Time) bool {
	if !clock.Now().Before(exp) {
		return false
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	if e.asks.pending == nil {
		e.asks.pending = map[string]*pendingAsk{}
	}
	e.asks.pending[id] = pendingFor(kind, body, exp)
	return true
}

// forget drops an ask whose row was not written.
func (o *outAsk) forget() {
	o.e.asks.mu.Lock()
	delete(o.e.asks.pending, o.id)
	o.e.asks.mu.Unlock()
}

// leave is no wait for the answer to an ask whose row is written: the answer
// is applied by its kind alone (HandleEdgeAnswer), and the entry is forgotten
// past its expiry (forgetExpiredLocked) if none comes.
func (o *outAsk) leave() {
	o.e.asks.mu.Lock()
	o.p.done = nil
	o.e.asks.mu.Unlock()
}

// await waits up to wait for the answer to an ask whose row is written:
// ErrAskPending when wait passes first.
func (o *outAsk) await(wait time.Duration) (*protocol.EdgeAnswer, error) {
	select {
	case a := <-o.p.done:
		return a, nil
	case <-o.waitOn.After(wait):
		o.e.asks.mu.Lock()
		done := o.p.done
		o.p.done = nil
		o.e.asks.mu.Unlock()
		// An answer that landed between the timer and the lock is in the
		// buffer, and from here on none can be: it is this tap's.
		select {
		case a := <-done:
			return a, nil
		default:
			return nil, ErrAskPending
		}
	}
}

// forgetExpiredLocked drops the pending entries past their forget time, but
// never a kept press (no forget time), nor one whose tap still waits (done
// set): that tap ends its own wait, and an answer that comes before it does
// must reach it. The wait runs on the wait
// clock and the forget time on the message clock, and they differ (in the sim
// the forget slack is not scaled with the message clock); a long wait (Add
// part's partCreateWait) would otherwise lose a late answer it was waiting
// for. Run at each ask and each heartbeat ack (setAskKinds); a seat just
// made's seat repair, or a changeover's act, it drops is owed to the ack
// running it, or to Core's next (oweExpiredMadeSeatLocked, oweActLocked).
// PIN: TestCreatePart_AWaitingTapKeepsItsAskPastTheForgetTime, TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
// PIN: TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers
// PIN: TestPress_IsKeptUntilCoreAnswers
func (e *Engine) forgetExpiredLocked(now time.Time) {
	for id, p := range e.asks.pending {
		if !p.expires.IsZero() && now.After(p.expires) && p.done == nil {
			delete(e.asks.pending, id)
			e.oweExpiredMadeSeatLocked(p.kind, p.seat)
			if co := p.changeover(); co != 0 {
				e.oweActLocked(co)
			}
		}
	}
}

// HandleEdgeAnswer takes Core's answer to an ask (edge.answer). It is applied
// by its kind first — its rows into the bins table, then the kind's applier,
// given the held ask's seat and press — whether or not a waiter is alive, and
// then handed to the waiter if one is. An answer for an ask this Edge does not
// hold (sent before a restart, or a replayed copy of one already taken) is
// applied all the same with neither, so it changes no seat. The rows of one to
// a press made over AskTTL ago are not taken: Core may be repeating an answer
// it gave before (pressesOnAck).
// PIN: TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw
// PIN: TestTap_ItsAnswerDoesTheSameWheneverItComes, TestPress_AnOldAnswersRowsAreNotTaken
func (e *Engine) HandleEdgeAnswer(env *protocol.Envelope, answer *protocol.EdgeAnswer) {
	if answer == nil {
		return
	}
	var seat *seatAsk
	var tap *press
	var held *pendingAsk
	if env != nil && env.CorID != "" {
		e.asks.mu.Lock()
		if held = e.asks.pending[env.CorID]; held != nil {
			tap = held.press
			if held.seat != nil {
				copied := *held.seat
				seat = &copied
			}
		}
		e.asks.mu.Unlock()
	}
	if tap == nil || clock.Now().Sub(tap.at) <= protocol.AskTTL {
		e.ApplyNodeBinsRows(answer.Rows)
	}
	if apply := e.askAppliers[answer.Kind]; apply != nil {
		apply(e, answer, seat, tap)
	}
	if tap != nil {
		e.pressAnswered(held, answer)
	}
	if env == nil || env.CorID == "" {
		return
	}
	e.asks.mu.Lock()
	p := e.asks.pending[env.CorID]
	delete(e.asks.pending, env.CorID)
	var done chan *protocol.EdgeAnswer
	var late func(*protocol.EdgeAnswer)
	if p != nil {
		done, late = p.done, p.late
	}
	e.asks.mu.Unlock()
	switch {
	case p == nil || p.changeover() == 0:
	case answer.Status == protocol.AnswerExpired:
		// Core got the act too late and did nothing; it answers again, so
		// the act is asked again: no refusal, nothing reopened.
		e.actAskedAgain(p.changeover())
	case p.cancels != 0 && !answer.OK():
		e.cancelRefused(p.cancels)
	case p.own:
		e.startAnswered(p.starts, answer)
	case !answer.OK():
		log.Printf("changeover %d: Core refused its act asked again (%s); nothing is changed by that", p.starts, answer.Sentence)
	}
	if p != nil && len(p.acting) > 0 {
		e.keepSpotsAt(p.acting...)
	}
	switch {
	case done != nil:
		done <- answer
	case late != nil:
		late(answer)
	}
}

// startUnanswered reports whether START's own act for changeover coID is out
// and not past its expiry: until Core answers it, or it lapses, the changeover
// orders nothing and ends nothing, so Core's refusal has nothing to undo.
// PIN: TestChangeoverStart_OrdersNothingUntilItsActIsAnswered
func (e *Engine) startUnanswered(coID int64) bool {
	return e.actOut(func(p *pendingAsk) bool { return p.own && p.starts == coID })
}

// actOut reports whether a changeover act that match takes is out and not
// past its expiry.
func (e *Engine) actOut(match func(*pendingAsk) bool) bool {
	now := clock.Now()
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return e.actOutLocked(now, match)
}

// actOutLocked is actOut at now. Caller holds e.asks.mu.
func (e *Engine) actOutLocked(now time.Time, match func(*pendingAsk) bool) bool {
	for _, p := range e.asks.pending {
		if (len(p.acting) > 0 || p.cancels != 0) && !now.After(p.expires) && match(p) {
			return true
		}
	}
	return false
}

// seatAskedLocked reports whether an ask for the seat at nodeID is out.
// Caller holds e.asks.mu.
func (e *Engine) seatAskedLocked(nodeID int64) bool {
	for _, p := range e.asks.pending {
		if p.seat != nil && p.seat.nodeID == nodeID {
			return true
		}
	}
	return false
}

// heldSeatRepair is the seat whose held seat repair saw saw at node, the seat
// a repair's landing (BinLanded.Repair) binds at; nil when this Edge holds no
// such ask (sent before a restart, forgotten, or answered).
// PIN: TestRepairLanding_BindsOnlyOverWhatTheAskSaw
func (e *Engine) heldSeatRepair(node string, saw protocol.SeatSaw) *seatAsk {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, p := range e.asks.pending {
		if p.kind == protocol.AskSeatRepair && p.seat != nil && p.seat.node == node && p.seat.saw.Same(saw) {
			held := *p.seat
			return &held
		}
	}
	return nil
}

// PendingAsks is how many asks are out without an answer, the expired swept
// first (forgetExpiredLocked). No page or /status reads it; tests do.
func (e *Engine) PendingAsks() int {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	e.forgetExpiredLocked(clock.Now())
	return len(e.asks.pending)
}

// AskWait is how long a tap blocks for Core's answer before it returns
// ErrAskPending and the screen says the request is out. On the sim rig, over
// 55 LOAD/count/CLEAR taps Core answered, the round trip was p50 155 ms, p95
// 201 ms, max 218 ms, five times under the one-second bar; 2 s keeps headroom
// for a busy broker, and should be measured again at a plant beside the bins
// push cost. The wait runs on the ask book's clock (askBook.waitsOn), the wall
// clock in production.
const AskWait = 2 * time.Second

// askInto turns an answer into the kind's response: decoded into T when Core
// did the act, else a *CoreRefusal with the status, the sentence, the rows and
// (a count's) epoch refresh. The rows were already applied by HandleEdgeAnswer;
// applying a refusal's rows again (Engine.refused) changes nothing.
func askInto[T any](a *protocol.EdgeAnswer) (*T, error) {
	if a == nil {
		return nil, fmt.Errorf("no answer")
	}
	if a.OK() {
		var out T
		if len(a.Body) > 0 {
			if err := json.Unmarshal(a.Body, &out); err != nil {
				return nil, fmt.Errorf("decode %s answer: %w", a.Kind, err)
			}
		}
		return &out, nil
	}
	return nil, refusalOf(a)
}

// refusalOf is an answer that is not a yes, as a *CoreRefusal.
func refusalOf(a *protocol.EdgeAnswer) *CoreRefusal {
	r := &CoreRefusal{Status: a.Status, Sentence: a.Sentence, Rows: a.Rows}
	if len(a.Body) > 0 {
		var body struct {
			EpochRefresh *protocol.BinEpochRefresh `json:"epoch_refresh"`
		}
		if err := json.Unmarshal(a.Body, &body); err == nil {
			r.EpochRefresh = body.EpochRefresh
		}
	}
	return r
}

// askOrRefuse sends req as an ask of kind and decodes its answer, when Core
// answers that kind; refused before sending otherwise (doesNotAnswer).
// ErrAskPending means the ask is out and unanswered after AskWait.
func askOrRefuse[T any](e *Engine, kind string, req any) (*T, error) {
	return askOrRefuseWithin[T](e, kind, req, AskWait)
}

// askOrRefuseWithin is askOrRefuse with the tap's wait named: AskWait for
// every kind but Add part's (partCreateWait).
func askOrRefuseWithin[T any](e *Engine, kind string, req any, wait time.Duration) (*T, error) {
	if !e.CoreAnswers(kind) {
		return nil, doesNotAnswer(kind)
	}
	a, err := e.Ask(kind, req, wait)
	if err != nil {
		return nil, err
	}
	return askInto[T](a)
}

// askAppliersByKind is every kind's applier: what its answer does on this Edge
// beyond its rows, applied on arrival whether or not the tap still waits, so
// each is idempotent (an answer may be replayed). Every ask kind has an entry,
// nil where the answer's rows are all it applies and the tap that waits reads
// the rest, so a new kind is a decision here, not a silent default.
// PIN: TestAskKinds_EveryKindIsSentAndDeclared
func askAppliersByKind() map[string]askApplier {
	return map[string]askApplier{
		// The taps at a window: Core's yes runs the tap's follow-up from the
		// press the ask carries, whenever it comes.
		protocol.AskBinLoad:  applyPress((*Engine).afterLoad),
		protocol.AskBinPush:  applyPress((*Engine).afterPush),
		protocol.AskBinClear: applyPress((*Engine).afterClear),
		// A person's request at a loader: the orders Core made are the tapped
		// node's. A push's or a release's ask carries no press.
		protocol.AskLoaderRetrieve: applyRequest,
		protocol.AskQualityHold:    nil,
		protocol.AskClearHome:      applyHomeClear,
		protocol.AskPreflight:      nil,
		protocol.AskReleasePoints:  nil,
		protocol.AskHeldPartials:   nil,
		protocol.AskSpareKeep:      nil,
		// A changeover START's look: the tap that waits reads it, and it
		// changes nothing here.
		protocol.AskChangeoverLook: nil,
		// The act: Core's yes marks the orders it sent home, and a CANCEL's
		// cancels its changeover; it plans nothing (applyChangeoverAct).
		protocol.AskChangeoverAct: applyChangeoverAct,
		// The reseat: with no carrier at the node, the cart the ask saw left;
		// a carrier there was bound by its landing (applyReseat).
		protocol.AskReseat: applyReseat,
		// The seat repair: with no cart at the node, the cart the ask saw
		// left; another station's cart is not asked of again while the seat
		// and the copy stand as they are (applySeatRepair).
		protocol.AskSeatRepair: applySeatRepair,
		// A new part: Core's yes puts it in the catalog, on the asking
		// process's part set and in the carrier rule (applyPartCreate); a
		// refusal applies nothing.
		protocol.AskPartCreate: applyPartCreate,
		// A count refused for an ended generation carries the carrier's current
		// stamp: the seat adopts it, as from a bin epoch refresh. A waiting tap
		// re-sends its count under it (declareCount); a late one leaves the
		// count to the operator. A yes is written by the tap that waits, or by
		// Core's announcement of the count.
		protocol.AskBinCount: func(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, _ *press) {
			if _, err := askInto[BinCountResponse](a); err != nil {
				var r *CoreRefusal
				if errors.As(err, &r) && r.EpochRefresh != nil {
					e.HandleBinEpochRefresh(*r.EpochRefresh)
				}
			}
		},
	}
}

// ── The read-asks ───────────────────────────────────────────────────────────
//
// A read that is a computed answer at the moment of a decision rides the ask
// pair like a write, with AskWait for its answer. An answer still pending, or
// a Core that does not answer the kind, is the site's "cannot check now", and
// each site says what it does then (PreflightInventory, HeldPartials,
// releasePointsAsker).

// preflightAsker is service.PreflightCorePoster over the preflight read-ask
// (protocol.AskPreflight): the changeover start's inventory gate and the
// composer's confirm sheet ask Core through it.
type preflightAsker struct{ e *Engine }

// Available reports whether Core answers the preflight ask.
func (p preflightAsker) Available() bool { return p.e.CoreAnswers(protocol.AskPreflight) }

// SetPreflightSource replaces the preflight ask as the changeover preflight's
// source: for an Edge running without a Core (the integration harness, which
// answers from the Edge's side alone), as SetReleasePointSource does for the
// release points. Call before Start.
func (e *Engine) SetPreflightSource(src service.PreflightCorePoster) {
	e.preflightChecker = service.NewPreflightChecker(src)
}

// PreflightInventory asks Core which of payloads has no free bin and which has
// none at all. An error is "not checked": a refusal, a pending answer
// (ErrAskPending) or an ask that could not be sent.
func (p preflightAsker) PreflightInventory(payloads []string) (*service.PreflightCoreResult, error) {
	a, err := p.e.Ask(protocol.AskPreflight, protocol.PreflightRequest{Payloads: payloads}, AskWait)
	if err != nil {
		return nil, fmt.Errorf("preflight: %w", err)
	}
	wire, err := askInto[protocol.PreflightResponse](a)
	if err != nil {
		return nil, fmt.Errorf("preflight: %w", err)
	}
	return &service.PreflightCoreResult{Missing: wire.Missing, Absent: wire.Absent}, nil
}

// HeldPartials is Core's list of a part's held partials, oldest held first,
// through the held partials read-ask (protocol.AskHeldPartials, waiting
// AskWait): the carriers a finish-later claim's REQUEST offers the operator.
// An error — a Core that does not answer the kind, a refusal, an answer still
// pending — is "cannot check now", and the REQUEST goes on without the picker,
// Core choosing the oldest, as when Core could not be read.
func (e *Engine) HeldPartials(payloadCode string) ([]protocol.HeldPartial, error) {
	if !e.CoreAnswers(protocol.AskHeldPartials) {
		return nil, fmt.Errorf("held partials: %w", doesNotAnswer(protocol.AskHeldPartials))
	}
	a, err := e.Ask(protocol.AskHeldPartials, protocol.HeldPartialsRequest{PayloadCode: payloadCode}, AskWait)
	if err != nil {
		return nil, fmt.Errorf("held partials: %w", err)
	}
	list, err := askInto[[]protocol.HeldPartial](a)
	if err != nil {
		return nil, fmt.Errorf("held partials: %w", err)
	}
	return *list, nil
}
