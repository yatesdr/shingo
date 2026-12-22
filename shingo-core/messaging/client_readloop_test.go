package messaging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"shingocore/config"
)

// orderRecordingReader is a kafkaReader that serves a fixed list of messages,
// records every call readLoop makes on it, and then blocks until released.
//
// FetchMessage and CommitMessages are recorded separately so the test sees
// where the commit falls relative to the handler.
type orderRecordingReader struct {
	mu      sync.Mutex
	events  []string
	pending []kafka.Message
	drained chan struct{} // closed when the list is exhausted
	release chan struct{} // closed by the test to let the blocked call return
	once    sync.Once
}

func newOrderRecordingReader(msgs ...kafka.Message) *orderRecordingReader {
	return &orderRecordingReader{
		pending: msgs,
		drained: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (r *orderRecordingReader) record(ev string) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *orderRecordingReader) next() (kafka.Message, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return kafka.Message{}, false
	}
	m := r.pending[0]
	r.pending = r.pending[1:]
	return m, true
}

func (r *orderRecordingReader) FetchMessage(context.Context) (kafka.Message, error) {
	if m, ok := r.next(); ok {
		r.record("fetch:" + string(m.Value))
		return m, nil
	}
	r.once.Do(func() { close(r.drained) })
	<-r.release
	return kafka.Message{}, errors.New("reader released")
}

func (r *orderRecordingReader) CommitMessages(_ context.Context, msgs ...kafka.Message) error {
	for _, m := range msgs {
		r.record("commit:" + string(m.Value))
	}
	return nil
}

func (r *orderRecordingReader) Close() error { return nil }

func (r *orderRecordingReader) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// runReadLoopOver drives readLoop over the fake until the fake is drained,
// then stops the client and lets readLoop exit through its stop branch.
func runReadLoopOver(t *testing.T, r *orderRecordingReader, handler MessageHandler) {
	t.Helper()
	runClientReadLoopOver(t, NewClient(&config.MessagingConfig{}), r, handler)
}

// runClientReadLoopOver is runReadLoopOver on the test's own client.
func runClientReadLoopOver(t *testing.T, c *Client, r *orderRecordingReader, handler MessageHandler) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		c.readLoop("shingo.orders", r, handler)
		close(done)
	}()
	select {
	case <-r.drained:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not drain the fake reader")
	}
	c.Close()
	close(r.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not exit after Close")
	}
}

// TestReadLoop_CommitsAfterTheHandlerRuns pins that readLoop fetches, runs the
// handler, then commits: the recorded order is [fetch:m1, handle:m1, commit:m1,
// fetch:m2, ...], so a crash between the handler and the commit delivers the
// message once more.
//
// Scar: readLoop called ReadMessage, which on a consumer-group reader fetches
// and commits before returning, so a Core crash inside the handler lost the
// message.
func TestReadLoop_CommitsAfterTheHandlerRuns(t *testing.T) {
	t.Parallel()
	r := newOrderRecordingReader(
		kafka.Message{Topic: "shingo.orders", Value: []byte("m1")},
		kafka.Message{Topic: "shingo.orders", Value: []byte("m2")},
	)
	runReadLoopOver(t, r, func(_ string, payload []byte) {
		r.record("handle:" + string(payload))
	})

	want := []string{"fetch:m1", "handle:m1", "commit:m1", "fetch:m2", "handle:m2", "commit:m2"}
	if got := r.snapshot(); !reflect.DeepEqual(got, want) {
		t.Errorf("readLoop call order = %v, want %v", got, want)
	}
}

// TestReadLoop_HandlerPanicIsRecoveredAndTheLoopMovesOn: MessageHandler
// returns nothing, so the only failure the loop can see is a panic. readLoop
// recovers it, commits the message anyway, and reads the next one. Committing
// after a panic is deliberate: a message that panics every time must not wedge
// the partition.
func TestReadLoop_HandlerPanicIsRecoveredAndTheLoopMovesOn(t *testing.T) {
	t.Parallel()
	r := newOrderRecordingReader(
		kafka.Message{Topic: "shingo.orders", Value: []byte("poison")},
		kafka.Message{Topic: "shingo.orders", Value: []byte("m2")},
	)
	runReadLoopOver(t, r, func(_ string, payload []byte) {
		r.record("handle:" + string(payload))
		if string(payload) == "poison" {
			panic("handler failure under test")
		}
	})

	want := []string{"fetch:poison", "handle:poison", "commit:poison", "fetch:m2", "handle:m2", "commit:m2"}
	if got := r.snapshot(); !reflect.DeepEqual(got, want) {
		t.Errorf("readLoop call order = %v, want %v", got, want)
	}
}

