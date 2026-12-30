package domain

import (
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestStationNodeView_JSONShape pins the station's JSON for a tile: a loader
// tile carries its loader and no claim; every tile's bin carries stocked in
// place of its count; and NodeBinState itself, which the Production page
// marshals whole and prints the count from, is unchanged.
func TestStationNodeView_JSONShape(t *testing.T) {
	t.Parallel()
	bin := &NodeBinState{BinID: 4, BinLabel: "BIN-4", PayloadCode: "PART-A", UOPRemaining: 0, Occupied: true}
	claim := &NodeClaim{CoreNodeName: "N1", Role: "produce"}

	keys := func(v any) map[string]json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(v)
		testutil.MustNoErr(t, err, "marshal")
		var m map[string]json.RawMessage
		testutil.MustNoErr(t, json.Unmarshal(raw, &m), "unmarshal")
		return m
	}

	loaderTile := keys(StationNodeView{ActiveClaim: claim, Loader: &TileLoader{Role: "produce"}, BinState: bin})
	if _, ok := loaderTile["active_claim"]; ok {
		t.Error("a loader tile carries active_claim")
	}
	if _, ok := loaderTile["loader"]; !ok {
		t.Error("a loader tile carries no loader")
	}
	b := keys(loaderTile["bin_state"])
	if _, ok := b["uop_remaining"]; ok {
		t.Error("the station's bin carries uop_remaining")
	}
	if string(b["stocked"]) != "false" || string(b["payload_code"]) != `"PART-A"` || string(b["occupied"]) != "true" {
		t.Errorf("bin = %v, want stocked false at a count of 0, the part and occupied", b)
	}
	// PARTIAL IS THE ROW'S FLAG, carried as it is (REPLACE PARTIAL reads it);
	// absent when false.
	if _, ok := b["partial"]; ok {
		t.Error("a bin the row did not call partial carries partial")
	}
	part := keys(keys(StationNodeView{Loader: &TileLoader{Role: "produce"},
		BinState: &NodeBinState{PayloadCode: "PART-A", Occupied: true, UOPCapacity: 10, Partial: true}})["bin_state"])
	if string(part["partial"]) != "true" {
		t.Errorf("bin_state.partial = %s, want true: the row's Partial", part["partial"])
	}

	// What a request names of the tile: its bin, 0 for none and null where the
	// station cannot say, and its orders. A tile of no loader says none.
	tile := StationNodeView{Node: Node{ID: 3, CoreNodeName: "W1"}, Loader: &TileLoader{}, BinState: bin, Orders: []Order{{ID: 9}, {ID: 8}}}
	seen := string(keys(tile)["seen"])
	tile.BinState = &NodeBinState{BinID: 4}
	seen += string(keys(tile)["seen"])
	tile.BinState, tile.Orders = nil, nil
	seen += string(keys(tile)["seen"])
	if want := `{"node_id":3,"node":"W1","bin_id":4,"orders":[9,8]}{"node_id":3,"node":"W1","bin_id":0,"orders":[9,8]}` +
		`{"node_id":3,"node":"W1","bin_id":null,"orders":[]}`; seen != want {
		t.Errorf("a loader's tile says it drew %s, want %s", seen, want)
	}

	cell := keys(StationNodeView{ActiveClaim: claim, BinState: &NodeBinState{UOPRemaining: 3, Occupied: true}})
	if _, ok := cell["seen"]; ok {
		t.Error("a line's tile carries seen")
	}
	if _, ok := cell["active_claim"]; !ok {
		t.Error("a cell's tile carries no active_claim")
	}
	if _, ok := cell["loader"]; ok {
		t.Error("a cell's tile carries a loader")
	}
	// STOCKED IS THE FEED'S WORD (protocol.NodeBinsRow.Stocked, Core's
	// domain.Bin.Stocked), never the tile's count: the board's count is 0 but
	// for a held partial's, so a count says nothing here.
	if string(keys(cell["bin_state"])["stocked"]) != "false" {
		t.Error("a bin the feed said nothing of reads as stocked off its count")
	}
	yes, no := true, false
	fed := keys(StationNodeView{BinState: &NodeBinState{Occupied: true}, BinStocked: &yes})
	if string(keys(fed["bin_state"])["stocked"]) != "true" {
		t.Error("a bin the feed calls stocked reads as not stocked at a count of 0")
	}
	counted := keys(StationNodeView{BinState: &NodeBinState{UOPRemaining: 3, Occupied: true}, BinStocked: &no})
	if string(keys(counted["bin_state"])["stocked"]) != "false" {
		t.Error("a bin the feed calls not stocked reads as stocked off its count")
	}

	// The row's count for display (BinDisplayUOP): on the bin as display_uop,
	// 0 included, and absent when the row carried none (an older Core), so the
	// board never shows a false 0.
	zero := 0
	shown := keys(StationNodeView{Loader: &TileLoader{Role: "consume"}, BinState: &NodeBinState{Occupied: true}, BinDisplayUOP: &zero})
	if got := string(keys(shown["bin_state"])["display_uop"]); got != "0" {
		t.Errorf("bin_state.display_uop = %q with a count of 0 on the row, want 0", got)
	}
	if _, ok := b["display_uop"]; ok {
		t.Error("a bin whose row carried no count carries display_uop")
	}

	// The Production page's {{json .BinState}}: the count, as it always was.
	raw, err := json.Marshal(bin)
	testutil.MustNoErr(t, err, "marshal bin")
	if !strings.Contains(string(raw), `"uop_remaining":0`) || strings.Contains(string(raw), "stocked") {
		t.Errorf("NodeBinState marshals %s; the Production page reads uop_remaining and nothing else changes", raw)
	}
}

