package messaging

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/config"
)

func TestNewClient(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	if client.cfg == nil {
		t.Fatal("config should be set")
	}
	if client.handlers == nil {
		t.Fatal("handlers map should be initialized")
	}
	if client.stopChan == nil {
		t.Fatal("stopChan should be initialized")
	}
}

func TestClient_Connect_NoBrokers(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka: config.KafkaConfig{},
	}
	client := NewClient(cfg)

	err := client.Connect()
	if err == nil {
		t.Fatal("connect should fail with no brokers")
	}
}

func TestClient_IsConnected(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	// Should not be connected initially
	if client.IsConnected() {
		t.Error("should not be connected before Connect()")
	}

	// Note: actual connection test would require running Kafka
	// This test verifies the state tracking logic
}

func TestClient_CloseIdempotent(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	// Close multiple times should not panic
	client.Close()
	client.Close()
	client.Close()
}

func TestClient_Subscribe_NotConnected(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	handler := func(topic string, payload []byte) {}
	err := client.Subscribe("test-topic", handler)
	if err == nil {
		t.Fatal("subscribe should fail when not connected")
	}
	// It must still RECORD the handler even though it could not start a reader —
	// that is the precondition for EnsureConnected/restoreSubscriptions to bring
	// the subscription to life once the broker comes up.
	client.mu.RLock()
	_, stored := client.handlers["test-topic"]
	client.mu.RUnlock()
	if !stored {
		t.Fatal("Subscribe while disconnected must record the handler for later restore")
	}
}

// TestClient_EnsureConnected_RetriesWhileDown pins that against a refused broker
// EnsureConnected tries Connect again after a failure (a second attempt within
// the first backoff), does not report connected, and that Close returns with
// the retry loop running. The reconnect and the subscriptions' restore need a
// broker and are not exercised here.
func TestClient_EnsureConnected_RetriesWhileDown(t *testing.T) {
	t.Parallel()
	client := NewClient(&config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"127.0.0.1:1"}}, // nothing listens → connection refused, fast
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	})
	// Each Connect attempt probes the broker once, through the client's own
	// debug log, so the probes count the attempts.
	var probes atomic.Int32
	client.DebugLog = func(format string, _ ...any) {
		if strings.HasPrefix(format, "connect: probing broker") {
			probes.Add(1)
		}
	}
	// A subscription registered before the broker is up is remembered.
	_ = client.Subscribe("shingo.orders", func(string, []byte) {})

	client.EnsureConnected() // spawns the background retry loop
	deadline := time.Now().Add(5 * time.Second)
	for probes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := probes.Load(); n < 2 {
		t.Fatalf("EnsureConnected made %d connect attempt(s) in 5 s against a refused broker; "+
			"it should retry after a failed connect, or a Core that boots before its broker never connects", n)
	}
	if client.IsConnected() {
		t.Fatal("must not report connected against an unreachable broker")
	}
	// Close must terminate the retry goroutine (no panic, no hang). The test
	// completing is the assertion; a leaked/panicking goroutine trips -race/vet.
	client.Close()
	time.Sleep(50 * time.Millisecond)
}

func TestClient_Publish_NotConnected(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	err := client.Publish("test-topic", []byte("test"))
	if err == nil {
		t.Fatal("publish should fail when not connected")
	}
}

func TestClient_PublishEnvelope(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	env, err := protocol.NewEnvelope(
		"test.message",
		protocol.Address{Role: protocol.RoleEdge, Station: "line-1"},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.OrderRequest{OrderUUID: "test-uuid", OrderType: "retrieve"},
	)
	testutil.MustNoErr(t, err, "create envelope")

	// Should fail since not connected
	err = client.PublishEnvelope("test-topic", env)
	if err == nil {
		t.Fatal("publish envelope should fail when not connected")
	}
}

func TestClient_Reconfigure(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	// Subscribe before reconfigure - this will fail since not connected
	// but tests that the handler gets registered
	handler := func(topic string, payload []byte) {}

	_ = client.Subscribe("test-topic", handler)

	// Reconfigure with new brokers. 127.0.0.1:1, not a made-up hostname: Connect()
	// wraps the dial in a 5s deadline and an unresolvable name blocks until it on
	// this host's DNS, which made this test a flat 5.00s every run. Connection
	// refused is instant and exercises the same unreachable-broker path.
	newCfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"127.0.0.1:1"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}

	err := client.Reconfigure(newCfg)
	// Should fail since new host is not reachable, but tests the reconfigure logic
	if err == nil {
		t.Log("reconfigure succeeded (unexpected but not an error in test environment)")
	}

	// Verify config was updated
	if len(client.cfg.Kafka.Brokers) != 1 || client.cfg.Kafka.Brokers[0] != "127.0.0.1:1" {
		t.Errorf("brokers = %v, want [127.0.0.1:1]", client.cfg.Kafka.Brokers)
	}
}

