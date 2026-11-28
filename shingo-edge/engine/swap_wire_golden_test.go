package engine

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// THE ORDERS EVERY FULL-SHAPE SWAP SENDS, frozen, for every role and every
// configurable mode, with no keep-staged node, compared exactly:
//
//   - normal: the orders a REQUEST creates (requestSwapSent): each one's message
//     to Core as the outbox holds it, its uuids named by leg, and the order
//     row's delivery node, auto-confirm and sibling; and the count its demand
//     episode expects;
//   - changeover/samePayload, changeover/newPayload: the orders the door's swap
//     hands the changeover applier at one position (changeoverSent), or its
//     refusal;
//   - BuildChangeoverPlan: the planner's actions for a swap, an add, a drop and
//     a tool change.
//
// It records orders, not the structs that package them (SwapDispatch,
// positionSwap, and ChangeoverDispatch before it), so a change to the
// packaging that sends the same orders leaves it holding. It was a dump of
// those structs until brief M (2026-11-28); the work folder's
// m-door/prove-wire-golden.py shows the two describe the same orders.
//
// Regenerate only on a deliberate wire change:
//
//	go test ./engine -run TestSwapWireGolden -update-swap-wire-golden
var updateSwapWireGolden = flag.Bool("update-swap-wire-golden", false, "rewrite testdata/swap_wire_golden.json")

const swapWireGoldenPath = "testdata/swap_wire_golden.json"

func goldenClaim(role protocol.ClaimRole, mode protocol.SwapMode, payload string, flip bool) *processes.NodeClaim {
	return &processes.NodeClaim{
		ID: 1, StyleID: 1, CoreNodeName: "LINE", Role: role, SwapMode: mode, PayloadCode: payload,
		UOPCapacity: 40, ReorderPoint: 10,
		InboundStaging: "STG-IN", OutboundStaging: "STG-OUT",
		InboundSource: "SRC", OutboundDestination: "DST",
		PairedCoreNode: "PAIR-1",
		RefillBy:       refillFor(flip),
	}
}

type goldenVariant struct {
	name string
	flip bool
	// robot3 sets the refill to Robot 3 (own_robot): neither leg fetches.
	robot3 bool
}

func goldenVariants(mode protocol.SwapMode) []goldenVariant {
	if mode != protocol.SwapModeTwoRobotPressIndex {
		return []goldenVariant{{name: "base"}}
	}
	return []goldenVariant{
		{name: "2pos"}, {name: "2pos-flip", flip: true}, {name: "2pos-robot3", robot3: true},
	}
}

// sentOrder is one order a normal swap's REQUEST created, as it went out: the
// message the outbox holds for Core, its uuids named by leg (Sent), and the
// order row's own fields the message does not carry.
type sentOrder struct {
	Leg          string         `json:"leg"`
	MsgType      string         `json:"msg_type"`
	Sent         map[string]any `json:"sent"`
	DeliveryNode string         `json:"delivery_node"`
	AutoConfirm  bool           `json:"auto_confirm"`
	Sibling      string         `json:"sibling"`
}

// swapSent is what a normal swap's REQUEST sends for a claim, or the refusal:
// the orders in creation order and the count its demand episode expects
// (OrderCount).
type swapSent struct {
	Orders     []sentOrder `json:"orders"`
	OrderCount int         `json:"order_count"`
	Err        string      `json:"err,omitempty"`
}

