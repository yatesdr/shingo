//go:build docker

package www

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/acts"
	"shingocore/asks"
	"shingocore/internal/testdb"
	"shingocore/messaging"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// door_faults_test.go: what a door answers when Core cannot read or write.

// doorPress is one ask Core takes: ask shapes the world and returns the request,
// and does says in a line what Core did of it.
type doorPress struct {
	name, kind string
	// first is what the door says where its first statement fails, for a kind
	// shared/testdata/door-faults.json has no sentence for.
	first string
	act   bool // it comes as an act of the station's log
	ask   func(t *testing.T, w *pressWindow) any
}

// faultWindow is a pressWindow whose statements a test can have fail.
func faultWindow(t *testing.T) (*pressWindow, *store.QueryCounter) {
	t.Helper()
	_, cfg := testdb.OpenWithConfig(t)
	db, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open the counting store")
	db.SetMaxOpenConns(6)
	t.Cleanup(func() { db.Close() })
	w := pressWindowOver(t, db)
	// The feeds' own reads, as the composition root wires them.
	feeds := messaging.NewCoreDataService(db, nil, service.EpochAnnounce{})
	w.h.engine.NodeService().SetBinsRowsFunc(feeds.NodeBinsRows)
	w.h.engine.PayloadService().SetCatalogRowFunc(feeds.CatalogRow)
	return w, counter
}

// failing answers what door returns while each statement of its own goroutine
// that fails picks, by its number and its text, fails, each time it is asked
// (database/sql asks again for one in no transaction), and the first that did,
// with Core's functions that asked for it.
func failing(counter *store.QueryCounter, fails func(n int, sql string) bool, door func() asks.Result) (res asks.Result, first string) {
	n, failed := 0, map[string]bool{}
	counter.FailWhen(func(sql string) bool {
		if strings.EqualFold(sql, "rollback") {
			return false
		}
		if failed[sql] {
			return true
		}
		n++
		if !fails(n, sql) {
			return false
		}
		failed[sql] = true
		if first == "" {
			first = strings.Join(strings.Fields(sql), " ")
			first = first[:min(len(first), 150)] + "\n   asked for by" + asker()
		}
		return true
	})
	defer counter.FailWhen(nil)
	return door(), first
}

// asker is Core's functions on this stack down to the door, the store's own
// left out.
func asker() (who string) {
	pcs := make([]uintptr, 128)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for f, more := frames.Next(); more; f, more = frames.Next() {
		if strings.Contains(f.Function, "shingocore/") && !strings.Contains(f.Function, "shingocore/store") && !strings.HasSuffix(f.File, "_test.go") {
			who += fmt.Sprintf(" < %s:%d", f.Function[strings.LastIndex(f.Function, "/")+1:], f.Line)
		}
	}
	return who
}

// did is what the rows say of a press: the bins, with the rows that say a person
// counted one, and past the bar what else a press leaves (binsOf).
func did(t *testing.T, db *store.DB) string {
	t.Helper()
	var s string
	testutil.MustNoErr(t, db.QueryRow(`SELECT
		(SELECT COALESCE(string_agg(b.label || ':' || b.payload_code || ':' || b.uop_remaining || ':' || b.delta_epoch || ':' || (b.held_since IS NOT NULL) || ':' || (b.hold_at IS NOT NULL)
			|| ':' || COALESCE(b.node_id, 0) || ':' || b.locked, ' ' ORDER BY b.id), '') FROM bins b)
		|| ' counted=' || (SELECT count(*) FROM audit_log WHERE action = 'counted') || ' | orders=' || (SELECT count(*) FROM orders) || ' ' || (SELECT COALESCE(string_agg(status, ','  ORDER BY id), '') FROM orders)
		|| ' ledger=' || (SELECT count(*) FROM bin_uop_ledger) || ' audit=' || (SELECT count(*) FROM audit_log)
		|| ' payloads=' || (SELECT count(*) FROM payloads)`).Scan(&s), "the rows")
	return s
}

