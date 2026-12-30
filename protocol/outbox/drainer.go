// Package outbox publishes each server's outbox: a message row written beside
// the change it reports (Store) is sent to the broker by a Drainer, on its
// tick or soon after Notify, and acked when the broker takes it. A message
// whose publish fails MaxRetries times is dead-lettered, except the
// must-arrive messages (neverDeadLetter), which are offered until delivered.
package outbox

import (
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"shingo/protocol"
	"shingo/protocol/types"
)

// MaxRetries is the number of delivery attempts before a message is
// dead-lettered. The messages in neverDeadLetter are exempt.
const MaxRetries = 10

const (
	// PurgeCycleInterval is how often (in TICKER cycles) old messages are
	// purged. Wake-driven drains deliberately do not count: the purge cadence
	// is PurgeCycleInterval x interval, so counting them would silently speed
	// housekeeping up in proportion to message rate.
	// PIN: TestDrainer_WakeDoesNotAdvancePurgeCadence
	PurgeCycleInterval = 100

	// MessageRetentionPeriod is how long DELIVERED messages are kept.
	MessageRetentionPeriod = 24 * time.Hour

	// DeadLetterRetentionPeriod is how long an UNDELIVERED message that
	// exhausted its retries is kept. Deliberately longer than the delivered
	// window, because the two rows mean opposite things: a delivered row is
	// receipt, a dead letter is the only surviving record of a message that
	// was destroyed. Seven days spans a weekend, so a Friday-evening loss is
	// still on disk on Monday.
	// PIN: TestDrainer_PurgeUsesSeparateRetentions
	DeadLetterRetentionPeriod = 7 * 24 * time.Hour
)

// wakeSettle is how long a wake waits before draining. It does not collapse an
// instant burst, which the wake channel's capacity of 1 does
// (TestDrainer_NotifyBurstCoalesces), and it does not protect the retry budget,
// which run's muted flag does. It paces drains under sustained enqueues, which
// would otherwise run as fast as the queries return, and gives a transactional
// enqueue time to commit: Core's store/messaging EnqueueOutbox rings at its
// INSERT, which may sit inside the caller's transaction. That is best-effort; a
// row missed here waits for the ticker, and the settle and the ticker together
// are what deliver it. A variable so tests can compress it.
var wakeSettle = 50 * time.Millisecond

// Message represents a pending outbox message.
type Message struct {
	ID      int64
	Topic   string
	Payload []byte
	MsgType string
	Retries int
}

// Store is the database interface the drainer needs.
type Store interface {
	ListPendingOutbox(limit int) ([]Message, error)
	AckOutbox(id int64) error
	IncrementOutboxRetries(id int64) error
	// MarkOutboxExhausted forces a row into the implicit dead-letter
	// state (retries >= MaxRetries) in a single UPDATE. Used by the
	// per-message panic boundary in publishOne to prevent a poison-pill
	// message from looping forever. reason is logged at the panic
	// site and may or may not be persisted by the implementation.
	MarkOutboxExhausted(id int64, reason string) error
	PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error)
}

// Publisher is the messaging client interface the drainer needs.
type Publisher interface {
	Publish(topic string, payload []byte) error
	IsConnected() bool
}

// Drainer periodically sends pending outbox messages via a Publisher, in the
// order of their ids. A row the broker refuses holds the rows behind it on its
// topic until the broker takes it or it is dead-lettered. A must-arrive row
// refused MaxRetries times holds them no longer once the broker takes the row
// behind it. So a row can arrive ahead of an earlier one only where that one
// was refused MaxRetries times: a single row, if the refusals were an outage
// that ended between the two; every row behind it, if the broker refuses it
// still, until it goes.
// PIN: TestDrainer_AnOutageLetsAtMostOneRowPast
// PIN: TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast
type Drainer struct {
	store     Store
	publisher Publisher
	topic     string
	interval  time.Duration
	limit     int
	stopChan  chan struct{}
	// wake is the doorbell: capacity 1, so a signal already pending needs no
	// second one — the drain that answers it reads every pending row anyway.
	wake chan struct{}
	wg   sync.WaitGroup

	// refusals counts the broker's refusals of each must-arrive row, which
	// spends no retry of its own; steppedPast marks those that hold nothing.
	// The drain loop's own, and gone at a restart: such a row then holds the
	// ones behind it for MaxRetries passes again.
	refusals    map[int64]int
	steppedPast map[int64]bool

	DebugLog types.DebugLogFunc
}

