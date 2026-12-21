// Package messaging is the Edge's Kafka side: the Client (publish, the order
// and dispatch readers, the ephemeral robot feed), the order-channel reply
// handlers (EdgeHandler), the Heartbeater and its boot burst, and the
// publisher that ships the Edge's plant claims to Core (PlantClaimsPublisher).
package messaging

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	kafkago "github.com/segmentio/kafka-go"

	"shingo/protocol"
	"shingo/protocol/backoff"
	"shingo/protocol/lockcheck"
	"shingo/protocol/types"
	"shingoedge/config"
	"shingoedge/internal/lockorder"
)

// DebugLogFunc is a nil-safe debug logging function.
type DebugLogFunc = types.DebugLogFunc

// writerBatchTimeout bounds how long the Kafka writer waits to fill a batch
// before flushing it. Left unset, kafka-go waits a second, and the outbox
// drainer (protocol/outbox) publishes one message at a time, so every Publish
// would block that second and cap the Edge->Core wire near one message a
// second. The writer stays synchronous: the drainer reads WriteMessages'
// error to drive its retry and dead-letter path, which Async would swallow.
// Scar: messaging-writer-batch-timeout
const writerBatchTimeout = 10 * time.Millisecond

// newDurableWriter is the Client's writer to Core, built by Connect and
// Reconnect. RequiredAcks is set because its zero value is RequireNone, which
// reports success for a message the broker rejected, so the outbox drainer
// would mark the row sent; kafka-go fills RequireAll only in NewWriter, which a
// struct literal skips. BatchTimeout is writerBatchTimeout's.
// PIN: TestKafkaWriterSetsRequiredAcks
func newDurableWriter(brokers []string) *kafkago.Writer {
	return &kafkago.Writer{
		Addr:         kafkago.TCP(brokers...),
		Balancer:     &kafkago.Hash{},
		RequiredAcks: kafkago.RequireOne,
		BatchTimeout: writerBatchTimeout,
	}
}

// Client is the Kafka messaging client.
type Client struct {
	mu lockcheck.RWMutex[lockorder.MessagingClient]

	// messaging returns the Edge's messaging settings by value, taken under
	// the config's read lock (Config.MessagingSettings): the reader goroutine
	// reads the brokers while a save may replace them, so it holds no pointer
	// into the live config.
	messaging func() config.MessagingConfig

	kafkaW     *kafkago.Writer
	kafkaR     *kafkago.Reader
	stopChan   chan struct{}
	SigningKey []byte // optional HMAC key; when set, outbound messages are signed

	// lastPublish is the most recent Publish outcome, for LastPublish().
	// Separate from the mutex above so /status never contends with a publish.
	lastPublish atomic.Pointer[publishOutcome]

	// PartitionKey is stamped on every outbound message as the Kafka record
	// key: the Edge sets it to its station uid, and Core's records carry none.
	// Topics have one partition (shingo-core/messaging/client.go ensureTopics),
	// so the key decides nothing until the count is raised; the writer's
	// balancer is kafka.Hash, which routes by key, so a raised count gives
	// per-station ordering with no change here. Meanwhile an Edge message
	// dumped off the topic carries its station without being decoded.
	PartitionKey string

	DebugLog DebugLogFunc

	// eph is the ephemeral topic while the engine holds it open
	// (ephemeral.go); nil otherwise. Guarded by mu.
	eph *ephemeralRun
	// openEphemeral and openEphemeralWriter open the ephemeral topic's reader
	// and writer (newEphemeralReader, newEphemeralWriter); fields so a test can
	// put fakes under the read loop and the sender. Set once, in NewClient.
	openEphemeral       func(brokers []string, topic string) ephemeralReader
	openEphemeralWriter func(brokers []string) ephemeralWriter
}

// NewClient creates a messaging client over a settings source. messaging must
// return the current settings by value under the config's lock — pass
// (*config.Config).MessagingSettings — so nothing here holds a pointer into
// the live config.
func NewClient(messaging func() config.MessagingConfig) *Client {
	return &Client{
		messaging: messaging,
		stopChan:  make(chan struct{}),
		openEphemeral: func(brokers []string, topic string) ephemeralReader {
			return newEphemeralReader(brokers, topic)
		},
		openEphemeralWriter: func(brokers []string) ephemeralWriter { return newEphemeralWriter(brokers) },
	}
}

