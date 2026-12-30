package messaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/segmentio/kafka-go"

	"shingocore/config"
)

// waitRig is a client whose readers the test feeds, inside a synctest bubble,
// where a minute's wait takes no time. said is what came of it: each message
// handled, the presses that waited tried, the robots let go, and the second.
type waitRig struct {
	c     *Client
	began time.Time
	feed  chan fed
	over  chan struct{}

	mu    sync.Mutex
	stats kafka.ReaderStats // every reader's: its queue
	do    func()            // the handler's work for the message in hand
	said  []string
}

// fed is what a reader gives next: a message, with the offset after the last the
// broker held as it gave it, and its handler's work; or the error it is lost with.
type fed struct {
	offset, end int64
	do          func()
	lost        error
}

func (r *waitRig) FetchMessage(context.Context) (kafka.Message, error) {
	select {
	case f := <-r.feed:
		r.mu.Lock()
		defer r.mu.Unlock()
		r.do = f.do
		return kafka.Message{Topic: "shingo.orders", Offset: f.offset, HighWaterMark: f.end, Value: fmt.Appendf(nil, "%d", f.offset)}, f.lost
	case <-r.over:
		return kafka.Message{}, io.EOF
	}
}

func (r *waitRig) CommitMessages(context.Context, ...kafka.Message) error { return nil }
func (r *waitRig) Close() error                                           { return nil }
func (r *waitRig) Stats() kafka.ReaderStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

func (r *waitRig) say(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = append(r.said, fmt.Sprintf("%s at %.0f s", what, time.Since(r.began).Seconds()))
}

// queue has the reader say it holds n messages fetched ahead, of room.
func (r *waitRig) queue(n, room int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.QueueLength, r.stats.QueueCapacity = n, room
}

// comes feeds fs one after another, each once the one before is done with.
func (r *waitRig) comes(fs ...fed) {
	for _, f := range fs {
		r.feed <- f
		synctest.Wait()
	}
}

// at waits until second s of the test.
func (r *waitRig) at(s int) {
	time.Sleep(time.Until(r.began.Add(time.Duration(s) * time.Second)))
	synctest.Wait()
}

// held is a database that is away for the seconds given: what the handler's gate
// does then.
func (r *waitRig) held(seconds int) func() {
	return func() {
		back := time.Now().Add(time.Duration(seconds) * time.Second)
		r.c.Hold("read it", errors.New("away"), func() error {
			if time.Now().Before(back) {
				return errors.New("away")
			}
			return nil
		})
	}
}

// waits runs do beside a client's read loop, and returns what it said. A press
// that waited is tried at once; hangs, its try never ends.
func waits(t *testing.T, hangs bool, do func(r *waitRig)) (said []string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := &waitRig{c: NewClient(&config.MessagingConfig{}), began: time.Now(), feed: make(chan fed), over: make(chan struct{})}
		r.c.openGroup = func(string) kafkaReader { return r }
		r.c.PressesFirst(func(tried func()) {
			r.say("presses")
			if !hangs {
				tried()
			}
		})
		r.c.OnCaughtUp(func() { r.say("robots") })
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.c.readLoop("shingo.orders", r, func(_ string, m []byte) {
				if r.do != nil {
					r.do()
				}
				r.say(string(m))
			})
		}()
		do(r)
		synctest.Wait()
		r.mu.Lock()
		said = slices.Clone(r.said)
		r.mu.Unlock()
		close(r.over)
		r.c.Close()
		<-done
	})
	return said
}

