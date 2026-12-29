// Package messaging is Core's Kafka side: the client, the outbox drainer, the
// order-channel handler (CoreHandler), and the data subjects and feeds the
// Edges are kept current with (CoreDataService).
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"

	"shingo/protocol"
	"shingo/protocol/backoff"
	"shingo/protocol/clock"
	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingocore/config"
	"shingocore/internal/lockorder"
)

// MessageHandler handles one message read off topic.
type MessageHandler func(topic string, payload []byte)

// writerBatchTimeout bounds how long the Kafka writer waits to fill a batch.
// kafka-go's default is 1 s, and the outbox drainer (protocol/outbox) publishes
// one message at a time, synchronously, so every Publish would wait it out:
// about one message a second (shingo-edge/messaging's constant has the same
// reason). The writer stays synchronous, since the drainer's retry and
// dead-letter path reads WriteMessages' error, and it sets RequiredAcks: the
// zero value, RequireNone, reports success for a message the broker rejected,
// and kafka-go fills RequireAll only in NewWriter, which this struct literal
// skips. The Edge's writer is built the same way.
// PIN: TestKafkaWriterSetsRequiredAcks
const writerBatchTimeout = 10 * time.Millisecond

type Client struct {
	mu         lockcheck.RWMutex[lockorder.MessagingClient]
	cfg        *config.MessagingConfig
	kafka      *kafkaState
	handlers   map[string]MessageHandler
	stopChan   chan struct{}
	closeOnce  sync.Once
	SigningKey []byte // optional HMAC key; when set, outbound messages are signed
	DebugLog   func(string, ...any)
	// Turnover marks each handled message as one turn of the inbound consumer
	// (the freeze alarm). Set before Subscribe; nil marks nothing.
	Turnover *liveness.Loop

	// PartitionKey is stamped on every outbound message as the Kafka record
	// key. The Edge sets it to its station uid; Core sets none, an empty key,
	// which kafka.Hash routes as one key (record). Topics are created with one
	// partition (ensureTopics), so the key routes nothing until the count is
	// raised; then the writer's balancer, kafka.Hash, keeps each writer's
	// records on one partition, in order, with no change here.
	PartitionKey string

	// ephemeralHandler is what SubscribeEphemeral registered: every message
	// read off the ephemeral topic, raw (ephemeral.go). Guarded by mu.
	ephemeralHandler func(data []byte)
	// openEphemeral opens the ephemeral topic's reader (newEphemeralReader);
	// a field so a test can put a fake reader under the read loop. Set once,
	// in NewClient.
	openEphemeral func(brokers []string, topic string) ephemeralReader
	// attemptEphemeral is one create-and-verify of the ephemeral topic
	// (attemptEphemeral), ephemeralRetry the wait between attempts while it
	// does not verify (ephemeralRetryEvery), and ephemeralClock the clock that
	// wait is timed on: the wall clock (clock.Real), never the sim clock,
	// because the broker it waits on is real (docs/dev-env/sim.md, "Which
	// loops scale with sim time"). Fields so a test can stand in a broker that is
	// silent, then answers, count the attempts, and step the waits itself on a
	// manual clock instead of sleeping through them. Set once, in NewClient.
	attemptEphemeral func(brokers []string, timeout time.Duration, topic string) error
	ephemeralRetry   time.Duration
	ephemeralClock   clock.Clock

	// inHand is held shared by a read loop from the moment it takes a message
	// until that message's offset is committed (readLoop). Close takes it whole
	// once the stop channel is closed, so Close returns with no message in
	// hand: the handler finished with the engine and the database still up.
	// Never taken under mu.
	inHand sync.RWMutex
	// closeWait is the longest Close waits for a message in hand
	// (closeWaitLimit); a field so a test can wedge a handler without waiting
	// that long. Set once, in NewClient.
	closeWait time.Duration
	// wait is Core's wait for what came while it was away (backlog.go).
	wait catchUp
	// openGroup opens a topic's reader in Core's group (newGroupReader); a field
	// so a test can lose one reader and give the next. Set once, in NewClient.
	openGroup func(topic string) kafkaReader
}

