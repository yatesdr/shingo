package engine

import (
	"cmp"
	"encoding/json"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/release"
)

// window_makers_census_test.go: who makes a trip out of a loader's window. Core
// does, on a LOAD, a CLEAR or a PUSH, and only Core: with a second maker a bin
// has two trips, or a tap whose answer is lost leaves it none. Core's own makers
// are named in its order-writer census (dispatch.TapWindow and what opens it).
// The station's are none, checked two ways: here every press that names a place
// is made at a window, and package orders lists who reads where a window's bin
// goes (TestCensus_WhoReadsWhereAWindowsBinGoes), a rule read there for words.

// windowPresses is every verb of the station's pages that takes a place (pageVerbs:
// a nodeID or a processNodeID), pressed at node of process.
var windowPresses = map[string]func(e *Engine, node, process int64) error{
	"LoadBin": func(e *Engine, n, _ int64) error {
		return e.LoadBin(n, drawn(e, n), "PART-W", declaredUOP(5), scManifest)
	},
	"ClearBin":                    func(e *Engine, n, _ int64) error { return e.ClearBin(n, drawn(e, n), "", false, nil) },
	"PushBin":                     func(e *Engine, n, _ int64) error { return e.PushBin(n, drawn(e, n)) },
	"RecordBinCount":              func(e *Engine, n, _ int64) error { return e.RecordBinCount(n, drawn(e, n), 3, "op") },
	"ClearLoaderHome":             func(e *Engine, n, _ int64) error { _, err := e.ClearLoaderHome(n, drawn(e, n)); return err },
	"RequestEmptyBin":             func(e *Engine, n, _ int64) error { _, err := e.RequestEmptyBin(n, "PART-W", nil); return err },
	"RequestFullBin":              func(e *Engine, n, _ int64) error { _, err := e.RequestFullBin(n, "PART-W", nil); return err },
	"RequestNodeMaterial":         func(e *Engine, n, _ int64) error { _, err := e.RequestNodeMaterial(n, 1); return err },
	"RequestProduceSwap":          func(e *Engine, n, _ int64) error { _, err := e.RequestProduceSwap(n, 0); return err },
	"CancelRequest":               func(e *Engine, n, _ int64) error { _, err := e.CancelRequest(n); return err },
	"ReleaseNodeWithRemainingUOP": func(e *Engine, n, _ int64) error { _, err := e.ReleaseNodeWithRemainingUOP(n, 1, 5, "op"); return err },
	"ReleaseStagedOrders":         func(e *Engine, n, _ int64) error { return e.ReleaseStagedOrders(n, dispEmpty) },
	"ReleaseChangeoverWaitFor": func(e *Engine, n, p int64) error {
		_, err := e.ReleaseChangeoverWaitFor(p, n, release.PurposeReady, dispNone)
		return err
	},
	"SendBack":             func(e *Engine, n, _ int64) error { _, err := e.SendBack(n, drawn(e, n)); return err },
	"CancelSendBack":       func(e *Engine, n, _ int64) error { _, err := e.CancelSendBack(n); return err },
	"SendBinToQualityHold": func(e *Engine, n, _ int64) error { _, err := e.SendBinToQualityHold(n, drawn(e, n), "op"); return err },
	"RestartKeeper":        func(e *Engine, n, _ int64) error { return e.RestartKeeper(n, domain.KeeperKeepStaged) },
	"SwitchNodeToTarget":   func(e *Engine, n, p int64) error { return e.SwitchNodeToTarget(p, n) },
	"ReplanChangeoverNode": func(e *Engine, n, p int64) error { return e.ReplanChangeoverNode(p, n) },
	"RefuseSupply":         func(e *Engine, n, _ int64) error { return e.RefuseSupply(n, "PART-W", "op") },
	"UndoSupplyRefusal":    func(e *Engine, n, _ int64) error { return e.UndoSupplyRefusal(n, "PART-W") },
	"AckSupplyRefusal": func(e *Engine, n, _ int64) error {
		return e.AckSupplyRefusal(n, "WM-1", "PART-W", protocol.SupplyRefusalChoiceWait)
	},
}

