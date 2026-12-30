package messaging

import (
	"log"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"

	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
)

// backlog.go: what waited on a topic while Core was away. A CANCEL sent then is
// behind its REQUEST, and a LOAD is behind the pull that would take its bin as an
// empty. So Core reads all that waited, then tries each press that waited, and
// only then sends a robot. A CANCEL still in its station's own outbox is not on
// the topic, and nothing here waits for it.

// The longest the wait goes on with nothing come, on the wall's clock and not the
// sim's, for the broker is real: to a reader's first message, which the broker
// keeps from a new Core for the 30 s it takes a killed one to be still there
// (newGroupReader); from one message to the next; and to the end of the presses'
// first tries. A wait of longHold is on the freeze watch: a broker or a database
// that comes and goes can renew it for as long as it likes.
const (
	firstWithin   = 90 * time.Second
	nextWithin    = 30 * time.Second
	pressesWithin = 30 * time.Second
	longHold      = 2 * time.Minute
)

// catchUp is Core's wait for what came while it was away. It has two ends: the
// presses start once all that waited is read (reading false), and the robots go
// once each has had one try (since zero). Its goroutine (run) makes both ends,
// whether the last message or a limit brought them.
type catchUp struct {
	mu      lockcheck.Mutex[lockorder.CatchUp]
	since   time.Time     // when the robots' wait began; zero, they do not wait
	reading bool          // what waited is still being read
	heard   time.Time     // the last sign of it: a message, or a held one's failed try
	within  time.Duration // how long after heard the next may come
	held    bool          // a message was held (Client.Hold) since the last one handled

	look    chan struct{} // has run look again: a sign, or the reading's end
	presses func(tried func())
	robots  func()
}

// start begins the wait, or goes on with the one that is.
func (w *catchUp) start(within time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reading, w.heard, w.within = true, time.Now(), within
	if w.since.IsZero() {
		w.since = w.heard
		go w.run()
	}
}

// goesOn is a sign that what waited still comes: the next may take nextWithin.
func (w *catchUp) goesOn() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.heard, w.within = time.Now(), nextWithin
	w.lookAgain()
}

// lookAgain wakes run, which may sleep to an earlier limit.
func (w *catchUp) lookAgain() {
	select {
	case w.look <- struct{}{}:
	default:
	}
}

// readerLost gives the next reader as long to its first message as Core's first
// had, from the last sign: a broker that stays away does not renew it.
func (w *catchUp) readerLost() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.within = firstWithin
}

// hold starts the wait for a message that is held; tookHeld reports, once, that
// one was.
func (w *catchUp) hold() {
	w.start(nextWithin)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held = true
}

func (w *catchUp) tookHeld() (held bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	held, w.held = w.held, false
	return held
}

// isRead ends the reading.
func (w *catchUp) isRead() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reading = false
	w.lookAgain()
}

// left is how long run waits for the next sign, 0 once the reading has ended. At
// its limit it ends here.
func (w *catchUp) left() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.reading {
		return 0
	}
	left := w.within - time.Since(w.heard)
	if left <= 0 {
		w.reading, left = false, 0
		log.Printf("messaging: no message for %s: Core goes on without what may still wait at the broker", w.within)
	}
	return left
}

// run is one wait, from its start to the robots' word. Where the reading starts
// again while the presses are tried, both are waited for again.
func (w *catchUp) run() {
	for {
		for left := w.left(); left > 0; left = w.left() {
			select {
			case <-w.look:
			case <-time.After(left):
			}
		}
		w.tryPresses()
		if robots, ended := w.end(); ended {
			robots()
			return
		}
	}
}

// tryPresses has the presses that waited tried, and returns once each has been,
// or at pressesWithin: a door that hangs holds no robot longer.
func (w *catchUp) tryPresses() {
	w.mu.Lock()
	presses := w.presses
	w.mu.Unlock()
	if presses == nil {
		return
	}
	tried := make(chan struct{})
	presses(sync.OnceFunc(func() { close(tried) }))
	select {
	case <-tried:
	case <-time.After(pressesWithin):
		log.Printf("messaging: a press that waited is still being tried after %s: robots go", pressesWithin)
	}
}