// NewDrainer creates a new outbox drainer.
// topic is the default topic for published messages (can be overridden per-message
// if the Store returns a non-empty Message.Topic).
// interval controls how often the drain cycle runs.
// limit caps the number of messages fetched per cycle.
func NewDrainer(store Store, publisher Publisher, topic string, interval time.Duration, limit int) *Drainer {
	if limit <= 0 {
		limit = 50
	}
	return &Drainer{
		store:     store,
		publisher: publisher,
		topic:     topic,
		interval:  interval,
		limit:     limit,
		stopChan:  make(chan struct{}),
		wake:      make(chan struct{}, 1),

		refusals:    map[int64]int{},
		steppedPast: map[int64]bool{},
	}
}

// Notify tells the drainer a message was just enqueued, so it drains on the
// next settle rather than waiting out the tick, which would delay every
// message's first send attempt by up to one interval. It does not block, so an
// enqueue is not slowed by a busy drainer, and it is safe to call on a stopped
// drainer.
// PIN: TestDrainer_NotifyDrainsBeforeTick
func (d *Drainer) Notify() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Start begins the drain loop in a background goroutine.
func (d *Drainer) Start() {
	d.wg.Add(1)
	go d.run()
}

// Stop signals the drain loop to stop and waits for it to finish.
func (d *Drainer) Stop() {
	select {
	case <-d.stopChan:
	default:
		close(d.stopChan)
	}
	d.wg.Wait()
}

func (d *Drainer) run() {
	defer d.wg.Done()

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	cycles := 0
	// muted: a publish failed on the last pass, so the wake arm stands down
	// until a TICKER drain completes without one. Under a transport failure each
	// wake would spend one of the first pending row's MaxRetries; muted, a row
	// gets at most one attempt per tick (docs/wire-protocol.md, "The hole").
	// PIN: TestDrainer_WakeDoesNotRetryFailedRows, TestDrainer_MuteClearsOnSuccessfulTick
	muted := false
	for {
		select {
		case <-d.stopChan:
			return
		case <-d.wake:
			if muted {
				// Signal consumed deliberately. The channel holds one, so at
				// most one queued wake is dropped, and the ticker drains the
				// work regardless — the same backstop the settle relies on.
				continue
			}
			// Settle before draining (wakeSettle says why). The ticker arm below
			// still runs on its own schedule and is the backstop for anything
			// this pass misses.
			settle := time.NewTimer(wakeSettle)
			select {
			case <-d.stopChan:
				settle.Stop()
				return
			case <-settle.C:
			}
			muted = d.drain()
		case <-ticker.C:
			muted = d.drain()
			cycles++
			if cycles%PurgeCycleInterval == 0 {
				if n, err := d.store.PurgeOldOutbox(MessageRetentionPeriod, DeadLetterRetentionPeriod); err != nil {
					log.Printf("outbox: purge old: %v", err)
				} else if n > 0 {
					log.Printf("outbox: purged %d old messages", n)
					d.DebugLog.Log("purged %d old outbox messages", n)
				}
			}
		}
	}
}