// closeWaitLimit is the longest Close waits for the message in hand. A safety
// net, as the engine's stop limit is (engine.engineStopDrainLimit, 30 s): a
// handler is one message's work, so a wait this long means it is wedged, and
// the stop goes on and closes under it. It fits the service's stop timeout
// with the engine's: systemd's 90 s default, of which the web server takes up
// to 5 s and the engine up to 30 s.
// PIN: TestClose_AWedgedHandlerHoldsCloseNoLongerThanItsLimit
const closeWaitLimit = 30 * time.Second

type kafkaState struct {
	readers map[string]kafkaReader
	writer  *kafka.Writer
	// ephemeral is the ephemeral topic once this connection verified it; nil
	// while it is not configured or not verified (ephemeral.go).
	ephemeral *ephemeralLink
}

// kafkaReader is the part of *kafka.Reader that readLoop drives. It is an
// interface so a test can put a fake reader under readLoop and see, without a
// broker, whether the offset is committed before or after the handler runs.
type kafkaReader interface {
	FetchMessage(ctx context.Context) (kafka.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafka.Message) error
	Stats() kafka.ReaderStats // for its queue: what it has fetched ahead (backlog)
	Close() error
}

func NewClient(cfg *config.MessagingConfig) *Client {
	c := &Client{
		cfg:      cfg,
		handlers: make(map[string]MessageHandler),
		stopChan: make(chan struct{}),
		openEphemeral: func(brokers []string, topic string) ephemeralReader {
			return newEphemeralReader(brokers, topic)
		},
		attemptEphemeral: attemptEphemeral,
		ephemeralRetry:   ephemeralRetryEvery,
		ephemeralClock:   clock.Real(),
		closeWait:        closeWaitLimit,
		wait:             catchUp{look: make(chan struct{}, 1)},
	}
	c.openGroup = func(topic string) kafkaReader {
		return newGroupReader(c.cfg.Kafka, topic, c.groupLog, c.groupErrorLog)
	}
	return c
}

func (c *Client) dbg(format string, args ...any) {
	if fn := c.DebugLog; fn != nil {
		fn(format, args...)
	}
}

func (c *Client) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.cfg.Kafka.Brokers) == 0 {
		return fmt.Errorf("no kafka brokers configured")
	}

	// Verify at least one broker is reachable
	var conn *kafka.Conn
	var connErr error
	for _, broker := range c.cfg.Kafka.Brokers {
		c.dbg("connect: probing broker %s", broker)
		ctx, cancel := context.WithTimeout(context.Background(), c.cfg.Kafka.DialTimeoutOr())
		conn, connErr = kafka.DialContext(ctx, "tcp", broker)
		cancel()
		if connErr == nil {
			log.Printf("messaging: kafka connected to %s", broker)
			c.dbg("connect: broker %s ok", broker)
			break
		}
		c.dbg("connect: broker %s failed: %v", broker, connErr)
	}
	if connErr != nil {
		return fmt.Errorf("kafka connect: %w", connErr)
	}

	// Ensure configured topics exist before setting up readers/writer
	c.ensureTopics(conn, c.cfg.OrdersTopic, c.cfg.DispatchTopic)
	conn.Close()

	c.kafka = &kafkaState{
		readers: make(map[string]kafkaReader),
		writer: &kafka.Writer{
			Addr:         kafka.TCP(c.cfg.Kafka.Brokers...),
			Balancer:     &kafka.Hash{},
			RequiredAcks: kafka.RequireOne,
			BatchTimeout: writerBatchTimeout,
		},
	}
	// After the durable topics and the writer, and on its own goroutine: the
	// live robot feed is optional, a topic that will not verify leaves it off
	// and is tried again each minute, and none of it holds Connect.
	c.startEphemeralLocked()
	return nil
}