// binsOf is did up to the bar: what the press's own transaction writes.
func binsOf(rows string) string { return rows[:strings.Index(rows, " | ")] }

func doorPresses() []doorPress {
	ten := int64(10)
	return []doorPress{
		{name: "LOAD at a window that holds", kind: protocol.AskBinLoad, ask: func(t *testing.T, w *pressWindow) any {
			return protocol.BinLoadRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, PayloadCode: w.sd.Payload.Code, UOPCount: &ten, CoreSends: true}
		}},
		{name: "LOAD at a window that sends", kind: protocol.AskBinLoad, ask: func(t *testing.T, w *pressWindow) any {
			at := w.sendingWindow(t, loaders.RoleProduce)
			b := testdb.CreateBinAtNode(t, w.db, "", at, "DF-1")
			return protocol.BinLoadRequest{NodeName: "DF-W", BinID: b.ID, PayloadCode: w.sd.Payload.Code, UOPCount: &ten, CoreSends: true}
		}},
		{name: "REPLACE at a home", kind: protocol.AskBinLoad, ask: func(t *testing.T, w *pressWindow) any {
			full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			four := int64(4)
			return protocol.BinLoadRequest{NodeName: "CHW-H", BinID: full.ID, Epoch: full.DeltaEpoch, Expect: protocol.LoadExpectReplace, PayloadCode: "CHW-PART",
				UOPCount: &four, CoreSends: true}
		}},
		{name: "LOAD where partials are kept", kind: protocol.AskBinLoad, ask: func(t *testing.T, w *pressWindow) any {
			clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			_, err := w.db.ReplacePlantClaimsFromStation("PROC", "line-1", []plantclaims.StyleRow{{ProcessID: "PROC", StyleID: "PROC-RUN", IsActive: true}},
				[]plantclaims.ClaimRow{{ProcessID: "PROC", StyleID: "PROC-RUN", CoreNodeName: w.sd.LineNode.Name, Role: protocol.ClaimRoleProduce,
					SwapMode: protocol.SwapModeSequential, PayloadCode: "CHW-PART", UOPCapacity: 10, PartialDestination: "CHW-X"}}, nil, 0)
			testutil.MustNoErr(t, err, "the claim that keeps partials at CHW-X")
			b := testdb.CreateBinAtNode(t, w.db, "", w.node(t, "CHW-X").ID, "DF-1")
			four := int64(4)
			return protocol.BinLoadRequest{NodeName: "CHW-X", BinID: b.ID, PayloadCode: "CHW-PART", UOPCount: &four, CoreSends: true}
		}},
		{name: "COUNT", kind: protocol.AskBinCount, ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			return protocol.BinCountRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, Epoch: w.read(t).DeltaEpoch, ActualUOP: 25, Actor: "window-counter"}
		}},
		{name: "COUNT with its row", kind: protocol.AskBinCount, ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			b := w.read(t)
			return protocol.BinCountRequest{NodeName: w.sd.StorageNode.Name, BinID: b.ID, Epoch: b.DeltaEpoch, ActualUOP: 25, Actor: "window-counter",
				LogEra: 1, LogID: 1}
		}},
		{name: "COUNT as an act", kind: protocol.AskBinCount, act: true, ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			return protocol.BinCountRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, Epoch: w.read(t).DeltaEpoch, ActualUOP: 25, Actor: "window-counter"}
		}},
		{name: "LOAD as an act", kind: protocol.AskBinLoad, act: true, ask: func(t *testing.T, w *pressWindow) any {
			return protocol.BinLoadRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, PayloadCode: w.sd.Payload.Code, UOPCount: &ten, CoreSends: true}
		}},
		{name: "CLEAR", kind: protocol.AskBinClear, ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			b := w.read(t)
			return protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, Epoch: b.DeltaEpoch, BinTypeCode: "DEFAULT", CoreSends: true}
		}},
		{name: "UNLOAD at a window that sends", kind: protocol.AskBinClear, ask: func(t *testing.T, w *pressWindow) any {
			at := w.sendingWindow(t, loaders.RoleConsume)
			b := testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, at, "DF-1")
			return protocol.BinClearRequest{NodeName: "DF-W", BinID: b.ID, Epoch: b.DeltaEpoch, Unload: true, CoreSends: true}
		}},
		{name: "PUSH", kind: protocol.AskBinPush, ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			b := w.read(t)
			return protocol.BinPushRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, Epoch: b.DeltaEpoch}
		}},
		{name: "PUSH that names no window", kind: protocol.AskBinPush, first: "Core could not push the bin. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			w.load(t, 30)
			return protocol.BinPushRequest{BinID: w.bin}
		}},
		{name: "HOLD", kind: protocol.AskQualityHold, first: "Core could not hold the bin. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			return protocol.QualityHoldRequest{BinID: w.bin, By: "line-1", Hold: true}
		}},
		{name: "UNHOLD", kind: protocol.AskQualityHold, ask: func(t *testing.T, w *pressWindow) any {
			testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, true, "line-1"), "held")
			return named(func(w *pressWindow) map[string]any {
				return map[string]any{"bin_id": w.bin, "hold": false, "by": "containment-screen"}
			})(t, w)
		}},
		{name: "a home's clear", kind: protocol.AskClearHome, ask: func(t *testing.T, w *pressWindow) any {
			full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			return protocol.ClearHomeRequest{HomeNode: "CHW-H", BinID: full.ID, Epoch: full.DeltaEpoch}
		}},
		{name: "a home's clear with no spot open", kind: protocol.AskClearHome, ask: func(t *testing.T, w *pressWindow) any {
			full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			testdb.CreateBinAtNode(t, w.db, "CHW-PART", w.node(t, "CHW-X").ID, "DF-FULL")
			return protocol.ClearHomeRequest{HomeNode: "CHW-H", BinID: full.ID, Epoch: full.DeltaEpoch}
		}},
		{name: "the preflight", kind: protocol.AskPreflight, first: "Core could not check what stock there is. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			return protocol.PreflightRequest{Payloads: []string{w.sd.Payload.Code}}
		}},
		{name: "a release's points", kind: protocol.AskReleasePoints, first: "Core could not read what the robots do next. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			w.twoRobots(t)
			return protocol.ReleasePointsRequest{OrderUUIDs: []string{"DF-IN", "DF-OUT"}}
		}},
		{name: "the held partials", kind: protocol.AskHeldPartials, first: "Core could not read the partials kept of CHW-PART. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			return protocol.HeldPartialsRequest{PayloadCode: "CHW-PART"}
		}},
		{name: "a reseat", kind: protocol.AskReseat, first: "Core could not read what stands at {node}. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			claimSeatFor(t, w.db, "line-1", w.sd.LineNode.Name)
			testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-SEAT")
			return protocol.ReseatRequest{Node: w.sd.LineNode.Name}
		}},
		{name: "a seat's repair", kind: protocol.AskSeatRepair, first: "Core could not read what stands at {node}. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			claimSeatFor(t, w.db, "line-1", w.sd.LineNode.Name)
			testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-SEAT")
			return protocol.SeatRepairRequest{Node: w.sd.LineNode.Name}
		}},
		{name: "a person's request", kind: protocol.AskLoaderRetrieve, ask: func(t *testing.T, w *pressWindow) any {
			return protocol.LoaderRetrieveRequest{LoaderKey: w.requestLoader(t, loaders.RoleProduce), Direction: protocol.LoaderRetrieveEmpty,
				Origin: protocol.LoaderAskOperator, PayloadCode: w.sd.Payload.Code, MemberNode: "LR-W1", Count: 1, OriginID: uuid.NewString(),
				OriginClass: protocol.OriginClassNoDemand, Seen: &protocol.LoaderSeen{Bins: map[string]int64{"LR-W1": 0, "LR-W2": 0}}}
		}},
		{name: "a part made on the floor", kind: protocol.AskPartCreate, first: "Core could not make part SYN-DF-NEW. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			return protocol.PartCreateRequest{ProcessID: 17, PartNumber: "SYN-DF-NEW", StandardPack: 5, BinTypeCode: "DEFAULT"}
		}},
		{name: "a changeover's look", kind: protocol.AskChangeoverLook, ask: func(t *testing.T, w *pressWindow) any {
			w.twoRobots(t)
			return protocol.ChangeoverAsk{Process: "SYN-LINE", Changeover: 3, Nodes: []string{w.sd.LineNode.Name}}
		}},
		{name: "a changeover's act", kind: protocol.AskChangeoverAct, ask: func(t *testing.T, w *pressWindow) any {
			w.twoRobots(t)
			return protocol.ChangeoverAsk{Process: "SYN-LINE", Changeover: 3, Nodes: []string{w.sd.LineNode.Name}}
		}},
		{name: "a kept spot's fill", kind: protocol.AskSpareKeep, first: "Core could not look at {node}. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			w.sendingWindow(t, loaders.RoleProduce)
			testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.node(t, "DF-FULLS").ID, "DF-SPARE")
			return protocol.SpareKeepRequest{Spot: w.sd.LineNode.Name, Line: "SYN-LINE", PayloadCode: w.sd.Payload.Code, Fill: true, Source: "DF-FULLS"}
		}},
		{name: "a kept spot's take home", kind: protocol.AskSpareKeep, first: "Core could not look at {node}. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			w.sendingWindow(t, loaders.RoleProduce)
			w.sourcedFrom(t, "DF-W")
			testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-SPARE")
			return protocol.SpareKeepRequest{Spot: w.sd.LineNode.Name, Line: "SYN-LINE"}
		}},
		{name: "a kept spot whose bin has no home", kind: protocol.AskSpareKeep, first: "Core could not look at {node}. Press again.", ask: func(t *testing.T, w *pressWindow) any {
			w.sendingWindow(t, loaders.RoleProduce)
			testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-SPARE")
			return protocol.SpareKeepRequest{Spot: w.sd.LineNode.Name, Line: "SYN-LINE"}
		}},
	}
}