// TestStationOrders_DestinationFromSteps pins the order rows' destination,
// source and split words: a leg whose endpoint columns are blank — a swap's
// two legs, both Edge-authored — reads its own steps, the dropoffs naming
// where it goes (the market group, or the group with its resolved node) and
// the pickups naming where it came from, and the claim's outbound
// destination is the last word when nothing else names a place. An operator
// is never shown "the source".
func TestStationOrders_DestinationFromSteps(t *testing.T) {
	t.Parallel()
	rows := func(orders ...Order) []stationOrder { return stationOrders(orders, "ALN_007", "SYN_MARKET") }

	// A swap's evac leg: both endpoints blank on the wire, the leg's own
	// steps carrying the whole plan — wait here, lift, set down at the
	// market group. Destination reads the group; the leg does not end here.
	evac := rows(Order{ID: 1, DeliveryNode: "", SourceNode: "",
		StepsJSON: `[{"action":"wait","node":"ALN_007","wait_kind":"station","purpose":"swap"},` +
			`{"action":"pickup","node":"ALN_007"},{"action":"dropoff","node":"SYN_MARKET"}]`})[0]
	if evac.Destination != "SYN_MARKET" || evac.DeliversHere {
		t.Errorf("an evac leg reads destination %q here=%v, want SYN_MARKET false", evac.Destination, evac.DeliversHere)
	}
	if evac.Source != "ALN_007" {
		t.Errorf("an evac leg reads source %q, want ALN_007 off its first pickup", evac.Source)
	}

	// A swap's supply leg: Core named the delivery; the steps' first pickup
	// names the market the material came from, which the endpoint column
	// does not.
	supply := rows(Order{ID: 2, DeliveryNode: "ALN_007", SourceNode: "",
		StepsJSON: `[{"action":"pickup","node":"SYN_MARKET"},{"action":"dropoff","node":"SLN_010","exclusive_slot":true},` +
			`{"action":"wait","node":"SLN_010","wait_kind":"station","purpose":"swap"},` +
			`{"action":"pickup","node":"SLN_010"},{"action":"dropoff","node":"ALN_007"}]`})[0]
	if supply.Destination != "ALN_007" || !supply.DeliversHere {
		t.Errorf("a supply leg reads destination %q here=%v, want ALN_007 true", supply.Destination, supply.DeliversHere)
	}
	if supply.Source != "SYN_MARKET" || supply.DeliversEmpty {
		t.Errorf("a supply leg reads source %q empty=%v, want SYN_MARKET false", supply.Source, supply.DeliversEmpty)
	}

	// A dropoff Core resolved from a group names both: the group with the
	// concrete node in parens.
	resolved := rows(Order{ID: 3,
		StepsJSON: `[{"action":"pickup","node":"ALN_007"},{"action":"dropoff","node":"SMN_003","group":"SYN_MARKET"}]`})[0]
	if resolved.Destination != "SYN_MARKET (SMN_003)" {
		t.Errorf("a resolved dropoff reads %q, want the group with its node in parens", resolved.Destination)
	}

	// A changeover's double leg: it sets this tile's bin down at the market
	// and then fetches an empty for the paired press. From this tile the
	// destination is the market — the first dropoff that is not here — not
	// the leg's last stop.
	double := rows(Order{ID: 4, DeliveryNode: "", SourceNode: "",
		StepsJSON: `[{"action":"wait","node":"PLN_001","wait_kind":"station","purpose":"swap"},` +
			`{"action":"pickup","node":"PLN_001"},{"action":"dropoff","node":"SYN_MARKET"},` +
			`{"action":"pickup","node":"SYN_PRESS_EMPTIES","empty":true},{"action":"dropoff","node":"PLN_002"}]`})[0]
	if double.Destination != "SYN_MARKET" || double.DeliversHere {
		t.Errorf("a changeover leg reads destination %q here=%v, want SYN_MARKET false", double.Destination, double.DeliversHere)
	}

	// Its sibling brings the empty back here: it reads as inbound, an EMPTY
	// CARRIER, ending here.
	empty := stationOrders([]Order{{ID: 5, DeliveryNode: "", SourceNode: "",
		StepsJSON: `[{"action":"wait","node":"PLN_002","wait_kind":"station","purpose":"swap"},` +
			`{"action":"pickup","node":"PLN_002","empty":true},{"action":"dropoff","node":"PLN_001"}]`}},
		"PLN_001", "")[0]
	if !empty.DeliversHere || !empty.DeliversEmpty || empty.Destination != "PLN_001" {
		t.Errorf("an empty-return leg reads here=%v empty=%v destination %q, want true true PLN_001",
			empty.DeliversHere, empty.DeliversEmpty, empty.Destination)
	}

	// A leg neither the endpoints nor the steps say anything of reads the
	// claim's outbound destination, and one with steps that do not parse is
	// displayed from its endpoints alone, never guessed at.
	fallback := rows(Order{ID: 6})[0]
	if fallback.Destination != "SYN_MARKET" {
		t.Errorf("a silent leg reads destination %q, want the claim's outbound", fallback.Destination)
	}
	broken := rows(Order{ID: 7, DeliveryNode: "ALN_007", StepsJSON: `not json`})[0]
	if broken.Destination != "ALN_007" || broken.Source != "" {
		t.Errorf("an unparseable leg reads destination %q source %q, want the endpoints alone",
			broken.Destination, broken.Source)
	}
}
