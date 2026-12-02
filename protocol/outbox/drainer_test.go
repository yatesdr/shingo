package outbox

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// mockStore implements Store for testing.
type mockStore struct {
	mu        sync.Mutex
	pending   []Message
	acked     []int64
	retried   []int64
	exhausted []exhaustedRow
	purged    bool
	listErr   error
	listCalls int // drain passes observed; a connected drain lists first

	// The cutoffs the last purge was called with. Delivered rows and dead
	// letters have different retentions, and passing one value for both is
	// exactly the bug this records.
	purgeDelivered  time.Duration
	purgeDeadLetter time.Duration
}

type exhaustedRow struct {
	id     int64
	reason string
}

func (m *mockStore) ListPendingOutbox(limit int) ([]Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	if m.listErr != nil {
		return nil, m.listErr
	}
	n := len(m.pending)
	if n > limit {
		n = limit
	}
	result := make([]Message, n)
	copy(result, m.pending[:n])
	return result, nil
}

func (m *mockStore) AckOutbox(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acked = append(m.acked, id)
	return nil
}

func (m *mockStore) IncrementOutboxRetries(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retried = append(m.retried, id)
	return nil
}

func (m *mockStore) MarkOutboxExhausted(id int64, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exhausted = append(m.exhausted, exhaustedRow{id: id, reason: reason})
	return nil
}

func (m *mockStore) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purged = true
	m.purgeDelivered, m.purgeDeadLetter = delivered, deadLetter
	return 5, nil
}

// mockPublisher implements Publisher for testing.
type mockPublisher struct {
	mu         sync.Mutex
	connected  bool
	published  []publishedMsg
	publishErr error
}

type publishedMsg struct {
	topic   string
	payload []byte
}

func (m *mockPublisher) Publish(topic string, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.publishErr != nil {
		return m.publishErr
	}
	m.published = append(m.published, publishedMsg{topic: topic, payload: payload})
	return nil
}

func (m *mockPublisher) IsConnected() bool { return m.connected }

func TestDrainer_DrainCycle(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		pending: []Message{
			{ID: 1, Topic: "orders", Payload: []byte("hello"), MsgType: "test", Retries: 0},
			{ID: 2, Topic: "orders", Payload: []byte("world"), MsgType: "test", Retries: 0},
		},
	}
	pub := &mockPublisher{connected: true}

	d := NewDrainer(store, pub, "fallback", 10*time.Millisecond, 50)
	d.drain()

	if len(pub.published) != 2 {
		t.Fatalf("published %d messages, want 2", len(pub.published))
	}
	if len(store.acked) != 2 {
		t.Fatalf("acked %d messages, want 2", len(store.acked))
	}
	if pub.published[0].topic != "orders" {
		t.Errorf("topic = %q, want orders", pub.published[0].topic)
	}
}

func TestDrainer_FallbackTopic(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		pending: []Message{
			{ID: 1, Payload: []byte("hello"), MsgType: "test", Retries: 0},
		},
	}
	pub := &mockPublisher{connected: true}

	d := NewDrainer(store, pub, "default-topic", 10*time.Millisecond, 50)
	d.drain()

	if len(pub.published) != 1 {
		t.Fatal("expected 1 publish")
	}
	if pub.published[0].topic != "default-topic" {
		t.Errorf("topic = %q, want default-topic", pub.published[0].topic)
	}
}

func TestDrainer_SkipsWhenDisconnected(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		pending: []Message{
			{ID: 1, Payload: []byte("hello"), MsgType: "test", Retries: 0},
		},
	}
	pub := &mockPublisher{connected: false}

	d := NewDrainer(store, pub, "orders", 10*time.Millisecond, 50)
	d.drain()

	if len(pub.published) != 0 {
		t.Error("should not publish when disconnected")
	}
	if len(store.acked) != 0 {
		t.Error("should not ack when disconnected")
	}
}

func TestDrainer_RetryOnPublishFail(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		pending: []Message{
			{ID: 1, Payload: []byte("hello"), MsgType: "test", Retries: 3},
		},
	}
	pub := &mockPublisher{connected: true, publishErr: errors.New("kafka down")}

	d := NewDrainer(store, pub, "orders", 10*time.Millisecond, 50)
	d.drain()

	if len(store.retried) != 1 {
		t.Fatal("expected 1 retry")
	}
	if store.retried[0] != 1 {
		t.Errorf("retried msg ID = %d, want 1", store.retried[0])
	}
	if len(store.acked) != 0 {
		t.Error("should not ack failed message")
	}
}

// TestDrainer_DeadLetter: the failed publish that spends a message's last
// attempt dead-letters it, and the one before that does not. A dead letter is
// a spent, undelivered row, so it takes the increment and no ack. The drainer
// itself says which failure that was only in its DEAD-LETTER log line; that
// the stores stop offering such a row is their retries < MaxRetries filter,
// which this mock does not model.
func TestDrainer_DeadLetter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		retries int
		dead    bool
	}{
		{"last attempt", MaxRetries - 1, true},
		{"one attempt left", MaxRetries - 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &mockStore{
				pending: []Message{
					{ID: 1, Payload: []byte("hello"), MsgType: "test", Retries: tc.retries},
				},
			}
			pub := &mockPublisher{connected: true, publishErr: errors.New("kafka down")}

			d := NewDrainer(store, pub, "orders", 10*time.Millisecond, 50)
			var deadLettered []string
			d.DebugLog = func(format string, args ...any) {
				if line := fmt.Sprintf(format, args...); strings.HasPrefix(line, "DEAD-LETTER: msg 1 ") {
					deadLettered = append(deadLettered, line)
				}
			}
			d.drain()

			if !slices.Equal(store.retried, []int64{1}) {
				t.Errorf("retried = %v, want one increment of msg 1", store.retried)
			}
			if len(store.acked) != 0 {
				t.Errorf("acked = %v, want none: an ack records the message as delivered", store.acked)
			}
			if got := len(deadLettered) == 1; got != tc.dead {
				t.Errorf("dead-lettered = %v %q with %d of %d attempts spent, want %v",
					got, deadLettered, tc.retries+1, MaxRetries, tc.dead)
			}
		})
	}
}

func TestDrainer_ListPendingError(t *testing.T) {
	t.Parallel()
	store := &mockStore{listErr: errors.New("db error")}
	pub := &mockPublisher{connected: true}

	d := NewDrainer(store, pub, "orders", 10*time.Millisecond, 50)
	d.drain() // should not panic

	if len(pub.published) != 0 {
		t.Error("should not publish on list error")
	}
}

func TestDrainer_PurgeOld(t *testing.T) {
	t.Parallel()
	store := &mockStore{}
	pub := &mockPublisher{connected: true}

	d := NewDrainer(store, pub, "orders", 1*time.Millisecond, 50)
	d.Start()
	defer d.Stop()
	// Poll until purge fires (drainer runs at 1ms interval, purging every PurgeCycleInterval ticks).
	testutil.Eventually(t, 2*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.purged
	})
}

func TestDrainer_Stop(t *testing.T) {
	t.Parallel()
	store := &mockStore{}
	pub := &mockPublisher{connected: true}

	d := NewDrainer(store, pub, "orders", 1*time.Millisecond, 50)
	d.Start()

	// Stop should return without hanging
	done := make(chan struct{})
	go func() {
		d.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop hung")
	}
}