// requestSwapSent is the normal swap REQUEST makes for claim when every
// position of its cell holds a bin and nothing is coming: the plan its role's
// planner builds (BuildConsumePlan, BuildProducePlan), applied by its role's
// applier on eng as REQUEST applies it, and read back from the outbox and the
// order rows. eng is reseeded with claim alone (rulesTableSeed) and its orders
// and outbox emptied first, so one engine serves many claims. The claim given
// is the one planned (the stored row keeps fewer fields).
func requestSwapSent(t *testing.T, eng *Engine, claim *processes.NodeClaim) swapSent {
	t.Helper()
	for _, tb := range []string{"outbox", "orders"} {
		if _, err := eng.db.DB.Exec(`DELETE FROM ` + tb); err != nil {
			t.Fatalf("empty %s: %v", tb, err)
		}
	}
	rulesTableSeed(t, eng, []domain.NodeClaim{*claim}, nil, [][2]string{{claim.PayloadCode, "TOTE"}})
	var nodeID int64
	if err := eng.db.DB.QueryRow(`SELECT id FROM process_nodes WHERE core_node_name=?`, claim.CoreNodeName).Scan(&nodeID); err != nil {
		t.Fatalf("the line's node %s: %v", claim.CoreNodeName, err)
	}
	node, runtime, _, err := loadActiveNode(eng.db, nodeID)
	if err != nil {
		t.Fatalf("load %s: %v", claim.CoreNodeName, err)
	}
	var out swapSent
	switch claim.Role {
	case protocol.ClaimRoleConsume:
		plan, err := BuildConsumePlan(node, runtime, claim, 1, nil, Deck{Kinds: eng.CoreNodeKinds()}, claim.AutoConfirm || eng.cfg.AutoConfirm())
		if err != nil {
			return swapSent{Orders: []sentOrder{}, Err: err.Error()}
		}
		out.OrderCount = plan.OrderCount()
		if _, err := eng.applyConsumePlan(node, claim, plan, ordermgr.Origin{}); err != nil {
			t.Fatalf("apply the consume plan at %s: %v", claim.CoreNodeName, err)
		}
	default:
		plan, err := BuildProducePlan(node, runtime, claim, nil, Deck{Kinds: eng.CoreNodeKinds()})
		if err != nil {
			return swapSent{Orders: []sentOrder{}, Err: err.Error()}
		}
		out.OrderCount = plan.OrderCount()
		if _, err := eng.applyProducePlan(node, runtime, claim, plan, ordermgr.Origin{}); err != nil {
			t.Fatalf("apply the produce plan at %s: %v", claim.CoreNodeName, err)
		}
	}
	out.Orders = readSentOrders(t, eng)
	return out
}