// node is the node name, made when it is not there.
func (w *pressWindow) node(t *testing.T, name string) *nodes.Node {
	t.Helper()
	if n, err := w.db.GetNodeByDotName(name); err == nil {
		return n
	}
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, w.db.CreateNode(n), name)
	return n
}

// sendingWindow is DF-W, a window of a loader of role that sends each carrier on
// to DF-OUT once it is loaded or emptied.
func (w *pressWindow) sendingWindow(t *testing.T, role string) int64 {
	t.Helper()
	w.node(t, "DF-OUT")
	id, err := w.db.CreateLoader(loaders.Loader{Name: "DF", Role: role, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator, InboundSource: "DF-IN", OutboundDest: "DF-OUT"})
	testutil.MustNoErr(t, err, "the loader")
	at := w.node(t, "DF-W")
	testutil.MustNoErr(t, w.db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: at.ID}), "the window")
	testutil.MustNoErr(t, w.db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: w.sd.Payload.Code}), "the part")
	return at.ID
}

// sourcedFrom is line-1's claim that sources the part from node.
func (w *pressWindow) sourcedFrom(t *testing.T, node string) {
	t.Helper()
	_, err := w.db.ReplacePlantClaimsFromStation("PROC", "line-1", []plantclaims.StyleRow{{ProcessID: "PROC", StyleID: "PROC-RUN", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: "PROC", StyleID: "PROC-RUN", CoreNodeName: w.sd.LineNode.Name, Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeSequential, PayloadCode: w.sd.Payload.Code, UOPCapacity: 10, InboundSource: node}}, nil, 0)
	testutil.MustNoErr(t, err, "the claim that sources the part from "+node)
}

