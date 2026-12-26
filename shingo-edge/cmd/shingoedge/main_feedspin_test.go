package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/messaging"
)

// Source-shape tests of the inbound subject closures the versioned feeds
// change: which steps each one calls, in order, as main.go writes them. The
// door walk (door_walk_test.go) asserts that a closure's writes reach the
// boards, not which calls it makes, so the call lists are held here as
// written. What the heartbeat carries is messaging/heartbeat_feedspin_test.go's.
// Two are run, not parsed: what the registered reply asks of the heartbeater
// (TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds), and the
// gate ahead of both (TestInboundGate_OnlyAnAnswerToThisProcessMovesAnything).

// subjectClosures parses main.go and returns, for each subject registered with
// router.RegisterSubject, the closure's body.
func subjectClosures(t *testing.T) map[string]*ast.BlockStmt {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	testutil.MustNoErr(t, err, "parse main.go")
	out := map[string]*ast.BlockStmt{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || types.ExprString(call.Fun) != "router.RegisterSubject" || len(call.Args) != 3 {
			return true
		}
		subj, ok := call.Args[1].(*ast.SelectorExpr)
		lit, ok2 := call.Args[2].(*ast.FuncLit)
		if ok && ok2 {
			out[subj.Sel.Name] = lit.Body
		}
		return true
	})
	return out
}

// mainFunc parses main.go and returns the body of its top-level function name.
func mainFunc(t *testing.T, name string) *ast.BlockStmt {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	testutil.MustNoErr(t, err, "parse main.go")
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
			return fn.Body
		}
	}
	t.Fatalf("main.go has no function %s: this pin lost its input; name the function that replaced it", name)
	return nil
}

// TestBootWiring_TheHooksAWebHandlerCallsAreSetBeforeTheBurst: in
// setupKafkaSubscribers, the three hooks a web handler calls through (the
// Messaging save's reconnect, the two Sync buttons) are set before hb.Start,
// which sends the boot burst on the caller, five messages at three tries each.
//
// Scar: set after it, the Sync buttons answered ok and asked nothing for the
// whole burst, 70 s and more with the broker down.
func TestBootWiring_TheHooksAWebHandlerCallsAreSetBeforeTheBurst(t *testing.T) {
	t.Parallel()
	steps := topLevelCalls(mainFunc(t, "setupKafkaSubscribers"))
	at := map[string]int{}
	for i, s := range steps {
		if _, seen := at[s]; !seen {
			at[s] = i
		}
	}
	start, ok := at["hb.Start"]
	if !ok {
		t.Fatalf("setupKafkaSubscribers no longer calls hb.Start: steps %v", steps)
	}
	for _, hook := range []string{"eng.SetKafkaReconnectFunc", "eng.SetNodeSyncFunc", "eng.SetCatalogSyncFunc"} {
		i, ok := at[hook]
		switch {
		case !ok:
			t.Errorf("setupKafkaSubscribers no longer calls %s: steps %v", hook, steps)
		case i > start:
			t.Errorf("%s is step %d of setupKafkaSubscribers, after hb.Start (step %d): move it above hb.Start, "+
				"or its web handler finds it unset for the whole boot burst", hook, i, start)
		}
	}
}

