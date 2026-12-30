package messaging

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/kafkareader"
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
//
// Scar: at Springfield a reboot brought Core up before its own broker. The
// first Connect was refused, Subscribe made no reader, nothing retried, and
// Core ran with no dispatch out and no ingest in until restarted by hand.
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

// TestPublish_EveryRecordTakesOnePartition: every record Publish writes, to
// any topic, is balanced by kafka.Hash (the writer's, as the guard below
// holds) to one partition, at every partition count from 1 to 8, for Core's
// empty key and an Edge's station uid alike: what Core sends an Edge reaches
// it in the order sent (shingo-edge corecopy.Actable).
func TestPublish_EveryRecordTakesOnePartition(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"", "edge.one"} {
		c := NewClient(&config.MessagingConfig{})
		c.PartitionKey = key
		balancer := &kafka.Hash{}
		for n := 1; n <= 8; n++ {
			partitions := make([]int, n)
			for i := range partitions {
				partitions[i] = i
			}
			first := -1
			for i := 0; i < 32; i++ {
				msg := c.record([]string{"shingo.dispatch", "shingo.orders"}[i%2], []byte(fmt.Sprintf("message %d", i)))
				p := balancer.Balance(msg, partitions...)
				if first < 0 {
					first = p
				}
				if p != first {
					t.Fatalf("key %q, %d partitions: record %d went to partition %d, the first to %d", key, n, i, p, first)
				}
			}
		}
	}
}

// TestKafkaWriterSetsRequiredAcks pins that every kafka.Writer literal in the
// package sets RequiredAcks, BatchTimeout to writerBatchTimeout, which is
// under kafka-go's one-second default (it says why), and Balancer to
// kafka.Hash (TestPublish_EveryRecordTakesOnePartition). It reads the source, not
// a built writer, because Connect needs a live broker to reach the
// construction site, and a composite literal is the shape that lost the
// field. shingo-edge/messaging's guard of the same name holds its writers too.
//
// Scar: the writer was a struct literal that never set RequiredAcks, so it
// published at RequireNone: WriteMessages reported success for a message the
// broker rejected, and the outbox drainer marked the row sent.
func TestKafkaWriterSetsRequiredAcks(t *testing.T) {
	t.Parallel()
	if writerBatchTimeout >= time.Second {
		t.Errorf("writerBatchTimeout = %v, want under kafka-go's 1s default: a synchronous Publish waits it out", writerBatchTimeout)
	}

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
			set := map[string]ast.Expr{}
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok {
						set[key.Name] = kv.Value
					}
				}
			}
			if _, ok := set["RequiredAcks"]; !ok {
				t.Errorf("%s:%d: kafka.Writer literal does not set RequiredAcks: "+
					"it will publish at RequireNone and the drainer will treat "+
					"broker rejections as successful sends",
					path, fset.Position(lit.Pos()).Line)
			}
			if b, ok := set["Balancer"]; !ok || types.ExprString(b) != "&kafka.Hash{}" {
				t.Errorf("%s:%d: kafka.Writer literal does not set Balancer to &kafka.Hash{}: "+
					"a writer's records would spread across partitions, out of order",
					path, fset.Position(lit.Pos()).Line)
			}
			bt, hasBT := set["BatchTimeout"]
			switch id, ok := bt.(*ast.Ident); {
			case !hasBT:
				t.Errorf("%s:%d: kafka.Writer literal does not set BatchTimeout: "+
					"kafka-go's 1s default holds every synchronous Publish a second; "+
					"set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line)
			case !ok || id.Name != "writerBatchTimeout":
				t.Errorf("%s:%d: kafka.Writer literal sets BatchTimeout to %s, not the "+
					"bound checked above; set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line, types.ExprString(bt))
			}
			return true
		})
	}

	if found == 0 {
		t.Fatal("no kafka.Writer composite literal found — the writer moved or " +
			"changed shape; re-point this guard rather than deleting it")
	}
}