// twoRobots is line-1's swap at its line: DF-OUT lifts the bin there, and DF-IN
// sets the next one down.
func (w *pressWindow) twoRobots(t *testing.T) {
	t.Helper()
	line := w.sd.LineNode.Name
	testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-OLD")
	for _, o := range []*orders.Order{
		{EdgeUUID: "DF-OUT", SiblingOrderUUID: "DF-IN", SourceNode: line, DeliveryNode: "DF-AWAY",
			StepsJSON: `[{"action":"wait","node":"` + line + `"},{"action":"pickup","node":"` + line + `"},{"action":"dropoff","node":"DF-AWAY"}]`},
		{EdgeUUID: "DF-IN", SiblingOrderUUID: "DF-OUT", SourceNode: w.sd.StorageNode.Name, DeliveryNode: line,
			StepsJSON: `[{"action":"pickup","node":"` + w.sd.StorageNode.Name + `"},{"action":"wait","node":"` + line + `"},{"action":"dropoff","node":"` + line + `"}]`},
	} {
		o.StationUID, o.OrderType, o.Status, o.Quantity, o.PayloadCode = "line-1", protocol.OrderTypeComplex, protocol.StatusStaged, 1, w.sd.Payload.Code
		o.ProcessNode = line
		testutil.MustNoErr(t, w.db.CreateOrder(o), o.EdgeUUID)
	}
}