func (c *Client) Publish(topic string, payload []byte) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.kafka == nil || c.kafka.writer == nil {
		return fmt.Errorf("kafka not connected")
	}

	// Sign outbound messages if signing key is configured
	if len(c.SigningKey) > 0 {
		signed, err := protocol.Sign(payload, c.SigningKey)
		if err != nil {
			return fmt.Errorf("sign message: %w", err)
		}
		payload = signed
	}

	c.dbg("publish: topic=%s size=%d", topic, len(payload))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.kafka.writer.WriteMessages(ctx, c.record(topic, payload))
}

// record is the Kafka record Publish writes. Its key is never nil, so the
// writer's kafka.Hash puts every record this client writes on one partition
// of a topic, whatever the topic's partition count (a nil key goes round
// robin): Core's records reach an Edge in the order Core sent them, which the
// Edge's Actable assumes of a snapshot and the ack that follows it.
// PIN: TestPublish_EveryRecordTakesOnePartition
func (c *Client) record(topic string, payload []byte) kafka.Message {
	return kafka.Message{Topic: topic, Key: []byte(c.PartitionKey), Value: payload}
}

// ensureTopics creates Kafka topics if they don't already exist.
// Requires a live connection to any broker; uses it to discover the
// controller and issue CreateTopics. Errors are logged but not fatal
// since the broker may have auto.create.topics.enable=true anyway.
func (c *Client) ensureTopics(conn *kafka.Conn, topics ...string) {
	if len(topics) == 0 {
		return
	}

	// Every step is bounded by the broker-probe timeout: Connect holds the
	// client's lock across this, and a controller that accepts and never
	// answers would otherwise hold it, and every reader of it, for good.
	timeout := c.cfg.Kafka.DialTimeoutOr()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	controller, err := conn.Controller()
	if err != nil {
		log.Printf("messaging: cannot find controller for topic creation: %v", err)
		return
	}

	controllerAddr := net.JoinHostPort(controller.Host, strconv.Itoa(controller.Port))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	controllerConn, err := kafka.DialContext(ctx, "tcp", controllerAddr)
	cancel()
	if err != nil {
		log.Printf("messaging: cannot connect to controller: %v", err)
		return
	}
	defer controllerConn.Close()
	_ = controllerConn.SetDeadline(time.Now().Add(timeout))

	configs := make([]kafka.TopicConfig, len(topics))
	for i, t := range topics {
		configs[i] = kafka.TopicConfig{
			Topic:             t,
			NumPartitions:     1,
			ReplicationFactor: 1,
		}
	}

	if err := controllerConn.CreateTopics(configs...); err != nil {
		log.Printf("messaging: topic auto-create: %v", err)
	} else {
		log.Printf("messaging: ensured topics exist: %v", topics)
	}
}

func (c *Client) Subscribe(topic string, handler MessageHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.handlers[topic] = handler

	if c.kafka == nil {
		return fmt.Errorf("kafka not connected")
	}
	reader := c.openGroup(topic)
	c.kafka.readers[topic] = reader
	c.dbg("subscribe: topic=%s group=%s", topic, c.cfg.Kafka.GroupID)
	go c.readLoop(topic, reader, handler)
	return nil
}

// groupLog is kafka-go's Logger on a group reader: the join with its member
// and generation, the assignment, the heartbeat's start and stop, the leave,
// to the debug log. kafka-go's line for each offset committed is dropped:
// the read loop commits every message it handles, and that line would bury
// the rest.
func (c *Client) groupLog(format string, args ...any) {
	if strings.HasPrefix(format, "committed offsets") {
		return
	}
	c.dbg("group: %s", strings.TrimSuffix(fmt.Sprintf(format, args...), "\n"))
}