// TestReadLoop_CatchingUpUntilWhatWaitedIsRead: with several messages waiting
// when the reader starts, Core is catching up while each of those is handled,
// and the pass is asked for once, after the last; what arrives meanwhile does
// not lengthen it. One message alone waits for nothing, and a reader that never
// gets the rest holds robots no longer than the limit.
// MUTATION: compare each message with its own high-water mark: the message that
// came meanwhile is counted too.
func TestReadLoop_CatchingUpUntilWhatWaitedIsRead(t *testing.T) {
	t.Parallel()
	msg := func(offset, end int64) kafka.Message {
		return kafka.Message{Topic: "shingo.orders", Offset: offset, HighWaterMark: end, Value: []byte("m")}
	}
	for _, tc := range []struct {
		name  string
		msgs  []kafka.Message
		limit time.Duration
		begun bool // an earlier reader began the wait and lost its broker
		want  []string
	}{
		{"three waited, and a fourth came meanwhile", []kafka.Message{msg(5, 8), msg(6, 8), msg(7, 9), msg(8, 9)}, time.Minute, false,
			[]string{"catching up", "catching up", "catching up", "pass", "caught up"}},
		{"one alone", []kafka.Message{msg(5, 6), msg(6, 7)}, time.Minute, false, []string{"caught up", "caught up"}},
		{"the rest never came", []kafka.Message{msg(5, 8)}, 0, false, []string{"caught up"}},
		{"the next reader finds one left", []kafka.Message{msg(7, 8), msg(8, 9)}, time.Minute, true,
			[]string{"catching up", "pass", "caught up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient(&config.MessagingConfig{})
			c.catchUpWait = tc.limit
			if tc.begun {
				c.catchingUpUntil.Store(time.Now().Add(tc.limit).UnixNano())
			}
			var got []string
			c.CaughtUp = func() { got = append(got, "pass") }
			runClientReadLoopOver(t, c, newOrderRecordingReader(tc.msgs...), func(string, []byte) {
				got = append(got, map[bool]string{true: "catching up", false: "caught up"}[c.CatchingUp()])
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("handled as %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHold_KeepsTheMessageUntilTheReadAnswers: a gate that cannot read holds
// its message where it is. The handler runs once the read answers, nothing
// behind the message is fetched before that, and the log says it is holding once
// and going on once, however many reads failed. Not parallel: it reads the log.
func TestHold_KeepsTheMessageUntilTheReadAnswers(t *testing.T) {
	var out bytes.Buffer
	prev := log.Writer()
	log.SetOutput(io.MultiWriter(prev, &out))
	defer log.SetOutput(prev)

	r := newOrderRecordingReader(
		kafka.Message{Topic: "shingo.orders", Value: []byte("m1")},
		kafka.Message{Topic: "shingo.orders", Value: []byte("m2")},
	)
	c := NewClient(&config.MessagingConfig{})
	runClientReadLoopOver(t, c, r, func(_ string, payload []byte) {
		if string(payload) == "m1" {
			tries := 0
			c.Hold("read m1", errors.New("no answer"), func() error {
				if tries++; tries < 3 {
					r.record("no answer")
					return errors.New("no answer")
				}
				return nil
			})
		}
		r.record("handle:" + string(payload))
	})

	want := []string{"fetch:m1", "no answer", "no answer", "handle:m1", "commit:m1", "fetch:m2", "handle:m2", "commit:m2"}
	if got := r.snapshot(); !reflect.DeepEqual(got, want) {
		t.Errorf("readLoop call order = %v, want %v", got, want)
	}
	for _, line := range []string{"messaging: holding the message in hand", "messaging: going on after"} {
		if n := strings.Count(out.String(), line); n != 1 {
			t.Errorf("%q logged %d time(s) over three failed reads, want once", line, n)
		}
	}
}

// TestHold_AStopLeavesTheMessageForTheNextReader: a stop ends a hold at once.
// Close returns well inside the limit it gives a handler, the read loop ends,
// and the held message is neither handled nor committed, nor is one that fails
// its read after the stop.
func TestHold_AStopLeavesTheMessageForTheNextReader(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"holding at the stop", "held after the stop"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			r := newOrderRecordingReader(kafka.Message{Topic: "shingo.orders", Value: []byte("m1")})
			c := NewClient(&config.MessagingConfig{})
			taken, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				c.readLoop("shingo.orders", r, func(string, []byte) {
					close(taken)
					if when == "held after the stop" {
						<-c.stopChan
					}
					c.Hold("read m1", errors.New("no answer"), func() error { return errors.New("no answer") })
					r.record("handle:m1")
				})
			}()
			<-taken
			start := time.Now()
			c.Close()
			if took := time.Since(start); took > closeWaitLimit/10 {
				t.Errorf("Close waited %s for a held message, want it at once", took)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the read loop did not end after its Close")
			}
			if got, want := r.snapshot(), []string{"fetch:m1"}; !reflect.DeepEqual(got, want) {
				t.Errorf("readLoop call order = %v, want %v: the message stays for the next reader", got, want)
			}
		})
	}
}

// TestClose_AWedgedHandlerHoldsCloseNoLongerThanItsLimit pins that Close waits
// for the message in hand (TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery
// pins the wait) only until closeWait, then closes under the handler: one that
// never returned would otherwise hold Core's shutdown until the service manager
// killed it.
func TestClose_AWedgedHandlerHoldsCloseNoLongerThanItsLimit(t *testing.T) {
	t.Parallel()
	r := newOrderRecordingReader(kafka.Message{Topic: "shingo.orders", Value: []byte("wedged")})
	c := NewClient(&config.MessagingConfig{})
	c.closeWait = 50 * time.Millisecond
	inHandler, unwedge, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		c.readLoop("shingo.orders", r, func(string, []byte) {
			close(inHandler)
			<-unwedge
		})
		close(done)
	}()
	select {
	case <-inHandler:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop never handed the message to its handler")
	}

	closed := make(chan struct{})
	go func() {
		c.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close still waited on a wedged handler 5 s into a 50 ms limit")
	}

	close(unwedge)
	close(r.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not exit once its handler returned")
	}
}