// drain runs one pass and reports whether any publish in it failed, which is
// what run() mutes the wake arm on. Only a publish failure counts. A false
// IsConnected() returns not-failed: it means no writer exists yet (on Core
// before the first connect that reached a broker, on the Edge before its first
// Connect), so nothing is published and no retry is spent. A ListPendingOutbox
// error likewise returns not-failed — that is a database fault, and muting on
// it would stand the doorbell down while the broker is perfectly healthy.
func (d *Drainer) drain() (failed bool) {
	if !d.publisher.IsConnected() {
		return false
	}
	msgs, err := d.store.ListPendingOutbox(d.limit)
	if err != nil {
		log.Printf("outbox: list pending: %v", err)
		return false
	}
	if len(msgs) > 0 {
		d.DebugLog.Log("drain: %d pending messages", len(msgs))
	}
	held := map[string]bool{}    // topics this pass sends no more of
	past := map[string][]int64{} // by topic, the must-arrive rows this pass tries to step past
	for _, msg := range msgs {
		topic := msg.Topic
		if topic == "" {
			topic = d.topic
		}
		if held[topic] {
			continue
		}
		switch d.publishOne(topic, msg) {
		case taken:
			delete(d.refusals, msg.ID)
			delete(d.steppedPast, msg.ID)
			if len(past[topic]) > 0 {
				// The broker takes others, so it is these it refuses, unless it
				// came back just now: the next pass offers them before the rest.
				for _, id := range past[topic] {
					d.steppedPast[id] = true
				}
				held[topic] = true
			}
		case refused:
			failed = true
			if d.steppedPast[msg.ID] {
				continue
			}
			if neverDeadLetter[msg.MsgType] {
				d.refusals[msg.ID]++
				if d.refusals[msg.ID]%MaxRetries == 0 {
					past[topic] = append(past[topic], msg.ID)
					continue
				}
			}
			held[topic] = true
		case stoodDown:
			failed = true
		}
	}
	return failed
}

// outcome is what became of one publish.
type outcome int

const (
	taken     outcome = iota // the broker has it
	refused                  // the publish errored
	stoodDown                // it panicked, and the row is dead-lettered
)

// neverDeadLetter holds the outbox keys whose failed publishes do not spend a
// retry, so they stay pending until the broker takes them. It is
// the must-arrive table's never-dead-letter rows, each keyed as its sending
// side writes the row (protocol.NeverDeadLetterKeys); what a lost copy costs
// and what makes a late one safe are on each row (protocol/must_arrive.go). The
// panic path still exhausts them: a payload that panics the publisher on every
// pass must be stood down.
var neverDeadLetter = protocol.NeverDeadLetterKeys()

// publishOne offers one message to the broker. A refusal spends one of its
// retries, the last of which dead-letters it, unless its type is in
// neverDeadLetter. It is the per-message panic boundary: a payload that panics
// the publisher is dead-lettered at once, and stops neither the drainer's
// goroutine nor the pass.
// PIN: TestPin_CountSubjectPanicIsExhausted
// PIN: TestDrainer_ARowThatPanicsThePublisherHoldsNothing
func (d *Drainer) publishOne(topic string, msg Message) (out outcome) {
	defer func() {
		if r := recover(); r != nil {
			out = stoodDown
			log.Printf("PANIC outbox-publish msg=%d type=%s: %v\n%s",
				msg.ID, msg.MsgType, r, debug.Stack())
			reason := fmt.Sprintf("panic during publish: %v", r)
			if err := d.store.MarkOutboxExhausted(msg.ID, reason); err != nil {
				log.Printf("outbox: exhaust mark for msg %d: %v", msg.ID, err)
			}
		}
	}()
	if err := d.publisher.Publish(topic, msg.Payload); err != nil {
		if neverDeadLetter[msg.MsgType] {
			log.Printf("outbox: publish to %s failed (type=%s, retried until delivered): %v", topic, msg.MsgType, err)
			d.DebugLog.Log("retry: msg %d type=%s no budget err=%v", msg.ID, msg.MsgType, err)
			return refused
		}
		d.store.IncrementOutboxRetries(msg.ID)
		if msg.Retries+1 >= MaxRetries {
			log.Printf("outbox: msg %d dead-lettered after %d retries (type=%s): %v", msg.ID, msg.Retries+1, msg.MsgType, err)
			d.DebugLog.Log("DEAD-LETTER: msg %d type=%s retries=%d err=%v", msg.ID, msg.MsgType, msg.Retries+1, err)
		} else {
			log.Printf("outbox: publish to %s failed (retry %d/%d): %v", topic, msg.Retries+1, MaxRetries, err)
			d.DebugLog.Log("retry: msg %d type=%s attempt=%d/%d err=%v", msg.ID, msg.MsgType, msg.Retries+1, MaxRetries, err)
		}
		return refused
	}
	d.DebugLog.Log("published outbox msg %d type=%s", msg.ID, msg.MsgType)
	if err := d.store.AckOutbox(msg.ID); err != nil {
		log.Printf("outbox: ack msg %d: %v", msg.ID, err)
	}
	return taken
}