// windowKind is a loader's window as the station holds it. claimed: the running
// style has a claim there too, as a station set up before Core owned loaders does.
type windowKind struct {
	name    string
	role    protocol.ClaimRole
	bare    bool
	claimed bool
}

var windowKinds = []windowKind{
	{name: "a loader's", role: protocol.ClaimRoleProduce},
	{name: "an unloader's", role: protocol.ClaimRoleConsume},
	{name: "a stage 2's", role: protocol.ClaimRoleConsume, bare: true},
	{name: "a loader's, claimed by the running style", role: protocol.ClaimRoleProduce, claimed: true},
	{name: "an unloader's, claimed by the running style", role: protocol.ClaimRoleConsume, claimed: true},
}

// aLoadersWindow is window WM-1 of kind w with a bin of part ("" an empty) on it.
func aLoadersWindow(t *testing.T, w windowKind, part string) (*Engine, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)
	answerLoaderAsks(t, eng)
	eng.wireEventHandlers()
	info := sharedLoaderInfo("WM-1", string(w.role), "operator", "PART-W", 0, 0)
	info.TakesBare = w.bare
	core.set("WM-1", true, part)
	if !w.claimed {
		return eng, coreUnloaderWindow(t, eng, "WM-1", info)
	}
	nodeID := seedCapManualSwap(t, db, "WM-PROC", "WM-1", w.role, []string{"PART-W"}, 0, false)
	seedCoreLoader(t, eng, info)
	return eng, nodeID
}

// TestCensus_NoPressOfTheStationTakesABinOffAWindow: whatever is pressed at a
// loader's window, on a full or an empty, the station sends no order that lifts
// the bin there.
// cost: 10 leaves, each a station and database for every press there is: a press can send an order from any handler behind it.
func TestCensus_NoPressOfTheStationTakesABinOffAWindow(t *testing.T) {
	t.Parallel()
	places, pressedAt := map[string]int{}, map[string]string{}
	for verb, params := range pageVerbs(t) {
		if slices.Contains(params, "nodeID") || slices.Contains(params, "processNodeID") {
			places[verb]++
		}
	}
	for verb := range windowPresses {
		pressedAt[verb] = "pressed"
	}
	checkCensus(t, "the verbs that take a place (press each at a window, in windowPresses)", places, pressedAt)

	for _, w := range windowKinds {
		for _, part := range []string{"PART-W", ""} {
			t.Run(w.name+"/"+cmp.Or(part, "an empty"), func(t *testing.T) {
				t.Parallel()
				for verb, press := range windowPresses {
					eng, nodeID := aLoadersWindow(t, w, part)
					node, err := eng.db.GetProcessNode(nodeID)
					testutil.MustNoErr(t, err, "the window")
					sent, bodies, err := pressed(t, eng, func() error { return press(eng, nodeID, node.ProcessID) })
					for i := range sent {
						if slices.Contains(liftsAt(t, sent[i], bodies[i]), "WM-1") {
							t.Errorf("%s at the window sends %s, which lifts the bin off it. Core makes a window's trip out, in the tap's "+
								"own transaction (dispatch.TapWindow): send the tap, and take the trip from its answer", verb, sent[i])
						}
					}
					if verb == "ClearBin" && !slices.Contains(sent, "ask "+protocol.AskBinClear) {
						t.Errorf("CLEAR sent %q (%v): the presses do not reach the window", sent, err)
					}
				}
			})
		}
	}
}

// liftsAt is where the order in an outbox row lifts a bin; nil for any other row.
func liftsAt(t *testing.T, label string, payload json.RawMessage) (at []string) {
	t.Helper()
	var env protocol.Envelope
	testutil.MustNoErr(t, json.Unmarshal(payload, &env), "envelope")
	switch label {
	case protocol.TypeOrderRequest:
		var r protocol.OrderRequest
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &r), label)
		at = append(at, r.SourceNode)
	case protocol.TypeComplexOrderRequest:
		var r protocol.ComplexOrderRequest
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &r), label)
		for _, s := range r.Steps {
			if s.Action == protocol.ActionPickup {
				at = append(at, s.Node)
			}
		}
	}
	return at
}