// TestReadLoop_CatchingUpUntilWhatWaitedIsRead: from Core's start robots wait for
// all that waited when a reader began, however long that takes to read; what
// comes meanwhile does not lengthen it. Then the presses are tried, and then the
// robots go. A first message alone ends the wait. It ends 90 s after the start
// with no message, 30 s after the last with no other, and a reader lost gives the
// next 90 s again, counted from the last message, so a broker that stays away
// holds robots no longer.
// MUTATION: compare each message with its own high-water mark: the message that
// came meanwhile is counted too.
func TestReadLoop_CatchingUpUntilWhatWaitedIsRead(t *testing.T) {
	t.Parallel()
	slow := func() { time.Sleep(20 * time.Second) }
	for _, tc := range []struct {
		name string
		do   func(r *waitRig)
		want []string
	}{
		{"no message at all", func(r *waitRig) { r.at(200) }, []string{"presses at 90 s", "robots at 90 s"}},
		{"the first after 40 s, alone", func(r *waitRig) { r.at(40); r.comes(fed{offset: 5, end: 6}) },
			[]string{"5 at 40 s", "presses at 40 s", "robots at 40 s"}},
		{"three waited, and a fourth came meanwhile", func(r *waitRig) {
			r.at(40)
			r.comes(fed{offset: 5, end: 8}, fed{offset: 6, end: 8}, fed{offset: 7, end: 9}, fed{offset: 8, end: 9})
		}, []string{"5 at 40 s", "6 at 40 s", "7 at 40 s", "presses at 40 s", "robots at 40 s", "8 at 40 s"}},
		{"five that take 20 s each", func(r *waitRig) {
			for n := range int64(5) {
				r.comes(fed{offset: n, end: 5, do: slow})
			}
			r.at(200)
		}, []string{"0 at 20 s", "1 at 40 s", "2 at 60 s", "3 at 80 s", "4 at 100 s", "presses at 100 s", "robots at 100 s"}},
		{"the rest never came", func(r *waitRig) { r.at(10); r.comes(fed{offset: 5, end: 8}); r.at(200) },
			[]string{"5 at 10 s", "presses at 40 s", "robots at 40 s"}},
		{"the reader lost, and the next one's first after 70 s", func(r *waitRig) {
			r.at(10)
			r.comes(fed{offset: 5, end: 8}, fed{lost: io.ErrUnexpectedEOF})
			r.at(80)
			r.comes(fed{offset: 6, end: 8}, fed{offset: 7, end: 8})
		}, []string{"5 at 10 s", "6 at 80 s", "7 at 80 s", "presses at 80 s", "robots at 80 s"}},
		{"each reader lost, the broker away for good", func(r *waitRig) {
			r.at(10)
			r.comes(fed{offset: 5, end: 8})
			for s := 11; s < 200; s += 10 {
				r.comes(fed{lost: io.ErrUnexpectedEOF})
				r.at(s)
			}
		}, []string{"5 at 10 s", "presses at 100 s", "robots at 100 s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			held := true
			got := waits(t, false, func(r *waitRig) {
				r.c.ExpectBacklog()
				held = r.c.CatchingUp() && r.c.Reading()
				tc.do(r)
				held = held && !r.c.CatchingUp() && !r.c.Reading()
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("it went\n%q\nwant\n%q", got, tc.want)
			}
			if !held {
				t.Error("the wait is not on from the start, or not over at the end")
			}
		})
	}
}

// TestHold_WhatComesMeanwhileIsReadBeforeARobotGoes: long after Core has caught
// up its database goes away under a message, alone when it came. Robots wait from
// there until the two that came meanwhile are read; where the reader's queue was
// full, until the ones it had no room for are too. With nothing behind the
// message they go once it is handled. A wait that was on goes on through it.
func TestHold_WhatComesMeanwhileIsReadBeforeARobotGoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		start       bool // the start's wait is still on
		queue, room int64
		comes       []fed
		later       int64 // the queue at the end the first look gave
		want        string
	}{
		{"nothing behind it", false, 0, 100, nil, 0, "5, presses, robots"},
		{"two behind it", false, 2, 100, []fed{{offset: 6, end: 7}, {offset: 7, end: 8}, {offset: 8, end: 9}}, 1, "5, 6, 7, presses, robots, 8"},
		{"more than the queue holds", false, 2, 2, []fed{{offset: 6, end: 7}, {offset: 7, end: 8}, {offset: 8, end: 9}, {offset: 9, end: 10}}, 1,
			"5, 6, 7, 8, presses, robots, 9"},
		{"in the middle of what waited at the start", true, 2, 100, []fed{{offset: 6, end: 8}, {offset: 7, end: 8}}, 0, "5, 6, 7, presses, robots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			said := waits(t, false, func(r *waitRig) {
				first := fed{offset: 5, end: 6, do: r.held(100)}
				if tc.start {
					r.c.ExpectBacklog()
					first.end = 8
				} else {
					r.comes(fed{offset: 4, end: 5})
				}
				r.queue(tc.queue, tc.room)
				r.feed <- first
				time.Sleep(90 * time.Second)
				synctest.Wait()
				if !r.c.CatchingUp() || !r.c.Reading() {
					t.Error("nothing waits while the message is held")
				}
				for _, f := range tc.comes {
					r.feed <- f
					r.queue(tc.later, tc.room)
					synctest.Wait()
				}
				time.Sleep(20 * time.Second)
			})
			var got []string
			for _, s := range said {
				got = append(got, strings.Split(s, " ")[0])
			}
			if got := strings.TrimPrefix(strings.Join(got, ", "), "4, "); got != tc.want {
				t.Errorf("it went %s, want %s", got, tc.want)
			}
		})
	}
}