// TestBootWiring_ABootThatMetNoBrokerOwesItsReconcile: the boot's
// order reconcile runs once, after the burst, and the first ack after a boot
// is not a gap (engine TestOnCoreAck_GapReconciles), so a reconcile the broker
// refused was not run again. setupKafkaSubscribers hands it to the heartbeater
// before hb.Start, to run after the burst the loop sends once the broker
// answers (hb.AfterOwedBurst = eng.StartupReconcile), and a boot reconcile
// that fails marks the boot owed (hb.OweBoot in its error branch). The
// heartbeater's half is run in messaging
// TestHeartbeater_ABootBurstThatMetNoBrokerGoesOutWhenItAnswers; this half is
// main's, which no test runs.
func TestBootWiring_ABootThatMetNoBrokerOwesItsReconcile(t *testing.T) {
	t.Parallel()
	body := mainFunc(t, "setupKafkaSubscribers")
	handed, start, owed := -1, -1, false
	for i, st := range body.List {
		switch st := st.(type) {
		case *ast.AssignStmt:
			if len(st.Lhs) == 1 && len(st.Rhs) == 1 && types.ExprString(st.Lhs[0]) == "hb.AfterOwedBurst" &&
				types.ExprString(st.Rhs[0]) == "eng.StartupReconcile" {
				handed = i
			}
		case *ast.ExprStmt:
			if call, ok := st.X.(*ast.CallExpr); ok && types.ExprString(call.Fun) == "hb.Start" {
				start = i
			}
		case *ast.IfStmt:
			if as, ok := st.Init.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
				if call, ok := as.Rhs[0].(*ast.CallExpr); ok && types.ExprString(call.Fun) == "eng.StartupReconcile" {
					owed = allCalls(st.Body)["hb.OweBoot"]
				}
			}
		}
	}
	if start < 0 {
		t.Fatal("setupKafkaSubscribers no longer calls hb.Start: this pin lost its input")
	}
	if handed < 0 || handed > start {
		t.Errorf("hb.AfterOwedBurst = eng.StartupReconcile is statement %d, hb.Start %d: hand the heartbeater the "+
			"boot reconcile before Start, or a boot the broker refused never reconciles", handed, start)
	}
	if !owed {
		t.Error("the boot reconcile's error branch does not call hb.OweBoot: a reconcile the broker refused is not run again")
	}
}

// TestBootWiring_EveryHeartbeatFieldHasItsSource: setupKafkaSubscribers sets
// each source the heartbeater reads (messaging.Heartbeater's ...Fn fields)
// before hb.Start. One left unset leaves its field off the wire with no word
// said, and Core reads an older Edge. It reads main's source: main itself cannot
// be run here.
func TestBootWiring_EveryHeartbeatFieldHasItsSource(t *testing.T) {
	t.Parallel()
	set := map[string]bool{}
	for _, st := range mainFunc(t, "setupKafkaSubscribers").List {
		if as, ok := st.(*ast.AssignStmt); ok {
			for _, l := range as.Lhs {
				set[types.ExprString(l)] = true
			}
		}
		if x, ok := st.(*ast.ExprStmt); ok {
			if call, ok := x.X.(*ast.CallExpr); ok && types.ExprString(call.Fun) == "hb.Start" {
				break
			}
		}
	}
	hb, sources := reflect.TypeFor[messaging.Heartbeater](), 0
	for i := range hb.NumField() {
		f := hb.Field(i)
		if !f.IsExported() || !strings.HasSuffix(f.Name, "Fn") {
			continue
		}
		sources++
		if !set["hb."+f.Name] {
			t.Errorf("setupKafkaSubscribers does not set hb.%s before hb.Start: hand it the engine's", f.Name)
		}
	}
	if sources == 0 {
		t.Fatal("messaging.Heartbeater has no ...Fn field: this pin lost its input")
	}
}

// TestBootWiring_TheWarningPrintsOnlyWhenConnectFails: main's boot WARNING
// that the Edge runs deaf sits in the kafka-connect-retry goroutine's
// `if err := msgClient.Connect(); err != nil` branch and nowhere else, and the
// line before the wiring says the writer was built. It reads main's source:
// main itself cannot be run here.
//
// Scar: the warning once hung on IsConnected() before any Connect, which held
// on every boot (Connect contacts no broker), so it printed on every healthy
// boot, and "kafka connect succeeded" printed with the broker down.
func TestBootWiring_TheWarningPrintsOnlyWhenConnectFails(t *testing.T) {
	t.Parallel()
	body := mainFunc(t, "main")
	var connectFailed *ast.BlockStmt
	ast.Inspect(body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Init == nil || types.ExprString(ifs.Cond) != "err != nil" {
			return true
		}
		if as, ok := ifs.Init.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
			if call, ok := as.Rhs[0].(*ast.CallExpr); ok && types.ExprString(call.Fun) == "msgClient.Connect" {
				connectFailed = ifs.Body
			}
		}
		return true
	})
	if connectFailed == nil {
		t.Fatal("main has no `if err := msgClient.Connect(); err != nil` branch: this pin lost its input")
	}
	// mentions counts the string literals under n that contain s.
	mentions := func(n ast.Node, s string) int {
		count := 0
		ast.Inspect(n, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(v, s) {
					count++
				}
			}
			return true
		})
		return count
	}
	const warning = "WARNING messaging not connected at boot"
	if all, there := mentions(body, warning), mentions(connectFailed, warning); all != 1 || there != 1 {
		t.Errorf("main logs %q %d times, %d of them in the Connect-failed branch: want once, there", warning, all, there)
	}
	if n := mentions(body, "kafka connect succeeded"); n != 0 {
		t.Errorf("main still logs \"kafka connect succeeded\" (%d): Connect builds a writer and contacts no broker; "+
			"say \"kafka writer built\"", n)
	}
	if n := mentions(body, "kafka writer built"); n != 1 {
		t.Errorf("main logs \"kafka writer built\" %d times, want once, before the wiring", n)
	}
}