// groupErrorLog is kafka-go's ErrorLogger on a group reader, to the journal:
// a join, sync or offset fetch that failed, and the error that ended a
// generation (a rebalance, a heartbeat refused).
func (c *Client) groupErrorLog(format string, args ...any) {
	log.Printf("messaging: kafka group: %s", strings.TrimSuffix(fmt.Sprintf(format, args...), "\n"))
}

// errLeftAtStop unwinds a handler whose message a stop left unhandled (Hold):
// the read loop recovers it and commits nothing.
var errLeftAtStop = errors.New("messaging: stopped while holding a message")

// Hold keeps the message in hand until try succeeds, for a gate whose read
// failed with err before the handler ran (middleware.NewInboxDedup). It is
// called on the read loop's goroutine, so nothing behind the message is handled
// or committed meanwhile. The consumer group does not mind the wait: kafka-go
// beats on a goroutine of its own and has no limit between fetches. At a stop
// Hold does not return: the read loop leaves the message uncommitted for the
// next reader, and Close is not kept waiting. It logs once when it holds and
// once when it goes on; one that lasts raises the inbound consumer's frozen
// alarm (Turnover). Robots wait from here until what came meanwhile is read, each
// failed try a sign that the wait goes on (backlog.go).
// PIN: TestHold_KeepsTheMessageUntilTheReadAnswers
// PIN: TestCatchUp_NoRobotGoesBeforeTheCancelThatWaited
// PIN: TestHold_AStopLeavesTheMessageForTheNextReader
func (c *Client) Hold(what string, err error, try func() error) {
	c.mu.RLock()
	stop := c.stopChan
	c.mu.RUnlock()

	c.wait.hold()
	start := time.Now()
	log.Printf("messaging: holding the message in hand, and every one behind it: %s: %v", what, err)
	bo := newReadBackoff()
	for err != nil {
		timer := time.NewTimer(bo.Next())
		select {
		case <-stop:
			timer.Stop()
			panic(errLeftAtStop)
		case <-timer.C:
		}
		err = try()
		c.wait.goesOn()
	}
	log.Printf("messaging: going on after %s: %s", time.Since(start).Round(time.Millisecond), what)
}

// newReadBackoff is the read loop's wait between tries, at Kafka or in a Hold:
// 500ms base, capped at 5s, with ±20% jitter.
func newReadBackoff() *backoff.Exponential {
	return backoff.New(500*time.Millisecond, 5*time.Second)
}