// Connect builds the durable writer to Core from the configured brokers. It
// does no I/O (IsConnected says why): nothing dials before the first publish.
func (c *Client) Connect() error {
	m := c.messaging() // outside c.mu: the config's lock is never taken under it
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(m.Kafka.Brokers) == 0 {
		return fmt.Errorf("no kafka brokers configured")
	}

	c.kafkaW = newDurableWriter(m.Kafka.Brokers)
	c.DebugLog.Log("connected to brokers %v", m.Kafka.Brokers)
	return nil
}

// Reconnect closes the existing writer and creates a new one using the
// current config values. This is needed after broker addresses are changed
// at runtime, because a writer's Addr (kafkago.TCP of the brokers) is fixed
// when it is built.
func (c *Client) Reconnect() error {
	m := c.messaging() // outside c.mu: the config's lock is never taken under it
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(m.Kafka.Brokers) == 0 {
		return fmt.Errorf("no kafka brokers configured")
	}

	if c.kafkaW != nil {
		c.kafkaW.Close()
	}

	c.kafkaW = newDurableWriter(m.Kafka.Brokers)

	log.Printf("kafka writer reconnected to %v", m.Kafka.Brokers)
	c.DebugLog.Log("reconnected to brokers %v", m.Kafka.Brokers)
	return nil
}

// Publish sends a message to the given topic.
func (c *Client) Publish(topic string, payload []byte) (err error) {
	// Registered first so it runs LAST, after the read lock is released.
	// Every exit path is recorded, not just the WriteMessages result: the
	// field answers "did the last publish attempt work", and an unset writer
	// or a signing failure are attempts that did not.
	defer func() { c.recordPublish(err) }()

	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.kafkaW == nil {
		return fmt.Errorf("kafka writer not initialized")
	}

	// Sign outbound messages if signing key is configured
	if len(c.SigningKey) > 0 {
		signed, err := protocol.Sign(payload, c.SigningKey)
		if err != nil {
			return fmt.Errorf("sign message: %w", err)
		}
		payload = signed
	}

	c.DebugLog.Log("publish topic=%s len=%d", topic, len(payload))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.kafkaW.WriteMessages(ctx, kafkago.Message{
		Topic: topic,
		Key:   []byte(c.PartitionKey),
		Value: payload,
	})
}

// PublishEnvelope encodes and publishes a protocol envelope to the given topic.
func (c *Client) PublishEnvelope(topic string, env interface{ Encode() ([]byte, error) }) error {
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode envelope: %w", err)
	}
	return c.Publish(topic, data)
}

// Subscribe registers a handler for messages on the given topic.
// The consumer goroutine automatically reconnects on errors with
// exponential backoff capped at 5 seconds.
func (c *Client) Subscribe(topic string, handler func(payload []byte)) error {
	m := c.messaging() // outside c.mu: the config's lock is never taken under it
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.kafkaW == nil {
		return fmt.Errorf("kafka not connected")
	}
	c.kafkaR = kafkago.NewReader(kafkago.ReaderConfig{
		Brokers:     m.Kafka.Brokers,
		Topic:       topic,
		GroupID:     m.Kafka.GroupID,
		Logger:      kafkago.LoggerFunc(c.groupLog),
		ErrorLogger: kafkago.LoggerFunc(c.groupErrorLog),
	})
	c.DebugLog.Log("subscribed to topic=%s group=%s", topic, m.Kafka.GroupID)
	go c.readLoop(topic, handler)
	return nil
}

// groupLog is kafka-go's Logger on the group reader: the join with its member
// and generation, the assignment, the heartbeat's start and stop, the leave,
// to the debug ring. kafka-go's line for each offset committed is dropped:
// the reader commits every message it reads, and that line would fill the
// ring.
func (c *Client) groupLog(format string, args ...any) {
	if strings.HasPrefix(format, "committed offsets") {
		return
	}
	c.DebugLog.Log("group: %s", strings.TrimSuffix(fmt.Sprintf(format, args...), "\n"))
}

// groupErrorLog is kafka-go's ErrorLogger on the group reader, to the
// journal: a join, sync or offset fetch that failed, and the error that ended
// a generation (a rebalance, a heartbeat refused).
func (c *Client) groupErrorLog(format string, args ...any) {
	log.Printf("kafka group: %s", strings.TrimSuffix(fmt.Sprintf(format, args...), "\n"))
}