// TestShutdown_TheStopEndsWhatSendsToCore: what sends to Core on its own
// goroutine is ended as the stop begins, not left to run into it. main makes
// one stopping context and cancels it (beginStop) after awaitShutdown and
// before the engine's stop; the heartbeater stops on it (context.AfterFunc in
// setupKafkaSubscribers, before hb.Start and its boot burst), the data
// sender's retry waits end on it (its stop channel, not nil), and the connect
// retry waits on it, not in a time.Sleep. It reads main's source: main itself
// cannot be run here.
func TestShutdown_TheStopEndsWhatSendsToCore(t *testing.T) {
	t.Parallel()
	body := mainFunc(t, "main")
	var senderStop ast.Expr
	sleeps := 0
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			switch types.ExprString(call.Fun) {
			case "messaging.NewDataSender":
				if len(call.Args) == 3 {
					senderStop = call.Args[2]
				}
			case "time.Sleep":
				sleeps++
			}
		}
		return true
	})
	if senderStop == nil {
		t.Fatal("main no longer calls messaging.NewDataSender with three arguments: this pin lost its input")
	}
	if got := types.ExprString(senderStop); got != "stopping.Done()" {
		t.Errorf("main builds the data sender with stop %s, want stopping.Done(): its retry waits cannot be cut", got)
	}
	if sleeps != 0 {
		t.Errorf("main calls time.Sleep %d times: the stop cannot cut a sleep; wait on stopping.Done() beside a timer", sleeps)
	}
	steps := topLevelCalls(body)
	at := func(name string) int {
		for i, s := range steps {
			if s == name {
				return i
			}
		}
		return -1
	}
	begin, engineStop := at("beginStop"), at("eng.Stop")
	if begin < 0 || engineStop < 0 || begin > engineStop {
		t.Errorf("main's steps put beginStop at %d and eng.Stop at %d: cancel stopping after awaitShutdown and "+
			"before the engine's stop, or the heartbeater sends into the stop", begin, engineStop)
	}
	setup := topLevelCalls(mainFunc(t, "setupKafkaSubscribers"))
	after, start := slices.Index(setup, "context.AfterFunc"), slices.Index(setup, "hb.Start")
	if after < 0 || start < 0 || after > start {
		t.Errorf("setupKafkaSubscribers' steps put context.AfterFunc(stopping, hb.Stop) at %d and hb.Start at %d: "+
			"set it before Start, whose boot burst retries each send on the caller", after, start)
	}
}

// topLevelCalls is the callee of every expression statement directly in the
// block, in order — the closure's own steps, not its arguments' calls.
func topLevelCalls(body *ast.BlockStmt) []string {
	var out []string
	for _, st := range body.List {
		if es, ok := st.(*ast.ExprStmt); ok {
			if call, ok := es.X.(*ast.CallExpr); ok {
				out = append(out, types.ExprString(call.Fun))
			}
		}
	}
	return out
}

// allCalls is the callee of every call anywhere in the node, nested closures
// included.
func allCalls(n ast.Node) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(n, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			out[types.ExprString(call.Fun)] = true
		}
		return true
	})
	return out
}