// TestReaders_TakeTheSharedSettings pins the settings on the readers Core
// builds, read off each built reader's Config: the group reader Subscribe
// makes, and the ephemeral topic's, take kafkareader.MaxWait, and the group
// reader leaves its session timeout to kafka-go (30 s; newGroupReader says why
// it is not the Edge's 10 s).
func TestReaders_TakeTheSharedSettings(t *testing.T) {
	t.Parallel()
	// No broker answers here: the connection Connect would make is stood in
	// for, and the group reader's joins fail in the background until Close.
	c := NewClient(&config.MessagingConfig{Kafka: config.KafkaConfig{Brokers: []string{"127.0.0.1:1"}, GroupID: "shingocore-pin"}})
	c.kafka = &kafkaState{readers: map[string]kafkaReader{}}
	testutil.MustNoErr(t, c.Subscribe("shingo.pin", func(string, []byte) {}), "subscribe")
	c.mu.RLock()
	group := c.kafka.readers["shingo.pin"].(*kafka.Reader).Config()
	c.mu.RUnlock()
	c.Close()
	if group.MaxWait != kafkareader.MaxWait {
		t.Errorf("the group reader's MaxWait = %v, want kafkareader.MaxWait (%v): build it through newGroupReader", group.MaxWait, kafkareader.MaxWait)
	}
	if group.SessionTimeout != 0 {
		t.Errorf("the group reader's SessionTimeout = %v, want 0 (kafka-go's 30 s): at a shorter session a "+
			"loader.retrieve ask Core was killed on before it answered comes back inside its life, and could order twice (newGroupReader)", group.SessionTimeout)
	}

	eph := newEphemeralReader([]string{"127.0.0.1:1"}, "shingo.pin.ephemeral")
	ephCfg := eph.Config()
	_ = eph.Close()
	if ephCfg.MaxWait != kafkareader.MaxWait {
		t.Errorf("the ephemeral reader's MaxWait = %v, want kafkareader.MaxWait (%v): build it through newEphemeralReader", ephCfg.MaxWait, kafkareader.MaxWait)
	}
}

// TestGroupLog_DropsTheRoutineLines: Core's groupLog writes kafka-go's lines
// without the ones that come with nothing wrong, each offset committed and each
// fetch answered empty, in kafka-go's own words (its reader.go); a join it keeps.
// That a quiet reader's lines are these is seen on the Edge's
// (TestQuietTopic_TheReaderIsStillAndKeepsItsConnection).
func TestGroupLog_DropsTheRoutineLines(t *testing.T) {
	t.Parallel()
	var got []string
	c := &Client{DebugLog: func(format string, args ...any) { got = append(got, fmt.Sprintf(format, args...)) }}
	c.groupLog("committed offsets for group %s: \n%s", "core", "\ttopic: shingo.orders")
	c.groupLog("no messages received from kafka within the allocated time for partition %d of %s at offset %d: %v",
		0, "shingo.orders", 6, kafka.RequestTimedOut)
	c.groupLog("joined group %s as member %s in generation %d", "core", "m", 1)
	if want := []string{"group: joined group core as member m in generation 1"}; !slices.Equal(got, want) {
		t.Errorf("groupLog wrote %q, want %q", got, want)
	}
}

// TestKafkaReaders_AreBuiltOnlyInReaderGo pins that the module builds a
// kafka-go reader only in messaging/reader.go: it reads every Go file of the
// module, tests too, and fails on a reference to kafka-go's NewReader or
// ReaderConfig anywhere else, under whatever name the file imports kafka-go.
// A reader built elsewhere would miss kafkareader.MaxWait and the session
// timeout (TestReaders_TakeTheSharedSettings reads them off the built ones).
func TestKafkaReaders_AreBuiltOnlyInReaderGo(t *testing.T) {
	t.Parallel()
	const root, home = "..", "messaging/reader.go"
	outside, inHome := kafkaReaderRefs(t, root, home)
	if inHome == 0 {
		t.Fatalf("the walk found no kafka-go NewReader in %s: the constructor moved or was renamed; "+
			"re-point this guard to it rather than deleting it", home)
	}
	for _, at := range outside {
		t.Errorf("%s builds a kafka-go reader outside %s: build it with newGroupReader or "+
			"newEphemeralReader there (or a constructor beside them that calls newReader), so it "+
			"takes kafkareader.MaxWait and the session timeout", at, home)
	}
}

// kafkaReaderRefs walks every .go file under root and returns each reference
// to kafka-go's NewReader or ReaderConfig outside home (a path relative to
// root) as "file:line (name)", and how many NewReader references home holds.
func kafkaReaderRefs(t *testing.T, root, home string) (outside []string, inHome int) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (n == "testdata" || n == "vendor" || n == "node_modules" || strings.HasPrefix(n, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		name := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) != "github.com/segmentio/kafka-go" {
				continue
			}
			name = "kafka"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
		if name == "" || name == "_" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var sym string
			var pos token.Pos
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && x.Name == name {
					sym, pos = n.Sel.Name, n.Pos()
				}
			case *ast.Ident:
				if name == "." {
					sym, pos = n.Name, n.Pos()
				}
			}
			if sym != "NewReader" && sym != "ReaderConfig" {
				return true
			}
			if rel == home {
				if sym == "NewReader" {
					inHome++
				}
				return true
			}
			outside = append(outside, fmt.Sprintf("%s:%d (%s)", rel, fset.Position(pos).Line, sym))
			return true
		})
		return nil
	})
	testutil.MustNoErr(t, err, "read the module's source")
	return outside, inHome
}