// ids is what differs between two answers that say the same: a uuid, a time.
var ids = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f-]{27}|\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)`)

func answered(t *testing.T, r asks.Result) string {
	t.Helper()
	b, err := json.Marshal(r.Body)
	testutil.MustNoErr(t, err, "the body")
	return fmt.Sprintf("%d %q %s", r.Status, r.Sentence, ids.ReplaceAllString(string(b), "ID"))
}

// failedNamed is the orders got names that have failed, by their ids.
func (w *pressWindow) failedNamed(t *testing.T, got asks.Result) (failed string) {
	t.Helper()
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE(string_agg(edge_uuid || ' (' || COALESCE(error_detail, '') || ')', ', '), '') FROM orders
		WHERE status = 'failed' AND edge_uuid <> '' AND strpos($1, edge_uuid) > 0`, string(mustJSON(t, got.Body))).Scan(&failed), "the orders it names")
	return failed
}

// notDone is what a door may say of a failure past its own write, where a second
// press would not do the rest: the home's clear whose bin is recorded empty, and
// the part that is made.
var notDone = map[string]string{
	protocol.AskClearHome:  "the clear could not choose where CHW-E goes; CHW-E is recorded empty",
	protocol.AskPartCreate: "Core made part SYN-DF-NEW but could not read it back. Send it again.",
}

// TestDoors_AFaultIsNeverARefusal fails each statement of each door in turn, down
// to the one that commits the press. A door that could not read or write says so
// (AnswerFailed): what it could not do, and to press again. It never answers that
// what stands there says no, never answers yes having done nothing or naming an
// order that has failed, and has written nothing. Then every statement after the
// commit fails at once, and the press is done all the same.
// cost: 27 presses and some 85 worlds, each its own cloned database and engine:
// which of a door's statements failed, and what it wrote, is Postgres's.
func TestDoors_AFaultIsNeverARefusal(t *testing.T) {
	t.Parallel()
	const file = "shared/testdata/door-faults.json"
	raw, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(file)))
	testutil.MustNoErr(t, err, "read "+file)
	var first map[string]string
	testutil.MustNoErr(t, json.Unmarshal(raw, &first), "parse "+file)
	unpressed := protocol.AskKinds()
	for _, p := range doorPresses() {
		unpressed = slices.DeleteFunc(unpressed, func(kind string) bool { return kind == p.kind })
		p.first = cmp.Or(p.first, first[p.kind])
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			p.sweep(t)
		})
	}
	if len(unpressed) > 0 {
		t.Errorf("no press of %v: what they answer when Core fails is not checked", unpressed)
	}
}