func TestFeedsPin_SubjectClosureSteps(t *testing.T) {
	t.Parallel()
	closures := subjectClosures(t)
	cases := []struct {
		subject string
		want    []string
		after   string
		label   string
	}{
		{
			// The ack does only a log line and the zone adoption: no feed
			// confirm, no claims compare, no reconcile.
			subject: "SubjectEdgeHeartbeatAck",
			want:    []string{"log.Printf", "adoptPlantTimezone", "eng.OnCoreAck"}, // F1
			after:   "[log.Printf adoptPlantTimezone eng.OnCoreAck] (feeds confirm, F5 claims compare, X2 gap rule inside OnCoreAck)",
			label:   "F1, F5, X2",
		},
		{
			subject: "SubjectNodeListResponse",
			// F4: the five calls moved into eng.ApplyNodeList, which skips the
			// first three on a matching digest (pinned behaviourally in
			// engine/node_list_apply_feedspin_test.go).
			want: []string{"log.Printf", "eng.ApplyNodeList"},
			after: "SetCoreNodes/SetCoreLoaders/SetPayloadBinTypes skipped when resp.Digest equals the held digest; " +
				"SetSceneGraph and SetSceneGeometry on every reply; digest stored only after SetCoreLoaders returns nil",
			label: "F4",
		},
		{
			subject: "SubjectCatalogPayloadsResponse",
			want:    []string{"log.Printf", "eng.ApplyCatalog"}, // F4: HandlePayloadCatalog, then the digest on nil
			after:   "HandlePayloadCatalog returns an error; the catalog digest is stored only on nil",
			label:   "F1, F4",
		},
	}
	for _, tc := range cases {
		body, ok := closures[tc.subject]
		if !ok {
			t.Errorf("%s: no RegisterSubject closure found in main.go", tc.subject)
			continue
		}
		if got := topLevelCalls(body); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s steps = %v, want %v (after %s: %s)", tc.subject, got, tc.want, tc.label, tc.after)
		}
	}
}

// TestFeedsPin_AckDoesNotReconcile: nothing reachable from the ack closure
// calls StartupReconcile today. after (X2): an ack more than 4 minutes after
// the previous one reconciles, through eng.OnCoreAck.
func TestFeedsPin_AckDoesNotReconcile(t *testing.T) {
	t.Parallel()
	body := subjectClosures(t)["SubjectEdgeHeartbeatAck"]
	if body == nil {
		t.Fatal("no SubjectEdgeHeartbeatAck closure in main.go")
	}
	calls := allCalls(body)
	cases := []struct {
		callee      string
		want, after bool
		label       string
	}{
		{"eng.StartupReconcile", false, false, "same (X2 reconciles inside eng.OnCoreAck, not in the closure)"},
		{"eng.OnCoreAck", true, true, "F1"}, // F1: was false
	}
	for _, tc := range cases {
		if got := calls[tc.callee]; got != tc.want {
			t.Errorf("ack closure calls %s = %v, want %v (after %s: %v)", tc.callee, got, tc.want, tc.label, tc.after)
		}
	}
}

// TestFeedsPin_PublishOnRegister: the registered ack republishes the full
// claim set through the publisher loaded from plantClaimsPub. after: same (F5
// keeps publish-on-register).
func TestFeedsPin_PublishOnRegister(t *testing.T) {
	t.Parallel()
	body := subjectClosures(t)["SubjectEdgeRegistered"]
	if body == nil {
		t.Fatal("no SubjectEdgeRegistered closure in main.go")
	}
	calls := allCalls(body)
	for _, callee := range []string{"plantClaimsPub.Load", "pub.PublishAll"} {
		if !calls[callee] { // after: same
			t.Errorf("registered closure no longer calls %s — publish-on-register is kept by F5", callee)
		}
	}
}

// askCounter is the inbound handlers' heartbeater, counting what they ask of it.
type askCounter struct{ registers, nodeAsks, catalogAsks int }

func (a *askCounter) SendRegister()       { a.registers++ }
func (a *askCounter) RequestNodeSync()    { a.nodeAsks++ }
func (a *askCounter) RequestCatalogSync() { a.catalogAsks++ }

// TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds runs the
// registered closure through buildInboundRouter, before any ack and after one
// from either kind of Core, each Core's answer naming a heartbeat or register
// this process sent (Engine.SentToCore), at boot and on an engine whose uptime
// reads past 30 s. It asks for the node list and the catalog only once this
// process has taken an ack from a Core that does not answer feeds: before its
// first ack the reply answers a burst's register, which asked for both, so one
// boot's asks are the burst's whatever the clock
// (TestScenario_OneEdgeBootAgainstAFeedsCore_NodeListAndCatalogCounts).
func TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds(t *testing.T) {
	t.Parallel()
	const (
		noAck    = ""
		feedsAck = "a Core that answers feeds"
		olderAck = "an older Core"
	)
	cases := []struct {
		name                  string
		start                 bool
		ack                   string
		wantNode, wantCatalog int
	}{
		{"at boot, before the first ack", true, noAck, 0, 0},
		{"at boot, after a feeds ack", true, feedsAck, 0, 0},
		{"at boot, after an older Core's ack", true, olderAck, 1, 1},
		{"a re-register past 30 s, a feeds Core", false, feedsAck, 0, 0},
		{"a re-register past 30 s, an older Core", false, olderAck, 1, 1},
		{"a boot's reply read past 30 s, no ack yet", false, noAck, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Defaults()
			cfg.StationUID = "edge.asks"
			eng := engine.New(engine.Config{AppConfig: cfg, DB: testdb.Open(t), LogFunc: func(string, ...any) {}})
			if tc.start {
				eng.Start()
				t.Cleanup(eng.Stop)
			}
			if up := eng.Uptime(); tc.start != (up <= 30) {
				t.Fatalf("engine uptime %d s: the case needs it %s 30 s", up, map[bool]string{true: "at or under", false: "over"}[tc.start])
			}
			hb := &askCounter{}
			in := buildInboundRouter(eng, messaging.NewEdgeHandler(eng.OrderManager()), hb, func(string, ...any) {})
			answer := coreAnswerer(t, eng, in, cfg.StationUID)
			switch tc.ack {
			case feedsAck:
				answer(protocol.SubjectEdgeHeartbeat, protocol.SubjectEdgeHeartbeatAck, protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
			case olderAck:
				answer(protocol.SubjectEdgeHeartbeat, protocol.SubjectEdgeHeartbeatAck, protocol.EdgeHeartbeatAck{})
			}
			if local, _ := eng.LastCoreAck(); local.IsZero() != (tc.ack == noAck) {
				t.Fatalf("ack %q: the Edge's last ack is %v; the ack did not reach OnCoreAck as the case needs", tc.ack, local)
			}
			if eng.CoreSpeaksFeeds() != (tc.ack == feedsAck) {
				t.Fatalf("ack %q: the Edge reads Core as answering feeds = %v", tc.ack, eng.CoreSpeaksFeeds())
			}
			answer(protocol.SubjectEdgeRegister, protocol.SubjectEdgeRegistered, protocol.EdgeRegistered{Message: "registered"})
			if n := eng.IgnoredCoreAnswers(); n != 0 {
				t.Fatalf("%d of Core's answers were ignored; the case needs every one taken", n)
			}
			if hb.nodeAsks != tc.wantNode || hb.catalogAsks != tc.wantCatalog || hb.registers != 0 {
				t.Errorf("the registered reply asked %d node lists, %d catalogs and %d registers; want %d, %d and 0",
					hb.nodeAsks, hb.catalogAsks, hb.registers, tc.wantNode, tc.wantCatalog)
			}
		})
	}
}

// coreAnswerer is Core answering this process: a func that records an ask of
// the asked subject as sent (Engine.SentToCore) and dispatches Core's reply to
// it through in, its CorID the ask's id, as Core's replyData builds one.
func coreAnswerer(t *testing.T, eng *engine.Engine, in interface {
	Dispatch(*protocol.Envelope, string)
}, station string) func(asked, subject string, body any) {
	t.Helper()
	n := 0
	return func(asked, subject string, body any) {
		t.Helper()
		n++
		id := fmt.Sprintf("%s-%d", asked, n)
		eng.SentToCore(asked, id)
		dispatchReply(t, in, station, subject, id, body)
	}
}