// readSentOrders is every order row on eng with its outbox message, in
// creation order, each uuid named by its leg (A, B, ... in creation order).
func readSentOrders(t *testing.T, eng *Engine) []sentOrder {
	t.Helper()
	rows, err := eng.db.DB.Query(`SELECT o.uuid, o.delivery_node, o.auto_confirm, COALESCE(s.uuid, '')
		FROM orders o LEFT JOIN orders s ON s.id = o.sibling_order_id ORDER BY o.id`)
	if err != nil {
		t.Fatalf("read the orders: %v", err)
	}
	leg := map[string]string{}
	var out []sentOrder
	var sib []string
	for rows.Next() {
		var o sentOrder
		var id, sibling string
		if err := rows.Scan(&id, &o.DeliveryNode, &o.AutoConfirm, &sibling); err != nil {
			t.Fatalf("scan an order: %v", err)
		}
		leg[id] = string(rune('A' + len(out)))
		o.Leg = leg[id]
		out = append(out, o)
		sib = append(sib, sibling)
	}
	rows.Close()
	for i := range out {
		out[i].Sibling = leg[sib[i]]
	}
	msgs, err := eng.db.DB.Query(`SELECT msg_type, payload FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatalf("read the outbox: %v", err)
	}
	defer msgs.Close()
	n := 0
	for msgs.Next() {
		var typ string
		var raw []byte
		if err := msgs.Scan(&typ, &raw); err != nil {
			t.Fatalf("scan an outbox row: %v", err)
		}
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("decode an outbox envelope: %v", err)
		}
		body := map[string]any{}
		if err := env.DecodePayload(&body); err != nil {
			t.Fatalf("decode an outbox payload: %v", err)
		}
		for k, v := range body {
			if s, ok := v.(string); ok && leg[s] != "" {
				body[k] = leg[s]
			}
		}
		if n >= len(out) {
			t.Fatalf("the outbox holds more messages than there are orders")
		}
		out[n].MsgType, out[n].Sent = typ, body
		n++
	}
	if n != len(out) {
		t.Fatalf("%d orders and %d outbox messages", len(out), n)
	}
	if out == nil {
		out = []sentOrder{}
	}
	return out
}

// changeoverSent is the orders a changeover's swap at one position hands the
// changeover applier (the action's supply and evac), as planSwapAction makes
// them from the door's swap (assignSwap, the leaving claim's part on the old
// bin's order), or the door's refusal.
func changeoverSent(from *processes.NodeClaim, sw positionSwap, err error) map[string]any {
	var a changeover.NodeAction
	if err == nil {
		assignSwap(&a, from.CoreNodeName, from.PayloadCode, sw)
	}
	out := map[string]any{"SupplyOrder": a.SupplyOrder, "EvacOrder": a.EvacOrder}
	if err != nil {
		out["Err"] = err.Error()
	}
	return out
}

func renderPlanActions(diffs []ChangeoverNodeDiff) []map[string]any {
	nodes := []processes.Node{{ID: 1, Name: "LINE", CoreNodeName: "LINE", ProcessID: 1}}
	return renderActions(BuildChangeoverPlan(diffs, nodes, false, nil, toolingChangeover{}, changeoverPlaces{}))
}

// renderToolChangePlan is a tool change from from to to, through the pipeline
// planChangeover runs and the decorator (applyToolingChangeover): the
// outgoing claim marks every position it may (ToolChangePositions).
func renderToolChangePlan(from, to *processes.NodeClaim) []map[string]any {
	f := *from
	f.ChangeoverEvacNodes = f.ToolChangePositions()
	fromClaims, toClaims := []processes.NodeClaim{f}, []processes.NodeClaim{*to}
	diffs := PlanPressPositions(DiffStyleClaims(fromClaims, toClaims), nil, nil)
	var nodes []processes.Node
	for i, n := range f.ToolChangePositions() {
		nodes = append(nodes, processes.Node{ID: int64(i + 1), Name: n, CoreNodeName: n, ProcessID: 1})
	}
	return renderActions(BuildChangeoverPlan(diffs, nodes, false, nil, planToolingChangeover(fromClaims, toClaims), changeoverPlaces{}))
}

func renderActions(plan changeover.Plan) []map[string]any {
	var out []map[string]any
	for _, a := range plan.Actions {
		errText := ""
		if a.Err != nil {
			errText = a.Err.Error()
		}
		out = append(out, map[string]any{
			"Situation": a.Situation, "SupplyOrder": a.SupplyOrder, "EvacOrder": a.EvacOrder,
			"NextState": a.NextState, "LogTag": a.LogTag, "Err": errText,
		})
	}
	return out
}

func buildSwapWireGolden(t *testing.T) map[string]any {
	t.Helper()
	golden := map[string]any{}
	eng := testEngine(t, testEngineDB(t))
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			for _, v := range goldenVariants(mode) {
				key := fmt.Sprintf("%s/%s/%s", role, mode, v.name)
				vc := func(payload string) *processes.NodeClaim {
					c := goldenClaim(role, mode, payload, v.flip)
					if v.robot3 {
						c.RefillBy = protocol.RefillByOwnRobot
					}
					return c
				}

				entry := map[string]any{"normal": requestSwapSent(t, eng, vc("P-FROM"))}

				for _, pay := range []struct{ name, to string }{{"samePayload", "P-FROM"}, {"newPayload", "P-TO"}} {
					from := vc("P-FROM")
					to := vc(pay.to)
					sw, err := buildChangeoverSwap(from, to, "", changeoverPlaces{})
					entry["changeover/"+pay.name] = changeoverSent(from, sw, err)
				}

				from := vc("P-FROM")
				to := vc("P-TO")
				entry["BuildChangeoverPlan"] = map[string]any{
					"swap": renderPlanActions([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: from, ToClaim: to}}),
					"add":  renderPlanActions([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationAdd, ToClaim: to}}),
					"drop": renderPlanActions([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationDrop, FromClaim: from}}),
					// A tool change: the decorator's rows, the only place a
					// Tooling done wait is written.
					"toolChange": renderToolChangePlan(from, to),
				}
				golden[key] = entry
			}
		}
	}
	return golden
}

func TestSwapWireGolden(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildSwapWireGolden(t), "", "  ")
	if err != nil {
		t.Fatalf("marshal golden: %v", err)
	}
	got = append(got, '\n')
	if *updateSwapWireGolden {
		if err := os.MkdirAll(filepath.Dir(swapWireGoldenPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(swapWireGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(swapWireGoldenPath)
	if err != nil {
		t.Fatalf("read %s (run with -update-swap-wire-golden to create it): %v", swapWireGoldenPath, err)
	}
	if string(got) != string(want) {
		t.Fatalf("the orders a swap sends moved: every ordinary claim's normal swap and changeover must send "+
			"the same orders. Find the change with go test ./engine -run TestSwapWireGolden "+
			"-update-swap-wire-golden and git diff %s; keep the regenerated file only for a named wire change",
			swapWireGoldenPath)
	}
}