// end lets the robots go and gives what tells them, unless Core reads again.
func (w *catchUp) end() (robots func(), ended bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.reading {
		return nil, false
	}
	log.Printf("messaging: robots go again after %s", time.Since(w.since).Round(time.Millisecond))
	w.since = time.Time{}
	if w.robots == nil {
		return func() {}, true
	}
	return w.robots, true
}

// long is how long robots have waited, 0 until that is longHold.
func (w *catchUp) long(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.since.IsZero() || now.Sub(w.since) < longHold {
		return 0
	}
	return now.Sub(w.since)
}

// ExpectBacklog starts the wait before Core has a reader: called at the start,
// before anything can send a robot. A start with nothing waiting ends it at the
// first message, a heartbeat's minute at the most while a station is up, and at
// firstWithin with none.
// PIN: TestCatchUp_IsOnBeforeTheEngineStarts (cmd/shingocore)
// PIN: TestReadLoop_CatchingUpUntilWhatWaitedIsRead
func (c *Client) ExpectBacklog() {
	log.Printf("messaging: no robot is sent until what waited at the broker is read, or for %s with no message", firstWithin)
	c.wait.start(firstWithin)
}

// PressesFirst gives the wait what tries the presses that waited once all is
// read: run starts them and calls tried when each has had one try.
// PIN: TestCatchUp_APressThatWaitedIsTriedBeforeARobotGoes
func (c *Client) PressesFirst(run func(tried func())) {
	c.wait.mu.Lock()
	defer c.wait.mu.Unlock()
	c.wait.presses = run
}

// OnCaughtUp gives the wait what sends the robots that waited, on a goroutine of
// the wait's own.
func (c *Client) OnCaughtUp(run func()) {
	c.wait.mu.Lock()
	defer c.wait.mu.Unlock()
	c.wait.robots = run
}

// Watch puts a wait that lasts on the freeze watch. Before the watch runs.
// PIN: TestCatchUp_AFaultThatComesEveryTime
func (c *Client) Watch(w *liveness.Watch) {
	w.Condition("the robots' wait", "no robot has been sent for %s: Core is still reading what waited while it was away", c.wait.long)
}

// CatchingUp reports whether robots wait for what came while Core was away: to be
// read, and for the presses among it to be tried.
// PIN: TestReadLoop_CatchingUpUntilWhatWaitedIsRead
func (c *Client) CatchingUp() bool {
	c.wait.mu.Lock()
	defer c.wait.mu.Unlock()
	return !c.wait.since.IsZero()
}

// Reading reports whether what came while Core was away is still being read: no
// press starts, for a later message may call it off.
func (c *Client) Reading() bool {
	c.wait.mu.Lock()
	defer c.wait.mu.Unlock()
	return c.wait.reading
}

// backlog is one reader's, by partition: the offset after the last message that
// waited when the reader took its first one, or when a held message was handled,
// 0 once that message is handled. What comes later does not lengthen it. The
// broker names that offset on each message, so no clock is compared; for a held
// one it is counted from the reader's own queue, whose messages the broker gave
// one by one, each as the last. full is a queue that had no room for more.
type backlog struct {
	ends map[int]int64
	full bool
}

// take counts msg, about to be handled, against b. A reader's first message with
// others behind it starts the wait.
func (c *Client) take(b *backlog, msg kafka.Message) {
	if _, seen := b.ends[msg.Partition]; !seen {
		if waited := msg.HighWaterMark - msg.Offset; waited > 1 {
			log.Printf("messaging: %d messages waited on %s; no robot is sent until they are read", waited, msg.Topic)
			c.wait.start(nextWithin)
		}
		b.ends[msg.Partition] = msg.HighWaterMark
	}
	c.wait.goesOn()
}

// took ends the wait once msg, handled now, is the last of what waited.
func (c *Client) took(b *backlog, msg kafka.Message, reader kafkaReader) {
	c.wait.goesOn()
	next := msg.Offset + 1
	if c.wait.tookHeld() || b.full && next >= b.ends[msg.Partition] {
		s := reader.Stats()
		b.ends[msg.Partition], b.full = next+s.QueueLength, s.QueueLength > 0 && s.QueueLength == s.QueueCapacity
	}
	if next >= b.ends[msg.Partition] {
		b.ends[msg.Partition] = 0
	}
	for _, end := range b.ends {
		if end != 0 {
			return
		}
	}
	c.wait.isRead()
}