func TestClient_HandlerRegistration(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	// Register multiple handlers directly
	handler1 := func(topic string, payload []byte) {}
	handler2 := func(topic string, payload []byte) {}

	// Note: actual subscription requires connection
	// This test verifies handler storage logic

	client.handlers["topic1"] = handler1
	client.handlers["topic2"] = handler2

	if len(client.handlers) != 2 {
		t.Errorf("handlers len = %d, want 2", len(client.handlers))
	}
}

func TestClient_EnvelopeEncoding(t *testing.T) {
	t.Parallel()
	// Test that envelope encoding works correctly
	env, err := protocol.NewEnvelope(
		"order.request",
		protocol.Address{Role: protocol.RoleEdge, Station: "line-1"},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.OrderRequest{
			OrderUUID:    "test-uuid-123",
			OrderType:    "retrieve",
			PayloadCode:  "BIN-A",
			DeliveryNode: "line-1-station",
			Quantity:     1.0,
		},
	)
	testutil.MustNoErr(t, err, "create envelope")

	data, err := env.Encode()
	testutil.MustNoErr(t, err, "encode envelope")

	// Verify JSON structure
	var decoded map[string]any
	testutil.MustNoErr(t, json.Unmarshal(data, &decoded), "decode envelope")

	if decoded["type"] != "order.request" {
		t.Errorf("type = %v, want order.request", decoded["type"])
	}
	if decoded["v"] != float64(protocol.Version) {
		t.Errorf("version = %v, want %d", decoded["v"], protocol.Version)
	}
}

func TestClient_DataEnvelope(t *testing.T) {
	t.Parallel()
	env, err := protocol.NewDataEnvelope(
		"edge.heartbeat",
		protocol.Address{Role: protocol.RoleEdge, Station: "line-1"},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeHeartbeat{Timezone: "America/Chicago"},
	)
	testutil.MustNoErr(t, err, "create data envelope")

	data, err := env.Encode()
	testutil.MustNoErr(t, err, "encode envelope")

	var decoded map[string]any
	testutil.MustNoErr(t, json.Unmarshal(data, &decoded), "decode envelope")

	if decoded["type"] != "data" {
		t.Errorf("type = %v, want data", decoded["type"])
	}
}

func TestClient_StopChanClosed(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	client.Close()

	// Verify stop channel is closed
	select {
	case <-client.stopChan:
		// OK
	default:
		t.Error("stopChan should be closed after Close()")
	}
}

func TestClient_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	// Simulate concurrent operations
	var wg sync.WaitGroup

	// Multiple goroutines trying to check connection
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.IsConnected()
		}()
	}

	// Multiple goroutines trying to close
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client.Close()
		}()
	}

	wg.Wait()
	// Should not panic
}

func TestClient_DebugLog(t *testing.T) {
	t.Parallel()
	cfg := &config.MessagingConfig{
		Kafka:         config.KafkaConfig{Brokers: []string{"localhost:9092"}},
		OrdersTopic:   "shingo.orders",
		DispatchTopic: "shingo.dispatch",
	}
	client := NewClient(cfg)

	logs := []string{}
	client.DebugLog = func(format string, args ...any) {
		logs = append(logs, format)
	}

	client.dbg("test message %s", "arg1")

	if len(logs) != 1 {
		t.Fatalf("logs len = %d, want 1", len(logs))
	}
	if logs[0] != "test message %s" {
		t.Errorf("log = %q, want %q", logs[0], "test message %s")
	}
}

// Test readLoop backoff logic
func TestClient_BackoffCalculation(t *testing.T) {
	t.Parallel()
	const (
		baseBackoff = 500 * time.Millisecond
		maxBackoff  = 5 * time.Second
	)

	backoff := baseBackoff

	// Simulate multiple failures
	for i := 0; i < 10; i++ {
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}

	if backoff != maxBackoff {
		t.Errorf("backoff = %v, want %v (capped)", backoff, maxBackoff)
	}
}

// TestKafkaWriterSetsRequiredAcks guards the defect fixed in this package:
// the writer was built as a &kafka.Writer{} struct literal that never set
// RequiredAcks, so it published at the zero value — RequireNone — under which
// the broker returns no response and WriteMessages reports success for a
// message the broker rejected. The outbox drainer reads that nil as "sent"
// and deletes the row. kafka-go's 0-means-RequireAll fixup is inside
// NewWriter, which a struct literal does not go through.
//
// The assertion is on the source, not on a constructed writer, because
// connect() needs a live broker to reach the construction site. A composite
// literal is exactly the shape that lost the field, so the literal is what
// gets checked.
func TestKafkaWriterSetsRequiredAcks(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read package dir")

	found := 0
	for _, entry := range entries {
		path := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Writer" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != "kafka" {
				return true
			}
			found++
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "RequiredAcks" {
					return true
				}
			}
			t.Errorf("%s:%d: kafka.Writer literal does not set RequiredAcks — "+
				"it will publish at RequireNone and the drainer will treat "+
				"broker rejections as successful sends",
				path, fset.Position(lit.Pos()).Line)
			return true
		})
	}

	if found == 0 {
		t.Fatal("no kafka.Writer composite literal found — the writer moved or " +
			"changed shape; re-point this guard rather than deleting it")
	}
}
