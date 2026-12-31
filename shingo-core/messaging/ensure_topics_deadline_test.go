package messaging

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/segmentio/kafka-go"

	"shingocore/config"
)

// A broker that accepts and never answers does not hold Connect: ensureTopics
// gives up after the broker-probe timeout. Connect holds the client's lock
// across it, so an unbounded wait stalled every reader of that lock (the health
// strip, the config page, the outbox drainer).
func TestEnsureTopics_ASilentBrokerDoesNotHoldIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ours, brokers := net.Pipe()
		defer brokers.Close()
		go io.Copy(io.Discard, brokers) // takes what is sent and never answers
		conn := kafka.NewConn(ours, "", 0)
		defer conn.Close()

		const timeout = 3 * time.Second
		c := NewClient(&config.MessagingConfig{Kafka: config.KafkaConfig{DialTimeout: timeout}})
		began := time.Now()
		c.ensureTopics(conn, "orders")
		if d := time.Since(began); d != timeout {
			t.Errorf("ensureTopics waited %s on a silent broker, want its probe timeout, %s", d, timeout)
		}
	})
}