// dispatchReply dispatches one reply from Core through in, CorID corID.
func dispatchReply(t *testing.T, in interface {
	Dispatch(*protocol.Envelope, string)
}, station, subject, corID string, body any) {
	t.Helper()
	env, err := protocol.NewDataReply(subject, protocol.Address{Role: protocol.RoleCore},
		protocol.Address{Role: protocol.RoleEdge, Station: station}, corID, body)
	testutil.MustNoErr(t, err, "envelope "+subject)
	in.Dispatch(env, env.Type)
}

// TestInboundGate_OnlyAnAnswerToThisProcessMovesAnything runs Core's two
// answers through buildInboundRouter as main.go builds it. One the last
// process's heartbeat or register drew, and one naming no ask, move nothing
// the ack or the reply carries (the plant zone, the ack time, whether Core
// answers feeds, the ask kinds, the station's name) and are counted; the same
// answers to this process's own heartbeat and register are taken whole.
func TestInboundGate_OnlyAnAnswerToThisProcessMovesAnything(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	cfg.StationUID = "edge.gate"
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	testutil.MustNoErr(t, cfg.Save(path), "seed config")
	eng := engine.New(engine.Config{AppConfig: cfg, ConfigPath: path, DB: testdb.Open(t), LogFunc: func(string, ...any) {}})
	eng.Start()
	t.Cleanup(eng.Stop)
	in := buildInboundRouter(eng, messaging.NewEdgeHandler(eng.OrderManager()), &askCounter{}, func(string, ...any) {})
	name := "GATE STATION"
	ack := protocol.EdgeHeartbeatAck{ServerTS: time.Now().UTC(), Timezone: "America/Chicago", DisplayName: &name,
		Feeds: map[string]string{}, Asks: protocol.AskKinds()}
	moved := func() []string {
		var out []string
		if local, _ := eng.LastCoreAck(); !local.IsZero() {
			out = append(out, "the last ack")
		}
		if eng.CoreSpeaksFeeds() {
			out = append(out, "Core answers feeds")
		}
		cfg.RLock()
		if cfg.Timezone != "" {
			out = append(out, "the plant zone")
		}
		cfg.RUnlock()
		if eng.StationName() != "" {
			out = append(out, "the station's name")
		}
		for _, k := range protocol.AskKinds() {
			if eng.CoreAnswers(k) {
				out = append(out, "the ask kinds")
				break
			}
		}
		return out
	}

	eng.SentToCore(protocol.SubjectEdgeHeartbeat, "hb-this-process")
	eng.SentToCore(protocol.SubjectEdgeRegister, "reg-this-process")
	for _, leftover := range []struct{ subject, corID string }{
		{protocol.SubjectEdgeHeartbeatAck, "hb-last-process"},
		{protocol.SubjectEdgeHeartbeatAck, ""},
		{protocol.SubjectEdgeRegistered, "reg-last-process"},
		{protocol.SubjectEdgeRegistered, ""},
	} {
		body := any(ack)
		if leftover.subject == protocol.SubjectEdgeRegistered {
			body = protocol.EdgeRegistered{Message: "registered"}
		}
		dispatchReply(t, in, cfg.StationUID, leftover.subject, leftover.corID, body)
		if got := moved(); len(got) != 0 {
			t.Errorf("%s with CorID %q, no ask of this process's: moved %v", leftover.subject, leftover.corID, got)
		}
	}
	if n := eng.IgnoredCoreAnswers(); n != 4 {
		t.Errorf("%d answers counted ignored, want the 4", n)
	}

	dispatchReply(t, in, cfg.StationUID, protocol.SubjectEdgeRegistered, "reg-this-process", protocol.EdgeRegistered{Message: "registered"})
	dispatchReply(t, in, cfg.StationUID, protocol.SubjectEdgeHeartbeatAck, "hb-this-process", ack)
	want := []string{"the last ack", "Core answers feeds", "the plant zone", "the station's name", "the ask kinds"}
	if got := moved(); !reflect.DeepEqual(got, want) {
		t.Errorf("this process's own ack moved %v, want %v", got, want)
	}
	if n := eng.IgnoredCoreAnswers(); n != 4 {
		t.Errorf("after this process's own answers, %d counted ignored, want still 4", n)
	}
}