// readLoop reads messages from Kafka, reconnecting on errors with exponential
// backoff (newReadBackoff).
func (c *Client) readLoop(topic string, reader kafkaReader, handler MessageHandler) {
	bo := newReadBackoff()

	// Capture our stop channel once under the lock. Reconfigure swaps c.stopChan
	// (under the lock) and closes the old one; selecting on this local instead of
	// re-reading the field every iteration both removes the data race and makes
	// this loop exit on ITS stop signal rather than silently following the swap
	// to the new channel and never stopping.
	c.mu.RLock()
	stop := c.stopChan
	c.mu.RUnlock()
	waited := &backlog{ends: map[int]int64{}}

	for {
		// Fetch, handle, then commit: the offset moves only after the handler has
		// run, so a crash delivers the message again. An order's message handled to
		// the end is dropped then (middleware.NewInboxDedup), an ask of a replay
		// kind is answered as before (asks.Server.replayed), and the rest is handled
		// again.
		msg, err := reader.FetchMessage(context.Background())
		if err != nil {
			select {
			case <-stop:
				return
			default:
			}

			jittered := bo.Next()
			log.Printf("kafka read error: topic=%s: %v, reconnecting in %v", topic, err, jittered.Round(time.Millisecond))
			c.dbg("read error: topic=%s error=%v backoff=%v", topic, err, jittered.Round(time.Millisecond))

			timer := time.NewTimer(jittered)
			select {
			case <-stop:
				timer.Stop()
				return
			case <-timer.C:
			}

			// Recreate the reader
			c.mu.Lock()
			reader.Close()
			reader = c.openGroup(topic)
			if c.kafka != nil {
				c.kafka.readers[topic] = reader
			}
			c.mu.Unlock()
			waited = &backlog{ends: map[int]int64{}}
			c.wait.readerLost()

			// No Reset here: a reset on the error path would retry a down
			// broker at the base interval forever. The backoff resets on a
			// successful read, below, as protocol/backoff's doc shows.
			continue
		}

		// The message is in hand until its offset is committed: Close waits
		// for it (inHand). One taken after the stop is left alone, neither
		// handled nor committed, so the next reader is given it and handles
		// it whole.
		c.inHand.RLock()
		select {
		case <-stop:
			c.inHand.RUnlock()
			return
		default:
		}
		// Reset backoff on successful read.
		bo.Reset()
		c.dbg("received: topic=%s size=%d", msg.Topic, len(msg.Value))
		c.take(waited, msg)
		left := false
		func() {
			defer func() {
				if r := recover(); r == errLeftAtStop {
					left = true
				} else if r != nil {
					log.Printf("kafka handler panic: topic=%s: %v\n%s", topic, r, debug.Stack())
				}
			}()
			c.Turnover.Turn(func() { handler(msg.Topic, msg.Value) })
		}()
		if left {
			c.inHand.RUnlock()
			return // not handled, so not committed: the next reader is given it
		}
		c.took(waited, msg, reader)
		// Committed whether the handler returned or panicked: a message that
		// panics every time must not wedge the partition. One whose gate did not
		// read is held (Hold). A failed commit is not a loss: the message was
		// handled, the next one's commit moves the offset past it, and if the
		// process dies first it is delivered once more.
		if err := reader.CommitMessages(context.Background(), msg); err != nil {
			log.Printf("kafka commit error: topic=%s offset=%d: %v", topic, msg.Offset, err)
		}
		c.inHand.RUnlock()
	}
}

// PublishEnvelope encodes and publishes a protocol envelope to the given topic.
func (c *Client) PublishEnvelope(topic string, env interface{ Encode() ([]byte, error) }) error {
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode envelope: %w", err)
	}
	c.dbg("publish envelope: topic=%s size=%d", topic, len(data))
	return c.Publish(topic, data)
}

func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.kafka != nil
}

// EnsureConnected keeps retrying Connect in the background until it succeeds
// or the client is closed, then starts readers for every handler Subscribe
// recorded while the connection was down, so a Core that boots before its
// broker connects when the broker comes up. Only the first connect needs it:
// readLoop's backoff keeps a reader alive across later broker blips, and
// kafka.Writer reconnects itself. A no-op when connected.
// PIN: TestClient_EnsureConnected_RetriesWhileDown
func (c *Client) EnsureConnected() {
	if c.IsConnected() {
		return
	}
	// Capture the stop channel once, like readLoop, so a Reconfigure swap can't
	// make this goroutine follow the new channel and never stop.
	c.mu.RLock()
	stop := c.stopChan
	c.mu.RUnlock()

	go func() {
		bo := backoff.New(1*time.Second, 30*time.Second)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := c.Connect(); err != nil {
				d := bo.Next()
				log.Printf("messaging: kafka connect failed (%v); retrying in %v", err, d.Round(time.Millisecond))
				timer := time.NewTimer(d)
				select {
				case <-stop:
					timer.Stop()
					return
				case <-timer.C:
				}
				continue
			}
			log.Printf("messaging: kafka connected on retry — restoring subscriptions")
			c.restoreSubscriptions()
			return
		}
	}()
}