// TestCatchUp_AFaultThatComesEveryTime: what can hold robots again and again. A
// press whose door hangs holds them 30 s. A database that fails the first read of
// every message, or a broker that loses each reader after a message, holds them
// for as long as it lasts, for what waited is not read; past two minutes the
// freeze watch says so, and once it stops they go.
func TestCatchUp_AFaultThatComesEveryTime(t *testing.T) {
	t.Parallel()
	t.Run("a press hangs", func(t *testing.T) {
		t.Parallel()
		got := waits(t, true, func(r *waitRig) {
			r.c.ExpectBacklog()
			r.at(5)
			r.comes(fed{offset: 5, end: 6})
			if !r.c.CatchingUp() || r.c.Reading() {
				t.Error("while the presses are tried robots do not wait, or no press may start")
			}
			r.at(200)
		})
		if want := []string{"5 at 5 s", "presses at 5 s", "robots at 35 s"}; !slices.Equal(got, want) {
			t.Errorf("it went %q, want %q", got, want)
		}
	})
	for name, again := range map[string]func(r *waitRig, n int64){
		"the database fails every message once": func(r *waitRig, n int64) {
			r.queue(1, 100)
			r.comes(fed{offset: n, end: n + 1, do: r.held(5)})
		},
		"each reader is lost after a message": func(r *waitRig, n int64) {
			r.comes(fed{offset: n, end: n + 5}, fed{lost: io.ErrUnexpectedEOF})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := waits(t, false, func(r *waitRig) {
				for n := range int64(30) {
					again(r, n)
					r.at(int(n+1) * 10)
					ran := time.Since(r.began)
					if long := r.c.wait.long(time.Now()); !r.c.CatchingUp() || long > 0 && ran < 2*time.Minute || long == 0 && ran > 130*time.Second {
						t.Errorf("%s into it: robots wait %t, and the watch says %s", ran, r.c.CatchingUp(), long)
					}
				}
				r.queue(0, 100)
				r.comes(fed{offset: 30, end: 31})
				r.at(400)
			})
			if last := got[len(got)-1]; !strings.HasPrefix(last, "robots at 3") || slices.IndexFunc(got, func(s string) bool { return strings.HasPrefix(s, "robots") }) != len(got)-1 {
				t.Errorf("it went %q, want the robots once, after all of it", got)
			}
		})
	}
}

// TestCatchUp_SaysWhenALimitEndedIt: the journal says that Core went on without
// what may still wait, or with a press still being tried, once each.
// serial: it reads the log.
func TestCatchUp_SaysWhenALimitEndedIt(t *testing.T) {
	var out bytes.Buffer
	prev := log.Writer()
	log.SetOutput(io.MultiWriter(prev, &out))
	defer log.SetOutput(prev)
	waits(t, true, func(r *waitRig) { r.c.ExpectBacklog(); r.at(300) })
	for _, line := range []string{"messaging: no message for 1m30s: Core goes on without what may still wait at the broker",
		"messaging: a press that waited is still being tried after 30s: robots go"} {
		if n := strings.Count(out.String(), line); n != 1 {
			t.Errorf("%q is logged %d times, want once", line, n)
		}
	}
}