// readLoop reads messages from Kafka, reconnecting on errors with
// exponential backoff (500ms base, capped at 5s, with ±20% jitter).
func (c *Client) readLoop(topic string, handler func(payload []byte)) {
	bo := backoff.New(500*time.Millisecond, 5*time.Second)

	for {
		c.mu.RLock()
		reader := c.kafkaR
		c.mu.RUnlock()

		if reader == nil {
			return
		}

		msg, err := reader.ReadMessage(context.Background())
		if err != nil {
			// Check if we're shutting down
			select {
			case <-c.stopChan:
				return
			default:
			}

			jittered := bo.Next()
			log.Printf("kafka read error: %v, reconnecting in %v", err, jittered.Round(time.Millisecond))

			timer := time.NewTimer(jittered)
			select {
			case <-c.stopChan:
				timer.Stop()
				return
			case <-timer.C:
			}

			// Recreate the reader from a fresh copy of the settings: a save
			// may have replaced the brokers since the reader was built.
			m := c.messaging() // outside c.mu: the config's lock is never taken under it
			c.mu.Lock()
			if c.kafkaR != nil {
				c.kafkaR.Close()
			}
			c.kafkaR = kafkago.NewReader(kafkago.ReaderConfig{
				Brokers:     m.Kafka.Brokers,
				Topic:       topic,
				GroupID:     m.Kafka.GroupID,
				Logger:      kafkago.LoggerFunc(c.groupLog),
				ErrorLogger: kafkago.LoggerFunc(c.groupErrorLog),
			})
			c.mu.Unlock()
			c.DebugLog.Log("reader reconnected for topic=%s", topic)
			continue
		}

		// Reset backoff on successful read
		bo.Reset()
		c.DebugLog.Log("recv topic=%s len=%d", topic, len(msg.Value))

		// A panic in a handler is recovered so it does not kill the consumer.
		// kafka-go's ReadMessage with a consumer group commits the offset on
		// return, so the message does not replay. Under manual commit
		// (CommitMessages) this wrapper would replay it forever unless it
		// advances the offset before continuing.
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("PANIC kafka-readLoop topic=%s: %v\n%s",
						topic, r, debug.Stack())
				}
			}()
			handler(msg.Value)
		}()
	}
}

// IsConnected reports that a Kafka WRITER EXISTS. It is not broker
// reachability, and callers that want that must use LastPublish.
//
// Connect() performs no I/O — kafkago.TCP resolves lazily — so it cannot fail
// except on an empty broker list, and this returns true from the first Connect
// until Close regardless of whether the broker has been reachable since. The
// drainer nonetheless keys its opening guard off this, and must: a false here
// stops the drain entirely, so making it mean "reachable" would stop retrying
// exactly when retrying is the point.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.kafkaW != nil
}

// publishOutcome is the result of the most recent Publish attempt. Stored
// behind a single atomic pointer so the flag and its timestamp are always read
// as one value — reading two atomics could report a fresh time against a stale
// verdict.
type publishOutcome struct {
	ok bool
	at time.Time
}

func (c *Client) recordPublish(err error) {
	c.lastPublish.Store(&publishOutcome{ok: err == nil, at: time.Now()})
}

// LastPublish reports the outcome of the most recent Publish attempt.
//
// ever is false until something has actually been published, so a freshly
// booted Edge does not report a failure it never had. This is the field that
// answers "is Kafka reachable" — IsConnected does not.
func (c *Client) LastPublish() (ok bool, at time.Time, ever bool) {
	o := c.lastPublish.Load()
	if o == nil {
		return false, time.Time{}, false
	}
	return o.ok, o.at, true
}

// Close shuts down the messaging connection.
func (c *Client) Close() {
	// Signal readLoop to stop
	select {
	case <-c.stopChan:
	default:
		close(c.stopChan)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kafkaW != nil {
		start := time.Now()
		log.Printf("shutdown: kafka writer close: begin")
		c.kafkaW.Close()
		c.kafkaW = nil
		log.Printf("shutdown: kafka writer close: done in %s", time.Since(start).Round(time.Millisecond))
	}
	if c.kafkaR != nil {
		// A group reader's close should leave the consumer group: kafka-go
		// sends the broker a leave when the reader's group is closed.
		start := time.Now()
		log.Printf("shutdown: kafka reader close: begin")
		c.kafkaR.Close()
		c.kafkaR = nil
		log.Printf("shutdown: kafka reader close: done in %s", time.Since(start).Round(time.Millisecond))
	}
	c.closeEphemeralLocked()
}