// sweep is the test for one press. Each world it presses in is a test of its own,
// so its connections are let go before the next.
func (p doorPress) sweep(t *testing.T) {
	var want, before, done string // the answer, and the rows before it and after it
	statements, own, committed, reads := 0, 0, false, false
	t.Run("nothing fails", func(t *testing.T) {
		w := p.world(t)
		before = did(t, w.db)
		yes, _ := w.press(func(n int, sql string) bool {
			statements = n
			switch verb := strings.ToUpper(strings.Fields(sql)[0]); {
			case committed || verb == "SELECT" || verb == "BEGIN":
			case verb == "COMMIT", own == 0: // the press's own write, or the commit of the transaction it is in
				own, committed = n, verb == "COMMIT"
			}
			return false
		})
		want, done = answered(t, yes), did(t, w.db)
		reads = done == before
		if yes.Status != protocol.AnswerOK {
			t.Errorf("it is answered %s", want)
		}
		if reads {
			own = statements
		}
	})
	for at := 1; at <= own; {
		t.Run(fmt.Sprintf("from statement %d of %d", at, statements), func(t *testing.T) {
			w := p.world(t)
			for wrote := false; at <= own && !wrote; at++ {
				got, asked := w.press(func(n int, _ string) bool { return n == at })
				said, after := answered(t, got), did(t, w.db)
				failed := fmt.Sprintf("statement %d failed, and the door says %s", at, said)
				wrote = after != before
				switch {
				case got.Status == protocol.AnswerFailed:
					if says := strings.ReplaceAll(p.first, "{node}", w.node); at == 1 && got.Sentence != says {
						t.Errorf("%s, want %q (shared/testdata/door-faults.json)", failed, says)
					}
					if !strings.HasPrefix(got.Sentence, "Core could not ") || !strings.HasSuffix(got.Sentence, ". Press again.") || got.Err == nil {
						t.Errorf("%s, for %v\n   %s", failed, got.Err, asked)
					}
					if wrote {
						t.Errorf("%s, having written\n%s\nover\n%s\n   %s", failed, after, before, asked)
					}
				case got.Status != protocol.AnswerOK:
					t.Errorf("%s: a refusal\n   %s", failed, asked)
				case reads && said != want, !reads && !wrote:
					t.Errorf("%s, having done nothing\n   %s", failed, asked)
				default:
					if dead := w.failedNamed(t, got); dead != "" {
						t.Errorf("%s, of an order that has failed: %s\n   %s", failed, dead, asked)
					}
				}
			}
		})
	}
	if reads {
		return
	}
	t.Run("all that follows its write", func(t *testing.T) {
		w := p.world(t)
		got, _ := w.press(func(n int, _ string) bool { return n > own })
		after := did(t, w.db)
		if after == before || binsOf(after) != binsOf(done) || got.Status != protocol.AnswerOK && got.Sentence != notDone[p.kind] {
			t.Errorf("the door says %s over\n%s, want\n%s", answered(t, got), after, done)
		}
		if dead := w.failedNamed(t, got); dead != "" {
			t.Errorf("the door says %s of an order that has failed: %s", answered(t, got), dead)
		}
	})
}

// pressWorld is a Core of its own for one press.
type pressWorld struct {
	*pressWindow
	press func(fails func(n int, sql string) bool) (asks.Result, string)
	node  string // the node the press names
}

func (p doorPress) world(t *testing.T) *pressWorld {
	t.Helper()
	w, counter := faultWindow(t)
	out := &pressWorld{pressWindow: w}
	raw := mustJSON(t, p.ask(t, w))
	var named struct {
		Node, Spot string
		NodeName   string `json:"node_name"`
		HomeNode   string `json:"home_node"`
	}
	testutil.MustNoErr(t, json.Unmarshal(raw, &named), "the request")
	out.node = cmp.Or(named.Node, named.Spot, named.NodeName, named.HomeNode)
	for _, d := range w.h.doors().AskDoors() {
		if d.Kind != p.kind {
			continue
		}
		door := func() asks.Result { return d.Door("line-1", raw) }
		if p.act {
			door = func() asks.Result {
				return w.h.doors().ActDoors()[p.kind](acts.Act{Station: "line-1", Era: 1, Row: 1,
					LogAct: protocol.LogAct{Act: "act-1", At: time.Now().UTC().Format(protocol.LogTimeLayout), Kind: p.kind, Node: out.node, Bin: w.bin, Ask: raw}},
					func(*sql.Tx, acts.Outcome) error { return nil })
			}
		}
		out.press = func(fails func(int, string) bool) (asks.Result, string) { return failing(counter, fails, door) }
	}
	if out.press == nil {
		t.Fatalf("Core has no door for %s", p.kind)
	}
	return out
}