// restoreSubscriptions starts a reader for every handler registered via
// Subscribe. Called after a successful late Connect() so subscriptions that
// no-op'd while the broker was down (Subscribe stores the handler but skips the
// reader when not connected) come to life. Snapshots under the lock, then calls
// Subscribe (which locks itself) outside it.
func (c *Client) restoreSubscriptions() {
	c.mu.RLock()
	handlers := make(map[string]MessageHandler, len(c.handlers))
	for topic, h := range c.handlers {
		handlers[topic] = h
	}
	c.mu.RUnlock()
	for topic, handler := range handlers {
		if err := c.Subscribe(topic, handler); err != nil {
			log.Printf("messaging: restore subscription %s: %v", topic, err)
		}
	}
}

// Reconfigure closes the existing connection and reconnects with new config.
// All previously registered subscriptions are automatically restored.
func (c *Client) Reconfigure(cfg *config.MessagingConfig) error {
	c.Close()
	c.mu.Lock()
	c.cfg = cfg
	c.stopChan = make(chan struct{})
	c.closeOnce = sync.Once{}
	// Snapshot handlers before releasing lock
	handlers := make(map[string]MessageHandler, len(c.handlers))
	for k, v := range c.handlers {
		handlers[k] = v
	}
	c.mu.Unlock()

	if err := c.Connect(); err != nil {
		return err
	}

	// Re-subscribe all previously registered handlers
	for topic, handler := range handlers {
		if err := c.Subscribe(topic, handler); err != nil {
			log.Printf("messaging: re-subscribe %s after reconfigure: %v", topic, err)
		}
	}
	return nil
}

// Close stops the read loops, waits for the message in hand, then closes the
// readers and the writer. A read loop that holds a message when the stop comes
// finishes it: its handler runs and its offset is committed before Close
// returns, so a stop does not cut a handler in half. A message taken after the
// stop, or held before its handler (Hold), is left for the next reader. A handler still running at closeWait is
// closed under, with a log line.
// PIN: TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery
func (c *Client) Close() {
	c.mu.Lock()
	c.closeOnce.Do(func() {
		close(c.stopChan)
	})
	c.mu.Unlock()

	start := time.Now()
	log.Printf("messaging: shutdown: wait for the message in hand: begin")
	c.waitForMessageInHand()
	log.Printf("messaging: shutdown: wait for the message in hand: done in %s", time.Since(start).Round(time.Millisecond))

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kafka != nil {
		for topic, r := range c.kafka.readers {
			// A group reader's close should leave the consumer group:
			// kafka-go sends the broker a leave when the reader's group is
			// closed.
			start := time.Now()
			log.Printf("messaging: shutdown: kafka reader close (topic=%s): begin", topic)
			r.Close()
			log.Printf("messaging: shutdown: kafka reader close (topic=%s): done in %s", topic, time.Since(start).Round(time.Millisecond))
		}
		if c.kafka.writer != nil {
			start := time.Now()
			log.Printf("messaging: shutdown: kafka writer close: begin")
			c.kafka.writer.Close()
			log.Printf("messaging: shutdown: kafka writer close: done in %s", time.Since(start).Round(time.Millisecond))
		}
		start = time.Now()
		log.Printf("messaging: shutdown: ephemeral reader close: begin")
		c.kafka.ephemeral.close()
		log.Printf("messaging: shutdown: ephemeral reader close: done in %s", time.Since(start).Round(time.Millisecond))
		c.kafka = nil
	}
}

// waitForMessageInHand returns once no read loop holds a message, or at
// closeWait. Called with the stop channel closed and mu not held: a loop takes
// mu to replace a failed reader, and a handler may read the client.
func (c *Client) waitForMessageInHand() {
	idle := make(chan struct{})
	go func() {
		c.inHand.Lock()
		defer c.inHand.Unlock()
		close(idle) // no read loop holds a message
	}()
	timer := time.NewTimer(c.closeWait)
	defer timer.Stop()
	select {
	case <-idle:
	case <-timer.C:
		log.Printf("messaging: close: a message was still being handled after %s; closing under it", c.closeWait)
	}
}