// plannersOwn picks the reads the plain order's decision makes itself: a move's
// named source, then the drop.
func plannersOwn(int, string) bool {
	return strings.HasPrefix(asker(), " < dispatch.(*PlanningService).decideTransport:")
}

// TestKeepSpot_ATakeHomeThatCannotBePlannedIsNotMade: a kept spot's bin has a
// place to go, and the move's own source did not read as it was planned. Core
// could not, and there is no order.
func TestKeepSpot_ATakeHomeThatCannotBePlannedIsNotMade(t *testing.T) {
	t.Parallel()
	w, counter := faultWindow(t)
	w.sendingWindow(t, loaders.RoleProduce)
	w.sourcedFrom(t, "DF-W")
	testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sd.LineNode.ID, "DF-SPARE")
	ask := func() asks.Result {
		return w.h.doors().AskSpareKeep("line-1", mustJSON(t, protocol.SpareKeepRequest{Spot: w.sd.LineNode.Name, Line: "SYN-LINE"}))
	}
	orders := func() (n int) {
		testutil.MustNoErr(t, w.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&n), "the orders")
		return n
	}
	got, asked := failing(counter, plannersOwn, ask)
	if n := orders(); asked == "" || got.Status != protocol.AnswerFailed || n != 0 {
		t.Errorf("with %q failing the door says %s and %d orders were made, want could not and none", asked, answered(t, got), n)
	}
	if got := ask(); got.Status != protocol.AnswerOK || orders() != 1 {
		t.Errorf("asked again, the door says %s over %d orders, want its one move", answered(t, got), orders())
	}
}

// TestOrderMessage_ADropThatCannotBeReadWaits: a station's order message has no
// answer that says could not, so an order whose drop did not read as it was planned
// is issued and waits, and the station is told of no error. Refused at its birth, it
// would say so on the tile and take a SEND BACK's pull with it (Edge's
// TestSendBack_RefusedTakesItsPullWithIt). A kept spot's ask is answered instead
// (TestDoors_AFaultIsNeverARefusal).
func TestOrderMessage_ADropThatCannotBeReadWaits(t *testing.T) {
	t.Parallel()
	w, counter := faultWindow(t)
	testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.node(t, "DF-FULLS").ID, "DF-FULL")
	_, asked := failing(counter, plannersOwn, func() asks.Result {
		w.h.engine.Dispatcher().HandleOrderRequest(&protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}},
			&protocol.OrderRequest{OrderUUID: "DF-ASKED", OrderType: protocol.OrderTypeRetrieve, PayloadCode: w.sd.Payload.Code,
				SourceNode: "DF-FULLS", DeliveryNode: w.sd.LineNode.Name, Quantity: 1})
		return asks.Result{}
	})
	if asked == "" {
		t.Fatal("the planner read no drop")
	}
	o := testdb.RequireOrder(t, w.db, "DF-ASKED")
	var told int
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT count(*) FROM outbox WHERE msg_type = $1 AND dst_station = 'line-1'`,
		protocol.TypeOrderError).Scan(&told), "what line-1 is told")
	const why = "Core's database did not answer. Core tries again by itself."
	if o.Status != protocol.StatusQueued || o.QueueReason != why || told != 0 {
		t.Errorf("the order is %s for %q, and line-1 is told of an error %d times; want it queued for %q, and nobody told", o.Status, o.QueueReason, told, why)
	}
}
